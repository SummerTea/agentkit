package server

import (
	"io"
	"net/http"
)

const embedWidgetJS = `(function (global) {
  "use strict";
  if (global.AgentKit && global.AgentKit.__version) {
    return;
  }

  var scriptEl = document.currentScript;
  var detectedBase = "";
  if (scriptEl && scriptEl.src) {
    try {
      var su = new URL(scriptEl.src, global.location.href);
      detectedBase = su.origin + su.pathname.replace(/\/embed\.js$/i, "");
    } catch (_) {}
  }

  function trimTrailingSlash(s) {
    return String(s || "").replace(/\/+$/, "");
  }

  function injectStyles() {
    var styleId = "akw-widget-styles";
    if (document.getElementById(styleId)) return;
    var css = [
      ".akw-trigger{position:fixed;right:20px;bottom:20px;z-index:2147483000;display:inline-flex;align-items:center;gap:8px;padding:9px 14px;border-radius:999px;border:1px solid rgba(148,163,184,0.28);background:#0f172a;color:#f8fafc;font:500 13px/1 -apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC',sans-serif;cursor:pointer;box-shadow:0 10px 25px rgba(15,23,42,0.28);transition:transform .16s ease,background-color .16s ease;}",
      ".akw-trigger:hover{background:#1e293b;transform:translateY(-1px);}",
      ".akw-trigger.is-left{right:auto;left:20px;}",
      ".akw-trigger.is-hidden{opacity:0;pointer-events:none;transform:scale(.94);}",
      ".akw-dot{width:8px;height:8px;border-radius:999px;background:#3b82f6;box-shadow:0 0 0 3px rgba(59,130,246,0.22);}",
      ".akw-backdrop{position:fixed;inset:0;z-index:2147483001;background:rgba(15,23,42,0.32);backdrop-filter:blur(2px);opacity:0;pointer-events:none;transition:opacity .18s ease;}",
      ".akw-backdrop.is-open{opacity:1;pointer-events:auto;}",
      ".akw-drawer{position:fixed;top:0;right:0;bottom:0;z-index:2147483002;width:440px;max-width:100vw;background:#f8fafc;border-left:1px solid rgba(15,23,42,0.14);box-shadow:-16px 0 40px rgba(15,23,42,0.22);display:flex;flex-direction:column;transform:translateX(100%);transition:transform .2s cubic-bezier(.16,1,.3,1);}",
      ".akw-drawer.is-left{right:auto;left:0;border-left:none;border-right:1px solid rgba(15,23,42,0.14);transform:translateX(-100%);}",
      ".akw-drawer.is-open{transform:translateX(0);}",
      ".akw-drawer-bar{height:40px;display:flex;align-items:center;justify-content:space-between;padding:0 12px;background:#0f172a;color:#e2e8f0;font:600 12.5px/1 -apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,'PingFang SC',sans-serif;flex-shrink:0;}",
      ".akw-drawer-title{display:inline-flex;align-items:center;gap:8px;}",
      ".akw-close-btn{border:none;background:transparent;color:#94a3b8;font-size:18px;line-height:1;padding:4px 6px;cursor:pointer;border-radius:4px;}",
      ".akw-close-btn:hover{color:#ffffff;background:rgba(255,255,255,0.1);}",
      ".akw-frame{width:100%;height:100%;flex:1;border:none;display:block;background:#f8fafc;}"
    ].join("\n");
    var el = document.createElement("style");
    el.id = styleId;
    el.textContent = css;
    (document.head || document.documentElement).appendChild(el);
  }

  function createFrameController(mountEl, opts) {
    var rawBase = trimTrailingSlash((opts && opts.baseUrl) || detectedBase || "/_agent");
    var targetOrigin = global.location.origin;
    try {
      targetOrigin = new URL(rawBase + "/", global.location.href).origin;
    } catch (_) {}

    var defaultLayout = opts && opts._inline ? "console" : "compact";
    var defaultSidebar = opts && typeof opts.sidebarOpen === "boolean" ? opts.sidebarOpen : Boolean(opts && opts._inline);
    var state = {
      token: opts && opts.token ? opts.token : null,
      theme: opts && opts.theme ? opts.theme : undefined,
      cssVars: opts && opts.cssVars ? opts.cssVars : undefined,
      customCSS: opts && opts.customCSS ? opts.customCSS : undefined,
      context: opts && opts.context ? opts.context : undefined,
      layout: opts && opts.layout ? opts.layout : defaultLayout,
      sidebarOpen: defaultSidebar
    };

    var iframe = document.createElement("iframe");
    iframe.className = "akw-frame";
    iframe.allow = "clipboard-read; clipboard-write";
    var qs = new URLSearchParams();
    qs.set("allowedOrigin", global.location.origin);
    if (state.theme === "dark" || state.theme === "light") {
      qs.set("theme", state.theme);
    }
    if (state.layout) {
      qs.set("layout", state.layout);
    }
    qs.set("sidebar", state.sidebarOpen ? "1" : "0");
    iframe.src = rawBase + "/?" + qs.toString();
    mountEl.appendChild(iframe);

    var ready = false;
    function postToFrame(payload) {
      if (!iframe.contentWindow) return;
      iframe.contentWindow.postMessage(payload, targetOrigin);
    }

    function sendInit() {
      postToFrame({
        type: "agentkit:init",
        token: state.token,
        theme: state.theme,
        cssVars: state.cssVars,
        customCSS: state.customCSS,
        context: state.context,
        layout: state.layout,
        sidebarOpen: state.sidebarOpen
      });
    }

    function onMessage(ev) {
      if (ev.origin !== targetOrigin || ev.source !== iframe.contentWindow) return;
      var msg = ev.data;
      if (!msg || typeof msg !== "object") return;
      if (msg.type === "agentkit:ready") {
        ready = true;
        sendInit();
      } else if (msg.type === "agentkit:action" && opts && typeof opts.onAction === "function") {
        opts.onAction(msg.action, msg.payload);
      } else if (msg.type === "agentkit:unauthorized" && opts && typeof opts.onUnauthorized === "function") {
        opts.onUnauthorized(msg.payload);
      } else if (msg.type === "agentkit:forbidden" && opts && typeof opts.onForbidden === "function") {
        opts.onForbidden(msg.payload);
      }
    }
    global.addEventListener("message", onMessage);

    return {
      iframe: iframe,
      setToken: function (token) {
        state.token = token || null;
        if (ready) postToFrame({ type: "agentkit:auth", token: state.token });
      },
      setTheme: function (theme, cssVars, customCSS) {
        if (theme) state.theme = theme;
        if (cssVars !== undefined) state.cssVars = cssVars;
        if (customCSS !== undefined) state.customCSS = customCSS;
        if (ready) {
          postToFrame({
            type: "agentkit:theme",
            theme: theme,
            cssVars: cssVars,
            customCSS: customCSS
          });
        }
      },
      setContext: function (ctx) {
        state.context = ctx || {};
        if (ready) postToFrame({ type: "agentkit:context", context: state.context });
      },
      setLayout: function (layout, sidebarOpen) {
        if (layout) state.layout = layout;
        if (typeof sidebarOpen === "boolean") state.sidebarOpen = sidebarOpen;
        if (ready) {
          postToFrame({
            type: "agentkit:layout",
            layout: layout,
            sidebarOpen: sidebarOpen
          });
        }
      },
      resetSession: function () {
        if (ready) postToFrame({ type: "agentkit:reset" });
      },
      destroy: function () {
        global.removeEventListener("message", onMessage);
        if (iframe.parentNode) iframe.parentNode.removeChild(iframe);
      }
    };
  }

  function mountInline(target, opts) {
    injectStyles();
    var el = typeof target === "string" ? document.querySelector(target) : target;
    if (!el) {
      throw new Error("AgentKit.mountInline: target container not found");
    }
    var inlineOpts = {};
    if (opts && typeof opts === "object") {
      for (var k in opts) {
        if (Object.prototype.hasOwnProperty.call(opts, k)) {
          inlineOpts[k] = opts[k];
        }
      }
    }
    inlineOpts._inline = true;
    return createFrameController(el, inlineOpts);
  }

  function appendDotAndLabel(parent, label) {
    var dot = document.createElement("span");
    dot.className = "akw-dot";
    var span = document.createElement("span");
    span.textContent = label;
    parent.appendChild(dot);
    parent.appendChild(span);
  }

  function mountDrawer(opts) {
    opts = opts || {};
    injectStyles();

    var isLeft = opts.position === "left";
    var hideTrigger = Boolean(opts.hideTrigger);
    var trigger = null;
    if (!hideTrigger) {
      trigger = document.createElement("button");
      trigger.type = "button";
      trigger.className = "akw-trigger" + (isLeft ? " is-left" : "");
      appendDotAndLabel(trigger, opts.buttonLabel || "Ops Copilot");
    }

    var backdrop = document.createElement("div");
    backdrop.className = "akw-backdrop";

    var drawer = document.createElement("aside");
    drawer.className = "akw-drawer" + (isLeft ? " is-left" : "");
    if (opts.width) {
      drawer.style.width = typeof opts.width === "number" ? opts.width + "px" : String(opts.width);
    }

    var bar = document.createElement("div");
    bar.className = "akw-drawer-bar";
    var titleEl = document.createElement("span");
    titleEl.className = "akw-drawer-title";
    appendDotAndLabel(titleEl, opts.title || "AgentKit Copilot");
    var closeBtn = document.createElement("button");
    closeBtn.type = "button";
    closeBtn.className = "akw-close-btn";
    closeBtn.title = "关闭 (Esc)";
    closeBtn.textContent = "×";
    bar.appendChild(titleEl);
    bar.appendChild(closeBtn);
    drawer.appendChild(bar);

    var frameCtrl = createFrameController(drawer, opts);

    document.body.appendChild(backdrop);
    document.body.appendChild(drawer);
    if (trigger) {
      document.body.appendChild(trigger);
    }

    var isOpen = Boolean(opts.defaultOpen);
    function syncOpen() {
      drawer.classList.toggle("is-open", isOpen);
      backdrop.classList.toggle("is-open", isOpen);
      if (trigger) {
        trigger.classList.toggle("is-hidden", isOpen);
      }
    }
    function open() { isOpen = true; syncOpen(); }
    function close() { isOpen = false; syncOpen(); }
    function toggle() { isOpen = !isOpen; syncOpen(); }

    if (trigger) {
      trigger.addEventListener("click", open);
    }
    closeBtn.addEventListener("click", close);
    if (opts.closeOnBackdrop !== false) {
      backdrop.addEventListener("click", close);
    }

    function onKeyDown(e) {
      if (e.key === "Escape" && isOpen && opts.closeOnEsc !== false) {
        close();
      }
    }
    global.addEventListener("keydown", onKeyDown);
    syncOpen();

    return {
      open: open,
      close: close,
      toggle: toggle,
      isOpen: function () { return isOpen; },
      setToken: frameCtrl.setToken,
      setTheme: frameCtrl.setTheme,
      setContext: frameCtrl.setContext,
      setLayout: frameCtrl.setLayout,
      resetSession: frameCtrl.resetSession,
      destroy: function () {
        global.removeEventListener("keydown", onKeyDown);
        frameCtrl.destroy();
        if (trigger && trigger.parentNode) trigger.parentNode.removeChild(trigger);
        if (drawer.parentNode) drawer.parentNode.removeChild(drawer);
        if (backdrop.parentNode) backdrop.parentNode.removeChild(backdrop);
      }
    };
  }

  global.AgentKit = {
    __version: "1",
    mountDrawer: mountDrawer,
    mountInline: mountInline
  };
})(window);
`

func (h *Handler) handleEmbedJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, embedWidgetJS)
	}
}
