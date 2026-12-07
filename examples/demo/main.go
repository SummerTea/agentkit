package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"agentkit"
	runtimetools "agentkit/tools/runtime"
)

func main() {
	baseURL := envOrDefault("AGENTKIT_LLM_BASE_URL", "https://api.openai.com/v1")
	apiKey := os.Getenv("AGENTKIT_LLM_API_KEY")
	modelName := envOrDefault("AGENTKIT_LLM_MODEL", "gpt-4o-mini")
	demoToken := envOrDefault("AGENTKIT_DEMO_TOKEN", "demo-token-123")
	listenAddr := envOrDefault("AGENTKIT_ADDR", ":8080")

	agent, err := agentkit.New(agentkit.Config{
		Name:        "ops-copilot",
		Description: "Demo embedded operations assistant",
		LLM: agentkit.LLMConfig{
			BaseURL: baseURL,
			APIKey:  apiKey,
			Model:   modelName,
		},
		UI: agentkit.UIConfig{
			Title:   "AgentKit Ops Copilot",
			Welcome: "Inspect Go runtime metrics or check demo service health.",
			Suggestions: []string{
				"Check current Go runtime memory and goroutines",
				"Check the status of the payments service",
			},
		},
		PromptProvider: agentkit.DefaultPromptProvider(
			"You are an embedded operations assistant. Always prefer calling registered tools before answering runtime or service questions.",
		),
		ActorResolver: func(_ context.Context, r *http.Request) (agentkit.Actor, error) {
			// Accept either Bearer token (from iframe postMessage) or demo cookie (same-origin standalone).
			if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
				if strings.TrimPrefix(auth, "Bearer ") == demoToken {
					return agentkit.Actor{ID: "operator-1", Name: "Demo Operator", Roles: []string{"sre"}}, nil
				}
			}
			if c, err := r.Cookie("agentkit_demo_auth"); err == nil && c.Value == demoToken {
				return agentkit.Actor{ID: "operator-1", Name: "Demo Operator", Roles: []string{"sre"}}, nil
			}
			return agentkit.Actor{}, agentkit.ErrUnauthenticated
		},
		AuditHook: func(_ context.Context, ev agentkit.AuditEvent) {
			log.Printf("[audit] action=%s actor=%s tool=%s status=%s dur=%s err=%q",
				ev.Action, ev.Actor.ID, ev.ToolName, ev.Status, ev.Duration, ev.Err)
		},
		MaxSteps:           6,
		ToolTimeout:        10 * time.Second,
		MaxToolOutputBytes: 16 * 1024,
	})
	if err != nil {
		log.Fatalf("init agentkit: %v", err)
	}

	// Register built-in Go runtime diagnostic tools + a sample domain tool.
	agent.RegisterTools(runtimetools.All()...)
	agent.RegisterTools(agentkit.NewFuncTool(
		"query_service_status",
		"Query the operational status and recent latency of a named internal service.",
		agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"service": {Type: "string", Description: "Service name, e.g. payments or gateway"},
		}, "service"),
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Service string `json:"service"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			resp := map[string]any{
				"service":    in.Service,
				"status":     "healthy",
				"p99_ms":     24.5,
				"error_rate": 0.001,
				"checked_at": time.Now().UTC().Format(time.RFC3339),
			}
			b, err := json.Marshal(resp)
			return string(b), err
		},
	))

	mux := http.NewServeMux()

	// Mount AgentKit under /_agent (both /_agent and /_agent/ work cleanly).
	agentHandler := http.StripPrefix("/_agent", agent.Handler())
	mux.Handle("/_agent", agentHandler)
	mux.Handle("/_agent/", agentHandler)

	// Convenience login endpoint that sets a same-origin cookie for standalone demo browsing.
	mux.HandleFunc("/login-demo", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{
			Name:     "agentkit_demo_auth",
			Value:    demoToken,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, "/_agent/", http.StatusFound)
	})

	// Serve the iframe host demo page on the same origin.
	mux.Handle("/iframe-host/", http.StripPrefix("/iframe-host/", http.FileServer(http.Dir("examples/iframe-host"))))

	fmt.Printf("AgentKit demo listening on %s\n", listenAddr)
	fmt.Printf("  Standalone UI (cookie login): http://localhost%s/login-demo\n", listenAddr)
	fmt.Printf("  Standalone UI (direct):       http://localhost%s/_agent/\n", listenAddr)
	fmt.Printf("  Iframe host demo:             http://localhost%s/iframe-host/\n", listenAddr)

	log.Fatal(http.ListenAndServe(listenAddr, mux))
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
