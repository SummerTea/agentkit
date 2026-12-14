import type { UIMessage } from "ai";

export type ApprovalMode = "auto" | "yolo" | "strict";

export interface FormField {
  name: string;
  label: string;
  type: "text" | "textarea" | "number" | "boolean" | "select" | "multiselect" | string;
  description?: string;
  placeholder?: string;
  required?: boolean;
  options?: string[];
  default?: unknown;
}

export interface FormSpec {
  title: string;
  description?: string;
  submitLabel?: string;
  cancelLabel?: string;
  fields: FormField[];
}

export interface InterruptRequest {
  interruptId: string;
  kind: "approval" | "form" | string;
  toolCallId?: string;
  toolName: string;
  toolDesc?: string;
  arguments?: string;
  reason?: string;
  riskLevel?: string;
  form?: FormSpec;
}

export interface InterruptedResult {
  checkpointId: string;
  requests: InterruptRequest[];
}

export interface AutoApprovalInfo {
  toolCallId: string;
  toolName: string;
  mode: string;
  riskLevel?: string;
  reason?: string;
}

export interface ResumeDecisionPayload {
  approved: boolean;
  comment?: string;
  formData?: Record<string, unknown>;
}

export interface ResumeRequest {
  sessionId: string;
  checkpointId: string;
  approvalMode?: ApprovalMode;
  decisions: Record<string, ResumeDecisionPayload>;
}

export interface ToolSummary {
  name: string;
  description: string;
  readOnly: boolean;
  requireConfirm: boolean;
}

export interface SkillSummary {
  name: string;
  description: string;
  path: string;
  references?: string[];
}

export interface CommandSummary {
  name: string;
  aliases?: string[];
  category?: string;
  argsHint?: string;
  description: string;
  kind: "prompt" | "action" | "client" | string;
}

export interface CommandResult {
  markdown?: string;
  notice?: string;
  prompt?: string;
  clientAction?: string;
}

export interface ThemeConfig {
  defaultMode?: "light" | "dark" | "system" | string;
  accentColor?: string;
  surfaceBg?: string;
  sidebarBg?: string;
  tokens?: Record<string, string>;
  darkTokens?: Record<string, string>;
}

export interface WelcomeCard {
  category?: string;
  icon?: string;
  title: string;
  description?: string;
  prompt?: string;
  command?: string;
}

export interface WelcomeConfig {
  layout?: "console" | "centered" | "compact" | string;
  badge?: string;
  logoUrl?: string;
  logoSvg?: string;
  title?: string;
  subtitle?: string;
  cards?: WelcomeCard[];
  footerNote?: string;
}

export interface ContextUsage {
  promptTokens?: number;
  completionTokens?: number;
  totalTokens: number;
  maxContextTokens: number;
  percent: number;
  source?: string;
}

export interface UploadConfig {
  enabled: boolean;
  dir?: string;
  maxFileBytes?: number;
  maxFilesPerRequest?: number;
  allowedExtensions?: string[];
}

export interface WorkspaceAttachment {
  id: string;
  name: string;
  path: string;
  mediaType: string;
  kind?: "image" | "audio" | "file" | string;
  sizeBytes: number;
  durationMs?: number;
  transcript?: string;
  isImage: boolean;
  url?: string;
  uploadedAt?: string;
}

export interface StoredAttachment {
  id?: string;
  path: string;
  name?: string;
  mediaType?: string;
  kind?: "image" | "audio" | "file" | string;
  sizeBytes?: number;
  durationMs?: number;
  transcript?: string;
  url?: string;
}

export interface UIConfig {
  title: string;
  welcome: string;
  suggestions?: string[];
  disableUI?: boolean;
  model?: string;
  supportsVision?: boolean;
  supportsAudio?: boolean;
  theme?: ThemeConfig;
  welcomePage?: WelcomeConfig;
  hasCustomCSS?: boolean;
  hasAuditLogs?: boolean;
  maxContextTokens?: number;
  autoCompactThreshold?: number;
  approvalMode?: ApprovalMode | string;
  allowApprovalModeOverride?: boolean;
  workspaceRoot?: string;
  skillPromptMode?: string;
  agentsMDPath?: string;
  agentsMDPreview?: string;
  uploads?: UploadConfig;
  tools?: ToolSummary[];
  skills?: SkillSummary[];
  commands?: CommandSummary[];
}

