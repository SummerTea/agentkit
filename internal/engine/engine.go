package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SummerTea/agentkit/internal/datastream"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

// LLMOptions configures the underlying OpenAI-compatible ChatModel inside internal/engine.
type LLMOptions struct {
	BaseURL         string
	APIKey          string
	Model           string
	Temperature     *float32
	MaxTokens       *int
	HTTPTimeout     time.Duration
	HTTPClient      *http.Client
	Headers         map[string]string
	SupportsVision  bool
	SupportsAudio   bool
	ReasoningEffort string
	SummaryModel    *LLMOptions
	JudgeModel      *LLMOptions
	JudgeTimeout    time.Duration
}

// CheckpointStore mirrors adk.CheckPointStore for HITL interrupt/resume persistence.
type CheckpointStore interface {
	Get(ctx context.Context, checkpointID string) ([]byte, bool, error)
	Set(ctx context.Context, checkpointID string, data []byte) error
}

// RunRequest describes a single agent execution turn.
type RunRequest struct {
	AgentName       string
	Description     string
	SystemPrompt    string
	ThreadID        string
	CheckpointID    string
	Messages        []datastream.UIMessage
	Tools           []ToolSpec
	Guardrails      GuardrailOptions
	CheckpointStore CheckpointStore
	EmitToolMeta    bool
}

// ResumeRunRequest resumes an interrupted agent turn from a persisted CheckpointID.
type ResumeRunRequest struct {
	AgentName       string
	Description     string
	SystemPrompt    string
	ThreadID        string
	CheckpointID    string
	Decisions       map[string]ResumeDecision
	Tools           []ToolSpec
	Guardrails      GuardrailOptions
	CheckpointStore CheckpointStore
	EmitToolMeta    bool
}

// RecordedMessage captures a sanitized assistant or tool message produced during a run.
type RecordedMessage struct {
	ID         string
	Role       string
	Content    string
	Reasoning  string
	ToolCallID string
	ToolName   string
	ToolArgs   string
}

// RunResult summarizes the messages and token usage produced during a run.
type RunResult struct {
	Produced         []RecordedMessage
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	ToolDurations    map[string]int64
	Interrupted      *InterruptedResult
	AutoApprovals    []AutoApprovalInfo
}

// Engine encapsulates Eino ADK execution and AI SDK UI Message Stream v1 translation.
const (
	maxRecordedTextBytes     = 2 * 1024 * 1024
	maxRecordedToolArgsBytes = 4 * 1024 * 1024
)

type Engine struct {
	chatModel      model.ToolCallingChatModel
	summaryModel   model.ToolCallingChatModel
	judgeModel     model.ToolCallingChatModel
	judgeTimeout   time.Duration
	supportsVision bool
	supportsAudio  bool
	modelName      string
	toolInfos      toolInfoCache
}

type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	for k, v := range h.headers {
		cloned.Header.Set(k, v)
	}
	base := h.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cloned)
}

func buildHTTPClient(opts LLMOptions) *http.Client {
	timeout := opts.HTTPTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	var client http.Client
	if opts.HTTPClient != nil {
		client = *opts.HTTPClient
		if client.Timeout <= 0 {
			client.Timeout = timeout
		}
	} else {
		client.Timeout = timeout
	}
	if len(opts.Headers) > 0 {
		copied := make(map[string]string, len(opts.Headers))
		for k, v := range opts.Headers {
			if strings.TrimSpace(k) != "" {
				copied[k] = v
			}
		}
		if len(copied) > 0 {
			client.Transport = &headerRoundTripper{
				base:    client.Transport,
				headers: copied,
			}
		}
	}
	return &client
}

// NewOpenAIChatModel constructs an Eino OpenAI-compatible ChatModel.
func NewOpenAIChatModel(ctx context.Context, opts LLMOptions) (*openai.ChatModel, error) {
	var effort openai.ReasoningEffortLevel
	switch strings.ToLower(strings.TrimSpace(opts.ReasoningEffort)) {
	case "low":
		effort = openai.ReasoningEffortLevelLow
	case "medium":
		effort = openai.ReasoningEffortLevelMedium
	case "high":
		effort = openai.ReasoningEffortLevelHigh
	}

	return openai.NewChatModel(ctx, &openai.ChatModelConfig{
		BaseURL:         opts.BaseURL,
		APIKey:          opts.APIKey,
		Model:           opts.Model,
		Temperature:     opts.Temperature,
		MaxTokens:       opts.MaxTokens,
		HTTPClient:      buildHTTPClient(opts),
		ReasoningEffort: effort,
	})
}

func initSubChatModel(ctx context.Context, baseOpts LLMOptions, sub *LLMOptions, role string) (model.ToolCallingChatModel, error) {
	if sub == nil || (sub.Model == "" && sub.BaseURL == "" && sub.APIKey == "") {
		return nil, nil
	}
	resolved := *sub
	if resolved.BaseURL == "" {
		resolved.BaseURL = baseOpts.BaseURL
	}
	if resolved.APIKey == "" {
		resolved.APIKey = baseOpts.APIKey
	}
	if resolved.Model == "" {
		resolved.Model = baseOpts.Model
	}
	if resolved.HTTPTimeout <= 0 {
		resolved.HTTPTimeout = baseOpts.HTTPTimeout
	}
	if resolved.HTTPClient == nil {
		resolved.HTTPClient = baseOpts.HTTPClient
	}
	if len(resolved.Headers) == 0 && len(baseOpts.Headers) > 0 {
		resolved.Headers = baseOpts.Headers
	}
	m, err := NewOpenAIChatModel(ctx, resolved)
	if err != nil {
		return nil, fmt.Errorf("engine: init %s model: %w", role, err)
	}
	return m, nil
}

