# AgentKit 落地案例库

> 本目录收录 `agentkit` 在真实工程系统中的集成架构与实践复盘，供接入团队在场景选型、后端挂载、鉴权隔离、前端嵌入、工具取舍及生产调优时直接参考。

---

## 案例索引

| 编号 | 案例名称 | 宿主技术栈 | 前端嵌入方式 | Workspace 模型 | 鉴权与审批策略 | 文档链接 |
|---|---|---|---|---|---|---|
| `01` | GateX 平台运维智能体 | Go (Gin) + PostgreSQL + Redis + Vue 3 | `/embed.js` + `AgentKit.mountInline` | 共享运维 Workspace（内置 `embed.FS` + 可选外部 `Dir`）+ 按 `Actor.ID` 隔离会话/审批/上传 API | JWT + `platform_admin` 角色 Fail-Closed，`Auto` 默认可切换 `Strict`/`YOLO` | [gatex-ops-agent.md](./gatex-ops-agent.md) |

---

## 常见落地模式选型速查

### 1. Workspace 与隔离模型

| 模式 | 适用场景 | 目录与数据边界 | 落地要点 |
|---|---|---|---|
| **共享运维 / 团队 Workspace** | 面向受信任的平台管理员或同团队运维人员，围绕同一套基础设施排障 | 单 `agentkit.Agent` 实例共用同一份 `Workspace.Dir` / `Builtins.FS.RootDir` / `Builtins.Exec.WorkDir`；会话、HITL 检查点、`/api/uploads/*` 接口与限流按 `Actor.ID` 隔离 | 适合部署规范统一、共享现场 `AGENTS.md` 与只读排障手册的场景（详见 [GateX 案例](./gatex-ops-agent.md#5-多用户隔离边界与-workspace-模型)）；开启共享目录上的 `FS`/`Exec` 工具时，磁盘层不会隔离 `.agentkit/uploads/` 下的他用户子目录 |
| **每用户 / 每租户独立 Workspace** | 面向普通租户、多团队开发者各自操作私有文件或独立工作目录 | 需要每个用户或租户拥有彼此不可见的独立磁盘目录 | 需在工具层或实例层按 `Actor.ID` / `tenant` 动态解析子目录根路径（或独立容器沙箱），避免在共享根目录下开放通用 `FS`/`Exec` 工具 |

### 2. 工具集策略

| 策略 | 适用场景 | 优点 | 建议 |
|---|---|---|---|
| **通用基础套件（`BuiltinsStandard` 按需裁剪）** | 代码/配置排查、日志定位、运维诊断等开放式任务 | 工具定义稳定、上下文噪音低、零业务胶水代码维护成本 | 可通过关闭非必要模块（如在多副本场景关闭 `Builtins.Runtime`）保持工具集精简 |
| **业务专用工具（`NewTypedTool` / `NewMutationTool`）** | 强约束业务查询、固定工单流转、明确审批字段与结构化输出 | 参数校验严格、脱敏可控、可精准控制只读/确认边界 | 建议控制单实例工具总数，避免过多相似工具挤占模型上下文或引发选型歧义 |

### 3. 前端嵌入形态

| 嵌入方式 | 适用场景 | 典型接入手段 |
|---|---|---|
| **独立控制台页面（`AgentKit.mountInline`）** | 专门的“运维助手 / AI 工作台”一级菜单页面 | 页面容器挂载完整控制台（`layout: 'console'`、`sidebarOpen: true`），配合 `/api/health` 探活处理 `503` 未启用降级态 |
| **全局悬浮抽屉（`AgentKit.mountDrawer`）** | 业务列表/详情页随处唤起、结合当前页面上下文诊断 | 一行加载 `/embed.js`，在路由切换时调用 `setContext(...)` 推送当前页 `pageContext` |

---

## 新案例补充规范（模板纲要）

新增案例请在本目录下新建 `docs/cases/<case-name>.md`，并在上方索引表中登记。建议固定包含以下章节：

1. **场景定位与整体架构**：宿主背景、目标用户角色、架构拓扑图（Mermaid `flowchart`）。
2. **运行环境与配置体系**：技术栈与依赖、关键配置项与环境变量表、脱敏配置示例。
3. **后端集成方式**：包结构、路由挂载与 BodyLimit 绕过、Fail-Closed 认证与权限控制、工具集与 Prompt/Workspace 组合、数据库持久化。
4. **前端集成方式**：路由权限、`/embed.js` 挂载、状态机（含禁用降级态）、Token 续期与用户切换隔离。
5. **多用户隔离边界与 Workspace 模型**：明确“全局共享”与“按 `Actor.ID` 隔离”的边界及适用前提。
6. **落地实战经验与踩坑清单**：审批流调优、模型超时参数、认证细节、反代缓冲、多副本注意事项等。
7. **测试与验证策略**：宿主集成测试与 SDK 端到端测试覆盖范围。

### 脱敏与规范红线

- **严禁提交真实敏感信息**：文档与配置示例中不得包含真实密码、API Key、JWT Secret、内部真实 IP/域名或个人本地绝对路径；统一使用 `<your-api-key>`、`https://llm.example.com/v1`、`/etc/<app>/ops-workspace` 等占位符。
- **以实际代码为准**：引用 `agentkit` 配置项、环境变量、接口路径与行为时，须与当前代码实现保持一致。
