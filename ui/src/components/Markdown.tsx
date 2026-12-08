import { useMemo, useState, type ReactNode } from "react";
import ReactMarkdown from "react-markdown";
import remarkGfm from "remark-gfm";

import { CheckIcon, CopyIcon } from "./Icons";
import { highlightCode } from "./SyntaxHighlight";

function CodeBlock({ className, children }: { className?: string; children?: ReactNode }) {
  const [copied, setCopied] = useState(false);
  const match = /language-([\w-]+)/.exec(className || "");
  const lang = match?.[1] || "text";
  const text = String(children ?? "").replace(/\n$/, "");

  const tokens = useMemo(() => highlightCode(text, lang), [lang, text]);

  const handleCopy = () => {
    navigator.clipboard?.writeText(text).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1600);
    });
  };

  return (
    <div className="ak-codeblock">
      <div className="ak-codeblock-head">
        <span className="ak-codeblock-lang">{lang}</span>
        <button type="button" className="ak-codeblock-copy" onClick={handleCopy}>
          {copied ? <CheckIcon size={12} /> : <CopyIcon size={12} />}
          <span>{copied ? "已复制" : "复制"}</span>
        </button>
      </div>
      <pre className="ak-codeblock-pre">
        <code>
          {tokens.map((tk, idx) =>
            tk.kind ? (
              <span key={idx} className={`ak-syn-${tk.kind}`}>
                {tk.text}
              </span>
            ) : (
              tk.text
            ),
          )}
        </code>
      </pre>
    </div>
  );
}

export function Markdown({ content }: { content: string }) {
  return (
    <div className="ak-markdown">
      <ReactMarkdown
        remarkPlugins={[remarkGfm]}
        components={{
          code({ className, children, ...props }) {
            const isBlock = Boolean(className) || String(children ?? "").includes("\n");
            if (isBlock) {
              return <CodeBlock className={className}>{children}</CodeBlock>;
            }
            return (
              <code className="ak-inline-code" {...props}>
                {children}
              </code>
            );
          },
          table({ children }) {
            return (
              <div className="ak-table-wrap">
                <table>{children}</table>
              </div>
            );
          },
        }}
      >
        {content}
      </ReactMarkdown>
    </div>
  );
}
