package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"agentkit/internal/agui"
	"agentkit/internal/engine"
)

// ErrForbidden signals cross-actor access denial on session endpoints.
var ErrForbidden = errors.New("server: forbidden")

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
	ID           string             `json:"id"`
	ActorID      string             `json:"actorId"`
	Title        string             `json:"title,omitempty"`
	CreatedAt    time.Time          `json:"createdAt"`
	UpdatedAt    time.Time          `json:"updatedAt"`
	Messages     []SessionMessage   `json:"messages,omitempty"`
	ContextUsage *agui.ContextUsage `json:"contextUsage,omitempty"`
}

// ToolSummary describes a registered tool for UI inspection.
type ToolSummary struct {
	Name           string `json:"name"`
	Description    string `json:"description"`
	ReadOnly       bool   `json:"readOnly"`
	RequireConfirm bool   `json:"requireConfirm"`
}

// SkillSummary describes a discovered .agents/skills/<name>/SKILL.md entry for UI inspection.
type SkillSummary struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Path        string   `json:"path"`
	References  []string `json:"references,omitempty"`
}

// UIConfigPayload is returned by GET /api/config.
type UIConfigPayload struct {
	Title                string         `json:"title"`
	Welcome              string         `json:"welcome"`
	Suggestions          []string       `json:"suggestions,omitempty"`
	DisableUI            bool           `json:"disableUI"`
	MaxContextTokens     int            `json:"maxContextTokens,omitempty"`
	AutoCompactThreshold float64        `json:"autoCompactThreshold,omitempty"`
	AgentsMDPath         string         `json:"agentsMDPath,omitempty"`
	AgentsMDPreview      string         `json:"agentsMDPreview,omitempty"`
	Tools                []ToolSummary  `json:"tools,omitempty"`
	Skills               []SkillSummary `json:"skills,omitempty"`
}

// Dependencies wires an isolated Agent instance into an HTTP Handler.
type Dependencies struct {
	AgentName                 string
	Description               string
	UI                        UIConfigPayload
	FrameAncestors            string
	UIFS                      fs.FS
	Engine                    *engine.Engine
	MaxConcurrentRunsPerActor int
	RateLimitPerMinute        int
	MaxContextTokens          int
	AutoCompactThreshold      float64

	CountTokens     func(text string) int
	ResolveActor    func(ctx context.Context, r *http.Request) (ActorInfo, error)
	BuildPrompt     func(ctx context.Context, actor ActorInfo, pageCtx map[string]any) (string, error)
	GetTools        func() []engine.ToolSpec
	GetSkills       func() []SkillSummary
	Guardrails      func(actor ActorInfo, sessionID, runID string) engine.GuardrailOptions
	Checkpoint      engine.CheckpointStore
	GetSession      func(ctx context.Context, sessionID string) (*SessionSummary, bool, error)
	AppendSession   func(ctx context.Context, sessionID, actorID string, msgs ...SessionMessage) error
	ReplaceSession  func(ctx context.Context, sessionID, actorID string, msgs ...SessionMessage) error
	ListSessions    func(ctx context.Context, actorID string) ([]SessionSummary, error)
	DeleteSession   func(ctx context.Context, sessionID, actorID string) error
	Audit           func(ctx context.Context, sessionID, runID string, actor ActorInfo, action, toolName, status string, dur time.Duration, errMsg string)
}

type actorQuotaState struct {
	inFlight int
	window   []time.Time
}

// Handler is a multi-instance-safe net/http.Handler for a single Agent.
type Handler struct {
	deps       Dependencies
	fileServer http.Handler
	staticFS   fs.FS

	quotaMu sync.Mutex
	quotas  map[string]*actorQuotaState
}

