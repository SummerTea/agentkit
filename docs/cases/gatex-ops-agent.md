# 案例 01：GateX 平台运维智能体（`opsagent`）

> 本文完整记录 **GateX** 如何将 `agentkit` 嵌入 Go（Gin）后端与 Vue 3 管理控制台，构建面向平台管理员（`platform_admin`）的生产级运维智能体。

---

## 1. 场景定位与整体架构

### 宿主背景与服务边界

- **宿主系统**：GateX 是基于 **Go（Gin）+ PostgreSQL + Redis**（可选接入双 Elasticsearch 通道用于网关请求体与站点日志镜像）的单体大模型网关与多团队管理平台，前端为同仓构建内嵌发布的 **Vue 3 SPA**。
- **目标用户**：仅面向认证通过的**平台管理员（`platform_admin`）**开放，普通团队成员与普通管理员均无权访问。
- **核心目标**：为平台管理员提供安全受控的故障排查与运维辅助能力（配置、代码与日志检索读写、允许列表命令诊断与受审批保护的 Shell 执行、结构化人机交互追问）。

### 整体架构拓扑

```mermaid
flowchart LR
    UI["Vue 3 OpsAgentView.vue (/platform/ops-agent)"] -->|"1. GET /api/health"| Mount["Gin 根路由 /api/v1/gatex/ops-agent/* (绕过 64 KiB BodyLimit)"]
    UI -->|"2. 加载 /embed.js + AgentKit.mountInline"| Mount
    Mount --> Svc["opsagent.Service (单实例 agentkit.Agent / Disabled Stub)"]
    Svc --> Auth["Fail-Closed ActorResolver (JWT + TokenVersion + platform_admin)"]
    Svc --> PG["PostgreSQL 宿主 *sql.DB (gatex_ops_agent_* 表)"]
    Svc --> WS["两层 Workspace (内置 embed.FS + 可选外部 Dir)"]
    Svc --> Tools["14 个通用基础工具 (FS 11 + Exec 2 + ask_user 1)"]
    Svc --> LLM["OpenAI-compatible LLM (主模型 / Summary / Judge)"]
```

---

## 2. 运行环境与配置体系

### 运行环境与依赖栈

| 层级 | 组件 / 技术选型 | 集成方式说明 |
|---|---|---|
| **Go 后端 SDK** | `github.com/SummerTea/agentkit` | 直接在宿主 `backend/go.mod` 中引入，零 Eino 外部类型耦合 |
| **Web 框架** | `github.com/gin-gonic/gin` | 通过 `ag.HandlerAt(MountPrefix)` + `gin.WrapH` 挂载到根路由 |
| **持久化存储** | PostgreSQL（复用宿主 `*sql.DB`） | 使用 `agentkit.DialectPostgres`，不引入额外 SQL 驱动，启动幂等建表 |
| **前端控制台** | Vue 3 + TypeScript + Vue Router | 无需在宿主引入 React 构建链，运行时通过 `/embed.js` 挂载内嵌 UI |
| **模型通道** | OpenAI-compatible HTTP API | 支持独立配置 `SummaryModel`（自动压缩）与 `JudgeModel`（Auto 风险裁判） |

### 配置项与环境变量对照表

GateX 统一采用 Viper 读取 `config.yaml` 下的 `gatex.ops_agent.*` 配置段，并支持 `GATEX_OPS_AGENT_*` 环境变量覆盖（环境变量优先级高于 YAML）：

