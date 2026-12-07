package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"agentkit/internal/agui"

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

	// Case 1: RequireConfirm() == true is blocked by default in V1.
	confirmTool := &policyStubTool{name: "restart_pod", readOnly: false, requireConfirm: true}
	var gotCode string
	_, err := NewWithModel(makeMock("restart_pod")).RunStream(context.Background(), RunRequest{
		AgentName: "policy-agent",
		Messages:  []agui.InputMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"restart"`)}},
		Tools:     []ToolSpec{confirmTool},
		Guardrails: GuardrailOptions{
			MaxSteps:                  3,
			AllowConfirmRequiredTools: false,
		},
	}, func(ev agui.Event) error {
		if re, ok := ev.(agui.RunErrorEvent); ok {
			gotCode = re.Code
		}
		return nil
	})
	if !errors.Is(err, ErrToolConfirmationRequired) {
		t.Fatalf("expected ErrToolConfirmationRequired, got %v", err)
	}
	if confirmTool.called {
		t.Fatal("confirm-required tool must not execute when AllowConfirmRequiredTools=false")
	}
	if gotCode != "CONFIRMATION_REQUIRED" {
		t.Fatalf("expected RUN_ERROR code CONFIRMATION_REQUIRED, got %q", gotCode)
	}

	// Case 2: ReadOnlyMode blocks non-read-only tools even if RequireConfirm()==false.
	writeTool := &policyStubTool{name: "mutate_cfg", readOnly: false, requireConfirm: false}
	gotCode = ""
	_, err = NewWithModel(makeMock("mutate_cfg")).RunStream(context.Background(), RunRequest{
		AgentName: "ro-agent",
		Messages:  []agui.InputMessage{{ID: "u1", Role: "user", Content: json.RawMessage(`"mutate"`)}},
		Tools:     []ToolSpec{writeTool},
		Guardrails: GuardrailOptions{
			MaxSteps:     3,
			ReadOnlyMode: true,
		},
	}, func(ev agui.Event) error {
		if re, ok := ev.(agui.RunErrorEvent); ok {
			gotCode = re.Code
		}
		return nil
	})
	if !errors.Is(err, ErrToolReadOnlyViolation) {
		t.Fatalf("expected ErrToolReadOnlyViolation, got %v", err)
	}
	if writeTool.called {
		t.Fatal("write tool must not execute in ReadOnlyMode")
	}
	if gotCode != "READ_ONLY_VIOLATION" {
		t.Fatalf("expected RUN_ERROR code READ_ONLY_VIOLATION, got %q", gotCode)
	}
}
