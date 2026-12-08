# agentkit

Domain-agnostic, embeddable Go Web Agent SDK built on CloudWeGo Eino (`adk.ChatModelAgent`), Vercel AI SDK UI Message Stream v1 (`x-vercel-ai-ui-message-stream: v1`), and an embedded Enterprise Console React SPA (`@assistant-ui/react` + `@assistant-ui/react-ai-sdk`, bundled via `//go:embed`).

Think of it like `net/http/pprof`, but for operational and domain AI assistants: mount `agent.Handler()` on any Go HTTP server to ship a single binary containing both the streaming backend and the Enterprise Console UI — zero external frontend build or runtime disk assets required.

> 📖 **完整接入与架构指南**：请查阅 [docs/integration.md](docs/integration.md)（涵盖认证护栏、Prompt 扩展与系统时间上下文、Workspace 附件上传、内置/自定义工具、HITL 审批流、PG/SQLite 持久化、前端嵌入与全量 HTTP API 契约）。
> 🧩 **落地案例库**：请查阅 [docs/cases/README.md](docs/cases/README.md)（含生产级落地案例：[GateX 平台运维智能体](docs/cases/gatex-ops-agent.md)）。

## Highlights

- **Zero Framework Coupling**: Root `package agentkit` imports only the Go standard library and `github.com/SummerTea/agentkit/internal/*`. Multiple isolated `agentkit.New(...)` instances can be mounted on different prefixes in one Go process.
- **Native Turnkey Toolkits (`Config.Builtins` + Presets `BuiltinsReadOnly` / `BuiltinsStandard`)**:
  - **Filesystem & Image (`FS`)**: Symlink-safe sandbox with 7 read-only tools (`read_file` with binary/image guard, `read_image` multimodal PNG/JPEG/GIF/WebP, `list_dir` depth 1-3, `find_files` `**` globs, `grep_search` regex + binary skip, `stat_file`, `tail_file`) and 4 optional write tools (`write_file`, `edit_file` with diff preview, `move_file`, `delete_file`).
  - **Command & Shell (`Exec`)**: Strict read-only `run_cmd` (allowlisted binaries + mutating git arg checks, scrubbed secret env, Unix process-group timeout kill, UTF-8 safe truncation) and optional controlled `run_shell` (`/bin/sh -c` with denylist).
  - **Runtime (`Runtime`)**: `runtime_stats`, `runtime_gc_stats`, `runtime_health`, `runtime_goroutines` (aggregated `pprof` stack groups), `system_info`.
  - **HTTP Probe (`HTTP`)**: Optional allowlisted & SSRF-hardened `http_get` (and mutating `http_request` when `AllowMethods` configured), blocking private/loopback/metadata IPs cleanly.
  - **Human Feedback Form (`HumanForm`)**: Built-in `ask_user` tool and custom `FormTool` interface for structured operator input (`text`, `textarea`, `number`, `boolean`, `select`, `multiselect`) via interactive UI forms.
  - **Ergonomic Custom Tools & Context**: Register via `NewFuncTool`, `NewTypedTool[In]` (or `NewMutationTool[In]` / `.Writable().WithConfirm()`), and read identity/context inside `Execute(ctx, args)` via `ActorFromContext(ctx)`, `SessionIDFromContext(ctx)`, and `PageContextFromContext(ctx)`.
- **Programmatic In-Process API**: Call `agent.Ask(ctx, actor, prompt)` or `agent.Run(ctx, RunInput{...})` directly in Go background jobs/CLIs without HTTP.
- **HITL Approval Workflow (`Config.ApprovalMode`)**:
  - Powered by Eino stateful checkpoints (with automatic resolution deletion + TTL pruning via `CheckpointTTL`) and `POST /api/chat/resume`, streaming `data-interrupt` chunks (`finishReason: "interrupted"`), session recovery (`pendingInterrupt`), cross-actor `403` isolation, and audit trails (`run.interrupted`, `approval.resume`, `approval.auto`, `approval.judge`).
  - **`auto` (default)**: Runs a lightweight sidecar risk check via `LLMConfig.JudgeModel` (or `SummaryModel` / main model) or custom `Config.ApprovalJudge` to auto-approve low-risk tool calls (`data-approval-auto`) while pausing for human approval on high-risk actions (fail-closed on errors).
  - **`yolo`**: Bypasses `RequireConfirm()` approval gates while still enforcing `ReadOnlyMode` and still pausing for `ask_user` forms.
  - **`strict`**: Always requires explicit operator approval before running `RequireConfirm()` tools.
  - Enable `Config.AllowApprovalModeOverride` to let operators switch `Auto` / `YOLO` / `Strict` per request in the Web UI composer.
