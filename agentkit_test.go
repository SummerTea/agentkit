package agentkit

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/SummerTea/agentkit/internal/engine"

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

func TestBuiltinsTypedToolCommandsCustomCSSWelcomeAndAuditLogs(t *testing.T) {
	dir := t.TempDir()
	assetsFS := fstest.MapFS{
		"brand.svg": &fstest.MapFile{Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)},
	}

	type serviceQuery struct {
		Service  string `json:"service" desc:"Target service name"`
		Severity string `json:"severity,omitempty" enum:"critical,warning"`
	}
	typedTool := NewTypedTool("check_svc", "Check a service", func(_ context.Context, in serviceQuery) (any, error) {
		return map[string]any{"service": in.Service, "severity": in.Severity, "ok": true}, nil
	})

	a, err := newWithEngine(Config{
		Name:      "console-agent",
		Workspace: WorkspaceConfig{Dir: dir},
		LLM: LLMConfig{
			Model:          "mock-pro",
			ContextWindow:  128000,
			SupportsVision: true,
		},
		Builtins: BuiltinToolsConfig{
			FS:      &BuiltinFSConfig{Enabled: true, RootDir: dir},
			Exec:    &BuiltinExecConfig{Enabled: true, WorkDir: dir},
			Runtime: true,
		},
		UI: UIConfig{
			Title: "Ops Workbench",
			Theme: ThemeConfig{
				DefaultMode: "dark",
				AccentColor: "#0f766e",
				Tokens:      map[string]string{"--ak-sidebar-width": "240px"},
			},
			CustomCSS:    ".ak-header { letter-spacing: 0; }",
			CustomCSSURL: "https://cdn.example.com/override.css",
			AssetsFS:     assetsFS,
			WelcomePage: WelcomeConfig{
				Layout: "console",
				Badge:  "PROD",
				Cards: []WelcomeCard{
					{Category: "Ops", Title: "Cluster", Command: "/cluster"},
				},
			},
			WelcomeProvider: func(_ context.Context, actor Actor, pageCtx PageContext) WelcomeConfig {
				svc, _ := pageCtx["service"].(string)
				if svc != "" {
					return WelcomeConfig{Subtitle: "Focused on " + svc + " (" + actor.ID + ")"}
				}
				return WelcomeConfig{}
			},
		},
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			switch r.Header.Get("X-User") {
			case "sre":
				return Actor{ID: "u-sre", Name: "SRE", Roles: []string{"sre"}}, nil
			case "viewer":
				return Actor{ID: "u-view", Name: "Viewer", Roles: []string{"viewer"}}, nil
			default:
				return Actor{}, ErrUnauthenticated
			}
		},
	}, engine.NewWithModel(&staticMockModel{reply: "ok"}))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}
	defer func() { _ = a.Close() }()

	a.RegisterTools(typedTool)
	a.RegisterCommands(
		SlashCommand{
			Name:        "cluster",
			Category:    "运维诊断",
			Description: "Inspect cluster status",
			Kind:        CommandKindAction,
			Handler: func(_ context.Context, req CommandRequest) (CommandResult, error) {
				return CommandResult{Markdown: "Cluster OK args=" + req.Args, Notice: "done"}, nil
			},
		},
		SlashCommand{
			Name:        "secret-cmd",
			Description: "Admin only",
			Kind:        CommandKindAction,
			Hidden: func(_ context.Context, actor Actor) bool {
				return actor.ID != "u-sre"
			},
		},
	)

	// 1. Verify TypedTool execution & schema.
	if !strings.Contains(string(typedTool.ParametersSchema()), `"critical"`) || !strings.Contains(string(typedTool.ParametersSchema()), `"required":["service"]`) {
		t.Fatalf("unexpected TypedTool schema: %s", string(typedTool.ParametersSchema()))
	}
	tOut, err := typedTool.Execute(context.Background(), json.RawMessage(`{"service":"payments"}`))
	if err != nil || !strings.Contains(tOut, `"payments"`) {
		t.Fatalf("TypedTool Execute failed: err=%v out=%s", err, tOut)
	}

	// 2. Verify builtin tools count: 7 FS + 1 Exec + 5 Runtime + 1 TypedTool = 14.
	tools := a.snapshotToolsForActor(context.Background(), Actor{ID: "sre"})
	if len(tools) != 14 {
		t.Fatalf("expected 14 registered tools, got %d", len(tools))
	}

	// 3. Verify GET /api/config reflects dynamic WelcomeProvider, commands, theme, model, contextWindow.
	recCfg := httptest.NewRecorder()
	reqCfg := httptest.NewRequest(http.MethodGet, `/api/config?context=%7B%22service%22%3A%22payments%22%7D`, nil)
	reqCfg.Header.Set("X-User", "sre")
	a.Handler().ServeHTTP(recCfg, reqCfg)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("/api/config status=%d", recCfg.Code)
	}
	cfgBody := recCfg.Body.String()
	for _, want := range []string{
		`"maxContextTokens":128000`,
		`"model":"mock-pro"`,
		`"supportsVision":true`,
		`"hasCustomCSS":true`,
		`"hasAuditLogs":true`,
		`"Focused on payments (u-sre)"`,
		`"name":"cluster"`,
		`"name":"secret-cmd"`,
		`"name":"read_image"`,
		`"name":"system_info"`,
	} {
		if !strings.Contains(cfgBody, want) {
			t.Fatalf("/api/config missing %s in %s", want, cfgBody)
		}
	}

	// Viewer should NOT see hidden command secret-cmd.
	recViewerCfg := httptest.NewRecorder()
	reqViewerCfg := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	reqViewerCfg.Header.Set("X-User", "viewer")
	a.Handler().ServeHTTP(recViewerCfg, reqViewerCfg)
	if strings.Contains(recViewerCfg.Body.String(), `"secret-cmd"`) {
		t.Fatal("expected hidden command secret-cmd to be omitted for viewer")
	}

	// 4. Verify GET /custom.css, index.html stylesheet injection, and /host-assets/.
	recCSS := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCSS, httptest.NewRequest(http.MethodGet, "/custom.css", nil))
	if recCSS.Code != http.StatusOK || !strings.Contains(recCSS.Body.String(), "--ak-accent: #0f766e") || !strings.Contains(recCSS.Body.String(), ".ak-header") {
		t.Fatalf("/custom.css unexpected: code=%d body=%s", recCSS.Code, recCSS.Body.String())
	}

	recHTML := httptest.NewRecorder()
	a.Handler().ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(recHTML.Body.String(), `href="./custom.css"`) || !strings.Contains(recHTML.Body.String(), `href="https://cdn.example.com/override.css"`) {
		t.Fatalf("expected custom CSS links injected in index.html, got %s", recHTML.Body.String())
	}

	recAsset := httptest.NewRecorder()
	a.Handler().ServeHTTP(recAsset, httptest.NewRequest(http.MethodGet, "/host-assets/brand.svg", nil))
	if recAsset.Code != http.StatusOK || !strings.Contains(recAsset.Body.String(), "<svg") {
		t.Fatalf("expected host asset svg, got %d %s", recAsset.Code, recAsset.Body.String())
	}

	// 5. Execute custom slash command & built-in /status, then inspect GET /api/logs.
	recCmd := httptest.NewRecorder()
	reqCmd := httptest.NewRequest(http.MethodPost, "/api/commands/cluster", strings.NewReader(`{"args":"prod","sessionId":"s-1"}`))
	reqCmd.Header.Set("X-User", "sre")
	a.Handler().ServeHTTP(recCmd, reqCmd)
	if recCmd.Code != http.StatusOK || !strings.Contains(recCmd.Body.String(), "Cluster OK args=prod") {
		t.Fatalf("POST /api/commands/cluster failed: %d %s", recCmd.Code, recCmd.Body.String())
	}

	recStatus := httptest.NewRecorder()
	reqStatus := httptest.NewRequest(http.MethodPost, "/api/commands/status", strings.NewReader(`{}`))
	reqStatus.Header.Set("X-User", "sre")
	a.Handler().ServeHTTP(recStatus, reqStatus)
	if recStatus.Code != http.StatusOK || !strings.Contains(recStatus.Body.String(), "console-agent") {
		t.Fatalf("POST /api/commands/status failed: %d %s", recStatus.Code, recStatus.Body.String())
	}

	// Viewer cannot query scope=all logs (403); SRE can query scope=all logs (200).
	recViewerLogs := httptest.NewRecorder()
	reqViewerLogs := httptest.NewRequest(http.MethodGet, "/api/logs?scope=all", nil)
	reqViewerLogs.Header.Set("X-User", "viewer")
	a.Handler().ServeHTTP(recViewerLogs, reqViewerLogs)
	if recViewerLogs.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer scope=all logs, got %d", recViewerLogs.Code)
	}

	recLogs := httptest.NewRecorder()
	reqLogs := httptest.NewRequest(http.MethodGet, "/api/logs?scope=all", nil)
	reqLogs.Header.Set("X-User", "sre")
	a.Handler().ServeHTTP(recLogs, reqLogs)
	if recLogs.Code != http.StatusOK || !strings.Contains(recLogs.Body.String(), `"/cluster"`) {
		t.Fatalf("GET /api/logs failed: %d %s", recLogs.Code, recLogs.Body.String())
	}

	// 6. Hot-swap LLM config via UpdateLLM and verify /api/config reflects updated model.
	if err := a.UpdateLLM(LLMConfig{Model: "hot-swapped-v2", BaseURL: "http://127.0.0.1:1/v1", APIKey: "k"}); err != nil {
		t.Fatalf("UpdateLLM failed: %v", err)
	}
	recCfg2 := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCfg2, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if !strings.Contains(recCfg2.Body.String(), `"model":"hot-swapped-v2"`) {
		t.Fatalf("expected /api/config to reflect hot-swapped model, got %s", recCfg2.Body.String())
	}
}

type scriptedHTTPMockModel struct {
	mu          sync.Mutex
	turns       []*schema.Message
	idx         int
	lastSystem  string
	seenSystems []string
}

func (m *scriptedHTTPMockModel) Generate(ctx context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, msg := range input {
		if msg.Role == schema.System {
			m.lastSystem = msg.Content
			m.seenSystems = append(m.seenSystems, msg.Content)
		}
	}
	if len(m.turns) == 0 {
		return schema.AssistantMessage("ok", nil), nil
	}
	i := m.idx
	if i >= len(m.turns) {
		i = len(m.turns) - 1
	}
	m.idx++
	return m.turns[i], nil
}

func (m *scriptedHTTPMockModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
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

func (m *scriptedHTTPMockModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func parseDataInterruptFromSSE(t *testing.T, sse string) engine.InterruptedResult {
	t.Helper()
	for _, line := range strings.Split(sse, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		var wrap struct {
			Type string                   `json:"type"`
			Data engine.InterruptedResult `json:"data"`
		}
		if err := json.Unmarshal([]byte(payload), &wrap); err == nil && wrap.Type == "data-interrupt" {
			return wrap.Data
		}
	}
	t.Fatalf("data-interrupt chunk not found in SSE:\n%s", sse)
	return engine.InterruptedResult{}
}

func TestStage3HTTPHITLWorkspaceAndHumanForm(t *testing.T) {
	wsFS := fstest.MapFS{
		"AGENTS.md": &fstest.MapFile{
			Data: []byte("Rule-Alpha: always explain risk before restart."),
		},
		".agents/skills/ops-triage/SKILL.md": &fstest.MapFile{
			Data: []byte("---\nname: ops-triage\ndescription: Triage service outages.\n---\nSkillBody-Beta: inspect error rate first."),
		},
	}

	idx0 := 0
	var execMu sync.Mutex
	execCount := 0
	restartTool := &FuncTool{
		ToolName:     "restart_service",
		ToolDesc:     "Restart target microservice",
		IsReadOnly:   false,
		NeedsConfirm: true,
		Handler: func(_ context.Context, args json.RawMessage) (string, error) {
			execMu.Lock()
			execCount++
			execMu.Unlock()
			return `{"restarted":true,"args":` + string(args) + `}`, nil
		},
	}

	mockModel := &scriptedHTTPMockModel{
		turns: []*schema.Message{
			// Turn 1: low-risk call auto-approved by ApprovalJudge.
			{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					Index:    &idx0,
					ID:       "call_low",
					Type:     "function",
					Function: schema.FunctionCall{Name: "restart_service", Arguments: `{"env":"sandbox"}`},
				}},
			},
			schema.AssistantMessage("Sandbox service restarted cleanly.", nil),
			// Turn 2: high-risk call triggers approval interrupt, then resumes approved.
			{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					Index:    &idx0,
					ID:       "call_prod",
					Type:     "function",
					Function: schema.FunctionCall{Name: "restart_service", Arguments: `{"env":"prod"}`},
				}},
			},
			schema.AssistantMessage("Production service restarted after approval.", nil),
			// Turn 3: ask_user interactive form pause + resume.
			{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					Index:    &idx0,
					ID:       "call_form",
					Type:     "function",
					Function: schema.FunctionCall{Name: "ask_user", Arguments: `{"title":"Rollout Options","fields":[{"name":"region","type":"select","options":["cn","us"],"required":true}]}`},
				}},
			},
			schema.AssistantMessage("Configured rollout region.", nil),
			// Turn 4: per-request approvalMode=yolo bypasses confirmation cleanly.
			{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					Index:    &idx0,
					ID:       "call_yolo",
					Type:     "function",
					Function: schema.FunctionCall{Name: "restart_service", Arguments: `{"env":"prod-yolo"}`},
				}},
			},
			schema.AssistantMessage("YOLO restart done.", nil),
		},
	}

	a, err := newWithEngine(Config{
		Name:                      "ops-hitl",
		ApprovalMode:              ApprovalModeAuto,
		AllowApprovalModeOverride: true,
		ApprovalJudge: func(_ context.Context, in ApprovalJudgeInput) (ApprovalJudgeResult, error) {
			if strings.Contains(in.Arguments, "sandbox") {
				return ApprovalJudgeResult{RequireHuman: false, RiskLevel: "low", Reason: "sandbox safe"}, nil
			}
			return ApprovalJudgeResult{RequireHuman: true, RiskLevel: "high", Reason: "production target requires operator confirmation"}, nil
		},
		Workspace: WorkspaceConfig{
			FS:              wsFS,
			SkillPromptMode: "auto",
		},
		Builtins: BuiltinToolsConfig{
			HumanForm: true,
		},
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			u := strings.TrimSpace(r.Header.Get("X-User"))
			if u == "" {
				u = "alice"
			}
			return Actor{ID: u, Name: u}, nil
		},
	}, engine.NewWithModel(mockModel))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}
	a.RegisterTools(restartTool)

	// 1. Verify /api/config exposes HITL and Workspace metadata + ask_user tool.
	recCfg := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	cfgBody := recCfg.Body.String()
	for _, want := range []string{`"approvalMode":"auto"`, `"allowApprovalModeOverride":true`, `"skillPromptMode":"auto"`, `"workspaceRoot":"embedded"`, `"ask_user"`} {
		if !strings.Contains(cfgBody, want) {
			t.Fatalf("/api/config missing %s in %s", want, cfgBody)
		}
	}

	// 2. Turn 1: low-risk call auto-approves + system prompt proactively contains AGENTS.md & skill body.
	chatReq1 := `{"id":"sess-hitl-1","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"restart sandbox"}]}]}`
	rec1 := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chatReq1)))
	sse1 := rec1.Body.String()
	if !strings.Contains(sse1, `"type":"data-approval-auto"`) || !strings.Contains(sse1, `"finishReason":"stop"`) {
		t.Fatalf("expected auto-approved stop SSE, got:\n%s", sse1)
	}
	mockModel.mu.Lock()
	sys := mockModel.lastSystem
	mockModel.mu.Unlock()
	if !strings.Contains(sys, "Rule-Alpha:") || !strings.Contains(sys, "SkillBody-Beta:") {
		t.Fatalf("expected AGENTS.md and preloaded SKILL.md body in system prompt, got:\n%s", sys)
	}

	// 3. Turn 2: high-risk call pauses -> GET /api/sessions/{id} shows pendingInterrupt -> cross-actor resume gets 403 -> owner approves.
	chatReq2 := `{"id":"sess-hitl-2","messages":[{"id":"u2","role":"user","parts":[{"type":"text","text":"restart prod"}]}]}`
	rec2 := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chatReq2)))
	sse2 := rec2.Body.String()
	if !strings.Contains(sse2, `"finishReason":"interrupted"`) {
		t.Fatalf("expected finishReason=interrupted, got:\n%s", sse2)
	}
	int2 := parseDataInterruptFromSSE(t, sse2)
	if len(int2.Requests) != 1 || int2.Requests[0].Kind != engine.InterruptKindApproval {
		t.Fatalf("unexpected interrupt payload: %+v", int2)
	}

	recSess := httptest.NewRecorder()
	a.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions/sess-hitl-2", nil))
	if recSess.Code != http.StatusOK || !strings.Contains(recSess.Body.String(), `"pendingInterrupt"`) || !strings.Contains(recSess.Body.String(), int2.CheckpointID) {
		t.Fatalf("expected GET /api/sessions/sess-hitl-2 to include pendingInterrupt, got %d %s", recSess.Code, recSess.Body.String())
	}

	resumePayload, _ := json.Marshal(map[string]any{
		"sessionId":    "sess-hitl-2",
		"checkpointId": int2.CheckpointID,
		"decisions": map[string]any{
			int2.Requests[0].InterruptID: map[string]any{"approved": true, "comment": "ticket-99"},
		},
	})
	reqCross := httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumePayload)))
	reqCross.Header.Set("X-User", "intruder")
	recCross := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCross, reqCross)
	if recCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-actor resume, got %d (%s)", recCross.Code, recCross.Body.String())
	}

	recRes2 := httptest.NewRecorder()
	a.Handler().ServeHTTP(recRes2, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumePayload))))
	if recRes2.Code != http.StatusOK || !strings.Contains(recRes2.Body.String(), `"finishReason":"stop"`) {
		t.Fatalf("expected resume stop stream, got %d:\n%s", recRes2.Code, recRes2.Body.String())
	}

	recSessAfter := httptest.NewRecorder()
	a.Handler().ServeHTTP(recSessAfter, httptest.NewRequest(http.MethodGet, "/api/sessions/sess-hitl-2", nil))
	if strings.Contains(recSessAfter.Body.String(), `"pendingInterrupt"`) {
		t.Fatalf("expected pendingInterrupt cleared after completion, got %s", recSessAfter.Body.String())
	}

	// 4. Verify ask_user interactive form pause + resume with formData.
	chatReq3 := `{"id":"sess-form-1","messages":[{"id":"u3","role":"user","parts":[{"type":"text","text":"configure rollout"}]}]}`
	rec3 := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chatReq3)))
	intForm := parseDataInterruptFromSSE(t, rec3.Body.String())
	if len(intForm.Requests) != 1 || intForm.Requests[0].Kind != engine.InterruptKindForm || intForm.Requests[0].Form == nil {
		t.Fatalf("expected ask_user form interrupt, got %+v", intForm)
	}
	formResumeBody, _ := json.Marshal(map[string]any{
		"sessionId":    "sess-form-1",
		"checkpointId": intForm.CheckpointID,
		"decisions": map[string]any{
			intForm.Requests[0].InterruptID: map[string]any{
				"approved": true,
				"formData": map[string]any{"region": "cn"},
			},
		},
	})
	recResForm := httptest.NewRecorder()
	a.Handler().ServeHTTP(recResForm, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(formResumeBody))))
	if !strings.Contains(recResForm.Body.String(), `"region":"cn"`) || !strings.Contains(recResForm.Body.String(), `"finishReason":"stop"`) {
		t.Fatalf("expected resumed ask_user SSE with submitted region, got:\n%s", recResForm.Body.String())
	}

	// 5. Verify per-request approvalMode="yolo" override bypasses prod confirmation.
	chatReq4 := `{"id":"sess-yolo-1","approvalMode":"yolo","messages":[{"id":"u4","role":"user","parts":[{"type":"text","text":"yolo prod restart"}]}]}`
	rec4 := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chatReq4)))
	if !strings.Contains(rec4.Body.String(), `"mode":"yolo"`) || !strings.Contains(rec4.Body.String(), `"finishReason":"stop"`) {
		t.Fatalf("expected YOLO override bypass, got:\n%s", rec4.Body.String())
	}

	execMu.Lock()
	finalCalls := execCount
	execMu.Unlock()
	if finalCalls != 3 {
		t.Fatalf("expected 3 executed restart_service calls (auto, approved, yolo), got %d", finalCalls)
	}

	// 6. Audit logs record run.interrupted, approval.resume, approval.judge, and approval.auto.
	recLogs := httptest.NewRecorder()
	a.Handler().ServeHTTP(recLogs, httptest.NewRequest(http.MethodGet, "/api/logs?limit=50", nil))
	logsBody := recLogs.Body.String()
	for _, action := range []string{`"run.interrupted"`, `"approval.resume"`, `"approval.judge"`, `"approval.auto"`} {
		if !strings.Contains(logsBody, action) {
			t.Fatalf("audit logs missing %s:\n%s", action, logsBody)
		}
	}
}