| `config.yaml` 键（`gatex.ops_agent.*`） | 环境变量（`GATEX_OPS_AGENT_*`） | 默认值 | 说明 |
|---|---|---|---|
| `enabled` | `GATEX_OPS_AGENT_ENABLED` | `false` | 默认关闭，未显式启用时服务返回安全的 `503` 降级桩 |
| `llm.base_url` | `GATEX_OPS_AGENT_LLM_BASE_URL` | — | 启用时必填，需为合法 `http` 或 `https` URL |
| `llm.api_key` | `GATEX_OPS_AGENT_LLM_API_KEY` | — | 启用时必填，配置校验与日志报错均自动脱敏 |
| `llm.model` | `GATEX_OPS_AGENT_LLM_MODEL` | — | 启用时必填 |
| `llm.supports_reasoning` | `GATEX_OPS_AGENT_LLM_SUPPORTS_REASONING` | `false` | 开启思考模式时自动为未指定的 Effort 补齐 `"low"` |
| `llm.reasoning_effort` | `GATEX_OPS_AGENT_LLM_REASONING_EFFORT` | 开启推理时默认 `"low"` | 主模型推理强度（`low` / `medium` / `high`） |
| `llm.supports_vision` | `GATEX_OPS_AGENT_LLM_SUPPORTS_VISION` | `false` | 是否支持向模型发送 `image_url` 多模态图像块 |
| `llm.supports_audio` | `GATEX_OPS_AGENT_LLM_SUPPORTS_AUDIO` | `false` | 是否支持向模型发送 `input_audio`（WAV/MP3）原生音频块 |
| `llm.max_context_images` | `GATEX_OPS_AGENT_LLM_MAX_CONTEXT_IMAGES` | `3`（SDK 默认） | 上下文滑窗内保留的原生内联图片上限 |
| `llm.max_inline_image_bytes` | `GATEX_OPS_AGENT_LLM_MAX_INLINE_IMAGE_BYTES` | `4 MiB`（SDK 默认） | 单张内联图片物化字节上限 |
| `llm.max_context_audio` | `GATEX_OPS_AGENT_LLM_MAX_CONTEXT_AUDIO` | `2`（SDK 默认） | 上下文滑窗内保留的原生内联音频上限 |
| `llm.max_inline_audio_bytes` | `GATEX_OPS_AGENT_LLM_MAX_INLINE_AUDIO_BYTES` | `8 MiB`（SDK 默认） | 单段内联音频物化字节上限 |
| `llm.context_window` | `GATEX_OPS_AGENT_LLM_CONTEXT_WINDOW` | `128000` | 上下文窗口大小，配合 `0.85` 自动压缩阈值生效 |
| `llm.http_timeout` | `GATEX_OPS_AGENT_LLM_HTTP_TIMEOUT` | `120s` | 支持 Go duration 字符串或整数秒 |
| `llm.summary_model` | `GATEX_OPS_AGENT_LLM_SUMMARY_MODEL` | 复用主模型 | 上下文摘要压缩专用模型 |
| `llm.summary_reasoning_effort` | `GATEX_OPS_AGENT_LLM_SUMMARY_REASONING_EFFORT` | 开启推理时默认 `"low"` | 摘要模型推理强度 |
| `llm.judge_model` | `GATEX_OPS_AGENT_LLM_JUDGE_MODEL` | 复用主模型 | `ApprovalModeAuto` 旁路风险评估模型 |
| `llm.judge_reasoning_effort` | `GATEX_OPS_AGENT_LLM_JUDGE_REASONING_EFFORT` | 开启推理时默认 `"low"` | 裁判模型推理强度 |
| `workspace_dir` | `GATEX_OPS_AGENT_WORKSPACE_DIR` | 空（回退进程 `os.Getwd()`） | 可选外部运维工作区目录，叠加现场 `AGENTS.md` 与作为文件/命令根目录 |
| `uploads.enabled` | `GATEX_OPS_AGENT_UPLOADS_ENABLED` | `false` | 是否显式开启沙箱附件上传（`/api/uploads`），默认安全关闭 |
| `uploads.dir` | `GATEX_OPS_AGENT_UPLOADS_DIR` | `.agentkit/uploads` | 工作区内相对上传目录 |
| `uploads.max_file_bytes` | `GATEX_OPS_AGENT_UPLOADS_MAX_FILE_BYTES` | `20 MiB`（SDK 默认） | 单文件上传大小上限 |
| `uploads.max_files_per_request` | `GATEX_OPS_AGENT_UPLOADS_MAX_FILES_PER_REQUEST` | `10`（SDK 默认） | 单次请求最大上传文件数 |
| `uploads.allowed_extensions` | `GATEX_OPS_AGENT_UPLOADS_ALLOWED_EXTENSIONS` | 空（沿用 SDK 默认策略） | 允许上传的扩展名白名单（YAML 数组或逗号分隔环境变量） |
| `table_prefix` | `GATEX_OPS_AGENT_TABLE_PREFIX` | `gatex_ops_agent_` | 仅允许 ASCII 字母、数字与下划线，与宿主业务表物理隔离 |
| `approval_mode` | `GATEX_OPS_AGENT_APPROVAL_MODE` | `auto` | 默认审批模式：`auto` / `yolo` / `strict` |
| `allow_approval_mode_override` | `GATEX_OPS_AGENT_ALLOW_APPROVAL_MODE_OVERRIDE` | `true` | 是否允许平台管理员在前端输入框按请求切换审批模式 |
| `max_steps` | `GATEX_OPS_AGENT_MAX_STEPS` | `16` | 单轮运行最大工具/模型步数 |
| `tool_timeout` | `GATEX_OPS_AGENT_TOOL_TIMEOUT` | `30s` | 单个工具调用超时 |
| `rate_limit_per_minute` | `GATEX_OPS_AGENT_RATE_LIMIT_PER_MINUTE` | `30` | 单管理员每分钟会话请求上限 |
| `max_concurrent_runs_per_actor` | `GATEX_OPS_AGENT_MAX_CONCURRENT_RUNS_PER_ACTOR` | `4` | 单管理员同时在途运行上限 |

