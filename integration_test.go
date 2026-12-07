package agentkit_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"agentkit"
	runtimetools "agentkit/tools/runtime"
)

// TestLiveLLMIntegration runs an end-to-end AG-UI SSE + Eino ADK + runtime tool-calling
// integration test against a real OpenAI-compatible model endpoint when environment variables
// AGENTKIT_TEST_BASE_URL, AGENTKIT_TEST_API_KEY, and AGENTKIT_TEST_MODEL are provided.
func TestLiveLLMIntegration(t *testing.T) {
	baseURL := strings.TrimSpace(os.Getenv("AGENTKIT_TEST_BASE_URL"))
	apiKey := strings.TrimSpace(os.Getenv("AGENTKIT_TEST_API_KEY"))
	modelName := strings.TrimSpace(os.Getenv("AGENTKIT_TEST_MODEL"))
	if baseURL == "" || apiKey == "" || modelName == "" {
		t.Skip("skipping live LLM integration test: set AGENTKIT_TEST_BASE_URL, AGENTKIT_TEST_API_KEY, AGENTKIT_TEST_MODEL")
	}

	store := agentkit.NewMemoryStore()
	var auditActions []string

	agent, err := agentkit.New(agentkit.Config{
		Name:        "integration-agent",
		Description: "Live integration test agent",
		LLM: agentkit.LLMConfig{
			BaseURL:     baseURL,
			APIKey:      apiKey,
			Model:       modelName,
			HTTPTimeout: 60 * time.Second,
		},
		PromptProvider: agentkit.DefaultPromptProvider(
			"You are a concise Go runtime diagnostics assistant. When asked about Go runtime stats or goroutines, you MUST call the runtime_stats tool first and then summarize the exact numbers.",
		),
		ActorResolver: func(_ context.Context, r *http.Request) (agentkit.Actor, error) {
			if r.Header.Get("Authorization") == "Bearer integration-secret" {
				return agentkit.Actor{ID: "tester-1", Name: "Integration Tester", Roles: []string{"sre"}}, nil
			}
			return agentkit.Actor{}, agentkit.ErrUnauthenticated
		},
		SessionStore: store,
		AuditHook: func(_ context.Context, ev agentkit.AuditEvent) {
			auditActions = append(auditActions, ev.Action+":"+ev.Status)
		},
		MaxSteps:           5,
		ToolTimeout:        10 * time.Second,
		MaxToolOutputBytes: 8 * 1024,
	})
	if err != nil {
		t.Fatalf("agentkit.New failed: %v", err)
	}
	agent.RegisterTools(runtimetools.All()...)

	mux := http.NewServeMux()
	h := http.StripPrefix("/_agent", agent.Handler())
	mux.Handle("/_agent", h)
	mux.Handle("/_agent/", h)

	ts := httptest.NewServer(mux)
	defer ts.Close()

	payload := map[string]any{
		"threadId": "live-thread-1",
		"runId":    "live-run-1",
		"messages": []map[string]any{
			{
				"id":      "msg-u-1",
				"role":    "user",
				"content": "请调用 runtime_stats 工具，告诉我当前的 Go 版本和 goroutine 数量。",
			},
		},
		"context": []map[string]string{
			{"description": "hostContext", "value": `{"env":"integration","service":"gatex"}`},
		},
	}
	raw, _ := json.Marshal(payload)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/_agent/api/agui", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer integration-secret")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /_agent/api/agui failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}

	var eventTypes []string
	var assistantText strings.Builder
	var sawToolResult bool

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("invalid SSE JSON frame %q: %v", line, err)
		}
		evType, _ := ev["type"].(string)
		eventTypes = append(eventTypes, evType)
		switch evType {
		case "TEXT_MESSAGE_CONTENT":
			if delta, ok := ev["delta"].(string); ok {
				assistantText.WriteString(delta)
			}
		case "TOOL_CALL_RESULT":
			sawToolResult = true
		case "RUN_ERROR":
			t.Fatalf("received RUN_ERROR from live run: %v", ev)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("SSE read error: %v", err)
	}

	t.Logf("Live SSE events count=%d types=%v", len(eventTypes), compactTypes(eventTypes))
	t.Logf("Live assistant reply: %s", assistantText.String())
	t.Logf("Audit trail: %v", auditActions)

	if len(eventTypes) == 0 || eventTypes[0] != "RUN_STARTED" {
		t.Fatalf("expected first event RUN_STARTED, got %v", eventTypes)
	}
	if eventTypes[len(eventTypes)-1] != "RUN_FINISHED" {
		t.Fatalf("expected last event RUN_FINISHED, got %v", eventTypes)
	}
	if !sawToolResult {
		t.Fatalf("expected live LLM to execute runtime_stats tool (TOOL_CALL_RESULT missing)")
	}
	if strings.TrimSpace(assistantText.String()) == "" {
		t.Fatalf("expected non-empty assistant reply")
	}

	sess, ok, err := store.GetSession(context.Background(), "live-thread-1")
	if err != nil || !ok || len(sess.Messages) < 2 {
		t.Fatalf("expected persisted session with messages, ok=%v err=%v sess=%+v", ok, err, sess)
	}
}

func compactTypes(in []string) []string {
	var out []string
	for _, s := range in {
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}
