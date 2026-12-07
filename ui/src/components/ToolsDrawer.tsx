import type { ToolSummary } from "../api";

interface ToolsDrawerProps {
  open: boolean;
  tools: ToolSummary[];
  onClose: () => void;
  onTryTool: (tool: ToolSummary) => void;
}

export function ToolsDrawer({ open, tools, onClose, onTryTool }: ToolsDrawerProps) {
  if (!open) return null;

  return (
    <div className="ak-modal-backdrop" onClick={onClose} role="dialog" aria-modal="true">
      <div className="ak-modal" onClick={(e) => e.stopPropagation()}>
        <div className="ak-modal-head">
          <div>
            <h2 className="ak-modal-title">已绑定工具 ({tools.length})</h2>
            <p className="ak-modal-sub">
              Agent 在回答问题时会自动按需调用以下已注册工具
            </p>
          </div>
          <button type="button" className="ak-icon-btn" onClick={onClose}>
            关闭
          </button>
        </div>

        <div className="ak-modal-body">
          {tools.length === 0 ? (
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
          )}
        </div>
      </div>
    </div>
  );
}