### 脱敏配置示例

```yaml
# config.yaml（仅示例占位，生产凭据建议通过环境变量注入）
gatex:
  ops_agent:
    enabled: true
    workspace_dir: /etc/gatex/ops-workspace
    table_prefix: gatex_ops_agent_
    approval_mode: auto
    allow_approval_mode_override: true
    llm:
      base_url: https://llm.example.com/v1
      api_key: "<your-api-key>"
      model: "<your-model-name>"
      supports_reasoning: true
      reasoning_effort: low
      context_window: 128000
      http_timeout: 120s
```

```bash
export GATEX_OPS_AGENT_ENABLED=true
export GATEX_OPS_AGENT_LLM_BASE_URL="https://llm.example.com/v1"
export GATEX_OPS_AGENT_LLM_API_KEY="<your-api-key>"
export GATEX_OPS_AGENT_LLM_MODEL="<your-model-name>"
export GATEX_OPS_AGENT_WORKSPACE_DIR="/etc/gatex/ops-workspace"
```

---

## 3. 后端集成方式（Go + Gin）

### 3.1 包组织与宿主接线

GateX 将运维智能体封装在独立子包 `backend/internal/gatex/opsagent/` 中，不污染核心网关逻辑：

- `config.go`：配置结构、默认值、Viper 加载、`GATEX_OPS_AGENT_*` 环境变量覆盖与脱敏校验。
- `auth.go`：面向平台管理员的 Fail-Closed `ActorResolver`。
- `service.go`：构建 `*agentkit.Agent` 或禁用桩（Disabled Stub）、注入内置套件、Workspace 与动态拓扑 Prompt。
- `workspace/AGENTS.md`：随二进制 `//go:embed` 的 GateX 架构、核心包路径、表拓扑与脱敏规范指南。
- `opsagent_test.go`：配置优先级、鉴权拦截、禁用降级、内置工具、HITL 中断恢复与真实 JWT 测试。

在宿主装配层（`wire.go` 与 `module.go`）：
1. `wire.go` 调用 `opsagent.LoadConfig(viper.GetViper())` 注入 `Module` Options；
2. `Module.initOpsAgent` 初始化 `opsagent.Service`；若初始化报错，会先用 `logredact.RedactText` 脱敏错误日志，并回退为安全的 Disabled Stub，**不阻断主网关启动**；
3. `Module.RegisterRoutes(r)` 挂载路由，并在 `Module.Stop(ctx)` 优雅停机时调用 `m.opsAgent.Close()` 释放后台资源。

### 3.2 优雅降级（Disabled Stub）与路由挂载（绕过 BodyLimit）