func TestP0P1IntegrationHelpersContextMountWidgetAndProgrammaticRun(t *testing.T) {
	// 1. Default constants alignment.
	if DefaultMaxSteps != 16 || DefaultMaxToolOutputBytes != 64*1024 || DefaultToolTimeout != 30*time.Second || DefaultMaxContextTokens != 128000 {
		t.Fatalf("unexpected default bounds: steps=%d out=%d timeout=%s ctx=%d",
			DefaultMaxSteps, DefaultMaxToolOutputBytes, DefaultToolTimeout, DefaultMaxContextTokens)
	}

	// 2. LLMConfigFromEnv & Builtins presets.
	t.Setenv("MYAPP_LLM_BASE_URL", "https://llm.internal/v1")
	t.Setenv("MYAPP_LLM_API_KEY", "sk-test-env")
	t.Setenv("MYAPP_LLM_MODEL", "qwen-max")
	t.Setenv("MYAPP_LLM_CONTEXT_WINDOW", "64000")
	t.Setenv("MYAPP_LLM_VISION", "true")
	t.Setenv("MYAPP_LLM_REASONING", "1")
	t.Setenv("MYAPP_LLM_REASONING_EFFORT", "high")
	llmCfg := LLMConfigFromEnv("MYAPP_LLM")
	if llmCfg.BaseURL != "https://llm.internal/v1" || llmCfg.Model != "qwen-max" || llmCfg.ContextWindow != 64000 || !llmCfg.SupportsVision || !llmCfg.SupportsReasoning || llmCfg.ReasoningEffort != "high" {
		t.Fatalf("unexpected LLMConfigFromEnv: %+v", llmCfg)
	}
	roBuiltins := BuiltinsReadOnly(".")
	if !roBuiltins.Runtime || !roBuiltins.HumanForm || roBuiltins.FS == nil || roBuiltins.FS.AllowWrite || roBuiltins.Exec == nil || roBuiltins.Exec.EnableShell {
		t.Fatalf("unexpected BuiltinsReadOnly: %+v", roBuiltins)
	}
	stdBuiltins := BuiltinsStandard(".")
	if !stdBuiltins.FS.AllowWrite || !stdBuiltins.Exec.EnableShell || !stdBuiltins.HumanForm {
		t.Fatalf("unexpected BuiltinsStandard: %+v", stdBuiltins)
	}

	// 3. ActorResolvers & ChainActorResolvers.
	resolver := ChainActorResolvers(
		BearerTokenResolver(map[string]Actor{
			"tok-admin": {ID: "admin-1", Name: "Admin", Roles: []string{"sre"}},
		}),
		HeaderActorResolver("X-Forwarded-User", "X-Forwarded-Name", "X-Forwarded-Roles"),
	)
	rTok := httptest.NewRequest(http.MethodGet, "/", nil)
	rTok.Header.Set("Authorization", "Bearer tok-admin")
	if a, err := resolver(context.Background(), rTok); err != nil || a.ID != "admin-1" {
		t.Fatalf("BearerTokenResolver failed: err=%v actor=%+v", err, a)
	}
	rHdr := httptest.NewRequest(http.MethodGet, "/", nil)
	rHdr.Header.Set("X-Forwarded-User", "bob")
	rHdr.Header.Set("X-Forwarded-Roles", "ops, viewer")
	if a, err := resolver(context.Background(), rHdr); err != nil || a.ID != "bob" || len(a.Roles) != 2 || a.Roles[1] != "viewer" {
		t.Fatalf("HeaderActorResolver failed: err=%v actor=%+v", err, a)
	}
	if _, err := StaticActorResolver(Actor{})(context.Background(), rHdr); err == nil {
		t.Fatal("StaticActorResolver with empty ID must fail closed")
	}

	// 4. Typed/Mutation tool capturing ActorFromContext, SessionIDFromContext, PageContextFromContext + Checkpoint Delete.
	type echoCtxArgs struct {
		Action string `json:"action"`
	}
	var seenActor, seenSess, seenPage string
	ctxTool := NewMutationTool("ctx_probe", "Inspect context values inside tool", func(ctx context.Context, in echoCtxArgs) (any, error) {
		if actor, ok := ActorFromContext(ctx); ok {
			seenActor = actor.ID
		}
		seenSess = SessionIDFromContext(ctx)
		if pc := PageContextFromContext(ctx); pc != nil {
			seenPage, _ = pc["page"].(string)
		}
		return map[string]string{"action": in.Action, "actor": seenActor, "session": seenSess, "page": seenPage}, nil
	})
	if ctxTool.ReadOnly() || !ctxTool.RequireConfirm() {
		t.Fatal("NewMutationTool must set ReadOnly=false and RequireConfirm=true")
	}
	_ = ctxTool.WithoutConfirm()
	if ctxTool.RequireConfirm() {
		t.Fatal("WithoutConfirm failed")
	}
	_ = ctxTool.WithConfirm().ReadOnlyTool().Writable()
	if ctxTool.ReadOnly() || !ctxTool.RequireConfirm() {
		t.Fatal("fluent Writable/WithConfirm failed")
	}

	idx0 := 0
	mockModel := &scriptedHTTPMockModel{
		turns: []*schema.Message{
			{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					Index:    &idx0,
					ID:       "call_ctx",
					Type:     "function",
					Function: schema.FunctionCall{Name: "ctx_probe", Arguments: `{"action":"restart"}`},
				}},
			},
			schema.AssistantMessage("HTTP resumed ok.", nil),
			{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					Index:    &idx0,
					ID:       "call_prog",
					Type:     "function",
					Function: schema.FunctionCall{Name: "ctx_probe", Arguments: `{"action":"check"}`},
				}},
			},
			schema.AssistantMessage("Programmatic run done.", nil),
		},
	}

	mem := NewMemoryStore()
	a, err := newWithEngine(Config{
		ApprovalMode:  ApprovalModeStrict,
		SessionStore:  mem,
		CheckpointStore: mem,
		AuditStore:    mem,
		ActorResolver: StaticActorResolver(Actor{ID: "gatex-op", Name: "GateX", Roles: []string{"sre"}}),
	}, engine.NewWithModel(mockModel))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}
	a.RegisterTools(ctxTool)

	// 5. Mount helper + /embed.js endpoint.
	mux := http.NewServeMux()
	a.Mount(mux, "/_copilot")

	recHealth := httptest.NewRecorder()
	mux.ServeHTTP(recHealth, httptest.NewRequest(http.MethodGet, "/_copilot/api/health", nil))
	if recHealth.Code != http.StatusOK || !strings.Contains(recHealth.Body.String(), `"ok"`) {
		t.Fatalf("mounted health check failed: %d %s", recHealth.Code, recHealth.Body.String())
	}

	recEmbed := httptest.NewRecorder()
	mux.ServeHTTP(recEmbed, httptest.NewRequest(http.MethodGet, "/_copilot/embed.js", nil))
	if recEmbed.Code != http.StatusOK || !strings.Contains(recEmbed.Header().Get("Content-Type"), "javascript") || !strings.Contains(recEmbed.Body.String(), "mountDrawer") || !strings.Contains(recEmbed.Body.String(), "mountInline") {
		t.Fatalf("GET /_copilot/embed.js failed: %d ct=%s", recEmbed.Code, recEmbed.Header().Get("Content-Type"))
	}

	// 6. Verify HTTP HITL -> resume preserves Actor/SessionID/PageContext & deletes checkpoints after completion.
	chatReq := `{"id":"sess-ctx-1","pageContext":{"page":"routes"},"messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"probe"}]}]}`
	recPause := httptest.NewRecorder()
	mux.ServeHTTP(recPause, httptest.NewRequest(http.MethodPost, "/_copilot/api/chat", strings.NewReader(chatReq)))
	intRes := parseDataInterruptFromSSE(t, recPause.Body.String())

	resumeReq, _ := json.Marshal(map[string]any{
		"sessionId":    "sess-ctx-1",
		"checkpointId": intRes.CheckpointID,
		"decisions":    map[string]any{intRes.Requests[0].InterruptID: map[string]any{"approved": true}},
	})
	recRes := httptest.NewRecorder()
	mux.ServeHTTP(recRes, httptest.NewRequest(http.MethodPost, "/_copilot/api/chat/resume", strings.NewReader(string(resumeReq))))
	if recRes.Code != http.StatusOK || !strings.Contains(recRes.Body.String(), `"finishReason":"stop"`) {
		t.Fatalf("resume failed: %d %s", recRes.Code, recRes.Body.String())
	}
	if seenActor != "gatex-op" || seenSess != "sess-ctx-1" || seenPage != "routes" {
		t.Fatalf("expected run context inside resumed tool, got actor=%q sess=%q page=%q", seenActor, seenSess, seenPage)
	}
	if _, ok, _ := mem.Get(context.Background(), intRes.CheckpointID); ok {
		t.Fatal("expected raw Eino checkpoint to be deleted after completion")
	}

	// 7. Programmatic agent.Run & agent.Ask (YOLO override + delta streaming + cross-actor isolation).
	var deltas strings.Builder
	out, err := a.Run(context.Background(), RunInput{
		SessionID:    "prog-sess-1",
		Actor:        Actor{ID: "prog-user", Name: "Worker"},
		Prompt:       "run diagnostic",
		PageContext:  PageContext{"page": "nodes"},
		ApprovalMode: ApprovalModeYolo,
		OnTextDelta:  func(d string) { deltas.WriteString(d) },
	})
	if err != nil {
		t.Fatalf("agent.Run failed: %v", err)
	}
	if out.Text != "Programmatic run done." || deltas.String() != "Programmatic run done." {
		t.Fatalf("unexpected programmatic output: text=%q deltas=%q", out.Text, deltas.String())
	}
	if seenActor != "prog-user" || seenSess != "prog-sess-1" || seenPage != "nodes" {
		t.Fatalf("expected run context inside agent.Run tool, got actor=%q sess=%q page=%q", seenActor, seenSess, seenPage)
	}
	if len(out.AutoApprovals) != 1 || out.AutoApprovals[0].Mode != "yolo" {
		t.Fatalf("expected YOLO auto approval record, got %+v", out.AutoApprovals)
	}
	if _, err := a.Ask(context.Background(), Actor{ID: "other"}, "hi"); err != nil {
		t.Fatalf("agent.Ask failed: %v", err)
	}
	if _, err := a.Run(context.Background(), RunInput{
		SessionID: "prog-sess-1",
		Actor:     Actor{ID: "intruder"},
		Prompt:    "hijack",
	}); err == nil {
		t.Fatal("expected ErrForbidden when another actor accesses existing session via agent.Run")
	}
}

type inspectingMockModel struct {
	mu           sync.Mutex
	seenSystems  []string
	seenInputs   [][]*schema.Message
	autoReadLog  bool
	didToolCall  bool
	lastToolBody string
}

func (m *inspectingMockModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	copied := make([]*schema.Message, len(input))
	for i, msg := range input {
		cp := *msg
		copied[i] = &cp
		if msg.Role == schema.System {
			m.seenSystems = append(m.seenSystems, msg.Content)
		}
		if msg.Role == schema.Tool {
			m.lastToolBody = msg.Content
		}
	}
	m.seenInputs = append(m.seenInputs, copied)

	if m.autoReadLog && !m.didToolCall {
		for i := len(input) - 1; i >= 0; i-- {
			if input[i].Role == schema.User {
				txt := input[i].Content
				for _, part := range input[i].UserInputMultiContent {
					if part.Type == schema.ChatMessagePartTypeText {
						txt += "\n" + part.Text
					}
				}
				if idx := strings.Index(txt, ".agentkit/uploads/"); idx >= 0 {
					end := strings.Index(txt[idx:], "`")
					if end > 0 {
						relPath := txt[idx : idx+end]
						if strings.HasSuffix(relPath, ".log") {
							m.didToolCall = true
							idx0 := 0
							return &schema.Message{
								Role: schema.Assistant,
								ToolCalls: []schema.ToolCall{{
									Index: &idx0,
									ID:    "call_read_upload",
									Type:  "function",
									Function: schema.FunctionCall{
										Name:      "read_file",
										Arguments: `{"path":"` + relPath + `"}`,
									},
								}},
							}, nil
						}
					}
				}
			}
		}
	}
	return schema.AssistantMessage("inspected-ok", nil), nil
}

