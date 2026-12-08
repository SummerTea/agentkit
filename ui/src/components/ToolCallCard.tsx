import { useState } from "react";
import type { ToolCallMessagePartComponent } from "@assistant-ui/react";
import { AlertCircleIcon, CheckCircleIcon, ChevronRightIcon, LoaderIcon } from "./Icons";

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

export const ToolCallCard: ToolCallMessagePartComponent = ({
  toolName,
  argsText,
  result,
  status,
  isError,
}) => {
  const [open, setOpen] = useState(false);

  const isRunning = status.type === "running";
  const failed = Boolean(isError) || status.type === "incomplete";
  const statusLabel = isRunning ? "运行中" : failed ? "失败" : "完成";
  const statusClass = isRunning ? "is-running" : failed ? "is-error" : "is-done";

  const hasArgs = Boolean(argsText && argsText.trim() !== "" && argsText.trim() !== "{}");
  const hasResult = result !== undefined && result !== "";

  return (
    <div className={`ak-tool-card ${statusClass} ${open ? "is-open" : ""}`}>
      <button
        type="button"
        className="ak-tool-trigger"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
      >
        <span className={`ak-tool-icon ${statusClass}`}>
          {isRunning ? (
            <LoaderIcon size={14} className="ak-spin" />
          ) : failed ? (
            <AlertCircleIcon size={14} />
          ) : (
            <CheckCircleIcon size={14} />
          )}
        </span>
        <span className="ak-tool-name">{toolName}</span>
        <span className="ak-tool-status">{statusLabel}</span>
        <ChevronRightIcon size={14} className={`ak-tool-chevron ${open ? "is-open" : ""}`} />
      </button>

      {open && (
        <div className="ak-tool-body">
          {hasArgs && (
            <div className="ak-tool-section">
              <div className="ak-tool-label">Arguments</div>
              <pre className="ak-tool-pre">{formatJSON(argsText)}</pre>
            </div>
          )}
          {hasResult && (
            <div className="ak-tool-section">
              <div className="ak-tool-label">Result</div>
              <pre className="ak-tool-pre">{formatJSON(result)}</pre>
            </div>
          )}
          {!hasArgs && !hasResult && (
            <div className="ak-tool-empty">无附加参数或返回内容</div>
          )}
        </div>
      )}
    </div>
  );
};