// New creates an Engine backed by an OpenAI-compatible ChatModel (and optional SummaryModel / JudgeModel).
func New(ctx context.Context, opts LLMOptions) (*Engine, error) {
	cm, err := NewOpenAIChatModel(ctx, opts)
	if err != nil {
		return nil, err
	}
	sumModel, err := initSubChatModel(ctx, opts, opts.SummaryModel, "summary")
	if err != nil {
		return nil, err
	}
	judgeModel, err := initSubChatModel(ctx, opts, opts.JudgeModel, "judge")
	if err != nil {
		return nil, err
	}
	return &Engine{
		chatModel:      cm,
		summaryModel:   sumModel,
		judgeModel:     judgeModel,
		judgeTimeout:   opts.JudgeTimeout,
		supportsVision: opts.SupportsVision,
		supportsAudio:  opts.SupportsAudio,
		modelName:      opts.Model,
	}, nil
}

// NewWithModel creates an Engine with an injected ToolCallingChatModel (for deterministic testing).
func NewWithModel(cm model.ToolCallingChatModel) *Engine {
	return &Engine{chatModel: cm}
}

// NewWithModels creates an Engine with injected main and sidecar judge models (for testing).
func NewWithModels(chatModel, judgeModel model.ToolCallingChatModel) *Engine {
	return &Engine{chatModel: chatModel, judgeModel: judgeModel}
}

// NewWithVisionModel creates an Engine with an injected ToolCallingChatModel and vision capability toggle.
func NewWithVisionModel(cm model.ToolCallingChatModel, supportsVision bool) *Engine {
	return &Engine{chatModel: cm, supportsVision: supportsVision}
}

// NewWithMediaModels creates an Engine with an injected ToolCallingChatModel and vision/audio toggles.
func NewWithMediaModels(cm model.ToolCallingChatModel, supportsVision, supportsAudio bool) *Engine {
	return &Engine{chatModel: cm, supportsVision: supportsVision, supportsAudio: supportsAudio}
}

// ModelName returns the configured model identifier.
func (e *Engine) ModelName() string {
	if e == nil {
		return ""
	}
	return e.modelName
}

// SupportsVision reports whether image parts should be passed directly to the model.
func (e *Engine) SupportsVision() bool {
	return e != nil && e.supportsVision
}

// SupportsAudio reports whether supported audio parts should be passed directly to the model.
func (e *Engine) SupportsAudio() bool {
	return e != nil && e.supportsAudio
}

// NewChatAgent constructs an Eino ADK ChatModelAgent and Runner.
// Callers construct a fresh Runner per turn because eino@v0.9.23 captures and mutates
// msgConf.cancelCtx unsynchronized inside buildMessageReActRunFunc's closure and
// recompiles the ReAct graph on every invocation regardless.
func NewChatAgent(ctx context.Context, name, description, instruction string, cm model.ToolCallingChatModel, tools []tool.BaseTool, maxIterations int, cpStore CheckpointStore) (*adk.Runner, error) {
	return newChatAgent(ctx, name, description, instruction, cm, tools, nil, maxIterations, cpStore)
}

func newChatAgent(
	ctx context.Context,
	name, description, instruction string,
	cm model.ToolCallingChatModel,
	tools []tool.BaseTool,
	unknownHandler func(ctx context.Context, name, input string) (string, error),
	maxIterations int,
	cpStore CheckpointStore,
) (*adk.Runner, error) {
	if maxIterations <= 0 {
		maxIterations = 8
	}
	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          name,
		Description:   description,
		Instruction:   instruction,
		Model:         cm,
		MaxIterations: maxIterations,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools:               tools,
				UnknownToolsHandler: unknownHandler,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	runnerCfg := adk.RunnerConfig{
		Agent:           agent,
		EnableStreaming: true,
	}
	if cpStore != nil {
		runnerCfg.CheckPointStore = cpStore
	}
	return adk.NewRunner(ctx, runnerCfg), nil
}

// UserMessage creates a schema.Message with role User (kept internal to engine).
func UserMessage(content string) *schema.Message {
	return schema.UserMessage(content)
}

// Summarize condenses older conversation history into a concise, structured summary using the LLM.
func (e *Engine) Summarize(ctx context.Context, transcript string) (string, error) {
	targetModel := e.summaryModel
	if targetModel == nil {
		targetModel = e.chatModel
	}
	if targetModel == nil {
		return "", errors.New("engine: chat model is not configured")
	}
	msgs := []*schema.Message{
		schema.SystemMessage(
			"You are a conversation compactor. Summarize the prior conversation concisely in the same language as the user, preserving key facts, decisions, file paths, tool findings, error messages, and open tasks. Output plain Markdown bullet points under 400 words.",
		),
		schema.UserMessage("Compact the following conversation history:\n\n" + transcript),
	}
	resp, err := targetModel.Generate(ctx, msgs)
	if err != nil {
		return "", err
	}
	if resp == nil || strings.TrimSpace(resp.Content) == "" {
		return "", errors.New("engine: empty compaction summary")
	}
	return strings.TrimSpace(resp.Content), nil
}