func (m *inspectingMockModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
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

func (m *inspectingMockModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

func extractUserMessageText(msg *schema.Message) string {
	if msg == nil {
		return ""
	}
	if msg.Content != "" {
		return msg.Content
	}
	var sb strings.Builder
	for _, p := range msg.UserInputMultiContent {
		if p.Type == schema.ChatMessagePartTypeText && p.Text != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}

func TestWorkspaceUploadsContextAndVisionEndToEnd(t *testing.T) {
	dir := t.TempDir()
	mem := NewMemoryStore()
	mock := &inspectingMockModel{autoReadLog: true}

	a, err := newWithEngine(Config{
		Name: "upload-e2e",
		Workspace: WorkspaceConfig{
			Dir:     dir,
			Uploads: WorkspaceUploadConfig{Enabled: Bool(true)},
		},
		Builtins:        BuiltinsReadOnly(dir),
		SessionStore:    mem,
		CheckpointStore: mem,
		AuditStore:      mem,
		LLM: LLMConfig{
			Model:          "vision-pro",
			SupportsVision: true,
		},
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			u := strings.TrimSpace(r.Header.Get("X-User"))
			if u == "" {
				u = "alice"
			}
			return Actor{ID: u, Name: u}, nil
		},
	}, engine.NewWithVisionModel(mock, true))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}
	defer func() { _ = a.Close() }()

	// 1. /api/config exposes uploads capability metadata.
	recCfg := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if recCfg.Code != http.StatusOK || !strings.Contains(recCfg.Body.String(), `"uploads":{"enabled":true`) {
		t.Fatalf("expected uploads config in /api/config, got %d %s", recCfg.Code, recCfg.Body.String())
	}

	// 2. POST /api/uploads stores log file and PNG into workspace.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("sessionId", "sess-up-e2e")
	wLog, _ := mw.CreateFormFile("files", "service-err.log")
	_, _ = wLog.Write([]byte("ERROR payment timeout on node-7\n"))
	wImg, _ := mw.CreateFormFile("files", "arch.png")
	_, _ = wImg.Write(pngBytes)
	_ = mw.Close()

	recUp := httptest.NewRecorder()
	reqUp := httptest.NewRequest(http.MethodPost, "/api/uploads", &mp)
	reqUp.Header.Set("Content-Type", mw.FormDataContentType())
	a.Handler().ServeHTTP(recUp, reqUp)
	if recUp.Code != http.StatusOK {
		t.Fatalf("POST /api/uploads failed: %d %s", recUp.Code, recUp.Body.String())
	}
	var upResp struct {
		Attachments []Attachment `json:"attachments"`
	}
	if err := json.Unmarshal(recUp.Body.Bytes(), &upResp); err != nil || len(upResp.Attachments) != 2 {
		t.Fatalf("unexpected upload payload: err=%v body=%s", err, recUp.Body.String())
	}
	logAtt, imgAtt := upResp.Attachments[0], upResp.Attachments[1]

	// 3. GET /api/uploads security checks.
	recImg := httptest.NewRecorder()
	a.Handler().ServeHTTP(recImg, httptest.NewRequest(http.MethodGet, "/api/uploads/"+imgAtt.Path, nil))
	if recImg.Code != http.StatusOK || recImg.Header().Get("X-Content-Type-Options") != "nosniff" || recImg.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("unexpected GET image response: %d %v", recImg.Code, recImg.Header())
	}
	recLog := httptest.NewRecorder()
	a.Handler().ServeHTTP(recLog, httptest.NewRequest(http.MethodGet, "/api/uploads/"+logAtt.Path, nil))
	if recLog.Code != http.StatusOK || !strings.HasPrefix(recLog.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("expected attachment disposition for log file, got %d %v", recLog.Code, recLog.Header())
	}
	recBob := httptest.NewRecorder()
	reqBob := httptest.NewRequest(http.MethodGet, "/api/uploads/"+logAtt.Path, nil)
	reqBob.Header.Set("X-User", "bob")
	a.Handler().ServeHTTP(recBob, reqBob)
	if recBob.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-actor GET, got %d", recBob.Code)
	}
	recTrav := httptest.NewRecorder()
	a.Handler().ServeHTTP(recTrav, httptest.NewRequest(http.MethodGet, "/api/uploads/../secret.txt", nil))
	if recTrav.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal GET, got %d", recTrav.Code)
	}

	// 4. POST /api/chat with attachments injects workspace guidance, turn context, vision image, and read_file reads disk file.
	chatPayload, _ := json.Marshal(map[string]any{
		"id":          "sess-up-e2e",
		"attachments": []Attachment{logAtt, imgAtt},
		"messages": []map[string]any{
			{
				"id":   "u1",
				"role": "user",
				"parts": []map[string]any{
					{"type": "text", "text": "inspect attached files"},
					{"type": "file", "mediaType": logAtt.MediaType, "filename": logAtt.Name, "url": logAtt.URL},
					{"type": "file", "mediaType": imgAtt.MediaType, "filename": imgAtt.Name, "url": imgAtt.URL},
				},
			},
		},
	})
	recChat := httptest.NewRecorder()
	a.Handler().ServeHTTP(recChat, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(chatPayload)))
	if recChat.Code != http.StatusOK || !strings.Contains(recChat.Body.String(), `"finishReason":"stop"`) {
		t.Fatalf("chat with attachments failed: %d\n%s", recChat.Code, recChat.Body.String())
	}

	mock.mu.Lock()
	sys0 := mock.seenSystems[0]
	firstUserMsg := mock.seenInputs[0][len(mock.seenInputs[0])-1]
	toolBody := mock.lastToolBody
	mock.mu.Unlock()

	if !strings.Contains(sys0, "[Workspace Attachments]") || !strings.Contains(sys0, ".agentkit/uploads/") || !strings.Contains(sys0, "`read_file`") {
		t.Fatalf("expected [Workspace Attachments] guidance in system prompt, got:\n%s", sys0)
	}
	firstUserTxt := extractUserMessageText(firstUserMsg)
	if !strings.Contains(firstUserTxt, "[Uploaded Attachments (This Turn)]") || !strings.Contains(firstUserTxt, logAtt.Path) || !strings.Contains(firstUserTxt, imgAtt.Path) {
		t.Fatalf("expected uploaded attachments block in user turn, got:\n%s", firstUserTxt)
	}
	hasVisionImg := false
	for _, p := range firstUserMsg.UserInputMultiContent {
		if p.Type == schema.ChatMessagePartTypeImageURL && p.Image != nil && p.Image.Base64Data != nil && *p.Image.Base64Data != "" {
			hasVisionImg = true
		}
	}
	if !hasVisionImg {
		t.Fatalf("expected base64 vision image part to be materialized for SupportsVision=true, got %+v", firstUserMsg.UserInputMultiContent)
	}
	if !strings.Contains(toolBody, "ERROR payment timeout on node-7") {
		t.Fatalf("expected read_file to actually read uploaded workspace file, got tool output: %q", toolBody)
	}

	// Verify session detail returns attachments and clean stored user message.
	recSess := httptest.NewRecorder()
	a.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions/sess-up-e2e", nil))
	if recSess.Code != http.StatusOK || !strings.Contains(recSess.Body.String(), logAtt.Path) {
		t.Fatalf("expected attachments in GET /api/sessions/sess-up-e2e, got %d %s", recSess.Code, recSess.Body.String())
	}

	// Cross-actor and traversal attachments in POST /api/chat must be rejected before streaming.
	crossBody, _ := json.Marshal(map[string]any{
		"id":          "sess-bob",
		"attachments": []Attachment{logAtt},
		"messages":    []map[string]any{{"id": "u1", "role": "user", "parts": []map[string]string{{"type": "text", "text": "steal"}}}},
	})
	reqCrossChat := httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(crossBody))
	reqCrossChat.Header.Set("X-User", "bob")
	recCrossChat := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCrossChat, reqCrossChat)
	if recCrossChat.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-actor chat attachment, got %d %s", recCrossChat.Code, recCrossChat.Body.String())
	}

	travBody := `{"id":"sess-trav","attachments":[{"path":"../etc/passwd"}],"messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"trav"}]}]}`
	recTravChat := httptest.NewRecorder()
	a.Handler().ServeHTTP(recTravChat, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(travBody)))
	if recTravChat.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal chat attachment, got %d %s", recTravChat.Code, recTravChat.Body.String())
	}

	// 5. Turn 2 sends only the latest user message and receives [Workspace Attachments (Earlier in Session)].
	turn2Body, _ := json.Marshal(map[string]any{
		"id": "sess-up-e2e",
		"messages": []map[string]any{
			{"id": "u2", "role": "user", "parts": []map[string]string{{"type": "text", "text": "summarize findings"}}},
		},
	})
	recTurn2 := httptest.NewRecorder()
	a.Handler().ServeHTTP(recTurn2, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(turn2Body)))
	if recTurn2.Code != http.StatusOK {
		t.Fatalf("turn 2 failed: %d", recTurn2.Code)
	}
	mock.mu.Lock()
	turn2User := extractUserMessageText(mock.seenInputs[len(mock.seenInputs)-1][len(mock.seenInputs[len(mock.seenInputs)-1])-1])
	mock.mu.Unlock()
	if !strings.Contains(turn2User, "[Workspace Attachments (Earlier in Session)]") || !strings.Contains(turn2User, logAtt.Path) {
		t.Fatalf("expected earlier session attachments in turn 2, got:\n%s", turn2User)
	}

	// 6. Inline data: attachment posted to /api/chat gets materialized into workspace.
	inlineDataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)
	turn3Body, _ := json.Marshal(map[string]any{
		"id": "sess-up-e2e",
		"messages": []map[string]any{
			{
				"id":   "u3",
				"role": "user",
				"parts": []map[string]any{
					{"type": "text", "text": "check pasted image"},
					{"type": "file", "mediaType": "image/png", "filename": "pasted.png", "url": inlineDataURL},
				},
			},
		},
	})
	recTurn3 := httptest.NewRecorder()
	a.Handler().ServeHTTP(recTurn3, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(turn3Body)))
	if recTurn3.Code != http.StatusOK {
		t.Fatalf("turn 3 inline data failed: %d", recTurn3.Code)
	}
	mock.mu.Lock()
	turn3User := extractUserMessageText(mock.seenInputs[len(mock.seenInputs)-1][len(mock.seenInputs[len(mock.seenInputs)-1])-1])
	mock.mu.Unlock()
	if !strings.Contains(turn3User, "[Uploaded Attachments (This Turn)]") || !strings.Contains(turn3User, "pasted.png") {
		t.Fatalf("expected materialized inline data: attachment in turn 3, got:\n%s", turn3User)
	}

	// 7. DELETE /api/sessions/{id} cleans up uploaded files from disk.
	recDelSess := httptest.NewRecorder()
	a.Handler().ServeHTTP(recDelSess, httptest.NewRequest(http.MethodDelete, "/api/sessions/sess-up-e2e", nil))
	if recDelSess.Code != http.StatusNoContent {
		t.Fatalf("DELETE session failed: %d", recDelSess.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, logAtt.Path)); !os.IsNotExist(err) {
		t.Fatalf("expected uploaded log file to be deleted with session, stat err=%v", err)
	}

	// 8. Programmatic SaveAttachment + ListSessionAttachments + Run with RunInput.Attachments.
	savedProg, err := a.SaveAttachment(context.Background(), Actor{ID: "prog-op"}, "sess-prog-up", "prog.txt", strings.NewReader("prog-content"))
	if err != nil {
		t.Fatalf("SaveAttachment failed: %v", err)
	}
	listedProg, err := a.ListSessionAttachments(context.Background(), Actor{ID: "prog-op"}, "sess-prog-up")
	if err != nil || len(listedProg) != 1 || listedProg[0].Path != savedProg.Path {
		t.Fatalf("ListSessionAttachments failed: err=%v list=%+v", err, listedProg)
	}
	if _, err := a.Run(context.Background(), RunInput{
		SessionID:   "sess-prog-up",
		Actor:       Actor{ID: "prog-op"},
		Prompt:      "check programmatic attachment",
		Attachments: []Attachment{savedProg},
	}); err != nil {
		t.Fatalf("programmatic Run with Attachments failed: %v", err)
	}
	mock.mu.Lock()
	progUser := extractUserMessageText(mock.seenInputs[len(mock.seenInputs)-1][len(mock.seenInputs[len(mock.seenInputs)-1])-1])
	mock.mu.Unlock()
	if !strings.Contains(progUser, "[Uploaded Attachments (This Turn)]") || !strings.Contains(progUser, savedProg.Path) {
		t.Fatalf("expected attachment context in programmatic Run, got:\n%s", progUser)
	}
}

func TestPerTurnSystemTimeContextAndPromptStability(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	curTime := time.Date(2026, 12, 8, 15, 0, 0, 0, loc)
	var timeMu sync.Mutex
	nowFn := func() time.Time {
		timeMu.Lock()
		defer timeMu.Unlock()
		return curTime
	}

	mem := NewMemoryStore()
	mock := &inspectingMockModel{}
	a, err := newWithEngine(Config{
		Name:         "clock-agent",
		SystemPrompt: "Base prompt.",
		SessionStore: mem,
		Now:          nowFn,
		ActorResolver: StaticActorResolver(Actor{ID: "alice", Name: "Alice"}),
	}, engine.NewWithModel(mock))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}

	// Turn 1 via HTTP at T1
	chat1 := `{"id":"sess-time","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"check latency"}]}]}`
	rec1 := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chat1)))
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d", rec1.Code)
	}

	// Advance clock by 10m -> Turn 2 via HTTP at T2
	timeMu.Lock()
	curTime = curTime.Add(10 * time.Minute)
	timeMu.Unlock()
	chat2 := `{"id":"sess-time","messages":[{"id":"u2","role":"user","parts":[{"type":"text","text":"check again"}]}]}`
	rec2 := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chat2)))
	if rec2.Code != http.StatusOK {
		t.Fatalf("turn 2 failed: %d", rec2.Code)
	}

	mock.mu.Lock()
	sys1, sys2 := mock.seenSystems[0], mock.seenSystems[1]
	u1 := extractUserMessageText(mock.seenInputs[0][len(mock.seenInputs[0])-1])
	u2 := extractUserMessageText(mock.seenInputs[1][len(mock.seenInputs[1])-1])
	mock.mu.Unlock()

	if sys1 != sys2 {
		t.Fatalf("expected cache-stable identical system prompt across turns:\nsys1=%q\nsys2=%q", sys1, sys2)
	}
	if strings.Contains(sys1, "[System Time Context]") {
		t.Fatalf("system prompt must not contain volatile per-turn time context: %q", sys1)
	}
	if !strings.Contains(u1, "2026-12-08T15:00:00+08:00") || !strings.Contains(u2, "2026-12-08T15:10:00+08:00") {
		t.Fatalf("expected fresh timestamps per turn:\nu1=%q\nu2=%q", u1, u2)
	}

	sess, ok, err := mem.GetSession(context.Background(), "sess-time")
	if err != nil || !ok || len(sess.Messages) == 0 {
		t.Fatalf("GetSession failed: ok=%v err=%v", ok, err)
	}
	if strings.Contains(sess.Title, "System Time Context") || strings.Contains(sess.Messages[0].Content, "[System Time Context]") {
		t.Fatalf("persisted session/title must remain clean of [System Time Context]: title=%q msg=%q", sess.Title, sess.Messages[0].Content)
	}

	// Programmatic Run & Ask at T3 and T4
	timeMu.Lock()
	curTime = curTime.Add(5 * time.Minute)
	timeMu.Unlock()
	if _, err := a.Run(context.Background(), RunInput{Actor: Actor{ID: "alice"}, Prompt: "run-t3"}); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	timeMu.Lock()
	curTime = curTime.Add(5 * time.Minute)
	timeMu.Unlock()
	if _, err := a.Ask(context.Background(), Actor{ID: "alice"}, "ask-t4"); err != nil {
		t.Fatalf("Ask failed: %v", err)
	}

	mock.mu.Lock()
	u3 := extractUserMessageText(mock.seenInputs[2][len(mock.seenInputs[2])-1])
	u4 := extractUserMessageText(mock.seenInputs[3][len(mock.seenInputs[3])-1])
	mock.mu.Unlock()
	if !strings.Contains(u3, "2026-12-08T15:15:00+08:00") || !strings.Contains(u4, "2026-12-08T15:20:00+08:00") {
		t.Fatalf("expected fresh timestamps in programmatic Run/Ask:\nu3=%q\nu4=%q", u3, u4)
	}
}