GateX 的普通业务接口组（`httpapi`）启用了 64 KiB `BodyLimit` 保护，而智能体存在长对话上下文（`/api/chat`）与文件附件上传（`/api/uploads`），因此将 `opsagent` 直接挂载到根 `gin.IRouter` 上：

```go
const MountPrefix = "/api/v1/gatex/ops-agent"
const ReasonDisabled = "GATEX_OPS_AGENT_DISABLED"

// 初始化阶段：cfg.Enabled == false 时返回禁用桩
if !cfg.Enabled {
    return NewDisabled(ReasonDisabled, "运维智能体尚未启用..."), nil
}

// 启用阶段：由 AgentKit 剥离挂载前缀
handler: ag.HandlerAt(MountPrefix)

// RegisterRoutes 直接挂载到根 gin.IRouter，避开 httpapi 64 KiB BodyLimit
func (s *Service) RegisterRoutes(r gin.IRouter) {
    if s.enabled && s.handler != nil {
        wrap := gin.WrapH(s.handler)
        r.Any(MountPrefix, wrap)
        r.Any(MountPrefix+"/*filepath", wrap)
        return
    }
    disabledHandler := func(c *gin.Context) {
        c.Header("Cache-Control", "no-store")
        c.JSON(http.StatusServiceUnavailable, gin.H{
            "status":  "disabled",
            "enabled": false,
            "reason":  s.disabledReason,
            "message": s.disabledMessage,
        })
    }
    r.Any(MountPrefix, disabledHandler)
    r.Any(MountPrefix+"/*filepath", disabledHandler)
}
```

### 3.3 Fail-Closed 多层身份鉴权与安全策略

`NewActorResolver` 对每个请求执行四重校验，任意一环缺失或异常即拒绝（`401` 或 `403`）：

```go
func NewActorResolver(deps AuthDeps) agentkit.ActorResolver {
    return func(ctx context.Context, r *http.Request) (agentkit.Actor, error) {
        token, ok := bearerToken(r.Header.Get("Authorization"))
        // 1. 拒绝缺失 Token、人类控制台 gxs_ 会话 Token 或超长 Token
        if !ok || strings.HasPrefix(token, session.TokenPrefix) || len(token) > 4096 {
            return agentkit.Actor{}, agentkit.ErrUnauthenticated
        }
        // 2. 校验 JWT 签名与 TokenVersion（防止修改密码/注销后旧 Token 继续使用）
        claims, err := deps.Tokens.ValidateToken(token)
        // ... 加载用户并校验 user.IsActive() && claims.TokenVersion == user.TokenVersion
        // 3. 校验上游 RoleAdmin + 真实平台管理员身份 + 激活的 GateX Scope
        if user.Role != service.RoleAdmin {
            return agentkit.Actor{}, agentkit.ErrForbidden
        }
        genuine, err := deps.Platform.IsPlatformAdminRow(ctx, user)
        if !genuine {
            return agentkit.Actor{}, agentkit.ErrForbidden
        }
        // ... 校验 detail != nil && active

        return agentkit.Actor{
            ID:    fmt.Sprintf("gatex:user:%d", user.ID),
            Name:  actorDisplayName(detail, user),
            Roles: []string{"admin", "platform_admin"},
            Meta: map[string]string{
                "email":          user.Email,
                "native_user_id": strconv.FormatInt(user.ID, 10),
                "gatex_user_id":  strconv.FormatInt(detail.GatexUserID, 10),
                "team_code":      detail.Team.Code,
            },
        }, nil
    }
}
```

同时在 `agentkit.Config` 中叠加四项防线：
- `RequireAuthForConfig: true`：未认证请求连 `/api/config` 也被拦截，防止暴露工具与工作区元信息；
- `ToolFilter`：要求 `actor` 必须具备 `platform_admin` 角色；
- `ApprovalModeOverridePolicy`：仅允许 `platform_admin` 且服务端开关打开时切换审批模式；
- `Redactor: agentkit.DefaultRedactor()`：对审计参数、工具输出和错误日志自动脱敏。

### 3.4 工具集收口策略：14 个通用基础工具

