import type { SessionSummary } from "../api";
import { BookOpenIcon, PlusIcon, TrashIcon, WrenchIcon } from "./Icons";

interface SidebarProps {
  open: boolean;
  sessions: SessionSummary[];
  activeSessionId: string;
  loading: boolean;
  toolCount: number;
  skillCount: number;
  hasAgentsMD: boolean;
  onNewChat: () => void;
  onSelectSession: (id: string) => void;
  onDeleteSession: (id: string) => void;
  onOpenTools: () => void;
  onOpenWorkspace: () => void;
  onClose: () => void;
}

function formatTime(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const diffMin = Math.floor((Date.now() - d.getTime()) / 60000);
  if (diffMin < 1) return "刚刚";
  if (diffMin < 60) return `${diffMin}m`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr}h`;
  return `${d.getMonth() + 1}/${d.getDate()}`;
}

export function Sidebar({
  open,
  sessions,
  activeSessionId,
  loading,
  toolCount,
  skillCount,
  hasAgentsMD,
  onNewChat,
  onSelectSession,
  onDeleteSession,
  onOpenTools,
  onOpenWorkspace,
  onClose,
}: SidebarProps) {
  return (
    <>
      {open && <div className="ak-sidebar-backdrop" onClick={onClose} />}
      <aside className={`ak-sidebar ${open ? "is-open" : "is-closed"}`}>
        <div className="ak-sidebar-top">
          <button type="button" className="ak-new-chat-btn" onClick={onNewChat}>
            <PlusIcon size={15} />
            <span>新建对话</span>
          </button>
        </div>

        <div className="ak-sidebar-section-label">最近对话</div>

        <div className="ak-session-list">
          {loading && sessions.length === 0 && (
            <div className="ak-sidebar-empty">加载中…</div>
          )}
          {!loading && sessions.length === 0 && (
            <div className="ak-sidebar-empty">暂无历史对话</div>
          )}
          {sessions.map((s) => {
            const active = s.id === activeSessionId;
            return (
              <div
                key={s.id}
                className={`ak-session-item ${active ? "is-active" : ""}`}
                onClick={() => onSelectSession(s.id)}
                role="button"
                tabIndex={0}
                onKeyDown={(e) => {
                  if (e.key === "Enter" || e.key === " ") onSelectSession(s.id);
                }}
              >
                <div className="ak-session-meta">
                  <div className="ak-session-title">
                    {s.title || `对话 ${s.id.slice(-6)}`}
                  </div>
                  <div className="ak-session-time">{formatTime(s.updatedAt)}</div>
                </div>
                <button
                  type="button"
                  className="ak-session-del"
                  title="删除对话"
                  onClick={(e) => {
                    e.stopPropagation();
                    onDeleteSession(s.id);
                  }}
                >
                  <TrashIcon size={13} />
                </button>
              </div>
            );
          })}
        </div>

        <div className="ak-sidebar-footer">
          <button type="button" className="ak-sidebar-util" onClick={onOpenTools}>
            <span className="ak-sidebar-util-left">
              <WrenchIcon size={14} />
              <span>已绑定工具</span>
            </span>
            <span className="ak-badge">{toolCount}</span>
          </button>
          <button type="button" className="ak-sidebar-util" onClick={onOpenWorkspace}>
            <span className="ak-sidebar-util-left">
              <BookOpenIcon size={14} />
              <span>Skills &amp; AGENTS</span>
            </span>
            <span className={`ak-badge ${hasAgentsMD ? "ak-badge-ok" : ""}`}>
              {skillCount}
            </span>
          </button>
        </div>
      </aside>
    </>
  );
}
