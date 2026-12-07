import { useState } from "react";
import type { ToolCallMessagePartComponent } from "@assistant-ui/react";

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

export const CollapsibleToolCard: ToolCallMessagePartComponent = ({
  toolName,
  argsText,
  result,
  status,
  isError,
}) => {
  const [open, setOpen] = useState(false);

  const isRunning = status.type === "running";
  const failed = Boolean(isError) || status.type === "incomplete";
  const statusLabel = isRunning ? "Running" : failed ? "Failed" : "Completed";
  const statusClass = isRunning ? "is-running" : failed ? "is-error" : "is-done";

  return (
    <div className={`ak-tool-card ${statusClass}`}>
      <button
        type="button"
        className="ak-tool-trigger"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
      >
        <span className={`ak-tool-dot ${statusClass}`} />
        <span className="ak-tool-name">{toolName}</span>
        <span className="ak-tool-status">{statusLabel}</span>
        <span className="ak-tool-chevron">{open ? "▾" : "▸"}</span>
      </button>

      {open && (
        <div className="ak-tool-body">
          {argsText && argsText.trim() !== "" && argsText.trim() !== "{}" && (
            <div className="ak-tool-section">
              <div className="ak-tool-label">Arguments</div>
              <pre className="ak-tool-pre">{formatJSON(argsText)}</pre>
            </div>
          )}
          {result !== undefined && (
            <div className="ak-tool-section">
              <div className="ak-tool-label">Result</div>
              <pre className="ak-tool-pre">{formatJSON(result)}</pre>
            </div>
          )}
        </div>
      )}
    </div>
  );
};
