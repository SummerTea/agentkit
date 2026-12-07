import { useEffect, useRef, useState } from "react";

export type HostTheme = "light" | "dark";

export interface HostBridgeState {
  authToken: string | null;
  theme: HostTheme;
  context: Record<string, unknown>;
  isEmbedded: boolean;
}

export interface HostBridgeMessage {
  type: "agentkit:init" | "agentkit:auth" | "agentkit:theme" | "agentkit:context";
  token?: string | null;
  theme?: HostTheme;
  context?: Record<string, unknown>;
}

function detectInitialTheme(): HostTheme {
  const params = new URLSearchParams(window.location.search);
  const q = params.get("theme");
  if (q === "dark" || q === "light") {
    return q;
  }
  if (window.matchMedia?.("(prefers-color-scheme: dark)").matches) {
    return "dark";
  }
  return "light";
}

function resolveAllowedOrigin(): string {
  const params = new URLSearchParams(window.location.search);
  const explicit = params.get("allowedOrigin")?.trim();
  if (explicit) {
    try {
      return new URL(explicit).origin;
    } catch {
      // Fall back to same-origin when malformed.
    }
  }
  return window.location.origin;
}

export function useHostBridge() {
  const isEmbedded = window.parent !== window;
  const [theme, setTheme] = useState<HostTheme>(detectInitialTheme);
  const [context, setContext] = useState<Record<string, unknown>>({});
  const [hasToken, setHasToken] = useState(false);

  const tokenRef = useRef<string | null>(null);
  const contextRef = useRef<Record<string, unknown>>({});

  useEffect(() => {
    document.documentElement.setAttribute("data-theme", theme);
  }, [theme]);

  useEffect(() => {
    const allowedOrigin = resolveAllowedOrigin();

    const onMessage = (event: MessageEvent) => {
      // Strict origin check: only accept postMessage from same-origin or explicitly configured allowedOrigin.
      if (event.origin !== allowedOrigin) {
        return;
      }
      const data = event.data as HostBridgeMessage | null;
      if (!data || typeof data !== "object" || typeof data.type !== "string") {
        return;
      }

      switch (data.type) {
        case "agentkit:init": {
          if (typeof data.token === "string") {
            tokenRef.current = data.token;
            setHasToken(data.token.length > 0);
          } else if (data.token === null) {
            tokenRef.current = null;
            setHasToken(false);
          }
          if (data.theme === "light" || data.theme === "dark") {
            setTheme(data.theme);
          }
          if (data.context && typeof data.context === "object") {
            contextRef.current = data.context;
            setContext(data.context);
          }
          break;
        }
        case "agentkit:auth": {
          const next = typeof data.token === "string" ? data.token : null;
          tokenRef.current = next;
          setHasToken(Boolean(next));
          break;
        }
        case "agentkit:theme": {
          if (data.theme === "light" || data.theme === "dark") {
            setTheme(data.theme);
          }
          break;
        }
        case "agentkit:context": {
          const next = data.context && typeof data.context === "object" ? data.context : {};
          contextRef.current = next;
          setContext(next);
          break;
        }
      }
    };

    window.addEventListener("message", onMessage);
    if (isEmbedded) {
      window.parent.postMessage({ type: "agentkit:ready" }, allowedOrigin);
    }
    return () => window.removeEventListener("message", onMessage);
  }, [isEmbedded]);

  return {
    isEmbedded,
    theme,
    setTheme,
    context,
    hasToken,
    tokenRef,
    contextRef,
  };
}
