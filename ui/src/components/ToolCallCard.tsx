import { createContext, useContext, useState } from "react";
import type { ToolCallMessagePartComponent } from "@assistant-ui/react";

import type { AutoApprovalInfo } from "../api";
import {
  AlertCircleIcon,
  CheckCircleIcon,
  CheckIcon,
  ChevronRightIcon,
  CopyIcon,
  LoaderIcon,
} from "./Icons";

export const ToolMetaContext = createContext<Record<string, number>>({});
export const AutoApprovalContext = createContext<Record<string, AutoApprovalInfo>>({});
export const ImageZoomContext = createContext<(src: string, caption?: string) => void>(() => {});

interface ToolOutputImage {
  path?: string;
  mimeType?: string;
  dataUrl?: string;
  width?: number;
  height?: number;
  sizeBytes?: number;
}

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

function summarizeArgs(argsText?: string): string {
  if (!argsText) return "";
  const trimmed = argsText.trim();
  if (!trimmed || trimmed === "{}") return "";
  try {
    const obj = JSON.parse(trimmed) as Record<string, unknown>;
    if (!obj || typeof obj !== "object") return "";
    if (typeof obj.from === "string" && typeof obj.to === "string") {
      return `${obj.from} → ${obj.to}`;
    }
    if (typeof obj.command === "string") {
      const a = Array.isArray(obj.args) ? obj.args.join(" ") : "";
      return truncateSummary(a ? `${obj.command} ${a}` : obj.command);
    }
    for (const k of ["path", "script", "query", "pattern", "service", "name", "severity"]) {
      if (typeof obj[k] === "string" && obj[k]) {
        return truncateSummary(`${k}=${obj[k]}`);
      }
    }
    const keys = Object.keys(obj);
    if (keys.length > 0) {
      const first = obj[keys[0]];
      if (typeof first === "string" || typeof first === "number" || typeof first === "boolean") {
        return truncateSummary(`${keys[0]}=${String(first)}`);
      }
    }
  } catch {
    // ignore partial streaming JSON
  }
  return "";
}

function truncateSummary(s: string): string {
  return s.length > 44 ? s.slice(0, 44) + "…" : s;
}

function extractImages(result: unknown): ToolOutputImage[] {
  if (!result || typeof result !== "object") return [];
  const rec = result as Record<string, unknown>;
  if (!Array.isArray(rec._images)) return [];
  return rec._images.filter(
    (img): img is ToolOutputImage =>
      Boolean(img && typeof img === "object" && typeof (img as ToolOutputImage).dataUrl === "string"),
  );
}

function stripImagesForPre(result: unknown): unknown {
  if (!result || typeof result !== "object" || Array.isArray(result)) return result;
  const rec = result as Record<string, unknown>;
  if (!("_images" in rec)) return result;
  const { _images: _omit, ...rest } = rec;
  return rest;
}

export const ToolCallCard: ToolCallMessagePartComponent = ({
  toolCallId,
  toolName,
  argsText,
  result,
  status,
  isError,
}) => {
  const [open, setOpen] = useState(false);
  const [copiedResult, setCopiedResult] = useState(false);

  const durations = useContext(ToolMetaContext);
  const autoApprovals = useContext(AutoApprovalContext);
  const openZoom = useContext(ImageZoomContext);

  const durationMs = toolCallId ? durations[toolCallId] : undefined;
  const autoInfo = toolCallId ? autoApprovals[toolCallId] : undefined;
  const isRunning = status.type === "running";
  const failed = Boolean(isError) || status.type === "incomplete";
  const statusLabel = isRunning ? "执行中" : failed ? "失败" : "完成";
  const statusClass = isRunning ? "is-running" : failed ? "is-error" : "is-done";

  const argSummary = summarizeArgs(argsText);
  const hasArgs = Boolean(argsText && argsText.trim() !== "" && argsText.trim() !== "{}");
  const hasResult = result !== undefined && result !== "";
  const images = extractImages(result);
  const cleanResult = stripImagesForPre(result);

  const handleCopyResult = () => {
    const text = formatJSON(cleanResult);
    navigator.clipboard?.writeText(text).then(() => {
      setCopiedResult(true);
      setTimeout(() => setCopiedResult(false), 1500);
    });
  };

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
        {argSummary && <span className="ak-tool-summary">{argSummary}</span>}
        <span className="ak-tool-right">
          {autoInfo && (
            <span
              className={`ak-tool-auto-pill ${autoInfo.mode === "yolo" ? "is-yolo" : ""}`}
              title={autoInfo.reason || `自动放行 (${autoInfo.mode})`}
            >
              {autoInfo.mode === "yolo" ? "YOLO" : `Auto${autoInfo.riskLevel ? ` · ${autoInfo.riskLevel}` : ""}`}
            </span>
          )}
          {durationMs !== undefined && <span className="ak-tool-dur">{durationMs}ms</span>}
          <span className="ak-tool-status">{statusLabel}</span>
          <ChevronRightIcon size={14} className={`ak-tool-chevron ${open ? "is-open" : ""}`} />
        </span>
      </button>

      {images.length > 0 && (
        <div className="ak-tool-images">
          {images.map((img, idx) => (
            <button
              key={idx}
              type="button"
              className="ak-tool-img-btn"
              onClick={() => openZoom(img.dataUrl!, `${img.path || toolName} (${img.width ?? "?"}×${img.height ?? "?"})`)}
              title="点击放大查看"
            >
              <img src={img.dataUrl} alt={img.path || toolName} className="ak-tool-img-thumb" />
              <span className="ak-tool-img-cap">
                {img.path || img.mimeType}
                {img.width && img.height ? ` · ${img.width}×${img.height}` : ""}
              </span>
            </button>
          ))}
        </div>
      )}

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
              <div className="ak-tool-label-row">
                <span className="ak-tool-label">{failed ? "Error" : "Result"}</span>
                <button type="button" className="ak-mini-btn" onClick={handleCopyResult}>
                  {copiedResult ? <CheckIcon size={11} /> : <CopyIcon size={11} />}
                  <span>{copiedResult ? "已复制" : "复制"}</span>
                </button>
              </div>
              <pre className={`ak-tool-pre ${failed ? "is-error" : ""}`}>{formatJSON(cleanResult)}</pre>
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