- **Proactive Workspace Loading & Attachments (`Config.Workspace`)**:
  - Layers `Workspace.FS` (embedded `embed.FS`) and `Workspace.Dir` plus inline `Workspace.AgentsMD`, scanning `.agents/skills`, `skills`, and custom `SkillsDirs`.
  - Automatically injects `AGENTS.md` and discovered `SKILL.md` bodies into the system prompt (`SkillPromptMode`: `"auto"` up to `MaxPromptSkillBytes` default 16KB, `"full"`, or `"summary"`), with `AutoReload` support and `load_skill` for large skills and `references/`.
  - **Workspace Attachment Uploads (`Workspace.Uploads`)**: Actor-isolated, symlink-safe uploads stored under `.agentkit/uploads/<actor>/<session>/` (`POST /api/uploads`, `GET /api/uploads/...`, `DELETE /api/uploads/...`, or programmatic `agent.SaveAttachment` / `RunInput.Attachments`). Automatically injects `[Workspace Attachments]` guidance in the system prompt, per-turn & session attachment paths in the submitted user turn, and vision image parts when `SupportsVision` is enabled.
- **Per-Turn System Time & Custom System Prompt Extension**:
  - **Per-Turn System Time Context**: Every HTTP `/api/chat` and programmatic `agent.Run`/`agent.Ask` turn injects `[System Time Context]` (local RFC3339 + weekday + zone and UTC, overridable via `Config.Now`) into the submitted user turn—keeping system prompts KV-cache-stable and persisted `SessionStore` messages clean.
  - **Composable System Prompts**: Extend the default prompt (preserving actor, `PageContext`, `AGENTS.md`, and skills) via `Config.ExtraSystemPrompt`, `Config.PromptExtenders`, `PromptSection`, `ComposePromptProviders`, runtime `agent.AppendSystemPrompt` / `agent.ExtendSystemPrompt` / `agent.SetPromptProvider`, and per-run `RunInput.ExtraSystemPrompt`.
- **Unified Model, Auth, & Database Config**:
  - `LLMConfig` & `LLMConfigFromEnv("AGENTKIT_LLM")`: `ContextWindow` (default `128000`), `AutoCompactThreshold` (default `0.85`), `SupportsVision`, `SupportsReasoning`, `SummaryModel`, `JudgeModel`, `JudgeTimeout` (default `15s`), plus hot-reload `agent.UpdateLLM(...)`.
  - Built-in Auth Resolvers: `StaticActorResolver`, `BearerTokenResolver`, `HeaderActorResolver`, `ChainActorResolvers`.
  - `DatabaseConfig`: One-stop **PostgreSQL** (`DialectPostgres`) and **SQLite** (`DialectSQLite`) persistence for sessions, messages (`seq`, `reasoning`, `tool_args`), checkpoints, and structured `audit_logs` (queried via `GET /api/logs`). Reuse host `*sql.DB` or open via `Driver` + `DSN` with idempotent schema auto-migration.
- **First-Class `/xxx` Slash Commands (`agent.RegisterCommands`)**:
  - Built-ins always available: `/help`, `/status`, `/new` (`/clear`), `/compact`, `/tools`, `/skills` (`/agents`), `/logs`, `/export`.
  - Custom SDK commands support `CommandKindAction` (instant Go execution, zero LLM cost), `CommandKindPrompt` (Go prompt builder -> LLM), and `CommandKindClient`, with role-based `Hidden` filtering and keyboard-navigable UI palette.
- **CSS Theme Overrides & Custom Welcome Pages**:
  - All UI colors/geometry live in `--ak-*` CSS variables (`UIConfig.Theme`, `UIConfig.CustomCSS` served at `./custom.css`, `UIConfig.CustomCSSURL`, and iframe `postMessage` `cssVars`/`customCSS`).
  - `WelcomeConfig` (`console`, `centered`, `compact` layouts, custom logo/SVG, categorized action cards, footer note) and dynamic `WelcomeProvider(ctx, actor, pageCtx)`.
