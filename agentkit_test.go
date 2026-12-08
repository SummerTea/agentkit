package agentkit

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentkit/internal/engine"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

type staticMockModel struct {
	reply        string
	lastSystem   string
}

func (m *staticMockModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	for _, msg := range input {
		if msg.Role == schema.System {
			m.lastSystem = msg.Content
		}
	}
	return schema.AssistantMessage(m.reply, nil), nil
}

func (m *staticMockModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](2)
	go func() {
		defer sw.Close()
		sw.Send(msg, nil)
	}()
	return sr, nil
}

func (m *staticMockModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func TestFailClosedAuthentication(t *testing.T) {
	mock := &staticMockModel{reply: "hello"}

	// Case 1: ActorResolver is nil -> must reject with 401.
	aNil, err := newWithEngine(Config{}, engine.NewWithModel(mock))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}

	reqBody := `{"id":"t1","messages":[{"id":"m1","role":"user","parts":[{"type":"text","text":"hi"}]}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(reqBody))
	aNil.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("nil ActorResolver: expected 401, got %d (%s)", rec.Code, rec.Body.String())
	}

	recSess := httptest.NewRecorder()
	aNil.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if recSess.Code != http.StatusUnauthorized {
		t.Fatalf("nil ActorResolver on /api/sessions: expected 401, got %d", recSess.Code)
	}

	// Case 2: ActorResolver rejects missing/invalid Bearer token, accepts valid token.
	aAuth, err := newWithEngine(Config{
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			if r.Header.Get("Authorization") == "Bearer good-token" {
				return Actor{ID: "u-1", Name: "Alice"}, nil
			}
			return Actor{}, ErrUnauthenticated
		},
	}, engine.NewWithModel(mock))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}

	recBad := httptest.NewRecorder()
	aAuth.Handler().ServeHTTP(recBad, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(reqBody)))
	if recBad.Code != http.StatusUnauthorized {
		t.Fatalf("invalid token: expected 401, got %d", recBad.Code)
	}

	recGood := httptest.NewRecorder()
	reqGood := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(reqBody))
	reqGood.Header.Set("Authorization", "Bearer good-token")
	aAuth.Handler().ServeHTTP(recGood, reqGood)
	if recGood.Code != http.StatusOK {
		t.Fatalf("valid token: expected 200, got %d (%s)", recGood.Code, recGood.Body.String())
	}
	if ct := recGood.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected Content-Type text/event-stream, got %q", ct)
	}
	if cc := recGood.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("expected Cache-Control no-cache, got %q", cc)
	}
	if xb := recGood.Header().Get("X-Accel-Buffering"); xb != "no" {
		t.Fatalf("expected X-Accel-Buffering no, got %q", xb)
	}
	if proto := recGood.Header().Get("x-vercel-ai-ui-message-stream"); proto != "v1" {
		t.Fatalf("expected x-vercel-ai-ui-message-stream v1, got %q", proto)
	}
	if !strings.Contains(recGood.Body.String(), `"type":"finish"`) || !strings.Contains(recGood.Body.String(), "data: [DONE]") {
		t.Fatalf("expected finish + [DONE] in Data Stream body, got %q", recGood.Body.String())
	}
}

func TestTrailingSlashRedirectAndEmbeddedUI(t *testing.T) {
	a, err := New(Config{
		UI: UIConfig{
			Title:   "Ops Console",
			Welcome: "Ready",
		},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	mux := http.NewServeMux()
	stripped := http.StripPrefix("/_agent", a.Handler())
	mux.Handle("/_agent", stripped)
	mux.Handle("/_agent/", stripped)

	// Without trailing slash -> 301 redirect to /_agent/?theme=dark
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/_agent?theme=dark", nil)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301 redirect, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/_agent/?theme=dark" {
		t.Fatalf("expected redirect to /_agent/?theme=dark, got %q", loc)
	}

	// With trailing slash -> 200 HTML with relative assets and iframe headers.
	recUI := httptest.NewRecorder()
	mux.ServeHTTP(recUI, httptest.NewRequest(http.MethodGet, "/_agent/", nil))
	if recUI.Code != http.StatusOK {
		t.Fatalf("expected 200 for /_agent/, got %d", recUI.Code)
	}
	if xfo := recUI.Header().Get("X-Frame-Options"); xfo != "SAMEORIGIN" {
		t.Fatalf("expected X-Frame-Options SAMEORIGIN, got %q", xfo)
	}
	if csp := recUI.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Fatalf("expected frame-ancestors 'self' in CSP, got %q", csp)
	}
	if !strings.Contains(recUI.Body.String(), "./assets/") {
		t.Fatalf("expected relative ./assets/ links in embedded index.html, got %q", recUI.Body.String())
	}
}

func TestHeadlessDisableUIMode(t *testing.T) {
	a, err := New(Config{
		UI: UIConfig{DisableUI: true},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	recUI := httptest.NewRecorder()
	a.Handler().ServeHTTP(recUI, httptest.NewRequest(http.MethodGet, "/", nil))
	if recUI.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when DisableUI=true, got %d", recUI.Code)
	}

	recHealth := httptest.NewRecorder()
	a.Handler().ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/api/health", nil))
	if recHealth.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/health when DisableUI=true, got %d", recHealth.Code)
	}
}

func TestMultiInstanceIsolationAndPageContext(t *testing.T) {
	opsMock := &staticMockModel{reply: "ops-reply"}
	dataMock := &staticMockModel{reply: "data-reply"}

	opsAgent, err := newWithEngine(Config{
		Name:         "ops",
		UI:           UIConfig{Title: "Ops Agent"},
		SystemPrompt: "Ops system prompt",
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			if r.Header.Get("Authorization") == "Bearer ops-key" {
				return Actor{ID: "ops-user", Name: "Ops"}, nil
			}
			return Actor{}, ErrUnauthenticated
		},
	}, engine.NewWithModel(opsMock))
	if err != nil {
		t.Fatalf("opsAgent init: %v", err)
	}

	dataAgent, err := newWithEngine(Config{
		Name:         "data",
		UI:           UIConfig{Title: "Data Agent"},
		SystemPrompt: "Data system prompt",
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			if r.Header.Get("Authorization") == "Bearer data-key" {
				return Actor{ID: "data-user", Name: "Data"}, nil
			}
			return Actor{}, ErrUnauthenticated
		},
	}, engine.NewWithModel(dataMock))
	if err != nil {
		t.Fatalf("dataAgent init: %v", err)
	}

	mux := http.NewServeMux()
	mux.Handle("/_ops/", http.StripPrefix("/_ops", opsAgent.Handler()))
	mux.Handle("/_data/", http.StripPrefix("/_data", dataAgent.Handler()))

	// 1. Config isolation
	recOpsCfg := httptest.NewRecorder()
	mux.ServeHTTP(recOpsCfg, httptest.NewRequest(http.MethodGet, "/_ops/api/config", nil))
	recDataCfg := httptest.NewRecorder()
	mux.ServeHTTP(recDataCfg, httptest.NewRequest(http.MethodGet, "/_data/api/config", nil))
	if !strings.Contains(recOpsCfg.Body.String(), "Ops Agent") || !strings.Contains(recDataCfg.Body.String(), "Data Agent") {
		t.Fatalf("config cross-talk: ops=%s data=%s", recOpsCfg.Body.String(), recDataCfg.Body.String())
	}

	// 2. Auth isolation (ops-key must not access /_data)
	body := map[string]any{
		"id":          "t-shared",
		"messages":    []map[string]any{{"id": "m1", "role": "user", "parts": []map[string]string{{"type": "text", "text": "status?"}}}},
		"pageContext": map[string]any{"tenant": "acme-prod"},
	}
	raw, _ := json.Marshal(body)

	recCross := httptest.NewRecorder()
	reqCross := httptest.NewRequest(http.MethodPost, "/_data/api/chat", bytes.NewReader(raw))
	reqCross.Header.Set("Authorization", "Bearer ops-key")
	mux.ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusUnauthorized {
		t.Fatalf("expected ops-key to be rejected by dataAgent, got %d", recCross.Code)
	}

	// 3. PageContext flows into PromptProvider on opsAgent
	recOps := httptest.NewRecorder()
	reqOps := httptest.NewRequest(http.MethodPost, "/_ops/api/chat", bytes.NewReader(raw))
	reqOps.Header.Set("Authorization", "Bearer ops-key")
	mux.ServeHTTP(recOps, reqOps)
	if recOps.Code != http.StatusOK {
		t.Fatalf("expected 200 on opsAgent, got %d", recOps.Code)
	}
	if !strings.Contains(opsMock.lastSystem, "acme-prod") {
		t.Fatalf("expected PageContext tenant=acme-prod in system prompt, got %q", opsMock.lastSystem)
	}
}

func TestDefaultRedactor(t *testing.T) {
	r := DefaultRedactor()
	in := `Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abc1234567890 key=sk-fake_1234567890abcdefghijklmnop {"password":"supersecretpassword"}`
	out := r.Redact(in)

	for _, leaked := range []string{"eyJhbGciOiJIUzI1NiJ9", "sk-fake_1234567890abcdefghijklmnop", "supersecretpassword"} {
		if strings.Contains(out, leaked) {
			t.Fatalf("expected %q to be redacted, got %q", leaked, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in output, got %q", out)
	}
}