GateX 在实践演进中去掉了碎片化的业务定制 `gatex_*` 工具与场景 Skill，收口为标准通用能力，确保模型选型清晰、无额外维护包袱：

```go
workDir := strings.TrimSpace(cfg.WorkspaceDir)
if workDir == "" {
    if wd, err := os.Getwd(); err == nil && strings.TrimSpace(wd) != "" {
        workDir = wd
    } else {
        workDir = "."
    }
}
builtins := agentkit.BuiltinsStandard(workDir)
builtins.Runtime = false // 关闭 5 个进程内 Go 运行时诊断工具
```

最终向前端和模型稳定暴露 **14 个通用基础工具 / 0 个 Skill / 8 个内置指令**：
- **文件检索与读写（11 个）**：`read_file`、`list_dir`、`find_files`、`grep_search`、`stat_file`、`tail_file`、`read_image`、`write_file`、`edit_file`、`move_file`、`delete_file`
- **命令与 Shell（2 个）**：`run_cmd`、`run_shell`
- **交互追问（1 个）**：`ask_user`
- **AgentKit 内置指令（8 个）**：`/help`、`/status`、`/new`、`/compact`、`/tools`、`/skills`、`/logs`、`/export`

> **为何关闭 `Builtins.Runtime`？** `runtime_stats` / `runtime_goroutines` 等 5 个工具只反映当前接入请求的单个 Go 进程内存状态，在多副本下容易误导排查，且在以配置/日志/外部依赖排障为主的场景下会白白增加 5 个 tool schema 的上下文 token 消耗，因此按需关闭。

### 3.5 两层叠加 Workspace + 动态拓扑 Prompt + DB 持久化

1. **内置 + 现场两层 Workspace**：
   ```go
   //go:embed workspace
   var embeddedWorkspace embed.FS
   workspaceFS, _ := fs.Sub(embeddedWorkspace, "workspace")

   Workspace: agentkit.WorkspaceConfig{
       FS:              workspaceFS,           // 内置 GateX 通用架构、表结构与脱敏指南
       Dir:             cfg.WorkspaceDir,      // 可选：现场挂载 /etc/gatex/ops-workspace/AGENTS.md
       AutoReload:      cfg.WorkspaceDir != "",
       SkillPromptMode: "auto",
       Uploads: agentkit.WorkspaceUploadConfig{
           Enabled:            agentkit.Bool(cfg.Uploads.Enabled), // 默认 false，需显式开启
           Dir:                cfg.Uploads.Dir,
           MaxFileBytes:       cfg.Uploads.MaxFileBytes,
           MaxFilesPerRequest: cfg.Uploads.MaxFilesPerRequest,
           AllowedExtensions:  cfg.Uploads.AllowedExtensions,
       },
   }
   ```
   仓库内置的 `AGENTS.md` 严禁写入真实密码与内网地址；上线现场如需补充集群节点、日志路径或只读排障账号说明，只需配置 `GATEX_OPS_AGENT_WORKSPACE_DIR` 即可与内置层自动叠加。
2. **动态脱敏拓扑扩展（`PromptExtenders`）**：每次构建提示词时注入当前操作者（`actor.ID` / `Name` / `Roles`）、`ServerMode`、`RunMode`、`Timezone`、PG/Redis 目标（显式省略密码）、`ops.enabled`、ES Request Body Log 开关与审批模式。
3. **宿主数据库连接复用**：
   ```go
   Database: agentkit.DatabaseConfig{
       DB:          deps.DB,
       Dialect:     agentkit.DialectPostgres,
       TablePrefix: cfg.TablePrefix, // 默认 gatex_ops_agent_
   }
   ```

---

## 4. 前端集成方式（Vue 3 + `embed.js`）

### 4.1 路由权限与 Context Path 适配

- 在 Vue Router 与左侧导航栏中，`/platform/ops-agent` 仅对平台管理员角色（`PLATFORM_ROLES`）可见。
- 接口基址通过宿主 `getAPIBaseURL()` 动态拼接（`${getAPIBaseURL()}/gatex/ops-agent`），既兼容直连 `/api/v1/gatex/ops-agent`，也兼容部署在子路径（例如 `/gatex/api/v1/gatex/ops-agent`）时的反向代理转发。

