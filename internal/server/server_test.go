package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestServerRateLimitAndSessionOwnership(t *testing.T) {
	sessions := map[string]*SessionSummary{
		"s-alice": {
			ID:        "s-alice",
			ActorID:   "alice",
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
			Messages: []SessionMessage{
				{ID: "m1", Role: "user", Content: "hi"},
			},
		},
	}

	h, err := New(Dependencies{
		AgentName:                 "test",
		UI:                        UIConfigPayload{DisableUI: true},
		MaxConcurrentRunsPerActor: 2,
		RateLimitPerMinute:        1,
		ResolveActor: func(_ context.Context, r *http.Request) (ActorInfo, error) {
			switch r.Header.Get("X-Actor") {
			case "alice":
				return ActorInfo{ID: "alice", Name: "Alice"}, nil
			case "bob":
				return ActorInfo{ID: "bob", Name: "Bob"}, nil
			default:
				return ActorInfo{}, http.ErrNoCookie
			}
		},
		BuildPrompt: func(_ context.Context, _ ActorInfo, _ map[string]any) (string, error) {
			return "sys", nil
		},
		GetSession: func(_ context.Context, id string) (*SessionSummary, bool, error) {
			s, ok := sessions[id]
			return s, ok, nil
		},
		DeleteSession: func(_ context.Context, id, actorID string) error {
			s, ok := sessions[id]
			if !ok {
				return nil
			}
			if s.ActorID != actorID {
				return ErrForbidden
			}
			delete(sessions, id)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// 1. Alice can read her own session.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/s-alice", nil)
	req.Header.Set("X-Actor", "alice")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"s-alice"`) {
		t.Fatalf("alice get own session: got %d (%s)", rec.Code, rec.Body.String())
	}

	// 2. Bob cannot read or delete Alice's session (403 Forbidden).
	recBobGet := httptest.NewRecorder()
	reqBobGet := httptest.NewRequest(http.MethodGet, "/api/sessions/s-alice", nil)
	reqBobGet.Header.Set("X-Actor", "bob")
	h.ServeHTTP(recBobGet, reqBobGet)
	if recBobGet.Code != http.StatusForbidden {
		t.Fatalf("bob get alice session: expected 403, got %d", recBobGet.Code)
	}

	recBobDel := httptest.NewRecorder()
	reqBobDel := httptest.NewRequest(http.MethodDelete, "/api/sessions/s-alice", nil)
	reqBobDel.Header.Set("X-Actor", "bob")
	h.ServeHTTP(recBobDel, reqBobDel)
	if recBobDel.Code != http.StatusForbidden {
		t.Fatalf("bob delete alice session: expected 403, got %d", recBobDel.Code)
	}

	// 3. Alice can delete her own session (204 No Content).
	recAliceDel := httptest.NewRecorder()
	reqAliceDel := httptest.NewRequest(http.MethodDelete, "/api/sessions/s-alice", nil)
	reqAliceDel.Header.Set("X-Actor", "alice")
	h.ServeHTTP(recAliceDel, reqAliceDel)
	if recAliceDel.Code != http.StatusNoContent {
		t.Fatalf("alice delete own session: expected 204, got %d", recAliceDel.Code)
	}

	// 4. Rate limit: RateLimitPerMinute=1 -> 1st POST consumes quota (returns 503 because Engine is nil),
	// 2nd POST within 1 minute returns 429 Too Many Requests.
	body := `{"id":"t1","messages":[{"id":"m1","role":"user","parts":[{"type":"text","text":"hi"}]}]}`
	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req1.Header.Set("X-Actor", "alice")
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("first POST expected 503 (nil engine), got %d", rec1.Code)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req2.Header.Set("X-Actor", "alice")
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("second POST expected 429 rate limit, got %d (%s)", rec2.Code, rec2.Body.String())
	}
}
