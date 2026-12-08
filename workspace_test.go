package agentkit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/SummerTea/agentkit/internal/engine"
)

func TestWorkspaceContextAgentsMDAndSkills(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("# Project Rules\nAlways run go test.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(dir, ".agents", "skills", "deploy-check")
	if err := os.MkdirAll(filepath.Join(skillDir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: deploy-check\ndescription: Verify pre-release readiness.\n---\n# Steps\n1. Check health\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "references", "checklist.md"), []byte("- item A\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wc, err := LoadWorkspace(WorkspaceConfig{Dir: dir})
	if err != nil {
		t.Fatalf("LoadWorkspace: %v", err)
	}
	if wc.AgentsMDPath != "AGENTS.md" || !strings.Contains(wc.AgentsMDContent, "Always run go test") {
		t.Fatalf("unexpected AGENTS.md: %+v", wc)
	}
	if len(wc.Skills) != 1 || wc.Skills[0].Name != "deploy-check" {
		t.Fatalf("unexpected skills: %+v", wc.Skills)
	}

	// Load full SKILL.md body & bundled reference via load_skill tool.
	tool := wc.LoadSkillTool()
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"name":"deploy-check"}`))
	if err != nil || !strings.Contains(out, "Check health") {
		t.Fatalf("load_skill body failed: err=%v out=%s", err, out)
	}
	refOut, err := tool.Execute(context.Background(), json.RawMessage(`{"name":"deploy-check","reference":"checklist.md"}`))
	if err != nil || !strings.Contains(refOut, "item A") {
		t.Fatalf("load_skill reference failed: err=%v out=%s", err, refOut)
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"name":"deploy-check","reference":"../../AGENTS.md"}`)); err == nil {
		t.Fatal("expected reference path traversal to be rejected")
	}

	// Verify /api/config exposes skills, AGENTS.md, and 128k default ContextWindow.
	a, err := newWithEngine(Config{
		Workspace: WorkspaceConfig{Dir: dir},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "u1"}, nil
		},
	}, engine.NewWithModel(&staticMockModel{reply: "ok"}))
	if err != nil {
		t.Fatalf("newWithEngine: %v", err)
	}

	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/config status=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`"maxContextTokens":128000`, `"autoCompactThreshold":0.85`, `"deploy-check"`, `"AGENTS.md"`, `"load_skill"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("/api/config missing %s in %s", want, body)
		}
	}
}

func TestManualAndAutoContextCompaction(t *testing.T) {
	store := NewMemoryStore()
	ctx := context.Background()
	for i := 0; i < 8; i++ {
		_ = store.AppendMessages(ctx, "s-compact", "u1",
			StoredMessage{ID: "u-" + string(rune('a'+i)), Role: "user", Content: strings.Repeat("历史排查日志内容 ", 20)},
			StoredMessage{ID: "a-" + string(rune('a'+i)), Role: "assistant", Content: strings.Repeat("分析结果摘要 ", 20)},
		)
	}

	mock := &staticMockModel{reply: "- 保留关键排查结论"}
	a, err := newWithEngine(Config{
		SessionStore: store,
		LLM: LLMConfig{
			ContextWindow:        200, // small window to trigger >85% auto-compaction
			AutoCompactThreshold: 0.85,
		},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "u1"}, nil
		},
	}, engine.NewWithModel(mock))
	if err != nil {
		t.Fatalf("newWithEngine: %v", err)
	}

	// 1. Manual compaction endpoint POST /api/sessions/s-compact/compact.
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/sessions/s-compact/compact", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("manual compact failed: %d %s", rec.Code, rec.Body.String())
	}
	var compactResp struct {
		Compacted    bool `json:"compacted"`
		BeforeTokens int  `json:"beforeTokens"`
		AfterTokens  int  `json:"afterTokens"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &compactResp); err != nil {
		t.Fatalf("decode compact response: %v", err)
	}
	if !compactResp.Compacted || compactResp.AfterTokens >= compactResp.BeforeTokens {
		t.Fatalf("expected tokens to shrink: %+v", compactResp)
	}

	// 2. Auto-compaction (>85% threshold) during POST /api/chat emits data-compacted + data-usage chunks.
	longText := strings.Repeat("详细堆栈信息与指标记录 ", 25)
	payload := map[string]any{
		"id": "s-auto",
		"messages": []map[string]any{
			{"id": "1", "role": "user", "parts": []map[string]string{{"type": "text", "text": longText}}},
			{"id": "2", "role": "assistant", "parts": []map[string]string{{"type": "text", "text": longText}}},
			{"id": "3", "role": "user", "parts": []map[string]string{{"type": "text", "text": longText}}},
			{"id": "4", "role": "assistant", "parts": []map[string]string{{"type": "text", "text": longText}}},
			{"id": "5", "role": "user", "parts": []map[string]string{{"type": "text", "text": "继续排查"}}},
		},
	}
	raw, _ := json.Marshal(payload)
	recAuto := httptest.NewRecorder()
	a.Handler().ServeHTTP(recAuto, httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(string(raw))))
	if recAuto.Code != http.StatusOK {
		t.Fatalf("auto-compact chat status=%d body=%s", recAuto.Code, recAuto.Body.String())
	}
	sseBody := recAuto.Body.String()
	if !strings.Contains(sseBody, `"type":"data-compacted"`) {
		t.Fatalf("expected data-compacted chunk in SSE, got %s", sseBody)
	}
	if !strings.Contains(sseBody, `"type":"data-usage"`) {
		t.Fatalf("expected data-usage chunk in SSE, got %s", sseBody)
	}
}

