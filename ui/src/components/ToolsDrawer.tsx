import { useState } from "react";
import type { SkillSummary, ToolSummary } from "../api";

interface ToolsDrawerProps {
  open: boolean;
  initialTab?: "tools" | "workspace";
  tools: ToolSummary[];
  skills: SkillSummary[];
  agentsMDPath?: string;
  agentsMDPreview?: string;
  onClose: () => void;
  onTryTool: (tool: ToolSummary) => void;
  onTrySkill: (skill: SkillSummary) => void;
}

export function ToolsDrawer({
  open,
  initialTab = "tools",
  tools,
  skills,
  agentsMDPath,
  agentsMDPreview,
  onClose,
  onTryTool,
  onTrySkill,
}: ToolsDrawerProps) {
  const [tab, setTab] = useState<"tools" | "workspace">(initialTab);

  if (!open) return null;

  return (
    <div className="ak-modal-backdrop" onClick={onClose} role="dialog" aria-modal="true">
      <div className="ak-modal" onClick={(e) => e.stopPropagation()}>
        <div className="ak-modal-head">
          <div className="ak-tabs">
            <button
              type="button"
              className={`ak-tab ${tab === "tools" ? "is-active" : ""}`}
              onClick={() => setTab("tools")}
            >
              已绑定工具 ({tools.length})
            </button>
            <button
              type="button"
              className={`ak-tab ${tab === "workspace" ? "is-active" : ""}`}
              onClick={() => setTab("workspace")}
            >
              Skills &amp; AGENTS.md ({skills.length})
            </button>
          </div>
          <button type="button" className="ak-icon-btn" onClick={onClose}>
            关闭
          </button>
        </div>

        <div className="ak-modal-body">
          {tab === "tools" ? (
            tools.length === 0 ? (
              <div className="ak-sidebar-empty">当前实例未注册任何工具</div>
            ) : (
              <div className="ak-tools-grid">
                {tools.map((tool) => (
                  <div key={tool.name} className="ak-tool-meta-card">
                    <div className="ak-tool-meta-head">
                      <code className="ak-tool-meta-name">{tool.name}</code>
                      <div className="ak-tool-meta-badges">
                        {tool.readOnly ? (
                          <span className="ak-badge ak-badge-ok">只读</span>
                        ) : (
                          <span className="ak-badge ak-badge-warn">写操作</span>
                        )}
                        {tool.requireConfirm && (
                          <span className="ak-badge ak-badge-err">需确认</span>
                        )}
                      </div>
                    </div>
                    <p className="ak-tool-meta-desc">{tool.description || "无描述"}</p>
                    <button
                      type="button"
                      className="ak-tool-try-btn"
                      onClick={() => {
                        onTryTool(tool);
                        onClose();
                      }}
                    >
                      填入提问
                    </button>
                  </div>
                ))}
              </div>
            )
          ) : (
            <div className="ak-tools-grid">
              <div className="ak-tool-meta-card">
                <div className="ak-tool-meta-head">
                  <code className="ak-tool-meta-name">{agentsMDPath || "AGENTS.md"}</code>
                  <span className={`ak-badge ${agentsMDPath ? "ak-badge-ok" : ""}`}>
                    {agentsMDPath ? "已加载" : "未配置"}
                  </span>
                </div>
                {agentsMDPreview ? (
                  <pre className="ak-tool-pre" style={{ marginTop: 8 }}>
                    {agentsMDPreview}
                  </pre>
                ) : (
                  <p className="ak-tool-meta-desc">
                    在 <code>Config.WorkspaceDir</code> 根目录放置 <code>AGENTS.md</code> 即可自动注入项目规范。
                  </p>
                )}
              </div>

              {skills.length === 0 ? (
                <div className="ak-sidebar-empty">
                  未发现 <code>.agents/skills/*/SKILL.md</code> 技能文件
                </div>
              ) : (
                skills.map((sk) => (
                  <div key={sk.name} className="ak-tool-meta-card">
                    <div className="ak-tool-meta-head">
                      <code className="ak-tool-meta-name">/{sk.name}</code>
                      <span className="ak-badge">{sk.path}</span>
                    </div>
                    <p className="ak-tool-meta-desc">{sk.description || "无描述"}</p>
                    <button
                      type="button"
                      className="ak-tool-try-btn"
                      onClick={() => {
                        onTrySkill(sk);
                        onClose();
                      }}
                    >
                      使用 /{sk.name}
                    </button>
                  </div>
                ))
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
