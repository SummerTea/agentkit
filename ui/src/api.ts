import type { UIMessage } from "ai";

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

function tryParseJSON(raw: string): unknown {
  try {
    return JSON.parse(raw);
  } catch {
    return raw;
  }
}

/**
 * Converts persisted backend messages into AI SDK UIMessage[] so useChat + assistant-ui
 * render restored conversation history and tool outputs seamlessly.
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
      out.push({
        id: m.id || `u-${out.length}`,
        role: "user",
        parts: [{ type: "text", text: m.content }],
      });
    } else if (m.role === "tool") {
      const toolPart = {
        type: "dynamic-tool",
        toolName: m.toolName || "tool",
        toolCallId: m.toolCallId || m.id || `tc-${pendingParts.length}`,
        state: "output-available",
        input: {},
        output: tryParseJSON(m.content),
      } as unknown as UIMessage["parts"][number];
      pendingParts.push(toolPart);
    } else if (m.role === "assistant") {
      const parts: UIMessage["parts"] = [...pendingParts];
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
