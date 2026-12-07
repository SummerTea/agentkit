import { useCallback, useEffect, useRef, useState, type KeyboardEvent } from "react";

import {
  deleteSessionById,
  fetchConfig,
  fetchSessionDetail,
  fetchSessions,
  hydrateStoredMessages,
  streamAgUiRun,
  type ChatMessage,
  type SessionSummary,
  type ToolSummary,
  type UIConfig,
} from "./api";
import { useHostBridge } from "./bridge";
import { Markdown } from "./components/Markdown";
import { Sidebar } from "./components/Sidebar";
import { ToolCallCard } from "./components/ToolCallCard";
import { ToolsDrawer } from "./components/ToolsDrawer";

const DEFAULT_CONFIG: UIConfig = {
  title: "AgentKit Assistant",
  welcome: "可以排查系统状态、调用已绑定工具或进行多轮对话。",
  suggestions: [],
  tools: [],
};

const ACTIVE_SESSION_STORAGE_KEY = "agentkit:activeSessionId";

function newId(prefix: string): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `${prefix}_${crypto.randomUUID().replace(/-/g, "").slice(0, 12)}`;
  }
  return `${prefix}_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
}

export function App() {
  const { isEmbedded, theme, setTheme, context, hasToken, tokenRef, contextRef } = useHostBridge();

  const [uiConfig, setUIConfig] = useState<UIConfig>(DEFAULT_CONFIG);
  const [sidebarOpen, setSidebarOpen] = useState<boolean>(() => !isEmbedded && window.innerWidth >= 900);
  const [toolsOpen, setToolsOpen] = useState(false);

  const [sessions, setSessions] = useState<SessionSummary[]>([]);
  const [sessionsLoading, setSessionsLoading] = useState(false);
  const [activeSessionId, setActiveSessionId] = useState<string>(() => {
    return sessionStorage.getItem(ACTIVE_SESSION_STORAGE_KEY) || newId("thread");
  });

  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [input, setInput] = useState("");
  const [isStreaming, setIsStreaming] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [copiedId, setCopiedId] = useState<string | null>(null);
  const [showScrollBtn, setShowScrollBtn] = useState(false);

  const abortRef = useRef<AbortController | null>(null);
  const runEpochRef = useRef(0);
  const messagesRef = useRef<ChatMessage[]>([]);
  const viewportRef = useRef<HTMLDivElement | null>(null);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const stickToBottomRef = useRef(true);

  useEffect(() => {
    messagesRef.current = messages;
  }, [messages]);

  useEffect(() => {
    sessionStorage.setItem(ACTIVE_SESSION_STORAGE_KEY, activeSessionId);
  }, [activeSessionId]);

  const scrollToBottom = useCallback((smooth = false) => {
    const el = viewportRef.current;
    if (!el) return;
    el.scrollTo({
      top: el.scrollHeight,
      behavior: smooth ? "smooth" : "auto",
    });
  }, []);

  useEffect(() => {
    if (stickToBottomRef.current) {
      scrollToBottom(false);
    }
  }, [messages, scrollToBottom]);

  const handleViewportScroll = () => {
    const el = viewportRef.current;
    if (!el) return;
    const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
    stickToBottomRef.current = distance < 72;
    setShowScrollBtn(distance > 160);
  };

  // Load UI config + registered tools metadata.
  useEffect(() => {
    let alive = true;
    fetchConfig(tokenRef.current)
      .then((cfg) => {
        if (!alive) return;
        setUIConfig({
          title: cfg.title || DEFAULT_CONFIG.title,
          welcome: cfg.welcome || DEFAULT_CONFIG.welcome,
          suggestions: Array.isArray(cfg.suggestions) ? cfg.suggestions : [],
          tools: Array.isArray(cfg.tools) ? cfg.tools : [],
        });
        if (cfg.title) {
          document.title = cfg.title;
        }
      })
      .catch(() => {
        // Keep defaults on transient error.
      });
    return () => {
      alive = false;
    };
  }, [tokenRef]);

  const refreshSessions = useCallback(async () => {
    setSessionsLoading(true);
    try {
      const list = await fetchSessions(tokenRef.current);
      setSessions(list);
      return list;
    } catch {
      return [];
    } finally {
      setSessionsLoading(false);
    }
  }, [tokenRef]);

  // Initial session load (and reload when iframe Bearer token arrives).
  useEffect(() => {
    let alive = true;
    refreshSessions().then((list) => {
      if (!alive || list.length === 0) return;
      const saved = sessionStorage.getItem(ACTIVE_SESSION_STORAGE_KEY);
      const target = list.find((s) => s.id === saved);
      if (target && messagesRef.current.length === 0) {
        fetchSessionDetail(target.id, tokenRef.current)
          .then((detail) => {
            if (!alive) return;
            setMessages(hydrateStoredMessages(detail.messages));
          })
          .catch(() => {});
      }
    });
    return () => {
      alive = false;
    };
  }, [hasToken, refreshSessions, tokenRef]);

  // Abort active stream helper (used by Stop, Steer/插话, New Chat, Switch Session).
  const abortActiveRun = useCallback((markInterrupted: boolean) => {
    if (abortRef.current) {
      abortRef.current.abort();
      abortRef.current = null;
    }
    setIsStreaming(false);
    if (markInterrupted) {
      setMessages((prev) =>
        prev.map((m, idx) => {
          if (idx !== prev.length - 1 || m.role !== "assistant") return m;
          return {
            ...m,
            interrupted: true,
            toolCalls: m.toolCalls?.map((tc) =>
              tc.status === "running" ? { ...tc, status: "complete" } : tc,
            ),
          };
        }),
      );
    }
  }, []);

  // Keyboard shortcut: Esc stops streaming immediately.
  useEffect(() => {
    const onKeyDown = (e: globalThis.KeyboardEvent) => {
      if (e.key === "Escape" && abortRef.current) {
        abortActiveRun(true);
        void refreshSessions();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [abortActiveRun, refreshSessions]);

  const startRun = useCallback(
    async (threadId: string, conversation: ChatMessage[]) => {
      const epoch = ++runEpochRef.current;
      const controller = new AbortController();
      abortRef.current = controller;

      const assistantId = newId("asst");
      const placeholder: ChatMessage = {
        id: assistantId,
        role: "assistant",
        content: "",
        toolCalls: [],
      };

      setErrorMessage(null);
      setIsStreaming(true);
      stickToBottomRef.current = true;
      setMessages([...conversation, placeholder]);

      const updateAssistant = (updater: (m: ChatMessage) => ChatMessage) => {
        if (runEpochRef.current !== epoch) return;
        setMessages((prev) =>
          prev.map((m) => (m.id === assistantId ? updater(m) : m)),
        );
      };

      try {
        await streamAgUiRun({
          threadId,
          runId: newId("run"),
          messages: conversation,
          token: tokenRef.current,
          hostContext: contextRef.current,
          signal: controller.signal,
          onEvent: (ev) => {
            if (runEpochRef.current !== epoch) return;
            switch (ev.type) {
              case "TEXT_MESSAGE_CONTENT": {
                if (ev.delta) {
                  updateAssistant((m) => ({ ...m, content: m.content + ev.delta }));
                }
                break;
              }
              case "TOOL_CALL_START": {
                const tcId = ev.toolCallId || newId("call");
                const tcName = ev.toolCallName || "tool";
                updateAssistant((m) => {
                  const list = m.toolCalls ?? [];
                  if (list.some((t) => t.id === tcId)) return m;
                  return {
                    ...m,
                    toolCalls: [
                      ...list,
                      { id: tcId, name: tcName, argsText: "", status: "running" },
                    ],
                  };
                });
                break;
              }
              case "TOOL_CALL_ARGS": {
                if (!ev.toolCallId || !ev.delta) break;
                updateAssistant((m) => ({
                  ...m,
                  toolCalls: (m.toolCalls ?? []).map((t) =>
                    t.id === ev.toolCallId
                      ? { ...t, argsText: t.argsText + ev.delta }
                      : t,
                  ),
                }));
                break;
              }
              case "TOOL_CALL_RESULT": {
                if (!ev.toolCallId) break;
                updateAssistant((m) => ({
                  ...m,
                  toolCalls: (m.toolCalls ?? []).map((t) =>
                    t.id === ev.toolCallId
                      ? { ...t, result: ev.content ?? "", status: "complete" }
                      : t,
                  ),
                }));
                break;
              }
              case "RUN_ERROR": {
                const msg = ev.message || "Agent execution error";
                setErrorMessage(ev.code ? `[${ev.code}] ${msg}` : msg);
                updateAssistant((m) => ({
                  ...m,
                  toolCalls: (m.toolCalls ?? []).map((t) =>
                    t.status === "running" ? { ...t, status: "error" } : t,
                  ),
                }));
                break;
              }
              case "RUN_FINISHED": {
                updateAssistant((m) => ({
                  ...m,
                  toolCalls: (m.toolCalls ?? []).map((t) =>
                    t.status === "running" ? { ...t, status: "complete" } : t,
                  ),
                }));
                break;
              }
            }
          },
        });
      } catch (err) {
        if ((err as Error)?.name === "AbortError") {
          return;
        }
        const msg = err instanceof Error ? err.message : String(err);
        setErrorMessage(msg);
        // Remove empty assistant placeholder if request failed before any output.
        if (runEpochRef.current === epoch) {
          setMessages((prev) =>
            prev.filter(
              (m) =>
                m.id !== assistantId ||
                m.content.trim() !== "" ||
                (m.toolCalls && m.toolCalls.length > 0),
            ),
          );
        }
      } finally {
        if (runEpochRef.current === epoch) {
          abortRef.current = null;
          setIsStreaming(false);
          void refreshSessions();
        }
      }
    },
    [contextRef, refreshSessions, tokenRef],
  );

  // Send message (also supports 插话 / Interrupt-and-Steer directly while streaming!).
  const handleSend = useCallback(
    (overrideText?: string) => {
      const text = (overrideText ?? input).trim();
      if (!text) return;

      let baseMessages = messagesRef.current;

      // If AI is currently generating, interrupt cleanly and keep partial output before steering.
      if (abortRef.current) {
        abortRef.current.abort();
        abortRef.current = null;
        baseMessages = baseMessages
          .map((m, idx) => {
            if (idx !== baseMessages.length - 1 || m.role !== "assistant") return m;
            return {
              ...m,
              interrupted: true,
              toolCalls: m.toolCalls?.map((tc) =>
                tc.status === "running" ? { ...tc, status: "complete" as const } : tc,
              ),
            };
          })
          .filter(
            (m) =>
              m.role === "user" ||
              m.content.trim() !== "" ||
              (m.toolCalls && m.toolCalls.length > 0),
          );
      }

      const userMsg: ChatMessage = {
        id: newId("user"),
        role: "user",
        content: text,
      };
      const nextConversation = [...baseMessages, userMsg];
      setInput("");
      if (textareaRef.current) {
        textareaRef.current.style.height = "auto";
      }
      void startRun(activeSessionId, nextConversation);
    },
    [activeSessionId, input, startRun],
  );

  const handleRegenerate = useCallback(() => {
    if (isStreaming) {
      abortActiveRun(false);
    }
    const cur = messagesRef.current;
    let lastUserIdx = -1;
    for (let i = cur.length - 1; i >= 0; i--) {
      if (cur[i].role === "user") {
        lastUserIdx = i;
        break;
      }
    }
    if (lastUserIdx < 0) return;
    const trimmed = cur.slice(0, lastUserIdx + 1);
    void startRun(activeSessionId, trimmed);
  }, [abortActiveRun, activeSessionId, isStreaming, startRun]);

  const handleNewChat = useCallback(() => {
    abortActiveRun(false);
    setErrorMessage(null);
    setMessages([]);
    setActiveSessionId(newId("thread"));
    if (window.innerWidth < 900) {
      setSidebarOpen(false);
    }
    textareaRef.current?.focus();
  }, [abortActiveRun]);

  const handleSelectSession = useCallback(
    async (id: string) => {
      if (id === activeSessionId && messagesRef.current.length > 0) {
        if (window.innerWidth < 900) setSidebarOpen(false);
        return;
      }
      abortActiveRun(false);
      setErrorMessage(null);
      setActiveSessionId(id);
      if (window.innerWidth < 900) {
        setSidebarOpen(false);
      }
      try {
        const detail = await fetchSessionDetail(id, tokenRef.current);
        setMessages(hydrateStoredMessages(detail.messages));
        stickToBottomRef.current = true;
      } catch (err) {
        setErrorMessage(err instanceof Error ? err.message : "加载历史会话失败");
      }
    },
    [abortActiveRun, activeSessionId, tokenRef],
  );

  const handleDeleteSession = useCallback(
    async (id: string) => {
      try {
        await deleteSessionById(id, tokenRef.current);
        setSessions((prev) => prev.filter((s) => s.id !== id));
        if (id === activeSessionId) {
          handleNewChat();
        }
      } catch (err) {
        setErrorMessage(err instanceof Error ? err.message : "删除会话失败");
      }
    },
    [activeSessionId, handleNewChat, tokenRef],
  );

  const handleCopyMessage = (msg: ChatMessage) => {
    navigator.clipboard?.writeText(msg.content).then(() => {
      setCopiedId(msg.id);
      setTimeout(() => setCopiedId((cur) => (cur === msg.id ? null : cur)), 1600);
    });
  };

  const handleTryTool = (tool: ToolSummary) => {
    setInput(`请调用 ${tool.name} 工具并解释结果`);
    textareaRef.current?.focus();
  };

  const handleKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      handleSend();
    }
  };

  const tools = uiConfig.tools ?? [];
  const contextKeys = Object.keys(context);

  return (
    <div className={`ak-layout ${isEmbedded ? "ak-embedded" : ""}`}>
      <Sidebar
        open={sidebarOpen}
        sessions={sessions}
        activeSessionId={activeSessionId}
        loading={sessionsLoading}
        toolCount={tools.length}
        onNewChat={handleNewChat}
        onSelectSession={handleSelectSession}
        onDeleteSession={handleDeleteSession}
        onOpenTools={() => setToolsOpen(true)}
        onClose={() => setSidebarOpen(false)}
      />

      <div className="ak-main">
        <header className="ak-header">
          <div className="ak-header-left">
            <button
              type="button"
              className="ak-icon-btn"
              onClick={() => setSidebarOpen((v) => !v)}
              title={sidebarOpen ? "收起会话列表" : "展开会话列表"}
            >
              ☰
            </button>
            <span className="ak-brand-dot" />
            <h1 className="ak-title">{uiConfig.title}</h1>
            {contextKeys.length > 0 && (
              <span className="ak-pill" title={JSON.stringify(context, null, 2)}>
                Context: {contextKeys.slice(0, 2).join(", ")}
                {contextKeys.length > 2 ? ` +${contextKeys.length - 2}` : ""}
              </span>
            )}
            {isEmbedded && hasToken && <span className="ak-pill ak-pill-ok">Bearer</span>}
          </div>

          <div className="ak-header-right">
            <button
              type="button"
              className="ak-icon-btn"
              onClick={() => setToolsOpen(true)}
              title="查看已绑定工具"
            >
              工具 ({tools.length})
            </button>
            <button
              type="button"
              className="ak-icon-btn"
              onClick={() => setTheme(theme === "dark" ? "light" : "dark")}
              title="切换深浅主题"
            >
              {theme === "dark" ? "浅色" : "深色"}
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
              关闭
            </button>
          </div>
        )}

        <div className="ak-viewport" ref={viewportRef} onScroll={handleViewportScroll}>
          <div className="ak-column">
            {messages.length === 0 ? (
              <div className="ak-empty">
                <div className="ak-empty-logo">AI</div>
                <h2 className="ak-empty-title">{uiConfig.title}</h2>
                <p className="ak-empty-desc">{uiConfig.welcome}</p>
                {uiConfig.suggestions && uiConfig.suggestions.length > 0 && (
                  <div className="ak-suggestions">
                    {uiConfig.suggestions.map((prompt) => (
                      <button
                        key={prompt}
                        type="button"
                        className="ak-suggestion-btn"
                        onClick={() => handleSend(prompt)}
                      >
                        {prompt}
                      </button>
                    ))}
                  </div>
                )}
              </div>
            ) : (
              messages.map((msg, idx) => {
                const isLast = idx === messages.length - 1;
                if (msg.role === "user") {
                  return (
                    <div key={msg.id} className="ak-msg ak-msg-user">
                      <div className="ak-msg-bubble-user">{msg.content}</div>
                    </div>
                  );
                }
                const thinking =
                  isLast &&
                  isStreaming &&
                  msg.content === "" &&
                  (!msg.toolCalls || msg.toolCalls.length === 0);

                return (
                  <div key={msg.id} className="ak-msg ak-msg-assistant">
                    <div className="ak-msg-avatar" aria-hidden="true">
                      AI
                    </div>
                    <div className="ak-msg-body">
                      {msg.toolCalls && msg.toolCalls.length > 0 && (
                        <div className="ak-tool-list">
                          {msg.toolCalls.map((tc) => (
                            <ToolCallCard key={tc.id} item={tc} />
                          ))}
                        </div>
                      )}

                      {thinking ? (
                        <div className="ak-thinking">
                          <span className="ak-thinking-dot" />
                          <span className="ak-thinking-dot" />
                          <span className="ak-thinking-dot" />
                        </div>
                      ) : (
                        msg.content && <Markdown content={msg.content} />
                      )}

                      {msg.interrupted && (
                        <div className="ak-interrupted-tag">已中断生成</div>
                      )}

                      {!(isLast && isStreaming) && msg.content && (
                        <div className="ak-msg-actions">
                          <button
                            type="button"
                            className="ak-action-btn"
                            onClick={() => handleCopyMessage(msg)}
                          >
                            {copiedId === msg.id ? "已复制" : "复制"}
                          </button>
                          {isLast && (
                            <button
                              type="button"
                              className="ak-action-btn"
                              onClick={handleRegenerate}
                            >
                              重新生成
                            </button>
                          )}
                        </div>
                      )}
                    </div>
                  </div>
                );
              })
            )}
          </div>
        </div>

        {showScrollBtn && (
          <button
            type="button"
            className="ak-scroll-bottom"
            onClick={() => {
              stickToBottomRef.current = true;
              scrollToBottom(true);
            }}
          >
            ↓ 回到底部
          </button>
        )}

        <div className="ak-composer-wrap">
          <div className="ak-composer-inner">
            <div className={`ak-composer ${isStreaming ? "is-streaming" : ""}`}>
              <textarea
                ref={textareaRef}
                className="ak-composer-input"
                value={input}
                onChange={(e) => {
                  setInput(e.target.value);
                  e.target.style.height = "auto";
                  e.target.style.height = `${Math.min(e.target.scrollHeight, 180)}px`;
                }}
                onKeyDown={handleKeyDown}
                placeholder={
                  isStreaming
                    ? "正在生成中… 可直接输入内容回车「插话」，或按 Esc 中断"
                    : "输入问题，Enter 发送，Shift + Enter 换行…"
                }
                rows={1}
              />
              <div className="ak-composer-actions">
                {isStreaming && (
                  <button
                    type="button"
                    className="ak-cancel-btn"
                    onClick={() => {
                      abortActiveRun(true);
                      void refreshSessions();
                    }}
                    title="中断当前生成 (Esc)"
                  >
                    ■ 停止
                  </button>
                )}
                <button
                  type="button"
                  className="ak-send-btn"
                  disabled={!input.trim()}
                  onClick={() => handleSend()}
                >
                  {isStreaming ? "插话发送" : "发送"}
                </button>
              </div>
            </div>
            <div className="ak-composer-hint">
              支持实时工具调用 · 生成时可随时点「停止」或直接输入「插话」
            </div>
          </div>
        </div>
      </div>

      <ToolsDrawer
        open={toolsOpen}
        tools={tools}
        onClose={() => setToolsOpen(false)}
        onTryTool={handleTryTool}
      />
    </div>
  );
}
