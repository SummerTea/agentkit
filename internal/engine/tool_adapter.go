package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

var (
	// ErrMaxStepsExceeded is returned when tool execution exceeds the configured per-run step budget.
	ErrMaxStepsExceeded = errors.New("agentkit: maximum tool steps exceeded")
	// ErrToolReadOnlyViolation is returned when a non-read-only tool is invoked while ReadOnlyMode is enabled.
	ErrToolReadOnlyViolation = errors.New("agentkit: tool blocked by read-only mode")
	// ErrToolConfirmationRequired is returned in V1 when a tool marked RequireConfirm() is invoked
	// without AllowConfirmRequiredTools enabled.
	ErrToolConfirmationRequired = errors.New("agentkit: tool requires human confirmation (reserved for Phase 2)")
)

// ToolSpec mirrors agentkit.Tool inside internal/engine to avoid circular imports.
type ToolSpec interface {
	Name() string
	Description() string
	ParametersSchema() json.RawMessage
	ReadOnly() bool
	RequireConfirm() bool
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// GuardrailOptions configures per-run tool safety limits and hooks.
type GuardrailOptions struct {
	MaxSteps                  int
	ToolTimeout               time.Duration
	MaxToolOutputBytes        int
	ReadOnlyMode              bool
	AllowConfirmRequiredTools bool
	Redact                    func(string) string
	OnAudit                   func(ctx context.Context, toolName, status string, dur time.Duration, errMsg string)
}

type guardedTool struct {
	spec       ToolSpec
	guard      GuardrailOptions
	stepBudget *atomic.Int64
}

var _ tool.InvokableTool = (*guardedTool)(nil)

func newGuardedTool(spec ToolSpec, guard GuardrailOptions, stepBudget *atomic.Int64) *guardedTool {
	return &guardedTool{
		spec:       spec,
		guard:      guard,
		stepBudget: stepBudget,
	}
}

func (g *guardedTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	info := &schema.ToolInfo{
		Name: g.spec.Name(),
		Desc: g.spec.Description(),
	}
	raw := g.spec.ParametersSchema()
	if len(raw) > 0 && string(raw) != "null" {
		var js jsonschema.Schema
		if err := json.Unmarshal(raw, &js); err != nil {
			return nil, fmt.Errorf("engine: invalid JSON schema for tool %q: %w", g.spec.Name(), err)
		}
		info.ParamsOneOf = schema.NewParamsOneOfByJSONSchema(&js)
	}
	return info, nil
}

func (g *guardedTool) InvokableRun(ctx context.Context, argumentsInJSON string, _ ...tool.Option) (string, error) {
	start := time.Now()

	// Phase 1 security policy: fail-closed on RequireConfirm tools unless explicitly allowed.
	if g.spec.RequireConfirm() && !g.guard.AllowConfirmRequiredTools {
		g.audit(ctx, "denied", time.Since(start), ErrToolConfirmationRequired.Error())
		return "", ErrToolConfirmationRequired
	}
	if g.guard.ReadOnlyMode && !g.spec.ReadOnly() {
		g.audit(ctx, "denied", time.Since(start), ErrToolReadOnlyViolation.Error())
		return "", ErrToolReadOnlyViolation
	}

	if g.guard.MaxSteps > 0 && g.stepBudget != nil {
		used := g.stepBudget.Add(1)
		if int(used) > g.guard.MaxSteps {
			g.audit(ctx, "denied", time.Since(start), ErrMaxStepsExceeded.Error())
			return "", ErrMaxStepsExceeded
		}
	}

	runCtx := ctx
	var cancel context.CancelFunc
	if g.guard.ToolTimeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, g.guard.ToolTimeout)
		defer cancel()
	}

	args := json.RawMessage(argumentsInJSON)
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}

	out, err := g.spec.Execute(runCtx, args)
	if err != nil {
		g.audit(ctx, "error", time.Since(start), err.Error())
		return "", err
	}

	// Mandatory redaction BEFORE truncation and BEFORE returning to LLM or storage.
	if g.guard.Redact != nil {
		out = g.guard.Redact(out)
	}

	status := "ok"
	if g.guard.MaxToolOutputBytes > 0 && len(out) > g.guard.MaxToolOutputBytes {
		out = TruncateUTF8(out, g.guard.MaxToolOutputBytes)
		status = "truncated"
	}

	g.audit(ctx, status, time.Since(start), "")
	return out, nil
}

func (g *guardedTool) audit(ctx context.Context, status string, dur time.Duration, errMsg string) {
	if g.guard.OnAudit != nil {
		g.guard.OnAudit(ctx, g.spec.Name(), status, dur, errMsg)
	}
}

const truncationSuffix = "\n...[truncated]"

// TruncateUTF8 truncates s so the total byte length is <= maxBytes without splitting a UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncationSuffix) {
		return s[:maxBytes]
	}
	limit := maxBytes - len(truncationSuffix)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + truncationSuffix
}