### 4.2 四态状态机与 `embed.js` 挂载（`OpsAgentView.vue`）

页面组件按 `loading -> disabled | error | ready` 状态机运行：

1. 先请求 `GET ${opsAgentBase}/api/health`：
   - 若返回 `HTTP 503`，读取响应 `message` 进入 `disabled` 降级页，并展示开启运维智能体所需的环境变量配置示例与“重试”按钮；
   - 若返回 `HTTP 200`，动态注入 `<script src="${opsAgentBase}/embed.js">`（使用模块级 `scriptLoadPromises` 去重缓存，避免重复挂载脚本）。
2. 加载完成后调用 `window.AgentKit.mountInline(...)` 将完整控制台嵌入页面容器：

```ts
widget = ak.mountInline(containerRef.value, {
  baseUrl: opsAgentBase,
  token: storage.getAuthToken() ?? '',
  layout: 'console',
  sidebarOpen: true,
  theme: 'light',
  height: '100%',
  context: {
    platform: 'GateX',
    route: '/platform/ops-agent',
    role: 'platform_admin',
    team: session.member?.team?.code ?? ''
  },
  onUnauthorized: () => { void handleUnauthorized() },
  onForbidden: handleForbidden,
  onAction: handleHostAction
})
```

### 4.3 鉴权续期、跨标签同步与账号切换防护

为了避免短效 JWT 过期（GateX 推荐 `<= 15m`）或切换账号导致请求失败/串会话，`OpsAgentView.vue` 实现了完整闭环：
- **Token 自动续期（带并发锁）**：触发 `onUnauthorized` 时合并并发刷新请求，优先通过 `refreshAuthTokens` 刷新 Access Token，失败则回退 `session.recoverUpstreamSession()`，拿到新 Token 后立即调用 `widget.setToken(freshToken)`；若仍失败则展示重新认证提示。
- **跨标签同步**：监听 `window` 的 `storage` 事件，Token 变更时同步 `widget.setToken(...)`。
- **账号切换重置**：`watch(() => session.member?.native_user_id ?? null)` 检测到当前操作用户变化时，依次调用 `widget.resetSession?.()`、`widget.setToken(...)`、`widget.setContext?.(...)`，防止旧会话视图残留。
- **安全导航桥接**：`onAction` 接收 `navigate:<path>` 或 `host:navigate` 动作时，仅放行站内相对路径（以 `/` 开头且非 `//`），防止开放重定向。
- **卸载清理**：`onBeforeUnmount` 移除事件监听并调用 `widget.destroy()`。

---

## 5. 多用户隔离边界与 Workspace 模型

在 GateX 场景下，服务端**并不是每个用户一个独立的物理 Workspace**，而是“**全局共享运维 Workspace + 按 `Actor.ID` 严格隔离会话与数据**”：

| 维度 | 共享还是隔离 | GateX 中的实际实现机制 |
|---|---|---|
| **Agent 实例与系统指令** | 全局共享 | 进程内仅初始化一个 `opsagent.Service` / `*agentkit.Agent`，共用同一份嵌入式 + 外部 `AGENTS.md` |
| **工具磁盘根目录（FS / Exec）** | 全局共享 | `Builtins.FS.RootDir` 与 `Builtins.Exec.WorkDir` 在启动时固定为同一个 `workDir` |
| **会话与历史消息** | 按 `Actor.ID` 隔离 | 以 `gatex:user:<native_user_id>` 为主键，`/api/sessions*` 严格校验 `sess.ActorID == actor.ID` |
| **HITL 审批检查点** | 按 `Actor.ID` 隔离 | `POST /api/chat/resume` 校验 `meta.ActorID == actor.ID`，禁止替他人审批 |
| **上传附件 HTTP API** | 按 `Actor.ID` + 会话隔离 | 需显式配置 `uploads.enabled=true`（默认关闭返回 `501`），落盘于 `.agentkit/uploads/<actorDir>/<sessionDir>/...`，`/api/uploads/*` 读写删均校验归属 |
| **并发与限流配额** | 按 `Actor.ID` 隔离 | 每位管理员独立计算 `MaxConcurrentRunsPerActor`（默认 4）与 `RateLimitPerMinute`（默认 30） |
| **审计日志视图（`/api/logs`）** | 默认按 `Actor.ID`，支持全局 | 默认返回本人审计；因 `Actor.Roles` 含 `"admin"`，携带 `?scope=all` 时可查询全员运维审计 |