func TestCustomSystemPromptExtensionAndComposition(t *testing.T) {
	wsFS := fstest.MapFS{
		"AGENTS.md": &fstest.MapFile{Data: []byte("WorkspaceRule-XYZ")},
		".agents/skills/diag/SKILL.md": &fstest.MapFile{
			Data: []byte("---\nname: diag\ndescription: Diagnostic skill\n---\nSkillBody-XYZ"),
		},
	}

	mock := &inspectingMockModel{}
	a, err := newWithEngine(Config{
		Workspace:         WorkspaceConfig{FS: wsFS},
		ExtraSystemPrompt: "Global-Rule-One",
		PromptExtenders: []PromptProvider{
			PromptSection("Tenant Policy", "Read-only prod"),
			PromptFunc(func(_ context.Context, actor Actor, pageCtx PageContext) (string, error) {
				env, _ := pageCtx["env"].(string)
				return "DynRole=" + actor.ID + " Env=" + env, nil
			}),
		},
		ActorResolver: StaticActorResolver(Actor{ID: "sre-1", Name: "SRE", Roles: []string{"ops"}}),
	}, engine.NewWithModel(mock))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}

	// 1. Default prompt + workspace + ExtraSystemPrompt + PromptExtenders
	if _, err := a.Run(context.Background(), RunInput{
		Actor:       Actor{ID: "sre-1", Name: "SRE", Roles: []string{"ops"}},
		Prompt:      "hello",
		PageContext: PageContext{"env": "prod"},
	}); err != nil {
		t.Fatalf("Run 1 failed: %v", err)
	}

	mock.mu.Lock()
	sys1 := mock.seenSystems[0]
	mock.mu.Unlock()
	for _, want := range []string{
		"[Authenticated Actor]",
		"[Current Host Page Context]",
		"WorkspaceRule-XYZ",
		"SkillBody-XYZ",
		"Global-Rule-One",
		"[Tenant Policy]\nRead-only prod",
		"DynRole=sre-1 Env=prod",
	} {
		if !strings.Contains(sys1, want) {
			t.Fatalf("sys1 missing %q:\n%s", want, sys1)
		}
	}

	// 2. Runtime AppendSystemPrompt + ExtendSystemPrompt + per-run ExtraSystemPrompt
	a.AppendSystemPrompt("Runtime-Static-Rule")
	a.ExtendSystemPrompt(PromptSection("Runtime Dynamic", "Feature-X enabled"))
	if _, err := a.Run(context.Background(), RunInput{
		Actor:             Actor{ID: "sre-1"},
		Prompt:            "hello-2",
		PageContext:       PageContext{"env": "staging"},
		ExtraSystemPrompt: "Per-Run-Directive",
	}); err != nil {
		t.Fatalf("Run 2 failed: %v", err)
	}
	mock.mu.Lock()
	sys2 := mock.seenSystems[1]
	mock.mu.Unlock()

	ordered := []string{
		"WorkspaceRule-XYZ",
		"Global-Rule-One",
		"Runtime-Static-Rule",
		"[Tenant Policy]",
		"DynRole=sre-1 Env=staging",
		"[Runtime Dynamic]\nFeature-X enabled",
		"Per-Run-Directive",
	}
	lastIdx := -1
	for _, tok := range ordered {
		idx := strings.Index(sys2, tok)
		if idx <= lastIdx {
			t.Fatalf("expected %q after index %d in sys2, got %d:\n%s", tok, lastIdx, idx, sys2)
		}
		lastIdx = idx
	}

	// Per-run ExtraSystemPrompt must not leak to subsequent runs; SetPromptProvider + ComposePromptProviders replaces base cleanly.
	a.SetPromptProvider(ComposePromptProviders(
		PromptSection("Base Override", "Custom base"),
		PromptSection("", "   "),
		PromptSection("Second", "Part two"),
	))
	if _, err := a.Run(context.Background(), RunInput{
		Actor:  Actor{ID: "sre-1"},
		Prompt: "hello-3",
	}); err != nil {
		t.Fatalf("Run 3 failed: %v", err)
	}
	mock.mu.Lock()
	sys3 := mock.seenSystems[2]
	mock.mu.Unlock()
	if !strings.Contains(sys3, "[Base Override]\nCustom base") || !strings.Contains(sys3, "[Second]\nPart two") {
		t.Fatalf("expected composed base prompt in sys3:\n%s", sys3)
	}
	if !strings.Contains(sys3, "WorkspaceRule-XYZ") || !strings.Contains(sys3, "Runtime-Static-Rule") {
		t.Fatalf("expected workspace and extenders preserved after SetPromptProvider:\n%s", sys3)
	}
	if strings.Contains(sys3, "Per-Run-Directive") {
		t.Fatalf("RunInput.ExtraSystemPrompt leaked to subsequent run:\n%s", sys3)
	}
}

type toolCapturingMockModel struct {
	mu           sync.Mutex
	seenToolSets [][]string
	triggerTool  string
}

func (m *toolCapturingMockModel) Generate(_ context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	if commonOpts := model.GetCommonOptions(nil, opts...); commonOpts != nil && len(commonOpts.Tools) > 0 {
		names := make([]string, len(commonOpts.Tools))
		for i, ti := range commonOpts.Tools {
			names[i] = ti.Name
		}
		m.mu.Lock()
		m.seenToolSets = append(m.seenToolSets, names)
		m.mu.Unlock()
	}
	for i := len(input) - 1; i >= 0; i-- {
		if input[i].Role == schema.Tool {
			return schema.AssistantMessage("done:"+input[i].Content, nil), nil
		}
	}
	m.mu.Lock()
	trig := m.triggerTool
	m.mu.Unlock()
	if trig != "" {
		return &schema.Message{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{
				{
					ID:       "tc-cap-1",
					Type:     "function",
					Function: schema.FunctionCall{Name: trig, Arguments: `{}`},
				},
			},
		}, nil
	}
	return schema.AssistantMessage("ok", nil), nil
}

func (m *toolCapturingMockModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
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

func (m *toolCapturingMockModel) WithTools(tools []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	names := make([]string, len(tools))
	for i, ti := range tools {
		names[i] = ti.Name
	}
	m.mu.Lock()
	m.seenToolSets = append(m.seenToolSets, names)
	m.mu.Unlock()
	return m, nil
}

func TestPerActorToolAuthorizationForbiddenAndOverridePolicy(t *testing.T) {
	mem := NewMemoryStore()
	mock := &toolCapturingMockModel{triggerTool: "admin_tool"}

	var adminToolCalls atomic.Int32
	type emptyIn struct{}
	publicTool := NewTypedTool("public_tool", "Public read tool", func(_ context.Context, _ emptyIn) (any, error) {
		return "pub", nil
	})
	adminTool := NewTypedTool("admin_tool", "Platform admin only tool", func(_ context.Context, _ emptyIn) (any, error) {
		adminToolCalls.Add(1)
		return "adm", nil
	}).Writable().WithConfirm().RequireRoles("platform_admin")
	vipTool := NewTypedTool("vip_tool", "VIP allow tool", func(_ context.Context, _ emptyIn) (any, error) {
		return "vip", nil
	}).Allow(func(_ context.Context, actor Actor) bool {
		return actor.Meta["vip"] == "1"
	})
	secretTool := NewTypedTool("secret_tool", "Filtered via Config.ToolFilter", func(_ context.Context, _ emptyIn) (any, error) {
		return "sec", nil
	})

	a, err := newWithEngine(Config{
		ApprovalMode:    ApprovalModeStrict,
		SessionStore:    mem,
		CheckpointStore: mem,
		AuditStore:      mem,
		ApprovalModeOverridePolicy: func(_ context.Context, actor Actor) bool {
			for _, r := range actor.Roles {
				if r == "platform_admin" {
					return true
				}
			}
			return false
		},
		ToolFilter: func(_ context.Context, actor Actor, tl Tool) bool {
			if tl.Name() == "secret_tool" {
				for _, r := range actor.Roles {
					if r == "platform_admin" {
						return true
					}
				}
				return false
			}
			return true
		},
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			switch r.Header.Get("X-User") {
			case "":
				return Actor{}, ErrUnauthenticated
			case "denied":
				return Actor{}, ErrForbidden
			case "member":
				return Actor{ID: "m1", Roles: []string{"member"}}, nil
			case "vip":
				return Actor{ID: "v1", Roles: []string{"member"}, Meta: map[string]string{"vip": "1"}}, nil
			case "admin":
				return Actor{ID: "a1", Roles: []string{"platform_admin"}}, nil
			default:
				return Actor{}, ErrUnauthenticated
			}
		},
	}, engine.NewWithModel(mock))
	if err != nil {
		t.Fatalf("newWithEngine failed: %v", err)
	}
	a.RegisterTools(publicTool, adminTool, vipTool, secretTool)

	// 1. Unauthenticated -> 401; ErrForbidden -> 403.
	recUnauth := httptest.NewRecorder()
	a.Handler().ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated, got %d", recUnauth.Code)
	}
	recForbid := httptest.NewRecorder()
	reqForbid := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	reqForbid.Header.Set("X-User", "denied")
	a.Handler().ServeHTTP(recForbid, reqForbid)
	if recForbid.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for ErrForbidden, got %d", recForbid.Code)
	}

	// 2. /api/config per-actor tools + approval override flag.
	getCfg := func(user string) string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
		req.Header.Set("X-User", user)
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/api/config(%s) status=%d %s", user, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	cfgMember := getCfg("member")
	if !strings.Contains(cfgMember, "public_tool") || strings.Contains(cfgMember, "admin_tool") || strings.Contains(cfgMember, "vip_tool") || strings.Contains(cfgMember, "secret_tool") {
		t.Fatalf("unexpected tools for member: %s", cfgMember)
	}
	if strings.Contains(cfgMember, `"allowApprovalModeOverride":true`) {
		t.Fatalf("member must not be allowed to override approval mode: %s", cfgMember)
	}

	cfgVIP := getCfg("vip")
	if !strings.Contains(cfgVIP, "public_tool") || !strings.Contains(cfgVIP, "vip_tool") || strings.Contains(cfgVIP, "admin_tool") {
		t.Fatalf("unexpected tools for vip: %s", cfgVIP)
	}

	cfgAdmin := getCfg("admin")
	if !strings.Contains(cfgAdmin, "public_tool") || !strings.Contains(cfgAdmin, "admin_tool") || !strings.Contains(cfgAdmin, "secret_tool") || strings.Contains(cfgAdmin, "vip_tool") {
		t.Fatalf("unexpected tools for admin: %s", cfgAdmin)
	}
	if !strings.Contains(cfgAdmin, `"allowApprovalModeOverride":true`) {
		t.Fatalf("admin should be allowed to override approval mode: %s", cfgAdmin)
	}

	// 3. Programmatic Run enforces per-actor tool filtering:
	// even if a model hallucinates admin_tool for member, it is absent from toolsNode, never executes,
	// and receives a recoverable unknown-tool refusal.
	resMember, err := a.Run(context.Background(), RunInput{
		Actor:  Actor{ID: "m1", Roles: []string{"member"}},
		Prompt: "check",
	})
	if err != nil {
		t.Fatalf("expected recoverable unknown-tool error for hallucinated admin_tool, got err=%v", err)
	}
	if adminToolCalls.Load() != 0 {
		t.Fatalf("expected admin_tool not executed for member, got %d calls", adminToolCalls.Load())
	}
	if !strings.Contains(resMember.Text, "unknown tool") || !strings.Contains(resMember.Text, "admin_tool") {
		t.Fatalf("expected unknown tool refusal for admin_tool, got %q", resMember.Text)
	}
	mock.mu.Lock()
	memberToolSet := strings.Join(mock.seenToolSets[len(mock.seenToolSets)-1], ",")
	mock.mu.Unlock()
	if memberToolSet != "public_tool" {
		t.Fatalf("expected only public_tool passed to LLM for member, got %q", memberToolSet)
	}

	// 4. Admin overriding approvalMode=yolo executes admin_tool without interrupt,
	// whereas member never receives admin_tool on HTTP /api/chat and cannot override strict mode.
	chatAdmin := `{"id":"sess-adm","approvalMode":"yolo","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"run admin_tool"}]}]}`
	recAdminChat := httptest.NewRecorder()
	reqAdminChat := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chatAdmin))
	reqAdminChat.Header.Set("X-User", "admin")
	a.Handler().ServeHTTP(recAdminChat, reqAdminChat)
	if recAdminChat.Code != http.StatusOK || !strings.Contains(recAdminChat.Body.String(), `"done:adm"`) {
		t.Fatalf("expected admin yolo override to execute admin_tool, code=%d body=%s", recAdminChat.Code, recAdminChat.Body.String())
	}
	if adminToolCalls.Load() != 1 {
		t.Fatalf("expected admin_tool executed once for admin, got %d", adminToolCalls.Load())
	}

	// Switch mock to trigger confirmTool that member IS allowed to call, and confirm member stays in strict mode (interrupted despite approvalMode=yolo).
	confirmPubTool := NewTypedTool("pub_confirm_tool", "Public confirmable tool", func(_ context.Context, _ emptyIn) (any, error) {
		return "pub-confirmed", nil
	}).Writable().WithConfirm()
	a.RegisterTools(confirmPubTool)
	mock.mu.Lock()
	mock.triggerTool = "pub_confirm_tool"
	mock.mu.Unlock()
	chatMemberConfirm := `{"id":"sess-mem-strict","approvalMode":"yolo","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"run pub_confirm_tool"}]}]}`
	recMemStrict := httptest.NewRecorder()
	reqMemStrict := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(chatMemberConfirm))
	reqMemStrict.Header.Set("X-User", "member")
	a.Handler().ServeHTTP(recMemStrict, reqMemStrict)
	if recMemStrict.Code != http.StatusOK || !strings.Contains(recMemStrict.Body.String(), `"type":"data-interrupt"`) {
		t.Fatalf("expected member to remain in strict mode despite approvalMode=yolo, got code=%d body=%s", recMemStrict.Code, recMemStrict.Body.String())
	}
	mock.mu.Lock()
	httpMemberTools := strings.Join(mock.seenToolSets[len(mock.seenToolSets)-1], ",")
	mock.mu.Unlock()
	if httpMemberTools != "public_tool,pub_confirm_tool" {
		t.Fatalf("expected HTTP /api/chat for member to pass only public_tool,pub_confirm_tool, got %q", httpMemberTools)
	}
}

func TestConfigAuthGatingAndUnauthenticatedRedaction(t *testing.T) {
	dir := t.TempDir()
	wsFS := fstest.MapFS{
		"AGENTS.md":                 &fstest.MapFile{Data: []byte("SecretPGTableTopology")},
		".agents/skills/db/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: db\ndescription: DB triage\n---\nDetails")},
	}

	resolver := func(_ context.Context, r *http.Request) (Actor, error) {
		switch r.Header.Get("X-Token") {
		case "ok":
			return Actor{ID: "ops-1", Roles: []string{"admin"}}, nil
		case "member":
			return Actor{}, ErrForbidden
		default:
			return Actor{}, ErrUnauthenticated
		}
	}

	// Case 1: RequireAuthForConfig = false -> /api/config returns 200 to unauthenticated callers
	// but strips workspaceRoot, agentsMDPath, agentsMDPreview, uploads, tools, skills, commands.
	aPublicCfg, err := newWithEngine(Config{
		UI:                        UIConfig{Title: "Public Header"},
		AllowApprovalModeOverride: true,
		Workspace:                 WorkspaceConfig{FS: wsFS, Dir: dir},
		Builtins:                  BuiltinsReadOnly(dir),
		ActorResolver:             resolver,
	}, engine.NewWithModel(&staticMockModel{reply: "ok"}))
	if err != nil {
		t.Fatalf("newWithEngine(public config): %v", err)
	}
	defer func() { _ = aPublicCfg.Close() }()

	recAnon := httptest.NewRecorder()
	aPublicCfg.Handler().ServeHTTP(recAnon, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if recAnon.Code != http.StatusOK {
		t.Fatalf("expected 200 for unauth /api/config, got %d", recAnon.Code)
	}
	anonBody := recAnon.Body.String()
	for _, forbidden := range []string{"SecretPGTableTopology", "AGENTS.md", "read_file", `"skills":[`, `"commands":[`, `"workspaceRoot":`, `"enabled":true`, `"allowApprovalModeOverride":true`} {
		if strings.Contains(anonBody, forbidden) {
			t.Fatalf("unauthenticated /api/config leaked %q in %s", forbidden, anonBody)
		}
	}

	recAuthed := httptest.NewRecorder()
	reqAuthed := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	reqAuthed.Header.Set("X-Token", "ok")
	aPublicCfg.Handler().ServeHTTP(recAuthed, reqAuthed)
	if recAuthed.Code != http.StatusOK || !strings.Contains(recAuthed.Body.String(), "SecretPGTableTopology") || !strings.Contains(recAuthed.Body.String(), "read_file") {
		t.Fatalf("authenticated /api/config missing expected metadata: %d %s", recAuthed.Code, recAuthed.Body.String())
	}

	// Case 2: RequireAuthForConfig = true -> 401 when missing, 403 when forbidden, 200 when authorized.
	aStrictCfg, err := newWithEngine(Config{
		RequireAuthForConfig: true,
		Workspace:            WorkspaceConfig{FS: wsFS, Dir: dir},
		Builtins:             BuiltinsReadOnly(dir),
		ActorResolver:        resolver,
	}, engine.NewWithModel(&staticMockModel{reply: "ok"}))
	if err != nil {
		t.Fatalf("newWithEngine(strict config): %v", err)
	}
	defer func() { _ = aStrictCfg.Close() }()

	rec401 := httptest.NewRecorder()
	aStrictCfg.Handler().ServeHTTP(rec401, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for strict config, got %d", rec401.Code)
	}

	rec403 := httptest.NewRecorder()
	req403 := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req403.Header.Set("X-Token", "member")
	aStrictCfg.Handler().ServeHTTP(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for strict config, got %d", rec403.Code)
	}

	rec200 := httptest.NewRecorder()
	req200 := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req200.Header.Set("X-Token", "ok")
	aStrictCfg.Handler().ServeHTTP(rec200, req200)
	if rec200.Code != http.StatusOK || !strings.Contains(rec200.Body.String(), "SecretPGTableTopology") {
		t.Fatalf("expected 200 for authorized strict config, got %d %s", rec200.Code, rec200.Body.String())
	}
}