func (e *Engine) buildRunTools(specs []ToolSpec, guard GuardrailOptions) ([]tool.BaseTool, *runToolSidecar, func(context.Context, string, string) (string, error)) {
	var stepBudget atomic.Int64
	sidecar := newRunToolSidecar()
	einoTools := make([]tool.BaseTool, 0, len(specs))
	for _, ts := range specs {
		einoTools = append(einoTools, buildEinoTool(ts, guard, &stepBudget, sidecar, e.supportsVision, &e.toolInfos))
	}
	unknownHandler := func(tctx context.Context, name, input string) (string, error) {
		if err := tctx.Err(); err != nil {
			return "", err
		}
		redactedArgs := sanitizeArgsWithRedactor(input, guard.Redact)
		if guard.MaxSteps > 0 && stepBudget.Add(1) > int64(guard.MaxSteps) {
			if guard.OnAudit != nil {
				guard.OnAudit(tctx, name, redactedArgs, "denied", 0, ErrMaxStepsExceeded.Error())
			}
			return "", ErrMaxStepsExceeded
		}
		errMsg := fmt.Sprintf("unknown tool %q; use one of the registered tools", name)
		if guard.Redact != nil {
			errMsg = guard.Redact(errMsg)
		}
		if guard.OnAudit != nil {
			guard.OnAudit(tctx, name, redactedArgs, "error", 0, errMsg)
		}
		if sidecar != nil {
			sidecar.recordUnknownError(compose.GetToolCallID(tctx), redactedArgs, errMsg)
		}
		raw, merr := json.Marshal(map[string]any{
			"ok":    false,
			"tool":  name,
			"error": errMsg,
		})
		if merr != nil {
			return fmt.Sprintf(`{"ok":false,"error":%q}`, errMsg), nil
		}
		return string(raw), nil
	}
	return einoTools, sidecar, unknownHandler
}

