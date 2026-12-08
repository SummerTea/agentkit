package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"agentkit"
	exectools "agentkit/tools/exec"
	fstools "agentkit/tools/fs"
	runtimetools "agentkit/tools/runtime"

	_ "github.com/lib/pq"
)

func main() {
	baseURL := envOrDefault("AGENTKIT_LLM_BASE_URL", "https://api.openai.com/v1")
	apiKey := os.Getenv("AGENTKIT_LLM_API_KEY")
	modelName := envOrDefault("AGENTKIT_LLM_MODEL", "gpt-4o-mini")
	demoToken := envOrDefault("AGENTKIT_DEMO_TOKEN", "demo-token-123")
	listenAddr := envOrDefault("AGENTKIT_ADDR", ":8080")
	workspaceDir := envOrDefault("AGENTKIT_WORKSPACE_DIR", ".")
	pgDSN := strings.TrimSpace(os.Getenv("AGENTKIT_PG_DSN"))

	var sessionStore agentkit.SessionStore
	var checkpointStore agentkit.CheckpointStore
	storeMode := "memory"

	if pgDSN != "" {
		db, err := sql.Open("postgres", pgDSN)
		if err != nil {
			log.Fatalf("open postgres: %v", err)
		}
		defer db.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := db.PingContext(ctx); err != nil {
			cancel()
			log.Fatalf("ping postgres: %v", err)
		}
		sqlStore, err := agentkit.NewSQLStoreWithDialect(db, agentkit.DialectPostgres, "agentkit_demo_")
		if err != nil {
			cancel()
			log.Fatalf("init SQLStore: %v", err)
		}
		if err := sqlStore.InitSchema(ctx); err != nil {
			cancel()
			log.Fatalf("init SQLStore schema: %v", err)
		}
		cancel()

		sessionStore = sqlStore
		checkpointStore = sqlStore
		storeMode = "postgres (agentkit_demo_*)"
	}

	agent, err := agentkit.New(agentkit.Config{
		Name:                 "ops-copilot",
		Description:          "Turnkey embedded operations & workspace assistant",
		WorkspaceDir:         workspaceDir,
		MaxContextTokens:     256000,
		AutoCompactThreshold: 0.85,
		LLM: agentkit.LLMConfig{
			BaseURL: baseURL,
			APIKey:  apiKey,
			Model:   modelName,
		},
		UI: agentkit.UIConfig{
			Title:   "AgentKit Ops Copilot",
			Welcome: "开箱即用的嵌入式 Agent 样板：支持运行时诊断、工作区文件检索、受限命令执行、Skills / AGENTS.md 与 256k 自动压缩。",
			Suggestions: []string{
				"/go-diagnostics 检查当前服务健康和仓库状态",
				"列出当前工程根目录结构，并读取 go.mod 的核心依赖",
				"查询 payments 服务的当前状态和近期严重告警",
			},
		},
		PromptProvider: agentkit.DefaultPromptProvider(
			"You are an embedded operations and engineering assistant. Always call registered tools to gather live facts before answering runtime, codebase, service, or alert questions. Reply concisely in the user's language.",
		),
		ActorResolver: func(_ context.Context, r *http.Request) (agentkit.Actor, error) {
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
		SessionStore:       sessionStore,
		CheckpointStore:    checkpointStore,
		AuditHook: func(_ context.Context, ev agentkit.AuditEvent) {
			log.Printf("[audit] action=%s actor=%s tool=%s status=%s dur=%s err=%q",
				ev.Action, ev.Actor.ID, ev.ToolName, ev.Status, ev.Duration, ev.Err)
		},
		MaxSteps:           8,
		ToolTimeout:        12 * time.Second,
		MaxToolOutputBytes: 24 * 1024,
	})
	if err != nil {
		log.Fatalf("init agentkit: %v", err)
	}

	// Register turnkey built-in toolkits: runtime diagnostics + sandboxed fs + allowlisted run_cmd + domain tools.
	agent.RegisterTools(runtimetools.All()...)
	agent.RegisterTools(fstools.ReadOnlyTools(workspaceDir)...)
	agent.RegisterTools(exectools.ReadOnlyCmdTool(workspaceDir))
	agent.RegisterTools(
		agentkit.NewFuncTool(
			"query_service_status",
			"Query the operational status, p99 latency, and error rate of a named internal service.",
			agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
				"service": {Type: "string", Description: "Service name, e.g. payments, gateway, auth"},
			}, "service"),
			func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					Service string `json:"service"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return "", err
				}
				status := "healthy"
				p99 := 24.5
				errRate := 0.001
				if strings.EqualFold(in.Service, "payments") {
					status = "degraded"
					p99 = 412.8
					errRate = 0.034
				}
				resp := map[string]any{
					"service":    in.Service,
					"status":     status,
					"p99_ms":     p99,
					"error_rate": errRate,
					"checked_at": time.Now().UTC().Format(time.RFC3339),
				}
				b, err := json.Marshal(resp)
				return string(b), err
			},
		),
		agentkit.NewFuncTool(
			"list_recent_alerts",
			"List recent active alerts across internal services, optionally filtered by severity (critical, warning).",
			agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
				"severity": {Type: "string", Description: "Optional severity filter", Enum: []string{"critical", "warning"}},
			}),
			func(_ context.Context, args json.RawMessage) (string, error) {
				var in struct {
					Severity string `json:"severity"`
				}
				_ = json.Unmarshal(args, &in)
				alerts := []map[string]any{
					{"id": "ALT-101", "service": "payments", "severity": "critical", "summary": "Upstream bank gateway p99 > 400ms", "since": "6m ago"},
					{"id": "ALT-102", "service": "gateway", "severity": "warning", "summary": "TLS handshake retries elevated in ap-northeast-1", "since": "18m ago"},
				}
				if in.Severity != "" {
					var filtered []map[string]any
					for _, a := range alerts {
						if a["severity"] == in.Severity {
							filtered = append(filtered, a)
						}
					}
					alerts = filtered
				}
				b, err := json.Marshal(map[string]any{"alerts": alerts, "count": len(alerts)})
				return string(b), err
			},
		),
	)

	mux := http.NewServeMux()

	agentHandler := http.StripPrefix("/_agent", agent.Handler())
	mux.Handle("/_agent", agentHandler)
	mux.Handle("/_agent/", agentHandler)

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

	mux.Handle("/iframe-host/", http.StripPrefix("/iframe-host/", http.FileServer(http.Dir("examples/iframe-host"))))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>AgentKit Turnkey Demo</title>
<style>body{font-family:-apple-system,sans-serif;max-width:680px;margin:48px auto;padding:0 20px;line-height:1.7;color:#0f172a}
a{color:#2563eb;font-weight:600}code{background:#f1f5f9;padding:2px 6px;border-radius:6px}</style></head>
<body>
<h1>AgentKit 开箱即用样板工程</h1>
<p>存储：<code>%s</code> · 模型：<code>%s</code> · 工作区：<code>%s</code> · 上下文上限：<code>256k (>85%% 自动压缩)</code></p>
<ul>
  <li><a href="/login-demo">独立页直开（自动写入同源 Cookie 并跳转 /_agent/）</a></li>
  <li><a href="/iframe-host/">iframe 嵌入宿主演示（postMessage 动态推送 Bearer Token / 主题 / PageContext）</a></li>
  <li><a href="/_agent/api/config">查看配置、已绑定工具与 Skills 清单 (/_agent/api/config)</a></li>
  <li><a href="/_agent/api/health">健康检查 (/_agent/api/health)</a></li>
</ul>
</body></html>`, storeMode, modelName, workspaceDir)
	})

	fmt.Printf("AgentKit demo listening on %s (store=%s, model=%s, workspace=%s)\n", listenAddr, storeMode, modelName, workspaceDir)
	log.Fatal(http.ListenAndServe(listenAddr, mux))
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