- **Single-Binary Packaging**:
  - Embed `AGENTS.md` and `.agents/skills/*/SKILL.md` directly via `Config.Workspace.FS` (`embed.FS`) and static branding via `UIConfig.AssetsFS` (`/host-assets/*`).
  - Build headless API-only binaries without the ~1MB embedded frontend using `-tags agentkit_noui`.

## Quick Start (`net/http`)

```go
agent, err := agentkit.New(agentkit.Config{
	Name:                      "ops-copilot",
	ApprovalMode:              agentkit.ApprovalModeAuto,
	AllowApprovalModeOverride: true,
	Workspace: agentkit.WorkspaceConfig{
		Dir:             ".",
		SkillPromptMode: "auto",
	},
	Database: agentkit.DatabaseConfig{
		DB:          pgDB, // host-managed *sql.DB (PostgreSQL or SQLite)
		Dialect:     agentkit.DialectPostgres,
		TablePrefix: "agentkit_",
	},
	LLM:           agentkit.LLMConfigFromEnv("AGENTKIT_LLM"),
	Builtins:      agentkit.BuiltinsStandard("."),
	ActorResolver: agentkit.BearerTokenResolver(map[string]agentkit.Actor{"secret-tok": {ID: "user-1", Name: "Operator", Roles: []string{"sre"}}}),
	UI: agentkit.UIConfig{
		Title: "Ops Copilot",
		Theme: agentkit.ThemeConfig{AccentColor: "#0f766e"},
	},
})
if err != nil {
	log.Fatal(err)
}
defer agent.Close()

mux := http.NewServeMux()
agent.Mount(mux, "/_agent")
```

### One-Line Floating Copilot Drawer (`/embed.js`)

```html
<script src="/_agent/embed.js"></script>
<script>
  const copilot = AgentKit.mountDrawer({
    baseUrl: "/_agent",
    title: "Ops Copilot",
    token: sessionToken,
    context: { page: "overview" },
    onAction: (action, payload) => console.log("host action:", action, payload),
  });
</script>
```

### Mounting in Gin / Echo / Nginx

- **Gin**: `r.Any("/_agent/*path", gin.WrapH(http.StripPrefix("/_agent", agent.Handler())))` and `r.GET("/_agent", gin.WrapH(http.StripPrefix("/_agent", agent.Handler())))`
- **Echo**: `e.Any("/_agent/*", echo.WrapHandler(http.StripPrefix("/_agent", agent.Handler())))`
- **Nginx Reverse Proxy**: Disable buffering so SSE chunks stream immediately (`proxy_buffering off; proxy_cache off;`).

## `iframe` `postMessage` Bridge Protocol

When embedded inside a host page, the UI posts `{ type: "agentkit:ready" }` to `window.parent` (same-origin by default, or `?allowedOrigin=https://host.example`). Hosts can dynamically push auth, theme/CSS overrides, context, and layout updates:

```js
iframe.contentWindow.postMessage({
  type: "agentkit:init", // or "agentkit:auth" / "agentkit:theme" / "agentkit:context" / "agentkit:layout"
  token: "your-bearer-token",
  theme: "dark",
  cssVars: { "--ak-accent": "#0f766e" },
  customCSS: ".ak-header { border-bottom-width: 2px; }",
  context: { page: "overview", service: "payments" },
}, window.location.origin);
```

## Development, Showcase Demo & Testing

```bash
# Build embedded Enterprise Console UI
make build-ui

# Run full SDK test suite with race detector
make test

# Build headless binary without embedded frontend
make build-noui

# Run self-contained showcase demo (examples/demo has its own go.mod)
make dev

# Run live PostgreSQL SQLStore test (in examples/demo)
AGENTKIT_TEST_PG_DSN="postgres://user:pass@127.0.0.1:5432/dbname?sslmode=disable" \
  make test-demo

# Run live LLM + Data Stream + tool-calling integration test
AGENTKIT_TEST_BASE_URL="https://.../v1" \
AGENTKIT_TEST_API_KEY="sk-..." \
AGENTKIT_TEST_MODEL="model-name" \
  go test -v -race -run TestLiveLLMIntegration .
```
