package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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

func TestToolInfoCacheReusesSchemaPresortsAndStaysBounded(t *testing.T) {
	var cache toolInfoCache
	reqFields := make([]string, 15)
	props := make(map[string]map[string]string, 15)
	for i := 0; i < 15; i++ {
		name := fmt.Sprintf("field_%02d", 14-i)
		reqFields[i] = name
		props[name] = map[string]string{"type": "string"}
	}
	raw, err := json.Marshal(map[string]any{
		"type":       "object",
		"properties": props,
		"required":   reqFields,
	})
	if err != nil {
		t.Fatal(err)
	}

	first, err := cache.getOrParse("deploy", "deploy service", raw)
	if err != nil {
		t.Fatalf("first getOrParse: %v", err)
	}
	second, err := cache.getOrParse("deploy", "deploy service", raw)
	if err != nil {
		t.Fatalf("second getOrParse: %v", err)
	}
	if first != second {
		t.Fatal("expected cached *schema.ToolInfo pointer reuse")
	}
	js, err := first.ParamsOneOf.ToJSONSchema()
	if err != nil || !sort.StringsAreSorted(js.Required) {
		t.Fatalf("expected required slice pre-sorted, err=%v required=%v", err, js.Required)
	}

	// Description change must miss cache and return fresh ToolInfo.
	updated, err := cache.getOrParse("deploy", "deploy v2", raw)
	if err != nil || updated == first {
		t.Fatalf("expected cache miss on description change, err=%v same=%v", err, updated == first)
	}

	// Concurrent sort.Strings on pre-sorted 15-field schema mirrors eino-ext OpenAI toTools.
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			info, gerr := cache.getOrParse("deploy", "deploy service", raw)
			if gerr != nil {
				t.Errorf("concurrent getOrParse: %v", gerr)
				return
			}
			sc, serr := info.ParamsOneOf.ToJSONSchema()
			if serr != nil {
				t.Errorf("ToJSONSchema: %v", serr)
				return
			}
			sort.Strings(sc.Required)
		}()
	}
	wg.Wait()

	// Invalid schema must return an error and never be cached.
	if _, err := cache.getOrParse("broken", "bad", json.RawMessage(`{invalid`)); err == nil {
		t.Fatal("expected error for malformed JSON schema")
	}

	// Overflow clears cleanly instead of growing without bound.
	for i := 0; i < maxCachedToolInfos+10; i++ {
		if _, err := cache.getOrParse(fmt.Sprintf("tool_%d", i), "d", json.RawMessage(`{"type":"object"}`)); err != nil {
			t.Fatal(err)
		}
	}
	cache.mu.RLock()
	entryCount := len(cache.entries)
	cache.mu.RUnlock()
	if entryCount > maxCachedToolInfos {
		t.Fatalf("cache size %d exceeded maxCachedToolInfos %d", entryCount, maxCachedToolInfos)
	}
}

func TestHandleMessageVariantCapsRecordedBuffersWithoutDroppingStream(t *testing.T) {
	sr, sw := schema.Pipe[*schema.Message](8)
	idx := 0
	sw.Send(&schema.Message{Role: schema.Assistant, ReasoningContent: "思考过程超长内容"}, nil)
	sw.Send(&schema.Message{Role: schema.Assistant, Content: "abcdef中文字段"}, nil)
	sw.Send(&schema.Message{
		Role: schema.Assistant,
		ToolCalls: []schema.ToolCall{{
			Index:    &idx,
			ID:       "call-big",
			Function: schema.FunctionCall{Name: "echo", Arguments: `{"text":"0123456789abcdef"}`},
		}},
	}, nil)
	sw.Close()

	mv := &adk.MessageVariant{
		Role:          schema.Assistant,
		IsStreaming:   true,
		MessageStream: sr,
	}
	var streamedText strings.Builder
	var toolInput map[string]any
	emit := func(ch datastream.Chunk) error {
		switch c := ch.(type) {
		case datastream.TextDeltaChunk:
			streamedText.WriteString(c.Delta)
		case datastream.ToolInputAvailableChunk:
			if m, ok := c.Input.(map[string]any); ok {
				toolInput = m
			}
		}
		return nil
	}
	res := &RunResult{}
	if err := handleMessageVariantWithLimits(mv, nil, nil, false, 7, 10, emit, res); err != nil {
		t.Fatalf("handleMessageVariantWithLimits: %v", err)
	}
	if streamedText.String() != "abcdef中文字段" {
		t.Fatalf("expected full live SSE text delta, got %q", streamedText.String())
	}
	if len(res.Produced) != 1 {
		t.Fatalf("expected 1 recorded message, got %d", len(res.Produced))
	}
	got := res.Produced[0]
	if !utf8.ValidString(got.Content) || !strings.HasSuffix(got.Content, truncationSuffix) || got.Content != "abcdef"+truncationSuffix {
		t.Fatalf("unexpected capped recorded content: %q", got.Content)
	}
	if !utf8.ValidString(got.Reasoning) || !strings.HasSuffix(got.Reasoning, truncationSuffix) {
		t.Fatalf("unexpected capped recorded reasoning: %q", got.Reasoning)
	}
	if trunc, _ := toolInput["truncated"].(bool); !trunc {
		t.Fatalf("expected oversized tool-input-available preview marked truncated, got %+v", toolInput)
	}
}

func BenchmarkToolInfoGetOrParse(b *testing.B) {
	raw := json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"},"query":{"type":"string"}},"required":["query","path"]}`)
	b.Run("uncached", func(b *testing.B) {
		var nilCache *toolInfoCache
		for i := 0; i < b.N; i++ {
			if _, err := nilCache.getOrParse("grep_search", "search files", raw); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cached", func(b *testing.B) {
		var cache toolInfoCache
		if _, err := cache.getOrParse("grep_search", "search files", raw); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := cache.getOrParse("grep_search", "search files", raw); err != nil {
				b.Fatal(err)
			}
		}
	})
}