> **安全边界提示**：在共享 `workDir` 上启用 `Builtins.FS` 或 `Builtins.Exec` 时，`Builtins.FS` 与只读 `run_cmd` 均已强制校验 `UploadDir` 的按 `Actor.ID` 隔离（阻止跨操作者通过文件路径或符号链接读取 `.agentkit/uploads/` 下他人附件）；但经过审批放行的 `run_shell` 仍运行于共享 `workDir` 进程沙箱内。这在 **GateX 仅限受信任的平台管理员共同运维同一套集群** 时符合预期；若未来开放给普通租户或跨团队隔离使用，仍需按租户隔离工作目录或使用独立沙箱容器。

---

## 6. 落地实战经验与踩坑清单

1. **Auto 模式下只读命令免除旁路裁判，消除误弹窗与延迟**
   - 早期启用 `BuiltinsStandard` 时，`run_cmd` 因带有 `RequireConfirm` 标记，导致模型并发执行 `pwd`、`uname -a`、`date`、`git status` 等纯只读命令时也要逐个触发侧车 LLM 裁判，既拖慢响应又易因并发超时触发“伪人工审批弹窗”。
   - 解决方式：`agentkit` 通过 `ArgConfirmExemptSpec`（`ExemptAutoApproval`）对严格通过 `validateReadOnlyCmdArgs` 的安全只读 `run_cmd` 在 `Auto` 模式下免除裁判直接放行，`Strict` 模式仍保持人工审批；同时将默认裁判超时 `DefaultJudgeTimeout` 设为 `30s`。
2. **开启深度推理模型时务必收敛 `ReasoningEffort`**
   - GateX 实测发现，当 `SupportsReasoning: true` 但未设置 `ReasoningEffort` 时，模型携带多 KB 的 `AGENTS.md` 或经历多轮工具返回后推理耗时极长，容易触发上游网关超时并返回 `502`。
   - 解决方式：在 `opsagent/config.go` 中约定当 `SupportsReasoning == true` 时，默认将主模型、`SummaryModel`、`JudgeModel` 的 `ReasoningEffort` 均设为 `"low"`（支持配置覆盖）。
3. **JWT `TokenVersion` 校验必须与签发口径一致**
   - GateX 上游 `UserRepository.GetByID` 直接读库时未归一化 `TokenVersion`，而 JWT 签发端基于邮箱与密码哈希指纹计算版本；若直接把 `UserRepository` 传给 `opsagent`，会导致所有真 Token 被判过期（`401`）。
   - 解决方式：在 `module.go` 中通过 `service.NewUserService(d.Users, nil, nil, nil)` 包装后再注入 `AuthDeps.Users`，并用 `TestActorResolverWithRealJWTAndUserServiceNormalization` 回归锁定。
4. **注意反向代理缓冲与单节点作用域**
   - 前端 SSE 流依赖即时下发，Nginx / Ingress 需针对 `/api/v1/gatex/ops-agent/api/chat` 与 `/api/chat/resume` 关闭缓冲（`proxy_buffering off;`）。
   - 会话、检查点与审计均持久化在 PostgreSQL 中，天然支持多实例共享；但 `FS`/`Exec` 与上传目录默认作用于接管该请求的节点本地文件系统，多副本部署时如需共享文件须挂载共享卷或仅配置只读运行手册目录。

---

## 7. 测试与验证策略

GateX 与 AgentKit 形成了“宿主边界单测 + SDK 全栈场景回归”的双层验证体系：