// RunStream executes the Eino ADK Runner and emits AI SDK UI Message Stream v1 chunks via emit.
func (e *Engine) RunStream(ctx context.Context, req RunRequest, emit func(datastream.Chunk) error) (*RunResult, error) {
	if e == nil || e.chatModel == nil {
		return nil, errors.New("engine: chat model is not configured")
	}

	inputMsgs := toSchemaMessages(req.Messages, e.supportsVision, e.supportsAudio)
	if len(inputMsgs) == 0 {
		return nil, errors.New("engine: at least one input message is required")
	}

	guard := req.Guardrails
	guard.HasCheckpointStore = req.CheckpointStore != nil
	if guard.SessionID == "" {
		guard.SessionID = req.ThreadID
	}
	if guard.UserIntent == "" {
		for i := len(req.Messages) - 1; i >= 0; i-- {
			if strings.EqualFold(req.Messages[i].Role, "user") {
				guard.UserIntent = req.Messages[i].TextContent()
				break
			}
		}
	}
	if guard.JudgeApproval == nil {
		guard.JudgeApproval = e.JudgeApproval
	}

	einoTools, sidecar, unknownHandler := e.buildRunTools(req.Tools, guard)

	maxIter := guard.MaxSteps + 2
	if guard.MaxSteps <= 0 {
		maxIter = 10
	}

	runner, err := newChatAgent(
		ctx,
		req.AgentName,
		req.Description,
		req.SystemPrompt,
		e.chatModel,
		einoTools,
		unknownHandler,
		maxIter,
		req.CheckpointStore,
	)
	if err != nil {
		return nil, fmt.Errorf("engine: build chat agent: %w", err)
	}

	cpID := strings.TrimSpace(req.CheckpointID)
	if cpID == "" && req.CheckpointStore != nil {
		cpID = "cp_" + uuid.NewString()
	}

	var runOpts []adk.AgentRunOption
	if cpID != "" && req.CheckpointStore != nil {
		runOpts = append(runOpts, adk.WithCheckPointID(cpID))
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	iter := runner.Run(runCtx, inputMsgs, runOpts...)
	return e.runIterator(iter, cpID, guard, sidecar, req.EmitToolMeta, emit)
}

// ResumeStream resumes an interrupted Eino ADK Runner from CheckpointID with operator decisions.
func (e *Engine) ResumeStream(ctx context.Context, req ResumeRunRequest, emit func(datastream.Chunk) error) (*RunResult, error) {
	if e == nil || e.chatModel == nil {
		return nil, errors.New("engine: chat model is not configured")
	}
	if req.CheckpointStore == nil {
		return nil, errors.New("engine: checkpoint store is required to resume")
	}
	cpID := strings.TrimSpace(req.CheckpointID)
	if cpID == "" {
		return nil, errors.New("engine: checkpoint id is required")
	}

	guard := req.Guardrails
	guard.HasCheckpointStore = true
	if guard.SessionID == "" {
		guard.SessionID = req.ThreadID
	}
	if guard.JudgeApproval == nil {
		guard.JudgeApproval = e.JudgeApproval
	}

	einoTools, sidecar, unknownHandler := e.buildRunTools(req.Tools, guard)

	maxIter := guard.MaxSteps + 2
	if guard.MaxSteps <= 0 {
		maxIter = 10
	}

	runner, err := newChatAgent(
		ctx,
		req.AgentName,
		req.Description,
		req.SystemPrompt,
		e.chatModel,
		einoTools,
		unknownHandler,
		maxIter,
		req.CheckpointStore,
	)
	if err != nil {
		return nil, fmt.Errorf("engine: build chat agent: %w", err)
	}

	targets := make(map[string]any, len(req.Decisions))
	for id, decision := range req.Decisions {
		targets[id] = decision
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	iter, err := runner.ResumeWithParams(runCtx, cpID, &adk.ResumeParams{Targets: targets})
	if err != nil {
		return nil, fmt.Errorf("engine: resume checkpoint %s: %w", cpID, err)
	}

	return e.runIterator(iter, cpID, guard, sidecar, req.EmitToolMeta, emit)
}

type pendingToolCall struct {
	id   string
	name string
	args string
}

type pendingToolTracker struct {
	order []pendingToolCall
}

func (p *pendingToolTracker) add(id, name, args string) {
	if p == nil || id == "" {
		return
	}
	for i := range p.order {
		if p.order[i].id == id {
			p.order[i].name = name
			p.order[i].args = args
			return
		}
	}
	p.order = append(p.order, pendingToolCall{id: id, name: name, args: args})
}

func (p *pendingToolTracker) resolve(id string) {
	if p == nil || id == "" {
		return
	}
	for i := range p.order {
		if p.order[i].id == id {
			p.order = append(p.order[:i], p.order[i+1:]...)
			return
		}
	}
}

func (e *Engine) runIterator(
	iter *adk.AsyncIterator[*adk.AgentEvent],
	checkpointID string,
	guard GuardrailOptions,
	sidecar *runToolSidecar,
	emitToolMeta bool,
	emit func(datastream.Chunk) error,
) (*RunResult, error) {
	assistantMsgID := "msg_" + uuid.NewString()
	if err := emit(datastream.StartChunk{
		Type:      "start",
		MessageID: assistantMsgID,
	}); err != nil {
		return nil, err
	}

	result := &RunResult{
		ToolDurations: make(map[string]int64),
	}
	defer func() {
		for i := len(result.Produced) - 1; i >= 0; i-- {
			if result.Produced[i].Role == "assistant" {
				result.Produced[i].ID = assistantMsgID
				return
			}
		}
	}()
	stepOpen := false
	var pending pendingToolTracker

	flushPendingToolErrors := func(runErr error) {
		if len(pending.order) == 0 {
			return
		}
		fallbackErr := formatErrorText(runErr)
		if guard.Redact != nil {
			fallbackErr = guard.Redact(fallbackErr)
		}
		for _, tc := range pending.order {
			redactedArgs, durMs, hasDur, _, autoInfo, sidecarErr, isErr := sidecar.take(tc.id)
			args := tc.args
			if redactedArgs != "" {
				args = redactedArgs
			}
			errText := fallbackErr
			if isErr && sidecarErr != "" {
				errText = sidecarErr
				if guard.Redact != nil {
					errText = guard.Redact(errText)
				}
			}
			if hasDur {
				if result.ToolDurations == nil {
					result.ToolDurations = make(map[string]int64)
				}
				result.ToolDurations[tc.id] = durMs
			}
			rawJSON, merr := json.Marshal(map[string]any{
				"ok":    false,
				"tool":  tc.name,
				"error": errText,
			})
			content := string(rawJSON)
			if merr != nil {
				content = fmt.Sprintf(`{"ok":false,"error":%q}`, errText)
			}
			result.Produced = append(result.Produced, RecordedMessage{
				ID:         "msg_" + uuid.NewString(),
				Role:       "tool",
				Content:    content,
				ToolCallID: tc.id,
				ToolName:   tc.name,
				ToolArgs:   args,
			})
			_ = emit(datastream.ToolOutputErrorChunk{
				Type:       "tool-output-error",
				ToolCallID: tc.id,
				ErrorText:  errText,
			})
			if emitToolMeta && hasDur {
				_ = emit(datastream.DataChunk{
					Type: "data-tool-meta",
					Data: map[string]any{
						"toolCallId": tc.id,
						"durationMs": durMs,
					},
				})
			}
			if autoInfo != nil {
				result.AutoApprovals = append(result.AutoApprovals, *autoInfo)
				_ = emit(datastream.DataChunk{
					Type: "data-approval-auto",
					Data: autoInfo,
				})
			}
		}
		pending.order = nil
	}

	flushUnknownToolErrors := func() error {
		if len(pending.order) == 0 {
			return nil
		}
		remaining := make([]pendingToolCall, 0, len(pending.order))
		for _, tc := range pending.order {
			redactedArgs, errText, ok := sidecar.takeUnknownError(tc.id)
			if !ok {
				remaining = append(remaining, tc)
				continue
			}
			args := tc.args
			if redactedArgs != "" {
				args = redactedArgs
			}
			rawJSON, merr := json.Marshal(map[string]any{
				"ok":    false,
				"tool":  tc.name,
				"error": errText,
			})
			content := string(rawJSON)
			if merr != nil {
				content = fmt.Sprintf(`{"ok":false,"error":%q}`, errText)
			}
			result.Produced = append(result.Produced, RecordedMessage{
				ID:         "msg_" + uuid.NewString(),
				Role:       "tool",
				Content:    content,
				ToolCallID: tc.id,
				ToolName:   tc.name,
				ToolArgs:   args,
			})
			if err := emit(datastream.ToolOutputErrorChunk{
				Type:       "tool-output-error",
				ToolCallID: tc.id,
				ErrorText:  errText,
			}); err != nil {
				return err
			}
		}
		pending.order = remaining
		return nil
	}

	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev == nil {
			continue
		}
		if ev.Err != nil {
			flushPendingToolErrors(ev.Err)
			if stepOpen {
				_ = emit(datastream.FinishStepChunk{Type: "finish-step"})
			}
			_ = emit(datastream.ErrorChunk{
				Type:      "error",
				ErrorText: formatErrorText(ev.Err),
			})
			return result, ev.Err
		}

		if ev.Action != nil && ev.Action.Interrupted != nil {
			reqs := extractInterruptRequests(ev.Action.Interrupted.InterruptContexts)
			if len(reqs) > 0 {
				if err := flushUnknownToolErrors(); err != nil {
					return result, err
				}
				if stepOpen {
					if err := emit(datastream.FinishStepChunk{Type: "finish-step"}); err != nil {
						return result, err
					}
					stepOpen = false
				}
				result.Interrupted = &InterruptedResult{
					CheckpointID: checkpointID,
					Requests:     reqs,
				}
				if err := emit(datastream.DataChunk{
					Type: "data-interrupt",
					Data: result.Interrupted,
				}); err != nil {
					return result, err
				}
				if err := emit(datastream.FinishChunk{
					Type:         "finish",
					FinishReason: "interrupted",
				}); err != nil {
					return result, err
				}
				return result, nil
			}
		}

		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}

		mv := ev.Output.MessageOutput
		if mv.Role != schema.Tool {
			if err := flushUnknownToolErrors(); err != nil {
				return result, err
			}
			if stepOpen {
				if err := emit(datastream.FinishStepChunk{Type: "finish-step"}); err != nil {
					return result, err
				}
			}
			if err := emit(datastream.StartStepChunk{Type: "start-step"}); err != nil {
				return result, err
			}
			stepOpen = true
		} else if !stepOpen {
			if err := emit(datastream.StartStepChunk{Type: "start-step"}); err != nil {
				return result, err
			}
			stepOpen = true
		}

		if err := handleMessageVariantWithPending(mv, guard.Redact, sidecar, emitToolMeta, maxRecordedTextBytes, maxRecordedToolArgsBytes, &pending, emit, result); err != nil {
			if stepOpen {
				_ = emit(datastream.FinishStepChunk{Type: "finish-step"})
			}
			_ = emit(datastream.ErrorChunk{
				Type:      "error",
				ErrorText: formatErrorText(err),
			})
			return result, err
		}
	}

	if err := flushUnknownToolErrors(); err != nil {
		return result, err
	}
	if stepOpen {
		if err := emit(datastream.FinishStepChunk{Type: "finish-step"}); err != nil {
			return result, err
		}
	}

	if err := emit(datastream.FinishChunk{
		Type:         "finish",
		FinishReason: "stop",
	}); err != nil {
		return result, err
	}
	return result, nil
}