func TestProductUXAllNineScenarios(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "sample.txt"), []byte("line1\nKEY=GREEN_OK\n"), 0o600); err != nil {
		t.Fatalf("seed sample.txt: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "logs"), 0o755); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "logs", "app.log"), []byte("INFO boot\nERROR upstream_timeout id=7\n"), 0o600); err != nil {
		t.Fatalf("seed app.log: %v", err)
	}

	type tcSpec struct {
		id, name, args string
	}
	writeMockOpenAI := func(w http.ResponseWriter, stream bool, id string, calls []tcSpec, content string) {
		if !stream {
			w.Header().Set("Content-Type", "application/json")
			msg := map[string]any{"role": "assistant", "content": content}
			finish := "stop"
			if len(calls) > 0 {
				finish = "tool_calls"
				tcs := make([]map[string]any, 0, len(calls))
				for _, tc := range calls {
					tcs = append(tcs, map[string]any{
						"id":       tc.id,
						"type":     "function",
						"function": map[string]any{"name": tc.name, "arguments": tc.args},
					})
				}
				msg = map[string]any{"role": "assistant", "tool_calls": tcs}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": id, "object": "chat.completion", "created": 1733600000, "model": "ux-mock",
				"choices": []map[string]any{{"index": 0, "finish_reason": finish, "message": msg}},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var chunk map[string]any
		if len(calls) > 0 {
			tcs := make([]map[string]any, 0, len(calls))
			for i, tc := range calls {
				tcs = append(tcs, map[string]any{
					"index":    i,
					"id":       tc.id,
					"type":     "function",
					"function": map[string]any{"name": tc.name, "arguments": tc.args},
				})
			}
			chunk = map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": 1733600000, "model": "ux-mock",
				"choices": []map[string]any{{"index": 0, "finish_reason": "tool_calls", "delta": map[string]any{"role": "assistant", "tool_calls": tcs}}},
			}
		} else {
			chunk = map[string]any{
				"id": id, "object": "chat.completion.chunk", "created": 1733600000, "model": "ux-mock",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "delta": map[string]any{"role": "assistant", "content": content}}},
			}
		}
		raw, _ := json.Marshal(chunk)
		_, _ = w.Write([]byte("data: " + string(raw) + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}

	var mu sync.Mutex
	var judgeCalls int
	mockSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		bodyStr := string(rawBody)
		var req struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(rawBody, &req)

		var sysText, lastUser string
		hasTool := false
		for _, m := range req.Messages {
			switch m.Role {
			case "system":
				if s, ok := m.Content.(string); ok {
					sysText += s
				}
			case "user":
				if s, ok := m.Content.(string); ok {
					lastUser = s
				}
			case "tool":
				hasTool = true
			}
		}

		// Sidecar auto-approval judge
		if strings.Contains(sysText, "security gatekeeper") {
			mu.Lock()
			judgeCalls++
			mu.Unlock()
			if strings.Contains(bodyStr, "SAFE_SHELL_OK") {
				writeMockOpenAI(w, req.Stream, "j-ok", nil, `{"requireHuman":false,"riskLevel":"low","reason":"safe echo"}`)
				return
			}
			writeMockOpenAI(w, req.Stream, "j-deny", nil, `{"requireHuman":true,"riskLevel":"high","reason":"needs human"}`)
			return
		}
		// Session compactor summary
		if strings.Contains(sysText, "conversation compactor") {
			writeMockOpenAI(w, req.Stream, "sum-1", nil, "* Compacted UX summary cleanly.")
			return
		}

		switch {
		case strings.Contains(lastUser, "scenario1_readonly_cmd"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s1-calls", []tcSpec{
					{id: "c1", name: "run_cmd", args: `{"command":"pwd"}`},
					{id: "c2", name: "run_cmd", args: `{"command":"uname","args":["-a"]}`},
					{id: "c3", name: "run_cmd", args: `{"command":"date"}`},
				}, "")
				return
			}
			writeMockOpenAI(w, req.Stream, "s1-done", nil, "Scenario 1 complete.")

		case strings.Contains(lastUser, "scenario2_fs_search"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s2-calls", []tcSpec{
					{id: "c2a", name: "find_files", args: `{"pattern":"*"}`},
					{id: "c2b", name: "grep_search", args: `{"query":"upstream_timeout"}`},
					{id: "c2c", name: "read_file", args: `{"path":"sample.txt"}`},
					{id: "c2d", name: "tail_file", args: `{"path":"logs/app.log","lines":2}`},
				}, "")
				return
			}
			if !strings.Contains(bodyStr, "GREEN_OK") || !strings.Contains(bodyStr, "upstream_timeout") {
				t.Errorf("Scenario 2 tool outputs missing expected workspace contents: %s", bodyStr)
			}
			writeMockOpenAI(w, req.Stream, "s2-done", nil, "Scenario 2 verified GREEN_OK.")

		case strings.Contains(lastUser, "scenario2_extra"):
			writeMockOpenAI(w, req.Stream, "s2-extra", nil, "Extra turn for compaction.")

		case strings.Contains(lastUser, "scenario3_approve_write"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s3-call", []tcSpec{{id: "c3", name: "write_file", args: `{"path":"approved.txt","content":"WRITTEN_OK\n"}`}}, "")
				return
			}
			writeMockOpenAI(w, req.Stream, "s3-done", nil, "Scenario 3 write approved and saved.")

		case strings.Contains(lastUser, "scenario4_reject_delete"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s4-call", []tcSpec{{id: "c4", name: "delete_file", args: `{"path":"sample.txt"}`}}, "")
				return
			}
			if !strings.Contains(bodyStr, "keep-file") {
				t.Errorf("Scenario 4 rejection comment missing in resumed tool result: %s", bodyStr)
			}
			writeMockOpenAI(w, req.Stream, "s4-done", nil, "Scenario 4 delete rejected; sample.txt preserved.")

		case strings.Contains(lastUser, "scenario5_safe_shell"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s5a", []tcSpec{{id: "c5a", name: "run_shell", args: `{"script":"echo SAFE_SHELL_OK"}`}}, "")
				return
			}
			writeMockOpenAI(w, req.Stream, "s5a-done", nil, "Safe shell ran.")

		case strings.Contains(lastUser, "scenario5_deny_shell"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s5b", []tcSpec{{id: "c5b", name: "run_shell", args: `{"script":"rm -rf /"}`}}, "")
				return
			}
			if !strings.Contains(bodyStr, "blocked by safety policy") {
				t.Errorf("Scenario 5 expected denylist block error, got: %s", bodyStr)
			}
			writeMockOpenAI(w, req.Stream, "s5b-done", nil, "Dangerous command was blocked.")

		case strings.Contains(lastUser, "scenario6_ask_form"):
			if !hasTool {
				writeMockOpenAI(w, req.Stream, "s6", []tcSpec{{
					id:   "c6",
					name: "ask_user",
					args: `{"title":"Target Env","fields":[{"name":"env","label":"Env","type":"text","required":true}]}`,
				}}, "")
				return
			}
			if !strings.Contains(bodyStr, "prod-east") {
				t.Errorf("Scenario 6 missing form submission value: %s", bodyStr)
			}
			writeMockOpenAI(w, req.Stream, "s6-done", nil, "Confirmed target env=prod-east.")

		case strings.Contains(lastUser, "scenario8_upload_read"):
			if !hasTool {
				var uploadPath string
				for _, m := range req.Messages {
					if m.Role == "user" {
						if s, ok := m.Content.(string); ok {
							for _, tok := range strings.Fields(s) {
								if strings.Contains(tok, ".agentkit/uploads/") {
									uploadPath = strings.Trim(tok, "`\"',.")
									break
								}
							}
						}
					}
				}
				argsJSON, _ := json.Marshal(map[string]any{"path": uploadPath, "query": "UPLOAD_SIG_88"})
				writeMockOpenAI(w, req.Stream, "s8", []tcSpec{{id: "c8", name: "grep_search", args: string(argsJSON)}}, "")
				return
			}
			if !strings.Contains(bodyStr, "UPLOAD_SIG_88") {
				t.Errorf("Scenario 8 grep_search did not find upload marker: %s", bodyStr)
			}
			writeMockOpenAI(w, req.Stream, "s8-done", nil, "Analyzed upload UPLOAD_SIG_88.")

		case strings.Contains(lastUser, "scenario9_slow_cancel"):
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
				writeMockOpenAI(w, req.Stream, "s9-slow", nil, "too slow")
			}

		case strings.Contains(lastUser, "scenario9_upstream_502"):
			w.WriteHeader(http.StatusBadGateway)
			return

		default:
			writeMockOpenAI(w, req.Stream, "ok", nil, "FOLLOWUP_OK")
		}
	}))
	defer mockSrv.Close()

	store := NewMemoryStore()
	ag, err := New(Config{
		Name:                      "ux-ops",
		LLM:                       LLMConfig{BaseURL: mockSrv.URL + "/v1", APIKey: "sk-mock", Model: "ux-mock", SupportsReasoning: true, ReasoningEffort: "low"},
		Builtins:                  BuiltinsStandard(wsDir),
		Workspace: WorkspaceConfig{
			Dir:     wsDir,
			Uploads: WorkspaceUploadConfig{Enabled: Bool(true)},
		},
		SessionStore:              store,
		CheckpointStore:           store,
		AuditStore:                store,
		ApprovalMode:              ApprovalModeAuto,
		AllowApprovalModeOverride: true,
		ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
			if r.Header.Get("X-User") == "ops" {
				return Actor{ID: "ops-1", Name: "Ops", Roles: []string{"platform_admin"}}, nil
			}
			return Actor{}, ErrUnauthenticated
		},
	})
	if err != nil {
		t.Fatalf("agentkit.New: %v", err)
	}
	defer func() { _ = ag.Close() }()
	h := ag.HandlerAt("/_ops")

	doJSON := func(method, p string, payload any) *httptest.ResponseRecorder {
		var body io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			body = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, "/_ops"+p, body)
		req.Header.Set("X-User", "ops")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1. Parallel read-only run_cmd -> 0 judge calls, 3/3 distinct auto audit records
	w1 := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-1", "approvalMode": "auto",
		"messages": []map[string]any{{"id": "u1", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario1_readonly_cmd"}}}},
	})
	if w1.Code != http.StatusOK || !strings.Contains(w1.Body.String(), "Scenario 1 complete.") {
		t.Fatalf("S1 failed: %d %s", w1.Code, w1.Body.String())
	}
	mu.Lock()
	if judgeCalls != 0 {
		mu.Unlock()
		t.Fatalf("S1 expected 0 judge calls for exempt read-only commands, got %d", judgeCalls)
	}
	mu.Unlock()
	auds1, _ := store.ListAudits(context.Background(), AuditQuery{SessionID: "ux-1", Action: "approval.auto", Limit: 20})
	if len(auds1) != 3 {
		t.Fatalf("S1 expected 3/3 approval.auto audit logs, got %d", len(auds1))
	}

	// 2. FS search & read + extra turn for Scenario 7 compaction
	w2 := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-2", "approvalMode": "auto",
		"messages": []map[string]any{{"id": "u2", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario2_fs_search"}}}},
	})
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), "Scenario 2 verified GREEN_OK.") {
		t.Fatalf("S2 failed: %d %s", w2.Code, w2.Body.String())
	}
	w2b := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-2", "approvalMode": "auto",
		"messages": []map[string]any{
			{"id": "u2b", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario2_extra"}}},
		},
	})
	if w2b.Code != http.StatusOK {
		t.Fatalf("S2 extra turn failed: %d %s", w2b.Code, w2b.Body.String())
	}

	// 3. Strict HITL Approve (write_file)
	w3 := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-3", "approvalMode": "strict",
		"messages": []map[string]any{{"id": "u3", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario3_approve_write"}}}},
	})
	if w3.Code != http.StatusOK || !strings.Contains(w3.Body.String(), `"type":"data-interrupt"`) {
		t.Fatalf("S3 expected interrupt: %d %s", w3.Code, w3.Body.String())
	}
	if _, err := os.Stat(filepath.Join(wsDir, "approved.txt")); !os.IsNotExist(err) {
		t.Fatal("S3 file must not exist before approval")
	}
	var s3Sess struct {
		PendingInterrupt *struct {
			CheckpointID string `json:"checkpointId"`
			Requests     []struct {
				InterruptID string `json:"interruptId"`
			} `json:"requests"`
		} `json:"pendingInterrupt"`
	}
	_ = json.Unmarshal(doJSON(http.MethodGet, "/api/sessions/ux-3", nil).Body.Bytes(), &s3Sess)
	if s3Sess.PendingInterrupt == nil || len(s3Sess.PendingInterrupt.Requests) != 1 {
		t.Fatalf("S3 missing pendingInterrupt on GET session")
	}
	w3Res := doJSON(http.MethodPost, "/api/chat/resume", map[string]any{
		"sessionId": "ux-3", "checkpointId": s3Sess.PendingInterrupt.CheckpointID, "approvalMode": "strict",
		"decisions": map[string]any{s3Sess.PendingInterrupt.Requests[0].InterruptID: map[string]any{"approved": true}},
	})
	if w3Res.Code != http.StatusOK || !strings.Contains(w3Res.Body.String(), "Scenario 3 write approved and saved.") {
		t.Fatalf("S3 resume failed: %d %s", w3Res.Code, w3Res.Body.String())
	}
	if data, err := os.ReadFile(filepath.Join(wsDir, "approved.txt")); err != nil || string(data) != "WRITTEN_OK\n" {
		t.Fatalf("S3 file content mismatch: err=%v data=%q", err, string(data))
	}

	// 4. Strict HITL Reject (delete_file)
	doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-4", "approvalMode": "strict",
		"messages": []map[string]any{{"id": "u4", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario4_reject_delete"}}}},
	})
	var s4Sess struct {
		PendingInterrupt *struct {
			CheckpointID string `json:"checkpointId"`
			Requests     []struct {
				InterruptID string `json:"interruptId"`
			} `json:"requests"`
		} `json:"pendingInterrupt"`
	}
	_ = json.Unmarshal(doJSON(http.MethodGet, "/api/sessions/ux-4", nil).Body.Bytes(), &s4Sess)
	w4Res := doJSON(http.MethodPost, "/api/chat/resume", map[string]any{
		"sessionId": "ux-4", "checkpointId": s4Sess.PendingInterrupt.CheckpointID, "approvalMode": "strict",
		"decisions": map[string]any{s4Sess.PendingInterrupt.Requests[0].InterruptID: map[string]any{"approved": false, "comment": "keep-file"}},
	})
	if w4Res.Code != http.StatusOK || !strings.Contains(w4Res.Body.String(), "sample.txt preserved.") {
		t.Fatalf("S4 reject resume failed: %d %s", w4Res.Code, w4Res.Body.String())
	}
	if _, err := os.Stat(filepath.Join(wsDir, "sample.txt")); err != nil {
		t.Fatalf("S4 sample.txt should still exist after rejection: %v", err)
	}

	// 5. run_shell Auto judge + YOLO denylist protection
	w5a := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-5a", "approvalMode": "auto",
		"messages": []map[string]any{{"id": "u5a", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario5_safe_shell"}}}},
	})
	if w5a.Code != http.StatusOK || !strings.Contains(w5a.Body.String(), "SAFE_SHELL_OK") {
		t.Fatalf("S5 safe shell failed: %d %s", w5a.Code, w5a.Body.String())
	}
	w5b := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-5b", "approvalMode": "yolo",
		"messages": []map[string]any{{"id": "u5b", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario5_deny_shell"}}}},
	})
	if w5b.Code != http.StatusOK || !strings.Contains(w5b.Body.String(), "blocked by safety policy") {
		t.Fatalf("S5 deny pattern failed: %d %s", w5b.Code, w5b.Body.String())
	}

	// 6. Interactive form (ask_user)
	doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-6", "approvalMode": "auto",
		"messages": []map[string]any{{"id": "u6", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario6_ask_form"}}}},
	})
	var s6Sess struct {
		PendingInterrupt *struct {
			CheckpointID string `json:"checkpointId"`
			Requests     []struct {
				InterruptID string `json:"interruptId"`
				Kind        string `json:"kind"`
			} `json:"requests"`
		} `json:"pendingInterrupt"`
	}
	_ = json.Unmarshal(doJSON(http.MethodGet, "/api/sessions/ux-6", nil).Body.Bytes(), &s6Sess)
	if s6Sess.PendingInterrupt == nil || s6Sess.PendingInterrupt.Requests[0].Kind != "form" {
		t.Fatalf("S6 expected form interrupt")
	}
	w6Res := doJSON(http.MethodPost, "/api/chat/resume", map[string]any{
		"sessionId": "ux-6", "checkpointId": s6Sess.PendingInterrupt.CheckpointID,
		"decisions": map[string]any{s6Sess.PendingInterrupt.Requests[0].InterruptID: map[string]any{"approved": true, "formData": map[string]any{"env": "prod-east"}}},
	})
	if w6Res.Code != http.StatusOK || !strings.Contains(w6Res.Body.String(), "Confirmed target env=prod-east.") {
		t.Fatalf("S6 form resume failed: %d %s", w6Res.Code, w6Res.Body.String())
	}

	// 7. Slash commands + Session list + Compact + Delete
	if w := doJSON(http.MethodPost, "/api/commands/help", map[string]any{}); w.Code != http.StatusOK {
		t.Fatalf("S7 /help failed: %d", w.Code)
	}
	if w := doJSON(http.MethodPost, "/api/commands/status", map[string]any{}); w.Code != http.StatusOK {
		t.Fatalf("S7 /status failed: %d", w.Code)
	}
	if w := doJSON(http.MethodPost, "/api/sessions/ux-2/compact", map[string]any{}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"compacted":`) {
		t.Fatalf("S7 compact failed: %d %s", w.Code, w.Body.String())
	}
	if w := doJSON(http.MethodDelete, "/api/sessions/ux-1", nil); w.Code != http.StatusNoContent {
		t.Fatalf("S7 delete expected 204, got %d", w.Code)
	}

	// 8. Upload >64 KiB + chat grep_search + /api/logs distinct audit IDs
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("sessionId", "ux-8")
	fw, _ := mw.CreateFormFile("files", "big.log")
	_, _ = fw.Write(bytes.Repeat([]byte("INFO line\n"), 8000))
	_, _ = fw.Write([]byte("ERROR UPLOAD_SIG_88\n"))
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/_ops/api/uploads", &mp)
	upReq.Header.Set("X-User", "ops")
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	wUp := httptest.NewRecorder()
	h.ServeHTTP(wUp, upReq)
	if wUp.Code != http.StatusOK {
		t.Fatalf("S8 upload failed: %d %s", wUp.Code, wUp.Body.String())
	}
	var upResp struct {
		Attachments []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Path      string `json:"path"`
			MediaType string `json:"mediaType"`
			URL       string `json:"url"`
		} `json:"attachments"`
	}
	_ = json.Unmarshal(wUp.Body.Bytes(), &upResp)
	att := upResp.Attachments[0]
	w8 := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-8", "attachments": []any{att},
		"messages": []map[string]any{{"id": "u8", "role": "user", "parts": []map[string]any{
			{"type": "file", "mediaType": att.MediaType, "filename": att.Name, "url": att.URL},
			{"type": "text", "text": "scenario8_upload_read"},
		}}},
	})
	if w8.Code != http.StatusOK || !strings.Contains(w8.Body.String(), "UPLOAD_SIG_88") {
		t.Fatalf("S8 upload analysis failed: %d %s", w8.Code, w8.Body.String())
	}
	wLogs := doJSON(http.MethodGet, "/api/logs?limit=200", nil)
	if wLogs.Code != http.StatusOK || !strings.Contains(wLogs.Body.String(), "workspace.upload") {
		t.Fatalf("S8 /api/logs failed: %d", wLogs.Code)
	}
	allAudits, _ := store.ListAudits(context.Background(), AuditQuery{Limit: 500})
	seenIDs := make(map[string]bool, len(allAudits))
	for _, a := range allAudits {
		if a.ID == "" || seenIDs[a.ID] {
			t.Fatalf("duplicate or empty audit ID detected: %q", a.ID)
		}
		seenIDs[a.ID] = true
	}

	// 9. Mid-stream cancel persists run.error(canceled) + follow-up + clean HTTP 502 error text
	cancelCtx, cancelFn := context.WithCancel(context.Background())
	req9c, _ := http.NewRequestWithContext(cancelCtx, http.MethodPost, "/_ops/api/chat",
		strings.NewReader(`{"id":"ux-9","messages":[{"id":"u9","role":"user","parts":[{"type":"text","text":"scenario9_slow_cancel"}]}]}`))
	req9c.Header.Set("X-User", "ops")
	req9c.Header.Set("Content-Type", "application/json")
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancelFn()
	}()
	h.ServeHTTP(httptest.NewRecorder(), req9c)
	cancelAuds, _ := store.ListAudits(context.Background(), AuditQuery{SessionID: "ux-9", Action: "run.error", Limit: 5})
	if len(cancelAuds) == 0 || cancelAuds[0].Status != "canceled" {
		t.Fatalf("S9 expected canceled audit persisted via WithoutCancel, got %+v", cancelAuds)
	}
	w9Follow := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-9", "messages": []map[string]any{{"id": "u9b", "role": "user", "parts": []map[string]any{{"type": "text", "text": "ping"}}}},
	})
	if w9Follow.Code != http.StatusOK || !strings.Contains(w9Follow.Body.String(), "FOLLOWUP_OK") {
		t.Fatalf("S9 follow-up after cancel failed: %d %s", w9Follow.Code, w9Follow.Body.String())
	}
	w9Err := doJSON(http.MethodPost, "/api/chat", map[string]any{
		"id": "ux-9-502", "messages": []map[string]any{{"id": "u9e", "role": "user", "parts": []map[string]any{{"type": "text", "text": "scenario9_upstream_502"}}}},
	})
	if w9Err.Code != http.StatusOK || !strings.Contains(w9Err.Body.String(), "上游模型网关暂时不可用（HTTP 502）") || strings.Contains(w9Err.Body.String(), "[NodeRunError]") {
		t.Fatalf("S9 formatted 502 error failed: %d %s", w9Err.Code, w9Err.Body.String())
	}
}

type failOnSubstringResponseWriter struct {
	*httptest.ResponseRecorder
	match    string
	onFail   func()
	broken   bool
	writeErr error
}

func (w *failOnSubstringResponseWriter) Write(p []byte) (int, error) {
	if w.broken || (w.match != "" && strings.Contains(string(p), w.match)) {
		if !w.broken {
			w.broken = true
			if w.onFail != nil {
				w.onFail()
			}
		}
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(p)
}

func TestSSEWriteErrorClearsResumeCheckpointAndPersists(t *testing.T) {
	newTestAgent := func(turns []*schema.Message, onExec func()) *Agent {
		t.Helper()
		a, err := newWithEngine(Config{
			Name:         "ops-disconnect",
			ApprovalMode: ApprovalModeStrict,
			ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
				return Actor{ID: "alice", Name: "Alice"}, nil
			},
		}, engine.NewWithModel(&scriptedHTTPMockModel{turns: turns}))
		if err != nil {
			t.Fatalf("newWithEngine failed: %v", err)
		}
		a.RegisterTools(&FuncTool{
			ToolName:     "restart_service",
			ToolDesc:     "Restart target microservice",
			IsReadOnly:   false,
			NeedsConfirm: true,
			Handler: func(_ context.Context, _ json.RawMessage) (string, error) {
				if onExec != nil {
					onExec()
				}
				return `{"restarted":true,"ticket":"CHG-42"}`, nil
			},
		})
		return a
	}

	idx0 := 0
	toolCallTurn := func(callID string) *schema.Message {
		return &schema.Message{
			Role: schema.Assistant,
			ToolCalls: []schema.ToolCall{{
				Index:    &idx0,
				ID:       callID,
				Type:     "function",
				Function: schema.FunctionCall{Name: "restart_service", Arguments: `{"env":"prod"}`},
			}},
		}
	}

	t.Run("resume_tail_write_error", func(t *testing.T) {
		var execCount atomic.Int32
		a := newTestAgent([]*schema.Message{
			toolCallTurn("call_tail"),
			schema.AssistantMessage("RESTART_TAIL_DONE", nil),
		}, func() { execCount.Add(1) })

		rec1 := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-tail","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"restart prod"}]}]}`)))
		intr := parseDataInterruptFromSSE(t, rec1.Body.String())

		resumeBody, _ := json.Marshal(map[string]any{
			"sessionId":    "s-tail",
			"checkpointId": intr.CheckpointID,
			"decisions":    map[string]any{intr.Requests[0].InterruptID: map[string]any{"approved": true}},
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fw := &failOnSubstringResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            `"type":"data-usage"`,
			onFail:           cancel,
			writeErr:         errors.New("broken pipe"),
		}
		a.Handler().ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumeBody))).WithContext(ctx))

		if got := execCount.Load(); got != 1 {
			t.Fatalf("expected tool executed once, got %d", got)
		}
		recReplay := httptest.NewRecorder()
		a.Handler().ServeHTTP(recReplay, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumeBody))))
		if recReplay.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on replay after tail disconnect, got %d (%s)", recReplay.Code, recReplay.Body.String())
		}
		if got := execCount.Load(); got != 1 {
			t.Fatalf("approved tool replayed on retry: count=%d", got)
		}

		recSess := httptest.NewRecorder()
		a.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions/s-tail", nil))
		body := recSess.Body.String()
		if strings.Contains(body, `"pendingInterrupt"`) {
			t.Fatalf("expected pendingInterrupt cleared, got %s", body)
		}
		if !strings.Contains(body, "CHG-42") || !strings.Contains(body, "RESTART_TAIL_DONE") {
			t.Fatalf("expected tool and assistant messages persisted, got %s", body)
		}
	})

	t.Run("resume_midstream_tool_output_write_error", func(t *testing.T) {
		var execCount atomic.Int32
		a := newTestAgent([]*schema.Message{
			toolCallTurn("call_mid"),
			schema.AssistantMessage("RESTART_MID_DONE", nil),
		}, func() { execCount.Add(1) })

		rec1 := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-mid","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"restart prod"}]}]}`)))
		intr := parseDataInterruptFromSSE(t, rec1.Body.String())

		resumeBody, _ := json.Marshal(map[string]any{
			"sessionId":    "s-mid",
			"checkpointId": intr.CheckpointID,
			"decisions":    map[string]any{intr.Requests[0].InterruptID: map[string]any{"approved": true}},
		})
		fw := &failOnSubstringResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            `"type":"tool-output-available"`,
			writeErr:         errors.New("broken pipe"),
		}
		a.Handler().ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumeBody))))

		if got := execCount.Load(); got != 1 {
			t.Fatalf("expected tool executed once, got %d", got)
		}
		recReplay := httptest.NewRecorder()
		a.Handler().ServeHTTP(recReplay, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumeBody))))
		if recReplay.Code != http.StatusNotFound {
			t.Fatalf("expected 404 on replay after mid-stream disconnect, got %d (%s)", recReplay.Code, recReplay.Body.String())
		}

		recSess := httptest.NewRecorder()
		a.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions/s-mid", nil))
		body := recSess.Body.String()
		if strings.Contains(body, `"pendingInterrupt"`) || !strings.Contains(body, "CHG-42") {
			t.Fatalf("expected pendingInterrupt cleared and tool output persisted, got %s", body)
		}
	})

	t.Run("resume_start_write_error_keeps_checkpoint", func(t *testing.T) {
		var execCount atomic.Int32
		a := newTestAgent([]*schema.Message{
			toolCallTurn("call_start"),
			schema.AssistantMessage("RETRY_OK", nil),
		}, func() { execCount.Add(1) })

		rec1 := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-start","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"restart prod"}]}]}`)))
		intr := parseDataInterruptFromSSE(t, rec1.Body.String())

		resumeBody, _ := json.Marshal(map[string]any{
			"sessionId":    "s-start",
			"checkpointId": intr.CheckpointID,
			"decisions":    map[string]any{intr.Requests[0].InterruptID: map[string]any{"approved": true}},
		})
		fw := &failOnSubstringResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            `"type":"start"`,
			writeErr:         errors.New("broken pipe"),
		}
		a.Handler().ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumeBody))))
		if got := execCount.Load(); got != 0 {
			t.Fatalf("expected tool not executed when start frame write fails, got %d", got)
		}

		recRetry := httptest.NewRecorder()
		a.Handler().ServeHTTP(recRetry, httptest.NewRequest(http.MethodPost, "/api/chat/resume", strings.NewReader(string(resumeBody))))
		if recRetry.Code != http.StatusOK || !strings.Contains(recRetry.Body.String(), "RETRY_OK") {
			t.Fatalf("expected retry after pre-execution start failure to succeed, got %d (%s)", recRetry.Code, recRetry.Body.String())
		}
		if got := execCount.Load(); got != 1 {
			t.Fatalf("expected tool executed once on retry, got %d", got)
		}
	})

	t.Run("chat_tail_write_error_persists_turn", func(t *testing.T) {
		a := newTestAgent([]*schema.Message{
			schema.AssistantMessage("CHAT_TAIL_PERSISTED", nil),
		}, nil)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fw := &failOnSubstringResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            `"type":"data-usage"`,
			onFail:           cancel,
			writeErr:         errors.New("broken pipe"),
		}
		a.Handler().ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-chat-tail","messages":[{"id":"u1","role":"user","parts":[{"type":"text","text":"hello"}]}]}`)).WithContext(ctx))

		recSess := httptest.NewRecorder()
		a.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions/s-chat-tail", nil))
		body := recSess.Body.String()
		if !strings.Contains(body, "hello") || !strings.Contains(body, "CHAT_TAIL_PERSISTED") {
			t.Fatalf("expected user and assistant messages persisted after tail write error, got %s", body)
		}
	})
}

