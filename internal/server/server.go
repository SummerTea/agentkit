package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"agentkit/internal/agui"
	"agentkit/internal/engine"
)

// ActorInfo mirrors agentkit.Actor for internal/server without circular imports.
type ActorInfo struct {
	ID    string
	Name  string
	Roles []string
	Meta  map[string]string
}

// SessionMessage mirrors agentkit.StoredMessage.
type SessionMessage struct {
	ID         string    `json:"id"`
	Role       string    `json:"role"`
	Content    string    `json:"content"`
	ToolCallID string    `json:"toolCallId,omitempty"`
	ToolName   string    `json:"toolName,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// SessionSummary mirrors agentkit.Session.
type SessionSummary struct {
	ID        string           `json:"id"`
	ActorID   string           `json:"actorId"`
	CreatedAt time.Time        `json:"createdAt"`
	UpdatedAt time.Time        `json:"updatedAt"`
	Messages  []SessionMessage `json:"messages,omitempty"`
}

// UIConfigPayload is returned by GET /api/config.
type UIConfigPayload struct {
	Title       string   `json:"title"`
	Welcome     string   `json:"welcome"`
	Suggestions []string `json:"suggestions,omitempty"`
	DisableUI   bool     `json:"disableUI"`
}

// Dependencies wires an isolated Agent instance into an HTTP Handler.
type Dependencies struct {
	AgentName      string
	Description    string
	UI             UIConfigPayload
	FrameAncestors string
	UIFS           fs.FS
	Engine         *engine.Engine

	ResolveActor  func(ctx context.Context, r *http.Request) (ActorInfo, error)
	BuildPrompt   func(ctx context.Context, actor ActorInfo, pageCtx map[string]any) (string, error)
	GetTools      func() []engine.ToolSpec
	Guardrails    func(actor ActorInfo, sessionID, runID string) engine.GuardrailOptions
	Checkpoint    engine.CheckpointStore
	AppendSession func(ctx context.Context, sessionID, actorID string, msgs ...SessionMessage) error
	ListSessions  func(ctx context.Context, actorID string) ([]SessionSummary, error)
	Audit         func(ctx context.Context, sessionID, runID string, actor ActorInfo, action, toolName, status string, dur time.Duration, errMsg string)
}

// Handler is a multi-instance-safe net/http.Handler for a single Agent.
type Handler struct {
	deps       Dependencies
	fileServer http.Handler
	staticFS   fs.FS
}

// New constructs an isolated HTTP Handler for an Agent.
func New(deps Dependencies) (*Handler, error) {
	h := &Handler{deps: deps}
	if !deps.UI.DisableUI && deps.UIFS != nil {
		sub, err := fs.Sub(deps.UIFS, "ui/dist")
		if err != nil {
			return nil, err
		}
		h.staticFS = sub
		h.fileServer = http.FileServer(http.FS(sub))
	}
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Normalize mount-prefix trailing slash for UI entrypoints:
	// e.g., /_agent -> /_agent/ whether host used http.StripPrefix("/_agent", h) or mounted directly.
	if !h.deps.UI.DisableUI && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		if target, ok := needsTrailingSlashRedirect(r); ok {
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
	}

	cleanPath := "/" + strings.TrimPrefix(r.URL.Path, "/")

	switch {
	case cleanPath == "/api/health" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	case cleanPath == "/api/config" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, h.deps.UI)
		return
	case cleanPath == "/api/agui" && r.Method == http.MethodPost:
		h.handleAGUI(w, r)
		return
	case cleanPath == "/api/sessions" && r.Method == http.MethodGet:
		h.handleListSessions(w, r)
		return
	case strings.HasPrefix(cleanPath, "/api/"):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	if h.deps.UI.DisableUI || h.fileServer == nil {
		http.NotFound(w, r)
		return
	}

	h.serveUI(w, r, cleanPath)
}

func needsTrailingSlashRedirect(r *http.Request) (string, bool) {
	// Check original request path (before http.StripPrefix) if available.
	origPath := r.URL.Path
	origQuery := r.URL.RawQuery
	if r.RequestURI != "" {
		rawPath, rawQuery, _ := strings.Cut(r.RequestURI, "?")
		if rawPath != "" {
			origPath = rawPath
		}
		if origQuery == "" && rawQuery != "" {
			origQuery = rawQuery
		}
	}

	// Case 1: Host stripped "/_agent" so r.URL.Path == "", and original URI did not end with "/".
	if r.URL.Path == "" && origPath != "" && !strings.HasSuffix(origPath, "/") {
		target := origPath + "/"
		if origQuery != "" {
			target += "?" + origQuery
		}
		return target, true
	}

	// Case 2: Host mounted "/_agent" directly without StripPrefix; redirect "/_agent" -> "/_agent/".
	if r.URL.Path != "" && r.URL.Path != "/" &&
		!strings.HasPrefix(r.URL.Path, "/api/") &&
		!strings.HasSuffix(r.URL.Path, "/") &&
		path.Ext(r.URL.Path) == "" &&
		!strings.HasPrefix(r.URL.Path, "/assets/") {
		target := r.URL.Path + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		return target, true
	}

	return "", false
}

func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request) (ActorInfo, bool) {
	if h.deps.ResolveActor == nil {
		h.audit(r.Context(), "", "", ActorInfo{}, "auth", "", "denied", 0, "ActorResolver is nil (fail-closed)")
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated: actor resolver not configured"})
		return ActorInfo{}, false
	}
	actor, err := h.deps.ResolveActor(r.Context(), r)
	if err != nil || strings.TrimSpace(actor.ID) == "" {
		errMsg := "empty actor id"
		if err != nil {
			errMsg = err.Error()
		}
		h.audit(r.Context(), "", "", actor, "auth", "", "denied", 0, errMsg)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return ActorInfo{}, false
	}
	return actor, true
}

func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.deps.ListSessions == nil {
		writeJSON(w, http.StatusOK, []SessionSummary{})
		return
	}
	sessions, err := h.deps.ListSessions(r.Context(), actor.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list sessions"})
		return
	}
	if sessions == nil {
		sessions = []SessionSummary{}
	}
	writeJSON(w, http.StatusOK, sessions)
}

func (h *Handler) handleAGUI(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 2<<20) // 2 MiB max request body
	var input agui.RunAgentInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid AG-UI request body"})
		return
	}
	if len(input.Messages) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "messages must not be empty"})
		return
	}

	pageCtx := extractPageContext(input)
	sysPrompt, err := h.deps.BuildPrompt(r.Context(), actor, pageCtx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build system prompt"})
		return
	}

	if h.deps.Engine == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent engine not configured"})
		return
	}

	start := time.Now()
	h.audit(r.Context(), input.ThreadID, input.RunID, actor, "run.start", "", "ok", 0, "")

	sse := agui.NewSSEWriter(w)
	guard := h.deps.Guardrails(actor, input.ThreadID, input.RunID)

	res, runErr := h.deps.Engine.RunStream(r.Context(), engine.RunRequest{
		AgentName:       h.deps.AgentName,
		Description:     h.deps.Description,
		SystemPrompt:    sysPrompt,
		ThreadID:        input.ThreadID,
		RunID:           input.RunID,
		Messages:        input.Messages,
		Tools:           h.deps.GetTools(),
		Guardrails:      guard,
		CheckpointStore: h.deps.Checkpoint,
	}, sse.WriteEvent)

	if runErr != nil {
		status := "error"
		if errors.Is(runErr, engine.ErrMaxStepsExceeded) {
			status = "denied"
		}
		h.audit(r.Context(), input.ThreadID, input.RunID, actor, "run.error", "", status, time.Since(start), runErr.Error())
		return
	}

	h.audit(r.Context(), input.ThreadID, input.RunID, actor, "run.finish", "", "ok", time.Since(start), "")

	// Persist the latest user message and produced sanitized assistant/tool messages.
	if h.deps.AppendSession != nil && input.ThreadID != "" {
		var toStore []SessionMessage
		last := input.Messages[len(input.Messages)-1]
		if strings.EqualFold(last.Role, "user") {
			userText := last.TextContent()
			if guard.Redact != nil {
				userText = guard.Redact(userText)
			}
			toStore = append(toStore, SessionMessage{
				ID:        last.ID,
				Role:      "user",
				Content:   userText,
				CreatedAt: time.Now().UTC(),
			})
		}
		if res != nil {
			for _, m := range res.Produced {
				toStore = append(toStore, SessionMessage{
					ID:         m.ID,
					Role:       m.Role,
					Content:    m.Content,
					ToolCallID: m.ToolCallID,
					ToolName:   m.ToolName,
					CreatedAt:  time.Now().UTC(),
				})
			}
		}
		if len(toStore) > 0 {
			_ = h.deps.AppendSession(r.Context(), input.ThreadID, actor.ID, toStore...)
		}
	}
}

func (h *Handler) serveUI(w http.ResponseWriter, r *http.Request, cleanPath string) {
	if h.deps.FrameAncestors != "" {
		w.Header().Set("Content-Security-Policy", "frame-ancestors "+h.deps.FrameAncestors)
		if h.deps.FrameAncestors == "'self'" {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		}
	}

	// Serve existing static asset; fall back to index.html for SPA routes.
	relPath := strings.TrimPrefix(cleanPath, "/")
	if relPath == "" {
		relPath = "index.html"
	}
	if _, err := fs.Stat(h.staticFS, relPath); err != nil {
		// If it looks like a missing asset file with an extension, return 404.
		if path.Ext(relPath) != "" {
			http.NotFound(w, r)
			return
		}
		relPath = "index.html"
	}

	if relPath == "index.html" {
		data, err := fs.ReadFile(h.staticFS, "index.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + relPath
	h.fileServer.ServeHTTP(w, r2)
}

func extractPageContext(input agui.RunAgentInput) map[string]any {
	ctxMap := make(map[string]any)
	for _, item := range input.Context {
		if item.Description == "" || item.Value == "" {
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(item.Value), &parsed); err == nil {
			if m, ok := parsed.(map[string]any); ok && (item.Description == "hostContext" || item.Description == "pageContext") {
				for k, v := range m {
					ctxMap[k] = v
				}
				continue
			}
			ctxMap[item.Description] = parsed
			continue
		}
		ctxMap[item.Description] = item.Value
	}
	if pc, ok := input.ForwardedProps["pageContext"].(map[string]any); ok {
		for k, v := range pc {
			ctxMap[k] = v
		}
	}
	return ctxMap
}

func (h *Handler) audit(ctx context.Context, sessionID, runID string, actor ActorInfo, action, toolName, status string, dur time.Duration, errMsg string) {
	if h.deps.Audit != nil {
		h.deps.Audit(ctx, sessionID, runID, actor, action, toolName, status, dur, errMsg)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