- **GateX 宿主单测（`backend/internal/gatex/opsagent/opsagent_test.go`）**：
  - `TestLoadConfigEnvOverridesAndValidation`：验证 YAML 默认值、环境变量覆盖（含 `llm.supports_audio`、媒体滑窗/字节上限、`uploads.*`）、`SupportsReasoning` 自动补全 `"low"` 以及非法 URL/表前缀/模式/负数上限校验且报错不泄漏 `APIKey`。
  - `TestActorResolverAndHTTPAuthorization`：在宿主 `SecurityHeaders` 中间件下验证响应头覆盖为 `X-Frame-Options: SAMEORIGIN` 与包含 `frame-ancestors 'self'` / `media-src 'self' blob:` 的 CSP；未认证与 `gxs_` / 过期版本返回 `401`，非平台管理员/无激活 Scope 返回 `403`；合规管理员返回 14 个通用工具、0 个 Skill、8 个内置指令且默认 `uploads.enabled=false`（`/api/uploads` 返回 `501`）。
  - `TestBuiltinsFSAndHITLResume`：验证 `/api/commands/help|status`、`read_file` 在 `strict` 模式下直通执行、`write_file` 在 `strict` 模式下拦截并生成 `pendingInterrupt`、`POST /api/chat/resume` 批准后落盘，以及恢复流发出 `start.messageId` 后立即重新生成（stale `409` / 匹配 `200`）。
  - `TestServerManagedHistoryAndRegenerateContract`：验证严格服务端管理历史（拒绝客户端伪造多轮 `messages` 返回 `400`、跨轮自动拼接历史、`regenerate-message` 精确匹配最新 `messageId` 返回 `200` 且陈旧 `messageId` 返回 `409`）。
  - `TestUploadsMultimodalAndActorIsolation`：验证纯 Bearer JWT 上传 PNG + WAV、`image_url` + `input_audio` 原生多模态透传、`attachments` 持久化、跨管理员 `GET/DELETE /api/uploads/*` 返回 `403` 以及 `Builtins.FS` `UploadDir` 隔离拦截跨管理员读取。
  - `TestInterruptedTurnPersistenceAndSessionSerialization`：验证客户端流式中途取消落库 `[已停止生成]` 与 `run.error`（`status=canceled`）审计，以及并发同会话非取消操作命中 `409` / 跨操作者返回 `403`。
  - `TestContextPathPrefixStripping`：验证 `/gatex/api/v1/gatex/ops-agent/*` 上下文路径前缀剥离与 CSP/鉴权行为。
  - `TestDisabledServiceAnswers503`：验证未启用时所有挂载子路径一致返回 `503` 与 `GATEX_OPS_AGENT_DISABLED`。
  - `TestActorResolverWithRealJWTAndUserServiceNormalization`：验证真实 `AuthService` 签发 JWT、普通用户 `403` 与改密后旧 JWT 自动失效 `401`。
- **真库与嵌入式浏览器联调**：
  - 真实 PostgreSQL（`v0.1.0` 无 `attachments_json` 建表 -> 启动 `opsagent` 自动迁移并兼容旧会话、多模态附件读写、HITL 检查点清理与中断审计落库）。
  - 真实无头 Chrome + GateX `SecurityHeaders` + `/gatex` 上下文路径 + 纯 Bearer JWT 内嵌 iframe E2E（覆盖 CSP/无 Cookie 挂载、PNG/WAV 上传与重载后 `blob:` 渲染播放、流式中断落库、重生成 `messageId` 与 `409`、HITL 恢复后免刷新重试以及宿主桥 `resetSession`/`setToken` 切号隔离）。
- **AgentKit SDK 全栈 UX 回归（`agentkit_test.go` `TestProductUXAllNineScenarios`）**：
  - 确定性覆盖并发只读 `run_cmd` 零裁判直通、FS 搜索与读取、Strict 审批批准与拒绝、`run_shell` 危险黑名单拦截、`ask_user` 交互表单、`/` 指令与上下文压缩、大文件上传与唯一审计落库、流式中途取消落库与上游 HTTP 502 文案脱敏格式化等 9 类完整产品链路。
