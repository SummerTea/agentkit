package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/SummerTea/agentkit/internal/datastream"

	"github.com/cloudwego/eino/schema"
)

type policyStubTool struct {
	name           string
	readOnly       bool
	requireConfirm bool
	called         bool
}

func (p *policyStubTool) Name() string                      { return p.name }
func (p *policyStubTool) Description() string               { return "policy test tool" }
func (p *policyStubTool) ParametersSchema() json.RawMessage { return nil }
func (p *policyStubTool) ReadOnly() bool                    { return p.readOnly }
func (p *policyStubTool) RequireConfirm() bool              { return p.requireConfirm }
func (p *policyStubTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	p.called = true
	return "executed", nil
}

func TestEngineBlocksConfirmRequiredAndWriteTools(t *testing.T) {
	idx0 := 0
	makeMock := func(toolName string) *mockChatModel {
		return &mockChatModel{
			turns: [][]*schema.Message{
				{
					{
						Role: schema.Assistant,
						ToolCalls: []schema.ToolCall{
							{
								Index:    &idx0,
								ID:       "call_policy",
								Type:     "function",
								Function: schema.FunctionCall{Name: toolName, Arguments: `{}`},
							},
						},
					},
				},
			},
		}
	}

	confirmTool := &policyStubTool{name: "restart_pod", readOnly: false, requireConfirm: true}
	var gotErrText string
	_, err := NewWithModel(makeMock("restart_pod")).RunStream(context.Background(), RunRequest{
		AgentName: "policy-agent",
		Messages:  []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"restart"`)}},
		Tools:     []ToolSpec{confirmTool},
		Guardrails: GuardrailOptions{
			MaxSteps:     3,
			ApprovalMode: ApprovalModeStrict,
		},
	}, func(ch datastream.Chunk) error {
		if ec, ok := ch.(datastream.ErrorChunk); ok {
			gotErrText = ec.ErrorText
		}
		return nil
	})
	if !errors.Is(err, ErrToolConfirmationRequired) {
		t.Fatalf("expected ErrToolConfirmationRequired, got %v", err)
	}
	if confirmTool.called {
		t.Fatal("confirm-required tool must not execute without a CheckpointStore in strict mode")
	}
	if !strings.Contains(gotErrText, "CONFIRMATION_REQUIRED") {
		t.Fatalf("expected CONFIRMATION_REQUIRED error chunk, got %q", gotErrText)
	}

	writeTool := &policyStubTool{name: "mutate_cfg", readOnly: false, requireConfirm: false}
	gotErrText = ""
	_, err = NewWithModel(makeMock("mutate_cfg")).RunStream(context.Background(), RunRequest{
		AgentName: "ro-agent",
		Messages:  []datastream.UIMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"mutate"`)}},
		Tools:     []ToolSpec{writeTool},
		Guardrails: GuardrailOptions{
			MaxSteps:     3,
			ReadOnlyMode: true,
		},
	}, func(ch datastream.Chunk) error {
		if ec, ok := ch.(datastream.ErrorChunk); ok {
			gotErrText = ec.ErrorText
		}
		return nil
	})
	if !errors.Is(err, ErrToolReadOnlyViolation) {
		t.Fatalf("expected ErrToolReadOnlyViolation, got %v", err)
	}
	if writeTool.called {
		t.Fatal("write tool must not execute in ReadOnlyMode")
	}
	if !strings.Contains(gotErrText, "READ_ONLY_VIOLATION") {
		t.Fatalf("expected READ_ONLY_VIOLATION error chunk, got %q", gotErrText)
	}
}
