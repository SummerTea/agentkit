package engine

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SummerTea/agentkit/internal/datastream"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func TestSanitizeTextOutputTruncatesBeforeRedacting(t *testing.T) {
	var seenLen int
	gt := &guardedTool{
		guard: GuardrailOptions{
			MaxToolOutputBytes: 1024,
			Redact: func(s string) string {
				seenLen = len(s)
				return strings.ReplaceAll(s, "SECRET_TOKEN_EDGE", "[REDACTED]")
			},
		},
	}
	raw := strings.Repeat("x", 1018) + "SECRET_TOKEN_EDGE" + strings.Repeat("y", 512*1024)
	out, status := gt.sanitizeTextOutput(raw)
	if status != "truncated" {
		t.Fatalf("expected status=truncated, got %q", status)
	}
	if seenLen > 1024+256 {
		t.Fatalf("redactor scanned %d bytes, expected <= %d", seenLen, 1024+256)
	}
	if len(out) > 1024 {
		t.Fatalf("output length %d exceeded limit 1024", len(out))
	}
	if strings.Contains(out, "SECRET") {
		t.Fatalf("expected boundary secret to be redacted, tail=%q", out[len(out)-32:])
	}
}

func TestHandleMessageVariantSkipsDuplicateRedactWhenGuarded(t *testing.T) {
	calls := 0
	redact := func(s string) string {
		calls++
		return s
	}

	sc := newRunToolSidecar()
	sc.record("call-1", "{}", 12, nil)
	mvGuarded := &adk.MessageVariant{
		Role:    schema.Tool,
		Message: &schema.Message{Role: schema.Tool, ToolCallID: "call-1", Content: "already clean"},
	}
	if err := handleMessageVariant(mvGuarded, redact, sc, false, func(datastream.Chunk) error { return nil }, &RunResult{}); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("expected 0 extra redact calls for guarded tool output, got %d", calls)
	}

	mvUnguarded := &adk.MessageVariant{
		Role:    schema.Tool,
		Message: &schema.Message{Role: schema.Tool, ToolCallID: "call-2", Content: "short circuit"},
	}
	if err := handleMessageVariant(mvUnguarded, redact, sc, false, func(datastream.Chunk) error { return nil }, &RunResult{}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 redact call for unguarded tool output, got %d", calls)
	}
}

func TestStreamToolCallBuffersArgsBeforeName(t *testing.T) {
	sr, sw := schema.Pipe[*schema.Message](4)
	idx := 0
	sw.Send(&schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			Index:    &idx,
			ID:       "call-early",
			Function: schema.FunctionCall{Arguments: `{"k":`},
		}},
	}, nil)
	sw.Send(&schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			Index:    &idx,
			Function: schema.FunctionCall{Name: "lookup", Arguments: `"v"}`},
		}},
	}, nil)
	sw.Close()

	mv := &adk.MessageVariant{
		Role:          schema.Assistant,
		IsStreaming:   true,
		MessageStream: sr,
	}
	var started bool
	var deltas strings.Builder
	var availableInput map[string]any
	res := &RunResult{}
	emit := func(ch datastream.Chunk) error {
		switch c := ch.(type) {
		case datastream.ToolInputStartChunk:
			if c.ToolName != "lookup" {
				t.Fatalf("unexpected tool name %q", c.ToolName)
			}
			started = true
		case datastream.ToolInputDeltaChunk:
			if !started {
				t.Fatal("received tool-input-delta before tool-input-start")
			}
			deltas.WriteString(c.InputTextDelta)
		case datastream.ToolInputAvailableChunk:
			if m, ok := c.Input.(map[string]any); ok {
				availableInput = m
			}
		}
		return nil
	}
	if err := handleMessageVariant(mv, nil, nil, false, emit, res); err != nil {
		t.Fatal(err)
	}
	if deltas.String() != `{"k":"v"}` {
		t.Fatalf("expected combined deltas {\"k\":\"v\"}, got %q", deltas.String())
	}
	if availableInput["k"] != "v" {
		t.Fatalf("expected tool-input-available {k:v}, got %+v", availableInput)
	}
}

func TestInitSubChatModelInheritsHTTPClient(t *testing.T) {
	customClient := &http.Client{Timeout: 45 * time.Second}
	base := LLMOptions{
		BaseURL:     "http://127.0.0.1:1/v1",
		APIKey:      "sk-test",
		Model:       "gpt-4o",
		HTTPTimeout: 45 * time.Second,
		HTTPClient:  customClient,
	}
	sub := &LLMOptions{Model: "gpt-4o-mini"}
	m, err := initSubChatModel(context.Background(), base, sub, "summary")
	if err != nil || m == nil {
		t.Fatalf("initSubChatModel failed: model=%v err=%v", m, err)
	}
}
