package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/SummerTea/agentkit/internal/builtin"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

var (
	// ErrMaxStepsExceeded is returned when tool execution exceeds the configured per-run step budget.
	ErrMaxStepsExceeded = errors.New("agentkit: maximum tool steps exceeded")
	// ErrToolReadOnlyViolation is returned when a non-read-only tool is invoked while ReadOnlyMode is enabled.
	ErrToolReadOnlyViolation = errors.New("agentkit: tool blocked by read-only mode")
	// ErrToolConfirmationRequired is returned when a tool marked RequireConfirm() is invoked
	// under non-YOLO mode without an active CheckpointStore.
	ErrToolConfirmationRequired = errors.New("agentkit: tool requires human confirmation (checkpoint store required)")
)

// ToolImage mirrors agentkit.ToolImage inside internal/engine.
type ToolImage struct {
	Path      string `json:"path,omitempty"`
	MimeType  string `json:"mimeType"`
	Base64    string `json:"base64,omitempty"`
	URL       string `json:"url,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
}

// ToolOutput mirrors agentkit.ToolOutput inside internal/engine.
type ToolOutput struct {
	Text   string      `json:"text"`
	Images []ToolImage `json:"images,omitempty"`
}

// ToolSpec mirrors agentkit.Tool inside internal/engine to avoid circular imports.
type ToolSpec interface {
	Name() string
	Description() string
	ParametersSchema() json.RawMessage
	ReadOnly() bool
	RequireConfirm() bool
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// MultimodalToolSpec extends ToolSpec for tools returning image attachments alongside text.
type MultimodalToolSpec interface {
	ToolSpec
	ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*ToolOutput, error)
}

// FormToolSpec mirrors builtin.FormToolSpec for interactive human feedback form tools.
type FormToolSpec = builtin.FormToolSpec

// ArgConfirmExemptSpec optionally exempts specific safe invocations of a RequireConfirm tool
// from sidecar LLM risk evaluation in ApprovalModeAuto (strict mode still interrupts).
type ArgConfirmExemptSpec interface {
	ExemptAutoApproval(args json.RawMessage) (exempt bool, reason string)
}

// GuardrailOptions configures per-run tool safety limits and hooks.
type GuardrailOptions struct {
	MaxSteps           int
	ToolTimeout        time.Duration
	MaxToolOutputBytes int
	ReadOnlyMode       bool
	ApprovalMode       string
	HasCheckpointStore bool
	SessionID          string
	UserIntent         string
	JudgeApproval      ApprovalJudgeFunc
	OnAutoApproved     func(ctx context.Context, info AutoApprovalInfo)
	OnJudgeAudit       func(ctx context.Context, toolName, toolArgs string, res ApprovalJudgeResult, err error, dur time.Duration)
	Redact             func(string) string
	OnAudit            func(ctx context.Context, toolName, toolArgs, status string, dur time.Duration, errMsg string)
}

type runToolSidecar struct {
	mu            sync.Mutex
	images        map[string][]ToolImage
	durations     map[string]int64
	args          map[string]string
	errors        map[string]string
	unknownErrors map[string]string
	autoApprovals map[string]AutoApprovalInfo
}

func newRunToolSidecar() *runToolSidecar {
	return &runToolSidecar{
		images:        make(map[string][]ToolImage),
		durations:     make(map[string]int64),
		args:          make(map[string]string),
		errors:        make(map[string]string),
		unknownErrors: make(map[string]string),
		autoApprovals: make(map[string]AutoApprovalInfo),
	}
}

func (s *runToolSidecar) recordAutoApproval(callID string, info AutoApprovalInfo) {
	if s == nil || callID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info.ToolCallID = callID
	s.autoApprovals[callID] = info
}

func (s *runToolSidecar) record(callID, redactedArgs string, durMs int64, imgs []ToolImage) {
	if callID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if redactedArgs != "" {
		s.args[callID] = redactedArgs
	}
	s.durations[callID] = durMs
	if len(imgs) > 0 {
		s.images[callID] = append([]ToolImage(nil), imgs...)
	}
}

func (s *runToolSidecar) recordError(callID, redactedArgs string, durMs int64, errText string) {
	if s == nil || callID == "" {
		return
	}
	if strings.TrimSpace(errText) == "" {
		errText = "tool execution failed"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if redactedArgs != "" {
		s.args[callID] = redactedArgs
	}
	s.durations[callID] = durMs
	s.errors[callID] = errText
}

func (s *runToolSidecar) recordUnknownError(callID, redactedArgs, errText string) {
	if s == nil || callID == "" {
		return
	}
	if strings.TrimSpace(errText) == "" {
		errText = "tool execution failed"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if redactedArgs != "" {
		s.args[callID] = redactedArgs
	}
	s.durations[callID] = 0
	s.errors[callID] = errText
	s.unknownErrors[callID] = errText
}

func (s *runToolSidecar) takeUnknownError(callID string) (redactedArgs string, errText string, ok bool) {
	if s == nil || callID == "" {
		return "", "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	errText, ok = s.unknownErrors[callID]
	if !ok {
		return "", "", false
	}
	redactedArgs = s.args[callID]
	delete(s.unknownErrors, callID)
	delete(s.errors, callID)
	delete(s.durations, callID)
	delete(s.args, callID)
	delete(s.images, callID)
	delete(s.autoApprovals, callID)
	return redactedArgs, errText, true
}

func (s *runToolSidecar) take(callID string) (redactedArgs string, durMs int64, hasDur bool, imgs []ToolImage, autoInfo *AutoApprovalInfo, errText string, isErr bool) {
	if s == nil || callID == "" {
		return "", 0, false, nil, nil, "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	redactedArgs = s.args[callID]
	delete(s.args, callID)
	durMs, hasDur = s.durations[callID]
	delete(s.durations, callID)
	imgs = s.images[callID]
	delete(s.images, callID)
	delete(s.unknownErrors, callID)
	if e, ok := s.errors[callID]; ok {
		errText = e
		isErr = true
		delete(s.errors, callID)
	}
	if info, ok := s.autoApprovals[callID]; ok {
		copied := info
		autoInfo = &copied
		delete(s.autoApprovals, callID)
	}
	return redactedArgs, durMs, hasDur, imgs, autoInfo, errText, isErr
}

const maxCachedToolInfos = 256

// toolInfoCache avoids re-unmarshaling identical tool JSON Schemas on every turn.
// Cached schemas have their Required slices recursively pre-sorted before publishing
// so eino-ext's OpenAI adapter performs zero in-place writes during sort.Strings.
type toolInfoCache struct {
	mu      sync.RWMutex
	entries map[string]*schema.ToolInfo
}

func (c *toolInfoCache) getOrParse(name, desc string, raw json.RawMessage) (*schema.ToolInfo, error) {
	var key string
	if c != nil {
		key = name + "\x00" + desc + "\x00" + string(raw)
		c.mu.RLock()
		if cached, ok := c.entries[key]; ok {
			c.mu.RUnlock()
			return cached, nil
		}
		c.mu.RUnlock()
	}
	info := &schema.ToolInfo{
		Name: name,
		Desc: desc,
	}
	if len(raw) > 0 && string(raw) != "null" {
		var js jsonschema.Schema
		if err := json.Unmarshal(raw, &js); err != nil {
			return nil, fmt.Errorf("engine: invalid JSON schema for tool %q: %w", name, err)
		}
		presortSchemaRequired(&js)
		info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
	}
	if c != nil {
		c.mu.Lock()
		if existing, ok := c.entries[key]; ok {
			c.mu.Unlock()
			return existing, nil
		}
		if c.entries == nil || len(c.entries) >= maxCachedToolInfos {
			c.entries = make(map[string]*schema.ToolInfo, 16)
		}
		c.entries[key] = info
		c.mu.Unlock()
	}
	return info, nil
}

func presortSchemaRequired(sc *jsonschema.Schema) {
	if sc == nil {
		return
	}
	if len(sc.Required) > 1 {
		sort.Strings(sc.Required)
	}
	if sc.Properties != nil {
		for pair := sc.Properties.Oldest(); pair != nil; pair = pair.Next() {
			presortSchemaRequired(pair.Value)
		}
	}
	for _, sub := range sc.PatternProperties {
		presortSchemaRequired(sub)
	}
	presortSchemaRequired(sc.AdditionalProperties)
	presortSchemaRequired(sc.PropertyNames)
	presortSchemaRequired(sc.Items)
	for _, sub := range sc.PrefixItems {
		presortSchemaRequired(sub)
	}
	presortSchemaRequired(sc.Contains)
	for _, sub := range sc.AnyOf {
		presortSchemaRequired(sub)
	}
	for _, sub := range sc.OneOf {
		presortSchemaRequired(sub)
	}
	for _, sub := range sc.AllOf {
		presortSchemaRequired(sub)
	}
	presortSchemaRequired(sc.Not)
	presortSchemaRequired(sc.If)
	presortSchemaRequired(sc.Then)
	presortSchemaRequired(sc.Else)
	for _, sub := range sc.DependentSchemas {
		presortSchemaRequired(sub)
	}
	for _, sub := range sc.Definitions {
		presortSchemaRequired(sub)
	}
	presortSchemaRequired(sc.ContentSchema)
}

type guardedTool struct {
	spec       ToolSpec
	guard      GuardrailOptions
	stepBudget *atomic.Int64
	sidecar    *runToolSidecar
	infoCache  *toolInfoCache
}

var _ tool.InvokableTool = (*guardedTool)(nil)

type guardedEnhancedTool struct {
	*guardedTool
	multi MultimodalToolSpec
}

var _ tool.EnhancedInvokableTool = (*guardedEnhancedTool)(nil)

func buildEinoTool(spec ToolSpec, guard GuardrailOptions, stepBudget *atomic.Int64, sidecar *runToolSidecar, supportsVision bool, cache *toolInfoCache) tool.BaseTool {
	gt := &guardedTool{
		spec:       spec,
		guard:      guard,
		stepBudget: stepBudget,
		sidecar:    sidecar,
		infoCache:  cache,
	}
	if mt, ok := spec.(MultimodalToolSpec); ok && supportsVision {
		return &guardedEnhancedTool{guardedTool: gt, multi: mt}
	}
	return gt
}

func (g *guardedTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return g.infoCache.getOrParse(g.spec.Name(), g.spec.Description(), g.spec.ParametersSchema())
}

func (g *guardedTool) consumeStepBudget(ctx context.Context, start time.Time, redactedArgs string) error {
	if g.guard.MaxSteps > 0 && g.stepBudget != nil {
		used := g.stepBudget.Add(1)
		if int(used) > g.guard.MaxSteps {
			g.audit(ctx, redactedArgs, "denied", time.Since(start), ErrMaxStepsExceeded.Error())
			return ErrMaxStepsExceeded
		}
	}
	return nil
}

func (g *guardedTool) checkInterruptOrApprove(ctx context.Context, start time.Time, rawArgs, redactedArgs string) (context.Context, string, bool, error) {
	if g.guard.ReadOnlyMode && !g.spec.ReadOnly() {
		g.audit(ctx, redactedArgs, "denied", time.Since(start), ErrToolReadOnlyViolation.Error())
		return ctx, "", false, ErrToolReadOnlyViolation
	}

	callID := compose.GetToolCallID(ctx)
	wasInterrupted, _, savedState := tool.GetInterruptState[InterruptState](ctx)
	if wasInterrupted {
		isTarget, hasData, decision := tool.GetResumeContext[ResumeDecision](ctx)
		if !isTarget {
			return ctx, "", false, tool.StatefulInterrupt(ctx, savedState.Request, savedState)
		}
		if !hasData || !decision.Approved {
			status := "rejected"
			reason := strings.TrimSpace(decision.Comment)
			if savedState.Request.Kind == InterruptKindForm {
				status = "cancelled"
				if reason == "" {
					reason = "user cancelled form input"
				}
			} else if reason == "" {
				reason = "user rejected tool execution"
			}
			g.audit(ctx, redactedArgs, status, time.Since(start), reason)
			if g.sidecar != nil {
				g.sidecar.record(callID, redactedArgs, time.Since(start).Milliseconds(), nil)
			}
			payload, _ := json.Marshal(map[string]any{
				"status":   status,
				"toolName": g.spec.Name(),
				"reason":   reason,
			})
			return ctx, string(payload), true, nil
		}
		if savedState.Request.Kind == InterruptKindForm {
			ctx = builtin.WithFormSubmission(ctx, decision.FormData, decision.Comment)
		}
		return ctx, "", false, nil
	}

	if ft, ok := g.spec.(FormToolSpec); ok {
		formArgs := json.RawMessage(rawArgs)
		if len(strings.TrimSpace(rawArgs)) == 0 {
			formArgs = json.RawMessage("{}")
		}
		formSpec, err := ft.BuildForm(ctx, formArgs)
		if err != nil {
			dur := time.Since(start)
			g.audit(ctx, redactedArgs, "error", dur, err.Error())
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				return ctx, "", false, err
			}
			payload, errText := g.formatToolErrorOutput(err)
			if g.sidecar != nil {
				g.sidecar.recordError(callID, redactedArgs, dur.Milliseconds(), errText)
			}
			return ctx, payload, true, nil
		}
		req := InterruptRequest{
			Kind:       InterruptKindForm,
			ToolCallID: callID,
			ToolName:   g.spec.Name(),
			ToolDesc:   g.spec.Description(),
			Arguments:  redactedArgs,
			Reason:     formSpec.Title,
			Form:       &formSpec,
		}
		g.audit(ctx, redactedArgs, "interrupted", time.Since(start), formSpec.Title)
		return ctx, "", false, tool.StatefulInterrupt(ctx, req, InterruptState{
			Request:   req,
			Arguments: rawArgs,
		})
	}

	if !g.spec.RequireConfirm() {
		return ctx, "", false, nil
	}

	mode := strings.ToLower(strings.TrimSpace(g.guard.ApprovalMode))
	if mode == "" {
		mode = ApprovalModeAuto
	}
	if mode != ApprovalModeYolo && !g.guard.HasCheckpointStore {
		g.audit(ctx, redactedArgs, "denied", time.Since(start), ErrToolConfirmationRequired.Error())
		return ctx, "", false, ErrToolConfirmationRequired
	}

	switch mode {
	case ApprovalModeYolo:
		info := AutoApprovalInfo{
			ToolCallID: callID,
			ToolName:   g.spec.Name(),
			Mode:       ApprovalModeYolo,
			RiskLevel:  "low",
			Reason:     "bypassed by YOLO approval mode",
		}
		if g.sidecar != nil {
			g.sidecar.recordAutoApproval(callID, info)
		}
		if g.guard.OnAutoApproved != nil {
			g.guard.OnAutoApproved(ctx, info)
		}
		return ctx, "", false, nil

	case ApprovalModeStrict:
		req := InterruptRequest{
			Kind:       InterruptKindApproval,
			ToolCallID: callID,
			ToolName:   g.spec.Name(),
			ToolDesc:   g.spec.Description(),
			Arguments:  redactedArgs,
			Reason:     "strict approval mode requires explicit operator confirmation",
			RiskLevel:  "high",
		}
		g.audit(ctx, redactedArgs, "interrupted", time.Since(start), req.Reason)
		return ctx, "", false, tool.StatefulInterrupt(ctx, req, InterruptState{
			Request:   req,
			Arguments: rawArgs,
		})

	default: // ApprovalModeAuto
		if exemptSpec, ok := g.spec.(ArgConfirmExemptSpec); ok {
			if exempt, reason := exemptSpec.ExemptAutoApproval([]byte(rawArgs)); exempt {
				info := AutoApprovalInfo{
					ToolCallID: callID,
					ToolName:   g.spec.Name(),
					Mode:       ApprovalModeAuto,
					RiskLevel:  "low",
					Reason:     reason,
				}
				if g.sidecar != nil {
					g.sidecar.recordAutoApproval(callID, info)
				}
				if g.guard.OnAutoApproved != nil {
					g.guard.OnAutoApproved(ctx, info)
				}
				return ctx, "", false, nil
			}
		}

		judgeStart := time.Now()
		var res ApprovalJudgeResult
		var jerr error
		if g.guard.JudgeApproval == nil {
			res = ApprovalJudgeResult{
				RequireHuman: true,
				RiskLevel:    "high",
				Reason:       "approval judge unavailable; defaulting to human confirmation",
			}
			jerr = errors.New("approval judge not configured")
		} else {
			res, jerr = g.guard.JudgeApproval(ctx, ApprovalJudgeInput{
				SessionID:   g.guard.SessionID,
				UserIntent:  g.guard.UserIntent,
				ToolName:    g.spec.Name(),
				Description: g.spec.Description(),
				Arguments:   redactedArgs,
				ReadOnly:    g.spec.ReadOnly(),
			})
		}
		if g.guard.OnJudgeAudit != nil {
			g.guard.OnJudgeAudit(ctx, g.spec.Name(), redactedArgs, res, jerr, time.Since(judgeStart))
		}
		if jerr == nil && !res.RequireHuman {
			info := AutoApprovalInfo{
				ToolCallID: callID,
				ToolName:   g.spec.Name(),
				Mode:       ApprovalModeAuto,
				RiskLevel:  res.RiskLevel,
				Reason:     res.Reason,
			}
			if g.sidecar != nil {
				g.sidecar.recordAutoApproval(callID, info)
			}
			if g.guard.OnAutoApproved != nil {
				g.guard.OnAutoApproved(ctx, info)
			}
			return ctx, "", false, nil
		}
		reason := strings.TrimSpace(res.Reason)
		if reason == "" && jerr != nil {
			reason = fmt.Sprintf("auto-judge error (requiring human review): %v", jerr)
		}
		risk := res.RiskLevel
		if risk == "" {
			risk = "medium"
		}
		req := InterruptRequest{
			Kind:       InterruptKindApproval,
			ToolCallID: callID,
			ToolName:   g.spec.Name(),
			ToolDesc:   g.spec.Description(),
			Arguments:  redactedArgs,
			Reason:     reason,
			RiskLevel:  risk,
		}
		g.audit(ctx, redactedArgs, "interrupted", time.Since(start), reason)
		return ctx, "", false, tool.StatefulInterrupt(ctx, req, InterruptState{
			Request:   req,
			Arguments: rawArgs,
		})
	}
}

func sanitizeArgsWithRedactor(raw string, redact func(string) string) string {
	s := raw
	if s == "" {
		s = "{}"
	}
	if redact != nil {
		s = redact(s)
	}
	return TruncateUTF8(s, 4096)
}

func (g *guardedTool) sanitizeArgs(raw string) string {
	return sanitizeArgsWithRedactor(raw, g.guard.Redact)
}

func (g *guardedTool) formatToolErrorOutput(err error) (string, string) {
	msg := ""
	if err != nil {
		msg = strings.TrimSpace(err.Error())
	}
	if msg == "" {
		msg = "tool execution failed"
	}
	msg, _ = g.sanitizeTextOutput(msg)
	raw, merr := json.Marshal(map[string]any{
		"ok":    false,
		"tool":  g.spec.Name(),
		"error": msg,
	})
	if merr != nil {
		return fmt.Sprintf(`{"ok":false,"error":%q}`, msg), msg
	}
	return string(raw), msg
}

func (g *guardedTool) isFatalToolError(execCtx, runCtx context.Context, err error) bool {
	if execCtx != nil && execCtx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	if runCtx != nil && runCtx != execCtx && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, ErrMaxStepsExceeded) ||
		errors.Is(err, ErrToolReadOnlyViolation) ||
		errors.Is(err, ErrToolConfirmationRequired) {
		return true
	}
	if _, isInt := compose.IsInterruptRerunError(err); isInt {
		return true
	}
	return false
}

func (g *guardedTool) handleExecutionError(ctx, execCtx, runCtx context.Context, start time.Time, redactedArgs string, err error) (string, error) {
	dur := time.Since(start)
	g.audit(ctx, redactedArgs, "error", dur, err.Error())
	if g.isFatalToolError(execCtx, runCtx, err) {
		if g.sidecar != nil {
			g.sidecar.recordError(compose.GetToolCallID(ctx), redactedArgs, dur.Milliseconds(), formatErrorText(err))
		}
		return "", err
	}
	payload, errText := g.formatToolErrorOutput(err)
	if g.sidecar != nil {
		g.sidecar.recordError(compose.GetToolCallID(ctx), redactedArgs, dur.Milliseconds(), errText)
	}
	return payload, nil
}

func (g *guardedTool) sanitizeTextOutput(out string) (string, string) {
	status := "ok"
	limit := g.guard.MaxToolOutputBytes
	if limit > 0 && len(out) > limit {
		// Keep a small lookahead margin before redacting so secrets crossing the byte boundary are still matched.
		const redactMargin = 256
		out = TruncateUTF8(out, limit+redactMargin)
		status = "truncated"
	}
	if g.guard.Redact != nil {
		out = g.guard.Redact(out)
	}
	if limit > 0 && len(out) > limit {
		out = TruncateUTF8(out, limit)
		status = "truncated"
	}
	return out, status
}

func (g *guardedTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	start := time.Now()
	redactedArgs := g.sanitizeArgs(argumentsInJSON)
	execCtx, shortCircuit, handled, err := g.checkInterruptOrApprove(ctx, start, argumentsInJSON, redactedArgs)
	if err != nil {
		return "", err
	}
	if handled {
		return shortCircuit, nil
	}
	if err := g.consumeStepBudget(execCtx, start, redactedArgs); err != nil {
		return "", err
	}

	runCtx := execCtx
	var cancel context.CancelFunc
	if g.guard.ToolTimeout > 0 {
		runCtx, cancel = context.WithTimeout(execCtx, g.guard.ToolTimeout)
		defer cancel()
	}

	args := json.RawMessage(argumentsInJSON)
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	var out string
	var imgs []ToolImage

	if mt, ok := g.spec.(MultimodalToolSpec); ok {
		var res *ToolOutput
		res, err = mt.ExecuteMultimodal(runCtx, args)
		if err == nil && res != nil {
			out = res.Text
			imgs = res.Images
		}
	} else {
		out, err = g.spec.Execute(runCtx, args)
	}

	if err != nil {
		return g.handleExecutionError(ctx, execCtx, runCtx, start, redactedArgs, err)
	}
	dur := time.Since(start)

	out, status := g.sanitizeTextOutput(out)
	g.audit(ctx, redactedArgs, status, dur, "")
	if g.sidecar != nil {
		g.sidecar.record(compose.GetToolCallID(ctx), redactedArgs, dur.Milliseconds(), imgs)
	}
	return out, nil
}

func (g *guardedEnhancedTool) InvokableRun(ctx context.Context, toolArgument *schema.ToolArgument, _ ...tool.Option) (*schema.ToolResult, error) {
	start := time.Now()
	rawArgs := "{}"
	if toolArgument != nil && toolArgument.Text != "" {
		rawArgs = toolArgument.Text
	}
	redactedArgs := g.sanitizeArgs(rawArgs)
	execCtx, shortCircuit, handled, err := g.checkInterruptOrApprove(ctx, start, rawArgs, redactedArgs)
	if err != nil {
		return nil, err
	}
	if handled {
		return &schema.ToolResult{
			Parts: []schema.ToolOutputPart{{
				Type: schema.ToolPartTypeText,
				Text: shortCircuit,
			}},
		}, nil
	}
	if err := g.consumeStepBudget(execCtx, start, redactedArgs); err != nil {
		return nil, err
	}

	runCtx := execCtx
	var cancel context.CancelFunc
	if g.guard.ToolTimeout > 0 {
		runCtx, cancel = context.WithTimeout(execCtx, g.guard.ToolTimeout)
		defer cancel()
	}

	var res *ToolOutput
	res, err = g.multi.ExecuteMultimodal(runCtx, json.RawMessage(rawArgs))
	if err != nil {
		payload, fatalErr := g.handleExecutionError(ctx, execCtx, runCtx, start, redactedArgs, err)
		if fatalErr != nil {
			return nil, fatalErr
		}
		return &schema.ToolResult{
			Parts: []schema.ToolOutputPart{{
				Type: schema.ToolPartTypeText,
				Text: payload,
			}},
		}, nil
	}
	dur := time.Since(start)

	text := ""
	var imgs []ToolImage
	if res != nil {
		text = res.Text
		imgs = res.Images
	}
	text, status := g.sanitizeTextOutput(text)
	g.audit(ctx, redactedArgs, status, dur, "")
	if g.sidecar != nil {
		g.sidecar.record(compose.GetToolCallID(ctx), redactedArgs, dur.Milliseconds(), imgs)
	}

	parts := []schema.ToolOutputPart{
		{
			Type: schema.ToolPartTypeText,
			Text: text,
		},
	}
	for _, img := range imgs {
		imgPart := &schema.ToolOutputImage{
			MessagePartCommon: schema.MessagePartCommon{
				MIMEType: img.MimeType,
			},
		}
		if img.Base64 != "" {
			b64 := img.Base64
			imgPart.Base64Data = &b64
		} else if img.URL != "" {
			u := img.URL
			imgPart.URL = &u
		} else {
			continue
		}
		parts = append(parts, schema.ToolOutputPart{
			Type:  schema.ToolPartTypeImage,
			Image: imgPart,
		})
	}
	return &schema.ToolResult{Parts: parts}, nil
}

func (g *guardedTool) audit(ctx context.Context, toolArgs, status string, dur time.Duration, errMsg string) {
	if g.guard.OnAudit != nil {
		g.guard.OnAudit(ctx, g.spec.Name(), toolArgs, status, dur, errMsg)
	}
}

const truncationSuffix = "\n...[truncated]"

// TruncateUTF8 truncates s so the total byte length is <= maxBytes without splitting a UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncationSuffix) {
		limit := maxBytes
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		return s[:limit]
	}
	limit := maxBytes - len(truncationSuffix)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + truncationSuffix
}

// cappedBuilder accumulates UTF-8 text up to limit bytes without splitting a rune.
type cappedBuilder struct {
	buf       strings.Builder
	limit     int
	truncated bool
}

func (c *cappedBuilder) WriteString(s string) {
	if c.truncated || s == "" {
		return
	}
	if c.limit <= 0 {
		c.buf.WriteString(s)
		return
	}
	rem := c.limit - c.buf.Len()
	if len(s) <= rem {
		c.buf.WriteString(s)
		return
	}
	cut := rem
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut > 0 {
		c.buf.WriteString(s[:cut])
	}
	c.truncated = true
}

func (c *cappedBuilder) Len() int {
	return c.buf.Len()
}

func (c *cappedBuilder) String(withSuffix bool) string {
	if !c.truncated || !withSuffix {
		return c.buf.String()
	}
	return c.buf.String() + truncationSuffix
}
