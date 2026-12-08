import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";

import {
  compactSessionById,
  deleteSessionById,
  fetchConfig,
  fetchSessionDetail,
  fetchSessions,
  hydrateStoredMessages,
  streamAgUiRun,
  type ChatMessage,
  type ContextUsage,
  type SessionSummary,
  type SkillSummary,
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
  maxContextTokens: 256000,
  autoCompactThreshold: 0.85,
  tools: [],
  skills: [],
};

const ACTIVE_SESSION_STORAGE_KEY = "agentkit:activeSessionId";

function newId(prefix: string): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `${prefix}_${crypto.randomUUID().replace(/-/g, "").slice(0, 12)}`;
  }
  return `${prefix}_${Date.now().toString(36)}_${Math.random().toString(36).slice(2, 8)}`;
}

function formatTokens(n: number): string {
  if (n >= 1000) {
    return `${(n / 1000).toFixed(n >= 10000 ? 0 : 1)}k`;
  }
  return String(n);
}

export function App() {
  const { isEmbedded, theme, setTheme, context, hasToken, tokenRef, contextRef } = useHostBridge();

  const [uiConfig, setUIConfig] = useState<UIConfig>(DEFAULT_CONFIG);
  const [sidebarOpen, setSidebarOpen] = useState<boolean>(() => !isEmbedded && window.innerWidth >= 900);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [drawerTab, setDrawerTab] = useState<"tools" | "workspace">("tools");

  const [sessions, setSessions] = useState<SessionSummary[]>([]);
  const [sessionsLoading, setSessionsLoading] = useState(false);
  const [activeSessionId, setActiveSessionId] = useState<string>(() => {
    return sessionStorage.getItem(ACTIVE_SESSION_STORAGE_KEY) || newId("thread");
  });

  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const [contextUsage, setContextUsage] = useState<ContextUsage | null>(null);
  const [compacting, setCompacting] = useState(false);
  const [notice, setNotice] = useState<string | null>(null);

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

  const showNotice = useCallback((msg: string) => {
    setNotice(msg);
    setTimeout(() => {
      setNotice((cur) => (cur === msg ? null : cur));
    }, 4500);
  }, []);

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

  useEffect(() => {
    let alive = true;
    fetchConfig(tokenRef.current)
      .then((cfg) => {
        if (!alive) return;
        setUIConfig({
          title: cfg.title || DEFAULT_CONFIG.title,
          welcome: cfg.welcome || DEFAULT_CONFIG.welcome,
          suggestions: Array.isArray(cfg.suggestions) ? cfg.suggestions : [],
          maxContextTokens: cfg.maxContextTokens || DEFAULT_CONFIG.maxContextTokens,
          autoCompactThreshold: cfg.autoCompactThreshold ?? DEFAULT_CONFIG.autoCompactThreshold,
          agentsMDPath: cfg.agentsMDPath,
          agentsMDPreview: cfg.agentsMDPreview,
          tools: Array.isArray(cfg.tools) ? cfg.tools : [],
          skills: Array.isArray(cfg.skills) ? cfg.skills : [],
        });
        if (cfg.title) {
          document.title = cfg.title;
        }
      })
      .catch(() => {});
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
            if (detail.contextUsage) setContextUsage(detail.contextUsage);
          })
          .catch(() => {});
      }
    });
    return () => {
      alive = false;
    };
  }, [hasToken, refreshSessions, tokenRef]);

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
              tc.status === "running" ? { ...tc, status: "complete" as const } : tc,
            ),
          };
        }),
      );
    }
  }, []);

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

  const handleCompact = useCallback(async () => {
    if (compacting || isStreaming) return;
    if (messagesRef.current.length <= 4) {
      showNotice("当前对话轮数较少（≤ 4 条），暂无需压缩");
      return;
    }
    setCompacting(true);
    setErrorMessage(null);
    try {
      const resp = await compactSessionById(activeSessionId, tokenRef.current);
      if (resp.session?.messages) {
        setMessages(hydrateStoredMessages(resp.session.messages));
      }
      if (resp.session?.contextUsage) {
        setContextUsage(resp.session.contextUsage);
      }
      if (resp.compacted) {
        showNotice(
          `上下文已压缩：${formatTokens(resp.beforeTokens)} → ${formatTokens(resp.afterTokens)} tokens`,
        );
      } else {
        showNotice("当前历史无需进一步压缩");
      }
      void refreshSessions();
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : "上下文压缩失败");
    } finally {
      setCompacting(false);
    }
  }, [activeSessionId, compacting, isStreaming, refreshSessions, showNotice, tokenRef]);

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
              case "CUSTOM": {
                if (ev.name === "CONTEXT_COMPACTED" && ev.value) {
                  const before = Number(ev.value.beforeTokens ?? 0);
                  const after = Number(ev.value.afterTokens ?? 0);
                  showNotice(
                    `已触发自动压缩（>85%）：${formatTokens(before)} → ${formatTokens(after)} tokens`,
                  );
                }
                break;
              }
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
                if (ev.usage) {
                  setContextUsage(ev.usage);
                }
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
    [contextRef, refreshSessions, showNotice, tokenRef],
  );

  const handleNewChat = useCallback(() => {
    abortActiveRun(false);
    setErrorMessage(null);
    setMessages([]);
    setContextUsage(null);
    setActiveSessionId(newId("thread"));
    if (window.innerWidth < 900) {
      setSidebarOpen(false);
    }
    textareaRef.current?.focus();
  }, [abortActiveRun]);

  const handleSend = useCallback(
    (overrideText?: string) => {
      const text = (overrideText ?? input).trim();
      if (!text) return;

      if (text.startsWith("/")) {
        const [cmdRaw, ...restParts] = text.split(/\s+/);
        const cmd = cmdRaw.toLowerCase();
        const rest = restParts.join(" ").trim();

        if (cmd === "/compact") {
          setInput("");
          void handleCompact();
          return;
        }
        if (cmd === "/new" || cmd === "/clear") {
          setInput("");
          handleNewChat();
          return;
        }
        if (cmd === "/tools") {
          setInput("");
          setDrawerTab("tools");
          setDrawerOpen(true);
          return;
        }
        if (cmd === "/skills" || cmd === "/agents") {
          setInput("");
          setDrawerTab("workspace");
          setDrawerOpen(true);
          return;
        }
        const matchedSkill = (uiConfig.skills ?? []).find(
          (s) => `/${s.name.toLowerCase()}` === cmd,
        );
        if (matchedSkill) {
          const expanded = rest
            ? `请先使用 load_skill 加载技能 "${matchedSkill.name}"，并按其步骤处理：${rest}`
            : `请先使用 load_skill 加载技能 "${matchedSkill.name}"，并按其说明执行检查。`;
          setInput("");
          void handleSend(expanded);
          return;
        }
      }

      let baseMessages = messagesRef.current;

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
    [activeSessionId, handleCompact, handleNewChat, input, startRun, uiConfig.skills],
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
        setContextUsage(detail.contextUsage ?? null);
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

  const handleTrySkill = (skill: SkillSummary) => {
    setInput(`/${skill.name} `);
    textareaRef.current?.focus();
  };

  const handleKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      handleSend();
    }
  };

  const tools = uiConfig.tools ?? [];
  const skills = uiConfig.skills ?? [];
  const contextKeys = Object.keys(context);

  const slashCandidates = useMemo(() => {
    if (!input.startsWith("/") || input.includes(" ")) return [];
    const q = input.toLowerCase();
    const base = [
      { cmd: "/compact", desc: "压缩当前会话上下文" },
      { cmd: "/new", desc: "新建空白对话" },
      { cmd: "/tools", desc: "查看已绑定工具列表" },
      { cmd: "/skills", desc: "查看 Skills 与 AGENTS.md" },
      ...skills.map((s) => ({ cmd: `/${s.name}`, desc: s.description || "调用工作区技能" })),
    ];
    return base.filter((item) => item.cmd.toLowerCase().startsWith(q));
  }, [input, skills]);

  const maxCtx = contextUsage?.maxContextTokens || uiConfig.maxContextTokens || 256000;
  const usedCtx = contextUsage?.totalTokens ?? 0;
  const pctCtx = contextUsage?.percent ?? 0;
  const meterTone = pctCtx >= 85 ? "is-danger" : pctCtx >= 65 ? "is-warn" : "is-ok";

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
        onOpenTools={() => {
          setDrawerTab("tools");
          setDrawerOpen(true);
        }}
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
            <div
              className={`ak-ctx-meter ${meterTone}`}
              title={`上下文用量：${usedCtx} / ${maxCtx} tokens（>${Math.round((uiConfig.autoCompactThreshold ?? 0.85) * 100)}% 自动压缩）`}
            >
              <span className="ak-ctx-text">
                {formatTokens(usedCtx)} / {formatTokens(maxCtx)} ({pctCtx}%)
              </span>
              <span className="ak-ctx-bar">
                <span className="ak-ctx-fill" style={{ width: `${Math.min(100, pctCtx)}%` }} />
              </span>
              <button
                type="button"
                className="ak-ctx-compact-btn"
                disabled={compacting || isStreaming || messages.length <= 4}
                onClick={() => void handleCompact()}
                title="立即压缩当前会话上下文 (/compact)"
              >
                {compacting ? "压缩中…" : "压缩"}
              </button>
            </div>

            <button
              type="button"
              className="ak-icon-btn"
              onClick={() => {
                setDrawerTab("workspace");
                setDrawerOpen(true);
              }}
              title="查看 Skills 与 AGENTS.md"
            >
              Skills ({skills.length})
            </button>
            <button
              type="button"
              className="ak-icon-btn"
              onClick={() => {
                setDrawerTab("tools");
                setDrawerOpen(true);
              }}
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

        {notice && (
          <div className="ak-notice-banner" role="status">
            <span>{notice}</span>
            <button type="button" className="ak-error-close" onClick={() => setNotice(null)}>
              关闭
            </button>
          </div>
        )}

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
            {slashCandidates.length > 0 && (
              <div className="ak-slash-menu">
                {slashCandidates.map((item) => (
                  <button
                    key={item.cmd}
                    type="button"
                    className="ak-slash-item"
                    onClick={() => {
                      if (item.cmd === "/compact" || item.cmd === "/new" || item.cmd === "/tools" || item.cmd === "/skills") {
                        handleSend(item.cmd);
                      } else {
                        setInput(`${item.cmd} `);
                        textareaRef.current?.focus();
                      }
                    }}
                  >
                    <code>{item.cmd}</code>
                    <span>{item.desc}</span>
                  </button>
                ))}
              </div>
            )}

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
                    : "输入问题，或输入 /compact、/skills、/tools 等指令…"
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
              指令：<code>/compact</code> 压缩 · <code>/skills</code> 技能 · <code>/tools</code> 工具 · 生成中可直接「插话」或按 Esc 中断
            </div>
          </div>
        </div>
      </div>

      <ToolsDrawer
        open={drawerOpen}
        initialTab={drawerTab}
        tools={tools}
        skills={skills}
        agentsMDPath={uiConfig.agentsMDPath}
        agentsMDPreview={uiConfig.agentsMDPreview}
        onClose={() => setDrawerOpen(false)}
        onTryTool={handleTryTool}
        onTrySkill={handleTrySkill}
      />
    </div>
  );
}
