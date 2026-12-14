package main

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/SummerTea/agentkit"

	_ "github.com/lib/pq"
)

//go:embed all:assets
var demoAssets embed.FS

type serviceStatusInput struct {
	Service string `json:"service" desc:"Service name, e.g. payments, gateway, auth"`
}

type alertsInput struct {
	Severity string `json:"severity,omitempty" desc:"Optional severity filter" enum:"critical,warning"`
}

func main() {
	baseURL := envOrDefault("AGENTKIT_LLM_BASE_URL", "https://api.openai.com/v1")
	apiKey := os.Getenv("AGENTKIT_LLM_API_KEY")
	modelName := envOrDefault("AGENTKIT_LLM_MODEL", "gpt-4o-mini")
	rawVision := strings.TrimSpace(os.Getenv("AGENTKIT_LLM_VISION"))
	supportsVision := strings.EqualFold(rawVision, "true") || rawVision == "1"
	demoToken := envOrDefault("AGENTKIT_DEMO_TOKEN", "demo-token-123")
	listenAddr := envOrDefault("AGENTKIT_ADDR", ":8080")
	workspaceDir := envOrDefault("AGENTKIT_WORKSPACE_DIR", ".")
	pgDSN := strings.TrimSpace(os.Getenv("AGENTKIT_PG_DSN"))
	sqliteDSN := strings.TrimSpace(os.Getenv("AGENTKIT_SQLITE_DSN"))

	var dbCfg agentkit.DatabaseConfig
	storeMode := "memory"
	if pgDSN != "" {
		dbCfg = agentkit.DatabaseConfig{
			Driver:      "postgres",
			DSN:         pgDSN,
			Dialect:     agentkit.DialectPostgres,
			TablePrefix: "agentkit_demo_",
		}
		storeMode = "postgres (agentkit_demo_*)"
	} else if sqliteDSN != "" {
		dbCfg = agentkit.DatabaseConfig{
			Driver:      "sqlite3",
			DSN:         sqliteDSN,
			Dialect:     agentkit.DialectSQLite,
			TablePrefix: "agentkit_demo_",
		}
		storeMode = "sqlite (agentkit_demo_*)"
	}

	assetsSub, err := fs.Sub(demoAssets, "assets")
	if err != nil {
		log.Fatalf("sub demo assets: %v", err)
	}
	embeddedWorkspace, err := fs.Sub(demoAssets, "assets/embedded_workspace")
	if err != nil {
		log.Fatalf("sub embedded workspace: %v", err)
	}
	customSkinBytes, _ := fs.ReadFile(demoAssets, "assets/custom-skin.css")

	authResolver := func(_ context.Context, r *http.Request) (agentkit.Actor, error) {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			if strings.TrimPrefix(auth, "Bearer ") == demoToken {
				return agentkit.Actor{ID: "operator-1", Name: "Demo Operator", Roles: []string{"sre"}}, nil
			}
		}
		if c, err := r.Cookie("agentkit_demo_auth"); err == nil && c.Value == demoToken {
			return agentkit.Actor{ID: "operator-1", Name: "Demo Operator", Roles: []string{"sre"}}, nil
		}
		return agentkit.Actor{}, agentkit.ErrUnauthenticated
	}

	// Domain tools constructed via ergonomic NewTypedTool[In].
	serviceStatusTool := agentkit.NewTypedTool("query_service_status",
		"Query the operational status, p99 latency, and error rate of a named internal service.",
		func(_ context.Context, in serviceStatusInput) (any, error) {
			status := "healthy"
			p99 := 24.5
			errRate := 0.001
			if strings.EqualFold(in.Service, "payments") {
				status = "degraded"
				p99 = 412.8
				errRate = 0.034
			} else if strings.EqualFold(in.Service, "gateway") {
				status = "warning"
				p99 = 68.2
				errRate = 0.0042
			}
			return map[string]any{
				"service":    in.Service,
				"status":     status,
				"p99_ms":     p99,
				"error_rate": errRate,
				"checked_at": time.Now().UTC().Format(time.RFC3339),
			}, nil
		},
	)

	alertsTool := agentkit.NewTypedTool("list_recent_alerts",
		"List recent active alerts across internal services, optionally filtered by severity (critical, warning).",
		func(_ context.Context, in alertsInput) (any, error) {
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
			return map[string]any{"alerts": alerts, "count": len(alerts)}, nil
		},
	)

	// 1. Primary Ops Copilot mounted at /_agent/
	opsAgent, err := agentkit.New(agentkit.Config{
		Name:                      "ops-copilot",
		Description:               "Enterprise operations & workspace assistant",
		Database:                  dbCfg,
		ApprovalMode:              agentkit.ApprovalModeAuto,
		AllowApprovalModeOverride: true,
		Workspace: agentkit.WorkspaceConfig{
			FS:              embeddedWorkspace,
			Dir:             workspaceDir,
			SkillPromptMode: "auto",
		},
		LLM: agentkit.LLMConfig{
			BaseURL:              baseURL,
			APIKey:               apiKey,
			Model:                modelName,
			ContextWindow:        128000,
			AutoCompactThreshold: 0.85,
			SupportsVision:       supportsVision,
			SupportsReasoning:    true,
		},
		Builtins: agentkit.BuiltinsStandard(workspaceDir),
		UI: agentkit.UIConfig{
			Title:    "AgentKit Ops Copilot",
			Welcome:  "企业级嵌入式运维助手：支持 Auto/YOLO/Strict 分级审批、ask_user 交互式反馈表单、原生工具套件、审计日志及主题覆盖。",
			AssetsFS: assetsSub,
			Theme: agentkit.ThemeConfig{
				DefaultMode: "light",
			},
			WelcomePage: agentkit.WelcomeConfig{
				Layout:     "console",
				Badge:      "ENTERPRISE CONSOLE · HITL AUTO",
				Title:      "GateX 智能运维工作台",
				Subtitle:   "已启用 `Auto`/`YOLO`/`Strict` 人工审批流、`ask_user` 表单收集、受控文件/Shell 套件、运行时 Goroutine 堆栈诊断、PG/SQLite 审计落库，以及 `AGENTS.md` + `Skills` 自动注入。",
				FooterNote: "AgentKit SDK · 支持 /help /status /cluster /alerts /rca /form-demo 指令与审批模式切换",
				Cards: []agentkit.WelcomeCard{
					{
						Category:    "HITL Form",
						Icon:        "shield",
						Title:       "人工反馈表单与审批 (/form-demo)",
						Description: "调用 ask_user 弹出结构化表单收集发布参数后再执行受控操作",
						Command:     "/form-demo",
					},
					{
						Category:    "Instant /cmd",
						Icon:        "database",
						Title:       "查看集群实时摘要 (/cluster)",
						Description: "直连 Go 后端 SlashCommand，零 LLM 消耗毫秒返回",
						Command:     "/cluster",
					},
					{
						Category:    "Alert Triage",
						Icon:        "shield",
						Title:       "排查当前严重告警",
						Description: "调用 list_recent_alerts 与 query_service_status 定位根因",
						Prompt:      "查询近期严重告警，并结合 payments 服务状态给出排查结论",
					},
					{
						Category:    "Workspace FS",
						Icon:        "folder",
						Title:       "检视工程结构与依赖",
						Description: "通过 list_dir 和 read_file 读取当前工作区关键文件",
						Prompt:      "列出当前工作区目录结构，并读取 go.mod 核心依赖",
					},
					{
						Category:    "Runtime & Image",
						Icon:        "image",
						Title:       "服务健康与架构图查看",
						Description: "调用 runtime_health 及 read_image 检查服务与架构图",
						Prompt:      "检查当前 Go 运行时健康状态，并读取 examples/demo/assets/sample-architecture.png",
					},
				},
			},
			WelcomeProvider: func(_ context.Context, actor agentkit.Actor, pageCtx agentkit.PageContext) agentkit.WelcomeConfig {
				svc, _ := pageCtx["service"].(string)
				if svc == "" {
					return agentkit.WelcomeConfig{}
				}
				return agentkit.WelcomeConfig{
					Badge:    fmt.Sprintf("FOCUS: %s · %s", strings.ToUpper(svc), actor.ID),
					Subtitle: fmt.Sprintf("当前聚焦服务 **`%s`**。可直接执行 `/rca %s` 生成根因排查方案，或点击下方快捷任务。", svc, svc),
				}
			},
		},
		PromptProvider: agentkit.DefaultPromptProvider(
			"You are an embedded enterprise operations and engineering assistant. Always call registered tools to gather live facts before answering runtime, codebase, service, or alert questions. Reply concisely in the user's language.",
		),
		ActorResolver: authResolver,
		AuditHook: func(_ context.Context, ev agentkit.AuditEvent) {
			log.Printf("[audit] action=%s actor=%s tool=%s status=%s dur=%dms err=%q",
				ev.Action, ev.Actor.ID, ev.ToolName, ev.Status, ev.DurationMs, ev.Err)
		},
		Logger:             slog.Default(),
		MaxSteps:           8,
		ToolTimeout:        12 * time.Second,
		MaxToolOutputBytes: 24 * 1024,
	})
	if err != nil {
		log.Fatalf("init opsAgent: %v", err)
	}
	defer func() { _ = opsAgent.Close() }()

	opsAgent.RegisterTools(serviceStatusTool, alertsTool)
	opsAgent.RegisterCommands(
		agentkit.SlashCommand{
			Name:        "cluster",
			Category:    "运维指令",
			Description: "直连查看集群与节点运行状态 (免 LLM 消耗)",
			Kind:        agentkit.CommandKindAction,
			Handler: func(_ context.Context, req agentkit.CommandRequest) (agentkit.CommandResult, error) {
				md := fmt.Sprintf(
					"### 集群运行概况（实时直连返回）\n\n"+
						"| 节点 / 区域 | 状态 | CPU | 内存 | 活跃实例 |\n|---|---|---|---|---|\n"+
						"| `ap-northeast-1a` | `healthy` | `31%%` | `54%%` | `18` |\n"+
						"| `ap-northeast-1b` | `degraded (payments)` | `78%%` | `72%%` | `12` |\n\n"+
						"> 操作者：`%s` · 同步页面上下文：`%v`",
					req.Actor.ID, req.PageContext,
				)
				return agentkit.CommandResult{Markdown: md, Notice: "集群快照已刷新"}, nil
			},
		},
		agentkit.SlashCommand{
			Name:        "alerts",
			Category:    "运维指令",
			ArgsHint:    "[critical|warning]",
			Description: "直连拉取活跃告警列表",
			Kind:        agentkit.CommandKindAction,
			Handler: func(_ context.Context, req agentkit.CommandRequest) (agentkit.CommandResult, error) {
				sev := strings.ToLower(strings.TrimSpace(req.Args))
				rows := []string{
					"| `ALT-101` | `payments` | `critical` | Upstream bank gateway p99 > 400ms | `6m ago` |",
					"| `ALT-102` | `gateway` | `warning` | TLS handshake retries elevated in ap-northeast-1 | `18m ago` |",
				}
				var sb strings.Builder
				sb.WriteString("### 活跃告警清单\n\n| ID | 服务 | 级别 | 摘要 | 持续 |\n|---|---|---|---|---|\n")
				for _, r := range rows {
					if sev == "" || strings.Contains(r, "`"+sev+"`") {
						sb.WriteString(r + "\n")
					}
				}
				return agentkit.CommandResult{Markdown: sb.String()}, nil
			},
		},
		agentkit.SlashCommand{
			Name:        "rca",
			Category:    "运维指令",
			ArgsHint:    "<service>",
			Description: "针对指定服务发起标准化根因排查 (Prompt 模板指令)",
			Kind:        agentkit.CommandKindPrompt,
			Handler: func(_ context.Context, req agentkit.CommandRequest) (agentkit.CommandResult, error) {
				svc := req.Args
				if svc == "" {
					if s, ok := req.PageContext["service"].(string); ok && s != "" {
						svc = s
					} else {
						svc = "payments"
					}
				}
				prompt := fmt.Sprintf(
					"请对服务 `%s` 执行标准化根因排查：\n1. 调用 query_service_status 查询该服务最新延迟与错误率；\n2. 调用 list_recent_alerts 检查关联告警；\n3. 调用 runtime_health 检查当前进程健康；\n4. 给出定位结论与下一步止血建议。",
					svc,
				)
				return agentkit.CommandResult{Prompt: prompt}, nil
			},
		},
		agentkit.SlashCommand{
			Name:        "form-demo",
			Category:    "交互演示",
			Description: "演示 ask_user 结构化表单交互与 HITL 审批恢复流程",
			Kind:        agentkit.CommandKindPrompt,
			Handler: func(_ context.Context, _ agentkit.CommandRequest) (agentkit.CommandResult, error) {
				prompt := "请先调用 `ask_user` 工具收集一次服务变更所需参数，表单需包含：1) `environment` (select: staging, prod, required)；2) `components` (multiselect: gateway, payments, auth, default: [\"gateway\"])；3) `replicas` (number, default: 2)；4) `dryRun` (boolean, default: true)；5) `reason` (textarea)。收到用户提交后再总结下一步变更计划。"
				return agentkit.CommandResult{Prompt: prompt}, nil
			},
		},
	)

	// 2. Secondary Branded Custom-CSS & Embedded Workspace.FS Agent mounted at /_branded/
	const customLogoSVG = `<svg viewBox="0 0 24 24" width="22" height="22" fill="none" stroke="currentColor" stroke-width="2"><polygon points="12 2 22 8.5 22 15.5 12 22 2 15.5 2 8.5 12 2"/><line x1="12" y1="22" x2="12" y2="15.5"/><polyline points="22 8.5 12 15.5 2 8.5"/></svg>`
	brandedAgent, err := agentkit.New(agentkit.Config{
		Name:         "release-guard",
		Description:  "Branded single-binary Workspace & Strict HITL demo",
		ApprovalMode: agentkit.ApprovalModeStrict,
		Workspace: agentkit.WorkspaceConfig{
			FS:              embeddedWorkspace,
			SkillPromptMode: "auto",
		},
		LLM: agentkit.LLMConfig{
			BaseURL:        baseURL,
			APIKey:         apiKey,
			Model:          modelName,
			ContextWindow:  128000,
			SupportsVision: supportsVision,
		},
		Builtins: agentkit.BuiltinToolsConfig{
			Runtime:   true,
			HumanForm: true,
		},
		UI: agentkit.UIConfig{
			Title:     "Release Guard Copilot",
			Welcome:   "演示多实例隔离、服务端 CustomCSS 主题覆盖，以及 Go embed.FS 打包内置 Skills。",
			CustomCSS: string(customSkinBytes),
			WelcomePage: agentkit.WelcomeConfig{
				Layout:     "centered",
				Badge:      "CUSTOM CSS + EMBEDDED WORKSPACE",
				LogoSVG:    customLogoSVG,
				Title:      "Release Guard 发布守卫",
				Subtitle:   "独立主题色板来自 `/_branded/custom.css`；`AGENTS.md` 与 `/release-audit` 技能直接打进单一二进制文件。",
				FooterNote: "Powered by AgentKit Multi-Instance Isolation",
				Cards: []agentkit.WelcomeCard{
					{
						Category:    "Embedded Skill",
						Icon:        "shield",
						Title:       "执行嵌入式发布检查 (/release-audit)",
						Description: "调用嵌入在 Go 二进制中的 SKILL.md 工作流",
						Prompt:      "/release-audit 检查当前是否满足发布条件",
					},
					{
						Category:    "Status",
						Icon:        "activity",
						Title:       "查看实例配置状态 (/status)",
						Description: "确认 128k 上下文窗口与嵌入能力",
						Command:     "/status",
					},
				},
			},
		},
		ActorResolver: authResolver,
	})
	if err != nil {
		log.Fatalf("init brandedAgent: %v", err)
	}
	defer func() { _ = brandedAgent.Close() }()
	brandedAgent.RegisterTools(serviceStatusTool, alertsTool)

	mux := http.NewServeMux()
	opsAgent.Mount(mux, "/_agent")
	brandedAgent.Mount(mux, "/_branded")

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

	mux.HandleFunc("/api/demo-meta", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"store":     storeMode,
			"model":     modelName,
			"workspace": workspaceDir,
		})
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		data, err := demoAssets.ReadFile("assets/workbench.html")
		if err != nil {
			http.Error(w, "workbench not found", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	})

	fmt.Printf("AgentKit showcase listening on %s (store=%s, model=%s, workspace=%s)\n", listenAddr, storeMode, modelName, workspaceDir)
	log.Fatal(http.ListenAndServe(listenAddr, mux))
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
