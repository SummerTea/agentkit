import { useEffect, useState } from "react";
import type { ReasoningMessagePartComponent } from "@assistant-ui/react";

import { BrainIcon, ChevronRightIcon, LoaderIcon } from "./Icons";

export const ReasoningBlock: ReasoningMessagePartComponent = ({ text, status }) => {
  const isRunning = status?.type === "running";
  const [open, setOpen] = useState(isRunning);

  useEffect(() => {
    if (isRunning) {
      setOpen(true);
    }
  }, [isRunning]);

  if (!text && !isRunning) return null;

  return (
    <div className={`ak-reasoning ${isRunning ? "is-running" : ""}`}>
      <button
        type="button"
        className="ak-reasoning-trigger"
        onClick={() => setOpen((v) => !v)}
        aria-expanded={open}
      >
        <span className="ak-reasoning-icon">
          {isRunning ? <LoaderIcon size={13} className="ak-spin" /> : <BrainIcon size={13} />}
        </span>
        <span className="ak-reasoning-title">
          {isRunning ? "正在推理思考…" : "思考过程"}
        </span>
        {!isRunning && text && (
          <span className="ak-reasoning-meta">{text.length} 字符</span>
        )}
        <ChevronRightIcon size={13} className={`ak-tool-chevron ${open ? "is-open" : ""}`} />
      </button>

      {open && (
        <div className="ak-reasoning-body">
          <pre className="ak-reasoning-pre">{text}</pre>
        </div>
      )}
    </div>
  );
};
