package agui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// wrappedWriter simulates host middleware (e.g. logging/metrics) wrapping http.ResponseWriter
// without directly implementing http.Flusher, exposing Unwrap() for http.NewResponseController.
type wrappedWriter struct {
	inner      *httptest.ResponseRecorder
	flushCount int
}

func (w *wrappedWriter) Header() http.Header         { return w.inner.Header() }
func (w *wrappedWriter) WriteHeader(statusCode int)  { w.inner.WriteHeader(statusCode) }
func (w *wrappedWriter) Write(p []byte) (int, error) { return w.inner.Write(p) }
func (w *wrappedWriter) Unwrap() http.ResponseWriter { return &countingFlusher{inner: w.inner, count: &w.flushCount} }

type countingFlusher struct {
	inner *httptest.ResponseRecorder
	count *int
}

func (c *countingFlusher) Header() http.Header         { return c.inner.Header() }
func (c *countingFlusher) WriteHeader(statusCode int)  { c.inner.WriteHeader(statusCode) }
func (c *countingFlusher) Write(p []byte) (int, error) { return c.inner.Write(p) }
func (c *countingFlusher) Flush() {
	*c.count++
	c.inner.Flush()
}

func TestSSEWriterHeadersFramingAndFlushPenetration(t *testing.T) {
	rec := httptest.NewRecorder()
	wrapped := &wrappedWriter{inner: rec}

	sse := NewSSEWriter(wrapped)
	if err := sse.WriteEvent(RunStartedEvent{Type: EventRunStarted, ThreadID: "t1", RunID: "r1"}); err != nil {
		t.Fatalf("WriteEvent(RUN_STARTED): %v", err)
	}
	if err := sse.WriteEvent(TextMessageContentEvent{Type: EventTextMessageContent, MessageID: "m1", Delta: "hello"}); err != nil {
		t.Fatalf("WriteEvent(TEXT_MESSAGE_CONTENT): %v", err)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type: got %q, want text/event-stream", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control: got %q, want no-cache", cc)
	}
	if xb := rec.Header().Get("X-Accel-Buffering"); xb != "no" {
		t.Fatalf("X-Accel-Buffering: got %q, want no", xb)
	}
	if wrapped.flushCount < 3 {
		t.Fatalf("expected ResponseController.Flush to penetrate wrapped middleware >=3 times, got %d", wrapped.flushCount)
	}

	body := rec.Body.String()
	frames := strings.Split(strings.TrimSpace(body), "\n\n")
	if len(frames) != 2 {
		t.Fatalf("expected 2 SSE frames, got %d: %q", len(frames), body)
	}
	for i, f := range frames {
		if !strings.HasPrefix(f, "data: ") {
			t.Fatalf("frame[%d] missing data: prefix: %q", i, f)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(f, "data: ")), &m); err != nil {
			t.Fatalf("frame[%d] invalid JSON: %v", i, err)
		}
	}
}

func TestInputMessageTextContent(t *testing.T) {
	mStr := InputMessage{Role: "user", Content: json.RawMessage(`"hello world"`)}
	if got := mStr.TextContent(); got != "hello world" {
		t.Fatalf("string content: got %q, want %q", got, "hello world")
	}

	mParts := InputMessage{
		Role:    "user",
		Content: json.RawMessage(`[{"type":"text","text":"line 1"},{"type":"image","url":"x"},{"type":"text","text":"line 2"}]`),
	}
	if got := mParts.TextContent(); got != "line 1\nline 2" {
		t.Fatalf("parts content: got %q, want %q", got, "line 1\nline 2")
	}

	mNull := InputMessage{Role: "user", Content: json.RawMessage(`null`)}
	if got := mNull.TextContent(); got != "" {
		t.Fatalf("null content: got %q, want empty", got)
	}
}
