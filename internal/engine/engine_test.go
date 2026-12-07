package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"agentkit/internal/agui"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type mockChatModel struct {
	mu           sync.Mutex
	turns        [][]*schema.Message
	callCount    int
	seenMessages [][]*schema.Message
}

func (m *mockChatModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seenMessages = append(m.seenMessages, append([]*schema.Message(nil), input...))
	idx := m.callCount
	m.callCount++
	if idx >= len(m.turns) {
		idx = len(m.turns) - 1
	}
	chunks := m.turns[idx]
	if len(chunks) == 0 {
		return schema.AssistantMessage("", nil), nil
	}
	return chunks[0], nil
}

func (m *mockChatModel) Stream(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	m.mu.Lock()
	m.seenMessages = append(m.seenMessages, append([]*schema.Message(nil), input...))
	idx := m.callCount
	m.callCount++
	if idx >= len(m.turns) {
		idx = len(m.turns) - 1
	}
	chunks := m.turns[idx]
	m.mu.Unlock()

	sr, sw := schema.Pipe[*schema.Message](len(chunks) + 1)
	go func() {
		defer sw.Close()
		for _, ch := range chunks {
			sw.Send(ch, nil)
		}
	}()
	return sr, nil
}

func (m *mockChatModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

type stubTool struct {
	name   string
	desc   string
	schema json.RawMessage
	exec   func(ctx context.Context, args json.RawMessage) (string, error)
}

func (s *stubTool) Name() string                      { return s.name }
func (s *stubTool) Description() string               { return s.desc }
func (s *stubTool) ParametersSchema() json.RawMessage { return s.schema }
func (s *stubTool) ReadOnly() bool                    { return true }
func (s *stubTool) RequireConfirm() bool              { return false }
func (s *stubTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return s.exec(ctx, args)
}

func TestEngineAGUIEventMappingRedactionAndTruncation(t *testing.T) {
	idx0 := 0
	mock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index: &idx0,
							ID:    "call_1",
							Type:  "function",
							Function: schema.FunctionCall{
								Name:      "inspect_secret",
								Arguments: `{"target":"db"}`,
							},
						},
					},
				},
			},
			{
				{Role: schema.Assistant, Content: "Checked "},
				{Role: schema.Assistant, Content: "safely."},
			},
		},
	}

	eng := NewWithModel(mock)
	var events []agui.Event

	res, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:    "test-agent",
		SystemPrompt: "You are a test agent.",
		ThreadID:     "t-1",
		RunID:        "r-1",
		Messages: []agui.InputMessage{
			{ID: "u-1", Role: "user", Content: json.RawMessage(`"inspect db"`)},
		},
		Tools: []ToolSpec{
			&stubTool{
				name:   "inspect_secret",
				desc:   "Returns secret and long text",
				schema: json.RawMessage(`{"type":"object","properties":{"target":{"type":"string"}}}`),
				exec: func(_ context.Context, _ json.RawMessage) (string, error) {
					return "token=sk-secret_1234567890abcdef " + strings.Repeat("日志内容", 40), nil
				},
			},
		},
		Guardrails: GuardrailOptions{
			MaxSteps:           4,
			ToolTimeout:        2 * time.Second,
			MaxToolOutputBytes: 90,
			Redact: func(s string) string {
				return strings.ReplaceAll(s, "sk-secret_1234567890abcdef", "[REDACTED]")
			},
		},
	}, func(ev agui.Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("RunStream failed: %v", err)
	}

	// Verify expected AG-UI event sequence.
	var types []string
	var toolResultContent string
	for _, ev := range events {
		b, _ := json.Marshal(ev)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		types = append(types, m["type"].(string))
		if m["type"] == agui.EventToolCallResult {
			toolResultContent = m["content"].(string)
		}
	}

	wantOrder := []string{
		agui.EventRunStarted,
		agui.EventToolCallStart,
		agui.EventToolCallArgs,
		agui.EventToolCallEnd,
		agui.EventToolCallResult,
		agui.EventTextMessageStart,
		agui.EventTextMessageContent,
		agui.EventTextMessageContent,
		agui.EventTextMessageEnd,
		agui.EventRunFinished,
	}
	if len(types) != len(wantOrder) {
		t.Fatalf("unexpected event count: got %v, want %v", types, wantOrder)
	}
	for i := range wantOrder {
		if types[i] != wantOrder[i] {
			t.Fatalf("event[%d]: got %s, want %s (full=%v)", i, types[i], wantOrder[i], types)
		}
	}

	// Verify redaction + UTF-8 safe truncation on tool result.
	if strings.Contains(toolResultContent, "sk-secret_1234567890abcdef") {
		t.Fatalf("secret leaked into TOOL_CALL_RESULT: %q", toolResultContent)
	}
	if !strings.Contains(toolResultContent, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in TOOL_CALL_RESULT: %q", toolResultContent)
	}
	if !strings.HasSuffix(toolResultContent, truncationSuffix) {
		t.Fatalf("expected truncation suffix in TOOL_CALL_RESULT: %q", toolResultContent)
	}
	if len(toolResultContent) > 90 || !utf8.ValidString(toolResultContent) {
		t.Fatalf("invalid truncated output (len=%d, validUTF8=%v): %q", len(toolResultContent), utf8.ValidString(toolResultContent), toolResultContent)
	}

	// Verify what reached the LLM on turn 2 was also redacted.
	if len(mock.seenMessages) < 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(mock.seenMessages))
	}
	for _, msg := range mock.seenMessages[1] {
		if strings.Contains(msg.Content, "sk-secret_1234567890abcdef") {
			t.Fatalf("secret leaked to LLM prompt: %q", msg.Content)
		}
	}

	// Verify produced messages for persistence contain assistant & redacted tool message.
	if len(res.Produced) != 2 {
		t.Fatalf("expected 2 produced messages (tool + assistant), got %d", len(res.Produced))
	}
	if res.Produced[1].Content != "Checked safely." {
		t.Fatalf("unexpected assistant content: %q", res.Produced[1].Content)
	}
}

