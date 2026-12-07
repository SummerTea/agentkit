import { useState } from "react";
import type { ToolCallItem } from "../api";

function formatJSON(raw: unknown): string {
  if (raw === undefined || raw === null) {
    return "";
  }
  if (typeof raw === "string") {
    try {
      return JSON.stringify(JSON.parse(raw), null, 2);
    } catch {
      return raw;
    }
  }
  try {
    return JSON.stringify(raw, null, 2);
  } catch {
    return String(raw);
  }
}

export function ToolCallCard({ item }: { item: ToolCallItem }) {
  const [open, setOpen] = useState(false);

  const isRunning = item.status === "running";
  const failed = item.status === "error";
  const statusLabel = isRunning ? "调用中…" : failed ? "失败" : "已完成";
  const statusClass = isRunning ? "is-running" : failed ? "is-error" : "is-done";

  const hasArgs = Boolean(item.argsText && item.argsText.trim() !== "" && item.argsText.trim() !== "{}");
  const hasResult = item.result !== undefined && item.result !== "";

  return (
    <div className={`ak-tool-card ${statusClass}`}>
      <button
        type="button"
        className="ak-tool-trigger"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
      >
        <span className={`ak-tool-dot ${statusClass}`} />
        <span className="ak-tool-name">{item.name}</span>
        <span className="ak-tool-status">{statusLabel}</span>
        <span className="ak-tool-chevron">{open ? "▾" : "▸"}</span>
      </button>

      {open && (
        <div className="ak-tool-body">
          {hasArgs && (
            <div className="ak-tool-section">
              <div className="ak-tool-label">参数 (Arguments)</div>
              <pre className="ak-tool-pre">{formatJSON(item.argsText)}</pre>
            </div>
          )}
          {hasResult && (
            <div className="ak-tool-section">
              <div className="ak-tool-label">返回结果 (Result)</div>
              <pre className="ak-tool-pre">{formatJSON(item.result)}</pre>
            </div>
          )}
          {!hasArgs && !hasResult && (
            <div className="ak-tool-empty">无附加参数或返回内容</div>
          )}
        </div>
      )}
    </div>
  );
}