export interface StoredMessage {
  id: string;
  seq?: number;
  role: "user" | "assistant" | "tool" | string;
  content: string;
  reasoning?: string;
  attachments?: StoredAttachment[];
  toolCallId?: string;
  toolName?: string;
  toolArgs?: string;
  createdAt: string;
}

export interface SessionSummary {
  id: string;
  actorId: string;
  title?: string;
  model?: string;
  totalTokens?: number;
  createdAt: string;
  updatedAt: string;
  messages?: StoredMessage[];
  attachments?: WorkspaceAttachment[];
  contextUsage?: ContextUsage;
  pendingInterrupt?: InterruptedResult;
}

export interface AuditLogEntry {
  id?: string;
  timestamp: string;
  sessionId?: string;
  runId?: string;
  actor: {
    id: string;
    name?: string;
    roles?: string[];
  };
  action: string;
  toolName?: string;
  toolArgs?: string;
  model?: string;
  promptTokens?: number;
  completionTokens?: number;
  totalTokens?: number;
  status: string;
  durationMs: number;
  error?: string;
}

export interface CompactResponse {
  compacted: boolean;
  beforeTokens: number;
  afterTokens: number;
  summary?: string;
  messageId?: string;
  session: SessionSummary;
}

export interface SessionsResult {
  sessions: SessionSummary[];
  unauthenticated: boolean;
  authStatus?: 401 | 403;
}

export class APIError extends Error {
  status: number;
  body?: unknown;

  constructor(message: string, status: number, body?: unknown) {
    super(message);
    this.name = "APIError";
    this.status = status;
    this.body = body;
  }
}

async function throwAPIError(res: Response, fallbackMessage: string): Promise<never> {
  let errText = `${fallbackMessage} (${res.status})`;
  let body: unknown;
  try {
    body = await res.json();
    if (body && typeof body === "object" && "error" in body && typeof (body as { error?: unknown }).error === "string") {
      errText = (body as { error: string }).error;
    }
  } catch {
    // ignore non-JSON body
  }
  throw new APIError(errText, res.status, body);
}

function authHeaders(token: string | null): Record<string, string> {
  const headers: Record<string, string> = {};
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  return headers;
}