// New constructs an isolated HTTP Handler for an Agent.
func New(deps Dependencies) (*Handler, error) {
	h := &Handler{
		deps:   deps,
		quotas: make(map[string]*actorQuotaState),
	}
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
		h.handleConfig(w)
		return
	case cleanPath == "/api/agui" && r.Method == http.MethodPost:
		h.handleAGUI(w, r)
		return
	case cleanPath == "/api/sessions" && r.Method == http.MethodGet:
		h.handleListSessions(w, r)
		return
	case strings.HasPrefix(cleanPath, "/api/sessions/") && strings.HasSuffix(cleanPath, "/compact") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(strings.TrimPrefix(cleanPath, "/api/sessions/"), "/compact")
		h.handleCompactSession(w, r, id)
		return
	case strings.HasPrefix(cleanPath, "/api/sessions/") && r.Method == http.MethodGet:
		h.handleGetSession(w, r, strings.TrimPrefix(cleanPath, "/api/sessions/"))
		return
	case strings.HasPrefix(cleanPath, "/api/sessions/") && r.Method == http.MethodDelete:
		h.handleDeleteSession(w, r, strings.TrimPrefix(cleanPath, "/api/sessions/"))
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

func (h *Handler) handleConfig(w http.ResponseWriter) {
	cfg := h.deps.UI
	cfg.MaxContextTokens = h.maxContextTokens()
	cfg.AutoCompactThreshold = h.deps.AutoCompactThreshold
	if h.deps.GetTools != nil {
		specs := h.deps.GetTools()
		cfg.Tools = make([]ToolSummary, 0, len(specs))
		for _, t := range specs {
			cfg.Tools = append(cfg.Tools, ToolSummary{
				Name:           t.Name(),
				Description:    t.Description(),
				ReadOnly:       t.ReadOnly(),
				RequireConfirm: t.RequireConfirm(),
			})
		}
	}
	if h.deps.GetSkills != nil {
		cfg.Skills = h.deps.GetSkills()
	}
	writeJSON(w, http.StatusOK, cfg)
}

func needsTrailingSlashRedirect(r *http.Request) (string, bool) {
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

	if r.URL.Path == "" && origPath != "" && !strings.HasSuffix(origPath, "/") {
		target := origPath + "/"
		if origQuery != "" {
			target += "?" + origQuery
		}
		return target, true
	}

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

func (h *Handler) acquireRunQuota(actorID string) (release func(), reason string, allowed bool) {
	if h.deps.MaxConcurrentRunsPerActor <= 0 && h.deps.RateLimitPerMinute <= 0 {
		return func() {}, "", true
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)

	h.quotaMu.Lock()
	defer h.quotaMu.Unlock()

	st, ok := h.quotas[actorID]
	if !ok {
		st = &actorQuotaState{}
		h.quotas[actorID] = st
	}

	if h.deps.MaxConcurrentRunsPerActor > 0 && st.inFlight >= h.deps.MaxConcurrentRunsPerActor {
		return nil, "too many concurrent runs", false
	}

	if h.deps.RateLimitPerMinute > 0 {
		pruned := st.window[:0]
		for _, ts := range st.window {
			if ts.After(cutoff) {
				pruned = append(pruned, ts)
			}
		}
		st.window = pruned
		if len(st.window) >= h.deps.RateLimitPerMinute {
			return nil, "rate limit exceeded", false
		}
		st.window = append(st.window, now)
	}

	st.inFlight++
	released := false
	return func() {
		h.quotaMu.Lock()
		defer h.quotaMu.Unlock()
		if released {
			return
		}
		released = true
		if s, exists := h.quotas[actorID]; exists && s.inFlight > 0 {
			s.inFlight--
		}
	}, "", true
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

func (h *Handler) handleGetSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.Contains(sessionID, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session id"})
		return
	}
	if h.deps.GetSession == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	sess, found, err := h.deps.GetSession(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load session"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if sess.ActorID != actor.ID {
		h.audit(r.Context(), sessionID, "", actor, "session.get", "", "denied", 0, "cross-actor session access")
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	sysPrompt, _ := h.deps.BuildPrompt(r.Context(), actor, nil)
	usage := h.estimateStoredUsage(sysPrompt, sess.Messages)
	sess.ContextUsage = &usage
	writeJSON(w, http.StatusOK, sess)
}

func (h *Handler) handleCompactSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.Contains(sessionID, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session id"})
		return
	}
	if h.deps.GetSession == nil || h.deps.ReplaceSession == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "session compaction not supported by store"})
		return
	}
	sess, found, err := h.deps.GetSession(r.Context(), sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load session"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if sess.ActorID != actor.ID {
		h.audit(r.Context(), sessionID, "", actor, "session.compact", "", "denied", 0, "cross-actor session compact")
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}

	sysPrompt, _ := h.deps.BuildPrompt(r.Context(), actor, nil)
	beforeUsage := h.estimateStoredUsage(sysPrompt, sess.Messages)

	compacted, didCompact, err := h.compactStoredMessages(r.Context(), sess.Messages, actor, sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "compaction failed: " + err.Error()})
		return
	}
	if didCompact {
		if err := h.deps.ReplaceSession(r.Context(), sessionID, actor.ID, compacted...); err != nil {
			if errors.Is(err, ErrForbidden) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save compacted session"})
			return
		}
		h.audit(r.Context(), sessionID, "", actor, "session.compact", "", "ok", 0, "")
	}

	afterUsage := h.estimateStoredUsage(sysPrompt, compacted)
	sess.Messages = compacted
	sess.ContextUsage = &afterUsage

	writeJSON(w, http.StatusOK, map[string]any{
		"compacted":    didCompact,
		"beforeTokens": beforeUsage.TotalTokens,
		"afterTokens":  afterUsage.TotalTokens,
		"session":      sess,
	})
}

