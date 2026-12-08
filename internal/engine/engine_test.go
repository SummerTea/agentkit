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

	"github.com/SummerTea/agentkit/internal/datastream"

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

func TestEngineDataStreamMappingRedactionAndTruncation(t *testing.T) {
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
	var chunks []datastream.Chunk

	res, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:    "test-agent",
		SystemPrompt: "You are a test agent.",
		ThreadID:     "t-1",
		Messages: []datastream.UIMessage{
			{ID: "u-1", Role: "user", Parts: []datastream.UIMessagePart{{Type: "text", Text: "inspect db"}}},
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
	}, func(ch datastream.Chunk) error {
		chunks = append(chunks, ch)
		return nil
	})
	if err != nil {
		t.Fatalf("RunStream failed: %v", err)
	}

	var types []string
	var toolOutputStr string
	for _, ch := range chunks {
		b, _ := json.Marshal(ch)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		types = append(types, m["type"].(string))
		if m["type"] == "tool-output-available" {
			toolOutputStr, _ = m["output"].(string)
		}
	}

	wantOrder := []string{
		"start",
		"start-step",
		"tool-input-start",
		"tool-input-delta",
		"tool-input-available",
		"tool-output-available",
		"finish-step",
		"start-step",
		"text-start",
		"text-delta",
		"text-delta",
		"text-end",
		"finish-step",
		"finish",
	}
	if len(types) != len(wantOrder) {
		t.Fatalf("unexpected chunk count: got %v, want %v", types, wantOrder)
	}
	for i := range wantOrder {
		if types[i] != wantOrder[i] {
			t.Fatalf("chunk[%d]: got %s, want %s (full=%v)", i, types[i], wantOrder[i], types)
		}
	}

	if strings.Contains(toolOutputStr, "sk-secret_1234567890abcdef") {
		t.Fatalf("secret leaked into tool-output-available: %q", toolOutputStr)
	}
	if !strings.Contains(toolOutputStr, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] marker in tool output: %q", toolOutputStr)
	}
	if !strings.HasSuffix(toolOutputStr, truncationSuffix) {
		t.Fatalf("expected truncation suffix: %q", toolOutputStr)
	}
	if len(toolOutputStr) > 90 || !utf8.ValidString(toolOutputStr) {
		t.Fatalf("invalid truncated output: %q", toolOutputStr)
	}

	if len(mock.seenMessages) < 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(mock.seenMessages))
	}
	for _, msg := range mock.seenMessages[1] {
		if strings.Contains(msg.Content, "sk-secret_1234567890abcdef") {
			t.Fatalf("secret leaked to LLM prompt: %q", msg.Content)
		}
	}

	if len(res.Produced) != 2 || res.Produced[1].Content != "Checked safely." {
		t.Fatalf("unexpected produced messages: %+v", res.Produced)
	}
}

func TestEngineMaxStepsGuardrail(t *testing.T) {
	idx0 := 0
	loopMsg := &schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{
			{
				Index:    &idx0,
				ID:       "call_loop",
				Type:     "function",
				Function: schema.FunctionCall{Name: "noop", Arguments: `{}`},
			},
		},
	}
	mock := &mockChatModel{turns: [][]*schema.Message{{loopMsg}}}

	eng := NewWithModel(mock)
	var toolCalls int
	var auditDenied int
	var gotErrorChunk bool

	_, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:    "loop-agent",
		SystemPrompt: "loop",
		ThreadID:     "t-loop",
		Messages:     []datastream.UIMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"loop"`)}},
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
			OnAudit: func(_ context.Context, _, _, status string, _ time.Duration, _ string) {
				if status == "denied" {
					auditDenied++
				}
			},
		},
	}, func(ch datastream.Chunk) error {
		if ec, ok := ch.(datastream.ErrorChunk); ok && strings.Contains(ec.ErrorText, "MAX_STEPS_EXCEEDED") {
			gotErrorChunk = true
		}
		return nil
	})

	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("expected ErrMaxStepsExceeded, got %v", err)
	}
	if toolCalls != 2 {
		t.Fatalf("expected 2 tool executions, got %d", toolCalls)
	}
	if !gotErrorChunk {
		t.Fatal("expected error chunk with MAX_STEPS_EXCEEDED")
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
							Index:    &idx0,
							ID:       "call_slow",
							Type:     "function",
							Function: schema.FunctionCall{Name: "slow_tool", Arguments: `{}`},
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
		Messages:     []datastream.UIMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"slow"`)}},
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
	}, func(_ datastream.Chunk) error { return nil })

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

func TestFormatErrorTextStripsNodeWrapperAndFormatsHTTP(t *testing.T) {
	raw502 := errors.New("[NodeRunError] error, status code: 502, status: 502 Bad Gateway, message: unexpected end of JSON input, body: \n------------------------\nnode path: [node_1, ChatModel]")
	got502 := formatErrorText(raw502)
	if got502 != "上游模型网关暂时不可用（HTTP 502），请稍后重试" {
		t.Fatalf("unexpected formatted 502 error: %q", got502)
	}

	rawOther := errors.New("[NodeRunError] model output invalid\n------------------------\nnode path: [node_2]")
	gotOther := formatErrorText(rawOther)
	if gotOther != "model output invalid" {
		t.Fatalf("expected cleaned error without node path, got %q", gotOther)
	}

	if gotCancel := formatErrorText(context.Canceled); !strings.HasPrefix(gotCancel, "[CANCELED] ") {
		t.Fatalf("expected [CANCELED] prefix, got %q", gotCancel)
	}
}
