import { useCallback, useEffect, useMemo, useRef, useState, type KeyboardEvent } from "react";
import { useChat } from "@ai-sdk/react";
import { DefaultChatTransport } from "ai";
import {
  ActionBarPrimitive,
  AssistantRuntimeProvider,
  MessagePrimitive,
  ThreadPrimitive,
  type TextMessagePartComponent,
} from "@assistant-ui/react";
import { useAISDKRuntime } from "@assistant-ui/react-ai-sdk";

import {
  compactSessionById,
  deleteSessionById,
  fetchConfig,
  fetchSessionDetail,
  fetchSessions,
  hydrateToUIMessages,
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

const MarkdownTextPart: TextMessagePartComponent = ({ text }) => {
  if (!text) return null;
  return <Markdown content={text} />;
};

function UserMessage() {
  return (
    <MessagePrimitive.Root className="ak-msg ak-msg-user">
      <div className="ak-msg-bubble-user">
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
            Text: MarkdownTextPart,
            tools: {
              Fallback: ToolCallCard,
            },
          }}
        />
        <ActionBarPrimitive.Root
          hideWhenRunning
          autohide="not-last"
          className="ak-msg-actions"
        >
          <ActionBarPrimitive.Copy className="ak-action-btn">
            复制
          </ActionBarPrimitive.Copy>
          <ActionBarPrimitive.Reload className="ak-action-btn">
            重新生成
          </ActionBarPrimitive.Reload>
        </ActionBarPrimitive.Root>
      </div>
    </MessagePrimitive.Root>
  );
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

  const [contextUsage, setContextUsage] = useState<ContextUsage | null>(null);
  const [compacting, setCompacting] = useState(false);
  const [notice, setNotice] = useState<string | null>(null);
  const [input, setInput] = useState("");
  const [errorMessage, setErrorMessage] = useState<string | null>(null);

  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  useEffect(() => {
    sessionStorage.setItem(ACTIVE_SESSION_STORAGE_KEY, activeSessionId);
  }, [activeSessionId]);

  const showNotice = useCallback((msg: string) => {
    setNotice(msg);
    setTimeout(() => {
      setNotice((cur) => (cur === msg ? null : cur));
    }, 4500);
  }, []);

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

  // AI SDK v7 DefaultChatTransport -> POST ./api/chat (x-vercel-ai-ui-message-stream: v1)
  const transport = useMemo(
    () =>
      new DefaultChatTransport({
        api: "./api/chat",
        credentials: "same-origin",
        headers: () => {
          const token = tokenRef.current;
          return token ? { Authorization: `Bearer ${token}` } : ({} as Record<string, string>);
        },
        body: () => {
          const ctx = contextRef.current;
          return Object.keys(ctx).length > 0 ? { pageContext: ctx } : {};
        },
      }),
    [contextRef, tokenRef],
  );

  const chat = useChat({
    id: activeSessionId,
    transport,
    onData: (part) => {
      if (part.type === "data-usage" && part.data && typeof part.data === "object") {
        setContextUsage(part.data as ContextUsage);
      } else if (part.type === "data-compacted" && part.data && typeof part.data === "object") {
        const d = part.data as { beforeTokens?: number; afterTokens?: number };
        showNotice(
          `已触发自动压缩（>85%）：${formatTokens(d.beforeTokens ?? 0)} → ${formatTokens(d.afterTokens ?? 0)} tokens`,
        );
      }
    },
    onFinish: () => {
      void refreshSessions();
    },
    onError: (err) => {
      setErrorMessage(err.message || "请求失败");
    },
  });

  const runtime = useAISDKRuntime(chat);
  const isStreaming = chat.status === "submitted" || chat.status === "streaming";

  // Load UI config + registered tools + skills + AGENTS.md metadata.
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

  // Load persisted sessions on mount (and when iframe Bearer token arrives).
  const initialHydratedRef = useRef(false);
  useEffect(() => {
    let alive = true;
    refreshSessions().then((list) => {
      if (!alive || list.length === 0 || initialHydratedRef.current) return;
      const saved = sessionStorage.getItem(ACTIVE_SESSION_STORAGE_KEY);
      const target = list.find((s) => s.id === saved);
      if (target) {
        initialHydratedRef.current = true;
        fetchSessionDetail(target.id, tokenRef.current)
          .then((detail) => {
            if (!alive) return;
            chat.setMessages(hydrateToUIMessages(detail.messages));
            if (detail.contextUsage) setContextUsage(detail.contextUsage);
          })
          .catch(() => {});
      }
    });
    return () => {
      alive = false;
    };
  }, [hasToken, refreshSessions, tokenRef]);

  // Esc key stops streaming immediately.
  useEffect(() => {
    const onKeyDown = (e: globalThis.KeyboardEvent) => {
      if (e.key === "Escape" && isStreaming) {
        void chat.stop();
        void refreshSessions();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [chat, isStreaming, refreshSessions]);

  const handleNewChat = useCallback(() => {
    if (isStreaming) {
      void chat.stop();
    }
    setErrorMessage(null);
    setContextUsage(null);
    chat.setMessages([]);
    setActiveSessionId(newId("thread"));
    if (window.innerWidth < 900) {
      setSidebarOpen(false);
    }
    textareaRef.current?.focus();
  }, [chat, isStreaming]);

  const handleCompact = useCallback(async () => {
    if (compacting || isStreaming) return;
    if (chat.messages.length <= 2) {
      showNotice("当前对话轮数较少，暂无需压缩");
      return;
    }
    setCompacting(true);
    setErrorMessage(null);
    try {
      const resp = await compactSessionById(activeSessionId, tokenRef.current);
      if (resp.session?.messages) {
        chat.setMessages(hydrateToUIMessages(resp.session.messages));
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
  }, [activeSessionId, chat, compacting, isStreaming, refreshSessions, showNotice, tokenRef]);

  // Supports slash commands (/compact, /new, /tools, /skills, /<skill-name>) and 插话 (Interrupt-and-Steer).
  const handleSend = useCallback(
    async (overrideText?: string) => {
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
          await handleSend(expanded);
          return;
        }
      }

      setErrorMessage(null);
      setInput("");
      if (textareaRef.current) {
        textareaRef.current.style.height = "auto";
      }

      // Steer (插话): abort in-flight generation cleanly, then immediately send the new prompt.
      if (isStreaming) {
        await chat.stop();
      }
      await chat.sendMessage({ text });
    },
    [chat, handleCompact, handleNewChat, input, isStreaming, uiConfig.skills],
  );

  const handleSelectSession = useCallback(
    async (id: string) => {
      if (id === activeSessionId && chat.messages.length > 0) {
        if (window.innerWidth < 900) setSidebarOpen(false);
        return;
      }
      if (isStreaming) {
        await chat.stop();
      }
      setErrorMessage(null);
      setActiveSessionId(id);
      if (window.innerWidth < 900) {
        setSidebarOpen(false);
      }
      try {
        const detail = await fetchSessionDetail(id, tokenRef.current);
        chat.setMessages(hydrateToUIMessages(detail.messages));
        setContextUsage(detail.contextUsage ?? null);
      } catch (err) {
        setErrorMessage(err instanceof Error ? err.message : "加载历史会话失败");
      }
    },
    [activeSessionId, chat, isStreaming, tokenRef],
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
      void handleSend();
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
    <AssistantRuntimeProvider runtime={runtime}>
      <div className={`ak-layout ${isEmbedded ? "ak-embedded" : ""}`}>
        <Sidebar
          open={sidebarOpen}
          sessions={sessions}
          activeSessionId={activeSessionId}
          loading={sessionsLoading}
          toolCount={tools.length}
          onNewChat={handleNewChat}
          onSelectSession={(id) => void handleSelectSession(id)}
          onDeleteSession={(id) => void handleDeleteSession(id)}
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
                  disabled={compacting || isStreaming || chat.messages.length <= 2}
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

          <ThreadPrimitive.Root className="ak-thread-root">
            <ThreadPrimitive.Viewport className="ak-viewport">
              <div className="ak-column">
                <ThreadPrimitive.Empty>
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
                            onClick={() => void handleSend(prompt)}
                          >
                            {prompt}
                          </button>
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
              </div>
            </ThreadPrimitive.Viewport>

            <ThreadPrimitive.ScrollToBottom className="ak-scroll-bottom">
              ↓ 回到底部
            </ThreadPrimitive.ScrollToBottom>
          </ThreadPrimitive.Root>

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
                        if (
                          item.cmd === "/compact" ||
                          item.cmd === "/new" ||
                          item.cmd === "/tools" ||
                          item.cmd === "/skills"
                        ) {
                          void handleSend(item.cmd);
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
                        void chat.stop();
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
                    onClick={() => void handleSend()}
                  >
                    {isStreaming ? "插话发送" : "发送"}
                  </button>
                </div>
              </div>
              <div className="ak-composer-hint">
                AI SDK Data Stream v1 · <code>assistant-ui</code> · 指令：<code>/compact</code> 压缩 · <code>/skills</code> 技能 · <code>/tools</code> 工具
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
    </AssistantRuntimeProvider>
  );
}