func TestEngineMaxStepsGuardrail(t *testing.T) {
	idx0 := 0
	// Always requests another tool call to simulate an infinite loop.
	loopMsg := &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{
			{
				Index: &idx0,
				ID:    "call_loop",
				Type:  "function",
				Function: schema.FunctionCall{
					Name:      "noop",
					Arguments: `{}`,
				},
			},
		},
	}
	mock := &mockChatModel{
		turns: [][]*schema.Message{{loopMsg}},
	}

	eng := NewWithModel(mock)
	var toolCalls int
	var auditDenied int
	var gotRunError bool

	_, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:    "loop-agent",
		SystemPrompt: "loop",
		ThreadID:     "t-loop",
		RunID:        "r-loop",
		Messages:     []agui.InputMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"loop"`)}},
		Tools: []ToolSpec{
			&stubTool{
				name: "noop",
				desc: "noop",
				exec: func(_ context.Context, _ json.RawMessage) (string, error) {
					toolCalls++
					return "ok", nil
				},
			},
		},
		Guardrails: GuardrailOptions{
			MaxSteps: 2,
			OnAudit: func(_ context.Context, _, status string, _ time.Duration, _ string) {
				if status == "denied" {
					auditDenied++
				}
			},
		},
	}, func(ev agui.Event) error {
		if re, ok := ev.(agui.RunErrorEvent); ok && re.Code == "MAX_STEPS_EXCEEDED" {
			gotRunError = true
		}
		return nil
	})

	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("expected ErrMaxStepsExceeded, got %v", err)
	}
	if toolCalls != 2 {
		t.Fatalf("expected exactly 2 tool executions before guardrail triggered, got %d", toolCalls)
	}
	if !gotRunError {
		t.Fatal("expected RUN_ERROR event with code MAX_STEPS_EXCEEDED")
	}
	if auditDenied == 0 {
		t.Fatal("expected audit hook to record denied status")
	}
}

func TestEngineToolTimeout(t *testing.T) {
	idx0 := 0
	mock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index: &idx0,
							ID:    "call_slow",
							Type:  "function",
							Function: schema.FunctionCall{
								Name:      "slow_tool",
								Arguments: `{}`,
							},
						},
					},
				},
			},
		},
	}

	eng := NewWithModel(mock)
	_, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:    "timeout-agent",
		SystemPrompt: "test",
		ThreadID:     "t-to",
		RunID:        "r-to",
		Messages:     []agui.InputMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"slow"`)}},
		Tools: []ToolSpec{
			&stubTool{
				name: "slow_tool",
				desc: "sleeps",
				exec: func(ctx context.Context, _ json.RawMessage) (string, error) {
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-time.After(2 * time.Second):
						return "too late", nil
					}
				},
			},
		},
		Guardrails: GuardrailOptions{
			MaxSteps:    3,
			ToolTimeout: 50 * time.Millisecond,
		},
	}, func(_ agui.Event) error { return nil })

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestTruncateUTF8(t *testing.T) {
	in := strings.Repeat("中文测试", 20)
	out := TruncateUTF8(in, 35)
	if len(out) > 35 {
		t.Fatalf("expected len <= 35, got %d", len(out))
	}
	if !utf8.ValidString(out) {
		t.Fatalf("truncated string is not valid UTF-8: %q", out)
	}
	if !strings.HasSuffix(out, truncationSuffix) {
		t.Fatalf("expected suffix %q, got %q", truncationSuffix, out)
	}
}
