package datastream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type wrappedWriter struct {
	inner      *httptest.ResponseRecorder
	flushCount int
}

func (w *wrappedWriter) Header() http.Header         { return w.inner.Header() }
func (w *wrappedWriter) WriteHeader(statusCode int)  { w.inner.WriteHeader(statusCode) }
func (w *wrappedWriter) Write(p []byte) (int, error) { return w.inner.Write(p) }
func (w *wrappedWriter) Unwrap() http.ResponseWriter {
	return &countingFlusher{inner: w.inner, count: &w.flushCount}
}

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

func TestWriterHeadersFramingAndFlushPenetration(t *testing.T) {
	rec := httptest.NewRecorder()
	wrapped := &wrappedWriter{inner: rec}

	sw := NewWriter(wrapped)
	if err := sw.WriteChunk(StartChunk{Type: "start", MessageID: "m1"}); err != nil {
		t.Fatalf("WriteChunk(start): %v", err)
	}
	if err := sw.WriteChunk(TextDeltaChunk{Type: "text-delta", ID: "t1", Delta: "hello"}); err != nil {
		t.Fatalf("WriteChunk(text-delta): %v", err)
	}
	if err := sw.WriteDone(); err != nil {
		t.Fatalf("WriteDone: %v", err)
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type: got %q", ct)
	}
	if v := rec.Header().Get(HeaderStreamProtocol); v != HeaderStreamProtocolVersion {
		t.Fatalf("%s: got %q, want %q", HeaderStreamProtocol, v, HeaderStreamProtocolVersion)
	}
	if xb := rec.Header().Get("X-Accel-Buffering"); xb != "no" {
		t.Fatalf("X-Accel-Buffering: got %q", xb)
	}
	if wrapped.flushCount < 4 {
		t.Fatalf("expected ResponseController.Flush >= 4, got %d", wrapped.flushCount)
	}

	frames := strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n")
	if len(frames) != 3 {
		t.Fatalf("expected 3 frames, got %d: %q", len(frames), rec.Body.String())
	}
	if frames[2] != "data: [DONE]" {
		t.Fatalf("expected terminal data: [DONE], got %q", frames[2])
	}
}

func TestUIMessageTextContent(t *testing.T) {
	mParts := UIMessage{
		Role: "user",
		Parts: []UIMessagePart{
			{Type: "text", Text: "first"},
			{Type: "text", Text: "second"},
		},
	}
	if got := mParts.TextContent(); got != "first\nsecond" {
		t.Fatalf("parts: got %q, want %q", got, "first\nsecond")
	}

	mStr := UIMessage{Role: "user", Content: json.RawMessage(`"hello"`)}
	if got := mStr.TextContent(); got != "hello" {
		t.Fatalf("string content: got %q, want %q", got, "hello")
	}
}
