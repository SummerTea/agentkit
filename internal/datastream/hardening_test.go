package datastream

import (
	"net/http/httptest"
	"testing"
	"time"
)

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	called   bool
	deadline time.Time
}

func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.called = true
	d.deadline = t
	return nil
}

func TestNewWriterClearsWriteDeadline(t *testing.T) {
	rec := &deadlineRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		deadline:         time.Now().Add(30 * time.Second),
	}
	_ = NewWriter(rec)
	if !rec.called {
		t.Fatal("expected NewWriter to invoke SetWriteDeadline via ResponseController")
	}
	if !rec.deadline.IsZero() {
		t.Fatalf("expected zero write deadline for SSE stream, got %v", rec.deadline)
	}
}
