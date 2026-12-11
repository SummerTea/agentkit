# AgentKit SDK 集成指南

> 本文档面向将 `agentkit` 嵌入现有 Go Web 服务或后台任务系统的工程团队，涵盖架构概览、快速接入、认证安全、Prompt 扩展、系统时间注入、Workspace 与附件上传、工具开发、HITL 审批流、持久化存储、前端嵌入定制以及 HTTP API 契约。
>
> 如需参考完整生产宿主集成实践与隔离边界选型，请查阅案例库 [docs/cases/README.md](./cases/README.md)（含 [GateX 平台运维智能体](./cases/gatex-ops-agent.md)）。

---

## 目录

1. [概述与架构](#1-概述与架构)
2. [快速接入（5 分钟跑通）](#2-快速接入5-分钟跑通)
3. [身份认证、安全护栏与审计](#3-身份认证安全护栏与审计)
4. [LLM 通道与上下文管理](#4-llm-通道与上下文管理)
5. [自定义 System Prompt 扩展与系统时间上下文](#5-自定义-system-prompt-扩展与系统时间上下文)
6. [Workspace 规范、Skills 与附件上传](#6-workspace-规范skills-与附件上传)
7. [工具体系（内置套件 + 自定义工具）](#7-工具体系内置套件--自定义工具)
8. [HITL 人工审批与交互式表单](#8-hitl-人工审批与交互式表单)
9. [斜杠指令（`/xxx` Slash Commands）](#9-斜杠指令xxx-slash-commands)
10. [持久化存储（PostgreSQL / SQLite / Memory）](#10-持久化存储postgresql--sqlite--memory)
11. [前端嵌入、主题定制与跨窗口桥接](#11-前端嵌入主题定制与跨窗口桥接)
12. [Go 进程内编程式调用（Headless / Cron / Worker）](#12-go-进程内编程式调用headless--cron--worker)
13. [HTTP API 速查表](#13-http-api-速查表)
14. [生产上线检查清单与常见问题](#14-生产上线检查清单与常见问题)

---

## 1. 概述与架构

`agentkit` 是一个与业务域解耦的可嵌入 Go Web Agent SDK，基于 CloudWeGo Eino（`adk.ChatModelAgent`）、Vercel AI SDK UI Message Stream v1（`x-vercel-ai-ui-message-stream: v1`）以及内置打包的 React 控制台 SPA（通过 `//go:embed all:ui/dist` 单二进制发布）。

核心设计原则：
- **零外部框架耦合**：公开根包 `package agentkit` 仅导入 Go 标准库与 `agentkit/internal/*`，不向宿主暴露 Eino 内部类型。
- **多实例进程内隔离**：单个 Go 进程内可创建多个独立的 `*agentkit.Agent` 实例，各自拥有独立的 `LLMConfig`、工具集、权限策略、Workspace、存储前缀与挂载路由（例如 `/_agent` 与 `/_branded`）。
- **默认 Fail-Closed 安全模型**：未配置 `ActorResolver` 时所有 API 请求拒绝并返回 `401`；未配置 `CheckpointStore` 时需确认工具在非 `yolo` 模式下直接阻断而不静默放行。

```mermaid
flowchart LR
    Host["宿主服务 / Web 页面"] -->|"Mount / HandlerAt / embed.js"| HTTP["internal/server (net/http.Handler)"]
    Host -->|"Agent.Run / Agent.Ask"| AgentCore["package agentkit (Agent 核心)"]
    HTTP --> Auth["ActorResolver + 配额/限流"]
    HTTP --> Uploads["UploadStore (.agentkit/uploads)"]
    HTTP --> Stream["internal/datastream (SSE v1)"]
    AgentCore --> Prompt["PromptProvider + Workspace + Extenders"]
    AgentCore --> Tools["内置套件 / 自定义 Tool / SlashCommand"]
    AgentCore --> Store["SessionStore / CheckpointStore / AuditStore"]
    AgentCore --> Engine["internal/engine (Eino ADK + HITL + Vision)"]
    Engine --> LLM["OpenAI-compatible LLM / SummaryModel / JudgeModel"]
```

---

## 2. 快速接入（5 分钟跑通）

### 2.1 最小完整 `net/http` 示例

> 当前仓库 `go.mod` 模块名为 `module github.com/SummerTea/agentkit`（`examples/demo/go.mod` 已通过 `replace github.com/SummerTea/agentkit => ../..` 指向本地仓库）。

```go
package main

import (
	"log"
	"net/http"
	"os"

	"github.com/SummerTea/agentkit"
)

func main() {
	agent, err := agentkit.New(agentkit.Config{
		Name:                      "ops-copilot",
		Description:               "Operations and diagnostics assistant",
		ApprovalMode:              agentkit.ApprovalModeAuto,
		AllowApprovalModeOverride: true,

		// 1. 从环境变量加载 LLM 配置（前缀默认 "AGENTKIT_LLM"）
		LLM: agentkit.LLMConfigFromEnv("AGENTKIT_LLM"),

		// 2. 配置工作区（加载 AGENTS.md / Skills，并启用沙箱附件上传）
		Workspace: agentkit.WorkspaceConfig{
			Dir:             ".",
			SkillPromptMode: "auto",
		},

		// 3. 一键启用标准内置工具套件（FS + Exec + Runtime + ask_user）
		Builtins: agentkit.BuiltinsStandard("."),

		// 4. 必须配置 ActorResolver，否则 API 默认 fail-closed 返回 401
		ActorResolver: agentkit.BearerTokenResolver(map[string]agentkit.Actor{
			os.Getenv("AGENT_TOKEN"): {
				ID:    "operator-1",
				Name:  "Ops Engineer",
				Roles: []string{"sre"},
			},
		}),

		// 5. 可选：追加自定义系统提示词
		ExtraSystemPrompt: "所有运维结论必须附带具体工具查询到的指标依据。",
	})
	if err != nil {
		log.Fatalf("init agent: %v", err)
	}
	defer agent.Close()

	mux := http.NewServeMux()
	// 自动注册 "/_agent"（301 跳转至 "/_agent/"）与 "/_agent/" 子路由
	agent.Mount(mux, "/_agent")

	log.Println("listening on :8080 (UI at http://127.0.0.1:8080/_agent/)")
	log.Fatal(http.ListenAndServe(":8080", mux))
}
```

### 2.2 环境变量速配（`LLMConfigFromEnv`）

调用 `agentkit.LLMConfigFromEnv(prefix)`（空字符串默认 `"AGENTKIT_LLM"`）会读取以下环境变量：

| 环境变量（默认前缀） | 对应字段 | 说明 |
|---|---|---|
| `AGENTKIT_LLM_BASE_URL` | `LLMConfig.BaseURL` | OpenAI 兼容接口地址，如 `https://api.openai.com/v1` |
| `AGENTKIT_LLM_API_KEY` | `LLMConfig.APIKey` | 模型通道密钥 |
| `AGENTKIT_LLM_MODEL` | `LLMConfig.Model` | 主模型名称，如 `gpt-4o-mini` |
| `AGENTKIT_LLM_CONTEXT_WINDOW` | `LLMConfig.ContextWindow` | 上下文窗口大小（默认 `128000`） |
| `AGENTKIT_LLM_VISION` | `LLMConfig.SupportsVision` | `"true"` 或 `"1"` 开启多模态图片输入 |
| `AGENTKIT_LLM_REASONING` | `LLMConfig.SupportsReasoning` | `"true"` 或 `"1"` 开启推理流标识 |
| `AGENTKIT_LLM_REASONING_EFFORT` | `LLMConfig.ReasoningEffort` | `"low"` / `"medium"` / `"high"` |

### 2.3 路由挂载与反向代理配置

#### `net/http`
```go
// 方式一：直接注册到 http.ServeMux
agent.Mount(mux, "/_agent")

// 方式二：获取已自动 StripPrefix 的 http.Handler 挂载到自定义路由器
handler := agent.HandlerAt("/_agent")
```

#### Gin / Echo
```go
// Gin
r.Any("/_agent/*path", gin.WrapH(agent.HandlerAt("/_agent")))
r.GET("/_agent", gin.WrapH(agent.HandlerAt("/_agent")))

// Echo
e.Any("/_agent/*", echo.WrapHandler(agent.HandlerAt("/_agent")))
e.GET("/_agent", echo.WrapHandler(agent.HandlerAt("/_agent")))
```

#### Nginx 反向代理关键配置
流式 SSE 响应必须关闭代理缓冲，同时根据 `Workspace.Uploads.MaxFileBytes` 放宽请求体大小：
```nginx
location /_agent/ {
    proxy_pass http://127.0.0.1:8080/_agent/;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_cache off;
    chunked_transfer_encoding on;
    client_max_body_size 50m;
}
```

### 2.4 Headless 无前端构建（`agentkit_noui`）

如果只需要纯后端 HTTP API 或进程内 `Agent.Run` / `Agent.Ask`，不希望打入约 1 MB 的嵌入前端静态资源，可加编译标签：
```bash
go build -tags agentkit_noui ./...
```
也可同时在配置中设置 `UI: agentkit.UIConfig{DisableUI: true}` 显式关闭 UI 路由（`/api/*` 仍正常工作）。

---

## 3. 身份认证、安全护栏与审计

### 3.1 `ActorResolver` 认证解析器

所有 HTTP API（除 `/api/health`、`/api/config` 基础展示、静态 UI 资源和 `/custom.css` `/embed.js` `/host-assets/` 外）均强制经过 `Config.ActorResolver` 校验。返回 `error` 或 `Actor.ID` 为空会直接拒绝并返回 `401 Unauthorized`。

SDK 提供 4 个内置解析器：

1. **`BearerTokenResolver(tokens map[string]Actor)`**：使用恒定时间比对（`subtle.ConstantTimeCompare`）校验 `Authorization: Bearer <token>`。
2. **`HeaderActorResolver(idHeader, nameHeader, rolesHeader string)`**：信任上游认证网关透传的请求头（例如 `X-Forwarded-User`、`X-Forwarded-Name`、`X-Forwarded-Roles`，roles 按逗号分隔）。
3. **`StaticActorResolver(actor Actor)`**：固定单租户身份（仅适用于已处于内网/VPN/网关鉴权保护后的运维台；`actor.ID` 为空同样 fail-closed）。
4. **`ChainActorResolvers(resolvers ...ActorResolver)`**：按顺序依次尝试，返回第一个成功且 `ID` 非空的 `Actor`。

典型生产组合（同时支持宿主 Cookie 登录态与 API/iframe Bearer Token）：
```go
cookieResolver := func(_ context.Context, r *http.Request) (agentkit.Actor, error) {
	c, err := r.Cookie("host_session")
	if err != nil {
		return agentkit.Actor{}, agentkit.ErrUnauthenticated
	}
	user, err := verifySessionCookie(c.Value)
	if err != nil {
		return agentkit.Actor{}, agentkit.ErrUnauthenticated
	}
	return agentkit.Actor{ID: user.ID, Name: user.Name, Roles: user.Roles}, nil
}

resolver := agentkit.ChainActorResolvers(
	agentkit.BearerTokenResolver(apiTokens),
	cookieResolver,
)
```

### 3.2 安全护栏、限流与默认边界参数

| 配置字段 / 常量 | 默认值 | 说明 |
|---|---|---|
| `Config.MaxSteps` / `DefaultMaxSteps` | `16` | 单轮推理最大工具迭代步数 |
| `Config.ToolTimeout` / `DefaultToolTimeout` | `30s` | 单次工具调用超时上限 |
| `Config.MaxToolOutputBytes` / `DefaultMaxToolOutputBytes` | `64 KiB` | 工具输出截断阈值（UTF-8 安全截断） |
| `LLMConfig.HTTPTimeout` / `DefaultLLMTimeout` | `120s` | LLM HTTP 请求超时 |
| `LLMConfig.JudgeTimeout` / `DefaultJudgeTimeout` | `15s` | `auto` 审批模式旁路评估超时 |
| `LLMConfig.ContextWindow` / `DefaultMaxContextTokens` | `128000` | 上下文窗口大小 |
| `LLMConfig.AutoCompactThreshold` / `DefaultAutoCompactThreshold` | `0.85` | 自动压缩触发比例（85%） |
| `Config.CheckpointTTL` / `DefaultCheckpointTTL` | `24h` | 过期 HITL Checkpoint 自动清理周期（`<0` 关闭） |
| `Config.MaxConcurrentRunsPerActor` / `DefaultMaxConcurrentRunsPerActor` | `4` | 单操作者并发对话上限（`<0` 关闭） |
| `Config.RateLimitPerMinute` / `DefaultRateLimitPerMinute` | `30` | 单操作者每分钟请求速率上限（`<0` 关闭） |
| `Config.ReadOnlyMode` | `false` | 为 `true` 时拦截所有 `ReadOnly() == false` 的工具 |

### 3.3 敏感信息脱敏（`Redactor`）与审计日志（`AuditHook` / `AuditStore`）

- **`Redactor`**：`Config.Redactor` 为 `nil` 时自动启用 `DefaultRedactor()`（脱敏 Bearer Token、`sk-/pk-/rk-/ghp_...` 密钥、JWT 以及 JSON/kv 中的 `password`/`secret`/`api_key`/`token` 字段），作用于工具入参/出参持久化与进入 LLM 的工具输出。可使用 `ChainRedactors` 叠加自定义正则或函数 `RedactorFunc`。
- **审计事件**：`run.start`、`run.finish`、`run.error`、`run.interrupted`、`run.quota`、`tool.call`、`command.exec`、`approval.auto`、`approval.judge`、`approval.resume`、`session.compact`、`session.auto_compact`、`workspace.upload`、`workspace.upload.delete` 等已鉴权事件会同步写入 `AuditStore`（配置 `Database` 或默认 `MemoryStore` 时自动装配）并回调 `Config.AuditHook`。为避免未鉴权扫描对数据库造成 1:1 写放大，`ActorResolver` 返回 `401`/`403` 时默认**不写入** `AuditStore`，请在宿主网关或 HTTP 中间件的 access log 中记录。
- **日志查询权限**：`GET /api/logs` 默认仅返回当前操作者自己的记录；传入 `?scope=all` 时要求 `Actor.Roles` 包含 `admin`、`sre`、`ops`、`operator` 或 `auditor`（大小写不敏感），否则返回 `403`。

---

## 4. LLM 通道与上下文管理

`LLMConfig` 支持与宿主系统完全独立的模型配置与多模型分工：

```go
LLM: agentkit.LLMConfig{
	BaseURL:              "https://api.openai.com/v1",
	APIKey:               os.Getenv("OPENAI_API_KEY"),
	Model:                "gpt-4o",
	ContextWindow:        128000,
	AutoCompactThreshold: 0.85,
	SupportsVision:       true,
	SupportsReasoning:    true,
	ReasoningEffort:      "medium", // "low" | "medium" | "high"
	Headers:              map[string]string{"X-Tenant": "ops"},
	// 可选：低成本摘要小模型（用于自动/手动上下文压缩）
	SummaryModel: &agentkit.LLMConfig{Model: "gpt-4o-mini"},
	// 可选：低延迟安全裁判模型（用于 ApprovalModeAuto）
	JudgeModel:   &agentkit.LLMConfig{Model: "gpt-4o-mini"},
	JudgeTimeout: 15 * time.Second,
}
```

- **运行时热切换模型**：`agent.UpdateLLM(nextLLMConfig)` 可在不重启服务或重建 `http.Handler` 的前提下原子替换底层引擎（若未显式填写 `ContextWindow`/`AutoCompactThreshold` 会继承旧配置）。
- **自定义 Token 统计**：`Config.TokenCounter` 默认使用中英文启发式估算 `EstimateTokens`（ASCII ~4 chars/token、多字节/中文 ~1.5 runes/token）；可替换为 `tiktoken-go` 等实现 `TokenCounter`。
- **上下文压缩**：当 `POST /api/chat` 输入消息数 `> 4` 且估算 Token 占比达到 `AutoCompactThreshold` 时，自动调用 `SummaryModel`（或主模型）压缩早期轮次并向前端推送 `data-compacted` 事件；也可通过界面或 `POST /api/sessions/{id}/compact` 手动触发。
- **独立 `HTTPClient` 与长流超时**：默认 `HTTPTimeout`（`120s`）作用于 `http.Client.Timeout`（覆盖整条 SSE 生命周期），且未提供 `HTTPClient` 时会复用 `http.DefaultTransport`（`MaxIdleConnsPerHost=2`）。生产高并发或长推理场景建议注入独立 `HTTPClient`（`SummaryModel` 与 `JudgeModel` 未单独指定时会自动继承）：

```go
tr := http.DefaultTransport.(*http.Transport).Clone()
tr.MaxIdleConnsPerHost = 32
tr.ResponseHeaderTimeout = 60 * time.Second

LLM: agentkit.LLMConfig{
	// ...
	HTTPClient: &http.Client{Transport: tr}, // 不设整体 Timeout，长流取消交由请求 ctx 控制
}
```

- **宿主 `http.Server.WriteTimeout`**：SSE 写入器会在建流时调用 `http.ResponseController.SetWriteDeadline(time.Time{})`，无需为了兼容 Agent 流式响应而移除宿主全局 `WriteTimeout`。

---

## 5. 自定义 System Prompt 扩展与系统时间上下文

### 5.1 System Prompt 组装顺序

每次构建系统提示词时，`Agent` 按以下确定性顺序组装各段落（空内容自动跳过，段落之间以 `\n\n` 连接）：

1. **基础提示词**：`Config.PromptProvider`（未设置时默认 `DefaultPromptProvider(Config.SystemPrompt)`，自动包含 `[Authenticated Actor]` 和 `[Current Host Page Context]`）。
2. **Workspace 指令与技能**：`Workspace.PromptSupplement()`（`AGENTS.md` + 发现的 `SKILL.md`）。
3. **Workspace 附件指引**：启用附件上传时自动注入 `[Workspace Attachments]`，声明附件所在相对目录及当前可用的文件/图片检查工具（如 `read_file`、`tail_file`、`grep_search`、`stat_file`、`read_image`、`list_dir`）。
4. **静态扩展段落**：`Config.ExtraSystemPrompt` 与运行期 `agent.AppendSystemPrompt(...)`。
5. **动态扩展提供器**：`Config.PromptExtenders` 与运行期 `agent.ExtendSystemPrompt(...)` 按注册顺序逐个求值。
6. **单次调用指令**：编程式调用时传入的 `RunInput.ExtraSystemPrompt`（仅对当次 `Run` 生效）。

### 5.2 扩展 System Prompt 的四种方式

如果希望**保留**默认的 `Actor`、`PageContext`、`AGENTS.md`、`Skills` 和 `[Workspace Attachments]` 注入，请使用扩展 API，而不要用纯静态字符串覆盖 `PromptProvider`：

```go
agent, err := agentkit.New(agentkit.Config{
	SystemPrompt: "你是 GateX 平台智能运维助手。",

	// 方式 1：启动期追加静态扩展段
	ExtraSystemPrompt: "回答线上故障时，务必按【现象 -> 根因 -> 止血建议】三段输出。",

	// 方式 2：启动期追加静态/动态扩展器列表
	PromptExtenders: []agentkit.PromptProvider{
		agentkit.PromptSection("安全规范", "严禁在回复中输出明文密码或私钥。"),
		agentkit.PromptFunc(func(ctx context.Context, actor agentkit.Actor, pageCtx agentkit.PageContext) (string, error) {
			cluster, _ := pageCtx["cluster"].(string)
			if cluster == "" {
				return "", nil
			}
			return fmt.Sprintf("[集群上下文]\n当前操作者 %s 正在查看集群 %s。", actor.ID, cluster), nil
		}),
	},
	// ...
})

// 方式 3：运行时动态追加（线程安全，对后续 HTTP 与 Run 调用生效）
agent.AppendSystemPrompt("发布窗口限制：每周五 18:00 后禁止非紧急变更。")
agent.ExtendSystemPrompt(agentkit.PromptSection("灰度策略", "默认先放量 5% 观察 10 分钟。"))

// 如需组合多个基础 PromptProvider 替换底座（同时保留 Workspace 与 Extenders）：
agent.SetPromptProvider(agentkit.ComposePromptProviders(
	agentkit.DefaultPromptProvider("定制底座提示词"),
	agentkit.PromptSection("业务术语表", "GW=API Gateway；PAY=Payment Core"),
))
```

### 5.3 每轮系统时间上下文（`[System Time Context]`）

为避免将当前秒级时间写入 `SystemPrompt` 导致模型 Prefix/KV Cache 每秒失效，同时避免污染持久化的对话记录与侧边栏标题，`agentkit` 在**每一轮提交给模型时**：
- 向发往模型的最后一条 `user` 消息副本尾部瞬时注入 `[System Time Context]`（包含本地 RFC3339 时间、星期、时区及 UTC 时间）：
  ```text
  [System Time Context]
  - Current local time: 2026-12-08T15:24:31+08:00 (Tuesday, CST)
  - Current UTC time: 2026-12-08T07:24:31Z
  ```
- **适用范围**：HTTP `POST /api/chat` 与编程式 `Agent.Run` / `Agent.Ask` 均自动生效。
- **持久化隔离**：写入 `SessionStore` 的原始消息与会话 `Title` 均**不包含**该时间块。
- **自定义时钟 / 固定业务时区**：通过 `Config.Now` 注入（测试可注入假时钟，多地域业务可强制返回指定时区）：
  ```go
  Now: func() time.Time {
  	loc := time.FixedZone("Asia/Shanghai", 8*3600)
  	return time.Now().In(loc)
  },
  ```

---

## 6. Workspace 规范、Skills 与附件上传

### 6.1 `AGENTS.md` 与渐进式 Skills 加载

`Config.Workspace` 支持将二进制内嵌 `embed.FS` 与宿主机磁盘目录分层叠加（同名 Skill 磁盘覆盖内嵌，`AGENTS.md` 按 `FS` → `Dir` → inline `AgentsMD` 合并）：

```go
//go:embed all:workspace_assets
var embeddedWS embed.FS

subWS, _ := fs.Sub(embeddedWS, "workspace_assets")
Workspace: agentkit.WorkspaceConfig{
	FS:                  subWS,
	Dir:                 "/srv/ops-workspace",
	AgentsMD:            "补充规范：所有变更前先检查集群健康。",
	SkillsDirs:          []string{"custom_skills"}, // 默认已扫描 .agents/skills 与 skills
	SkillPromptMode:     "auto",                  // "auto" | "full" | "summary"
	MaxPromptSkillBytes: 16 * 1024,               // auto/full 模式最大内联字节数
	AutoReload:          true,                    // 每次构建提示词前自动重扫磁盘
}
```

- `SkillPromptMode`:
  - `"auto"`（默认）：在 `MaxPromptSkillBytes` 预算内直接内联完整 `SKILL.md` 正文，超出预算的技能退化为摘要列表并引导模型按需调用内置 `load_skill` 工具。
  - `"summary"`：仅注入技能名称与描述索引，强制按需调用 `load_skill` 读取正文及 `references/` 参考文档。
  - `"full"`：优先内联正文（仍受 `MaxPromptSkillBytes` 总预算保护）。
- 也可在外部变更文件后显式调用 `agent.ReloadWorkspace()`。

### 6.2 Workspace 附件上传配置与运行机制

Workspace 附件上传能力**默认关闭**（`Enabled == nil` 等同于关闭）；需同时配置 `Workspace.Dir`（或 `Builtins.FS.RootDir`）并显式设置 `Enabled: agentkit.Bool(true)` 才会启用：

```go
Workspace: agentkit.WorkspaceConfig{
	Dir: "/srv/ops-workspace",
	Uploads: agentkit.WorkspaceUploadConfig{
		Enabled:            agentkit.Bool(true),        // 默认关闭，需显式开启
		Dir:                ".agentkit/uploads",        // 相对工作区根目录的路径（默认 ".agentkit/uploads"）
		MaxFileBytes:       20 * 1024 * 1024,           // 单文件上限（默认 20 MiB）
		MaxFilesPerRequest: 10,                         // 单次请求最多文件数（默认 10）
		AllowedExtensions:  []string{".log", ".txt", ".json", ".yaml", ".csv", ".png", ".jpg"},
	},
}
```

#### 安全隔离与存储路径
- **延迟建目录**：初始化 `NewUploadStore` 时不会在磁盘创建 `.agentkit/uploads`，首次实际上传时按需创建。
- **操作者与会话隔离**：文件落盘路径为 `<UploadDir>/<actorSlug-sha256前8位>/<sessionId>/<YYYYMMDD-HHMMSS>-<6位hex>-<安全文件名>`；不同 `Actor.ID` 间严格隔离，跨操作者访问/引用返回 `403`。
- **路径与符号链接防逃逸**：拒绝绝对路径、`..` 穿越及路径中任意层级的符号链接。
- **安全下载响应头**：`GET /api/uploads/...` 强制携带 `X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`；仅受限光栅图（PNG / JPEG / GIF / WebP）以 `inline` 展示，HTML / SVG / 脚本 / 文本等一律强制 `Content-Disposition: attachment` 下载。
- **会话删除联动清理**：调用 `DELETE /api/sessions/{id}` 时自动删除该操作者在此会话下上传的工作区附件目录。
- **FS 工具隔离**：内置 `Builtins.FS` 默认忽略 `.agentkit` 目录，并按当前运行上下文的 `Actor.ID` 拒绝跨操作者访问上传目录（包括符号链接间接指向）。
- **磁盘配额、TTL 与 `tmpfs` 说明**：SDK 不内置常驻清理协程或全局磁盘配额。`POST /api/uploads` 超过 `4 MiB` 的 multipart 缓冲会溢写至 `os.TempDir()`（在 Kubernetes 的 `tmpfs` 下会占用容器内存/临时存储）。开启上传时建议挂独立持久卷与 `TMPDIR`，在网关层限制上传并发/速率，并由宿主机定时任务清理历史/未绑定会话（`general/`）文件。

#### 模型上下文感知与视觉联动
1. **System Prompt 感知**：自动注入 `[Workspace Attachments]` 指引，明确提示工具需传入工作区相对路径。
2. **当轮与历史轮次感知**：每次 `POST /api/chat`（或 `Agent.Run`）都会在当轮 user 消息副本中注入：
   - `[Uploaded Attachments (This Turn)]`：列出本轮随请求提交的附件原名、工作区相对路径、MIME 类型及大小；
   - `[Workspace Attachments (Earlier in Session)]`：列出同会话早期上传（已去重、最多保留最近 20 个）的附件路径，确保多轮追问无需重复上传即可继续让 `read_file` / `grep_search` / `read_image` 读取。
3. **内联 `data:` 自动落盘与 Vision 支持**：
   - 若客户端以 `data:...;base64,...` 形式在消息 `parts` 中提交图片/文件且开启了工作区上传，服务端会在流式执行前自动将其落盘到当前会话上传目录。
   - 若 `LLMConfig.SupportsVision == true`，当轮及最近上传的光栅图片（最多 3 张、每张 ≤ 4 MiB）会自动转码为视觉模型可识别的多模态图片输入；若 `SupportsVision == false`，则仅注入文本路径上下文并提示模型调用 `read_image`（如已注册）。

---

## 7. 工具体系（内置套件 + 自定义工具）

### 7.1 内置工具套件（`Config.Builtins`）

可使用预设函数快速配置，或按需精细组合：
- `agentkit.BuiltinsReadOnly(workDir)`：只读文件系统（7 个）+ 只读命令白名单 `run_cmd` + 运行时诊断（5 个）+ `ask_user` 表单工具。
- `agentkit.BuiltinsStandard(workDir)`：在 `ReadOnly` 基础上开启文件写工具（需审批）、`run_cmd` 可写及受控 `run_shell`（需审批）。

各套件完整工具清单：

| 套件 | 配置字段 | 包含工具 | 审批/安全说明 |
|---|---|---|---|
| 文件系统与图像 | `Builtins.FS` (`*BuiltinFSConfig`) | 只读 7 个：`read_file`、`read_image`、`list_dir`、`find_files`、`grep_search`、`stat_file`、`tail_file`<br>可写 4 个（`AllowWrite: true`）：`write_file`、`edit_file`、`move_file`、`delete_file` | 严格限制在 `RootDir`（默认 `Workspace.Dir`）内并防御 symlink 逃逸；写工具默认 `RequireConfirm=true` |
| 命令与 Shell | `Builtins.Exec` (`*BuiltinExecConfig`) | `run_cmd`；当 `EnableShell: true` 时增加 `run_shell` | `run_cmd` 非 `AllowWrite` 模式仅放行只读白名单命令并拦截写操作子命令；自动清理密钥环境变量、Unix 进程组超时强杀 |
| 运行时诊断 | `Builtins.Runtime: true` | `runtime_stats`、`runtime_gc_stats`、`runtime_health`、`runtime_goroutines`、`system_info` | 全部只读，但 `ReadMemStats`/`ReadGCStats`/`goroutine` dump 会触发进程级 STW，数万协程高并发实例慎开 |
| HTTP 探测 | `Builtins.HTTP` (`*BuiltinHTTPConfig`) | `http_get`；配置 `AllowMethods`（如 `POST`/`PUT`/`PATCH`/`DELETE`）时增加 `http_request` | 必填 `AllowedHosts` 白名单；默认 `AllowPrivateIPs=false` 拦截环回/内网/元数据 IP 防 SSRF；`http_request` 默认 `RequireConfirm=true` |
| 人工交互表单 | `Builtins.HumanForm: true` | `ask_user` | 触发结构化表单中断等待前端提交 |

也可按需从独立子包按单个工具导入：`github.com/SummerTea/agentkit/tools/fs`、`github.com/SummerTea/agentkit/tools/exec`、`github.com/SummerTea/agentkit/tools/runtime`（`runtime.All()` 返回 5 个诊断工具）。

### 7.2 编写自定义业务工具

推荐使用泛型 `NewTypedTool[In]`（只读）或 `NewMutationTool[In]`（默认 `ReadOnly=false` 且 `RequireConfirm=true`），结构体支持 `json`、`desc`/`description`、`enum`、`required` 标签：

```go
type QueryOrderInput struct {
	OrderID string `json:"orderId" desc:"订单号"`
	Env     string `json:"env,omitempty" desc:"环境" enum:"staging,prod"`
}

queryOrderTool := agentkit.NewTypedTool("query_order",
	"查询订单状态与最近一次支付流水",
	func(ctx context.Context, in QueryOrderInput) (any, error) {
		actor, _ := agentkit.ActorFromContext(ctx)
		sessionID := agentkit.SessionIDFromContext(ctx)
		pageCtx := agentkit.PageContextFromContext(ctx)
		return map[string]any{
			"orderId":   in.OrderID,
			"operator":  actor.ID,
			"sessionId": sessionID,
			"tenant":    pageCtx["tenant"],
			"status":    "paid",
		}, nil
	},
)

type RestartInput struct {
	Service string `json:"service" desc:"目标微服务名"`
}

// 写操作工具：默认 ReadOnly=false、RequireConfirm=true
restartTool := agentkit.NewMutationTool("restart_service",
	"重启指定微服务实例",
	func(ctx context.Context, in RestartInput) (any, error) {
		return map[string]any{"restarted": in.Service}, nil
	},
)

// 支持链式修饰器按需调整属性：
// .Writable() / .ReadOnlyTool() / .WithConfirm() / .WithoutConfirm()
fastWriteTool := agentkit.NewTypedTool("append_note", "写入临时备注", handler).
	Writable().
	WithoutConfirm()

agent.RegisterTools(queryOrderTool, restartTool, fastWriteTool)
```

高级接口：
- **`NewFuncTool` + `ObjectSchema`**：手写 JSON Schema，完全控制 `args json.RawMessage` 解析。
- **`MultimodalTool`**：返回 `*ToolOutput{Text, Images}`，使工具结果同时向前端渲染缩略图与向 Vision 模型传图。
- **`FormTool`**：实现 `BuildForm(ctx, args) (FormSpec, error)`，在 `Execute` 中通过 `agentkit.FormSubmissionFromContext(ctx)` 读取人工填报的表单值与审批备注。

---

## 8. HITL 人工审批与交互式表单

### 8.1 三种审批模式（`Config.ApprovalMode`）

| 模式 | 常量 | 行为说明 |
|---|---|---|
| `auto`（默认） | `ApprovalModeAuto` | 调用 `Config.ApprovalJudge` 或 `LLM.JudgeModel`（缺省回退 `SummaryModel` / 主模型）进行旁路风险评估；低风险自动放行并下发 `data-approval-auto`，高风险或评估失败（fail-closed）暂停并转人工审批 |
| `yolo` | `ApprovalModeYolo` | 自动放行标记为 `RequireConfirm()` 的工具（仍强制校验 `ReadOnlyMode`，且 `ask_user` / `FormTool` 依然暂停等待人工表单输入） |
| `strict` | `ApprovalModeStrict` | 所有标记 `RequireConfirm()` 的工具一律暂停等待人工确认 |

- 开启 `Config.AllowApprovalModeOverride: true` 后，Web UI 输入栏将开放 `Auto / YOLO / Strict` 切换器，客户端可在每次聊天请求中通过 `approvalMode` 覆盖默认模式。
- 可通过 `Config.ApprovalJudge` 注入自定义业务规则（替代旁路 LLM 调用）：
  ```go
  ApprovalJudge: func(_ context.Context, in agentkit.ApprovalJudgeInput) (agentkit.ApprovalJudgeResult, error) {
  	if strings.Contains(in.Arguments, `"env":"prod"`) {
  		return agentkit.ApprovalJudgeResult{
  			RequireHuman: true,
  			RiskLevel:    "high",
  			Reason:       "涉及生产环境变更，需人工确认",
  		}, nil
  	}
  	return agentkit.ApprovalJudgeResult{RequireHuman: false, RiskLevel: "low", Reason: "非生产变更自动放行"}, nil
  },
  ```

### 8.2 中断恢复与 `ask_user` 表单

- 工具触发审批或 `ask_user` 时，`/api/chat` 流向前端发送 `data-interrupt` 事件并以 `finishReason: "interrupted"` 结束；断点状态持久化至 `CheckpointStore`，刷新页面后调用 `GET /api/sessions/{id}` 仍可从 `pendingInterrupt` 恢复展示审批卡片。
- `ask_user`（`FormField.Type`）支持 6 种表单控件：`text`、`textarea`、`number`、`boolean`、`select`、`multiselect`。
- 前端提交决策后调用 `POST /api/chat/resume`（携带 `sessionId`、`checkpointId`、`decisions`），后端严格校验 `Actor.ID` 归属权（跨操作者返回 `403`），恢复 Eino ADK 执行并在完成后自动删除对应 Checkpoint。

---

## 9. 斜杠指令（`/xxx` Slash Commands）

框架默认内置 8 个常用斜杠指令：

| 指令 | 别名 | 类型 | 说明 |
|---|---|---|---|
| `/help` | - | `action` | 汇总输出可用指令、工具与 Skills 清单 |
| `/status` | - | `action` | 展示实例名、模型能力、上下文窗口、存储引擎、运行时长等实时快照 |
| `/new` | `/clear` | `client` | 新建空白对话会话 |
| `/compact` | - | `client` | 手动压缩当前会话上下文 |
| `/tools` | - | `client` | 打开工具与能力面板 |
| `/skills` | `/agents` | `client` | 查看工作区 Skills 与 `AGENTS.md` |
| `/logs` | - | `client` | 打开审计日志面板 |
| `/export` | - | `client` | 导出当前对话为 Markdown 文件 |

### 注册自定义业务指令（`agent.RegisterCommands`）

```go
agent.RegisterCommands(
	// 1. Action 指令：Go 后端直连处理，零 LLM Token 消耗，毫秒返回 Markdown
	agentkit.SlashCommand{
		Name:        "cluster",
		Aliases:     []string{"cls"},
		Category:    "运维诊断",
		ArgsHint:    "[region]",
		Description: "实时查看集群健康摘要",
		Kind:        agentkit.CommandKindAction,
		Hidden: func(_ context.Context, actor agentkit.Actor) bool {
			return len(actor.Roles) == 0 // 支持按角色对特定用户隐藏
		},
		Handler: func(_ context.Context, req agentkit.CommandRequest) (agentkit.CommandResult, error) {
			return agentkit.CommandResult{
				Markdown: fmt.Sprintf("### 集群概况 (%s)\n- 状态：`healthy`", req.Args),
				Notice:   "集群数据已刷新",
			}, nil
		},
	},
	// 2. Prompt 指令：由 Go 组装标准化排查模板后再交给 LLM 执行
	agentkit.SlashCommand{
		Name:        "rca",
		Category:    "运维诊断",
		ArgsHint:    "<service>",
		Description: "发起服务根因排查",
		Kind:        agentkit.CommandKindPrompt,
		Handler: func(_ context.Context, req agentkit.CommandRequest) (agentkit.CommandResult, error) {
			return agentkit.CommandResult{
				Prompt: fmt.Sprintf("请调用工具排查服务 `%s` 的延迟与错误率，并给出止血建议。", req.Args),
			}, nil
		},
	},
	// 3. Client 反向宿主动作指令：触发宿主页面 postMessage 回调（agentkit:action）
	agentkit.SlashCommand{
		Name:        "open-grafana",
		Category:    "快捷跳转",
		Description: "通知宿主页面打开监控大盘",
		Kind:        agentkit.CommandKindAction,
		Handler: func(_ context.Context, _ agentkit.CommandRequest) (agentkit.CommandResult, error) {
			return agentkit.CommandResult{ClientAction: "host:open_grafana"}, nil
		},
	},
)
```

---

## 10. 持久化存储（PostgreSQL / SQLite / Memory）

- 未配置 `Database` 且未自定义 `SessionStore` / `CheckpointStore` / `AuditStore` 时，默认使用进程内并发安全的 `MemoryStore`（**无容量上限与 TTL，仅限本地开发、Demo 或单测使用**，生产环境请务必切换为持久化 Store）。
- 生产环境建议配置 `Config.Database`（仅支持 **PostgreSQL** 与 **SQLite**）。`agentkit` 根包零 SQL 驱动依赖，由宿主二进制负责 blank import 对应驱动（如 `_ "github.com/lib/pq"`、`_ "github.com/jackc/pgx/v5/stdlib"` 或 `_ "github.com/mattn/go-sqlite3"`）。

```go
// 方式一：复用宿主已有 *sql.DB 连接池（推荐）
Database: agentkit.DatabaseConfig{
	DB:          pgDB,
	Dialect:     agentkit.DialectPostgres, // 或 agentkit.DialectSQLite
	TablePrefix: "agentkit_ops_",          // 默认 "agentkit_"；多实例共享库时建议区分前缀
	AutoMigrate: agentkit.Bool(true),      // 启动时幂等建表，默认 true
}

// 方式二：由 agentkit 打开并管理连接池（Agent.Close() 时自动关闭）
Database: agentkit.DatabaseConfig{
	Driver:       "postgres",
	DSN:          os.Getenv("AGENTKIT_PG_DSN"),
	Dialect:      agentkit.DialectPostgres,
	TablePrefix:  "agentkit_",
	MaxOpenConns: 16,
	MaxIdleConns: 4,
}
```

自动创建的 4 张核心表（以默认前缀 `agentkit_` 为例）：
- `agentkit_sessions`：会话元数据（`id`、`actor_id`、`title`、`model`、`total_tokens` 等）。
- `agentkit_messages`：消息明细（`seq`、`role`、`content`、`reasoning`、`tool_call_id`、`tool_name`、`tool_args` 等）。
- `agentkit_checkpoints`：HITL 中断检查点及 `updated_at` 索引（支持 `PruneCheckpoints` 按 `CheckpointTTL` 自动裁剪）。
- `agentkit_audit_logs`：全链路审计日志（按 `created_at`、`actor_id`、`session_id` 建索引）。SDK 不自起归档协程，请由宿主定时任务或数据库分区表定期清理历史审计行。
- **连接池与超时**：若复用业务库，优先使用方式一传入独立管控连接池上限、空闲/存活时间（`SetMaxOpenConns`/`SetConnMaxLifetime`/`SetConnMaxIdleTime`）的 `*sql.DB`（SQLite 建议 `MaxOpenConns=1`）；方式二若将 `MaxOpenConns` 留空（`0`），`database/sql` 不会限制最大连接数。`SQLStore.ListSessions` 单次最多返回最近 `500` 条会话。

也可显式构造 `store, err := agentkit.NewSQLStore(db, agentkit.DialectPostgres, "agentkit_")` 单独注入到 `SessionStore` / `CheckpointStore` / `AuditStore`。

---

## 11. 前端嵌入、主题定制与跨窗口桥接

### 11.1 一行悬浮抽屉 / 内联挂件（`/embed.js`）

在任何现有业务前端页面直接引入 `/embed.js` 即可快速嵌入 Copilot 抽屉或内联容器：

```html
<script src="/_agent/embed.js"></script>
<script>
  const copilot = AgentKit.mountDrawer({
    baseUrl: "/_agent",
    title: "智能运维助手",
    buttonLabel: "Ops Copilot",
    position: "right", // "right" | "left"
    width: 460,
    token: sessionToken,
    theme: "light",
    context: { page: "service-detail", service: "payments" },
    onAction: (action, payload) => {
      // 响应服务端 ClientAction: "host:<name>" 发出的反向宿主动作
      console.log("host action:", action, payload);
    },
  });

  // 业务页面切换路由或更新上下文时动态同步：
  copilot.setContext({ page: "alerts", service: "gateway" });
  copilot.setToken(refreshedToken);
  copilot.setTheme("dark", { "--ak-accent": "#0f766e" });
</script>
```

也支持 `AgentKit.mountInline("#container", { ... })` 直接渲染到指定 DOM 元素，控制器支持 `setToken`、`setTheme`、`setContext`、`setLayout`、`destroy`（`mountDrawer` 额外提供 `open`、`close`、`toggle`、`isOpen`）。

### 11.2 `iframe` `postMessage` 桥接协议与跨域嵌入

当将页面以 `<iframe>` 嵌入其他系统时：
1. 默认同源限制：`Config.FrameAncestors` 默认为 `"'self'"`，同时下发 `X-Frame-Options: SAMEORIGIN`。如需跨域嵌入（例如 `https://console.example.com`），需显式配置：
   - 服务端：`Config.FrameAncestors: "https://console.example.com"`
   - `iframe` URL 查询参数：`"/_agent/?allowedOrigin=https%3A%2F%2Fconsole.example.com"`
2. **协议消息**：
   - 子页面就绪后向 `window.parent` 发送 `{ type: "agentkit:ready" }`。
   - 宿主可发送：
     - `agentkit:init`（一次性推送 `token`、`theme`、`cssVars`、`customCSS`、`context`、`layout`、`sidebarOpen`）
     - `agentkit:auth`（更新 `token`）
     - `agentkit:theme`（更新 `theme`、`cssVars`、`customCSS`）
     - `agentkit:context`（更新宿主 `context`，每次聊天将作为 `pageContext` 送达后端 `PromptProvider` 与工具）
     - `agentkit:layout`（切换 `layout`: `"console" | "centered" | "compact"` 及 `sidebarOpen`）
   - 反向宿主动作：子页面发送 `{ type: "agentkit:action", action, payload }`。

### 11.3 主题变量、自定义 CSS、欢迎页与宿主静态资源

UI 全部样式基于 `--ak-*` CSS 变量，支持三层换肤：
1. **`UIConfig.Theme`**：设置 `DefaultMode`（`"light" | "dark" | "system"`）、`AccentColor`、`SurfaceBg`、`SidebarBg`，以及 `Tokens`（覆盖 `:root`）与 `DarkTokens`（覆盖 `:root[data-theme="dark"]`）。常用变量：`--ak-bg`、`--ak-sidebar-bg`、`--ak-surface`、`--ak-accent`、`--ak-accent-hover`、`--ak-accent-soft`、`--ak-user-bg`、`--ak-border`、`--ak-radius-lg`。
2. **`UIConfig.CustomCSS` / `CustomCSSURL`**：服务端自动在 `./custom.css` 输出并在 `index.html` 中注入 `<link>`。
3. **`UIConfig.AssetsFS`**：将宿主静态文件（如 Logo SVG/PNG）通过 `embed.FS` 挂至 `/host-assets/*`。
4. **`WelcomePage` 与动态 `WelcomeProvider`**：支持 `"console"` / `"centered"` / `"compact"` 布局、自定义 `LogoURL`/`LogoSVG`、`Badge`、快捷卡片（绑定 `Prompt` 或 `Command`）以及随操作者与 `PageContext` 实时变化的 `WelcomeProvider(ctx, actor, pageCtx)`。

---

## 12. Go 进程内编程式调用（Headless / Cron / Worker）

无需走 HTTP 传输，可在定时任务、告警回调或 CLI 工具中直接复用同一套工具、Prompt、Workspace、Guardrails、SessionStore 和审计链路：

```go
// 1. 极简单轮问答（遇到 HITL 中断则返回错误）
answer, err := agent.Ask(ctx, agentkit.Actor{ID: "cron-bot", Name: "Cron"}, "检查当前 Go 运行时健康状态并总结")

// 2. 完整可控执行（支持多轮会话延续、附件、单次额外提示词、流式文本回调及 HITL 摘要）
att, err := agent.SaveAttachment(ctx, actor, "nightly-rca-1", "panic.log", bytes.NewReader(logBytes))
if err != nil {
	return err
}

out, err := agent.Run(ctx, agentkit.RunInput{
	SessionID:         "nightly-rca-1",
	Actor:             actor,
	Prompt:            "结合附带日志排查 panic 原因",
	PageContext:       agentkit.PageContext{"env": "prod"},
	ApprovalMode:      agentkit.ApprovalModeYolo,
	ExtraSystemPrompt: "输出 JSON 摘要与关键堆栈行号。",
	Attachments:       []agentkit.Attachment{att},
	OnTextDelta: func(delta string) {
		fmt.Print(delta)
	},
})
```
若 `out.Interrupted != nil`，说明命中审批或表单中断，可通过 `out.Interrupted.CheckpointID` 与 `out.Interrupted.Requests` 记录或转交人工处理。

---

## 13. HTTP API 速查表

所有路径均相对于 `Agent` 挂载前缀（例如挂载于 `/_agent` 时为 `/_agent/api/...`）：

| 方法与路径 | 鉴权 | 说明 |
|---|---|---|
| `GET /api/health` | 无需 | 健康探针，返回 `{"status":"ok"}` |
| `GET /api/config` | 可选（影响动态字段） | 返回 UI 配置、模型信息、工具/技能/指令列表、Workspace 元信息及 `uploads` 限额；支持 `?context=<JSON>` |
| `POST /api/chat` | 必须 | 流式对话（Vercel AI SDK UI Message Stream v1 SSE）；支持 `messages`、`pageContext`、`attachments`、`approvalMode` |
| `POST /api/chat/resume` | 必须 | 恢复 HITL 审批或 `ask_user` 表单中断（`sessionId`、`checkpointId`、`decisions`） |
| `POST /api/uploads` | 必须 | `multipart/form-data`（字段 `files` 或 `file`，可选 `sessionId`）上传附件到工作区 |
| `GET/HEAD /api/uploads/{relPath}` | 必须 | 安全读取归属附件（限同 `Actor.ID`；含 `nosniff` + `sandbox` CSP） |
| `DELETE /api/uploads/{relPath}` | 必须 | 删除归属附件 |
| `GET /api/sessions` | 必须 | 获取当前操作者的历史会话列表 |
| `GET /api/sessions/{id}` | 必须（同 Actor） | 获取会话消息、估算 `contextUsage`、`pendingInterrupt` 与工作区 `attachments` |
| `POST /api/sessions/{id}/compact` | 必须（同 Actor） | 手动触发会话上下文摘要压缩 |
| `DELETE /api/sessions/{id}` | 必须（同 Actor） | 删除会话并清理关联中断检查点及工作区会话附件 |
| `POST /api/commands/{name}` | 必须 | 执行 `/xxx` 指令，返回 `markdown` / `notice` / `prompt` / `clientAction` |
| `GET /api/logs` | 必须 | 查询审计日志（`sessionId`、`action`、`limit`、`offset`、`scope=self\|all`） |
| `GET /custom.css` | 无需 | 服务端生成的主题 Token 覆盖与 `CustomCSS` 样式表 |
| `GET /embed.js` | 无需 | 悬浮抽屉 / 内联容器嵌入脚本 |
| `GET /host-assets/{path}` | 无需 | 托管在 `UIConfig.AssetsFS` 中的宿主静态资源 |

---

## 14. 生产上线检查清单与常见问题

### 宿主隔离与集成边界

`agentkit` 保持零常驻后台协程设计，以下生产治理能力约定由宿主服务或网关承担：
- **流量防护**：内置限流（`MaxConcurrentRunsPerActor` / `RateLimitPerMinute`）仅按单操作者内存计数（适用于内部有限用户，不淘汰空闲 key）。面向高并发或高基数身份时，请在反代/网关层施加全局并发限制、上传速率限制、IP 防刷与 `401`/`403` access log；`Agent.Run` / `Agent.Ask` 为进程内 Go API，不经过 HTTP 配额与自动压缩，由调用方自行编排。
- **端口与依赖**：对核心高 SLA 业务进程，建议挂载到独立内网管理端口；不需要内嵌前端时使用 `-tags agentkit_noui` 构建（内嵌静态资源约 `1.1M`，服务端已对 gzip 结果做内存缓存）。模块当前传递引入约 322 个包（含 `cloudwego/eino` 与 `bytedance/sonic v1.15.5`，支持 Go 1.22–1.27，Go 1.28+ 回退纯 Go 实现）。
- **开发态与高开销开关**：生产环境保持 `Workspace.AutoReload: false`；`Builtins.Exec` 按最小命令白名单收敛（注意默认只读白名单含 `go`，在共享容器中 `go list`/`go vet` 可能带来编译或 CPU/内存尖峰）；高协程服务按需开启 `Builtins.Runtime`。
- **资源清理**：按需显式开启 `Workspace.Uploads` 并配置独立存储卷与定时清理任务；定期清理 `agentkit_audit_logs`。

### 上线前检查清单
- [ ] 已配置非空的 `ActorResolver`（验证未带凭据请求稳定返回 `401`，且 `GET /api/config` 不暴露工具与工作区元数据）。
- [ ] 已接入宿主托管的持久化 `*sql.DB`（未回退到 `MemoryStore`），并配置 `MaxOpenConns`、连接生命周期与 `agentkit_audit_logs` 清理策略。
- [ ] 已注入独立 `LLM.HTTPClient`（独立 `Transport`，按需用 `ResponseHeaderTimeout` 替代整段 `Timeout`）。
- [ ] 已在网关/中间件层挂载鉴权、全局并发/上传限流与 `401`/`403` 访问日志。
- [ ] 生产环境已保持 `Workspace.AutoReload: false`；`Workspace.Uploads` 仅在需要时显式设为 `Bool(true)` 并隔离 `TMPDIR`/磁盘卷。
- [ ] 已为多实例场景设置独立的 `Database.TablePrefix` 与挂载前缀。
- [ ] 已正确配置 `Config.ApprovalMode` 与 `CheckpointStore`（使用 `SQLStore` 确保进程重启后审批断点不丢失）。
- [ ] 启用了 `Builtins.FS` / `Builtins.Exec` / `Workspace.Uploads` 时，确认 `Workspace.Dir` 指向受控沙箱目录且配置了合理的 `AllowedExtensions` 与 `MaxFileBytes`。
- [ ] 启用了 `Builtins.HTTP` 时，严格收敛 `AllowedHosts` 并保持 `AllowPrivateIPs: false`。
- [ ] 反向代理（Nginx / Ingress）已针对 `/api/chat` 与 `/api/chat/resume` 关闭缓冲，且 `client_max_body_size` 大于等于上传限额。
- [ ] 若前端需要长期运行于 `iframe` 中，已准确设置 `FrameAncestors` 与 `?allowedOrigin=...`。

### 常见问题排查
1. **前端请求全部报 `401 Unauthorized`**：检查 `Config.ActorResolver` 是否为 `nil`；若通过 `embed.js` 或 `iframe` 嵌入，确保 `token` 与 `allowedOrigin` 已通过 `postMessage` 正确送达。
2. **模型回复“找不到上传文件”或用错了路径**：检查是否同时配置了 `Workspace.Dir`（或 `Builtins.FS.RootDir`）并启用了 `Builtins.FS`（或注册了自定义读文件工具），确保工具的 `RootDir` 与 `Workspace.Dir` 一致。
3. **非 Vision 模型收到图片报错**：确认 `LLMConfig.SupportsVision` 设为 `false`，框架会自动降级为工作区相对路径文本提示而不向模型发送 `image_url` 多模态块。
4. **工具在 `auto` 模式下直接失败 `CONFIRMATION_REQUIRED`**：检查是否未配置 `CheckpointStore`（或旁路 `JudgeModel` 调用超时/失败且未设置自定义 `ApprovalJudge`）。
5. **自定义 `ui/src` 后页面未生效**：修改前端源码后必须在 `ui/` 目录执行 `pnpm build` 更新 `ui/dist/` 再重新编译 Go 二进制。
