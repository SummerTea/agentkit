import type { SessionSummary } from "../api";

interface SidebarProps {
  open: boolean;
  sessions: SessionSummary[];
  activeSessionId: string;
  loading: boolean;
  toolCount: number;
  onNewChat: () => void;
  onSelectSession: (id: string) => void;
  onDeleteSession: (id: string) => void;
  onOpenTools: () => void;
  onClose: () => void;
}

function formatTime(iso: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const diffMin = Math.floor((Date.now() - d.getTime()) / 60000);
  if (diffMin < 1) return "刚刚";
  if (diffMin < 60) return `${diffMin} 分钟前`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr} 小时前`;
  return `${d.getMonth() + 1}/${d.getDate()}`;
}

export function Sidebar({
  open,
  sessions,
  activeSessionId,
  loading,
  toolCount,
  onNewChat,
  onSelectSession,
  onDeleteSession,
  onOpenTools,
  onClose,
}: SidebarProps) {
  return (
    <>
      {open && <div className="ak-sidebar-backdrop" onClick={onClose} />}
      <aside className={`ak-sidebar ${open ? "is-open" : "is-closed"}`}>
        <div className="ak-sidebar-top">
          <button type="button" className="ak-new-chat-btn" onClick={onNewChat}>
            <span className="ak-plus">+</span>
            <span>新建对话</span>
          </button>
        </div>

        <div className="ak-sidebar-section-label">历史会话</div>

        <div className="ak-session-list">
          {loading && sessions.length === 0 && (
            <div className="ak-sidebar-empty">加载会话中…</div>
          )}
          {!loading && sessions.length === 0 && (
            <div className="ak-sidebar-empty">暂无历史会话，开始你的第一条提问吧</div>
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
                    {s.title || `会话 ${s.id.slice(-6)}`}
                  </div>
                  <div className="ak-session-time">{formatTime(s.updatedAt)}</div>
                </div>
                <button
                  type="button"
                  className="ak-session-del"
                  title="删除会话"
                  onClick={(e) => {
                    e.stopPropagation();
                    onDeleteSession(s.id);
                  }}
                >
                  ×
                </button>
              </div>
            );
          })}
        </div>

        <div className="ak-sidebar-footer">
          <button type="button" className="ak-tools-btn" onClick={onOpenTools}>
            <span>已绑定工具</span>
            <span className="ak-badge">{toolCount}</span>
          </button>
        </div>
      </aside>
    </>
  );
}
