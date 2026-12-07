package agui

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// SSEWriter encodes AG-UI events as standard `data: <json>\n\n` SSE frames
// and penetrates host middleware buffers via http.NewResponseController(w).Flush().
type SSEWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

// NewSSEWriter sets the mandatory SSE response headers and returns an SSEWriter.
func NewSSEWriter(w http.ResponseWriter) *SSEWriter {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	_ = rc.Flush()
	return &SSEWriter{w: w, rc: rc}
}

// WriteEvent marshals an AG-UI event to a `data: {...}\n\n` frame and flushes immediately.
func (s *SSEWriter) WriteEvent(ev Event) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("agui: marshal event: %w", err)
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", payload); err != nil {
		return err
	}
	_ = s.rc.Flush()
	return nil
}