func TestWorkspaceContextFromFS(t *testing.T) {
	fsys := fstest.MapFS{
		"AGENTS.md": &fstest.MapFile{
			Data: []byte("# Embedded Rules\nStay read-only.\n"),
		},
		".agents/skills/health-check/SKILL.md": &fstest.MapFile{
			Data: []byte("---\nname: health-check\ndescription: Check service health\n---\n# Steps\nRun runtime_health\n"),
		},
		".agents/skills/health-check/references/thresholds.md": &fstest.MapFile{
			Data: []byte("p99 < 100ms\n"),
		},
	}

	a, err := newWithEngine(Config{
		Workspace: WorkspaceConfig{
			FS:       fsys,
			AgentsMD: "Extra inline rule.",
		},
		ActorResolver: func(_ context.Context, _ *http.Request) (Actor, error) {
			return Actor{ID: "u1"}, nil
		},
	}, engine.NewWithModel(&staticMockModel{reply: "ok"}))
	if err != nil {
		t.Fatalf("newWithEngine(Workspace.FS): %v", err)
	}

	if a.workspace == nil || !strings.Contains(a.workspace.AgentsMDContent, "Stay read-only") || !strings.Contains(a.workspace.AgentsMDContent, "Extra inline rule") {
		t.Fatalf("unexpected merged workspace AGENTS.md: %+v", a.workspace)
	}

	// Verify load_skill reads from embedded fs.FS and rejects traversal.
	var loadSkill Tool
	for _, tl := range a.tools {
		if tl.Name() == "load_skill" {
			loadSkill = tl
			break
		}
	}
	if loadSkill == nil {
		t.Fatal("expected load_skill tool from Workspace.FS")
	}
	out, err := loadSkill.Execute(context.Background(), json.RawMessage(`{"name":"health-check","reference":"thresholds.md"}`))
	var parsed map[string]any
	if err != nil || json.Unmarshal([]byte(out), &parsed) != nil || !strings.Contains(parsed["content"].(string), "p99 < 100ms") {
		t.Fatalf("load_skill fs.FS reference failed: err=%v out=%s", err, out)
	}
	if _, err := loadSkill.Execute(context.Background(), json.RawMessage(`{"name":"health-check","reference":"../../../AGENTS.md"}`)); err == nil {
		t.Fatal("expected traversal on Workspace.FS reference to fail")
	}
}

func TestLoadWorkspaceLayeredAndAutoSkillPrompt(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("Disk rule: verify db health.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Disk overrides embedded skill "alpha" and adds "beta" in top-level skills/ and "gamma" in custom_skills/.
	if err := os.MkdirAll(filepath.Join(dir, "skills", "beta"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "beta", "SKILL.md"), []byte("---\nname: beta\ndescription: Beta disk skill\n---\nBeta body step 1.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "custom_skills", "gamma"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "custom_skills", "gamma", "SKILL.md"), []byte("---\nname: gamma\ndescription: Gamma custom dir skill\n---\nGamma custom steps.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	embeddedFS := fstest.MapFS{
		"AGENTS.md": &fstest.MapFile{Data: []byte("Embedded rule: mask tokens.\n")},
		".agents/skills/alpha/SKILL.md": &fstest.MapFile{
			Data: []byte("---\nname: alpha\ndescription: Alpha embedded skill\n---\nAlpha embedded body.\n"),
		},
		".agents/skills/alpha/references/guide.md": &fstest.MapFile{
			Data: []byte("alpha-ref-content"),
		},
	}

	wc, err := LoadWorkspace(WorkspaceConfig{
		FS:         embeddedFS,
		Dir:        dir,
		AgentsMD:   "Inline rule: concise output.",
		SkillsDirs: []string{"custom_skills"},
	})
	if err != nil {
		t.Fatalf("LoadWorkspace: %v", err)
	}

	prompt := wc.PromptSupplement()
	for _, want := range []string{
		"Embedded rule: mask tokens.",
		"Disk rule: verify db health.",
		"Inline rule: concise output.",
		"[Workspace Skills (Preloaded)]",
		"Alpha embedded body.",
		"Beta body step 1.",
		"Gamma custom steps.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("PromptSupplement missing %q:\n%s", want, prompt)
		}
	}

	// load_skill reference should still resolve against embedded alpha's fs.FS even though wc.RootDir is dir.
	tool := wc.LoadSkillTool()
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"name":"alpha","reference":"guide.md"}`))
	if err != nil || !strings.Contains(out, "alpha-ref-content") {
		t.Fatalf("load_skill embedded reference failed in layered workspace: err=%v out=%s", err, out)
	}

	// Verify summary mode omits skill bodies.
	wcSummary, err := LoadWorkspace(WorkspaceConfig{
		FS:              embeddedFS,
		SkillPromptMode: "summary",
	})
	if err != nil {
		t.Fatalf("LoadWorkspace(summary): %v", err)
	}
	summaryPrompt := wcSummary.PromptSupplement()
	if strings.Contains(summaryPrompt, "Alpha embedded body.") || !strings.Contains(summaryPrompt, "Alpha embedded skill") {
		t.Fatalf("expected summary mode to omit body and keep description, got:\n%s", summaryPrompt)
	}

	// Verify MaxPromptSkillBytes overflows extra skills into summary section.
	wcBudget, err := LoadWorkspace(WorkspaceConfig{
		FS:                  embeddedFS,
		Dir:                 dir,
		MaxPromptSkillBytes: 25, // only first skill fits
	})
	if err != nil {
		t.Fatalf("LoadWorkspace(budget): %v", err)
	}
	budgetPrompt := wcBudget.PromptSupplement()
	if !strings.Contains(budgetPrompt, "Alpha embedded body.") || !strings.Contains(budgetPrompt, "[Additional Agent Skills (load on demand)]") {
		t.Fatalf("expected partial preload + overflow summary, got:\n%s", budgetPrompt)
	}
}