export async function fetchConfig(
  token: string | null,
  context?: Record<string, unknown>,
): Promise<UIConfig> {
  let url = "./api/config";
  if (context && Object.keys(context).length > 0) {
    url += `?context=${encodeURIComponent(JSON.stringify(context))}`;
  }
  const res = await fetch(url, {
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok) {
    await throwAPIError(res, "Failed to load config");
  }
  return res.json();
}

export async function fetchSessions(token: string | null): Promise<SessionsResult> {
  const res = await fetch("./api/sessions", {
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (res.status === 401 || res.status === 403) {
    return { sessions: [], unauthenticated: true, authStatus: res.status };
  }
  if (!res.ok) {
    await throwAPIError(res, "Failed to load sessions");
  }
  const data = await res.json();
  return { sessions: Array.isArray(data) ? data : [], unauthenticated: false };
}

export async function fetchSessionDetail(
  id: string,
  token: string | null,
): Promise<SessionSummary> {
  const res = await fetch(`./api/sessions/${encodeURIComponent(id)}`, {
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok) {
    await throwAPIError(res, "Failed to load session");
  }
  return res.json();
}

export async function compactSessionById(
  id: string,
  token: string | null,
): Promise<CompactResponse> {
  const res = await fetch(`./api/sessions/${encodeURIComponent(id)}/compact`, {
    method: "POST",
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok) {
    await throwAPIError(res, "压缩失败");
  }
  return res.json();
}

export async function deleteSessionById(id: string, token: string | null): Promise<void> {
  const res = await fetch(`./api/sessions/${encodeURIComponent(id)}`, {
    method: "DELETE",
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok && res.status !== 204) {
    await throwAPIError(res, "Failed to delete session");
  }
}

export function encodeUploadPath(relPath: string): string {
  return relPath
    .split("/")
    .filter((seg) => seg.length > 0)
    .map((seg) => encodeURIComponent(seg))
    .join("/");
}

export async function uploadAttachments(
  files: File[],
  sessionId: string,
  token: string | null,
): Promise<WorkspaceAttachment[]> {
  const form = new FormData();
  if (sessionId) {
    form.append("sessionId", sessionId);
  }
  for (const file of files) {
    form.append("files", file, file.name);
  }
  const res = await fetch("./api/uploads", {
    method: "POST",
    credentials: "same-origin",
    headers: authHeaders(token),
    body: form,
  });
  if (!res.ok) {
    await throwAPIError(res, "附件上传失败");
  }
  const data = await res.json();
  return Array.isArray(data?.attachments) ? data.attachments : [];
}

export async function deleteAttachment(relPath: string, token: string | null): Promise<void> {
  const encoded = encodeUploadPath(relPath);
  if (!encoded) return;
  const res = await fetch(`./api/uploads/${encoded}`, {
    method: "DELETE",
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok && res.status !== 204 && res.status !== 404) {
    await throwAPIError(res, "Failed to delete attachment");
  }
}

export async function executeCommand(
  name: string,
  payload: { args?: string; sessionId?: string; pageContext?: Record<string, unknown> },
  token: string | null,
): Promise<CommandResult> {
  const res = await fetch(`./api/commands/${encodeURIComponent(name)}`, {
    method: "POST",
    credentials: "same-origin",
    headers: {
      "Content-Type": "application/json",
      ...authHeaders(token),
    },
    body: JSON.stringify(payload),
  });
  if (!res.ok) {
    await throwAPIError(res, "指令执行失败");
  }
  return res.json();
}

export async function fetchAuditLogs(
  params: { sessionId?: string; action?: string; limit?: number; scope?: "all" | "self" },
  token: string | null,
): Promise<AuditLogEntry[]> {
  const qs = new URLSearchParams();
  if (params.sessionId) qs.set("sessionId", params.sessionId);
  if (params.action) qs.set("action", params.action);
  if (params.limit) qs.set("limit", String(params.limit));
  if (params.scope === "all") qs.set("scope", "all");
  const query = qs.toString();
  const res = await fetch(`./api/logs${query ? `?${query}` : ""}`, {
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok) {
    await throwAPIError(res, "日志加载失败");
  }
  const data = await res.json();
  return Array.isArray(data) ? data : [];
}

export interface ResumeStreamChunk {
  type: string;
  id?: string;
  messageId?: string;
  delta?: string;
  toolCallId?: string;
  toolName?: string;
  input?: unknown;
  output?: unknown;
  errorText?: string;
  finishReason?: string;
  data?: unknown;
}

export async function streamResume(
  req: ResumeRequest,
  token: string | null,
  onChunk: (chunk: ResumeStreamChunk) => void,
  signal?: AbortSignal,
  onOpen?: () => void,
): Promise<void> {
  const res = await fetch("./api/chat/resume", {
    method: "POST",
    credentials: "same-origin",
    headers: {
      "Content-Type": "application/json",
      ...authHeaders(token),
    },
    body: JSON.stringify(req),
    signal,
  });
  if (!res.ok) {
    await throwAPIError(res, "恢复执行失败");
  }
  onOpen?.();
  if (!res.body) {
    return;
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";

  const processLine = (rawLine: string) => {
    const line = rawLine.trimEnd();
    if (!line.startsWith("data: ")) return;
    const payload = line.slice(6).trim();
    if (!payload || payload === "[DONE]") return;
    try {
      const parsed = JSON.parse(payload) as ResumeStreamChunk;
      if (parsed && typeof parsed.type === "string") {
        onChunk(parsed);
      }
    } catch {
      // ignore malformed chunk
    }
  };

  while (true) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    let nlIdx = buffer.indexOf("\n");
    while (nlIdx >= 0) {
      const line = buffer.slice(0, nlIdx);
      buffer = buffer.slice(nlIdx + 1);
      processLine(line);
      nlIdx = buffer.indexOf("\n");
    }
  }
  if (buffer.trim()) {
    processLine(buffer);
  }
}

function tryParseJSON(raw: string): unknown {
  try {
    return JSON.parse(raw);
  } catch {
    return raw;
  }
}

function formatAttachmentRelativeURL(relPath?: string): string {
  if (!relPath) return "";
  const cleaned = relPath.replace(/\\/g, "/").replace(/^\/+/, "");
  if (!cleaned) return "";
  return "./api/uploads/" + cleaned.split("/").map(encodeURIComponent).join("/");
}

export function isCompactionStoredMessage(m: StoredMessage): boolean {
  if (m.role !== "assistant") return false;
  if (m.id && m.id.startsWith("compact-")) return true;
  const trimmed = (m.content || "").trimStart();
  return (
    trimmed.startsWith("### 上下文已压缩摘要") ||
    trimmed.startsWith("### 上下文已自动压缩摘要")
  );
}

/**
 * Converts persisted backend messages into AI SDK UIMessage[] so useChat + assistant-ui
 * render restored conversation history, reasoning blocks, and tool arguments/outputs seamlessly.
 */
export function hydrateToUIMessages(stored: StoredMessage[] = []): UIMessage[] {
  const out: UIMessage[] = [];
  let pendingParts: UIMessage["parts"] = [];

  for (const m of stored) {
    if (m.role === "user") {
      if (pendingParts.length > 0) {
        out.push({
          id: `hist-asst-${m.id}`,
          role: "assistant",
          parts: pendingParts,
        });
        pendingParts = [];
      }
      const userParts: UIMessage["parts"] = [];
      if (Array.isArray(m.attachments)) {
        for (const att of m.attachments) {
          const url = att.url || formatAttachmentRelativeURL(att.path);
          if (!url) continue;
          const mediaType =
            att.mediaType ||
            (att.kind === "image"
              ? "image/png"
              : att.kind === "audio"
                ? "audio/mpeg"
                : "application/octet-stream");
          const filename = att.name || att.path.split("/").pop() || "attachment";
          userParts.push({
            type: "file",
            mediaType,
            filename,
            url,
          } as UIMessage["parts"][number]);
        }
      }
      if (m.content || userParts.length === 0) {
        userParts.push({ type: "text", text: m.content || "" });
      }
      out.push({
        id: m.id || `u-${out.length}`,
        role: "user",
        parts: userParts,
      });
    } else if (m.role === "tool") {
      const parsedInput = m.toolArgs ? tryParseJSON(m.toolArgs) : {};
      const parsedOutput = tryParseJSON(m.content);
      const isToolError =
        parsedOutput !== null &&
        typeof parsedOutput === "object" &&
        !Array.isArray(parsedOutput) &&
        (parsedOutput as Record<string, unknown>).ok === false &&
        typeof (parsedOutput as Record<string, unknown>).error === "string";
      const toolPart = (
        isToolError
          ? {
              type: "dynamic-tool",
              toolName: m.toolName || "tool",
              toolCallId: m.toolCallId || m.id || `tc-${pendingParts.length}`,
              state: "output-error",
              input: parsedInput && typeof parsedInput === "object" ? parsedInput : {},
              errorText: String((parsedOutput as Record<string, unknown>).error),
            }
          : {
              type: "dynamic-tool",
              toolName: m.toolName || "tool",
              toolCallId: m.toolCallId || m.id || `tc-${pendingParts.length}`,
              state: "output-available",
              input: parsedInput && typeof parsedInput === "object" ? parsedInput : {},
              output: parsedOutput,
            }
      ) as unknown as UIMessage["parts"][number];
      pendingParts.push(toolPart);
    } else if (isCompactionStoredMessage(m)) {
      if (pendingParts.length > 0) {
        out.push({
          id: `hist-asst-${m.id || out.length}`,
          role: "assistant",
          parts: pendingParts,
        });
        pendingParts = [];
      }
      out.push({
        id: m.id || `compact-${out.length}`,
        role: "system",
        parts: [{ type: "text", text: m.content || "" }],
      });
    } else if (m.role === "assistant") {
      const parts: UIMessage["parts"] = [...pendingParts];
      if (m.reasoning) {
        parts.push({ type: "reasoning", text: m.reasoning } as UIMessage["parts"][number]);
      }
      if (m.content) {
        parts.push({ type: "text", text: m.content });
      }
      out.push({
        id: m.id || `a-${out.length}`,
        role: "assistant",
        parts,
      });
      pendingParts = [];
    }
  }

  if (pendingParts.length > 0) {
    out.push({
      id: "hist-tools-tail",
      role: "assistant",
      parts: pendingParts,
    });
  }
  return out;
}
