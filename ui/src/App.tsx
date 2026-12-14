import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ClipboardEvent,
  type DragEvent,
  type KeyboardEvent,
} from "react";
import { useChat } from "@ai-sdk/react";
import { DefaultChatTransport, type FileUIPart, type UIMessage } from "ai";
import {
  ActionBarPrimitive,
  AssistantRuntimeProvider,
  MessagePrimitive,
  ThreadPrimitive,
  useAuiState,
  type Attachment,
  type FileMessagePartComponent,
  type ImageMessagePartComponent,
  type TextMessagePartComponent,
} from "@assistant-ui/react";
import { useAISDKRuntime } from "@assistant-ui/react-ai-sdk";

import {
  APIError,
  compactSessionById,
  deleteAttachment,
  deleteSessionById,
  executeCommand,
  fetchConfig,
  fetchSessionDetail,
  fetchSessions,
  hydrateToUIMessages,
  streamResume,
  uploadAttachments,
  type ApprovalMode,
  type AutoApprovalInfo,
  type CommandSummary,
  type ContextUsage,
  type InterruptedResult,
  type ResumeDecisionPayload,
  type SessionSummary,
  type SkillSummary,
  type ToolSummary,
  type UIConfig,
  type WorkspaceAttachment,
} from "./api";
import { useHostBridge } from "./bridge";
import {
  ActivityIcon,
  AlertCircleIcon,
  ArrowDownIcon,
  ArrowUpIcon,
  CommandIcon,
  CopyIcon,
  DownloadIcon,
  FileIcon,
  LoaderIcon,
  MinimizeIcon,
  MoonIcon,
  PanelLeftIcon,
  PaperclipIcon,
  RotateCcwIcon,
  ShieldIcon,
  SquareStopIcon,
  SunIcon,
  TerminalIcon,
  XIcon,
} from "./components/Icons";
import { InterruptCard } from "./components/InterruptCard";
import {
  CompactionSummaryCard,
  CompactMetaContext,
  focusCompactionSummary,
  type CompactMeta,
} from "./components/CompactionSummaryCard";
import { Markdown } from "./components/Markdown";
import { ReasoningBlock } from "./components/ReasoningBlock";
import { Sidebar } from "./components/Sidebar";
import { SlashMenu, type SlashCandidate } from "./components/SlashMenu";
import {
  AutoApprovalContext,
  ImageZoomContext,
  ToolCallCard,
  ToolMetaContext,
} from "./components/ToolCallCard";
import { ToolsDrawer, type InspectorTab } from "./components/ToolsDrawer";
import { WelcomeView } from "./components/WelcomeView";

const DEFAULT_CONFIG: UIConfig = {
  title: "AgentKit Assistant",
  welcome: "嵌入式企业运维与工程诊断助手。",
  suggestions: [],
  maxContextTokens: 128000,
  autoCompactThreshold: 0.85,
  approvalMode: "auto",
  allowApprovalModeOverride: false,
  uploads: { enabled: false },
  tools: [],
  skills: [],
  commands: [],
};

const ACTIVE_SESSION_STORAGE_KEY = "agentkit:activeSessionId";
const MAX_ATTACHMENT_BYTES = 4 * 1024 * 1024;
const MAX_INLINE_AUDIO_BYTES = 8 * 1024 * 1024;
const INLINE_AUDIO_MIME_TYPES = new Set(["audio/wav", "audio/x-wav", "audio/mpeg", "audio/mp3"]);
const AuthTokenContext = createContext<string | null>(null);

/**
 * Regenerate plumbing. The default `ActionBarPrimitive.Reload` path calls
 * `chat.regenerate()` without a `messageId`, so the server never learns which
 * assistant turn the click targeted (and its stale-turn guard can never fire).
 * We call `chat.regenerate({ messageId })` ourselves from the clicked message.
 */
interface ChatActions {
  busy: boolean;
  regenerate: (messageId: string) => void;
}
const ChatActionsContext = createContext<ChatActions>({ busy: false, regenerate: () => {} });

// `hydrateToUIMessages` synthesizes placeholder ids for tool records that are not
// backed by a stored assistant message (pending interrupt, or a tool turn followed
// by another user turn). Those ids do not exist server-side, so regenerating them
// is rejected; hide the retry affordance instead of surfacing a guaranteed error.
function isServerBackedMessageId(id: string): boolean {
  return Boolean(id) && !id.startsWith("hist-");
}

interface PendingAttachment {
  localId: string;
  name: string;
  mediaType: string;
  sizeBytes: number;
  isImage: boolean;
  previewUrl?: string;
  uploading?: boolean;
  workspace?: WorkspaceAttachment;
  inlineDataUrl?: string;
}

function isDirectURL(src: string): boolean {
  return (
    src.startsWith("data:") ||
    src.startsWith("http://") ||
    src.startsWith("https://") ||
    src.startsWith("blob:") ||
    src.startsWith("./") ||
    src.startsWith("/")
  );
}

function isUploadApiURL(src: string): boolean {
  return src.startsWith("./api/uploads/") || src.startsWith("/api/uploads/");
}

