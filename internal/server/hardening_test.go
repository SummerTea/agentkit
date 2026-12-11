package server

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTryClaimResumePreventsConcurrentExecution(t *testing.T) {
	h := &Handler{resuming: make(map[string]struct{})}
	release, ok := h.tryClaimResume("cp-1")
	if !ok {
		t.Fatal("expected initial resume claim to succeed")
	}
	if _, second := h.tryClaimResume("cp-1"); second {
		t.Fatal("expected concurrent resume claim for same checkpoint to fail")
	}
	releaseOther, okOther := h.tryClaimResume("cp-2")
	if !okOther {
		t.Fatal("expected claim for distinct checkpoint to succeed")
	}
	releaseOther()
	release()

	releaseAgain, okAgain := h.tryClaimResume("cp-1")
	if !okAgain {
		t.Fatal("expected resume claim to succeed after release")
	}
	releaseAgain()
}

func TestServeCachedAssetBytesCachesGzip(t *testing.T) {
	h := &Handler{}
	payload := []byte(strings.Repeat("console.log('agentkit');\n", 100))

	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		h.serveCachedAssetBytes(rec, req, "assets/app.js", payload)

		if rec.Code != http.StatusOK {
			t.Fatalf("req %d: status=%d", i, rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("req %d: expected gzip Content-Encoding, got %q", i, rec.Header().Get("Content-Encoding"))
		}
		if rec.Header().Get("Content-Length") == "" {
			t.Fatalf("req %d: expected Content-Length header", i)
		}
		gr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatalf("req %d: gzip.NewReader: %v", i, err)
		}
		got, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil || string(got) != string(payload) {
			t.Fatalf("req %d: decoded payload mismatch: err=%v len=%d", i, err, len(got))
		}
	}
	if _, ok := h.gzipCache.Load("assets/app.js"); !ok {
		t.Fatal("expected compressed asset bytes to be stored in gzipCache")
	}
}

func TestBoundSummarizeTranscriptKeepsRecentTail(t *testing.T) {
	short := "hello world"
	if got := boundSummarizeTranscript(short, 100); got != short {
		t.Fatalf("short transcript modified: %q", got)
	}
	long := strings.Repeat("旧", 50) + "RECENT-MARKER"
	got := boundSummarizeTranscript(long, 20)
	if !strings.HasSuffix(got, "RECENT-MARKER") || !strings.Contains(got, "已截断") {
		t.Fatalf("unexpected bounded transcript: %q", got)
	}
	h := &Handler{}
	fallback := h.summarizeWithFallback(context.Background(), strings.Repeat("字", 700))
	if !strings.HasSuffix(fallback, "…（已按长度截断压缩）") || len([]rune(strings.Split(fallback, "\n")[0])) != 600 {
		t.Fatalf("unexpected fallback summary len=%d", len([]rune(fallback)))
	}
}
