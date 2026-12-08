package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SummerTea/agentkit/internal/builtin"
	"github.com/SummerTea/agentkit/internal/datastream"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type memCheckpointStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemCheckpointStore() *memCheckpointStore {
	return &memCheckpointStore{data: make(map[string][]byte)}
}

func (m *memCheckpointStore) Get(_ context.Context, checkpointID string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[checkpointID]
	if !ok {
		return nil, false, nil
	}
	copied := append([]byte(nil), b...)
	return copied, true, nil
}

func (m *memCheckpointStore) Set(_ context.Context, checkpointID string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[checkpointID] = append([]byte(nil), data...)
	return nil
}

type errJudgeModel struct {
	err error
}

func (m *errJudgeModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	return nil, m.err
}

func (m *errJudgeModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, m.err
}

func (m *errJudgeModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

type recordingConfirmTool struct {
	mu       sync.Mutex
	name     string
	readOnly bool
	calls    []string
}

func (t *recordingConfirmTool) Name() string                      { return t.name }
func (t *recordingConfirmTool) Description() string               { return "mutating operational tool" }
func (t *recordingConfirmTool) ParametersSchema() json.RawMessage { return nil }
func (t *recordingConfirmTool) ReadOnly() bool                    { return t.readOnly }
func (t *recordingConfirmTool) RequireConfirm() bool              { return true }
func (t *recordingConfirmTool) Execute(_ context.Context, args json.RawMessage) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, string(args))
	return `{"ok":true,"executed":true}`, nil
}

func (t *recordingConfirmTool) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.calls)
}

func toolCallMockTurn(id, name, args string) []*schema.Message {
	idx0 := 0
	return []*schema.Message{
		{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{
				{
					Index: &idx0,
					ID:    id,
					Type:  "function",
					Function: schema.FunctionCall{
						Name:      name,
						Arguments: args,
					},
				},
			},
		},
	}
}

