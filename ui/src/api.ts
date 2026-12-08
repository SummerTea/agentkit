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

export interface ContextUsage {
  promptTokens?: number;
  completionTokens?: number;
  totalTokens: number;
  maxContextTokens: number;
  percent: number;
  source?: string;
}

export interface UIConfig {
  title: string;
  welcome: string;
  suggestions?: string[];
  disableUI?: boolean;
  maxContextTokens?: number;
  autoCompactThreshold?: number;
  agentsMDPath?: string;
  agentsMDPreview?: string;
  tools?: ToolSummary[];
  skills?: SkillSummary[];
}

export interface StoredMessage {
  id: string;
  role: "user" | "assistant" | "tool" | string;
  content: string;
  toolCallId?: string;
  toolName?: string;
  createdAt: string;
}

export interface SessionSummary {
  id: string;
  actorId: string;
  title?: string;
  createdAt: string;
  updatedAt: string;
  messages?: StoredMessage[];
  contextUsage?: ContextUsage;
}

export interface CompactResponse {
  compacted: boolean;
  beforeTokens: number;
  afterTokens: number;
  session: SessionSummary;
}

export interface ToolCallItem {
  id: string;
  name: string;
  argsText: string;
  result?: string;
  status: "running" | "complete" | "error";
}

export interface ChatMessage {
  id: string;
  role: "user" | "assistant";
  content: string;
  toolCalls?: ToolCallItem[];
  interrupted?: boolean;
  createdAt?: string;
}

export interface AgUiEvent {
  type: string;
  threadId?: string;
  runId?: string;
  messageId?: string;
  role?: string;
  delta?: string;
  toolCallId?: string;
  toolCallName?: string;
  parentMessageId?: string;
  content?: string;
  message?: string;
  code?: string;
  usage?: ContextUsage;
  name?: string;
  value?: Record<string, unknown>;
}

function authHeaders(token: string | null): Record<string, string> {
  const headers: Record<string, string> = {};
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  return headers;
}

export async function fetchConfig(token: string | null): Promise<UIConfig> {
  const res = await fetch("./api/config", {
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (!res.ok) {
    throw new Error(`Failed to load config (${res.status})`);
  }
  return res.json();
}

export async function fetchSessions(token: string | null): Promise<SessionSummary[]> {
  const res = await fetch("./api/sessions", {
    credentials: "same-origin",
    headers: authHeaders(token),
  });
  if (res.status === 401) {
    return [];
  }
  if (!res.ok) {
    throw new Error(`Failed to load sessions (${res.status})`);
  }
  const data = await res.json();
  return Array.isArray(data) ? data : [];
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
    throw new Error(`Failed to load session (${res.status})`);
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
    let errText = `压缩失败 (${res.status})`;
    try {
      const data = await res.json();
      if (data?.error) errText = data.error;
    } catch {
      // ignore
    }
    throw new Error(errText);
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
    throw new Error(`Failed to delete session (${res.status})`);
  }
}

export function hydrateStoredMessages(stored: StoredMessage[] = []): ChatMessage[] {
  const out: ChatMessage[] = [];
  let pendingTools: ToolCallItem[] = [];

  for (const m of stored) {
    if (m.role === "user") {
      if (pendingTools.length > 0) {
        out.push({
          id: `hist-asst-${m.id}`,
          role: "assistant",
          content: "",
          toolCalls: pendingTools,
        });
        pendingTools = [];
      }
      out.push({
        id: m.id || `u-${out.length}`,
        role: "user",
        content: m.content,
        createdAt: m.createdAt,
      });
    } else if (m.role === "tool") {
      pendingTools.push({
        id: m.toolCallId || m.id || `tc-${pendingTools.length}`,
        name: m.toolName || "tool",
        argsText: "",
        result: m.content,
        status: "complete",
      });
    } else if (m.role === "assistant") {
      out.push({
        id: m.id || `a-${out.length}`,
        role: "assistant",
        content: m.content,
        toolCalls: pendingTools.length > 0 ? pendingTools : undefined,
        createdAt: m.createdAt,
      });
      pendingTools = [];
    }
  }

  if (pendingTools.length > 0) {
    out.push({
      id: `hist-tools-tail`,
      role: "assistant",
      content: "",
      toolCalls: pendingTools,
    });
  }
  return out;
}

export interface StreamRunParams {
  threadId: string;
  runId: string;
  messages: ChatMessage[];
  token: string | null;
  hostContext: Record<string, unknown>;
  signal: AbortSignal;
  onEvent: (ev: AgUiEvent) => void;
}

export async function streamAgUiRun({
  threadId,
  runId,
  messages,
  token,
  hostContext,
  signal,
  onEvent,
}: StreamRunParams): Promise<void> {
  const wireMessages = messages.map((m) => ({
    id: m.id,
    role: m.role,
    content: m.content,
  }));

  const hasCtx = Object.keys(hostContext).length > 0;
  const payload = {
    threadId,
    runId,
    messages: wireMessages,
    context: hasCtx
      ? [{ description: "hostContext", value: JSON.stringify(hostContext) }]
      : [],
    forwardedProps: hasCtx ? { pageContext: hostContext } : {},
  };

  const res = await fetch("./api/agui", {
    method: "POST",
    credentials: "same-origin",
    headers: {
      ...authHeaders(token),
      "Content-Type": "application/json",
      Accept: "text/event-stream",
    },
    body: JSON.stringify(payload),
    signal,
  });

  if (!res.ok) {
    let errText = `HTTP ${res.status}`;
    try {
      const data = await res.json();
      if (data?.error) {
        errText = `${data.error} (${res.status})`;
      }
    } catch {
      // ignore non-JSON error
    }
    throw new Error(errText);
  }

  if (!res.body) {
    throw new Error("Empty SSE response stream");
  }

  const reader = res.body.getReader();
  const decoder = new TextDecoder("utf-8");
  let buffer = "";

  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) {
        break;
      }
      buffer += decoder.decode(value, { stream: true });

      const frames = buffer.split(/\r?\n\r?\n/);
      buffer = frames.pop() ?? "";

      for (const frame of frames) {
        const lines = frame.split(/\r?\n/);
        for (const line of lines) {
          if (!line.startsWith("data:")) {
            continue;
          }
          const raw = line.slice(5).trim();
          if (!raw) {
            continue;
          }
          try {
            const ev = JSON.parse(raw) as AgUiEvent;
            onEvent(ev);
          } catch {
            // Skip malformed frame
          }
        }
      }
    }
  } finally {
    reader.releaseLock();
  }
}