func TestServerManagedHistoryAndMultimodalMedia(t *testing.T) {
	dir := t.TempDir()
	mem := NewMemoryStore()
	mock := &inspectingMockModel{}

	var asrCalls atomic.Int32
	var asrMu sync.Mutex
	asrByName := map[string]int{}
	transcriber := AudioTranscriberFunc(func(_ context.Context, in AudioTranscriptionInput) (string, error) {
		asrCalls.Add(1)
		asrMu.Lock()
		asrByName[in.Attachment.Name]++
		asrMu.Unlock()
		return "transcript:" + in.Attachment.Name, nil
	})

	a, err := newWithEngine(Config{
		Name: "mm-strict",
		Workspace: WorkspaceConfig{
			Dir:     dir,
			Uploads: WorkspaceUploadConfig{Enabled: Bool(true)},
		},
		SessionStore:     mem,
		CheckpointStore:  mem,
		AuditStore:       mem,
		AudioTranscriber: transcriber,
		LLM: LLMConfig{
			Model:            "omni-test",
			SupportsVision:   true,
			SupportsAudio:    true,
			MaxContextImages: 1,
			MaxContextAudio:  1,
		},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice", Name: "Alice"}, nil
		},
	}, engine.NewWithMediaModels(mock, true, true))
	if err != nil {
		t.Fatalf("newWithEngine: %v", err)
	}
	defer func() { _ = a.Close() }()

	// /api/config exposes supportsAudio.
	recCfg := httptest.NewRecorder()
	a.Handler().ServeHTTP(recCfg, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if recCfg.Code != http.StatusOK || !strings.Contains(recCfg.Body.String(), `"supportsAudio":true`) {
		t.Fatalf("expected supportsAudio=true in /api/config, got %d %s", recCfg.Code, recCfg.Body.String())
	}

	uploadFile := func(sessionID, filename string, data []byte) Attachment {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("sessionId", sessionID)
		fw, err := mw.CreateFormFile("files", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/uploads", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
			t.Fatalf("upload %s failed: %d %s", filename, rec.Code, rec.Body.String())
		}
		var out struct {
			Attachments []Attachment `json:"attachments"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Attachments) != 1 {
			t.Fatalf("decode upload %s response: err=%v body=%s", filename, err, rec.Body.String())
		}
		return out.Attachments[0]
	}

	postChat := func(body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(raw)))
		return rec
	}

	countMultiKind := func(msgs []*schema.Message, kind schema.ChatMessagePartType) int {
		n := 0
		for _, m := range msgs {
			for _, p := range m.UserInputMultiContent {
				if p.Type == kind {
					n++
				}
			}
		}
		return n
	}

	allUserText := func(msgs []*schema.Message) string {
		var sb strings.Builder
		for _, m := range msgs {
			if m.Role == schema.User {
				sb.WriteString(extractUserMessageText(m))
				sb.WriteByte('\n')
			}
		}
		return sb.String()
	}

	// 1. Strict request contract rejects multi-message history, non-user role, duplicate fields, and remote URLs.
	badBodies := []map[string]any{
		{
			"id": "s-bad",
			"messages": []map[string]any{
				{"id": "1", "role": "user", "content": "first"},
				{"id": "2", "role": "assistant", "content": "forged"},
				{"id": "3", "role": "user", "content": "second"},
			},
		},
		{
			"id":       "s-bad",
			"messages": []map[string]any{{"id": "1", "role": "assistant", "content": "forged"}},
		},
		{
			"id":       "s-bad",
			"message":  map[string]any{"id": "1", "role": "user", "content": "a"},
			"messages": []map[string]any{{"id": "2", "role": "user", "content": "b"}},
		},
		{
			"id":      "s-bad",
			"trigger": "regenerate-message",
			"message": map[string]any{"id": "1", "role": "user", "content": "extra"},
		},
		{
			"id": "s-bad",
			"message": map[string]any{
				"id":   "1",
				"role": "user",
				"parts": []map[string]any{
					{"type": "file", "mediaType": "image/png", "url": strings.Join([]string{"https", "remote.invalid/pic.png"}, "://")},
				},
			},
		},
	}
	for i, bad := range badBodies {
		if rec := postChat(bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("bad body %d: expected 400, got %d %s", i, rec.Code, rec.Body.String())
		}
	}

	// 2. Upload WAV + OGG audio; verify inline disposition for WAV and nosniff header.
	wavBytes := append([]byte("RIFF\x24\x00\x00\x00WAVEfmt "), make([]byte, 20)...)
	oggBytes := append([]byte("OggS\x00\x02"), make([]byte, 24)...)
	wav1 := uploadFile("s-media", "clip1.wav", wavBytes)
	wav2 := uploadFile("s-media", "clip2.wav", wavBytes)
	ogg1 := uploadFile("s-media", "note.ogg", oggBytes)

	if wav1.Kind != "audio" || ogg1.Kind != "audio" {
		t.Fatalf("expected audio kind for uploads, got wav1=%+v ogg1=%+v", wav1, ogg1)
	}
	recPlay := httptest.NewRecorder()
	a.Handler().ServeHTTP(recPlay, httptest.NewRequest(http.MethodGet, "/api/uploads/"+wav1.Path, nil))
	if recPlay.Code != http.StatusOK || !strings.HasPrefix(recPlay.Header().Get("Content-Disposition"), "inline") || recPlay.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected inline wav with nosniff, got %d %v", recPlay.Code, recPlay.Header())
	}

	// 3. Turn 1 with clip1.wav uses single `message` field and passes native audio without calling ASR.
	if rec := postChat(map[string]any{
		"id":          "s-media",
		"attachments": []Attachment{wav1},
		"message":     map[string]any{"id": "u1", "role": "user", "content": "hear clip1"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d %s", rec.Code, rec.Body.String())
	}
	mock.mu.Lock()
	in1 := mock.seenInputs[len(mock.seenInputs)-1]
	mock.mu.Unlock()
	if got := countMultiKind(in1, schema.ChatMessagePartTypeAudioURL); got != 1 {
		t.Fatalf("turn 1 expected 1 native audio part, got %d", got)
	}
	if asrCalls.Load() != 0 {
		t.Fatalf("expected ASR skipped during native audio pass-through, got %d calls", asrCalls.Load())
	}

	// 4. Regenerate reuses stored user turn + attachment without duplicating user messages.
	if rec := postChat(map[string]any{
		"id":      "s-media",
		"trigger": "regenerate-message",
	}); rec.Code != http.StatusOK {
		t.Fatalf("regenerate failed: %d %s", rec.Code, rec.Body.String())
	}
	sessAfterRegen, ok, err := mem.GetSession(context.Background(), "s-media")
	if err != nil || !ok {
		t.Fatalf("load session after regen: ok=%v err=%v", ok, err)
	}
	userCount := 0
	for _, m := range sessAfterRegen.Messages {
		if m.Role == "user" {
			userCount++
		}
	}
	if userCount != 1 || len(sessAfterRegen.Messages[0].Attachments) != 1 {
		t.Fatalf("expected 1 user message with 1 attachment after regenerate, got %+v", sessAfterRegen.Messages)
	}
	mock.mu.Lock()
	inRegen := mock.seenInputs[len(mock.seenInputs)-1]
	mock.mu.Unlock()
	if got := countMultiKind(inRegen, schema.ChatMessagePartTypeAudioURL); got != 1 {
		t.Fatalf("regenerate expected 1 native audio part, got %d", got)
	}

	// 5. Turn 2 with clip2.wav + note.ogg (MaxContextAudio=1): clip2 stays native, note.ogg and aged-out clip1 transcribe once and cache.
	if rec := postChat(map[string]any{
		"id":          "s-media",
		"attachments": []Attachment{ogg1, wav2},
		"message":     map[string]any{"id": "u2", "role": "user", "content": "compare audio"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("turn 2 failed: %d %s", rec.Code, rec.Body.String())
	}
	mock.mu.Lock()
	in2 := mock.seenInputs[len(mock.seenInputs)-1]
	mock.mu.Unlock()
	if got := countMultiKind(in2, schema.ChatMessagePartTypeAudioURL); got != 1 {
		t.Fatalf("turn 2 expected 1 native audio part (clip2), got %d", got)
	}
	txt2 := allUserText(in2)
	if !strings.Contains(txt2, "transcript:clip1.wav") || !strings.Contains(txt2, "transcript:note.ogg") {
		t.Fatalf("expected transcripts for aged clip1 and unsupported ogg, got:\n%s", txt2)
	}
	if !strings.Contains(txt2, "hear clip1") {
		t.Fatalf("expected server-managed turn 1 text reconstructed in turn 2, got:\n%s", txt2)
	}

	// 6. Delete clip1.wav and clip2.wav on disk, then send Turn 3; verify clip1 keeps cached transcript and clip2 degrades cleanly.
	_ = os.Remove(filepath.Join(dir, filepath.FromSlash(wav1.Path)))
	_ = os.Remove(filepath.Join(dir, filepath.FromSlash(wav2.Path)))
	if rec := postChat(map[string]any{
		"id":      "s-media",
		"message": map[string]any{"id": "u3", "role": "user", "content": "follow up"},
	}); rec.Code != http.StatusOK {
		t.Fatalf("turn 3 failed: %d %s", rec.Code, rec.Body.String())
	}
	mock.mu.Lock()
	in3 := mock.seenInputs[len(mock.seenInputs)-1]
	mock.mu.Unlock()
	txt3 := allUserText(in3)
	if !strings.Contains(txt3, "[附件已删除: clip1.wav | 缓存转写: transcript:clip1.wav]") {
		t.Fatalf("expected deleted clip1 to retain cached transcript, got:\n%s", txt3)
	}
	if !strings.Contains(txt3, "[附件已删除: clip2.wav]") {
		t.Fatalf("expected deleted clip2 graceful marker, got:\n%s", txt3)
	}
	asrMu.Lock()
	if asrByName["clip1.wav"] != 1 || asrByName["note.ogg"] != 1 {
		t.Fatalf("expected each fallback audio transcribed strictly once, counts=%v", asrByName)
	}
	asrMu.Unlock()

	// 7. GET /api/sessions/s-media returns structured attachment metadata with playback URLs.
	recSess := httptest.NewRecorder()
	a.Handler().ServeHTTP(recSess, httptest.NewRequest(http.MethodGet, "/api/sessions/s-media", nil))
	if recSess.Code != http.StatusOK || !strings.Contains(recSess.Body.String(), `"attachments":[`) || !strings.Contains(recSess.Body.String(), "./api/uploads/") {
		t.Fatalf("expected structured attachments with relative URL in session detail, got %d %s", recSess.Code, recSess.Body.String())
	}

	// 8. Cross-turn image sliding window (MaxContextImages=1) via Agent.Run.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	img1 := uploadFile("s-img", "one.png", pngBytes)
	img2 := uploadFile("s-img", "two.png", pngBytes)
	if _, err := a.Run(context.Background(), RunInput{
		SessionID:   "s-img",
		Actor:       Actor{ID: "alice"},
		Prompt:      "first image",
		Attachments: []Attachment{img1},
	}); err != nil {
		t.Fatalf("Agent.Run turn 1: %v", err)
	}
	if _, err := a.Run(context.Background(), RunInput{
		SessionID:   "s-img",
		Actor:       Actor{ID: "alice"},
		Prompt:      "second image",
		Attachments: []Attachment{img2},
	}); err != nil {
		t.Fatalf("Agent.Run turn 2: %v", err)
	}
	mock.mu.Lock()
	inImg2 := mock.seenInputs[len(mock.seenInputs)-1]
	mock.mu.Unlock()
	if got := countMultiKind(inImg2, schema.ChatMessagePartTypeImageURL); got != 1 {
		t.Fatalf("expected 1 inline image within MaxContextImages=1 window, got %d", got)
	}
	if !strings.Contains(allUserText(inImg2), "[历史图片附件: one.png") {
		t.Fatalf("expected older image downgraded to historical note, got:\n%s", allUserText(inImg2))
	}

	// 9. SupportsAudio=false (default) falls back to AudioTranscriber without native audio parts.
	mockNoAudio := &inspectingMockModel{}
	aNoAudio, err := newWithEngine(Config{
		Workspace: WorkspaceConfig{
			Dir:     dir,
			Uploads: WorkspaceUploadConfig{Enabled: Bool(true)},
		},
		AudioTranscriber: transcriber,
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice"}, nil
		},
	}, engine.NewWithModel(mockNoAudio))
	if err != nil {
		t.Fatalf("newWithEngine no-audio: %v", err)
	}
	defer func() { _ = aNoAudio.Close() }()
	wav3 := uploadFile("s-no-aud", "voice.wav", wavBytes)
	rawNoAud, _ := json.Marshal(map[string]any{
		"id":          "s-no-aud",
		"attachments": []Attachment{wav3},
		"message":     map[string]any{"id": "u1", "role": "user", "content": "what did I say"},
	})
	recNoAud := httptest.NewRecorder()
	aNoAudio.Handler().ServeHTTP(recNoAud, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(rawNoAud)))
	if recNoAud.Code != http.StatusOK {
		t.Fatalf("no-audio chat failed: %d %s", recNoAud.Code, recNoAud.Body.String())
	}
	mockNoAudio.mu.Lock()
	inNoAud := mockNoAudio.seenInputs[0]
	mockNoAudio.mu.Unlock()
	if got := countMultiKind(inNoAud, schema.ChatMessagePartTypeAudioURL); got != 0 {
		t.Fatalf("expected 0 native audio parts when SupportsAudio=false, got %d", got)
	}
	if !strings.Contains(allUserText(inNoAud), "transcript:voice.wav") {
		t.Fatalf("expected ASR fallback transcript when SupportsAudio=false, got:\n%s", allUserText(inNoAud))
	}

	// 10. Auto-compaction runs on server-managed history and transcribes older uncached audio prior to summarizing.
	compactStore := NewMemoryStore()
	compactMock := &inspectingMockModel{}
	aCompact, err := newWithEngine(Config{
		Workspace: WorkspaceConfig{
			Dir:     dir,
			Uploads: WorkspaceUploadConfig{Enabled: Bool(true)},
		},
		SessionStore:     compactStore,
		AudioTranscriber: transcriber,
		LLM: LLMConfig{
			ContextWindow:        200,
			AutoCompactThreshold: 0.85,
		},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice"}, nil
		},
	}, engine.NewWithModel(compactMock))
	if err != nil {
		t.Fatalf("newWithEngine compact: %v", err)
	}
	defer func() { _ = aCompact.Close() }()
	olderWav := uploadFile("s-cmp-aud", "older.wav", wavBytes)
	longPad := strings.Repeat("历史排障上下文记录 ", 25)
	_ = compactStore.AppendMessages(context.Background(), "s-cmp-aud", "alice",
		StoredMessage{
			ID:      "c1",
			Role:    "user",
			Content: longPad,
			Attachments: []StoredAttachment{{
				ID:        olderWav.ID,
				Path:      olderWav.Path,
				Name:      olderWav.Name,
				MediaType: olderWav.MediaType,
				Kind:      "audio",
			}},
		},
		StoredMessage{ID: "c2", Role: "assistant", Content: longPad},
		StoredMessage{ID: "c3", Role: "user", Content: longPad},
		StoredMessage{ID: "c4", Role: "assistant", Content: longPad},
	)
	recCmp := httptest.NewRecorder()
	aCompact.Handler().ServeHTTP(recCmp, httptest.NewRequest(http.MethodPost, "/api/chat",
		strings.NewReader(`{"id":"s-cmp-aud","message":{"id":"c5","role":"user","content":"继续"}}`)))
	if recCmp.Code != http.StatusOK || !strings.Contains(recCmp.Body.String(), `"type":"data-compacted"`) {
		t.Fatalf("expected auto-compact with audio to succeed and emit data-compacted, got %d %s", recCmp.Code, recCmp.Body.String())
	}
	asrMu.Lock()
	olderCount := asrByName["older.wav"]
	asrMu.Unlock()
	if olderCount != 1 {
		t.Fatalf("expected older.wav transcribed once during auto-compaction, got %d", olderCount)
	}
}

func TestServerHistoryMediaSecurityAndRegenerateGuards(t *testing.T) {
	dir := t.TempDir()
	store := NewMemoryStore()
	mock := &inspectingMockModel{}
	wavBytes := []byte("RIFF\x24\x00\x00\x00WAVEfmt ")
	pngB64 := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	pngBytes, _ := base64.StdEncoding.DecodeString(pngB64)

	var regenAttempts atomic.Int32
	var capAttempts atomic.Int32
	transcriber := AudioTranscriberFunc(func(_ context.Context, in AudioTranscriptionInput) (string, error) {
		if in.Attachment.Name == "regen.wav" {
			if regenAttempts.Add(1) == 1 {
				return "", errors.New("temporary asr outage")
			}
			return "transcript:regen.wav", nil
		}
		capAttempts.Add(1)
		return "transcript:" + in.Attachment.Name, nil
	})

	a, err := newWithEngine(Config{
		Name: "mm-guards",
		Workspace: WorkspaceConfig{
			Dir: dir,
			Uploads: WorkspaceUploadConfig{
				Enabled:            Bool(true),
				MaxFilesPerRequest: 2,
			},
		},
		SessionStore:     store,
		AudioTranscriber: transcriber,
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice", Name: "Alice"}, nil
		},
	}, engine.NewWithMediaModels(mock, true, false))
	if err != nil {
		t.Fatalf("newWithEngine: %v", err)
	}
	defer func() { _ = a.Close() }()

	upload := func(sessionID, filename string, data []byte) Attachment {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("sessionId", sessionID)
		fw, err := mw.CreateFormFile("files", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		_, _ = fw.Write(data)
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/uploads", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
			t.Fatalf("upload %s failed: %d %s", filename, rec.Code, rec.Body.String())
		}
		var out struct {
			Attachments []Attachment `json:"attachments"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Attachments) != 1 {
			t.Fatalf("decode upload %s: err=%v body=%s", filename, err, rec.Body.String())
		}
		return out.Attachments[0]
	}
	post := func(h http.Handler, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chat", bytes.NewReader(raw)))
		return rec
	}
	parseStartID := func(sse string) string {
		for _, line := range strings.Split(sse, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var ch struct {
				Type      string `json:"type"`
				MessageID string `json:"messageId"`
			}
			if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ch) == nil && ch.Type == "start" {
				return ch.MessageID
			}
		}
		return ""
	}

	// 1. Spoofed fake.wav is downgraded to application/octet-stream (kind=file) and served as attachment.
	spoof := upload("s-sec", "fake.wav", []byte("<html>not audio</html>"))
	if spoof.MediaType != "application/octet-stream" || spoof.Kind != "file" {
		t.Fatalf("expected spoofed wav downgraded to file/octet-stream, got %+v", spoof)
	}
	recGet := httptest.NewRecorder()
	a.Handler().ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(spoof.URL, "."), nil))
	if recGet.Code != http.StatusOK || !strings.HasPrefix(recGet.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("expected spoofed wav served as attachment, got %d %q", recGet.Code, recGet.Header().Get("Content-Disposition"))
	}

	// 2. Remote URL inside type="image" part is rejected with 400.
	remoteURL := strings.Join([]string{"https", "remote.invalid/pic.png"}, "://")
	recRemote := post(a.Handler(), map[string]any{
		"id": "s-sec",
		"message": map[string]any{
			"id":    "u-rem",
			"role":  "user",
			"parts": []map[string]any{{"type": "image", "url": remoteURL}},
		},
	})
	if recRemote.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for remote image part URL, got %d %s", recRemote.Code, recRemote.Body.String())
	}

	// 3. Mismatched att.Path vs att.URL is rejected with 400.
	okImg := upload("s-sec", "a.png", pngBytes)
	badAtt := okImg
	badAtt.URL = spoof.URL
	recMismatch := post(a.Handler(), map[string]any{
		"id":          "s-sec",
		"attachments": []Attachment{badAtt},
		"message":     map[string]any{"id": "u-mis", "role": "user", "content": "hi"},
	})
	if recMismatch.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path/url mismatch, got %d %s", recMismatch.Code, recMismatch.Body.String())
	}

	// 4. Per-request attachment count exceeding MaxFilesPerRequest (2) is rejected with 400.
	recTooMany := post(a.Handler(), map[string]any{
		"id":          "s-sec",
		"attachments": []Attachment{okImg, okImg, okImg},
		"message":     map[string]any{"id": "u-many", "role": "user", "content": "hi"},
	})
	if recTooMany.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for >MaxFilesPerRequest attachments, got %d %s", recTooMany.Code, recTooMany.Body.String())
	}

	// 5. Uploads disabled (Uploads == nil): validate inline data URLs strictly.
	inlineMock := &inspectingMockModel{}
	aInline, err := newWithEngine(Config{
		Name: "mm-inline",
		LLM:  LLMConfig{SupportsVision: true},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice"}, nil
		},
	}, engine.NewWithMediaModels(inlineMock, true, false))
	if err != nil {
		t.Fatalf("newWithEngine inline: %v", err)
	}
	defer func() { _ = aInline.Close() }()

	if rec := post(aInline.Handler(), map[string]any{
		"id": "s-inl",
		"message": map[string]any{
			"id":    "u-bad-b64",
			"role":  "user",
			"parts": []map[string]any{{"type": "file", "mediaType": "image/png", "url": "data:image/png;base64,!!!not-b64!!!"}},
		},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid base64 inline data URL, got %d %s", rec.Code, rec.Body.String())
	}
	fakeB64 := base64.StdEncoding.EncodeToString([]byte("<html>not png</html>"))
	if rec := post(aInline.Handler(), map[string]any{
		"id": "s-inl",
		"message": map[string]any{
			"id":    "u-spoof-inl",
			"role":  "user",
			"parts": []map[string]any{{"type": "file", "mediaType": "image/png", "url": "data:image/png;base64," + fakeB64}},
		},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for spoofed inline PNG bytes, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(aInline.Handler(), map[string]any{
		"id": "s-inl",
		"message": map[string]any{
			"id":    "u-mt-mis",
			"role":  "user",
			"parts": []map[string]any{{"type": "file", "mediaType": "image/jpeg", "url": "data:image/png;base64," + pngB64}},
		},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for header vs mediaType mismatch, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(aInline.Handler(), map[string]any{
		"id": "s-inl",
		"message": map[string]any{
			"id":    "u-empty-mt",
			"role":  "user",
			"parts": []map[string]any{{"type": "file", "url": "data:image/png;base64," + pngB64}},
		},
	}); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid PNG inline data URL with empty mediaType, got %d %s", rec.Code, rec.Body.String())
	}
	inlineMock.mu.Lock()
	gotInlineMsgs := inlineMock.seenInputs[len(inlineMock.seenInputs)-1]
	inlineMock.mu.Unlock()
	imgParts := 0
	for _, m := range gotInlineMsgs {
		for _, p := range m.UserInputMultiContent {
			if p.Type == schema.ChatMessagePartTypeImageURL {
				imgParts++
			}
		}
	}
	if imgParts != 1 {
		t.Fatalf("expected 1 inline image part with empty mediaType, got %d", imgParts)
	}

	aSmall, err := newWithEngine(Config{
		Name: "mm-inline-small",
		LLM:  LLMConfig{SupportsVision: true, MaxInlineImageBytes: 32},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "alice"}, nil
		},
	}, engine.NewWithMediaModels(&inspectingMockModel{}, true, false))
	if err != nil {
		t.Fatalf("newWithEngine small: %v", err)
	}
	defer func() { _ = aSmall.Close() }()
	if rec := post(aSmall.Handler(), map[string]any{
		"id": "s-small",
		"message": map[string]any{
			"id":    "u-big",
			"role":  "user",
			"parts": []map[string]any{{"type": "image", "url": "data:image/png;base64," + pngB64}},
		},
	}); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized inline image, got %d %s", rec.Code, rec.Body.String())
	}

	// 6. Regenerate rejects stale messageId with 409, accepts streamed StartChunk.MessageID, and caches ASR transcript.
	regenWav := upload("s-regen", "regen.wav", wavBytes)
	recTurn1 := post(a.Handler(), map[string]any{
		"id":          "s-regen",
		"attachments": []Attachment{regenWav},
		"message":     map[string]any{"id": "u-r1", "role": "user", "content": "transcribe"},
	})
	if recTurn1.Code != http.StatusOK {
		t.Fatalf("regen turn 1 failed: %d %s", recTurn1.Code, recTurn1.Body.String())
	}
	streamedID := parseStartID(recTurn1.Body.String())
	if streamedID == "" {
		t.Fatalf("missing start messageId in SSE: %s", recTurn1.Body.String())
	}
	recStale := post(a.Handler(), map[string]any{
		"id":        "s-regen",
		"trigger":   "regenerate-message",
		"messageId": "msg_stale_not_latest",
	})
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 for stale regenerate messageId, got %d %s", recStale.Code, recStale.Body.String())
	}
	recRegen := post(a.Handler(), map[string]any{
		"id":        "s-regen",
		"trigger":   "regenerate-message",
		"messageId": streamedID,
	})
	if recRegen.Code != http.StatusOK {
		t.Fatalf("expected 200 for matching streamed assistant messageId %q, got %d %s", streamedID, recRegen.Code, recRegen.Body.String())
	}
	sessRegen, ok, err := store.GetSession(context.Background(), "s-regen")
	if err != nil || !ok || sessRegen == nil || len(sessRegen.Messages) < 1 || len(sessRegen.Messages[0].Attachments) != 1 || sessRegen.Messages[0].Attachments[0].Transcript != "transcript:regen.wav" {
		t.Fatalf("expected ASR transcript cached on regenerate, got ok=%v err=%v sess=%+v", ok, err, sessRegen)
	}

	// 7. Per-turn ASR cap bounds uncached transcription attempts to 4 per turn.
	var storedAtts []StoredAttachment
	for i := 0; i < 5; i++ {
		w := upload("s-cap", "clip"+string(rune('0'+i))+".wav", wavBytes)
		storedAtts = append(storedAtts, StoredAttachment{
			ID:        w.ID,
			Path:      w.Path,
			Name:      w.Name,
			MediaType: w.MediaType,
			Kind:      "audio",
		})
	}
	_ = store.AppendMessages(context.Background(), "s-cap", "alice",
		StoredMessage{ID: "cap-u1", Role: "user", Content: "clips", Attachments: storedAtts},
		StoredMessage{ID: "cap-a1", Role: "assistant", Content: "ok"},
	)
	recCap := post(a.Handler(), map[string]any{
		"id":      "s-cap",
		"message": map[string]any{"id": "cap-u2", "role": "user", "content": "summarize"},
	})
	if recCap.Code != http.StatusOK {
		t.Fatalf("cap turn failed: %d %s", recCap.Code, recCap.Body.String())
	}
	if got := capAttempts.Load(); got != 4 {
		t.Fatalf("expected 4 ASR attempts due to per-turn cap, got %d", got)
	}
	mock.mu.Lock()
	capMsgs := mock.seenInputs[len(mock.seenInputs)-1]
	mock.mu.Unlock()
	var capText strings.Builder
	for _, m := range capMsgs {
		if m.Role == schema.User {
			capText.WriteString(extractUserMessageText(m))
		}
	}
	if !strings.Contains(capText.String(), "已超出单轮自动转写上限") {
		t.Fatalf("expected per-turn ASR cap note in model input, got: %s", capText.String())
	}
}

