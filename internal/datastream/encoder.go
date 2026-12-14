package datastream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Writer encodes AI SDK UI Message Stream v1 chunks as `data: <json>\n\n` SSE frames
// and penetrates host middleware buffers via http.NewResponseController(w).Flush().
// All write and flush methods are serialized so optional heartbeat comments are race-free.
type Writer struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	rc        *http.ResponseController
	done      bool
	lastWrite time.Time
}

// NewWriter sets mandatory SSE + AI SDK v1 protocol headers and returns a Writer.
func NewWriter(w http.ResponseWriter) *Writer {
	rc := http.NewResponseController(w)
	// Clear any server-wide WriteTimeout inherited from the host http.Server so long SSE streams stay open.
	_ = rc.SetWriteDeadline(time.Time{})

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set(HeaderStreamProtocol, HeaderStreamProtocolVersion)
	w.WriteHeader(http.StatusOK)

	_ = rc.Flush()
	return &Writer{w: w, rc: rc, lastWrite: time.Now()}
}

// WriteChunk marshals a Data Stream chunk to `data: {...}\n\n` and flushes immediately.
func (s *Writer) WriteChunk(ch Chunk) error {
	payload, err := json.Marshal(ch)
	if err != nil {
		return fmt.Errorf("datastream: marshal chunk: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", payload); err != nil {
		return err
	}
	s.lastWrite = time.Now()
	_ = s.rc.Flush()
	return nil
}

// WriteComment emits a standards-compliant SSE comment frame (`: <text>\n\n`) used for keepalive pings.
func (s *Writer) WriteComment(comment string) error {
	clean := strings.NewReplacer("\r", " ", "\n", " ").Replace(comment)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	if _, err := fmt.Fprintf(s.w, ": %s\n\n", clean); err != nil {
		return err
	}
	s.lastWrite = time.Now()
	_ = s.rc.Flush()
	return nil
}

// StartHeartbeat emits `: ping\n\n` comment frames whenever no frame has been written for interval.
// The returned stop function waits until the heartbeat goroutine exits so the underlying
// http.ResponseWriter is never touched after the HTTP handler returns.
func (s *Writer) StartHeartbeat(ctx context.Context, interval time.Duration) (stop func()) {
	if interval <= 0 {
		return func() {}
	}
	quit := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-quit:
				return
			case <-ticker.C:
				s.mu.Lock()
				if s.done {
					s.mu.Unlock()
					return
				}
				if time.Since(s.lastWrite) < interval {
					s.mu.Unlock()
					continue
				}
				_, err := fmt.Fprint(s.w, ": ping\n\n")
				if err == nil {
					s.lastWrite = time.Now()
					_ = s.rc.Flush()
				}
				s.mu.Unlock()
				if err != nil {
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(quit)
			<-stopped
		})
	}
}

// WriteDone emits the terminal `data: [DONE]\n\n` sentinel frame once.
func (s *Writer) WriteDone() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	s.done = true
	if _, err := fmt.Fprint(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	s.lastWrite = time.Now()
	_ = s.rc.Flush()
	return nil
}
