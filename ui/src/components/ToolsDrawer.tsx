import { useCallback, useEffect, useMemo, useState } from "react";

import {
  fetchAuditLogs,
  type AuditLogEntry,
  type SkillSummary,
  type ToolSummary,
} from "../api";
import { RefreshCwIcon, SearchIcon, XIcon } from "./Icons";

export type InspectorTab = "tools" | "workspace" | "logs";

interface ToolsDrawerProps {
  open: boolean;
  initialTab?: InspectorTab;
  tools: ToolSummary[];
  skills: SkillSummary[];
  agentsMDPath?: string;
  agentsMDPreview?: string;
  hasAuditLogs?: boolean;
  token: string | null;
  onClose: () => void;
  onTryTool: (tool: ToolSummary) => void;
  onTrySkill: (skill: SkillSummary) => void;
}

function formatAuditTime(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString([], { hour12: false });
}

export function ToolsDrawer({
  open,
  initialTab = "tools",
  tools,
  skills,
  agentsMDPath,
  agentsMDPreview,
  hasAuditLogs = true,
  token,
  onClose,
  onTryTool,
  onTrySkill,
}: ToolsDrawerProps) {
  const [tab, setTab] = useState<InspectorTab>(initialTab);
  const [toolSearch, setToolSearch] = useState("");
  const [logs, setLogs] = useState<AuditLogEntry[]>([]);
  const [logsLoading, setLogsLoading] = useState(false);
  const [logsError, setLogsError] = useState<string | null>(null);
  const [logScope, setLogScope] = useState<"self" | "all">("self");

  // Fix tab state sync whenever drawer opens or caller picks a different tab.
  useEffect(() => {
    if (open) {
      setTab(initialTab);
    }
  }, [open, initialTab]);

  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [open, onClose]);

  const loadLogs = useCallback(async () => {
    setLogsLoading(true);
    setLogsError(null);
    try {
      const list = await fetchAuditLogs({ limit: 80, scope: logScope }, token);
      setLogs(list);
    } catch (err) {
      setLogsError(err instanceof Error ? err.message : "日志加载失败");
    } finally {
      setLogsLoading(false);
    }
  }, [logScope, token]);

  useEffect(() => {
    if (open && tab === "logs" && hasAuditLogs) {
      void loadLogs();
    }
  }, [open, tab, hasAuditLogs, loadLogs]);

  const filteredTools = useMemo(() => {
    const q = toolSearch.trim().toLowerCase();
    if (!q) return tools;
    return tools.filter(
      (t) =>
        t.name.toLowerCase().includes(q) ||
        t.description.toLowerCase().includes(q),
    );
  }, [toolSearch, tools]);

  if (!open) return null;

  return (
    <div className="ak-modal-backdrop" onClick={onClose} role="dialog" aria-modal="true">
      <div className="ak-modal ak-modal-wide" onClick={(e) => e.stopPropagation()}>
        <div className="ak-modal-head">
          <div className="ak-tabs">
            <button
              type="button"
              className={`ak-tab ${tab === "tools" ? "is-active" : ""}`}
              onClick={() => setTab("tools")}
            >
              工具 ({tools.length})
            </button>
            <button
              type="button"
              className={`ak-tab ${tab === "workspace" ? "is-active" : ""}`}
              onClick={() => setTab("workspace")}
            >
              Skills &amp; AGENTS ({skills.length})
            </button>
            {hasAuditLogs && (
              <button
                type="button"
                className={`ak-tab ${tab === "logs" ? "is-active" : ""}`}
                onClick={() => setTab("logs")}
              >
                审计日志
              </button>
            )}
          </div>
          <button type="button" className="ak-ghost-btn" onClick={onClose} title="关闭 (Esc)">
            <XIcon size={15} />
          </button>
        </div>

        <div className="ak-modal-body">
          {tab === "tools" && (
            <>
              <div className="ak-search-row">
                <SearchIcon size={14} />
                <input
                  type="text"
                  className="ak-search-input"
                  value={toolSearch}
                  onChange={(e) => setToolSearch(e.target.value)}
                  placeholder="搜索工具名称或描述…"
                />
              </div>
              {filteredTools.length === 0 ? (
                <div className="ak-sidebar-empty">未匹配到工具</div>
              ) : (
                <div className="ak-tools-grid">
                  {filteredTools.map((tool) => (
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
              )}
            </>
          )}

          {tab === "workspace" && (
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
                    可通过 <code>Config.WorkspaceDir</code>、<code>Config.WorkspaceFS</code> 或{" "}
                    <code>Config.AgentsMD</code> 注入工作区规范。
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
                    {sk.references && sk.references.length > 0 && (
                      <div className="ak-ref-list">
                        {sk.references.map((ref) => (
                          <span key={ref} className="ak-badge">
                            ref: {ref}
                          </span>
                        ))}
                      </div>
                    )}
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

          {tab === "logs" && (
            <div className="ak-logs-panel">
              <div className="ak-logs-toolbar">
                <div className="ak-tabs">
                  <button
                    type="button"
                    className={`ak-tab ${logScope === "self" ? "is-active" : ""}`}
                    onClick={() => setLogScope("self")}
                  >
                    当前操作者
                  </button>
                  <button
                    type="button"
                    className={`ak-tab ${logScope === "all" ? "is-active" : ""}`}
                    onClick={() => setLogScope("all")}
                  >
                    全局 (Admin/SRE)
                  </button>
                </div>
                <button
                  type="button"
                  className="ak-icon-btn"
                  disabled={logsLoading}
                  onClick={() => void loadLogs()}
                >
                  <RefreshCwIcon size={12} className={logsLoading ? "ak-spin" : ""} />
                  <span>刷新</span>
                </button>
              </div>

              {logsError && <div className="ak-logs-error">{logsError}</div>}

              {logs.length === 0 && !logsLoading && !logsError ? (
                <div className="ak-sidebar-empty">暂无审计记录</div>
              ) : (
                <div className="ak-table-wrap">
                  <table className="ak-logs-table">
                    <thead>
                      <tr>
                        <th>时间</th>
                        <th>动作</th>
                        <th>目标</th>
                        <th>状态</th>
                        <th>耗时</th>
                        <th>Tokens</th>
                        <th>摘要 / 错误</th>
                      </tr>
                    </thead>
                    <tbody>
                      {logs.map((ev, i) => (
                        <tr key={ev.id || `${ev.timestamp}-${i}`}>
                          <td className="ak-mono-cell">{formatAuditTime(ev.timestamp)}</td>
                          <td className="ak-mono-cell">{ev.action}</td>
                          <td className="ak-mono-cell">{ev.toolName || ev.model || "-"}</td>
                          <td>
                            <span
                              className={`ak-badge ${
                                ev.status === "ok"
                                  ? "ak-badge-ok"
                                  : ev.status === "truncated"
                                    ? "ak-badge-warn"
                                    : "ak-badge-err"
                              }`}
                            >
                              {ev.status}
                            </span>
                          </td>
                          <td className="ak-mono-cell">{ev.durationMs}ms</td>
                          <td className="ak-mono-cell">
                            {ev.totalTokens ? ev.totalTokens : "-"}
                          </td>
                          <td className="ak-log-detail-cell" title={ev.error || ev.toolArgs || ""}>
                            {ev.error || ev.toolArgs || "-"}
                          </td>
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