type scriptedStreamFunc func(ctx context.Context, in []*schema.Message) (*schema.StreamReader[*schema.Message], error)

type resilienceMockModel struct {
	fn scriptedStreamFunc
}

func (m *resilienceMockModel) Generate(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	sr, err := m.fn(ctx, in)
	if err != nil {
		return nil, err
	}
	defer sr.Close()
	var text strings.Builder
	for {
		chunk, rerr := sr.Recv()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
		if chunk != nil {
			text.WriteString(chunk.Content)
		}
	}
	return schema.AssistantMessage(text.String(), nil), nil
}

func (m *resilienceMockModel) Stream(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return m.fn(ctx, in)
}

func (m *resilienceMockModel) WithTools(_ []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	return m, nil
}

type callbackResponseWriter struct {
	*httptest.ResponseRecorder
	match   string
	once    sync.Once
	onMatch func()
}

func (w *callbackResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.match != "" && strings.Contains(string(p), w.match) {
		w.once.Do(w.onMatch)
	}
	return n, err
}

func TestSessionResilienceCancelErrorSlotAndRegenerate(t *testing.T) {
	newAgent := func(store SessionStore, audit AuditStore, fn scriptedStreamFunc) *Agent {
		t.Helper()
		a, err := newWithEngine(Config{
			Name:         "resilience-test",
			SessionStore: store,
			AuditStore:   audit,
			ActorResolver: func(_ context.Context, r *http.Request) (Actor, error) {
				id := r.Header.Get("X-Actor")
				if id == "" {
					id = "alice"
				}
				return Actor{ID: id, Name: id}, nil
			},
		}, engine.NewWithModel(&resilienceMockModel{fn: fn}))
		if err != nil {
			t.Fatalf("newWithEngine: %v", err)
		}
		return a
	}

	t.Run("empty_cancel_persists_user_and_placeholder", func(t *testing.T) {
		store := NewMemoryStore()
		started := make(chan struct{})
		a := newAgent(store, store, func(ctx context.Context, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			sr, sw := schema.Pipe[*schema.Message](1)
			go func() {
				defer sw.Close()
				close(started)
				<-ctx.Done()
				sw.Send(nil, ctx.Err())
			}()
			return sr, nil
		})
		defer func() { _ = a.Close() }()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodPost, "/api/chat",
				strings.NewReader(`{"id":"s-empty","message":{"id":"u1","role":"user","content":"wait forever"}}`)).WithContext(ctx)
			a.Handler().ServeHTTP(httptest.NewRecorder(), req)
		}()
		<-started
		cancel()
		<-done

		sess, ok, err := store.GetSession(context.Background(), "s-empty")
		if err != nil || !ok || len(sess.Messages) != 2 {
			t.Fatalf("expected 2 persisted messages on empty cancel, got ok=%v err=%v msgs=%+v", ok, err, sess)
		}
		if sess.Messages[0].Role != "user" || sess.Messages[1].Role != "assistant" || sess.Messages[1].Content != "[已停止生成]" {
			t.Fatalf("unexpected empty-cancel history: %+v", sess.Messages)
		}
		auds, _ := store.ListAudits(context.Background(), AuditQuery{SessionID: "s-empty", Action: "run.error", Limit: 5})
		if len(auds) == 0 || auds[0].Status != "canceled" {
			t.Fatalf("expected canceled audit entry, got %+v", auds)
		}
	})

	t.Run("sse_write_error_flushes_partial_assistant_with_suffix", func(t *testing.T) {
		store := NewMemoryStore()
		a := newAgent(store, store, func(_ context.Context, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			sr, sw := schema.Pipe[*schema.Message](2)
			go func() {
				defer sw.Close()
				sw.Send(&schema.Message{Role: schema.Assistant, Content: "第一步排查"}, nil)
				sw.Send(&schema.Message{Role: schema.Assistant, Content: "继续排查"}, nil)
			}()
			return sr, nil
		})
		defer func() { _ = a.Close() }()

		fw := &failOnSubstringResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            "继续排查",
			writeErr:         errors.New("broken pipe"),
		}
		a.Handler().ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-partial","message":{"id":"u1","role":"user","content":"diagnose"}}`)))

		sess, ok, err := store.GetSession(context.Background(), "s-partial")
		if err != nil || !ok || len(sess.Messages) != 2 {
			t.Fatalf("expected 2 messages persisted on SSE write error, got ok=%v err=%v sess=%+v", ok, err, sess)
		}
		got := sess.Messages[1].Content
		if !strings.Contains(got, "第一步排查") || !strings.HasSuffix(got, "[已停止生成]") {
			t.Fatalf("expected partial text with canceled suffix, got %q", got)
		}
	})

	t.Run("mid_run_upstream_error_after_tool_persists_progress", func(t *testing.T) {
		store := NewMemoryStore()
		var step atomic.Int32
		idx0 := 0
		a := newAgent(store, store, func(_ context.Context, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			if step.Add(1) == 1 {
				return schema.StreamReaderFromArray([]*schema.Message{{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						Index:    &idx0,
						ID:       "call_chk",
						Type:     "function",
						Function: schema.FunctionCall{Name: "check_node", Arguments: `{}`},
					}},
				}}), nil
			}
			return nil, errors.New("upstream status 502 bad gateway")
		})
		defer func() { _ = a.Close() }()
		a.RegisterTools(&FuncTool{
			ToolName:   "check_node",
			ToolDesc:   "check node status",
			IsReadOnly: true,
			Handler:    func(_ context.Context, _ json.RawMessage) (string, error) { return `{"node":"ok"}`, nil },
		})

		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-tool-err","message":{"id":"u1","role":"user","content":"check"}}`)))

		sess, ok, err := store.GetSession(context.Background(), "s-tool-err")
		if err != nil || !ok || len(sess.Messages) != 3 {
			t.Fatalf("expected user + tool + interrupted assistant persisted, got ok=%v err=%v sess=%+v", ok, err, sess)
		}
		if sess.Messages[1].Role != "tool" || !strings.Contains(sess.Messages[1].Content, `"node":"ok"`) {
			t.Fatalf("expected persisted tool message, got %+v", sess.Messages[1])
		}
		if sess.Messages[2].Role != "assistant" || sess.Messages[2].Content != "[生成因异常中断]" {
			t.Fatalf("expected error interruption marker, got %+v", sess.Messages[2])
		}
	})

	t.Run("regenerate_keeps_old_reply_on_zero_progress_error_and_replaces_on_partial_cancel", func(t *testing.T) {
		store := NewMemoryStore()
		var call atomic.Int32
		a := newAgent(store, store, func(_ context.Context, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			switch call.Add(1) {
			case 1:
				return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage("GOOD_PREVIOUS_ANSWER", nil)}), nil
			case 2:
				return nil, errors.New("upstream status 502")
			default:
				sr, sw := schema.Pipe[*schema.Message](2)
				go func() {
					defer sw.Close()
					sw.Send(&schema.Message{Role: schema.Assistant, Content: "NEW_PARTIAL"}, nil)
					sw.Send(&schema.Message{Role: schema.Assistant, Content: "CUT_HERE"}, nil)
				}()
				return sr, nil
			}
		})
		defer func() { _ = a.Close() }()

		a.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-reg-safe","message":{"id":"u1","role":"user","content":"explain"}}`)))
		a.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-reg-safe","trigger":"regenerate-message"}`)))

		sess, ok, err := store.GetSession(context.Background(), "s-reg-safe")
		if err != nil || !ok || len(sess.Messages) != 2 || sess.Messages[1].Content != "GOOD_PREVIOUS_ANSWER" {
			t.Fatalf("expected prior answer preserved on zero-progress regen error, got ok=%v err=%v sess=%+v", ok, err, sess)
		}

		fw := &failOnSubstringResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            "CUT_HERE",
			writeErr:         errors.New("broken pipe"),
		}
		a.Handler().ServeHTTP(fw, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-reg-safe","trigger":"regenerate-message"}`)))

		sess2, ok, err := store.GetSession(context.Background(), "s-reg-safe")
		if err != nil || !ok || len(sess2.Messages) != 2 || !strings.Contains(sess2.Messages[1].Content, "NEW_PARTIAL") || !strings.HasSuffix(sess2.Messages[1].Content, "[已停止生成]") {
			t.Fatalf("expected regen partial cancel to replace with partial+suffix, got ok=%v err=%v sess=%+v", ok, err, sess2)
		}
	})

	t.Run("same_actor_barge_in_cancels_and_reads_persisted_partial_and_blocks_cross_actor", func(t *testing.T) {
		store := NewMemoryStore()
		turn1Streaming := make(chan struct{})
		var secondInput []*schema.Message
		var mu sync.Mutex
		var call atomic.Int32
		a := newAgent(store, store, func(ctx context.Context, in []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			if call.Add(1) == 1 {
				sr, sw := schema.Pipe[*schema.Message](2)
				go func() {
					defer sw.Close()
					sw.Send(&schema.Message{Role: schema.Assistant, Content: "OLD_HALF"}, nil)
					<-ctx.Done()
					sw.Send(nil, ctx.Err())
				}()
				return sr, nil
			}
			mu.Lock()
			secondInput = append([]*schema.Message(nil), in...)
			mu.Unlock()
			return schema.StreamReaderFromArray([]*schema.Message{schema.AssistantMessage("SECOND_OK", nil)}), nil
		})
		defer func() { _ = a.Close() }()

		done1 := make(chan struct{})
		notifyW := &callbackResponseWriter{
			ResponseRecorder: httptest.NewRecorder(),
			match:            "OLD_HALF",
			onMatch:          func() { close(turn1Streaming) },
		}
		go func() {
			defer close(done1)
			a.Handler().ServeHTTP(notifyW, httptest.NewRequest(http.MethodPost, "/api/chat",
				strings.NewReader(`{"id":"s-barge","message":{"id":"u1","role":"user","content":"first"}}`)))
		}()
		<-turn1Streaming

		// Cross-actor chat and delete must return 403 without canceling Alice's active run.
		bobChat := httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-barge","message":{"id":"ub","role":"user","content":"hijack"}}`))
		bobChat.Header.Set("X-Actor", "bob")
		recBobChat := httptest.NewRecorder()
		a.Handler().ServeHTTP(recBobChat, bobChat)
		if recBobChat.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-actor chat on busy session, got %d", recBobChat.Code)
		}
		bobDel := httptest.NewRequest(http.MethodDelete, "/api/sessions/s-barge", nil)
		bobDel.Header.Set("X-Actor", "bob")
		recBobDel := httptest.NewRecorder()
		a.Handler().ServeHTTP(recBobDel, bobDel)
		if recBobDel.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-actor delete on busy session, got %d", recBobDel.Code)
		}
		select {
		case <-done1:
			t.Fatal("cross-actor request canceled Alice's active run")
		default:
		}

		// Same-actor follow-up cancels run 1, waits for partial persistence, and sees OLD_HALF in history.
		rec2 := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/api/chat",
			strings.NewReader(`{"id":"s-barge","message":{"id":"u2","role":"user","content":"second"}}`)))
		<-done1
		if rec2.Code != http.StatusOK {
			t.Fatalf("expected 200 on same-actor follow-up, got %d %s", rec2.Code, rec2.Body.String())
		}
		mu.Lock()
		var sawOldHalf bool
		for _, m := range secondInput {
			if m.Role == schema.Assistant && strings.Contains(m.Content, "OLD_HALF") && strings.HasSuffix(m.Content, "[已停止生成]") {
				sawOldHalf = true
			}
		}
		mu.Unlock()
		if !sawOldHalf {
			t.Fatalf("expected follow-up model input to contain persisted partial assistant reply, got %+v", secondInput)
		}
	})

	t.Run("delete_during_active_run_leaves_no_ghost_session", func(t *testing.T) {
		store := NewMemoryStore()
		started := make(chan struct{})
		a := newAgent(store, store, func(ctx context.Context, _ []*schema.Message) (*schema.StreamReader[*schema.Message], error) {
			sr, sw := schema.Pipe[*schema.Message](1)
			go func() {
				defer sw.Close()
				close(started)
				<-ctx.Done()
				sw.Send(nil, ctx.Err())
			}()
			return sr, nil
		})
		defer func() { _ = a.Close() }()

		done := make(chan struct{})
		go func() {
			defer close(done)
			a.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/chat",
				strings.NewReader(`{"id":"s-del-race","message":{"id":"u1","role":"user","content":"running"}}`)))
		}()
		<-started

		recDel := httptest.NewRecorder()
		a.Handler().ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, "/api/sessions/s-del-race", nil))
		<-done
		if recDel.Code != http.StatusNoContent {
			t.Fatalf("expected 204 deleting active session, got %d %s", recDel.Code, recDel.Body.String())
		}
		if sess, ok, _ := store.GetSession(context.Background(), "s-del-race"); ok || sess != nil {
			t.Fatalf("expected deleted session to remain absent (no ghost write), got %+v", sess)
		}
	})
}
