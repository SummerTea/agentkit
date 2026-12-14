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

type readOnlyMutableStubTool struct {
	stubTool
}

func (r *readOnlyMutableStubTool) ReadOnly() bool { return false }

func TestEngineRecoverableToolErrorFeedsBackToModelAndPreservesParallelSibling(t *testing.T) {
	idx0, idx1 := 0, 1
	mock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{
					Role:    schema.Assistant,
					Content: "我将并行调用两个工具",
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx0,
							ID:       "call_ok",
							Type:     "function",
							Function: schema.FunctionCall{Name: "healthy_tool", Arguments: `{}`},
						},
						{
							Index:    &idx1,
							ID:       "call_err",
							Type:     "function",
							Function: schema.FunctionCall{Name: "failing_tool", Arguments: `{"token":"sk-arg-secret"}`},
						},
					},
				},
			},
			{
				schema.AssistantMessage("healthy_tool 成功，failing_tool 返回错误，已如实处理。", nil),
			},
		},
	}

	var auditMu sync.Mutex
	audits := make(map[string]string)
	var gotAvailID string
	var gotErrChunk datastream.ToolOutputErrorChunk

	res, err := NewWithModel(mock).RunStream(context.Background(), RunRequest{
		AgentName:    "parallel-err-agent",
		SystemPrompt: "test",
		ThreadID:     "t-par-err",
		Messages:     []datastream.UIMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"run both"`)}},
		Tools: []ToolSpec{
			&stubTool{
				name: "healthy_tool",
				desc: "returns ok",
				exec: func(_ context.Context, _ json.RawMessage) (string, error) {
					return `{"ok":true,"val":42}`, nil
				},
			},
			&stubTool{
				name: "failing_tool",
				desc: "fails with error",
				exec: func(_ context.Context, _ json.RawMessage) (string, error) {
					return "", errors.New("disk read failed with token=sk-secret_abcdef123456")
				},
			},
		},
		Guardrails: GuardrailOptions{
			MaxSteps: 4,
			Redact: func(s string) string {
				s = strings.ReplaceAll(s, "sk-secret_abcdef123456", "[REDACTED]")
				return strings.ReplaceAll(s, "sk-arg-secret", "[REDACTED]")
			},
			OnAudit: func(_ context.Context, toolName, _, status string, _ time.Duration, _ string) {
				auditMu.Lock()
				audits[toolName] = status
				auditMu.Unlock()
			},
		},
	}, func(ch datastream.Chunk) error {
		switch c := ch.(type) {
		case datastream.ToolOutputAvailableChunk:
			gotAvailID = c.ToolCallID
		case datastream.ToolOutputErrorChunk:
			gotErrChunk = c
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected recoverable tool error not to abort RunStream, got %v", err)
	}
	if gotAvailID != "call_ok" {
		t.Fatalf("expected tool-output-available for call_ok, got %q", gotAvailID)
	}
	if gotErrChunk.ToolCallID != "call_err" || !strings.Contains(gotErrChunk.ErrorText, "[REDACTED]") || strings.Contains(gotErrChunk.ErrorText, "sk-secret_abcdef123456") {
		t.Fatalf("unexpected tool-output-error chunk: %+v", gotErrChunk)
	}

	if len(mock.seenMessages) < 2 {
		t.Fatalf("expected 2 LLM calls, got %d", len(mock.seenMessages))
	}
	var seenOK, seenErr bool
	for _, m := range mock.seenMessages[1] {
		if m.Role != schema.Tool {
			continue
		}
		if m.ToolCallID == "call_ok" && strings.Contains(m.Content, `"val":42`) {
			seenOK = true
		}
		if m.ToolCallID == "call_err" {
			if strings.Contains(m.Content, "sk-secret_abcdef123456") {
				t.Fatalf("secret leaked in tool error message to model: %q", m.Content)
			}
			if strings.Contains(m.Content, `"ok":false`) && strings.Contains(m.Content, "[REDACTED]") {
				seenErr = true
			}
		}
	}
	if !seenOK || !seenErr {
		t.Fatalf("expected both call_ok and call_err fed back to model, seenOK=%v seenErr=%v", seenOK, seenErr)
	}

	auditMu.Lock()
	okAudit, errAudit := audits["healthy_tool"], audits["failing_tool"]
	auditMu.Unlock()
	if okAudit != "ok" || errAudit != "error" {
		t.Fatalf("unexpected audit statuses: healthy=%q failing=%q", okAudit, errAudit)
	}
	if len(res.Produced) == 0 || res.Produced[len(res.Produced)-1].Role != "assistant" || strings.Contains(res.Produced[len(res.Produced)-1].Content, "生成因异常中断") {
		t.Fatalf("expected clean final assistant message in Produced, got %+v", res.Produced)
	}
}

func TestEngineUnknownToolReturnsRecoverableError(t *testing.T) {
	idx0 := 0
	mock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx0,
							ID:       "call_missing",
							Type:     "function",
							Function: schema.FunctionCall{Name: "nonexistent_tool", Arguments: `{"x":1}`},
						},
					},
				},
			},
			{
				schema.AssistantMessage("Recovered after unknown tool notice.", nil),
			},
		},
	}

	var errChunk datastream.ToolOutputErrorChunk
	res, err := NewWithModel(mock).RunStream(context.Background(), RunRequest{
		AgentName: "unknown-tool-agent",
		ThreadID:  "t-unknown",
		Messages:  []datastream.UIMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"try"`)}},
		Tools: []ToolSpec{
			&stubTool{name: "real_tool", desc: "real", exec: func(_ context.Context, _ json.RawMessage) (string, error) { return "ok", nil }},
		},
		Guardrails: GuardrailOptions{MaxSteps: 3},
	}, func(ch datastream.Chunk) error {
		if ec, ok := ch.(datastream.ToolOutputErrorChunk); ok {
			errChunk = ec
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected unknown tool call to recover cleanly, got %v", err)
	}
	if errChunk.ToolCallID != "call_missing" || !strings.Contains(errChunk.ErrorText, "nonexistent_tool") {
		t.Fatalf("expected tool-output-error for nonexistent_tool, got %+v", errChunk)
	}
	if len(mock.seenMessages) < 2 {
		t.Fatalf("expected second model turn after unknown tool, got %d turns", len(mock.seenMessages))
	}
	var recordedMissing bool
	for _, rec := range res.Produced {
		if rec.Role == "tool" && rec.ToolCallID == "call_missing" && strings.Contains(rec.Content, "nonexistent_tool") {
			recordedMissing = true
		}
	}
	if !recordedMissing {
		t.Fatalf("expected recorded tool error for call_missing in Produced, got %+v", res.Produced)
	}

	loopMock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx0,
							ID:       "call_missing_loop",
							Type:     "function",
							Function: schema.FunctionCall{Name: "nonexistent_tool", Arguments: `{}`},
						},
					},
				},
			},
		},
	}
	_, loopErr := NewWithModel(loopMock).RunStream(context.Background(), RunRequest{
		AgentName: "unknown-loop-agent",
		ThreadID:  "t-unknown-loop",
		Messages:  []datastream.UIMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"loop"`)}},
		Tools: []ToolSpec{
			&stubTool{name: "real_tool", desc: "real", exec: func(_ context.Context, _ json.RawMessage) (string, error) { return "ok", nil }},
		},
		Guardrails: GuardrailOptions{MaxSteps: 2},
	}, func(_ datastream.Chunk) error { return nil })
	if !errors.Is(loopErr, ErrMaxStepsExceeded) {
		t.Fatalf("expected repeated unknown tool calls to respect MaxSteps (ErrMaxStepsExceeded), got %v", loopErr)
	}
}

func TestEngineFatalToolErrorFlushesPendingToolOutputError(t *testing.T) {
	idx0 := 0
	mock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{
					Role:    schema.Assistant,
					Content: "Attempting write",
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx0,
							ID:       "call_ro",
							Type:     "function",
							Function: schema.FunctionCall{Name: "write_tool", Arguments: `{"k":"v"}`},
						},
					},
				},
			},
		},
	}

	var toolErrChunk datastream.ToolOutputErrorChunk
	var streamErrChunk datastream.ErrorChunk
	res, err := NewWithModel(mock).RunStream(context.Background(), RunRequest{
		AgentName: "ro-flush-agent",
		ThreadID:  "t-ro-flush",
		Messages:  []datastream.UIMessage{{ID: "u-1", Role: "user", Content: json.RawMessage(`"write"`)}},
		Tools: []ToolSpec{
			&readOnlyMutableStubTool{
				stubTool: stubTool{
					name: "write_tool",
					desc: "mutating tool",
					exec: func(_ context.Context, _ json.RawMessage) (string, error) { return "done", nil },
				},
			},
		},
		Guardrails: GuardrailOptions{
			MaxSteps:     3,
			ReadOnlyMode: true,
		},
	}, func(ch datastream.Chunk) error {
		switch c := ch.(type) {
		case datastream.ToolOutputErrorChunk:
			toolErrChunk = c
		case datastream.ErrorChunk:
			streamErrChunk = c
		}
		return nil
	})
	if !errors.Is(err, ErrToolReadOnlyViolation) {
		t.Fatalf("expected ErrToolReadOnlyViolation, got %v", err)
	}
	if toolErrChunk.ToolCallID != "call_ro" || !strings.Contains(toolErrChunk.ErrorText, "READ_ONLY_VIOLATION") {
		t.Fatalf("expected flushed tool-output-error chunk with READ_ONLY_VIOLATION, got %+v", toolErrChunk)
	}
	if !strings.Contains(streamErrChunk.ErrorText, "READ_ONLY_VIOLATION") {
		t.Fatalf("expected ErrorChunk with READ_ONLY_VIOLATION, got %+v", streamErrChunk)
	}
	var foundToolRecord bool
	for _, rec := range res.Produced {
		if rec.Role == "tool" && rec.ToolCallID == "call_ro" && strings.Contains(rec.Content, `"ok":false`) {
			foundToolRecord = true
		}
	}
	if !foundToolRecord {
		t.Fatalf("expected failed tool record in Produced, got %+v", res.Produced)
	}
}
