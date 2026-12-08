package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/SummerTea/agentkit/internal/builtin"

	"github.com/cloudwego/eino/schema"
)

// InterruptKind identifies what kind of human interaction an interrupted run awaits.
type InterruptKind string

const (
	// InterruptKindApproval pauses execution for operator Approve / Reject confirmation.
	InterruptKindApproval InterruptKind = "approval"
	// InterruptKindForm pauses execution for structured user input via FormSpec.
	InterruptKindForm InterruptKind = "form"
)

// ApprovalMode constants inside internal/engine (mirrored by root agentkit).
const (
	ApprovalModeAuto   = "auto"
	ApprovalModeYolo   = "yolo"
	ApprovalModeStrict = "strict"
)

// FormField mirrors builtin.FormField.
type FormField = builtin.FormField

// FormSpec mirrors builtin.FormSpec.
type FormSpec = builtin.FormSpec

// InterruptRequest describes one root-cause pending interrupt returned to callers and UI.
type InterruptRequest struct {
	InterruptID string        `json:"interruptId"`
	Kind        InterruptKind `json:"kind"`
	ToolCallID  string        `json:"toolCallId,omitempty"`
	ToolName    string        `json:"toolName"`
	ToolDesc    string        `json:"toolDesc,omitempty"`
	Arguments   string        `json:"arguments,omitempty"`
	Reason      string        `json:"reason,omitempty"`
	RiskLevel   string        `json:"riskLevel,omitempty"`
	Form        *FormSpec     `json:"form,omitempty"`
}

// InterruptState is persisted via Eino StatefulInterrupt in CheckPointStore.
type InterruptState struct {
	Request   InterruptRequest
	Arguments string
}

// ResumeDecision supplies the human operator's decision for a pending InterruptRequest.
type ResumeDecision struct {
	Approved bool           `json:"approved"`
	Comment  string         `json:"comment,omitempty"`
	FormData map[string]any `json:"formData,omitempty"`
}

// InterruptedResult describes a paused agent execution waiting on one or more interrupts.
type InterruptedResult struct {
	CheckpointID string             `json:"checkpointId"`
	Requests     []InterruptRequest `json:"requests"`
}

// ApprovalJudgeInput captures context passed to the ApprovalModeAuto risk judge.
type ApprovalJudgeInput struct {
	SessionID   string
	UserIntent  string
	ToolName    string
	Description string
	Arguments   string
	ReadOnly    bool
}

// ApprovalJudgeResult captures the outcome of the ApprovalModeAuto risk check.
type ApprovalJudgeResult struct {
	RequireHuman bool   `json:"requireHuman"`
	Reason       string `json:"reason"`
	RiskLevel    string `json:"riskLevel,omitempty"`
}

// ApprovalJudgeFunc evaluates whether a RequireConfirm tool invocation requires human confirmation.
type ApprovalJudgeFunc func(ctx context.Context, in ApprovalJudgeInput) (ApprovalJudgeResult, error)

