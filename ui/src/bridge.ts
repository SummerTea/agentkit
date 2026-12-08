import { useCallback, useEffect, useRef, useState } from "react";

export type HostTheme = "light" | "dark";
export type HostLayout = "console" | "centered" | "compact";

export interface HostBridgeMessage {
  type:
    | "agentkit:init"
    | "agentkit:auth"
    | "agentkit:theme"
    | "agentkit:context"
    | "agentkit:layout";
  token?: string | null;
  theme?: HostTheme;
  cssVars?: Record<string, string>;
  customCSS?: string;
  context?: Record<string, unknown>;
  layout?: HostLayout;
  sidebarOpen?: boolean;
}

function detectInitialTheme(): { theme: HostTheme; explicit: boolean } {
  const params = new URLSearchParams(window.location.search);
  const q = params.get("theme");
  if (q === "dark" || q === "light") {
    return { theme: q, explicit: true };
  }
  if (window.matchMedia?.("(prefers-color-scheme: dark)").matches) {
    return { theme: "dark", explicit: false };
  }
  return { theme: "light", explicit: false };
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
  const initial = detectInitialTheme();

  const [theme, setThemeState] = useState<HostTheme>(initial.theme);
  const explicitThemeRef = useRef<boolean>(initial.explicit);
  const [context, setContext] = useState<Record<string, unknown>>({});
  const [hasToken, setHasToken] = useState(false);
  const [layoutOverride, setLayoutOverride] = useState<HostLayout | null>(null);
  const [sidebarOverride, setSidebarOverride] = useState<boolean | null>(null);

  const tokenRef = useRef<string | null>(null);
  const contextRef = useRef<Record<string, unknown>>({});
  const appliedCssVarKeysRef = useRef<string[]>([]);

  useEffect(() => {
    document.documentElement.setAttribute("data-theme", theme);
  }, [theme]);

  const setTheme = useCallback((next: HostTheme) => {
    explicitThemeRef.current = true;
    setThemeState(next);
  }, []);

  const applyDefaultMode = useCallback((mode?: string) => {
    if (explicitThemeRef.current) return;
    if (mode === "dark" || mode === "light") {
      setThemeState(mode);
    } else if (mode === "system") {
      const dark = window.matchMedia?.("(prefers-color-scheme: dark)").matches;
      setThemeState(dark ? "dark" : "light");
    }
  }, []);

  const applyCssOverrides = useCallback(
    (cssVars?: Record<string, string>, customCSS?: string) => {
      if (cssVars !== undefined) {
        const rootStyle = document.documentElement.style;
        for (const prevKey of appliedCssVarKeysRef.current) {
          rootStyle.removeProperty(prevKey);
        }
        const nextKeys: string[] = [];
        for (const [k, v] of Object.entries(cssVars)) {
          if (k.startsWith("--") && typeof v === "string" && v.trim() !== "") {
            rootStyle.setProperty(k, v);
            nextKeys.push(k);
          }
        }
        appliedCssVarKeysRef.current = nextKeys;
      }

      if (customCSS !== undefined) {
        const styleId = "ak-bridge-css";
        let el = document.getElementById(styleId) as HTMLStyleElement | null;
        if (!customCSS.trim()) {
          el?.remove();
        } else {
          if (!el) {
            el = document.createElement("style");
            el.id = styleId;
            document.head.appendChild(el);
          }
          el.textContent = customCSS;
        }
      }
    },
    [],
  );

  const allowedOriginRef = useRef<string>(resolveAllowedOrigin());

  useEffect(() => {
    const allowedOrigin = allowedOriginRef.current;

    const onMessage = (event: MessageEvent) => {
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
          if (data.cssVars !== undefined || data.customCSS !== undefined) {
            applyCssOverrides(data.cssVars, data.customCSS);
          }
          if (data.context && typeof data.context === "object") {
            contextRef.current = data.context;
            setContext(data.context);
          }
          if (data.layout === "console" || data.layout === "centered" || data.layout === "compact") {
            setLayoutOverride(data.layout);
          }
          if (typeof data.sidebarOpen === "boolean") {
            setSidebarOverride(data.sidebarOpen);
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
          if (data.cssVars !== undefined || data.customCSS !== undefined) {
            applyCssOverrides(data.cssVars, data.customCSS);
          }
          break;
        }
        case "agentkit:context": {
          const next = data.context && typeof data.context === "object" ? data.context : {};
          contextRef.current = next;
          setContext(next);
          break;
        }
        case "agentkit:layout": {
          if (data.layout === "console" || data.layout === "centered" || data.layout === "compact") {
            setLayoutOverride(data.layout);
          }
          if (typeof data.sidebarOpen === "boolean") {
            setSidebarOverride(data.sidebarOpen);
          }
          break;
        }
      }
    };

    window.addEventListener("message", onMessage);
    if (isEmbedded) {
      window.parent.postMessage({ type: "agentkit:ready" }, allowedOrigin);
    }
    return () => window.removeEventListener("message", onMessage);
  }, [applyCssOverrides, isEmbedded, setTheme]);

  const postHostAction = useCallback(
    (action: string, payload?: unknown) => {
      if (!isEmbedded || !action) return;
      window.parent.postMessage(
        { type: "agentkit:action", action, payload },
        allowedOriginRef.current,
      );
    },
    [isEmbedded],
  );

  return {
    isEmbedded,
    theme,
    setTheme,
    applyDefaultMode,
    context,
    hasToken,
    tokenRef,
    contextRef,
    layoutOverride,
    sidebarOverride,
    postHostAction,
  };
}