func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request, sessionID string) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.Contains(sessionID, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid session id"})
		return
	}
	if h.deps.DeleteSession == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if err := h.deps.DeleteSession(r.Context(), sessionID, actor.ID); err != nil {
		if errors.Is(err, ErrForbidden) {
			h.audit(r.Context(), sessionID, "", actor, "session.delete", "", "denied", 0, "cross-actor session delete")
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete session"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleAGUI(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	release, denyReason, allowed := h.acquireRunQuota(actor.ID)
	if !allowed {
		h.audit(r.Context(), "", "", actor, "run.quota", "", "rate_limited", 0, denyReason)
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": denyReason})
		return
	}
	defer release()

	r.Body = http.MaxBytesReader(w, r.Body, 4<<20) // 4 MiB max request body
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

	// Automatic context compaction when estimated usage exceeds AutoCompactThreshold (default 85%).
	runMessages := input.Messages
	if h.deps.AutoCompactThreshold > 0 && len(runMessages) > 4 {
		est := h.estimateInputUsage(sysPrompt, runMessages)
		if float64(est.TotalTokens)/float64(est.MaxContextTokens) >= h.deps.AutoCompactThreshold {
			if compactedInput, beforeTok, afterTok, did := h.compactInputMessages(r.Context(), runMessages, guard.Redact); did {
				runMessages = compactedInput
				h.audit(r.Context(), input.ThreadID, input.RunID, actor, "session.auto_compact", "", "ok", 0, fmt.Sprintf("%d->%d", beforeTok, afterTok))
				_ = sse.WriteEvent(agui.CustomEvent{
					Type: agui.EventCustom,
					Name: "CONTEXT_COMPACTED",
					Value: map[string]any{
						"beforeTokens": beforeTok,
						"afterTokens":  afterTok,
						"auto":         true,
					},
				})
				// Also persist compacted baseline to SessionStore if available.
				if h.deps.ReplaceSession != nil && input.ThreadID != "" {
					var toReplace []SessionMessage
					for _, m := range runMessages[:len(runMessages)-1] {
						toReplace = append(toReplace, SessionMessage{
							ID:        m.ID,
							Role:      m.Role,
							Content:   m.TextContent(),
							CreatedAt: time.Now().UTC(),
						})
					}
					if len(toReplace) > 0 {
						_ = h.deps.ReplaceSession(r.Context(), input.ThreadID, actor.ID, toReplace...)
					}
				}
			}
		}
	}

	var res *engine.RunResult
	var runErr error
	res, runErr = h.deps.Engine.RunStream(r.Context(), engine.RunRequest{
		AgentName:       h.deps.AgentName,
		Description:     h.deps.Description,
		SystemPrompt:    sysPrompt,
		ThreadID:        input.ThreadID,
		RunID:           input.RunID,
		Messages:        runMessages,
		Tools:           h.deps.GetTools(),
		Guardrails:      guard,
		CheckpointStore: h.deps.Checkpoint,
	}, func(ev agui.Event) error {
		// Enrich RUN_FINISHED with real or estimated ContextUsage before streaming to client.
		if fin, ok := ev.(agui.RunFinishedEvent); ok {
			usage := h.computeRunUsage(sysPrompt, runMessages, res)
			fin.Usage = &usage
			return sse.WriteEvent(fin)
		}
		return sse.WriteEvent(ev)
	})

	if runErr != nil {
		status := "error"
		if errors.Is(runErr, context.Canceled) {
			status = "canceled"
		} else if errors.Is(runErr, engine.ErrMaxStepsExceeded) ||
			errors.Is(runErr, engine.ErrToolConfirmationRequired) ||
			errors.Is(runErr, engine.ErrToolReadOnlyViolation) {
			status = "denied"
		}
		h.audit(r.Context(), input.ThreadID, input.RunID, actor, "run.error", "", status, time.Since(start), runErr.Error())
		if errors.Is(runErr, context.Canceled) {
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
			defer cancel()
			h.persistRunMessages(saveCtx, input, actor.ID, guard.Redact, res)
		}
		return
	}

	h.audit(r.Context(), input.ThreadID, input.RunID, actor, "run.finish", "", "ok", time.Since(start), "")
	h.persistRunMessages(r.Context(), input, actor.ID, guard.Redact, res)
}

func (h *Handler) persistRunMessages(ctx context.Context, input agui.RunAgentInput, actorID string, redact func(string) string, res *engine.RunResult) {
	if h.deps.AppendSession == nil || input.ThreadID == "" {
		return
	}
	var toStore []SessionMessage
	last := input.Messages[len(input.Messages)-1]
	if strings.EqualFold(last.Role, "user") {
		userText := last.TextContent()
		if redact != nil {
			userText = redact(userText)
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
		_ = h.deps.AppendSession(ctx, input.ThreadID, actorID, toStore...)
	}
}

func (h *Handler) maxContextTokens() int {
	if h.deps.MaxContextTokens > 0 {
		return h.deps.MaxContextTokens
	}
	return 256000
}

func (h *Handler) countTokens(s string) int {
	if h.deps.CountTokens != nil {
		return h.deps.CountTokens(s)
	}
	return (len(s) + 3) / 4
}

func (h *Handler) estimateStoredUsage(sysPrompt string, msgs []SessionMessage) agui.ContextUsage {
	total := h.countTokens(sysPrompt)
	for _, m := range msgs {
		total += h.countTokens(m.Content) + 6
	}
	maxTok := h.maxContextTokens()
	return agui.ContextUsage{
		TotalTokens:      total,
		MaxContextTokens: maxTok,
		Percent:          roundPct(total, maxTok),
		Source:           "estimated",
	}
}

func (h *Handler) estimateInputUsage(sysPrompt string, msgs []agui.InputMessage) agui.ContextUsage {
	total := h.countTokens(sysPrompt)
	for _, m := range msgs {
		total += h.countTokens(m.TextContent()) + 6
	}
	maxTok := h.maxContextTokens()
	return agui.ContextUsage{
		TotalTokens:      total,
		MaxContextTokens: maxTok,
		Percent:          roundPct(total, maxTok),
		Source:           "estimated",
	}
}

func (h *Handler) computeRunUsage(sysPrompt string, inputMsgs []agui.InputMessage, res *engine.RunResult) agui.ContextUsage {
	maxTok := h.maxContextTokens()
	if res != nil && res.TotalTokens > 0 {
		return agui.ContextUsage{
			PromptTokens:     res.PromptTokens,
			CompletionTokens: res.CompletionTokens,
			TotalTokens:      res.TotalTokens,
			MaxContextTokens: maxTok,
			Percent:          roundPct(res.TotalTokens, maxTok),
			Source:           "model",
		}
	}
	total := h.countTokens(sysPrompt)
	for _, m := range inputMsgs {
		total += h.countTokens(m.TextContent()) + 6
	}
	if res != nil {
		for _, m := range res.Produced {
			total += h.countTokens(m.Content) + 6
		}
	}
	return agui.ContextUsage{
		TotalTokens:      total,
		MaxContextTokens: maxTok,
		Percent:          roundPct(total, maxTok),
		Source:           "estimated",
	}
}

func roundPct(used, max int) float64 {
	if max <= 0 {
		return 0
	}
	pct := (float64(used) / float64(max)) * 100
	return math.Round(pct*10) / 10
}

func (h *Handler) compactStoredMessages(ctx context.Context, msgs []SessionMessage, actor ActorInfo, sessionID string) ([]SessionMessage, bool, error) {
	const keepTail = 4
	if len(msgs) <= keepTail {
		return msgs, false, nil
	}

	// Boundary-aware split: never split in the middle of a tool output block.
	splitIdx := len(msgs) - keepTail
	for splitIdx > 1 && strings.EqualFold(msgs[splitIdx].Role, "tool") {
		splitIdx--
	}
	older := msgs[:splitIdx]
	recent := msgs[splitIdx:]

	var transcript strings.Builder
	for _, m := range older {
		transcript.WriteString(fmt.Sprintf("[%s]: %s\n", m.Role, m.Content))
	}

	summary := h.summarizeWithFallback(ctx, transcript.String())
	if h.deps.Guardrails != nil {
		g := h.deps.Guardrails(actor, sessionID, "compact")
		if g.Redact != nil {
			summary = g.Redact(summary)
		}
	}

	now := time.Now().UTC()
	out := make([]SessionMessage, 0, len(recent)+1)
	out = append(out, SessionMessage{
		ID:        fmt.Sprintf("compact-%d", now.UnixNano()),
		Role:      "assistant",
		Content:   "### 上下文已压缩摘要\n\n" + summary,
		CreatedAt: now,
	})
	out = append(out, recent...)
	return out, true, nil
}

func (h *Handler) compactInputMessages(ctx context.Context, msgs []agui.InputMessage, redact func(string) string) ([]agui.InputMessage, int, int, bool) {
	const keepTail = 4
	if len(msgs) <= keepTail {
		return msgs, 0, 0, false
	}
	beforeTok := h.estimateInputUsage("", msgs).TotalTokens

	splitIdx := len(msgs) - keepTail
	for splitIdx > 1 && strings.EqualFold(msgs[splitIdx].Role, "tool") {
		splitIdx--
	}
	older := msgs[:splitIdx]
	recent := msgs[splitIdx:]

	var transcript strings.Builder
	for _, m := range older {
		transcript.WriteString(fmt.Sprintf("[%s]: %s\n", m.Role, m.TextContent()))
	}
	summary := h.summarizeWithFallback(ctx, transcript.String())
	if redact != nil {
		summary = redact(summary)
	}

	rawSummary, _ := json.Marshal("### 上下文已自动压缩摘要\n\n" + summary)
	out := make([]agui.InputMessage, 0, len(recent)+1)
	out = append(out, agui.InputMessage{
		ID:      fmt.Sprintf("autocompact-%d", time.Now().UnixNano()),
		Role:    "assistant",
		Content: rawSummary,
	})
	out = append(out, recent...)
	afterTok := h.estimateInputUsage("", out).TotalTokens
	return out, beforeTok, afterTok, true
}

func (h *Handler) summarizeWithFallback(ctx context.Context, transcript string) string {
	if h.deps.Engine != nil {
		sumCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		if summary, err := h.deps.Engine.Summarize(sumCtx, transcript); err == nil && strings.TrimSpace(summary) != "" {
			return summary
		}
	}
	// Deterministic fallback if LLM summarization is unavailable.
	runes := []rune(strings.TrimSpace(transcript))
	if len(runes) > 600 {
		return string(runes[:600]) + "\n…（已按长度截断压缩）"
	}
	return string(runes)
}

func (h *Handler) serveUI(w http.ResponseWriter, r *http.Request, cleanPath string) {
	if h.deps.FrameAncestors != "" {
		w.Header().Set("Content-Security-Policy", "frame-ancestors "+h.deps.FrameAncestors)
		if h.deps.FrameAncestors == "'self'" {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		}
	}

	relPath := strings.TrimPrefix(cleanPath, "/")
	if relPath == "" {
		relPath = "index.html"
	}
	if _, err := fs.Stat(h.staticFS, relPath); err != nil {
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