func extractInterruptRequests(ctxs []*adk.InterruptCtx) []InterruptRequest {
	var out []InterruptRequest
	collect := func(rootOnly bool) {
		for _, ic := range ctxs {
			if ic == nil || (rootOnly && !ic.IsRootCause) {
				continue
			}
			var req InterruptRequest
			switch info := ic.Info.(type) {
			case InterruptRequest:
				req = info
			case *InterruptRequest:
				if info != nil {
					req = *info
				}
			default:
				if rootOnly {
					req = InterruptRequest{
						Kind:     InterruptKindApproval,
						ToolName: "tool",
						Reason:   fmt.Sprint(ic.Info),
					}
				} else {
					continue
				}
			}
			req.InterruptID = ic.ID
			out = append(out, req)
		}
	}
	collect(true)
	if len(out) == 0 {
		collect(false)
	}
	return out
}

func extractToolMessageText(msg *schema.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Content != "" {
		return msg.Content
	}
	if len(msg.UserInputMultiContent) > 0 {
		var sb strings.Builder
		for _, p := range msg.UserInputMultiContent {
			if p.Type == schema.ChatMessagePartTypeText && p.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return ""
}

func handleMessageVariant(
	mv *adk.MessageVariant,
	redact func(string) string,
	sidecar *runToolSidecar,
	emitToolMeta bool,
	emit func(datastream.Chunk) error,
	result *RunResult,
) error {
	return handleMessageVariantWithLimits(mv, redact, sidecar, emitToolMeta, maxRecordedTextBytes, maxRecordedToolArgsBytes, emit, result)
}

func handleMessageVariantWithLimits(
	mv *adk.MessageVariant,
	redact func(string) string,
	sidecar *runToolSidecar,
	emitToolMeta bool,
	textLimit int,
	toolArgsLimit int,
	emit func(datastream.Chunk) error,
	result *RunResult,
) error {
	return handleMessageVariantWithPending(mv, redact, sidecar, emitToolMeta, textLimit, toolArgsLimit, nil, emit, result)
}

func handleMessageVariantWithPending(
	mv *adk.MessageVariant,
	redact func(string) string,
	sidecar *runToolSidecar,
	emitToolMeta bool,
	textLimit int,
	toolArgsLimit int,
	pending *pendingToolTracker,
	emit func(datastream.Chunk) error,
	result *RunResult,
) error {
	if mv == nil {
		return nil
	}

	// Tool result message -> tool-output-available or tool-output-error (+ optional data-tool-meta).
	if mv.Role == schema.Tool {
		msg, err := mv.GetMessage()
		if err != nil {
			return err
		}
		if msg == nil {
			return nil
		}
		content := extractToolMessageText(msg)
		toolCallID := msg.ToolCallID
		if toolCallID == "" {
			toolCallID = "call_" + uuid.NewString()
		}

		redactedArgs, durMs, hasDur, images, autoInfo, errText, isErr := sidecar.take(toolCallID)
		// guardedTool / guardedEnhancedTool already ran sanitizeTextOutput when recording sidecar metrics.
		if !hasDur && redact != nil {
			content = redact(content)
		}
		if hasDur {
			if result.ToolDurations == nil {
				result.ToolDurations = make(map[string]int64)
			}
			result.ToolDurations[toolCallID] = durMs
		}
		if pending != nil {
			pending.resolve(toolCallID)
		}

		var parsedOutput any = content
		var jsonVal any
		if err := json.Unmarshal([]byte(content), &jsonVal); err == nil {
			parsedOutput = jsonVal
		}

		sseOutput := parsedOutput
		if len(images) > 0 {
			uiImgs := make([]map[string]any, 0, len(images))
			for _, img := range images {
				dataURL := img.URL
				if dataURL == "" && img.Base64 != "" {
					dataURL = fmt.Sprintf("data:%s;base64,%s", img.MimeType, img.Base64)
				}
				if dataURL == "" {
					continue
				}
				uiImgs = append(uiImgs, map[string]any{
					"path":      img.Path,
					"mimeType":  img.MimeType,
					"dataUrl":   dataURL,
					"width":     img.Width,
					"height":    img.Height,
					"sizeBytes": img.SizeBytes,
				})
			}
			if len(uiImgs) > 0 {
				if m, ok := parsedOutput.(map[string]any); ok {
					cloned := make(map[string]any, len(m)+1)
					for k, v := range m {
						cloned[k] = v
					}
					cloned["_images"] = uiImgs
					sseOutput = cloned
				} else {
					sseOutput = map[string]any{
						"text":    parsedOutput,
						"_images": uiImgs,
					}
				}
			}
		}

		result.Produced = append(result.Produced, RecordedMessage{
			ID:         "msg_" + uuid.NewString(),
			Role:       "tool",
			Content:    content,
			ToolCallID: toolCallID,
			ToolName:   msg.ToolName,
			ToolArgs:   redactedArgs,
		})

		if isErr {
			if err := emit(datastream.ToolOutputErrorChunk{
				Type:       "tool-output-error",
				ToolCallID: toolCallID,
				ErrorText:  errText,
			}); err != nil {
				return err
			}
		} else {
			if err := emit(datastream.ToolOutputAvailableChunk{
				Type:       "tool-output-available",
				ToolCallID: toolCallID,
				Output:     sseOutput,
			}); err != nil {
				return err
			}
		}
		if emitToolMeta && hasDur {
			if err := emit(datastream.DataChunk{
				Type: "data-tool-meta",
				Data: map[string]any{
					"toolCallId": toolCallID,
					"durationMs": durMs,
				},
			}); err != nil {
				return err
			}
		}
		if autoInfo != nil {
			result.AutoApprovals = append(result.AutoApprovals, *autoInfo)
			if err := emit(datastream.DataChunk{
				Type: "data-approval-auto",
				Data: autoInfo,
			}); err != nil {
				return err
			}
		}
		return nil
	}

	// Assistant message (streaming or non-streaming).
	reasoningPartID := "rsn_" + uuid.NewString()
	reasoningBuf := cappedBuilder{limit: textLimit}
	reasoningStarted := false

	textPartID := "txt_" + uuid.NewString()
	textBuf := cappedBuilder{limit: textLimit}
	textStarted := false

	flushedAssistant := false
	flushAssistant := func() {
		if flushedAssistant {
			return
		}
		flushedAssistant = true
		if textBuf.Len() > 0 || reasoningBuf.Len() > 0 {
			result.Produced = append(result.Produced, RecordedMessage{
				ID:        "msg_" + uuid.NewString(),
				Role:      "assistant",
				Content:   textBuf.String(true),
				Reasoning: reasoningBuf.String(true),
			})
		}
	}
	defer flushAssistant()

	type activeToolCall struct {
		id      string
		name    string
		started bool
		argsBuf cappedBuilder
	}
	toolCallsByKey := make(map[string]*activeToolCall)
	var toolCallOrder []string

	closeReasoning := func() error {
		if reasoningStarted {
			reasoningStarted = false
			return emit(datastream.ReasoningEndChunk{
				Type: "reasoning-end",
				ID:   reasoningPartID,
			})
		}
		return nil
	}

	closeText := func() error {
		if textStarted {
			textStarted = false
			return emit(datastream.TextEndChunk{
				Type: "text-end",
				ID:   textPartID,
			})
		}
		return nil
	}

	processChunk := func(chunk *schema.Message) error {
		if chunk == nil {
			return nil
		}
		if chunk.ResponseMeta != nil && chunk.ResponseMeta.Usage != nil {
			u := chunk.ResponseMeta.Usage
			if u.PromptTokens > 0 {
				result.PromptTokens = u.PromptTokens
			}
			if u.CompletionTokens > 0 {
				result.CompletionTokens = u.CompletionTokens
			}
			if u.TotalTokens > 0 {
				result.TotalTokens = u.TotalTokens
			}
		}

		if chunk.ReasoningContent != "" {
			if !reasoningStarted {
				reasoningStarted = true
				if err := emit(datastream.ReasoningStartChunk{
					Type: "reasoning-start",
					ID:   reasoningPartID,
				}); err != nil {
					return err
				}
			}
			reasoningBuf.WriteString(chunk.ReasoningContent)
			if err := emit(datastream.ReasoningDeltaChunk{
				Type:  "reasoning-delta",
				ID:    reasoningPartID,
				Delta: chunk.ReasoningContent,
			}); err != nil {
				return err
			}
		}

		if chunk.Content != "" {
			if err := closeReasoning(); err != nil {
				return err
			}
			if !textStarted {
				textStarted = true
				if err := emit(datastream.TextStartChunk{
					Type: "text-start",
					ID:   textPartID,
				}); err != nil {
					return err
				}
			}
			textBuf.WriteString(chunk.Content)
			if err := emit(datastream.TextDeltaChunk{
				Type:  "text-delta",
				ID:    textPartID,
				Delta: chunk.Content,
			}); err != nil {
				return err
			}
		}

		for i, tc := range chunk.ToolCalls {
			key := toolCallKey(tc, i)
			active, exists := toolCallsByKey[key]
			if !exists {
				tcID := tc.ID
				if tcID == "" {
					tcID = "call_" + uuid.NewString()
				}
				active = &activeToolCall{id: tcID, name: tc.Function.Name, argsBuf: cappedBuilder{limit: toolArgsLimit}}
				toolCallsByKey[key] = active
				toolCallOrder = append(toolCallOrder, key)
			} else {
				if tc.ID != "" {
					active.id = tc.ID
				}
				if tc.Function.Name != "" {
					active.name = tc.Function.Name
				}
			}
			if !active.started && active.name != "" {
				if err := closeReasoning(); err != nil {
					return err
				}
				if err := closeText(); err != nil {
					return err
				}
				active.started = true
				if err := emit(datastream.ToolInputStartChunk{
					Type:       "tool-input-start",
					ToolCallID: active.id,
					ToolName:   active.name,
				}); err != nil {
					return err
				}
				if active.argsBuf.Len() > 0 {
					if err := emit(datastream.ToolInputDeltaChunk{
						Type:           "tool-input-delta",
						ToolCallID:     active.id,
						InputTextDelta: active.argsBuf.String(false),
					}); err != nil {
						return err
					}
				}
			}
			if tc.Function.Arguments != "" {
				active.argsBuf.WriteString(tc.Function.Arguments)
				if active.started {
					if err := emit(datastream.ToolInputDeltaChunk{
						Type:           "tool-input-delta",
						ToolCallID:     active.id,
						InputTextDelta: tc.Function.Arguments,
					}); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}

	if mv.IsStreaming && mv.MessageStream != nil {
		defer mv.MessageStream.Close()
		for {
			chunk, err := mv.MessageStream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return err
			}
			if err := processChunk(chunk); err != nil {
				return err
			}
		}
	} else if mv.Message != nil {
		if err := processChunk(mv.Message); err != nil {
			return err
		}
	}

	if err := closeReasoning(); err != nil {
		return err
	}
	if err := closeText(); err != nil {
		return err
	}
	for _, key := range toolCallOrder {
		active := toolCallsByKey[key]
		if active.started {
			rawArgs := strings.TrimSpace(active.argsBuf.String(false))
			var parsedInput any = map[string]any{}
			if active.argsBuf.truncated {
				parsedInput = map[string]any{"raw": rawArgs, "truncated": true}
			} else if rawArgs != "" {
				var v any
				if err := json.Unmarshal([]byte(rawArgs), &v); err == nil {
					parsedInput = v
				} else {
					parsedInput = map[string]any{"raw": rawArgs}
				}
			}
			if err := emit(datastream.ToolInputAvailableChunk{
				Type:       "tool-input-available",
				ToolCallID: active.id,
				ToolName:   active.name,
				Input:      parsedInput,
			}); err != nil {
				return err
			}
			if pending != nil {
				pending.add(active.id, active.name, sanitizeArgsWithRedactor(rawArgs, redact))
			}
		}
	}

	flushAssistant()
	return nil
}

func toolCallKey(tc schema.ToolCall, fallbackIdx int) string {
	if tc.Index != nil {
		return fmt.Sprintf("idx:%d", *tc.Index)
	}
	if tc.ID != "" {
		return "id:" + tc.ID
	}
	return fmt.Sprintf("pos:%d", fallbackIdx)
}

// IsNativeOpenAIAudioMIME reports whether mimeType can be encoded as OpenAI input_audio (WAV/MP3).
func IsNativeOpenAIAudioMIME(mimeType string) bool {
	_, _, ok := normalizeOpenAIAudioMIME(mimeType)
	return ok
}

// normalizeOpenAIAudioMIME maps audio MIME types to keys accepted with the matching OpenAI format
// by the pinned eino-ext OpenAI ACL adapter (where "audio/wav" -> "wav" and "audio/mpeg3" -> "mp3",
// avoiding its swapped "audio/mpeg" and "audio/x-wav" entries).
func normalizeOpenAIAudioMIME(mimeType string) (wireMIME, format string, ok bool) {
	base := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	switch base {
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wav", "audio/vnd.wave", "audio/x-pn-wav":
		return "audio/wav", "wav", true
	case "audio/mpeg", "audio/mp3", "audio/mpeg3", "audio/x-mpeg-3":
		return "audio/mpeg3", "mp3", true
	default:
		return "", "", false
	}
}

func toSchemaMessages(in []datastream.UIMessage, supportsVision, supportsAudio bool) []*schema.Message {
	out := make([]*schema.Message, 0, len(in))
	for _, m := range in {
		content := m.TextContent()
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			continue
		case "user":
			files := m.FileParts()
			if len(files) == 0 {
				out = append(out, schema.UserMessage(content))
				continue
			}
			var notes []string
			var mediaParts []schema.MessageInputPart
			for _, f := range files {
				mt := strings.ToLower(strings.TrimSpace(strings.Split(f.MediaType, ";")[0]))
				if mt == "" && strings.HasPrefix(f.URL, "data:") {
					if parsedMT, _, ok := parseBase64DataURLPart("", f.URL); ok {
						mt = strings.ToLower(parsedMT)
					}
				}
				_, isWorkspaceUpload := datastream.ParseAttachmentURL(f.URL)
				switch {
				case strings.HasPrefix(mt, "image/"):
					if supportsVision {
						if imgPart := buildInputImagePart(f.MediaType, f.URL); imgPart != nil {
							mediaParts = append(mediaParts, schema.MessageInputPart{
								Type:  schema.ChatMessagePartTypeImageURL,
								Image: imgPart,
							})
						}
					} else if !isWorkspaceUpload {
						label := f.Filename
						if label == "" {
							label = "image"
						}
						notes = append(notes, fmt.Sprintf("[已附带图片: %s (%s) — 当前模型未开启 SupportsVision]", label, f.MediaType))
					}
				case strings.HasPrefix(mt, "audio/"):
					if supportsAudio {
						if audioPart := buildInputAudioPart(f.MediaType, f.URL); audioPart != nil {
							mediaParts = append(mediaParts, schema.MessageInputPart{
								Type:  schema.ChatMessagePartTypeAudioURL,
								Audio: audioPart,
							})
						} else if !isWorkspaceUpload && !IsNativeOpenAIAudioMIME(f.MediaType) && strings.HasPrefix(f.URL, "data:") {
							label := f.Filename
							if label == "" {
								label = "audio"
							}
							notes = append(notes, fmt.Sprintf("[已附带音频: %s (%s) — 当前原生音频通道仅支持 WAV/MP3]", label, f.MediaType))
						}
					} else if !isWorkspaceUpload {
						label := f.Filename
						if label == "" {
							label = "audio"
						}
						notes = append(notes, fmt.Sprintf("[已附带音频: %s (%s) — 当前模型未开启 SupportsAudio]", label, f.MediaType))
					}
				}
			}

			combined := content
			if len(notes) > 0 {
				if combined != "" {
					combined += "\n\n"
				}
				combined += strings.Join(notes, "\n")
			}
			if !supportsVision && !supportsAudio {
				out = append(out, schema.UserMessage(combined))
				continue
			}
			var multi []schema.MessageInputPart
			if combined != "" {
				multi = append(multi, schema.MessageInputPart{
					Type: schema.ChatMessagePartTypeText,
					Text: combined,
				})
			}
			multi = append(multi, mediaParts...)
			if len(multi) == 0 {
				out = append(out, schema.UserMessage(combined))
			} else {
				out = append(out, &schema.Message{
					Role:                  schema.User,
					UserInputMultiContent: multi,
				})
			}
		case "assistant":
			if content != "" {
				out = append(out, schema.AssistantMessage(content, nil))
			}
		case "tool":
			out = append(out, schema.ToolMessage(content, m.ID))
		}
	}
	return out
}

func parseBase64DataURLPart(fallbackMediaType, rawURL string) (mimeType, b64 string, ok bool) {
	if !strings.HasPrefix(rawURL, "data:") {
		return "", "", false
	}
	header, data, found := strings.Cut(strings.TrimPrefix(rawURL, "data:"), ",")
	if !found || !strings.Contains(strings.ToLower(header), ";base64") || strings.TrimSpace(data) == "" {
		return "", "", false
	}
	mt := strings.TrimSpace(strings.Split(header, ";")[0])
	if mt == "" {
		mt = strings.TrimSpace(strings.Split(fallbackMediaType, ";")[0])
	}
	return mt, data, true
}

// buildInputImagePart accepts only server-materialized base64 data URLs.
func buildInputImagePart(mediaType, rawURL string) *schema.MessageInputImage {
	mime, b64, ok := parseBase64DataURLPart(mediaType, rawURL)
	if !ok {
		return nil
	}
	return &schema.MessageInputImage{
		MessagePartCommon: schema.MessagePartCommon{
			Base64Data: &b64,
			MIMEType:   mime,
		},
		Detail: schema.ImageURLDetailAuto,
	}
}

// buildInputAudioPart accepts only server-materialized base64 data URLs in WAV/MP3 formats.
func buildInputAudioPart(mediaType, rawURL string) *schema.MessageInputAudio {
	mime, b64, ok := parseBase64DataURLPart(mediaType, rawURL)
	if !ok {
		return nil
	}
	wireMIME, _, supported := normalizeOpenAIAudioMIME(mime)
	if !supported {
		return nil
	}
	return &schema.MessageInputAudio{
		MessagePartCommon: schema.MessagePartCommon{
			Base64Data: &b64,
			MIMEType:   wireMIME,
		},
	}
}

func formatErrorText(err error) string {
	switch {
	case errors.Is(err, ErrMaxStepsExceeded):
		return "[MAX_STEPS_EXCEEDED] " + err.Error()
	case errors.Is(err, ErrToolConfirmationRequired):
		return "[CONFIRMATION_REQUIRED] " + err.Error()
	case errors.Is(err, ErrToolReadOnlyViolation):
		return "[READ_ONLY_VIOLATION] " + err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "[TIMEOUT] " + err.Error()
	case errors.Is(err, context.Canceled):
		return "[CANCELED] " + err.Error()
	default:
		msg := strings.TrimSpace(err.Error())
		for strings.HasPrefix(msg, "[NodeRunError]") {
			msg = strings.TrimSpace(strings.TrimPrefix(msg, "[NodeRunError]"))
		}
		if idx := strings.Index(msg, "\n------------------------\nnode path:"); idx >= 0 {
			msg = strings.TrimSpace(msg[:idx])
		} else if idx := strings.Index(msg, "\nnode path:"); idx >= 0 {
			msg = strings.TrimSpace(msg[:idx])
		}
		switch {
		case strings.Contains(msg, "status code: 502"):
			return "上游模型网关暂时不可用（HTTP 502），请稍后重试"
		case strings.Contains(msg, "status code: 503"):
			return "上游模型服务暂时不可用（HTTP 503），请稍后重试"
		case strings.Contains(msg, "status code: 504"):
			return "上游模型网关响应超时（HTTP 504），请稍后重试"
		case strings.Contains(msg, "status code: 429"):
			return "上游模型请求过于频繁（HTTP 429），请稍后重试"
		case strings.Contains(msg, "status code: 401"):
			return "上游模型鉴权失败（HTTP 401），请检查 API Key 配置"
		case strings.Contains(msg, "status code: 403"):
			return "上游模型访问被拒绝（HTTP 403），请检查模型权限配置"
		case strings.Contains(msg, "status code: 500"):
			return "上游模型服务内部错误（HTTP 500），请稍后重试"
		}
		return msg
	}
}