// AutoApprovalInfo records a RequireConfirm tool invocation auto-approved by ApprovalModeAuto or YOLO.
type AutoApprovalInfo struct {
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	Mode       string `json:"mode"`
	RiskLevel  string `json:"riskLevel,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

func init() {
	schema.RegisterName[InterruptRequest]("agentkit_interrupt_request")
	schema.RegisterName[InterruptState]("agentkit_interrupt_state")
	schema.RegisterName[ResumeDecision]("agentkit_resume_decision")
	schema.RegisterName[FormSpec]("agentkit_form_spec")
	schema.RegisterName[FormField]("agentkit_form_field")
	schema.RegisterName[[]FormField]("agentkit_form_field_slice")
}

// JudgeApproval runs the lightweight sidecar LLM check used by ApprovalModeAuto.
// Failures, timeouts, or malformed model outputs fail closed (RequireHuman=true).
func (e *Engine) JudgeApproval(ctx context.Context, in ApprovalJudgeInput) (ApprovalJudgeResult, error) {
	if e == nil {
		return ApprovalJudgeResult{RequireHuman: true, RiskLevel: "high", Reason: "engine not initialized"}, nil
	}
	targetModel := e.judgeModel
	if targetModel == nil {
		targetModel = e.summaryModel
	}
	if targetModel == nil {
		targetModel = e.chatModel
	}
	if targetModel == nil {
		return ApprovalJudgeResult{RequireHuman: true, RiskLevel: "high", Reason: "no model configured for auto approval judge"}, nil
	}

	timeout := e.judgeTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	judgeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argsPreview := TruncateUTF8(strings.TrimSpace(in.Arguments), 2048)
	if argsPreview == "" {
		argsPreview = "{}"
	}
	intent := TruncateUTF8(strings.TrimSpace(in.UserIntent), 512)
	if intent == "" {
		intent = "(not provided)"
	}

	const systemInstruction = `You are a security gatekeeper deciding whether an AI agent's tool call requires explicit human operator confirmation before execution.
Respond ONLY with a single JSON object (no markdown commentary) with this schema:
{"requireHuman": boolean, "riskLevel": "low"|"medium"|"high", "reason": "concise 1-sentence reason"}

Decision rules:
- Set requireHuman = false ONLY when the operation has minimal blast radius, is clearly scoped to the user's explicit request, is non-destructive / easily reversible, and poses low operational/security risk (e.g. reading logs/status, creating a benign draft file inside a workspace, safe diagnostics).
- Set requireHuman = true whenever the invocation deletes/overwrites critical files, alters system/network/database/production config, executes arbitrary shell pipelines with side effects, restarts/stops processes, accesses secrets/credentials, or has broad/unclear impact.
- If uncertain, ALWAYS set requireHuman = true.`

	userPayload := fmt.Sprintf(
		"User Intent: %s\nTool Name: %s\nReadOnly Flag: %v\nTool Description: %s\nArguments JSON:\n%s",
		intent,
		in.ToolName,
		in.ReadOnly,
		TruncateUTF8(strings.TrimSpace(in.Description), 400),
		argsPreview,
	)

	resp, err := targetModel.Generate(judgeCtx, []*schema.Message{
		schema.SystemMessage(systemInstruction),
		schema.UserMessage(userPayload),
	})
	if err != nil {
		return ApprovalJudgeResult{
			RequireHuman: true,
			RiskLevel:    "medium",
			Reason:       fmt.Sprintf("sidecar judge error (defaulting to human review): %v", err),
		}, err
	}

	raw := ""
	if resp != nil {
		raw = strings.TrimSpace(resp.Content)
	}
	parsed, perr := parseJudgeResult(raw)
	if perr != nil {
		return ApprovalJudgeResult{
			RequireHuman: true,
			RiskLevel:    "medium",
			Reason:       fmt.Sprintf("unparseable judge output (defaulting to human review): %v", perr),
		}, perr
	}
	return parsed, nil
}

func parseJudgeResult(raw string) (ApprovalJudgeResult, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ApprovalJudgeResult{}, fmt.Errorf("empty response")
	}
	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	if start < 0 || end <= start {
		return ApprovalJudgeResult{}, fmt.Errorf("missing JSON object in %q", TruncateUTF8(cleaned, 120))
	}
	var res ApprovalJudgeResult
	if err := json.Unmarshal([]byte(cleaned[start:end+1]), &res); err != nil {
		return ApprovalJudgeResult{}, err
	}
	switch strings.ToLower(strings.TrimSpace(res.RiskLevel)) {
	case "low", "medium", "high":
		res.RiskLevel = strings.ToLower(strings.TrimSpace(res.RiskLevel))
	default:
		if res.RequireHuman {
			res.RiskLevel = "medium"
		} else {
			res.RiskLevel = "low"
		}
	}
	res.Reason = strings.TrimSpace(res.Reason)
	if res.Reason == "" {
		if res.RequireHuman {
			res.Reason = "flagged for explicit operator confirmation"
		} else {
			res.Reason = "assessed as low-risk operation"
		}
	}
	return res, nil
}
