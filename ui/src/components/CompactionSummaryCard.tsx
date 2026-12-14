import { createContext, useEffect, useMemo, useRef, useState } from "react";

import { CheckIcon, ChevronRightIcon, CopyIcon, MinimizeIcon } from "./Icons";
import { Markdown } from "./Markdown";

export interface CompactMeta {
  beforeTokens?: number;
  afterTokens?: number;
}

export const CompactMetaContext = createContext<Record<string, CompactMeta>>({});

export const COMPACTION_FOCUS_EVENT = "ak:focus-compaction";

export function focusCompactionSummary() {
  window.dispatchEvent(new CustomEvent(COMPACTION_FOCUS_EVENT));
}

function formatCompactTokens(n: number): string {
  if (n >= 1000) {
    return `${(n / 1000).toFixed(n >= 10000 ? 0 : 1)}k`;
  }
  return String(n);
}

function parseCompactionContent(raw: string): {
  isAuto: boolean;
  title: string;
  body: string;
} {
  const trimmed = raw.trim();
  const autoPrefix = "### 上下文已自动压缩摘要";
  const manualPrefix = "### 上下文已压缩摘要";
  if (trimmed.startsWith(autoPrefix)) {
    return {
      isAuto: true,
      title: "上下文已自动压缩摘要",
      body: trimmed.slice(autoPrefix.length).trim(),
    };
  }
  if (trimmed.startsWith(manualPrefix)) {
    return {
      isAuto: false,
      title: "上下文已压缩摘要",
      body: trimmed.slice(manualPrefix.length).trim(),
    };
  }
  return {
    isAuto: false,
    title: "上下文压缩摘要",
    body: trimmed,
  };
}

interface CompactionSummaryCardProps {
  messageId?: string;
  content: string;
  beforeTokens?: number;
  afterTokens?: number;
  defaultOpen?: boolean;
}

export function CompactionSummaryCard({
  messageId,
  content,
  beforeTokens,
  afterTokens,
  defaultOpen = true,
}: CompactionSummaryCardProps) {
  const [open, setOpen] = useState(defaultOpen);
  const [copied, setCopied] = useState(false);
  const [flash, setFlash] = useState(false);
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const flashTimerRef = useRef<number | null>(null);

  const { isAuto, title, body } = useMemo(() => parseCompactionContent(content), [content]);

  useEffect(() => {
    const onFocus = () => {
      setOpen(true);
      setFlash(true);
      if (flashTimerRef.current !== null) {
        window.clearTimeout(flashTimerRef.current);
      }
      flashTimerRef.current = window.setTimeout(() => {
        setFlash(false);
        flashTimerRef.current = null;
      }, 1600);
      requestAnimationFrame(() => {
        wrapRef.current?.scrollIntoView({ behavior: "smooth", block: "start" });
      });
    };
    window.addEventListener(COMPACTION_FOCUS_EVENT, onFocus);
    return () => {
      window.removeEventListener(COMPACTION_FOCUS_EVENT, onFocus);
      if (flashTimerRef.current !== null) {
        window.clearTimeout(flashTimerRef.current);
      }
    };
  }, []);

  const hasTokenDelta =
    typeof beforeTokens === "number" &&
    typeof afterTokens === "number" &&
    beforeTokens > 0;

  const handleCopy = () => {
    const text = body || content;
    navigator.clipboard?.writeText(text).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    });
  };

  return (
    <div
      ref={wrapRef}
      className="ak-compact-wrap"
      data-ak-compaction-card="true"
      data-compact-id={messageId || ""}
    >
      <div className={`ak-compact-card ${open ? "is-open" : ""} ${flash ? "is-flash" : ""}`}>
        <div className="ak-compact-head">
          <button
            type="button"
            className="ak-compact-toggle"
            onClick={() => setOpen((v) => !v)}
            aria-expanded={open}
          >
            <span className="ak-compact-icon" aria-hidden="true">
              <MinimizeIcon size={13} />
            </span>
            <span className="ak-compact-title">{title}</span>
            <span className={`ak-compact-badge ${isAuto ? "is-auto" : ""}`}>
              {isAuto ? "自动" : "手动"}
            </span>
            {hasTokenDelta && (
              <span className="ak-compact-tokens">
                {formatCompactTokens(beforeTokens!)} → {formatCompactTokens(afterTokens!)} tokens
              </span>
            )}
            <span className="ak-compact-toggle-hint">{open ? "收起" : "展开"}</span>
            <ChevronRightIcon size={13} className={`ak-tool-chevron ${open ? "is-open" : ""}`} />
          </button>
          <button
            type="button"
            className="ak-mini-btn ak-compact-copy"
            onClick={handleCopy}
            title="复制压缩摘要"
          >
            {copied ? <CheckIcon size={11} /> : <CopyIcon size={11} />}
            <span>{copied ? "已复制" : "复制"}</span>
          </button>
        </div>

        {open && (
          <div className="ak-compact-body">
            {body ? <Markdown content={body} /> : <div className="ak-tool-empty">暂无摘要内容</div>}
          </div>
        )}
      </div>

      <div className="ak-compact-divider" aria-hidden="true">
        <span>以上对话已压缩为摘要 · 以下为保留的近期上下文</span>
      </div>
    </div>
  );
}