func TestHITLAutoModeApproveAndPause(t *testing.T) {
	cp := newMemCheckpointStore()

	// Case 1: Judge approves low-risk operation -> executes directly and emits data-approval-auto.
	lowTool := &recordingConfirmTool{name: "restart_preview"}
	chatMock := &mockChatModel{
		turns: [][]*schema.Message{
			toolCallMockTurn("call_auto_ok", "restart_preview", `{"target":"sandbox"}`),
			{schema.AssistantMessage("Preview restarted automatically.", nil)},
		},
	}
	judgeLow := &mockChatModel{
		turns: [][]*schema.Message{
			{schema.AssistantMessage("```json\n{\"requireHuman\":false,\"riskLevel\":\"low\",\"reason\":\"sandbox restart is reversible\"}\n```", nil)},
		},
	}

	var autoChunks int
	res, err := NewWithModels(chatMock, judgeLow).RunStream(context.Background(), RunRequest{
		AgentName:       "hitl-auto",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"restart sandbox preview"`)}},
		Tools:           []ToolSpec{lowTool},
		CheckpointStore: cp,
		Guardrails: GuardrailOptions{
			MaxSteps:     4,
			ApprovalMode: ApprovalModeAuto,
		},
	}, func(ch datastream.Chunk) error {
		if dc, ok := ch.(datastream.DataChunk); ok && dc.Type == "data-approval-auto" {
			autoChunks++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunStream auto low-risk error: %v", err)
	}
	if res.Interrupted != nil || lowTool.count() != 1 || autoChunks != 1 || len(res.AutoApprovals) != 1 {
		t.Fatalf("expected direct auto approval, got interrupted=%v calls=%d autoChunks=%d", res.Interrupted, lowTool.count(), autoChunks)
	}

	// Case 2: Judge requires human confirmation -> pauses with finishReason="interrupted", then resume Approved.
	prodTool := &recordingConfirmTool{name: "drop_table"}
	chatHigh := &mockChatModel{
		turns: [][]*schema.Message{
			toolCallMockTurn("call_high", "drop_table", `{"table":"users"}`),
			{schema.AssistantMessage("Table dropped after approval.", nil)},
		},
	}
	judgeHigh := &mockChatModel{
		turns: [][]*schema.Message{
			{schema.AssistantMessage(`{"requireHuman":true,"riskLevel":"high","reason":"destructive production table drop"}`, nil)},
		},
	}

	var finishReason string
	var gotInterruptChunk bool
	eng := NewWithModels(chatHigh, judgeHigh)
	resPaused, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:       "hitl-auto-high",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"drop users"`)}},
		Tools:           []ToolSpec{prodTool},
		CheckpointStore: cp,
		Guardrails: GuardrailOptions{
			MaxSteps:     4,
			ApprovalMode: ApprovalModeAuto,
		},
	}, func(ch datastream.Chunk) error {
		if dc, ok := ch.(datastream.DataChunk); ok && dc.Type == "data-interrupt" {
			gotInterruptChunk = true
		}
		if fin, ok := ch.(datastream.FinishChunk); ok {
			finishReason = fin.FinishReason
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunStream pause error: %v", err)
	}
	if !gotInterruptChunk || finishReason != "interrupted" || resPaused.Interrupted == nil || len(resPaused.Interrupted.Requests) != 1 {
		t.Fatalf("expected interrupted stream, got chunk=%v reason=%q res=%+v", gotInterruptChunk, finishReason, resPaused.Interrupted)
	}
	if prodTool.count() != 0 {
		t.Fatal("tool must not execute before human approval")
	}

	req0 := resPaused.Interrupted.Requests[0]
	if req0.Kind != InterruptKindApproval || req0.RiskLevel != "high" {
		t.Fatalf("unexpected interrupt request: %+v", req0)
	}

	resResumed, err := eng.ResumeStream(context.Background(), ResumeRunRequest{
		AgentName:       "hitl-auto-high",
		CheckpointID:    resPaused.Interrupted.CheckpointID,
		CheckpointStore: cp,
		Tools:           []ToolSpec{prodTool},
		Guardrails:      GuardrailOptions{MaxSteps: 4, ApprovalMode: ApprovalModeAuto},
		Decisions: map[string]ResumeDecision{
			req0.InterruptID: {Approved: true, Comment: "verified backup"},
		},
	}, func(datastream.Chunk) error { return nil })
	if err != nil {
		t.Fatalf("ResumeStream approved error: %v", err)
	}
	if resResumed.Interrupted != nil || prodTool.count() != 1 {
		t.Fatalf("expected resumed execution, interrupted=%v calls=%d", resResumed.Interrupted, prodTool.count())
	}

	// Case 3: Resume Rejected skips tool execution cleanly.
	rejectTool := &recordingConfirmTool{name: "drop_table"}
	chatRej := &mockChatModel{
		turns: [][]*schema.Message{
			toolCallMockTurn("call_rej", "drop_table", `{"table":"orders"}`),
			{schema.AssistantMessage("Understood, I cancelled the table drop.", nil)},
		},
	}
	engRej := NewWithModels(chatRej, judgeHigh)
	pausedRej, err := engRej.RunStream(context.Background(), RunRequest{
		AgentName:       "hitl-rej",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"drop orders"`)}},
		Tools:           []ToolSpec{rejectTool},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 4, ApprovalMode: ApprovalModeAuto},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || pausedRej.Interrupted == nil {
		t.Fatalf("expected interrupt before reject test: err=%v", err)
	}
	resRej, err := engRej.ResumeStream(context.Background(), ResumeRunRequest{
		AgentName:       "hitl-rej",
		CheckpointID:    pausedRej.Interrupted.CheckpointID,
		CheckpointStore: cp,
		Tools:           []ToolSpec{rejectTool},
		Guardrails:      GuardrailOptions{MaxSteps: 4, ApprovalMode: ApprovalModeAuto},
		Decisions: map[string]ResumeDecision{
			pausedRej.Interrupted.Requests[0].InterruptID: {Approved: false, Comment: "too risky"},
		},
	}, func(datastream.Chunk) error { return nil })
	if err != nil {
		t.Fatalf("ResumeStream rejected error: %v", err)
	}
	if rejectTool.count() != 0 {
		t.Fatal("rejected tool must NOT execute")
	}
	if len(resRej.Produced) == 0 || !strings.Contains(resRej.Produced[0].Content, `"rejected"`) {
		t.Fatalf("expected graceful rejected status tool message, got %+v", resRej.Produced)
	}
}

func TestHITLAutoModeFailClosed(t *testing.T) {
	cp := newMemCheckpointStore()

	// Judge error must fail closed to human approval.
	tl := &recordingConfirmTool{name: "deploy"}
	chatMock := &mockChatModel{turns: [][]*schema.Message{toolCallMockTurn("c1", "deploy", `{}`)}}
	res, err := NewWithModels(chatMock, &errJudgeModel{err: errors.New("upstream 503")}).RunStream(context.Background(), RunRequest{
		AgentName:       "failclosed-err",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"deploy"`)}},
		Tools:           []ToolSpec{tl},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeAuto},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || res.Interrupted == nil || tl.count() != 0 {
		t.Fatalf("expected fail-closed interrupt on judge error, err=%v int=%v calls=%d", err, res.Interrupted, tl.count())
	}

	// Malformed JSON from judge must fail closed too.
	badJSONJudge := &mockChatModel{turns: [][]*schema.Message{{schema.AssistantMessage("not json at all", nil)}}}
	res2, err := NewWithModels(chatMock, badJSONJudge).RunStream(context.Background(), RunRequest{
		AgentName:       "failclosed-json",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"deploy"`)}},
		Tools:           []ToolSpec{tl},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeAuto},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || res2.Interrupted == nil || tl.count() != 0 {
		t.Fatalf("expected fail-closed interrupt on malformed judge output, err=%v int=%v calls=%d", err, res2.Interrupted, tl.count())
	}
}

func TestHITLYoloAndStrictModes(t *testing.T) {
	cp := newMemCheckpointStore()

	// YOLO bypasses RequireConfirm tool, still obeys ReadOnlyMode, still pauses for ask_user.
	mutTool := &recordingConfirmTool{name: "exec_cmd", readOnly: false}
	chatYolo := &mockChatModel{
		turns: [][]*schema.Message{
			toolCallMockTurn("c_yolo", "exec_cmd", `{"cmd":"ls"}`),
			{schema.AssistantMessage("Done in YOLO mode.", nil)},
		},
	}
	resYolo, err := NewWithModel(chatYolo).RunStream(context.Background(), RunRequest{
		AgentName:       "yolo",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"run ls"`)}},
		Tools:           []ToolSpec{mutTool},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeYolo},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || resYolo.Interrupted != nil || mutTool.count() != 1 || len(resYolo.AutoApprovals) != 1 || resYolo.AutoApprovals[0].Mode != ApprovalModeYolo {
		t.Fatalf("YOLO bypass failed: err=%v int=%v calls=%d auto=%+v", err, resYolo.Interrupted, mutTool.count(), resYolo.AutoApprovals)
	}

	// ReadOnlyMode blocks mutating tool even in YOLO mode.
	mutToolRO := &recordingConfirmTool{name: "exec_cmd", readOnly: false}
	_, roErr := NewWithModel(&mockChatModel{
		turns: [][]*schema.Message{toolCallMockTurn("c_ro", "exec_cmd", `{}`)},
	}).RunStream(context.Background(), RunRequest{
		AgentName:       "yolo-ro",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"run"`)}},
		Tools:           []ToolSpec{mutToolRO},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeYolo, ReadOnlyMode: true},
	}, func(datastream.Chunk) error { return nil })
	if !errors.Is(roErr, ErrToolReadOnlyViolation) || mutToolRO.count() != 0 {
		t.Fatalf("expected ReadOnlyMode to override YOLO, got err=%v calls=%d", roErr, mutToolRO.count())
	}

	// ask_user STILL pauses even in YOLO mode.
	formArgs := `{"title":"Confirm Region","fields":[{"name":"region","type":"select","options":["us","eu"],"required":true}]}`
	resFormYolo, err := NewWithModel(&mockChatModel{
		turns: [][]*schema.Message{toolCallMockTurn("c_form_yolo", "ask_user", formArgs)},
	}).RunStream(context.Background(), RunRequest{
		AgentName:       "yolo-form",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"deploy"`)}},
		Tools:           []ToolSpec{builtin.AskUserTool()},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeYolo},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || resFormYolo.Interrupted == nil || resFormYolo.Interrupted.Requests[0].Kind != InterruptKindForm {
		t.Fatalf("expected ask_user form interrupt even in YOLO mode, err=%v int=%+v", err, resFormYolo.Interrupted)
	}

	// Strict mode always interrupts even when JudgeModel would auto-approve.
	strictTool := &recordingConfirmTool{name: "restart_pod"}
	judgeYes := &mockChatModel{turns: [][]*schema.Message{{schema.AssistantMessage(`{"requireHuman":false,"riskLevel":"low","reason":"safe"}`, nil)}}}
	resStrict, err := NewWithModels(&mockChatModel{
		turns: [][]*schema.Message{toolCallMockTurn("c_strict", "restart_pod", `{}`)},
	}, judgeYes).RunStream(context.Background(), RunRequest{
		AgentName:       "strict",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"restart"`)}},
		Tools:           []ToolSpec{strictTool},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeStrict},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || resStrict.Interrupted == nil || strictTool.count() != 0 {
		t.Fatalf("expected strict mode interrupt, err=%v int=%v calls=%d", err, resStrict.Interrupted, strictTool.count())
	}
}

func TestHITLAskUserFormAndChainedInterrupts(t *testing.T) {
	cp := newMemCheckpointStore()

	// Chained interrupts:
	// Turn 1: ask_user with multiselect default ([]string gob check!)
	// Turn 2: after form submit, LLM calls confirm-required deploy_app tool (strict) -> second interrupt!
	// Turn 3: after confirm approve -> final answer!
	formArgs := `{"title":"Release Options","fields":[{"name":"targets","type":"multiselect","options":["api","worker"],"default":["api"],"required":true},{"name":"notes","type":"textarea"}]}`
	deployTool := &recordingConfirmTool{name: "deploy_app"}
	askTool := builtin.AskUserTool()

	chatChain := &mockChatModel{
		turns: [][]*schema.Message{
			toolCallMockTurn("c_ask", "ask_user", formArgs),
			toolCallMockTurn("c_dep", "deploy_app", `{"targets":["api","worker"]}`),
			{schema.AssistantMessage("Deployed targets successfully.", nil)},
		},
	}

	eng := NewWithModel(chatChain)
	step1, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:       "chained",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"release app"`)}},
		Tools:           []ToolSpec{askTool, deployTool},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 6, ApprovalMode: ApprovalModeStrict},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || step1.Interrupted == nil || step1.Interrupted.Requests[0].Kind != InterruptKindForm {
		t.Fatalf("expected initial form interrupt, err=%v int=%+v", err, step1.Interrupted)
	}
	formReq := step1.Interrupted.Requests[0]
	if formReq.Form == nil || len(formReq.Form.Fields) != 2 {
		t.Fatalf("unexpected form spec: %+v", formReq.Form)
	}

	// Resume step 1 with form answers -> should hit second interrupt for deploy_app.
	step2, err := eng.ResumeStream(context.Background(), ResumeRunRequest{
		AgentName:       "chained",
		CheckpointID:    step1.Interrupted.CheckpointID,
		CheckpointStore: cp,
		Tools:           []ToolSpec{askTool, deployTool},
		Guardrails:      GuardrailOptions{MaxSteps: 6, ApprovalMode: ApprovalModeStrict},
		Decisions: map[string]ResumeDecision{
			formReq.InterruptID: {
				Approved: true,
				FormData: map[string]any{"targets": []string{"api", "worker"}, "notes": "canary"},
			},
		},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || step2.Interrupted == nil || step2.Interrupted.Requests[0].Kind != InterruptKindApproval || step2.Interrupted.Requests[0].ToolName != "deploy_app" {
		t.Fatalf("expected chained deploy_app approval interrupt, err=%v int=%+v", err, step2.Interrupted)
	}
	if deployTool.count() != 0 {
		t.Fatal("deploy_app must not run before approval")
	}

	// Resume step 2 approving deploy_app -> completes cleanly!
	step3, err := eng.ResumeStream(context.Background(), ResumeRunRequest{
		AgentName:       "chained",
		CheckpointID:    step2.Interrupted.CheckpointID,
		CheckpointStore: cp,
		Tools:           []ToolSpec{askTool, deployTool},
		Guardrails:      GuardrailOptions{MaxSteps: 6, ApprovalMode: ApprovalModeStrict},
		Decisions: map[string]ResumeDecision{
			step2.Interrupted.Requests[0].InterruptID: {Approved: true},
		},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || step3.Interrupted != nil || deployTool.count() != 1 {
		t.Fatalf("expected final completion after chained resume, err=%v int=%v calls=%d", err, step3.Interrupted, deployTool.count())
	}
}

type recordingExemptTool struct {
	recordingConfirmTool
}

func (r *recordingExemptTool) ExemptAutoApproval(args json.RawMessage) (bool, string) {
	var in struct {
		Safe bool `json:"safe"`
	}
	if err := json.Unmarshal(args, &in); err == nil && in.Safe {
		return true, "statically safe invocation"
	}
	return false, ""
}

func TestHITLArgConfirmExemptAutoModeAndStrictStillInterrupts(t *testing.T) {
	cp := newMemCheckpointStore()
	exemptTool := &recordingExemptTool{recordingConfirmTool: recordingConfirmTool{name: "run_cmd"}}

	judgeCalled := 0
	var judgeAuditCalls int
	chatAuto := &mockChatModel{
		turns: [][]*schema.Message{
			toolCallMockTurn("c_exempt", "run_cmd", `{"safe":true}`),
			{schema.AssistantMessage("Exempt ran without judge.", nil)},
		},
	}
	resAuto, err := NewWithModel(chatAuto).RunStream(context.Background(), RunRequest{
		AgentName:       "exempt-auto",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"check"`)}},
		Tools:           []ToolSpec{exemptTool},
		CheckpointStore: cp,
		Guardrails: GuardrailOptions{
			MaxSteps:     3,
			ApprovalMode: ApprovalModeAuto,
			JudgeApproval: func(context.Context, ApprovalJudgeInput) (ApprovalJudgeResult, error) {
				judgeCalled++
				return ApprovalJudgeResult{RequireHuman: true, RiskLevel: "high"}, nil
			},
			OnJudgeAudit: func(context.Context, string, string, ApprovalJudgeResult, error, time.Duration) {
				judgeAuditCalls++
			},
		},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || resAuto.Interrupted != nil || exemptTool.count() != 1 || judgeCalled != 0 || judgeAuditCalls != 0 {
		t.Fatalf("expected exempt tool to bypass judge in auto mode, err=%v int=%v calls=%d judge=%d audit=%d",
			err, resAuto.Interrupted, exemptTool.count(), judgeCalled, judgeAuditCalls)
	}
	if len(resAuto.AutoApprovals) != 1 || resAuto.AutoApprovals[0].Reason != "statically safe invocation" {
		t.Fatalf("expected auto-approval metadata recorded, got %+v", resAuto.AutoApprovals)
	}

	// Same exempt invocation must STILL pause under strict mode.
	strictTool := &recordingExemptTool{recordingConfirmTool: recordingConfirmTool{name: "run_cmd"}}
	resStrict, err := NewWithModel(&mockChatModel{
		turns: [][]*schema.Message{toolCallMockTurn("c_strict_ex", "run_cmd", `{"safe":true}`)},
	}).RunStream(context.Background(), RunRequest{
		AgentName:       "exempt-strict",
		Messages:        []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"check"`)}},
		Tools:           []ToolSpec{strictTool},
		CheckpointStore: cp,
		Guardrails:      GuardrailOptions{MaxSteps: 3, ApprovalMode: ApprovalModeStrict},
	}, func(datastream.Chunk) error { return nil })
	if err != nil || resStrict.Interrupted == nil || strictTool.count() != 0 {
		t.Fatalf("expected strict mode to interrupt exempt tool, err=%v int=%v calls=%d",
			err, resStrict.Interrupted, strictTool.count())
	}
}
