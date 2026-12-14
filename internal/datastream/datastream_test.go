package datastream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestWriterHeartbeatAndConcurrentWrites(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := NewWriter(rec)
	if err := sw.WriteComment("hello\nworld"); err != nil {
		t.Fatalf("WriteComment: %v", err)
	}
	stop := sw.StartHeartbeat(context.Background(), 15*time.Millisecond)

	// Wait long enough for at least one idle ping frame.
	time.Sleep(55 * time.Millisecond)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sw.WriteChunk(TextDeltaChunk{Type: "text-delta", ID: "t1", Delta: "x"})
		}()
	}
	wg.Wait()
	stop()
	snapLen := rec.Body.Len()
	time.Sleep(35 * time.Millisecond)
	if rec.Body.Len() != snapLen {
		t.Fatalf("expected no heartbeat writes after stop(), grew from %d to %d", snapLen, rec.Body.Len())
	}
	if err := sw.WriteDone(); err != nil {
		t.Fatalf("WriteDone: %v", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, ": hello world\n\n") {
		t.Fatalf("expected sanitized comment frame, got %q", body)
	}
	if !strings.Contains(body, ": ping\n\n") {
		t.Fatalf("expected idle heartbeat ping frame, got %q", body)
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

func TestAttachmentURLFormattingAndParsing(t *testing.T) {
	rel := ".agentkit/uploads/alice-12345678/sess-1/20261208-150000-abcdef-服务 日志 报告.log"
	u := FormatAttachmentURL(rel)
	if !strings.HasPrefix(u, "./api/uploads/") || strings.Contains(u, " ") {
		t.Fatalf("unexpected formatted URL: %q", u)
	}
	parsed, ok := ParseAttachmentURL(u)
	if !ok || parsed != rel {
		t.Fatalf("ParseAttachmentURL(%q) = (%q, %v), want (%q, true)", u, parsed, ok, rel)
	}
	if parsedAbs, ok := ParseAttachmentURL("/api/uploads/.agentkit/uploads/a/b/c%20d.txt?v=1"); !ok || parsedAbs != ".agentkit/uploads/a/b/c d.txt" {
		t.Fatalf("ParseAttachmentURL absolute failed: (%q, %v)", parsedAbs, ok)
	}
	for _, bad := range []string{"data:image/png;base64,AAAA", "./api/uploads/../secret", "./api/uploads/%2e%2e/secret", "./api/uploads/"} {
		if _, ok := ParseAttachmentURL(bad); ok {
			t.Fatalf("expected ParseAttachmentURL(%q) to fail", bad)
		}
	}
}

func TestFormatTurnContextAndInjectUserTurnContext(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	now := time.Date(2026, 12, 8, 15, 24, 31, 0, loc)

	turnAtts := []WorkspaceAttachment{
		{
			Name:      "error.log",
			Path:      ".agentkit/uploads/u1-11111111/s1/20261208-error.log",
			MediaType: "text/plain; charset=utf-8",
			SizeBytes: 2048,
		},
		{
			Name:      "arch.png",
			Path:      ".agentkit/uploads/u1-11111111/s1/20261208-arch.png",
			MediaType: "image/png",
			SizeBytes: 1536,
			IsImage:   true,
		},
	}
	sessAtts := []WorkspaceAttachment{
		turnAtts[0], // duplicate with this turn; must be deduped
		{
			Name:      "earlier.csv",
			Path:      ".agentkit/uploads/u1-11111111/s1/20261208-earlier.csv",
			MediaType: "text/csv",
			SizeBytes: 512,
		},
	}

	ctxVision := FormatTurnContext(now, turnAtts, sessAtts, true)
	for _, want := range []string{
		"[System Time Context]",
		"2026-12-08T15:24:31+08:00 (Tuesday, CST)",
		"2026-12-08T07:24:31Z",
		"[Uploaded Attachments (This Turn)]",
		".agentkit/uploads/u1-11111111/s1/20261208-error.log",
		"2.0 KiB",
		"image attached in vision input & saved in workspace",
		"[Workspace Attachments (Earlier in Session)]",
		"earlier.csv",
	} {
		if !strings.Contains(ctxVision, want) {
			t.Fatalf("FormatTurnContext missing %q:\n%s", want, ctxVision)
		}
	}
	if strings.Count(ctxVision, "20261208-error.log") != 1 {
		t.Fatalf("expected turn attachment deduped from earlier session block:\n%s", ctxVision)
	}

	ctxNoVision := FormatTurnContext(now, turnAtts, nil, false)
	if !strings.Contains(ctxNoVision, "vision disabled, use read_image if available") {
		t.Fatalf("expected non-vision image hint, got:\n%s", ctxNoVision)
	}

	origParts := []UIMessagePart{{Type: "text", Text: "analyze logs"}}
	origMsgs := []UIMessage{
		{ID: "u1", Role: "user", Parts: origParts},
		{ID: "a1", Role: "assistant", Parts: []UIMessagePart{{Type: "text", Text: "done"}}},
		{ID: "u2", Role: "user", Content: json.RawMessage(`"check latest"`)},
	}
	injected := InjectUserTurnContext(origMsgs, ctxVision)
	if strings.Contains(origMsgs[2].TextContent(), "[System Time Context]") {
		t.Fatal("InjectUserTurnContext must not mutate caller slice")
	}
	if !strings.Contains(injected[2].TextContent(), "check latest\n\n[System Time Context]") {
		t.Fatalf("expected turn context appended to last user message, got %q", injected[2].TextContent())
	}

	partsMsgs := []UIMessage{{ID: "u1", Role: "user", Parts: origParts}}
	injectedParts := InjectUserTurnContext(partsMsgs, "[System Time Context]\n- Current UTC time: 2026-12-08T07:24:31Z")
	if len(origParts) != 1 || len(partsMsgs[0].Parts) != 1 {
		t.Fatal("InjectUserTurnContext mutated original Parts slice")
	}
	if got := injectedParts[0].TextContent(); got != "analyze logs\n\n[System Time Context]\n- Current UTC time: 2026-12-08T07:24:31Z" {
		t.Fatalf("unexpected parts TextContent: %q", got)
	}
}