function decodeWorkspaceUploadPath(src: string): string | undefined {
  let rest = "";
  if (src.startsWith("./api/uploads/")) {
    rest = src.slice("./api/uploads/".length);
  } else if (src.startsWith("/api/uploads/")) {
    rest = src.slice("/api/uploads/".length);
  } else {
    return undefined;
  }
  const clean = rest.split(/[?#]/)[0];
  try {
    return clean
      .split("/")
      .map((s) => decodeURIComponent(s))
      .join("/");
  } catch {
    return clean;
  }
}

function formatFileBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  const kib = 1024;
  const mib = kib * 1024;
  if (bytes < kib) return `${bytes} B`;
  if (bytes < mib) return `${(bytes / kib).toFixed(1)} KiB`;
  return `${(bytes / mib).toFixed(1)} MiB`;
}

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

function messageToPlainMarkdown(m: UIMessage): string {
  const header =
    m.role === "user"
      ? "## User"
      : m.role === "system"
        ? "## Compaction Summary"
        : "## Assistant";
  const lines: string[] = [header, ""];
  for (const p of m.parts ?? []) {
    if (p.type === "text" && "text" in p && p.text) {
      lines.push(p.text, "");
    } else if (p.type === "reasoning" && "text" in p && p.text) {
      lines.push("<details><summary>思考过程</summary>", "", p.text, "", "</details>", "");
    } else if ((p.type === "dynamic-tool" || p.type.startsWith("tool-")) && "toolCallId" in p) {
      const tp = p as unknown as {
        toolName?: string;
        type: string;
        input?: unknown;
        output?: unknown;
        errorText?: string;
      };
      const tName = tp.toolName || (tp.type.startsWith("tool-") ? tp.type.slice(5) : "tool");
      lines.push(`> Tool \`${tName}\``, "");
      if (tp.input) {
        lines.push("```json", JSON.stringify(tp.input, null, 2), "```", "");
      }
      if (tp.errorText) {
        lines.push("```text", `Error: ${tp.errorText}`, "```", "");
      } else if (tp.output !== undefined) {
        lines.push("```json", JSON.stringify(tp.output, null, 2), "```", "");
      }
    }
  }
  return lines.join("\n");
}

const MarkdownTextPart: TextMessagePartComponent = ({ text }) => {
  if (!text) return null;
  return <Markdown content={text} />;
};

function useAuthMediaSrc(src?: string): { displaySrc: string | null; failed: boolean } {
  const authToken = useContext(AuthTokenContext);
  const [blobSrc, setBlobSrc] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const needsAuthFetch = Boolean(src && isUploadApiURL(src) && authToken);

  useEffect(() => {
    setFailed(false);
    if (!needsAuthFetch || !src || !authToken) {
      setBlobSrc(null);
      return;
    }
    let active = true;
    let objectUrl: string | null = null;
    fetch(src, {
      credentials: "same-origin",
      headers: { Authorization: `Bearer ${authToken}` },
    })
      .then((res) => (res.ok ? res.blob() : Promise.reject(new Error(`status ${res.status}`))))
      .then((blob) => {
        if (!active) return;
        objectUrl = URL.createObjectURL(blob);
        setBlobSrc(objectUrl);
      })
      .catch(() => {
        if (active) {
          setBlobSrc(null);
          setFailed(true);
        }
      });
    return () => {
      active = false;
      if (objectUrl) URL.revokeObjectURL(objectUrl);
    };
  }, [authToken, needsAuthFetch, src]);

  return { displaySrc: needsAuthFetch ? blobSrc : (src ?? null), failed };
}

const UserImagePart: ImageMessagePartComponent = ({ image, filename }) => {
  const { displaySrc, failed } = useAuthMediaSrc(image);
  const [imgErr, setImgErr] = useState(false);

  useEffect(() => {
    setImgErr(false);
  }, [image, displaySrc]);

  const openZoom = useCallback((src: string, cap?: string) => {
    window.dispatchEvent(new CustomEvent("ak:zoom-image", { detail: { src, caption: cap } }));
  }, []);

  const label = filename || (image ? decodeWorkspaceUploadPath(image)?.split("/").pop() : undefined) || "图片附件";
  if (failed || imgErr) {
    return (
      <span className="ak-file-pill ak-user-audio-missing" title={label}>
        <FileIcon size={12} />
        <span>{label}（不可显示或已删除）</span>
      </span>
    );
  }
  if (!displaySrc) return null;
  return (
    <button
      type="button"
      className="ak-user-img-btn"
      onClick={() => openZoom(displaySrc, filename || "附件图片")}
    >
      <img
        src={displaySrc}
        alt={filename || "attachment"}
        className="ak-user-img-thumb"
        onError={() => setImgErr(true)}
      />
    </button>
  );
};

function UserAudioPart({ src, filename }: { src: string; filename?: string }) {
  const { displaySrc, failed } = useAuthMediaSrc(src);
  const [mediaErr, setMediaErr] = useState(false);

  useEffect(() => {
    setMediaErr(false);
  }, [src, displaySrc]);

  const label = filename || decodeWorkspaceUploadPath(src)?.split("/").pop() || "音频附件";
  if (failed || mediaErr) {
    return (
      <span className="ak-file-pill ak-user-audio-missing" title={label}>
        <FileIcon size={12} />
        <span>{label}（不可播放或已删除）</span>
      </span>
    );
  }
  if (!displaySrc) {
    return (
      <span className="ak-file-pill" title={label}>
        <FileIcon size={12} />
        <span>加载音频：{label}</span>
      </span>
    );
  }
  return (
    <div className="ak-user-audio-wrap">
      <span className="ak-user-audio-name" title={label}>
        {label}
      </span>
      <audio
        controls
        preload="metadata"
        src={displaySrc}
        className="ak-user-audio"
        onError={() => setMediaErr(true)}
      />
    </div>
  );
}

const UserFilePart: FileMessagePartComponent = ({ data, mimeType, filename }) => {
  if (!data) return null;
  const src = isDirectURL(data)
    ? data
    : mimeType
      ? `data:${mimeType};base64,${data}`
      : data;
  if (mimeType?.startsWith("image/")) {
    return <UserImagePart type="image" image={src} filename={filename} status={{ type: "complete" }} />;
  }
  if (mimeType?.startsWith("audio/")) {
    return <UserAudioPart src={src} filename={filename} />;
  }
  const wsPath = decodeWorkspaceUploadPath(src);
  return (
    <span className="ak-file-pill" title={wsPath || filename || mimeType || "file"}>
      <FileIcon size={12} />
      <span>{filename || wsPath || mimeType || "file"}</span>
    </span>
  );
};

/**
 * Renders one user-thread attachment. `@assistant-ui/ai-sdk` lifts user `file`
 * parts out of the message content into `message.attachments`, so they never
 * reach the `Content` Image/File slots — `MessagePrimitive.Attachments` is the
 * only surface for them. The payload is a `ThreadUserMessagePart`
 * (`{type:"image", image}` or `{type:"file", data, mimeType}`); select it by type
 * rather than by index so optimistic and hydrated messages both resolve.
 */
function UserAttachmentPart({ attachment }: { attachment: Attachment }) {
  const part = attachment.content?.find((p) => p.type === "image" || p.type === "file");
  const partFilename = part && "filename" in part ? part.filename : undefined;
  const partMime = part && part.type === "file" ? part.mimeType : undefined;
  const label = attachment.name || partFilename || "附件";
  const mime = (attachment.contentType || partMime || "").toLowerCase();
  const src = part?.type === "image" ? part.image : part?.type === "file" ? part.data : "";

  if (part?.type === "image" || mime.startsWith("image/")) {
    return <UserImagePart type="image" image={src} filename={label} status={{ type: "complete" }} />;
  }
  if (mime.startsWith("audio/")) {
    return <UserAudioPart src={src} filename={label} />;
  }
  return (
    <span className="ak-file-pill" title={label}>
      <FileIcon size={12} />
      <span>{label}</span>
    </span>
  );
}

function UserMessage() {
  return (
    <MessagePrimitive.Root className="ak-msg ak-msg-user">
      <div className="ak-msg-bubble-user">
        <div className="ak-msg-attachments">
          <MessagePrimitive.Attachments>
            {({ attachment }) => <UserAttachmentPart attachment={attachment} />}
          </MessagePrimitive.Attachments>
        </div>
        <MessagePrimitive.Content
          components={{
            Image: UserImagePart,
            File: UserFilePart,
          }}
        />
      </div>
    </MessagePrimitive.Root>
  );
}

function AssistantMessage() {
  const messageId = useAuiState((s) => s.message.id);
  const { busy, regenerate } = useContext(ChatActionsContext);
  return (
    <MessagePrimitive.Root className="ak-msg ak-msg-assistant">
      <div className="ak-msg-avatar" aria-hidden="true">
        <TerminalIcon size={14} />
      </div>
      <div className="ak-msg-body">
        <MessagePrimitive.Content
          components={{
            Text: MarkdownTextPart,
            Reasoning: ReasoningBlock,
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
          <ActionBarPrimitive.Copy className="ak-action-btn" title="复制回复">
            <CopyIcon size={13} />
            <span>复制</span>
          </ActionBarPrimitive.Copy>
          <MessagePrimitive.If last>
            {isServerBackedMessageId(messageId) && (
              <button
                type="button"
                className="ak-action-btn"
                title="重新生成"
                disabled={busy}
                onClick={() => regenerate(messageId)}
              >
                <RotateCcwIcon size={13} />
                <span>重试</span>
              </button>
            )}
          </MessagePrimitive.If>
        </ActionBarPrimitive.Root>
      </div>
    </MessagePrimitive.Root>
  );
}

function SystemMessage() {
  const messageId = useAuiState((s) => s.message.id);
  const contentParts = useAuiState((s) => s.message.content);
  const compactMetaById = useContext(CompactMetaContext);
  const text = Array.isArray(contentParts)
    ? contentParts
        .filter((p): p is { type: "text"; text: string } => p.type === "text" && "text" in p && typeof p.text === "string")
        .map((p) => p.text)
        .join("\n\n")
    : "";
  const meta = compactMetaById[messageId];
  return (
    <MessagePrimitive.Root className="ak-msg-system">
      <CompactionSummaryCard
        messageId={messageId}
        content={text}
        beforeTokens={meta?.beforeTokens}
        afterTokens={meta?.afterTokens}
      />
    </MessagePrimitive.Root>
  );
}

export function App() {
  const {
    isEmbedded,
    theme,
    setTheme,
    applyDefaultMode,
    context,
    token,
    hasToken,
    authVersion,
    initReady,
    resetVersion,
    tokenRef,
    contextRef,
    layoutOverride,
    sidebarOverride,
    postHostAction,
    postUnauthorized,
    postForbidden,
  } = useHostBridge();

  const [uiConfig, setUIConfig] = useState<UIConfig>(DEFAULT_CONFIG);
  const [sidebarOpen, setSidebarOpen] = useState<boolean>(
    () => (sidebarOverride !== null ? sidebarOverride : !isEmbedded && window.innerWidth >= 900),
  );
  const [isNarrow, setIsNarrow] = useState<boolean>(() => window.innerWidth < 540);
  const [drawerOpen, setDrawerOpen] = useState(false);
  const [drawerTab, setDrawerTab] = useState<InspectorTab>("tools");

  const [sessions, setSessions] = useState<SessionSummary[]>([]);
  const [sessionsLoading, setSessionsLoading] = useState(false);
  const sessionsReqIdRef = useRef(0);
  const [unauthenticated, setUnauthenticated] = useState(false);
  const [authError, setAuthError] = useState<"unauthorized" | "forbidden" | null>(null);
  const [activeSessionId, setActiveSessionId] = useState<string>(() => {
    return sessionStorage.getItem(ACTIVE_SESSION_STORAGE_KEY) || newId("thread");
  });
  const activeSessionIdRef = useRef(activeSessionId);
  activeSessionIdRef.current = activeSessionId;

  const [contextUsage, setContextUsage] = useState<ContextUsage | null>(null);
  const [toolDurations, setToolDurations] = useState<Record<string, number>>({});
  const [autoApprovals, setAutoApprovals] = useState<Record<string, AutoApprovalInfo>>({});
  const [approvalMode, setApprovalMode] = useState<ApprovalMode>("auto");
  const approvalModeRef = useRef<ApprovalMode>("auto");
  const allowOverrideRef = useRef<boolean>(false);
  const [pendingInterrupt, setPendingInterrupt] = useState<InterruptedResult | null>(null);
  const [resuming, setResuming] = useState(false);
  const resumeAbortRef = useRef<AbortController | null>(null);
  const [compacting, setCompacting] = useState(false);
  const [compactMetaById, setCompactMetaById] = useState<Record<string, CompactMeta>>({});
  const [pendingAutoCompact, setPendingAutoCompact] = useState<{
    sessionId: string;
    messageId: string;
    summary: string;
    beforeTokens?: number;
    afterTokens?: number;
  } | null>(null);
  const [notice, setNotice] = useState<{
    text: string;
    actionLabel?: string;
    onAction?: () => void;
  } | null>(null);
  const noticeTimerRef = useRef<number | null>(null);
  const autoCompactThresholdRef = useRef(DEFAULT_CONFIG.autoCompactThreshold ?? 0.85);
  const [input, setInput] = useState("");
  const [pendingAttachments, setPendingAttachments] = useState<PendingAttachment[]>([]);
  const [dragOver, setDragOver] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [slashIndex, setSlashIndex] = useState(0);
  const [slashDismissed, setSlashDismissed] = useState(false);
  const [zoomedImage, setZoomedImage] = useState<{ src: string; caption?: string } | null>(null);

  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const pendingAttachmentsRef = useRef<PendingAttachment[]>([]);
  pendingAttachmentsRef.current = pendingAttachments;

  useEffect(() => {
    return () => {
      if (noticeTimerRef.current !== null) {
        window.clearTimeout(noticeTimerRef.current);
      }
      for (const att of pendingAttachmentsRef.current) {
        if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
      }
    };
  }, []);

  useEffect(() => {
    const onResize = () => setIsNarrow(window.innerWidth < 540);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);

  useEffect(() => {
    const onZoom = (e: Event) => {
      const detail = (e as CustomEvent<{ src: string; caption?: string }>).detail;
      if (detail?.src) setZoomedImage(detail);
    };
    window.addEventListener("ak:zoom-image", onZoom);
    return () => window.removeEventListener("ak:zoom-image", onZoom);
  }, []);

  useEffect(() => {
    if (sidebarOverride !== null) {
      setSidebarOpen(sidebarOverride);
    }
  }, [sidebarOverride]);

  useEffect(() => {
    sessionStorage.setItem(ACTIVE_SESSION_STORAGE_KEY, activeSessionId);
  }, [activeSessionId]);

  const showNotice = useCallback(
    (msg: string, opts?: { actionLabel?: string; onAction?: () => void; durationMs?: number }) => {
      if (noticeTimerRef.current !== null) {
        window.clearTimeout(noticeTimerRef.current);
        noticeTimerRef.current = null;
      }
      const entry = {
        text: msg,
        actionLabel: opts?.actionLabel,
        onAction: opts?.onAction,
      };
      setNotice(entry);
      noticeTimerRef.current = window.setTimeout(() => {
        setNotice((cur) => (cur === entry ? null : cur));
        noticeTimerRef.current = null;
      }, opts?.durationMs ?? 4500);
    },
    [],
  );

  const handleAuthFailure = useCallback(
    (status: number, source: string) => {
      if (status === 401) {
        setAuthError("unauthorized");
        postUnauthorized({ status, source });
      } else if (status === 403) {
        setAuthError("forbidden");
        postForbidden({ status, source });
      }
    },
    [postForbidden, postUnauthorized],
  );

  const refreshSessions = useCallback(async () => {
    const reqId = ++sessionsReqIdRef.current;
    setSessionsLoading(true);
    try {
      const res = await fetchSessions(tokenRef.current);
      if (reqId !== sessionsReqIdRef.current) {
        return res.sessions;
      }
      setUnauthenticated(res.unauthenticated);
      if (res.authStatus === 401 || res.authStatus === 403) {
        handleAuthFailure(res.authStatus, "sessions");
      } else {
        setAuthError(null);
      }
      setSessions(res.sessions);
      return res.sessions;
    } catch (err) {
      if (reqId === sessionsReqIdRef.current && err instanceof APIError && (err.status === 401 || err.status === 403)) {
        handleAuthFailure(err.status, "sessions");
      }
      return [];
    } finally {
      if (reqId === sessionsReqIdRef.current) {
        setSessionsLoading(false);
      }
    }
  }, [handleAuthFailure, tokenRef]);

  const compactedSessionIdRef = useRef<string | null>(null);
  const inputRef = useRef(input);
  inputRef.current = input;
  const pendingDraftRef = useRef<{
    sessionId: string;
    text: string;
    attachments: PendingAttachment[];
  } | null>(null);

  const clearPendingDraft = useCallback((revokePreviews: boolean) => {
    const prev = pendingDraftRef.current;
    pendingDraftRef.current = null;
    if (revokePreviews && prev) {
      for (const att of prev.attachments) {
        if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
      }
    }
  }, []);

  const restorePendingDraft = useCallback(() => {
    const draft = pendingDraftRef.current;
    if (!draft) return;
    pendingDraftRef.current = null;
    if (activeSessionIdRef.current !== draft.sessionId) {
      for (const att of draft.attachments) {
        if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
      }
      return;
    }
    if (draft.text && !inputRef.current) {
      setInput(draft.text);
    }
    if (draft.attachments.length > 0) {
      if (pendingAttachmentsRef.current.length === 0) {
        setPendingAttachments(draft.attachments);
      } else {
        for (const att of draft.attachments) {
          if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
        }
      }
    }
  }, []);

  useEffect(() => {
    if (compactedSessionIdRef.current && compactedSessionIdRef.current !== activeSessionId) {
      compactedSessionIdRef.current = null;
    }
    setPendingAutoCompact((cur) => (cur && cur.sessionId !== activeSessionId ? null : cur));
  }, [activeSessionId]);

  const syncCompactedSession = useCallback(
    async (targetSessionId: string) => {
      if (!targetSessionId || compactedSessionIdRef.current !== targetSessionId) return;
      compactedSessionIdRef.current = null;
      try {
        const detail = await fetchSessionDetail(targetSessionId, tokenRef.current);
        if (activeSessionIdRef.current !== targetSessionId) return;
        chatRef.current.setMessages(hydrateToUIMessages(detail.messages));
        setContextUsage(detail.contextUsage ?? null);
        setPendingAutoCompact((cur) => (cur?.sessionId === targetSessionId ? null : cur));
      } catch {
        // Ignore transient refresh failure; user can still reload the session from sidebar.
      }
    },
    [tokenRef],
  );

  const handleCompactedEvent = useCallback(
    (targetSessionId: string, rawData: unknown) => {
      if (!rawData || typeof rawData !== "object") return;
      compactedSessionIdRef.current = targetSessionId;
      const d = rawData as {
        beforeTokens?: number;
        afterTokens?: number;
        summary?: string;
        messageId?: string;
      };
      if (d.messageId) {
        setCompactMetaById((prev) => ({
          ...prev,
          [d.messageId!]: {
            beforeTokens: d.beforeTokens,
            afterTokens: d.afterTokens,
          },
        }));
      }
      if (d.summary) {
        setPendingAutoCompact({
          sessionId: targetSessionId,
          messageId: d.messageId || `compact-${Date.now()}`,
          summary: d.summary,
          beforeTokens: d.beforeTokens,
          afterTokens: d.afterTokens,
        });
      }
      const pctLabel = Math.round((autoCompactThresholdRef.current || 0.85) * 100);
      showNotice(
        `已触发自动压缩（>${pctLabel}%）：${formatTokens(d.beforeTokens ?? 0)} → ${formatTokens(d.afterTokens ?? 0)} tokens`,
        {
          actionLabel: "查看摘要",
          onAction: focusCompactionSummary,
          durationMs: 8000,
        },
      );
    },
    [showNotice],
  );

  const transport = useMemo(
    () =>
      new DefaultChatTransport({
        api: "./api/chat",
        credentials: "same-origin",
        headers: () => {
          const curToken = tokenRef.current;
          return curToken ? { Authorization: `Bearer ${curToken}` } : ({} as Record<string, string>);
        },
        fetch: async (input, init) => {
          const res = await globalThis.fetch(input, init);
          if (res.ok) {
            clearPendingDraft(true);
          } else if (res.status === 401 || res.status === 403) {
            handleAuthFailure(res.status, "chat");
          }
          return res;
        },
        body: () => {
          const ctx = contextRef.current;
          const extra: Record<string, unknown> = {};
          if (Object.keys(ctx).length > 0) {
            extra.pageContext = ctx;
          }
          if (allowOverrideRef.current) {
            extra.approvalMode = approvalModeRef.current;
          }
          return extra;
        },
        prepareSendMessagesRequest: ({ id, messages, body, trigger, messageId }) => {
          const baseBody: Record<string, unknown> = { ...(body ?? {}), id, trigger };
          if (trigger === "regenerate-message") {
            delete baseBody.attachments;
            delete baseBody.message;
            delete baseBody.messages;
            if (messageId) {
              baseBody.messageId = messageId;
            }
            return { body: baseBody };
          }
          const latestUser = [...messages].reverse().find((m) => m.role === "user");
          const latest = latestUser ?? messages[messages.length - 1];
          return {
            body: {
              ...baseBody,
              messages: latest ? [latest] : [],
            },
          };
        },
      }),
    [clearPendingDraft, contextRef, handleAuthFailure, tokenRef],
  );

  const chat = useChat({
    id: activeSessionId,
    transport,
    onData: (part) => {
      if (part.type === "data-usage" && part.data && typeof part.data === "object") {
        setContextUsage(part.data as ContextUsage);
      } else if (part.type === "data-compacted" && part.data && typeof part.data === "object") {
        handleCompactedEvent(activeSessionIdRef.current, part.data);
      } else if (part.type === "data-tool-meta" && part.data && typeof part.data === "object") {
        const d = part.data as { toolCallId?: string; durationMs?: number };
        if (d.toolCallId && typeof d.durationMs === "number") {
          setToolDurations((prev) => ({ ...prev, [d.toolCallId!]: d.durationMs! }));
        }
      } else if (part.type === "data-approval-auto" && part.data && typeof part.data === "object") {
        const d = part.data as AutoApprovalInfo;
        if (d.toolCallId) {
          setAutoApprovals((prev) => ({ ...prev, [d.toolCallId]: d }));
        }
      } else if (part.type === "data-interrupt" && part.data && typeof part.data === "object") {
        setPendingInterrupt(part.data as InterruptedResult);
      }
    },
    onFinish: () => {
      clearPendingDraft(true);
      void syncCompactedSession(activeSessionIdRef.current);
      void refreshSessions();
    },
    onError: (err) => {
      if (compactedSessionIdRef.current === activeSessionIdRef.current) {
        void syncCompactedSession(activeSessionIdRef.current);
      }
      restorePendingDraft();
      setErrorMessage(err.message || "请求失败");
    },
  });

  const messagesRef = useRef<UIMessage[]>([]);
  messagesRef.current = chat.messages;
  const chatRef = useRef(chat);
  chatRef.current = chat;

  const runtime = useAISDKRuntime(chat);
  const isStreaming = chat.status === "submitted" || chat.status === "streaming" || resuming;

  const chatActions = useMemo<ChatActions>(
    () => ({
      busy: isStreaming,
      regenerate: (messageId: string) => {
        // Server-side failures (409 stale turn / 502 upstream) surface through the
        // useChat onError handler; only local, pre-flight rejection needs surfacing
        // here so a failed click is never silent.
        void Promise.resolve(chatRef.current.regenerate({ messageId })).catch((err) => {
          if (err instanceof DOMException && err.name === "AbortError") return;
          setErrorMessage(err instanceof Error ? err.message : "重新生成失败");
        });
      },
    }),
    [isStreaming],
  );

  // Refresh config on mount, auth update, or pageContext change (supports WelcomeProvider).
  useEffect(() => {
    if (!initReady) return;
    let alive = true;
    fetchConfig(tokenRef.current, context)
      .then((cfg) => {
        if (!alive) return;
        const resolvedMode =
          cfg.approvalMode === "yolo" || cfg.approvalMode === "strict"
            ? cfg.approvalMode
            : "auto";
        allowOverrideRef.current = Boolean(cfg.allowApprovalModeOverride);
        approvalModeRef.current = resolvedMode;
        autoCompactThresholdRef.current =
          cfg.autoCompactThreshold ?? DEFAULT_CONFIG.autoCompactThreshold ?? 0.85;
        setApprovalMode(resolvedMode);
        setUIConfig({
          title: cfg.title || DEFAULT_CONFIG.title,
          welcome: cfg.welcome || DEFAULT_CONFIG.welcome,
          suggestions: Array.isArray(cfg.suggestions) ? cfg.suggestions : [],
          model: cfg.model,
          supportsVision: cfg.supportsVision,
          supportsAudio: cfg.supportsAudio,
          theme: cfg.theme,
          welcomePage: cfg.welcomePage,
          hasCustomCSS: cfg.hasCustomCSS,
          hasAuditLogs: cfg.hasAuditLogs,
          maxContextTokens: cfg.maxContextTokens || DEFAULT_CONFIG.maxContextTokens,
          autoCompactThreshold: cfg.autoCompactThreshold ?? DEFAULT_CONFIG.autoCompactThreshold,
          approvalMode: resolvedMode,
          allowApprovalModeOverride: Boolean(cfg.allowApprovalModeOverride),
          workspaceRoot: cfg.workspaceRoot,
          skillPromptMode: cfg.skillPromptMode,
          agentsMDPath: cfg.agentsMDPath,
          agentsMDPreview: cfg.agentsMDPreview,
          uploads: cfg.uploads,
          tools: Array.isArray(cfg.tools) ? cfg.tools : [],
          skills: Array.isArray(cfg.skills) ? cfg.skills : [],
          commands: Array.isArray(cfg.commands) ? cfg.commands : [],
        });
        if (cfg.theme?.defaultMode) {
          applyDefaultMode(cfg.theme.defaultMode);
        }
        if (cfg.title) {
          document.title = cfg.title;
        }
      })
      .catch((err) => {
        if (!alive) return;
        if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
          handleAuthFailure(err.status, "config");
        }
      });
    return () => {
      alive = false;
    };
  }, [applyDefaultMode, authVersion, context, handleAuthFailure, initReady, tokenRef]);

  const initialHydratedRef = useRef(false);
  const lastAuthVersionRef = useRef(authVersion);
  useEffect(() => {
    if (!initReady) return;
    let alive = true;
    const authChanged = lastAuthVersionRef.current !== authVersion;
    lastAuthVersionRef.current = authVersion;
    if (authChanged) {
      setErrorMessage(null);
      setAuthError(null);
    }

    refreshSessions().then((list) => {
      if (!alive) return;
      if (
        authChanged &&
        messagesRef.current.length > 0 &&
        !list.some((s) => s.id === activeSessionIdRef.current)
      ) {
        setContextUsage(null);
        setPendingInterrupt(null);
        setPendingAttachments([]);
        chatRef.current.setMessages([]);
        setActiveSessionId(newId("thread"));
        return;
      }
      if (list.length === 0 || initialHydratedRef.current) return;
      const saved = sessionStorage.getItem(ACTIVE_SESSION_STORAGE_KEY);
      const target = list.find((s) => s.id === saved);
      if (target) {
        initialHydratedRef.current = true;
        fetchSessionDetail(target.id, tokenRef.current)
          .then((detail) => {
            if (!alive) return;
            chatRef.current.setMessages(hydrateToUIMessages(detail.messages));
            setContextUsage(detail.contextUsage ?? null);
            setPendingInterrupt(detail.pendingInterrupt ?? null);
          })
          .catch((err) => {
            if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
              handleAuthFailure(err.status, "session-detail");
            }
          });
      }
    });
    return () => {
      alive = false;
    };
  }, [authVersion, handleAuthFailure, initReady, refreshSessions, tokenRef]);

  useEffect(() => {
    const onKeyDown = (e: globalThis.KeyboardEvent) => {
      if (e.key === "Escape" && zoomedImage) {
        setZoomedImage(null);
        return;
      }
      if (e.key === "Escape" && isStreaming) {
        resumeAbortRef.current?.abort();
        void Promise.resolve(chatRef.current.stop()).finally(() => {
          void refreshSessions();
        });
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [isStreaming, refreshSessions, zoomedImage]);

  const handleNewChat = useCallback(() => {
    clearPendingDraft(true);
    resumeAbortRef.current?.abort();
    if (isStreaming) {
      void chatRef.current.stop();
    }
    for (const att of pendingAttachmentsRef.current) {
      if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
    }
    setErrorMessage(null);
    setContextUsage(null);
    setToolDurations({});
    setAutoApprovals({});
    setPendingInterrupt(null);
    setPendingAutoCompact(null);
    setPendingAttachments([]);
    chatRef.current.setMessages([]);
    setActiveSessionId(newId("thread"));
    if (window.innerWidth < 900) {
      setSidebarOpen(false);
    }
    textareaRef.current?.focus();
  }, [clearPendingDraft, isStreaming]);

  const lastResetVersionRef = useRef(resetVersion);
  useEffect(() => {
    if (resetVersion === lastResetVersionRef.current) return;
    lastResetVersionRef.current = resetVersion;
    handleNewChat();
  }, [handleNewChat, resetVersion]);

  const handleExportMarkdown = useCallback(() => {
    if (chat.messages.length === 0) {
      showNotice("当前会话暂无内容可导出");
      return;
    }
    const header = `# ${uiConfig.title}\n\n- Session: \`${activeSessionId}\`\n- Exported: ${new Date().toISOString()}\n\n---\n\n`;
    const body = chat.messages.map(messageToPlainMarkdown).join("\n---\n\n");
    const blob = new Blob([header + body], { type: "text/markdown;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `agentkit-${activeSessionId}.md`;
    a.click();
    URL.revokeObjectURL(url);
    showNotice("已导出 Markdown 对话记录");
  }, [activeSessionId, chat.messages, showNotice, uiConfig.title]);

  const nonCompactMessageCount = useMemo(
    () => chat.messages.filter((m) => m.role !== "system").length,
    [chat.messages],
  );
  const userTurnCount = useMemo(
    () => chat.messages.filter((m) => m.role === "user").length,
    [chat.messages],
  );
  const canCompact = nonCompactMessageCount > 2 && userTurnCount >= 2;

  const handleCompact = useCallback(async () => {
    if (compacting || isStreaming) return;
    if (!canCompact) {
      showNotice("当前对话轮数较少，暂无需压缩");
      return;
    }
    setCompacting(true);
    setErrorMessage(null);
    try {
      const resp = await compactSessionById(activeSessionId, tokenRef.current);
      if (resp.compacted && resp.messageId) {
        setCompactMetaById((prev) => ({
          ...prev,
          [resp.messageId!]: {
            beforeTokens: resp.beforeTokens,
            afterTokens: resp.afterTokens,
          },
        }));
      }
      setPendingAutoCompact(null);
      if (resp.session?.messages) {
        chat.setMessages(hydrateToUIMessages(resp.session.messages));
      }
      if (resp.session?.contextUsage) {
        setContextUsage(resp.session.contextUsage);
      }
      if (resp.compacted) {
        showNotice(
          `上下文已压缩：${formatTokens(resp.beforeTokens)} → ${formatTokens(resp.afterTokens)} tokens`,
          {
            actionLabel: "查看摘要",
            onAction: focusCompactionSummary,
            durationMs: 8000,
          },
        );
        requestAnimationFrame(() => requestAnimationFrame(focusCompactionSummary));
      } else {
        showNotice("当前历史无需进一步压缩");
      }
      void refreshSessions();
    } catch (err) {
      if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
        handleAuthFailure(err.status, "compact");
      }
      setErrorMessage(err instanceof Error ? err.message : "上下文压缩失败");
    } finally {
      setCompacting(false);
    }
  }, [activeSessionId, canCompact, chat, compacting, handleAuthFailure, isStreaming, refreshSessions, showNotice, tokenRef]);

  const runClientAction = useCallback(
    (action: string) => {
      switch (action) {
        case "new_chat":
          handleNewChat();
          break;
        case "compact":
          void handleCompact();
          break;
        case "open_tools":
          setDrawerTab("tools");
          setDrawerOpen(true);
          break;
        case "open_skills":
          setDrawerTab("workspace");
          setDrawerOpen(true);
          break;
        case "open_logs":
          setDrawerTab("logs");
          setDrawerOpen(true);
          break;
        case "export_markdown":
          handleExportMarkdown();
          break;
        default:
          if (action.startsWith("host:")) {
            const name = action.slice(5);
            postHostAction(name, { sessionId: activeSessionId });
            showNotice(`已通知宿主执行动作：${name}`);
          }
          break;
      }
    },
    [activeSessionId, handleCompact, handleExportMarkdown, handleNewChat, postHostAction, showNotice],
  );

  const findRegisteredCommand = useCallback(
    (rawCmdNoSlash: string): CommandSummary | undefined => {
      const target = rawCmdNoSlash.toLowerCase();
      return (uiConfig.commands ?? []).find(
        (c) =>
          c.name.toLowerCase() === target ||
          (c.aliases ?? []).some((al) => al.toLowerCase() === target),
      );
    },
    [uiConfig.commands],
  );

  const handleSend = useCallback(
    async (overrideText?: string) => {
      const text = (overrideText ?? input).trim();
      const attachmentsToSend = overrideText ? [] : pendingAttachments;
      if (!text && attachmentsToSend.length === 0) return;

      if (attachmentsToSend.some((a) => a.uploading)) {
        showNotice("附件仍在上传中，请稍候…");
        return;
      }

      if (text.startsWith("/") && attachmentsToSend.length === 0) {
        const [cmdRaw, ...restParts] = text.split(/\s+/);
        const cmdName = cmdRaw.slice(1).toLowerCase();
        const rest = restParts.join(" ").trim();

        const matchedCmd = findRegisteredCommand(cmdName);
        if (matchedCmd) {
          setInput("");
          setSlashDismissed(false);
          if (matchedCmd.kind === "client") {
            const clientMap: Record<string, string> = {
              new: "new_chat",
              clear: "new_chat",
              compact: "compact",
              tools: "open_tools",
              skills: "open_skills",
              agents: "open_skills",
              logs: "open_logs",
              export: "export_markdown",
            };
            const mapped = clientMap[matchedCmd.name.toLowerCase()];
            if (mapped) {
              runClientAction(mapped);
              return;
            }
          }

          try {
            const res = await executeCommand(
              matchedCmd.name,
              {
                args: rest,
                sessionId: activeSessionId,
                pageContext: contextRef.current,
              },
              tokenRef.current,
            );
            if (res.clientAction) {
              runClientAction(res.clientAction);
              return;
            }
            if (res.notice) {
              showNotice(res.notice);
            }
            if (res.markdown) {
              const userMsg: UIMessage = {
                id: newId("cmd_u"),
                role: "user",
                parts: [{ type: "text", text }],
              };
              const asstMsg: UIMessage = {
                id: newId("cmd_a"),
                role: "assistant",
                parts: [{ type: "text", text: res.markdown }],
              };
              chatRef.current.setMessages([...messagesRef.current, userMsg, asstMsg]);
              return;
            }
            if (res.prompt) {
              resumeAbortRef.current?.abort();
              if (isStreaming) await chatRef.current.stop();
              await chatRef.current.sendMessage({ text: res.prompt });
              return;
            }
            return;
          } catch (err) {
            if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
              handleAuthFailure(err.status, "command");
            }
            setErrorMessage(err instanceof Error ? err.message : "指令执行失败");
            return;
          }
        }

        const matchedSkill = (uiConfig.skills ?? []).find(
          (s) => s.name.toLowerCase() === cmdName,
        );
        if (matchedSkill) {
          const expanded = rest
            ? `请先使用 load_skill 加载技能 "${matchedSkill.name}"，并按其步骤处理：${rest}`
            : `请先使用 load_skill 加载技能 "${matchedSkill.name}"，并按其说明执行检查。`;
          setInput("");
          resumeAbortRef.current?.abort();
          if (isStreaming) await chatRef.current.stop();
          await chatRef.current.sendMessage({ text: expanded });
          return;
        }
      }

      const sendSessionId = activeSessionId;
      const draftText = overrideText ? "" : input;
      const draftAttachments = overrideText ? [] : attachmentsToSend;
      setErrorMessage(null);
      setPendingInterrupt(null);
      setInput("");
      if (!overrideText) {
        setPendingAttachments([]);
      }
      setSlashDismissed(false);
      if (textareaRef.current) {
        textareaRef.current.style.height = "auto";
      }

      clearPendingDraft(true);
      resumeAbortRef.current?.abort();
      if (isStreaming) {
        await chatRef.current.stop();
      }
      if (activeSessionIdRef.current !== sendSessionId) {
        for (const att of draftAttachments) {
          if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
        }
        return;
      }
      if (draftText || draftAttachments.length > 0) {
        pendingDraftRef.current = {
          sessionId: sendSessionId,
          text: draftText,
          attachments: draftAttachments,
        };
      }
      const filesToSend: FileUIPart[] = [];
      const workspaceAtts: WorkspaceAttachment[] = [];
      for (const att of attachmentsToSend) {
        const url = att.workspace?.url || att.inlineDataUrl || "";
        if (url) {
          filesToSend.push({
            type: "file",
            mediaType: att.mediaType || "application/octet-stream",
            filename: att.name,
            url,
          });
        }
        if (att.workspace) {
          workspaceAtts.push(att.workspace);
        }
      }
      try {
        if (filesToSend.length > 0) {
          const fallbackText =
            uiConfig.uploads?.enabled || uiConfig.supportsAudio
              ? "请结合附带附件进行分析"
              : "请结合附带图片进行分析";
          await chat.sendMessage(
            {
              text: text || fallbackText,
              files: filesToSend,
            },
            workspaceAtts.length > 0
              ? { body: { attachments: workspaceAtts } }
              : undefined,
          );
        } else {
          await chat.sendMessage({ text });
        }
      } catch (err) {
        restorePendingDraft();
        setErrorMessage(err instanceof Error ? err.message : "请求失败");
      }
    },
    [
      activeSessionId,
      chat,
      clearPendingDraft,
      contextRef,
      findRegisteredCommand,
      handleAuthFailure,
      input,
      isStreaming,
      pendingAttachments,
      restorePendingDraft,
      runClientAction,
      showNotice,
      tokenRef,
      uiConfig.skills,
      uiConfig.supportsAudio,
      uiConfig.uploads?.enabled,
    ],
  );

  const handleSelectSession = useCallback(
    async (id: string) => {
      if (id === activeSessionId && chatRef.current.messages.length > 0) {
        if (window.innerWidth < 900) setSidebarOpen(false);
        return;
      }
      clearPendingDraft(true);
      resumeAbortRef.current?.abort();
      if (isStreaming) {
        await chatRef.current.stop();
      }
      for (const att of pendingAttachmentsRef.current) {
        if (att.previewUrl) URL.revokeObjectURL(att.previewUrl);
      }
      setErrorMessage(null);
      setToolDurations({});
      setAutoApprovals({});
      setPendingInterrupt(null);
      setPendingAutoCompact(null);
      setPendingAttachments([]);
      activeSessionIdRef.current = id;
      setActiveSessionId(id);
      if (window.innerWidth < 900) {
        setSidebarOpen(false);
      }
      try {
        const detail = await fetchSessionDetail(id, tokenRef.current);
        if (activeSessionIdRef.current !== id) return;
        chatRef.current.setMessages(hydrateToUIMessages(detail.messages));
        setContextUsage(detail.contextUsage ?? null);
        setPendingInterrupt(detail.pendingInterrupt ?? null);
      } catch (err) {
        if (activeSessionIdRef.current !== id) return;
        if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
          handleAuthFailure(err.status, "session-detail");
        }
        setErrorMessage(err instanceof Error ? err.message : "加载历史会话失败");
      }
    },
    [activeSessionId, clearPendingDraft, handleAuthFailure, isStreaming, tokenRef],
  );

  const handleDeleteSession = useCallback(
    async (id: string) => {
      try {
        if (id === activeSessionId) {
          clearPendingDraft(true);
          resumeAbortRef.current?.abort();
          if (isStreaming) {
            await chatRef.current.stop();
          }
        }
        await deleteSessionById(id, tokenRef.current);
        setSessions((prev) => prev.filter((s) => s.id !== id));
        if (id === activeSessionId) {
          handleNewChat();
        }
      } catch (err) {
        if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
          handleAuthFailure(err.status, "session-delete");
        }
        setErrorMessage(err instanceof Error ? err.message : "删除会话失败");
      }
    },
    [activeSessionId, clearPendingDraft, handleAuthFailure, handleNewChat, isStreaming, tokenRef],
  );

  const handleResumeDecisions = useCallback(
    async (decisions: Record<string, ResumeDecisionPayload>) => {
      if (!pendingInterrupt || resuming) return;
      const activeInterrupt = pendingInterrupt;
      const targetSessionId = activeSessionId;
      let opened = false;
      setResuming(true);
      setErrorMessage(null);

      let working = [...messagesRef.current];
      // Reuse the trailing interrupted assistant message so @assistant-ui does not
      // merge two consecutive assistant UIMessages under the stale pre-resume ID.
      let liveAssistantIdx =
        working.length > 0 && working[working.length - 1]?.role === "assistant"
          ? working.length - 1
          : -1;
      let serverAssistantMsgId: string | null = null;
      let nextInterrupt: InterruptedResult | null = null;
      const reasoningPartMap = new Map<string, number>();
      const textPartMap = new Map<string, number>();
      const toolPartMap = new Map<string, number>();

      const controller = new AbortController();
      resumeAbortRef.current = controller;

      const isStaleRun = () =>
        controller.signal.aborted || activeSessionIdRef.current !== targetSessionId;

      const ensureLiveAssistant = (): number => {
        if (liveAssistantIdx >= 0 && working[liveAssistantIdx]) {
          return liveAssistantIdx;
        }
        const msg: UIMessage = {
          id: serverAssistantMsgId ?? newId("res"),
          role: "assistant",
          parts: [],
        };
        working = [...working, msg];
        liveAssistantIdx = working.length - 1;
        return liveAssistantIdx;
      };

      const commitMessages = () => {
        if (isStaleRun()) return;
        messagesRef.current = working;
        chatRef.current.setMessages([...working]);
      };

      try {
        await streamResume(
          {
            sessionId: targetSessionId,
            checkpointId: activeInterrupt.checkpointId,
            approvalMode: allowOverrideRef.current ? approvalModeRef.current : undefined,
            decisions,
          },
          tokenRef.current,
          (ch) => {
            if (isStaleRun()) return;
            if (ch.type === "start" && ch.messageId) {
              serverAssistantMsgId = ch.messageId;
              if (liveAssistantIdx >= 0 && working[liveAssistantIdx] && working[liveAssistantIdx].id !== ch.messageId) {
                working[liveAssistantIdx] = { ...working[liveAssistantIdx], id: ch.messageId };
                commitMessages();
              }
              return;
            }
            if (ch.type === "data-usage" && ch.data && typeof ch.data === "object") {
              setContextUsage(ch.data as ContextUsage);
              return;
            }
            if (ch.type === "data-compacted" && ch.data && typeof ch.data === "object") {
              handleCompactedEvent(targetSessionId, ch.data);
              return;
            }
            if (ch.type === "data-tool-meta" && ch.data && typeof ch.data === "object") {
              const d = ch.data as { toolCallId?: string; durationMs?: number };
              if (d.toolCallId && typeof d.durationMs === "number") {
                setToolDurations((prev) => ({ ...prev, [d.toolCallId!]: d.durationMs! }));
              }
              return;
            }
            if (ch.type === "data-approval-auto" && ch.data && typeof ch.data === "object") {
              const d = ch.data as AutoApprovalInfo;
              if (d.toolCallId) {
                setAutoApprovals((prev) => ({ ...prev, [d.toolCallId]: d }));
              }
              return;
            }
            if (ch.type === "data-interrupt" && ch.data && typeof ch.data === "object") {
              nextInterrupt = ch.data as InterruptedResult;
              return;
            }
            if (ch.type === "error" && ch.errorText) {
              setErrorMessage(ch.errorText);
              return;
            }

            if ((ch.type === "tool-output-available" || ch.type === "tool-output-error") && ch.toolCallId) {
              const isToolErr = ch.type === "tool-output-error";
              const patch = isToolErr
                ? { state: "output-error", errorText: ch.errorText || "工具执行失败" }
                : { state: "output-available", output: ch.output };
              for (let i = working.length - 1; i >= 0; i--) {
                const msg = working[i];
                if (msg.role !== "assistant") continue;
                const pIdx = (msg.parts ?? []).findIndex(
                  (p) => (p as unknown as { toolCallId?: string }).toolCallId === ch.toolCallId,
                );
                if (pIdx >= 0) {
                  const nextParts = [...msg.parts];
                  const curPart = nextParts[pIdx] as unknown as Record<string, unknown>;
                  nextParts[pIdx] = {
                    ...curPart,
                    ...patch,
                  } as unknown as UIMessage["parts"][number];
                  working[i] = { ...msg, parts: nextParts };
                  commitMessages();
                  return;
                }
              }
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              const nextParts = [
                ...cur.parts,
                {
                  type: "dynamic-tool",
                  toolCallId: ch.toolCallId,
                  toolName: ch.toolName || "tool",
                  input: {},
                  ...patch,
                } as unknown as UIMessage["parts"][number],
              ];
              working[idx] = { ...cur, parts: nextParts };
              commitMessages();
              return;
            }

            if (ch.type === "tool-input-start" && ch.toolCallId) {
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              const partIdx = cur.parts.length;
              toolPartMap.set(ch.toolCallId, partIdx);
              working[idx] = {
                ...cur,
                parts: [
                  ...cur.parts,
                  {
                    type: "dynamic-tool",
                    toolCallId: ch.toolCallId,
                    toolName: ch.toolName || "tool",
                    state: "input-streaming",
                    input: {},
                  } as unknown as UIMessage["parts"][number],
                ],
              };
              commitMessages();
              return;
            }

            if (ch.type === "tool-input-available" && ch.toolCallId) {
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              const pIdx = toolPartMap.get(ch.toolCallId);
              const nextPart = {
                type: "dynamic-tool",
                toolCallId: ch.toolCallId,
                toolName: ch.toolName || "tool",
                state: "input-available",
                input: ch.input ?? {},
              } as unknown as UIMessage["parts"][number];
              const nextParts = [...cur.parts];
              if (pIdx !== undefined && nextParts[pIdx]) {
                nextParts[pIdx] = nextPart;
              } else {
                toolPartMap.set(ch.toolCallId, nextParts.length);
                nextParts.push(nextPart);
              }
              working[idx] = { ...cur, parts: nextParts };
              commitMessages();
              return;
            }

            if (ch.type === "reasoning-start" && ch.id) {
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              reasoningPartMap.set(ch.id, cur.parts.length);
              working[idx] = {
                ...cur,
                parts: [
                  ...cur.parts,
                  { type: "reasoning", text: "" } as UIMessage["parts"][number],
                ],
              };
              commitMessages();
              return;
            }

            if (ch.type === "reasoning-delta" && ch.id && ch.delta) {
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              const pIdx = reasoningPartMap.get(ch.id);
              if (pIdx !== undefined && cur.parts[pIdx]) {
                const nextParts = [...cur.parts];
                const prevText = ((nextParts[pIdx] as unknown as { text?: string }).text) ?? "";
                nextParts[pIdx] = {
                  type: "reasoning",
                  text: prevText + ch.delta,
                } as UIMessage["parts"][number];
                working[idx] = { ...cur, parts: nextParts };
                commitMessages();
              }
              return;
            }

            if (ch.type === "text-start" && ch.id) {
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              textPartMap.set(ch.id, cur.parts.length);
              working[idx] = {
                ...cur,
                parts: [...cur.parts, { type: "text", text: "" }],
              };
              commitMessages();
              return;
            }

            if (ch.type === "text-delta" && ch.id && ch.delta) {
              const idx = ensureLiveAssistant();
              const cur = working[idx];
              const pIdx = textPartMap.get(ch.id);
              if (pIdx !== undefined && cur.parts[pIdx]) {
                const nextParts = [...cur.parts];
                const prevText = ((nextParts[pIdx] as { text?: string }).text) ?? "";
                nextParts[pIdx] = { type: "text", text: prevText + ch.delta };
                working[idx] = { ...cur, parts: nextParts };
                commitMessages();
              }
            }
          },
          controller.signal,
          () => {
            opened = true;
            if (!isStaleRun()) {
              setPendingInterrupt(null);
            }
          },
        );
        if (!isStaleRun()) {
          setPendingInterrupt(nextInterrupt);
          void syncCompactedSession(targetSessionId);
          void refreshSessions();
        }
      } catch (err) {
        if (compactedSessionIdRef.current === targetSessionId) {
          void syncCompactedSession(targetSessionId);
        }
        if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
          handleAuthFailure(err.status, "resume");
        }
        if (!(err instanceof DOMException && err.name === "AbortError") && activeSessionIdRef.current === targetSessionId) {
          if (!opened) {
            setPendingInterrupt(activeInterrupt);
          }
          setErrorMessage(err instanceof Error ? err.message : "恢复执行失败");
        }
      } finally {
        if (resumeAbortRef.current === controller) {
          resumeAbortRef.current = null;
        }
        setResuming(false);
      }
    },
    [activeSessionId, handleAuthFailure, handleCompactedEvent, pendingInterrupt, refreshSessions, resuming, syncCompactedSession, tokenRef],
  );

  const handleAttachFiles = useCallback(
    (fileList: FileList | File[]) => {
      const files = Array.from(fileList);
      if (files.length === 0) return;

      if (uiConfig.uploads?.enabled) {
        const maxFiles = uiConfig.uploads.maxFilesPerRequest || 10;
        const maxBytes = uiConfig.uploads.maxFileBytes || 20 * 1024 * 1024;
        const allowedExts = (uiConfig.uploads.allowedExtensions ?? []).map((e) => e.toLowerCase());
        const remaining = Math.max(0, maxFiles - pendingAttachmentsRef.current.length);
        if (remaining <= 0) {
          showNotice(`单次最多附加 ${maxFiles} 个文件`);
          return;
        }

        const acceptedFiles: File[] = [];
        const optimisticItems: PendingAttachment[] = [];
        for (const f of files) {
          if (acceptedFiles.length >= remaining) {
            showNotice(`单次最多附加 ${maxFiles} 个文件（已忽略多余文件）`);
            break;
          }
          if (allowedExts.length > 0) {
            const dotIdx = f.name.lastIndexOf(".");
            const ext = dotIdx >= 0 ? f.name.slice(dotIdx).toLowerCase() : "";
            if (!ext || !allowedExts.includes(ext)) {
              showNotice(`不支持的文件类型：${f.name}（允许：${allowedExts.join(", ")}）`);
              continue;
            }
          }
          if (f.size > maxBytes) {
            showNotice(`文件 ${f.name} 超过 ${formatFileBytes(maxBytes)} 上限`);
            continue;
          }
          const isImg = f.type.startsWith("image/");
          acceptedFiles.push(f);
          optimisticItems.push({
            localId: newId("att"),
            name: f.name || "attachment",
            mediaType: f.type || "application/octet-stream",
            sizeBytes: f.size,
            isImage: isImg,
            previewUrl: isImg ? URL.createObjectURL(f) : undefined,
            uploading: true,
          });
        }

        if (acceptedFiles.length === 0) return;
        setPendingAttachments((prev) => [...prev, ...optimisticItems]);

        const ids = optimisticItems.map((item) => item.localId);
        void uploadAttachments(acceptedFiles, activeSessionId, tokenRef.current)
          .then((uploaded) => {
            setPendingAttachments((prev) =>
              prev.flatMap((item) => {
                const idx = ids.indexOf(item.localId);
                if (idx < 0) return [item];
                const meta = uploaded[idx];
                if (!meta) {
                  if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
                  return [];
                }
                return [
                  {
                    ...item,
                    name: meta.name || item.name,
                    mediaType: meta.mediaType || item.mediaType,
                    sizeBytes: meta.sizeBytes ?? item.sizeBytes,
                    isImage: meta.isImage,
                    uploading: false,
                    workspace: meta,
                  },
                ];
              }),
            );
          })
          .catch((err) => {
            if (err instanceof APIError && (err.status === 401 || err.status === 403)) {
              handleAuthFailure(err.status, "upload");
            }
            for (const item of optimisticItems) {
              if (item.previewUrl) URL.revokeObjectURL(item.previewUrl);
            }
            setPendingAttachments((prev) => prev.filter((item) => !ids.includes(item.localId)));
            setErrorMessage(err instanceof Error ? err.message : "附件上传失败");
          });
        return;
      }

      for (const f of files) {
        const mime = (f.type || "").toLowerCase();
        const isImg = mime.startsWith("image/");
        const isAud = Boolean(uiConfig.supportsAudio) && INLINE_AUDIO_MIME_TYPES.has(mime);
        if (!isImg && !isAud) {
          showNotice(
            uiConfig.supportsAudio
              ? `仅支持图片或 WAV/MP3 音频附件（已忽略 ${f.name}）`
              : `仅支持图片附件（已忽略 ${f.name}）`,
          );
          continue;
        }
        const limit = isAud ? MAX_INLINE_AUDIO_BYTES : MAX_ATTACHMENT_BYTES;
        if (f.size > limit) {
          showNotice(`${isAud ? "音频" : "图片"} ${f.name} 超过 ${isAud ? "8MB" : "4MB"} 上限`);
          continue;
        }
        const reader = new FileReader();
        reader.onload = () => {
          const url = typeof reader.result === "string" ? reader.result : "";
          if (!url) return;
          setPendingAttachments((prev) => [
            ...prev.slice(0, 3),
            {
              localId: newId(isAud ? "aud" : "img"),
              name: f.name || (isAud ? "audio.wav" : "pasted-image.png"),
              mediaType: f.type,
              sizeBytes: f.size,
              isImage: isImg,
              previewUrl: isImg ? url : undefined,
              inlineDataUrl: url,
            },
          ]);
        };
        reader.readAsDataURL(f);
      }
    },
    [activeSessionId, handleAuthFailure, showNotice, tokenRef, uiConfig.supportsAudio, uiConfig.uploads],
  );

  const handleRemoveAttachment = useCallback(
    (att: PendingAttachment) => {
      if (att.previewUrl && att.previewUrl.startsWith("blob:")) {
        URL.revokeObjectURL(att.previewUrl);
      }
      setPendingAttachments((prev) => prev.filter((item) => item.localId !== att.localId));
      if (att.workspace?.path) {
        void deleteAttachment(att.workspace.path, tokenRef.current).catch(() => {});
      }
    },
    [tokenRef],
  );

  const handlePaste = (e: ClipboardEvent<HTMLTextAreaElement>) => {
    const items = e.clipboardData?.items;
    if (!items) return;
    const files: File[] = [];
    for (const item of Array.from(items)) {
      if (item.kind === "file" && (uiConfig.uploads?.enabled || item.type.startsWith("image/"))) {
        const f = item.getAsFile();
        if (f) files.push(f);
      }
    }
    if (files.length > 0) {
      e.preventDefault();
      handleAttachFiles(files);
    }
  };

  const handleDragOver = (e: DragEvent<HTMLDivElement>) => {
    if (!e.dataTransfer?.types?.includes("Files")) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = "copy";
    setDragOver(true);
  };

  const handleDragLeave = (e: DragEvent<HTMLDivElement>) => {
    if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
      setDragOver(false);
    }
  };

  const handleDrop = (e: DragEvent<HTMLDivElement>) => {
    setDragOver(false);
    const files = e.dataTransfer?.files;
    if (!files || files.length === 0) return;
    e.preventDefault();
    handleAttachFiles(files);
  };

  const handleTryTool = (tool: ToolSummary) => {
    setInput(`请调用 ${tool.name} 工具并解释结果`);
    textareaRef.current?.focus();
  };

  const handleTrySkill = (skill: SkillSummary) => {
    setInput(`/${skill.name} `);
    textareaRef.current?.focus();
  };

  const tools = uiConfig.tools ?? [];
  const skills = uiConfig.skills ?? [];
  const commands = uiConfig.commands ?? [];
  const contextKeys = Object.keys(context);

  const slashCandidates = useMemo<SlashCandidate[]>(() => {
    if (slashDismissed || !input.startsWith("/") || input.includes(" ")) return [];
    const q = input.toLowerCase();
    const all: SlashCandidate[] = [
      ...commands.map((c) => ({
        cmd: `/${c.name}`,
        argsHint: c.argsHint,
        desc: c.description,
        category: c.category || "扩展指令",
        kind: "command" as const,
        commandKind: c.kind,
      })),
      ...skills.map((s) => ({
        cmd: `/${s.name}`,
        desc: s.description || "调用工作区技能",
        category: "工作区 Skills",
        kind: "skill" as const,
      })),
    ];
    return all.filter((item) => item.cmd.toLowerCase().startsWith(q));
  }, [commands, input, skills, slashDismissed]);

  useEffect(() => {
    setSlashIndex(0);
  }, [input, slashCandidates.length]);

  const handleSelectSlash = useCallback(
    (item: SlashCandidate) => {
      if (item.kind === "command" && item.commandKind === "client") {
        void handleSend(item.cmd);
      } else if (item.kind === "command" && item.commandKind === "action" && !item.argsHint) {
        void handleSend(item.cmd);
      } else {
        setInput(`${item.cmd} `);
        setSlashDismissed(false);
        textareaRef.current?.focus();
      }
    },
    [handleSend],
  );

  const handleKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (slashCandidates.length > 0) {
      if (e.key === "ArrowDown") {
        e.preventDefault();
        setSlashIndex((i) => (i + 1) % slashCandidates.length);
        return;
      }
      if (e.key === "ArrowUp") {
        e.preventDefault();
        setSlashIndex((i) => (i - 1 + slashCandidates.length) % slashCandidates.length);
        return;
      }
      if (e.key === "Tab") {
        e.preventDefault();
        const picked = slashCandidates[slashIndex] ?? slashCandidates[0];
        if (picked) {
          setInput(`${picked.cmd} `);
        }
        return;
      }
      if (e.key === "Escape") {
        e.preventDefault();
        setSlashDismissed(true);
        return;
      }
      if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
        e.preventDefault();
        const picked = slashCandidates[slashIndex] ?? slashCandidates[0];
        if (picked) {
          handleSelectSlash(picked);
          return;
        }
      }
    }

    if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void handleSend();
    }
  };

  const thinkingLabel = useMemo<string | null>(() => {
    if (!isStreaming || pendingInterrupt) return null;
    const last = chat.messages[chat.messages.length - 1];
    if (resuming) {
      const lastParts = last?.parts ?? [];
      const tail = lastParts[lastParts.length - 1];
      const streamingContent =
        tail &&
        (tail.type === "text" || tail.type === "reasoning") &&
        Boolean("text" in tail && tail.text);
      if (!streamingContent) {
        return "已提交审批，正在继续执行…";
      }
    }
    if (!last || last.role === "user") return "正在调度模型与工具…";
    const parts = last.parts ?? [];
    if (parts.length === 0) return "正在生成回复…";
    const tail = parts[parts.length - 1];
    if (tail.type === "dynamic-tool" || tail.type.startsWith("tool-")) {
      const st = (tail as unknown as { state?: string }).state;
      if (st === "output-error") {
        return "工具返回异常，等待模型继续处理…";
      }
      return st === "output-available"
        ? "工具已完成，等待模型继续思考…"
        : "正在执行工具与安全检查…";
    }
    if (tail.type === "step-start") return "正在生成回复…";
    if (tail.type === "text" || tail.type === "reasoning") {
      return "text" in tail && tail.text ? null : "正在生成回复…";
    }
    return null;
  }, [chat.messages, isStreaming, pendingInterrupt, resuming]);

  const maxCtx = contextUsage?.maxContextTokens || uiConfig.maxContextTokens || 256000;
  const usedCtx = contextUsage?.totalTokens ?? 0;
  const pctCtx = contextUsage?.percent ?? 0;
  const meterTone = pctCtx >= 85 ? "is-danger" : pctCtx >= 65 ? "is-warn" : "is-ok";
  const showCtxMeter = chat.messages.length > 0 || usedCtx > 0;
  const hasUploadingAttachments = pendingAttachments.some((a) => a.uploading);
  const uploadsEnabled = Boolean(uiConfig.uploads?.enabled);
  const fileAccept = uploadsEnabled
    ? (uiConfig.uploads?.allowedExtensions?.length
        ? uiConfig.uploads.allowedExtensions.join(",")
        : undefined)
    : uiConfig.supportsAudio
      ? "image/png,image/jpeg,image/gif,image/webp,audio/wav,audio/x-wav,audio/mpeg,audio/mp3"
      : "image/png,image/jpeg,image/gif,image/webp";

  return (
    <AuthTokenContext.Provider value={token}>
    <CompactMetaContext.Provider value={compactMetaById}>
    <ChatActionsContext.Provider value={chatActions}>
    <AssistantRuntimeProvider runtime={runtime}>
      <ToolMetaContext.Provider value={toolDurations}>
        <AutoApprovalContext.Provider value={autoApprovals}>
          <ImageZoomContext.Provider
            value={(src, caption) => setZoomedImage({ src, caption })}
          >
          <div className={`ak-layout ${isEmbedded ? "ak-embedded" : ""}`}>
            <Sidebar
              open={sidebarOpen}
              sessions={sessions}
              activeSessionId={activeSessionId}
              loading={sessionsLoading}
              toolCount={tools.length}
              skillCount={skills.length}
              hasAgentsMD={Boolean(uiConfig.agentsMDPath)}
              hasAuditLogs={uiConfig.hasAuditLogs !== false}
              onNewChat={handleNewChat}
              onSelectSession={(id) => void handleSelectSession(id)}
              onDeleteSession={(id) => void handleDeleteSession(id)}
              onOpenTools={() => {
                setDrawerTab("tools");
                setDrawerOpen(true);
              }}
              onOpenWorkspace={() => {
                setDrawerTab("workspace");
                setDrawerOpen(true);
              }}
              onOpenLogs={() => {
                setDrawerTab("logs");
                setDrawerOpen(true);
              }}
              onClose={() => setSidebarOpen(false)}
            />

            <div className="ak-main">
              <header className="ak-header">
                <div className="ak-header-left">
                  <button
                    type="button"
                    className="ak-ghost-btn"
                    onClick={() => setSidebarOpen((v) => !v)}
                    title={sidebarOpen ? "收起侧边栏" : "展开侧边栏"}
                  >
                    <PanelLeftIcon size={16} />
                  </button>
                  <div className="ak-brand">
                    <span className="ak-brand-mark">
                      <TerminalIcon size={13} />
                    </span>
                    <h1 className="ak-title">{uiConfig.title}</h1>
                  </div>
                  {uiConfig.model && !isNarrow && (
                    <span className="ak-pill ak-pill-mono">{uiConfig.model}</span>
                  )}
                  {contextKeys.length > 0 && (
                    <span className="ak-pill" title={JSON.stringify(context, null, 2)}>
                      {contextKeys.slice(0, 2).join(" · ")}
                    </span>
                  )}
                  {isEmbedded && hasToken && <span className="ak-pill ak-pill-ok">Auth</span>}
                </div>

                <div className="ak-header-right">
                  {showCtxMeter && (
                    <div
                      className={`ak-ctx-meter ${meterTone}`}
                      title={`上下文用量：${usedCtx} / ${maxCtx} tokens（>${Math.round((uiConfig.autoCompactThreshold ?? 0.85) * 100)}% 自动压缩）`}
                    >
                      <span className="ak-ctx-bar">
                        <span
                          className="ak-ctx-fill"
                          style={{ width: `${Math.min(100, pctCtx)}%` }}
                        />
                      </span>
                      <span className="ak-ctx-text">
                        {formatTokens(usedCtx)}/{formatTokens(maxCtx)}
                      </span>
                      <button
                        type="button"
                        className="ak-ctx-compact-btn"
                        disabled={compacting || isStreaming || !canCompact}
                        onClick={() => void handleCompact()}
                        title="压缩上下文 (/compact)"
                      >
                        <MinimizeIcon size={11} />
                        <span>{compacting ? "压缩中" : "压缩"}</span>
                      </button>
                    </div>
                  )}

                  {chat.messages.length > 0 && (
                    <button
                      type="button"
                      className="ak-ghost-btn"
                      onClick={handleExportMarkdown}
                      title="导出当前对话 (/export)"
                    >
                      <DownloadIcon size={15} />
                    </button>
                  )}

                  {uiConfig.hasAuditLogs !== false && (
                    <button
                      type="button"
                      className="ak-ghost-btn"
                      onClick={() => {
                        setDrawerTab("logs");
                        setDrawerOpen(true);
                      }}
                      title="审计日志 (/logs)"
                    >
                      <ActivityIcon size={15} />
                    </button>
                  )}

                  <button
                    type="button"
                    className="ak-ghost-btn"
                    onClick={() => setTheme(theme === "dark" ? "light" : "dark")}
                    title={theme === "dark" ? "切换浅色主题" : "切换深色主题"}
                  >
                    {theme === "dark" ? <SunIcon size={15} /> : <MoonIcon size={15} />}
                  </button>
                </div>
              </header>

              {(authError === "forbidden" || authError === "unauthorized" || (unauthenticated && !hasToken)) && (
                <div className="ak-auth-banner" role="alert">
                  <ShieldIcon size={14} />
                  <span>
                    {authError === "forbidden" ? (
                      "当前账号无权限访问该智能体（403 Forbidden）。"
                    ) : hasToken ? (
                      "认证凭据已失效或被拒绝（401）：正在等待宿主刷新 Token。"
                    ) : (
                      <>
                        当前未携带认证凭据（401）：请通过宿主登录态 Cookie 或 iframe{" "}
                        <code>postMessage</code> 注入 Bearer Token。
                      </>
                    )}
                  </span>
                </div>
              )}

              <ThreadPrimitive.Root className="ak-thread-root">
                <ThreadPrimitive.Viewport className="ak-viewport">
                  <div className="ak-column">
                    <ThreadPrimitive.Empty>
                      <WelcomeView
                        uiConfig={uiConfig}
                        layoutOverride={layoutOverride}
                        isNarrow={isNarrow}
                        onSendPrompt={(prompt) => void handleSend(prompt)}
                        onRunCommand={(cmd) => void handleSend(cmd)}
                      />
                    </ThreadPrimitive.Empty>

                    {pendingAutoCompact &&
                      pendingAutoCompact.sessionId === activeSessionId &&
                      !chat.messages.some((m) => m.role === "system") && (
                        <CompactionSummaryCard
                          messageId={pendingAutoCompact.messageId}
                          content={pendingAutoCompact.summary}
                          beforeTokens={pendingAutoCompact.beforeTokens}
                          afterTokens={pendingAutoCompact.afterTokens}
                        />
                      )}

                    <ThreadPrimitive.Messages
                      components={{
                        UserMessage,
                        AssistantMessage,
                        SystemMessage,
                      }}
                    />

                    {pendingInterrupt && (
                      <InterruptCard
                        interrupt={pendingInterrupt}
                        submitting={resuming}
                        onSubmit={(decisions) => void handleResumeDecisions(decisions)}
                      />
                    )}

                    {thinkingLabel && (
                      <div className="ak-thinking">
                        <span className="ak-thinking-dots" aria-hidden="true">
                          <i />
                          <i />
                          <i />
                        </span>
                        <span>{thinkingLabel}</span>
                      </div>
                    )}
                  </div>
                </ThreadPrimitive.Viewport>

                <ThreadPrimitive.ScrollToBottom
                  className="ak-scroll-bottom"
                  title="回到底部"
                >
                  <ArrowDownIcon size={15} />
                </ThreadPrimitive.ScrollToBottom>

                {(notice || errorMessage) && (
                  <div className="ak-toast-stack">
                    {notice && (
                      <div className="ak-toast ak-toast-ok" role="status">
                        <span>{notice.text}</span>
                        {notice.actionLabel && notice.onAction && (
                          <button
                            type="button"
                            className="ak-toast-action"
                            onClick={() => {
                              notice.onAction?.();
                              setNotice(null);
                            }}
                          >
                            {notice.actionLabel}
                          </button>
                        )}
                        <button
                          type="button"
                          className="ak-toast-close"
                          onClick={() => setNotice(null)}
                        >
                          <XIcon size={14} />
                        </button>
                      </div>
                    )}

                    {errorMessage && (
                      <div className="ak-toast ak-toast-err" role="alert">
                        <AlertCircleIcon size={14} />
                        <span>{errorMessage}</span>
                        <button
                          type="button"
                          className="ak-toast-close"
                          onClick={() => setErrorMessage(null)}
                        >
                          <XIcon size={14} />
                        </button>
                      </div>
                    )}
                  </div>
                )}
              </ThreadPrimitive.Root>

              <div className="ak-composer-wrap">
                <div className="ak-composer-inner">
                  <SlashMenu
                    items={slashCandidates}
                    activeIndex={slashIndex}
                    onHover={setSlashIndex}
                    onSelect={handleSelectSlash}
                  />

                  <div
                    className={`ak-composer ${isStreaming ? "is-streaming" : ""} ${dragOver ? "is-dragover" : ""}`}
                    onDragOver={handleDragOver}
                    onDragLeave={handleDragLeave}
                    onDrop={handleDrop}
                  >
                    {pendingAttachments.length > 0 && (
                      <div className="ak-attach-strip">
                        {pendingAttachments.map((att) => (
                          <div
                            key={att.localId}
                            className={`ak-attach-chip ${att.uploading ? "is-uploading" : ""}`}
                            title={att.workspace?.path || att.name}
                          >
                            {att.uploading ? (
                              <span className="ak-attach-icon">
                                <LoaderIcon size={13} className="ak-spin" />
                              </span>
                            ) : att.isImage && att.previewUrl ? (
                              <img src={att.previewUrl} alt={att.name} />
                            ) : (
                              <span className="ak-attach-icon">
                                <FileIcon size={13} />
                              </span>
                            )}
                            <span className="ak-attach-name">{att.name}</span>
                            <span className="ak-attach-size">{formatFileBytes(att.sizeBytes)}</span>
                            <button
                              type="button"
                              onClick={() => handleRemoveAttachment(att)}
                              title="移除附件"
                            >
                              <XIcon size={12} />
                            </button>
                          </div>
                        ))}
                      </div>
                    )}

                    <textarea
                      ref={textareaRef}
                      className="ak-composer-input"
                      value={input}
                      onChange={(e) => {
                        setInput(e.target.value);
                        setSlashDismissed(false);
                        e.target.style.height = "auto";
                        e.target.style.height = `${Math.min(e.target.scrollHeight, 180)}px`;
                      }}
                      onKeyDown={handleKeyDown}
                      onPaste={handlePaste}
                      placeholder={
                        isStreaming
                          ? "生成中… 直接输入回车可插话，按 Esc 中断"
                          : uploadsEnabled
                            ? "输入问题、拖拽或粘贴文件/图片，或输入 / 调起指令面板…"
                            : "输入问题、粘贴图片，或输入 / 调起指令面板…"
                      }
                      rows={1}
                    />

                    <input
                      ref={fileInputRef}
                      type="file"
                      accept={fileAccept}
                      multiple
                      hidden
                      onChange={(e) => {
                        if (e.target.files) {
                          handleAttachFiles(e.target.files);
                          e.target.value = "";
                        }
                      }}
                    />

                    <div className="ak-composer-bar">
                      <div className="ak-composer-tools">
                        <button
                          type="button"
                          className="ak-chip-btn"
                          onClick={() => fileInputRef.current?.click()}
                          title={uploadsEnabled ? "上传附件到工作区" : "上传图片附件"}
                        >
                          <PaperclipIcon size={13} />
                          {!isNarrow && <span>{uploadsEnabled ? "附件" : "图片"}</span>}
                        </button>
                        <button
                          type="button"
                          className="ak-chip-btn"
                          onClick={() => {
                            setInput("/");
                            setSlashDismissed(false);
                            textareaRef.current?.focus();
                          }}
                          title="打开 / 指令面板"
                        >
                          <CommandIcon size={13} />
                          {!isNarrow && <span>指令</span>}
                        </button>

                        <div
                          className={`ak-mode-switch ${uiConfig.allowApprovalModeOverride ? "" : "is-locked"}`}
                          role="group"
                          aria-label="审批模式"
                          title={
                            uiConfig.allowApprovalModeOverride
                              ? "切换工具执行审批策略（Auto / YOLO / Strict）"
                              : `当前由服务端策略固定为 ${approvalMode.toUpperCase()} 模式`
                          }
                        >
                          {(
                            [
                              { id: "auto", label: "Auto", desc: "旁路模型自动评估风险" },
                              { id: "yolo", label: "YOLO", desc: "自动放行确认工具（表单仍交互）" },
                              { id: "strict", label: "Strict", desc: "高危工具一律人工审批" },
                            ] as const
                          ).map((m) => (
                            <button
                              key={m.id}
                              type="button"
                              disabled={!uiConfig.allowApprovalModeOverride}
                              className={`ak-mode-btn ${approvalMode === m.id ? "is-active" : ""} is-${m.id}`}
                              title={m.desc}
                              onClick={() => {
                                if (!uiConfig.allowApprovalModeOverride) return;
                                approvalModeRef.current = m.id;
                                setApprovalMode(m.id);
                              }}
                            >
                              {m.label}
                            </button>
                          ))}
                        </div>
                      </div>

                      <div className="ak-composer-actions">
                        {isStreaming && (
                          <button
                            type="button"
                            className="ak-stop-circle"
                            onClick={() => {
                              resumeAbortRef.current?.abort();
                              void Promise.resolve(chat.stop()).finally(() => {
                                void refreshSessions();
                              });
                            }}
                            title="中断当前生成 (Esc)"
                          >
                            <SquareStopIcon size={14} />
                          </button>
                        )}
                        <button
                          type="button"
                          className="ak-send-circle"
                          disabled={hasUploadingAttachments || (!input.trim() && pendingAttachments.length === 0)}
                          onClick={() => void handleSend()}
                          title={hasUploadingAttachments ? "附件上传中…" : isStreaming ? "插话发送" : "发送 (Enter)"}
                        >
                          <ArrowUpIcon size={15} />
                        </button>
                      </div>
                    </div>
                  </div>

                  {uiConfig.welcomePage?.footerNote && (
                    <div className="ak-composer-footer">
                      {uiConfig.welcomePage.footerNote}
                    </div>
                  )}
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
              hasAuditLogs={uiConfig.hasAuditLogs !== false}
              token={token}
              onClose={() => setDrawerOpen(false)}
              onTryTool={handleTryTool}
              onTrySkill={handleTrySkill}
            />

            {zoomedImage && (
              <div
                className="ak-modal-backdrop"
                onClick={() => setZoomedImage(null)}
                role="dialog"
                aria-modal="true"
              >
                <div className="ak-zoom-modal" onClick={(e) => e.stopPropagation()}>
                  <div className="ak-zoom-head">
                    <span>{zoomedImage.caption || "图片预览"}</span>
                    <button
                      type="button"
                      className="ak-ghost-btn"
                      onClick={() => setZoomedImage(null)}
                    >
                      <XIcon size={15} />
                    </button>
                  </div>
                  <img
                    src={zoomedImage.src}
                    alt={zoomedImage.caption || "preview"}
                    className="ak-zoom-img"
                  />
                </div>
              </div>
            )}
          </div>
          </ImageZoomContext.Provider>
        </AutoApprovalContext.Provider>
      </ToolMetaContext.Provider>
    </AssistantRuntimeProvider>
    </ChatActionsContext.Provider>
    </CompactMetaContext.Provider>
    </AuthTokenContext.Provider>
  );
}
