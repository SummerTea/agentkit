import { useEffect, useMemo, useState } from "react";
import {
  AssistantRuntimeProvider,
  ComposerPrimitive,
  MessagePrimitive,
  ThreadPrimitive,
} from "@assistant-ui/react";
import { useAgUiRuntime } from "@assistant-ui/react-ag-ui";

import { DynamicHttpAgent } from "./agent";
import { useHostBridge } from "./bridge";
import { CollapsibleToolCard } from "./components/ToolCallCard";

interface UIConfig {
  title: string;
  welcome: string;
  suggestions?: string[];
  disableUI?: boolean;
}

const DEFAULT_CONFIG: UIConfig = {
  title: "AgentKit Assistant",
  welcome: "Ask me to inspect system state, diagnose issues, or query registered tools.",
  suggestions: [],
};

function UserMessage() {
  return (
    <MessagePrimitive.Root className="ak-msg ak-msg-user">
      <div className="ak-msg-bubble ak-msg-bubble-user">
        <MessagePrimitive.Content />
      </div>
    </MessagePrimitive.Root>
  );
}

function AssistantMessage() {
  return (
    <MessagePrimitive.Root className="ak-msg ak-msg-assistant">
      <div className="ak-msg-avatar" aria-hidden="true">
        AI
      </div>
      <div className="ak-msg-body">
        <MessagePrimitive.Content
          components={{
            tools: {
              Fallback: CollapsibleToolCard,
            },
          }}
        />
      </div>
    </MessagePrimitive.Root>
  );
}

export function App() {
  const { isEmbedded, theme, setTheme, context, hasToken, tokenRef, contextRef } = useHostBridge();
  const [uiConfig, setUIConfig] = useState<UIConfig>(DEFAULT_CONFIG);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  useEffect(() => {
    let active = true;
    fetch("./api/config", { credentials: "same-origin" })
      .then((res) => (res.ok ? res.json() : null))
      .then((data: UIConfig | null) => {
        if (active && data) {
          setUIConfig({
            title: data.title || DEFAULT_CONFIG.title,
            welcome: data.welcome || DEFAULT_CONFIG.welcome,
            suggestions: Array.isArray(data.suggestions) ? data.suggestions : [],
          });
          if (data.title) {
            document.title = data.title;
          }
        }
      })
      .catch(() => {
        // Keep default UI config on transient fetch error.
      });
    return () => {
      active = false;
    };
  }, []);

  const agent = useMemo(
    () =>
      new DynamicHttpAgent(
        { url: "./api/agui" },
        () => tokenRef.current,
        () => contextRef.current,
      ),
    [tokenRef, contextRef],
  );

  const runtime = useAgUiRuntime({
    agent,
    onError: (err) => {
      const msg = err instanceof Error ? err.message : String(err);
      setErrorMessage(msg);
    },
  });

  const contextKeys = Object.keys(context);

  return (
    <AssistantRuntimeProvider runtime={runtime}>
      <div className={`ak-shell ${isEmbedded ? "ak-embedded" : ""}`}>
        <header className="ak-header">
          <div className="ak-header-left">
            <span className="ak-brand-dot" />
            <h1 className="ak-title">{uiConfig.title}</h1>
            {contextKeys.length > 0 && (
              <span
                className="ak-pill"
                title={JSON.stringify(context, null, 2)}
              >
                Context: {contextKeys.slice(0, 2).join(", ")}
                {contextKeys.length > 2 ? ` +${contextKeys.length - 2}` : ""}
              </span>
            )}
            {isEmbedded && hasToken && (
              <span className="ak-pill ak-pill-ok">Bearer</span>
            )}
          </div>
          <div className="ak-header-right">
            <button
              type="button"
              className="ak-icon-btn"
              onClick={() => setTheme(theme === "dark" ? "light" : "dark")}
              title="Toggle theme"
            >
              {theme === "dark" ? "Light" : "Dark"}
            </button>
          </div>
        </header>

        {errorMessage && (
          <div className="ak-error-banner" role="alert">
            <span>{errorMessage}</span>
            <button
              type="button"
              className="ak-error-close"
              onClick={() => setErrorMessage(null)}
            >
              Dismiss
            </button>
          </div>
        )}

        <ThreadPrimitive.Root className="ak-thread">
          <ThreadPrimitive.Viewport className="ak-viewport">
            <ThreadPrimitive.Empty>
              <div className="ak-empty">
                <h2 className="ak-empty-title">{uiConfig.title}</h2>
                <p className="ak-empty-desc">{uiConfig.welcome}</p>
                {uiConfig.suggestions && uiConfig.suggestions.length > 0 && (
                  <div className="ak-suggestions">
                    {uiConfig.suggestions.map((prompt) => (
                      <ThreadPrimitive.Suggestion
                        key={prompt}
                        prompt={prompt}
                        method="replace"
                        autoSend
                        className="ak-suggestion-btn"
                      >
                        {prompt}
                      </ThreadPrimitive.Suggestion>
                    ))}
                  </div>
                )}
              </div>
            </ThreadPrimitive.Empty>

            <ThreadPrimitive.Messages
              components={{
                UserMessage,
                AssistantMessage,
              }}
            />
          </ThreadPrimitive.Viewport>

          <div className="ak-composer-wrap">
            <ComposerPrimitive.Root
              className="ak-composer"
              onSubmit={() => setErrorMessage(null)}
            >
              <ComposerPrimitive.Input
                className="ak-composer-input"
                placeholder="Ask a question or run a diagnostic check..."
                rows={1}
                autoFocus
              />
              <div className="ak-composer-actions">
                <ThreadPrimitive.If running={false}>
                  <ComposerPrimitive.Send className="ak-send-btn">
                    Send
                  </ComposerPrimitive.Send>
                </ThreadPrimitive.If>
                <ThreadPrimitive.If running>
                  <ComposerPrimitive.Cancel className="ak-cancel-btn">
                    Stop
                  </ComposerPrimitive.Cancel>
                </ThreadPrimitive.If>
              </div>
            </ComposerPrimitive.Root>
          </div>
        </ThreadPrimitive.Root>
      </div>
    </AssistantRuntimeProvider>
  );
}
