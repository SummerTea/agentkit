package agentkit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"
)

func TestUploadsDisabledByDefault(t *testing.T) {
	dir := t.TempDir()
	ag, err := New(Config{
		Name:      "no-upload-default",
		Workspace: WorkspaceConfig{Dir: dir},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice"}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()

	recCfg := httptest.NewRecorder()
	ag.Handler().ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if strings.Contains(recCfg.Body.String(), `"uploads":{"enabled":true`) {
		t.Fatalf("expected uploads disabled by default, got %s", recCfg.Body.String())
	}

	recUp := httptest.NewRecorder()
	ag.Handler().ServeHTTP(recUp, httptest.NewRequest(http.MethodPost, "/api/uploads", nil))
	if recUp.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 when uploads disabled by default, got %d", recUp.Code)
	}
}

func TestGetConfigFailClosedWhenActorResolverNil(t *testing.T) {
	ag, err := New(Config{
		Name:      "nil-resolver",
		Workspace: WorkspaceConfig{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	ag.RegisterTools(NewTypedTool("secret_internal_tool", "secret", func(_ context.Context, _ struct{}) (any, error) {
		return "ok", nil
	}))

	rec := httptest.NewRecorder()
	ag.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	body := rec.Body.String()
	for _, leaked := range []string{"secret_internal_tool", `"workspaceRoot":"`} {
		if strings.Contains(body, leaked) {
			t.Fatalf("GET /api/config leaked %q when ActorResolver is nil: %s", leaked, body)
		}
	}
}

func TestUnauthenticatedRequestsDoNotWriteAuditStore(t *testing.T) {
	store := NewMemoryStore()
	ag, err := New(Config{
		Name:       "no-auth-audit",
		AuditStore: store,
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			if r.Header.Get("X-User") == "banned" {
				return Actor{ID: "banned"}, ErrForbidden
			}
			return Actor{}, ErrUnauthenticated
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()

	rec401 := httptest.NewRecorder()
	ag.Handler().ServeHTTP(rec401, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	rec403 := httptest.NewRecorder()
	req403 := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	req403.Header.Set("X-User", "banned")
	ag.Handler().ServeHTTP(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	events, err := store.ListAudits(context.Background(), AuditQuery{Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("expected 0 audit events for 401/403 auth rejections, got %+v", events)
	}
}

func TestCrossActorChatAndAppendRejected(t *testing.T) {
	store := NewMemoryStore()
	ctx := context.Background()
	if err := store.AppendMessages(ctx, "sess-alice", "alice", StoredMessage{ID: "m1", Role: "user", Content: "hi"}); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendMessages(ctx, "sess-alice", "bob", StoredMessage{ID: "m2", Role: "user", Content: "hijack"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-actor MemoryStore.AppendMessages, got %v", err)
	}
	// Seed a pending interrupt marker for alice's session to ensure bob's POST /api/chat does not clear it.
	if err := store.Set(ctx, "pending_session:sess-alice", []byte("cp-alice")); err != nil {
		t.Fatal(err)
	}

	ag, err := New(Config{
		Name:            "cross-actor",
		SessionStore:    store,
		CheckpointStore: store,
		AuditStore:      store,
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			return Actor{ID: r.Header.Get("X-User")}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()

	payload := `{"id":"sess-alice","messages":[{"id":"u2","role":"user","parts":[{"type":"text","text":"inject"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewBufferString(payload))
	req.Header.Set("X-User", "bob")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ag.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-actor chat, got %d %s", rec.Code, rec.Body.String())
	}
	if val, ok, err := store.Get(ctx, "pending_session:sess-alice"); err != nil || !ok || string(val) != "cp-alice" {
		t.Fatalf("expected alice's pending interrupt preserved, got ok=%v val=%q err=%v", ok, string(val), err)
	}
}

func TestChatEmitsRealModelUsageInDataUsageAndAudit(t *testing.T) {
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mock\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"pong\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mock\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":123,\"completion_tokens\":45,\"total_tokens\":168}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer mockSrv.Close()

	store := NewMemoryStore()
	ag, err := New(Config{
		Name:            "usage-test",
		LLM:             LLMConfig{BaseURL: mockSrv.URL + "/v1", APIKey: "sk-mock", Model: "mock"},
		SessionStore:    store,
		CheckpointStore: store,
		AuditStore:      store,
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice"}, nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()

	payload := `{"id":"sess-usage","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"ping"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ag.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	wantUsage := []string{`"type":"data-usage"`, `"source":"model"`, `"promptTokens":123`, `"completionTokens":45`, `"totalTokens":168`}
	for _, want := range wantUsage {
		if !strings.Contains(body, want) {
			t.Fatalf("SSE stream missing %s:\n%s", want, body)
		}
	}

	events, err := store.ListAudits(context.Background(), AuditQuery{Action: "run.finish", Limit: 5})
	if err != nil || len(events) != 1 {
		t.Fatalf("expected 1 run.finish audit event, err=%v events=%+v", err, events)
	}
	if events[0].PromptTokens != 123 || events[0].CompletionTokens != 45 || events[0].TotalTokens != 168 {
		t.Fatalf("unexpected audited token counts: %+v", events[0])
	}
}

func TestChainActorResolversStopsOnForbidden(t *testing.T) {
	secondCalled := false
	chained := ChainActorResolvers(
		func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "blocked"}, ErrForbidden
		},
		func(_ context.Context, _ *http.Request) (Actor, error) {
			secondCalled = true
			return Actor{ID: "fallback"}, nil
		},
	)
	if _, err := chained(context.Background(), httptest.NewRequest(http.MethodGet, "/", nil)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}
	if secondCalled {
		t.Fatal("expected ChainActorResolvers not to call subsequent resolver after ErrForbidden")
	}
}

func TestBuildSystemPromptUnlocksBeforeToolFilter(t *testing.T) {
	var ag *Agent
	var err error
	ag, err = New(Config{
		Name: "unlock-filter",
		ToolFilter: func(_ context.Context, _ Actor, tool Tool) bool {
			if tool.Name() == "read_file" {
				// Re-entering a write-locking Agent method would deadlock if buildSystemPrompt still held a.mu.RLock().
				ag.RegisterTools(NewTypedTool("dynamic_tool", "dyn", func(_ context.Context, _ struct{}) (any, error) {
					return "ok", nil
				}))
			}
			return true
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	ag.RegisterTools(NewTypedTool("read_file", "read", func(_ context.Context, _ json.RawMessage) (any, error) {
		return "", nil
	}))

	done := make(chan error, 1)
	go func() {
		_, berr := ag.buildSystemPrompt(context.Background(), Actor{ID: "alice"}, nil, "")
		done <- berr
	}()
	select {
	case berr := <-done:
		if berr != nil {
			t.Fatalf("buildSystemPrompt: %v", berr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("buildSystemPrompt deadlocked while invoking ToolFilter")
	}
}

func TestToEngineLLMOptionsPreservesSubModelZeroTimeout(t *testing.T) {
	opts := toEngineLLMOptions(LLMConfig{
		Model:        "gpt-4o",
		HTTPTimeout:  90 * time.Second,
		SummaryModel: &LLMConfig{Model: "gpt-4o-mini"},
		JudgeModel:   &LLMConfig{Model: "gpt-4o-mini", HTTPTimeout: 10 * time.Second},
	})
	if opts.HTTPTimeout != 90*time.Second {
		t.Fatalf("primary timeout = %v, want 90s", opts.HTTPTimeout)
	}
	if opts.SummaryModel == nil || opts.SummaryModel.HTTPTimeout != 0 {
		t.Fatalf("expected SummaryModel.HTTPTimeout=0 to inherit primary, got %+v", opts.SummaryModel)
	}
	if opts.JudgeModel == nil || opts.JudgeModel.HTTPTimeout != 10*time.Second {
		t.Fatalf("expected explicit JudgeModel.HTTPTimeout=10s preserved, got %+v", opts.JudgeModel)
	}
}

func TestSQLStoreCheckpointIndexAndListSessionsQuery(t *testing.T) {
	db, rec := openSpyDB(t)
	st, err := NewSQLStore(db, DialectPostgres, "ak_")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InitSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	ddl := strings.Join(rec.queries, "\n")
	if !strings.Contains(ddl, "CREATE INDEX IF NOT EXISTS idx_ak_checkpoints_updated ON ak_checkpoints (updated_at)") {
		t.Fatalf("missing checkpoints updated_at index in DDL:\n%s", ddl)
	}
	rec.mu.Lock()
	rec.queries = nil
	rec.mu.Unlock()
	if _, err := st.ListSessions(context.Background(), "alice"); err != nil {
		t.Fatal(err)
	}
	if len(rec.queries) != 1 || !strings.Contains(rec.queries[0], "SUBSTR(m.content, 1, 200)") || !strings.Contains(rec.queries[0], "LIMIT 500") {
		t.Fatalf("unexpected ListSessions SQL: %v", rec.queries)
	}
}

func TestSQLStoreCheckpointSetUsesAtomicUpsert(t *testing.T) {
	db, rec := openSpyDB(t)
	st, err := NewSQLStore(db, DialectPostgres, "ak_")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Set(context.Background(), "cp-1", []byte("payload")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if len(rec.queries) != 1 || !strings.Contains(rec.queries[0], "ON CONFLICT (id) DO UPDATE") {
		t.Fatalf("expected single atomic upsert query, got: %v", rec.queries)
	}
}

func TestLoadSkillReferenceTruncatesWithValidUTF8(t *testing.T) {
	// Place a 3-byte UTF-8 rune spanning the maxSkillReferenceBytes boundary.
	payload := strings.Repeat("a", maxSkillReferenceBytes-1) + "中tail"
	mfs := fstest.MapFS{
		"skills/demo/references/big.md": &fstest.MapFile{Data: []byte(payload)},
	}
	sk := SkillMetadata{Name: "demo", skillRelDir: "skills/demo"}
	wc := &WorkspaceContext{
		fsys:   mfs,
		Skills: []SkillMetadata{sk},
		byName: map[string]SkillMetadata{"demo": sk},
	}
	raw, err := wc.LoadSkillTool().Execute(context.Background(), json.RawMessage(`{"name":"demo","reference":"big.md"}`))
	if err != nil {
		t.Fatalf("load_skill failed: %v", err)
	}
	var resp struct {
		Content   string `json:"content"`
		Truncated bool   `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Truncated {
		t.Fatal("expected truncated=true for oversized reference")
	}
	if len(resp.Content) > maxSkillReferenceBytes || !utf8.ValidString(resp.Content) {
		t.Fatalf("invalid truncated content: len=%d validUTF8=%v", len(resp.Content), utf8.ValidString(resp.Content))
	}
}
