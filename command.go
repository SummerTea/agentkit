package agentkit

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// CommandKind defines how a /xxx slash command is handled.
type CommandKind string

const (
	// CommandKindPrompt runs an optional prompt builder in Go and submits the resulting prompt to the LLM.
	CommandKindPrompt CommandKind = "prompt"
	// CommandKindAction executes a Go handler directly and returns Markdown/notice without calling the LLM.
	CommandKindAction CommandKind = "action"
	// CommandKindClient triggers a built-in client UI action (e.g. "new_chat", "compact").
	CommandKindClient CommandKind = "client"
)

// CommandRequest describes an invoked /xxx slash command.
type CommandRequest struct {
	Command     string
	Args        string
	SessionID   string
	Actor       Actor
	PageContext PageContext
}

// CommandResult is returned by POST /api/commands/{name}.
type CommandResult struct {
	Markdown     string `json:"markdown,omitempty"`
	Notice       string `json:"notice,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
	ClientAction string `json:"clientAction,omitempty"`
}

// SlashCommand registers a /xxx command in both backend execution and the UI command palette.
type SlashCommand struct {
	Name        string
	Aliases     []string
	Category    string
	ArgsHint    string
	Description string
	Kind        CommandKind
	Hidden      func(ctx context.Context, actor Actor) bool
	Handler     func(ctx context.Context, req CommandRequest) (CommandResult, error)
}

func normalizeCommandName(name string) string {
	n := strings.TrimSpace(strings.ToLower(name))
	return strings.TrimPrefix(n, "/")
}

var agentProcessStart = time.Now().UTC()

func defaultSlashCommands(a *Agent) []SlashCommand {
	return []SlashCommand{
		{
			Name:        "help",
			Category:    "基础指令",
			Description: "查看可用指令、已绑定工具与 Skills 概览",
			Kind:        CommandKindAction,
			Handler: func(ctx context.Context, req CommandRequest) (CommandResult, error) {
				cmds := a.listVisibleCommands(ctx, req.Actor)
				tools := a.snapshotToolsForActor(ctx, req.Actor)
				skills := a.snapshotSkills()

				var sb strings.Builder
				sb.WriteString("### 可用指令与能力清单\n\n")
				sb.WriteString("| 指令 | 分组 | 说明 |\n|---|---|---|\n")
				for _, c := range cmds {
					label := "`/" + c.Name
					if c.ArgsHint != "" {
						label += " " + c.ArgsHint
					}
					label += "`"
					if len(c.Aliases) > 0 {
						label += " ("
						for i, al := range c.Aliases {
							if i > 0 {
								label += ", "
							}
							label += "`/" + al + "`"
						}
						label += ")"
					}
					cat := c.Category
					if cat == "" {
						cat = "指令"
					}
					sb.WriteString(fmt.Sprintf("| %s | %s | %s |\n", label, cat, c.Description))
				}
				if len(skills) > 0 {
					sb.WriteString("\n**工作区 Skills**：")
					for i, sk := range skills {
						if i > 0 {
							sb.WriteString(" · ")
						}
						sb.WriteString("`/" + sk.Name + "`")
					}
					sb.WriteByte('\n')
				}
				sb.WriteString(fmt.Sprintf("\n当前已绑定 **%d** 个工具、**%d** 个技能。输入 `/` 可随时唤起命令面板。", len(tools), len(skills)))
				return CommandResult{Markdown: sb.String()}, nil
			},
		},
		{
			Name:        "status",
			Category:    "基础指令",
			Description: "查看当前模型、上下文窗口、存储与会话状态",
			Kind:        CommandKindAction,
			Handler: func(ctx context.Context, req CommandRequest) (CommandResult, error) {
				a.mu.RLock()
				cfg := a.cfg
				a.mu.RUnlock()

				toolCount := len(a.snapshotToolsForActor(ctx, req.Actor))
				cmdCount := len(a.listVisibleCommands(ctx, req.Actor))

				skillCount := len(a.snapshotSkills())
				storeLabel := "MemoryStore (内存)"
				if _, isSQL := cfg.SessionStore.(*SQLStore); isSQL {
					st := cfg.SessionStore.(*SQLStore)
					storeLabel = fmt.Sprintf("SQLStore (%s)", st.Dialect())
				} else if cfg.Database.DB != nil || cfg.Database.DSN != "" {
					storeLabel = fmt.Sprintf("SQLStore (%s)", cfg.Database.Dialect)
				}
				modelLabel := cfg.LLM.Model
				if modelLabel == "" {
					modelLabel = "(未配置)"
				}
				roles := strings.Join(req.Actor.Roles, ", ")
				if roles == "" {
					roles = "-"
				}

				md := fmt.Sprintf(
					"### 实例运行状态 (`%s`)\n\n"+
						"| 项目 | 当前值 |\n|---|---|\n"+
						"| 实例名称 | `%s` |\n"+
						"| 当前模型 | `%s` (Vision: `%v`, Reasoning: `%v`) |\n"+
						"| 上下文窗口 | `%d` tokens (>`%d%%` 自动压缩) |\n"+
						"| 存储引擎 | `%s` |\n"+
						"| 注册能力 | `%d` 工具 · `%d` Skills · `%d` 指令 |\n"+
						"| 当前操作者 | `%s` (`%s`, roles: `%s`) |\n"+
						"| 进程运行时长 | `%s` |\n",
					cfg.Name,
					cfg.Name,
					modelLabel, cfg.LLM.SupportsVision, cfg.LLM.SupportsReasoning,
					cfg.LLM.ContextWindow, int(cfg.LLM.AutoCompactThreshold*100),
					storeLabel,
					toolCount, skillCount, cmdCount,
					req.Actor.ID, req.Actor.Name, roles,
					time.Since(agentProcessStart).Round(time.Second),
				)
				return CommandResult{Markdown: md}, nil
			},
		},
		{
			Name:        "new",
			Aliases:     []string{"clear"},
			Category:    "基础指令",
			Description: "新建空白对话会话",
			Kind:        CommandKindClient,
			Handler: func(_ context.Context, _ CommandRequest) (CommandResult, error) {
				return CommandResult{ClientAction: "new_chat"}, nil
			},
		},
		{
			Name:        "compact",
			Category:    "基础指令",
			Description: "压缩当前会话历史上下文",
			Kind:        CommandKindClient,
			Handler: func(_ context.Context, _ CommandRequest) (CommandResult, error) {
				return CommandResult{ClientAction: "compact"}, nil
			},
		},
		{
			Name:        "tools",
			Category:    "基础指令",
			Description: "打开已绑定工具面板",
			Kind:        CommandKindClient,
			Handler: func(_ context.Context, _ CommandRequest) (CommandResult, error) {
				return CommandResult{ClientAction: "open_tools"}, nil
			},
		},
		{
			Name:        "skills",
			Aliases:     []string{"agents"},
			Category:    "基础指令",
			Description: "查看 Skills 与 AGENTS.md",
			Kind:        CommandKindClient,
			Handler: func(_ context.Context, _ CommandRequest) (CommandResult, error) {
				return CommandResult{ClientAction: "open_skills"}, nil
			},
		},
		{
			Name:        "logs",
			Category:    "基础指令",
			Description: "打开审计与运行日志面板",
			Kind:        CommandKindClient,
			Handler: func(_ context.Context, _ CommandRequest) (CommandResult, error) {
				return CommandResult{ClientAction: "open_logs"}, nil
			},
		},
		{
			Name:        "export",
			Category:    "基础指令",
			Description: "导出当前对话为 Markdown 文件",
			Kind:        CommandKindClient,
			Handler: func(_ context.Context, _ CommandRequest) (CommandResult, error) {
				return CommandResult{ClientAction: "export_markdown"}, nil
			},
		},
	}
}
