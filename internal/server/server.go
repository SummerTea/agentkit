package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SummerTea/agentkit/internal/builtin"
	"github.com/SummerTea/agentkit/internal/datastream"
	"github.com/SummerTea/agentkit/internal/engine"
)

var (
	// ErrForbidden signals cross-actor access denial on session/command/log endpoints.
	ErrForbidden = errors.New("server: forbidden")
	// ErrNotFound signals a missing resource or slash command.
	ErrNotFound = errors.New("server: not found")
)

// ActorInfo mirrors agentkit.Actor for internal/server without circular imports.
type ActorInfo struct {
	ID    string            `json:"id"`
	Name  string            `json:"name,omitempty"`
	Roles []string          `json:"roles,omitempty"`
	Meta  map[string]string `json:"meta,omitempty"`
}

// SessionMessage mirrors agentkit.StoredMessage.
type SessionMessage struct {
	ID         string    `json:"id"`
	Seq        int       `json:"seq,omitempty"`
	Role        string              `json:"role"`
	Content     string              `json:"content"`
	Reasoning   string              `json:"reasoning,omitempty"`
	Attachments []SessionAttachment `json:"attachments,omitempty"`
	ToolCallID  string              `json:"toolCallId,omitempty"`
	ToolName   string    `json:"toolName,omitempty"`
	ToolArgs   string    `json:"toolArgs,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// SessionSummary mirrors agentkit.Session.
type SessionSummary struct {
	ID               string                           `json:"id"`
	ActorID          string                           `json:"actorId"`
	Title            string                           `json:"title,omitempty"`
	Model            string                           `json:"model,omitempty"`
	TotalTokens      int                              `json:"totalTokens,omitempty"`
	CreatedAt        time.Time                        `json:"createdAt"`
	UpdatedAt        time.Time                        `json:"updatedAt"`
	Messages         []SessionMessage                 `json:"messages,omitempty"`
	Attachments      []datastream.WorkspaceAttachment `json:"attachments,omitempty"`
	ContextUsage     *datastream.ContextUsage         `json:"contextUsage,omitempty"`
	PendingInterrupt *engine.InterruptedResult        `json:"pendingInterrupt,omitempty"`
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

// CommandSummary describes a registered /xxx slash command for UI command palette.
type CommandSummary struct {
	Name        string   `json:"name"`
	Aliases     []string `json:"aliases,omitempty"`
	Category    string   `json:"category,omitempty"`
	ArgsHint    string   `json:"argsHint,omitempty"`
	Description string   `json:"description"`
	Kind        string   `json:"kind"`
}

// CommandResultPayload is returned by POST /api/commands/{name}.
type CommandResultPayload struct {
	Markdown     string `json:"markdown,omitempty"`
	Notice       string `json:"notice,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
	ClientAction string `json:"clientAction,omitempty"`
}

// ThemePayload mirrors agentkit.ThemeConfig.
type ThemePayload struct {
	DefaultMode string            `json:"defaultMode,omitempty"`
	AccentColor string            `json:"accentColor,omitempty"`
	SurfaceBg   string            `json:"surfaceBg,omitempty"`
	SidebarBg   string            `json:"sidebarBg,omitempty"`
	Tokens      map[string]string `json:"tokens,omitempty"`
	DarkTokens  map[string]string `json:"darkTokens,omitempty"`
}

// WelcomeCardPayload mirrors agentkit.WelcomeCard.
type WelcomeCardPayload struct {
	Category    string `json:"category,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Command     string `json:"command,omitempty"`
}

// WelcomePayload mirrors agentkit.WelcomeConfig.
type WelcomePayload struct {
	Layout     string               `json:"layout,omitempty"`
	Badge      string               `json:"badge,omitempty"`
	LogoURL    string               `json:"logoUrl,omitempty"`
	LogoSVG    string               `json:"logoSvg,omitempty"`
	Title      string               `json:"title,omitempty"`
	Subtitle   string               `json:"subtitle,omitempty"`
	Cards      []WelcomeCardPayload `json:"cards,omitempty"`
	FooterNote string               `json:"footerNote,omitempty"`
}

// AuditEntry mirrors agentkit.AuditEvent for internal/server.
type AuditEntry struct {
	ID               string        `json:"id,omitempty"`
	Timestamp        time.Time     `json:"timestamp"`
	SessionID        string        `json:"sessionId,omitempty"`
	RunID            string        `json:"runId,omitempty"`
	Actor            ActorInfo     `json:"actor"`
	Action           string        `json:"action"`
	ToolName         string        `json:"toolName,omitempty"`
	ToolArgs         string        `json:"toolArgs,omitempty"`
	Model            string        `json:"model,omitempty"`
	PromptTokens     int           `json:"promptTokens,omitempty"`
	CompletionTokens int           `json:"completionTokens,omitempty"`
	TotalTokens      int           `json:"totalTokens,omitempty"`
	Status           string        `json:"status"`
	Duration         time.Duration `json:"-"`
	DurationMs       int64         `json:"durationMs"`
	Err              string        `json:"error,omitempty"`
}

// AuditLogQuery filters persisted audit logs.
type AuditLogQuery struct {
	ActorID   string
	SessionID string
	Action    string
	Limit     int
	Offset    int
}

// UploadConfigPayload exposes workspace attachment upload limits to the Web UI.
type UploadConfigPayload struct {
	Enabled            bool     `json:"enabled"`
	Dir                string   `json:"dir,omitempty"`
	MaxFileBytes       int64    `json:"maxFileBytes,omitempty"`
	MaxFilesPerRequest int      `json:"maxFilesPerRequest,omitempty"`
	AllowedExtensions  []string `json:"allowedExtensions,omitempty"`
}

// UIConfigPayload is returned by GET /api/config.
type UIConfigPayload struct {
	Title                     string              `json:"title"`
	Welcome                   string              `json:"welcome"`
	Suggestions               []string            `json:"suggestions,omitempty"`
	DisableUI                 bool                `json:"disableUI"`
	Model                     string              `json:"model,omitempty"`
	SupportsVision            bool                `json:"supportsVision,omitempty"`
	SupportsAudio             bool                `json:"supportsAudio,omitempty"`
	Theme                     ThemePayload        `json:"theme,omitempty"`
	WelcomePage               WelcomePayload      `json:"welcomePage,omitempty"`
	HasCustomCSS              bool                `json:"hasCustomCSS,omitempty"`
	HasAuditLogs              bool                `json:"hasAuditLogs,omitempty"`
	MaxContextTokens          int                 `json:"maxContextTokens,omitempty"`
	AutoCompactThreshold      float64             `json:"autoCompactThreshold,omitempty"`
	ApprovalMode              string              `json:"approvalMode,omitempty"`
	AllowApprovalModeOverride bool                `json:"allowApprovalModeOverride,omitempty"`
	WorkspaceRoot             string              `json:"workspaceRoot,omitempty"`
	SkillPromptMode           string              `json:"skillPromptMode,omitempty"`
	AgentsMDPath              string              `json:"agentsMDPath,omitempty"`
	AgentsMDPreview           string              `json:"agentsMDPreview,omitempty"`
	Uploads                   UploadConfigPayload `json:"uploads,omitempty"`
	Tools                     []ToolSummary       `json:"tools,omitempty"`
	Skills                    []SkillSummary      `json:"skills,omitempty"`
	Commands                  []CommandSummary    `json:"commands,omitempty"`
}

// Dependencies wires an isolated Agent instance into an HTTP Handler.
type Dependencies struct {
	AgentName                 string
	Description               string
	HasAuditLogs              bool
	ApprovalMode              string
	AllowApprovalModeOverride bool
	CanOverrideApprovalMode   func(ctx context.Context, actor ActorInfo) bool
	RequireAuthForConfig      bool
	JudgeApproval             engine.ApprovalJudgeFunc
	GetWorkspaceMeta          func() (root, agentsPath, agentsPreview string)
	Uploads                   *builtin.UploadStore
	Now                       func() time.Time
	UI                        UIConfigPayload
	CustomCSS                 string
	CustomCSSURL              string
	AssetsFS                  fs.FS
	FrameAncestors            string
	UIFS                      fs.FS
	GetEngine                 func() *engine.Engine
	GetLLMInfo                func() (model string, supportsVision bool, contextWindow int, autoCompactThreshold float64)
	GetMediaPolicy            func() MediaPolicy
	TranscribeAudio           func(ctx context.Context, actor ActorInfo, sessionID string, att SessionAttachment, data []byte) (string, error)
	MaxConcurrentRunsPerActor int
	RateLimitPerMinute        int

	CountTokens       func(text string) int
	ResolveActor      func(ctx context.Context, r *http.Request) (ActorInfo, error)
	BuildPrompt       func(ctx context.Context, actor ActorInfo, pageCtx map[string]any) (string, error)
	BuildWelcome      func(ctx context.Context, actor ActorInfo, pageCtx map[string]any) WelcomePayload
	GetTools          func(ctx context.Context, actor ActorInfo) []engine.ToolSpec
	GetSkills         func() []SkillSummary
	GetCommands       func(ctx context.Context, actor ActorInfo) []CommandSummary
	ExecuteCommand    func(ctx context.Context, actor ActorInfo, name, args, sessionID string, pageCtx map[string]any) (CommandResultPayload, error)
	Guardrails        func(actor ActorInfo, sessionID, runID string) engine.GuardrailOptions
	Checkpoint        engine.CheckpointStore
	CheckpointTTL     time.Duration
	GetSession        func(ctx context.Context, sessionID string) (*SessionSummary, bool, error)
	AppendSession     func(ctx context.Context, sessionID, actorID string, msgs ...SessionMessage) error
	ReplaceSession    func(ctx context.Context, sessionID, actorID string, msgs ...SessionMessage) error
	UpdateSessionMeta func(ctx context.Context, sessionID, actorID, model string, totalTokens int) error
	ListSessions      func(ctx context.Context, actorID string) ([]SessionSummary, error)
	DeleteSession     func(ctx context.Context, sessionID, actorID string) error
	Audit             func(ctx context.Context, entry AuditEntry)
	GetAuditLogs      func(ctx context.Context, query AuditLogQuery) ([]AuditEntry, error)
}

type actorQuotaState struct {
	inFlight int
	window   []time.Time
}

type activeSessionSlot struct {
	actorID string
	cancel  context.CancelFunc
	done    chan struct{}
}

const (
	defaultSessionWaitTimeout      = 2 * time.Second
	defaultSSEHeartbeatInterval    = 15 * time.Second
	interruptedPlaceholderCanceled = "[已停止生成]"
	interruptedSuffixCanceled      = "\n\n[已停止生成]"
	interruptedPlaceholderError    = "[生成因异常中断]"
	interruptedSuffixError         = "\n\n[生成因异常中断]"
)

// Handler is a multi-instance-safe net/http.Handler for a single Agent.
type Handler struct {
	deps       Dependencies
	fileServer http.Handler
	staticFS   fs.FS
	assetsFS   http.Handler

	quotaMu       sync.Mutex
	quotas        map[string]*actorQuotaState
	lastPruneUnix atomic.Int64

	resumingMu sync.Mutex
	resuming   map[string]struct{}

	sessionsMu         sync.Mutex
	sessions           map[string]*activeSessionSlot
	sessionWaitTimeout time.Duration
	heartbeatInterval  time.Duration

	gzipCache     sync.Map // cacheKey -> []byte compressed bytes for immutable UI assets
	customCSSOnce sync.Once
	customCSSBody []byte
	indexHTMLOnce sync.Once
	indexHTMLBody []byte
	indexHTMLErr  error
}

// New constructs an isolated HTTP Handler for an Agent.
func New(deps Dependencies) (*Handler, error) {
	h := &Handler{
		deps:     deps,
		quotas:   make(map[string]*actorQuotaState),
		resuming: make(map[string]struct{}),
		sessions: make(map[string]*activeSessionSlot),
	}
	if !deps.UI.DisableUI && deps.UIFS != nil {
		sub, err := fs.Sub(deps.UIFS, "ui/dist")
		if err != nil {
			return nil, err
		}
		h.staticFS = sub
		h.fileServer = http.FileServer(http.FS(sub))
	}
	if deps.AssetsFS != nil {
		h.assetsFS = http.FileServer(http.FS(deps.AssetsFS))
	}
	return h, nil
}

func (h *Handler) currentEngine() *engine.Engine {
	if h.deps.GetEngine != nil {
		return h.deps.GetEngine()
	}
	return nil
}

func (h *Handler) now() time.Time {
	if h.deps.Now != nil {
		return h.deps.Now()
	}
	return time.Now()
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
		h.handleConfig(w, r)
		return
	case cleanPath == "/api/chat" && r.Method == http.MethodPost:
		h.handleChat(w, r)
		return
	case cleanPath == "/api/chat/resume" && r.Method == http.MethodPost:
		h.handleChatResume(w, r)
		return
	case cleanPath == "/api/uploads" && r.Method == http.MethodPost:
		h.handleUpload(w, r)
		return
	case strings.HasPrefix(cleanPath, "/api/uploads/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		h.handleGetUpload(w, r, strings.TrimPrefix(cleanPath, "/api/uploads/"))
		return
	case strings.HasPrefix(cleanPath, "/api/uploads/") && r.Method == http.MethodDelete:
		h.handleDeleteUpload(w, r, strings.TrimPrefix(cleanPath, "/api/uploads/"))
		return
	case cleanPath == "/api/logs" && r.Method == http.MethodGet:
		h.handleListLogs(w, r)
		return
	case strings.HasPrefix(cleanPath, "/api/commands/") && r.Method == http.MethodPost:
		name := strings.TrimPrefix(cleanPath, "/api/commands/")
		h.handleExecuteCommand(w, r, name)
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
	case cleanPath == "/custom.css" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		h.handleCustomCSS(w, r)
		return
	case cleanPath == "/embed.js" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		h.handleEmbedJS(w, r)
		return
	case strings.HasPrefix(cleanPath, "/host-assets/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		h.handleHostAssets(w, r, strings.TrimPrefix(cleanPath, "/host-assets/"))
		return
	}

	if h.deps.UI.DisableUI || h.fileServer == nil {
		http.NotFound(w, r)
		return
	}

	h.serveUI(w, r, cleanPath)
}

func (h *Handler) canOverrideApprovalMode(ctx context.Context, actor ActorInfo) bool {
	if h.deps.CanOverrideApprovalMode != nil {
		return h.deps.CanOverrideApprovalMode(ctx, actor)
	}
	return h.deps.AllowApprovalModeOverride
}

func (h *Handler) getTools(ctx context.Context, actor ActorInfo) []engine.ToolSpec {
	if h.deps.GetTools == nil {
		return nil
	}
	return h.deps.GetTools(ctx, actor)
}

func (h *Handler) handleConfig(w http.ResponseWriter, r *http.Request) {
	var actor ActorInfo
	authenticated := false
	if h.deps.RequireAuthForConfig {
		resolved, ok := h.authenticate(w, r)
		if !ok {
			return
		}
		actor = resolved
		authenticated = true
	} else if h.deps.ResolveActor != nil {
		if a, err := h.deps.ResolveActor(r.Context(), r); err == nil && strings.TrimSpace(a.ID) != "" {
			actor = a
			authenticated = true
		}
	}
	authorized := authenticated

	var pageCtx map[string]any
	if rawCtx := strings.TrimSpace(r.URL.Query().Get("context")); rawCtx != "" {
		_ = json.Unmarshal([]byte(rawCtx), &pageCtx)
	}

	modelName, supportsVision, contextWindow, autoCompactThreshold := h.llmInfo()
	cfg := h.deps.UI
	cfg.WorkspaceRoot = ""
	cfg.AgentsMDPath = ""
	cfg.AgentsMDPreview = ""
	cfg.Uploads = UploadConfigPayload{}
	cfg.Tools = nil
	cfg.Skills = nil
	cfg.Commands = nil
	cfg.AllowApprovalModeOverride = false

	cfg.MaxContextTokens = contextWindow
	cfg.AutoCompactThreshold = autoCompactThreshold
	cfg.Model = modelName
	cfg.SupportsVision = supportsVision
	cfg.SupportsAudio = h.mediaPolicy(supportsVision).SupportsAudio
	cfg.HasCustomCSS = h.hasCustomCSS()
	cfg.HasAuditLogs = h.deps.HasAuditLogs
	if cfg.ApprovalMode == "" {
		if h.deps.ApprovalMode != "" {
			cfg.ApprovalMode = h.deps.ApprovalMode
		} else {
			cfg.ApprovalMode = engine.ApprovalModeAuto
		}
	}

	if h.deps.BuildWelcome != nil {
		cfg.WelcomePage = h.deps.BuildWelcome(r.Context(), actor, pageCtx)
	}
	if cfg.WelcomePage.Title == "" {
		cfg.WelcomePage.Title = cfg.Title
	}
	if cfg.WelcomePage.Subtitle == "" {
		cfg.WelcomePage.Subtitle = cfg.Welcome
	}

	if authorized {
		cfg.AllowApprovalModeOverride = h.canOverrideApprovalMode(r.Context(), actor)
		if h.deps.GetWorkspaceMeta != nil {
			root, agentsPath, agentsPreview := h.deps.GetWorkspaceMeta()
			if root != "" {
				cfg.WorkspaceRoot = root
			}
			if agentsPath != "" {
				cfg.AgentsMDPath = agentsPath
				cfg.AgentsMDPreview = agentsPreview
			}
		}
		if h.deps.Uploads != nil {
			cfg.Uploads = UploadConfigPayload{
				Enabled:            true,
				Dir:                h.deps.Uploads.UploadDir(),
				MaxFileBytes:       h.deps.Uploads.MaxFileBytes(),
				MaxFilesPerRequest: h.deps.Uploads.MaxFilesPerRequest(),
				AllowedExtensions:  h.deps.Uploads.AllowedExtensions(),
			}
		}
		if specs := h.getTools(r.Context(), actor); len(specs) > 0 {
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
		if h.deps.GetCommands != nil {
			cfg.Commands = h.deps.GetCommands(r.Context(), actor)
		}
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (h *Handler) hasCustomCSS() bool {
	t := h.deps.UI.Theme
	return strings.TrimSpace(h.deps.CustomCSS) != "" ||
		strings.TrimSpace(t.AccentColor) != "" ||
		strings.TrimSpace(t.SurfaceBg) != "" ||
		strings.TrimSpace(t.SidebarBg) != "" ||
		len(t.Tokens) > 0 ||
		len(t.DarkTokens) > 0
}

func (h *Handler) handleCustomCSS(w http.ResponseWriter, r *http.Request) {
	h.customCSSOnce.Do(func() {
		h.customCSSBody = h.renderCustomCSS()
	})
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	h.serveCachedAssetBytes(w, r, "__custom.css__", h.customCSSBody)
}

func (h *Handler) renderCustomCSS() []byte {
	var sb strings.Builder
	t := h.deps.UI.Theme

	lightVars := make(map[string]string)
	if ac := sanitizeCSSValue(t.AccentColor); ac != "" {
		lightVars["--ak-accent"] = ac
		lightVars["--ak-accent-hover"] = ac
		lightVars["--ak-brand-bg"] = ac
		lightVars["--ak-accent-soft"] = fmt.Sprintf("color-mix(in srgb, %s 12%%, transparent)", ac)
	}
	if sf := sanitizeCSSValue(t.SurfaceBg); sf != "" {
		lightVars["--ak-surface"] = sf
	}
	if sbBg := sanitizeCSSValue(t.SidebarBg); sbBg != "" {
		lightVars["--ak-sidebar-bg"] = sbBg
	}
	for k, v := range t.Tokens {
		if ck, cv := sanitizeCSSVarName(k), sanitizeCSSValue(v); ck != "" && cv != "" {
			lightVars[ck] = cv
		}
	}
	if len(lightVars) > 0 {
		writeCSSBlock(&sb, ":root", lightVars)
	}

	if len(t.DarkTokens) > 0 {
		darkVars := make(map[string]string, len(t.DarkTokens))
		for k, v := range t.DarkTokens {
			if ck, cv := sanitizeCSSVarName(k), sanitizeCSSValue(v); ck != "" && cv != "" {
				darkVars[ck] = cv
			}
		}
		if len(darkVars) > 0 {
			writeCSSBlock(&sb, `:root[data-theme="dark"]`, darkVars)
		}
	}

	if extra := strings.TrimSpace(h.deps.CustomCSS); extra != "" {
		sb.WriteString(extra)
		sb.WriteByte('\n')
	}

	return []byte(sb.String())
}

func writeCSSBlock(sb *strings.Builder, selector string, vars map[string]string) {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sb.WriteString(selector)
	sb.WriteString(" {\n")
	for _, k := range keys {
		sb.WriteString("  ")
		sb.WriteString(k)
		sb.WriteString(": ")
		sb.WriteString(vars[k])
		sb.WriteString(";\n")
	}
	sb.WriteString("}\n")
}

func sanitizeCSSVarName(k string) string {
	k = strings.TrimSpace(k)
	if !strings.HasPrefix(k, "--") {
		return ""
	}
	for _, r := range k {
		if !(r == '-' || r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return k
}

func sanitizeCSSValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || strings.ContainsAny(v, "{};<>") {
		return ""
	}
	return v
}

func (h *Handler) handleHostAssets(w http.ResponseWriter, r *http.Request, rel string) {
	if h.assetsFS == nil {
		http.NotFound(w, r)
		return
	}
	cleaned := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleaned == "" || strings.HasPrefix(cleaned, "..") {
		http.NotFound(w, r)
		return
	}
	if _, err := fs.Stat(h.deps.AssetsFS, cleaned); err != nil {
		http.NotFound(w, r)
		return
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + cleaned
	h.assetsFS.ServeHTTP(w, r2)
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
		!strings.HasPrefix(r.URL.Path, "/assets/") &&
		!strings.HasPrefix(r.URL.Path, "/host-assets/") {
		basePath := r.URL.Path
		if origPath != "" && (strings.HasSuffix(origPath, r.URL.Path) || (r.URL.EscapedPath() != "" && strings.HasSuffix(origPath, r.URL.EscapedPath()))) {
			basePath = origPath
		}
		target := strings.TrimRight(basePath, "/") + "/"
		if origQuery != "" {
			target += "?" + origQuery
		}
		return target, true
	}

	return "", false
}

// authenticate verifies caller identity without writing unauthenticated rejections directly
// to the audit store (avoiding 1:1 DB write amplification from scans; log 401/403 at the host gateway).
func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request) (ActorInfo, bool) {
	if h.deps.ResolveActor == nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated: actor resolver not configured"})
		return ActorInfo{}, false
	}
	actor, err := h.deps.ResolveActor(r.Context(), r)
	if err != nil && errors.Is(err, ErrForbidden) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return ActorInfo{}, false
	}
	if err != nil || strings.TrimSpace(actor.ID) == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return ActorInfo{}, false
	}
	return actor, true
}

func (h *Handler) tryClaimResume(checkpointID string) (func(), bool) {
	h.resumingMu.Lock()
	defer h.resumingMu.Unlock()
	if _, busy := h.resuming[checkpointID]; busy {
		return nil, false
	}
	h.resuming[checkpointID] = struct{}{}
	return func() {
		h.resumingMu.Lock()
		delete(h.resuming, checkpointID)
		h.resumingMu.Unlock()
	}, true
}

func (h *Handler) getSessionWaitTimeout() time.Duration {
	if h.sessionWaitTimeout > 0 {
		return h.sessionWaitTimeout
	}
	return defaultSessionWaitTimeout
}

func (h *Handler) getSSEHeartbeatInterval() time.Duration {
	if h.heartbeatInterval < 0 {
		return 0
	}
	if h.heartbeatInterval > 0 {
		return h.heartbeatInterval
	}
	return defaultSSEHeartbeatInterval
}

// acquireSessionSlot serializes mutating operations on a single session within this Handler instance.
// Lock hierarchy across Handler maps is strictly: quota -> resuming -> sessions.
// Ownership (existing.actorID == actorID) is verified before signaling cancellation so one actor
// cannot disrupt another actor's active stream.
func (h *Handler) acquireSessionSlot(
	parentCtx context.Context,
	sessionID string,
	actorID string,
	cancelExisting bool,
) (slotCtx context.Context, release func(), errStatus int, errMsg string) {
	if sessionID == "" {
		return parentCtx, func() {}, 0, ""
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		h.sessionsMu.Lock()
		if h.sessions == nil {
			h.sessions = make(map[string]*activeSessionSlot)
		}
		existing, busy := h.sessions[sessionID]
		if !busy {
			ctx, cancel := context.WithCancel(parentCtx)
			slot := &activeSessionSlot{
				actorID: actorID,
				cancel:  cancel,
				done:    make(chan struct{}),
			}
			h.sessions[sessionID] = slot
			h.sessionsMu.Unlock()

			var once sync.Once
			rel := func() {
				once.Do(func() {
					cancel()
					h.sessionsMu.Lock()
					if h.sessions[sessionID] == slot {
						delete(h.sessions, sessionID)
					}
					close(slot.done)
					h.sessionsMu.Unlock()
				})
			}
			return ctx, rel, 0, ""
		}
		if existing.actorID != "" && existing.actorID != actorID {
			h.sessionsMu.Unlock()
			return nil, nil, http.StatusForbidden, "forbidden"
		}
		cancelFn := existing.cancel
		waitCh := existing.done
		h.sessionsMu.Unlock()

		if cancelExisting && cancelFn != nil {
			cancelFn()
		}
		if timer == nil {
			timer = time.NewTimer(h.getSessionWaitTimeout())
		}
		select {
		case <-waitCh:
			continue
		case <-timer.C:
			return nil, nil, http.StatusConflict, "previous session operation is still finishing, please retry"
		case <-parentCtx.Done():
			return nil, nil, 0, ""
		}
	}
}

func finalizeInterruptedProduced(res *engine.RunResult, canceled bool) []engine.RecordedMessage {
	placeholder := interruptedPlaceholderError
	suffix := interruptedSuffixError
	if canceled {
		placeholder = interruptedPlaceholderCanceled
		suffix = interruptedSuffixCanceled
	}
	var out []engine.RecordedMessage
	if res != nil && len(res.Produced) > 0 {
		out = make([]engine.RecordedMessage, len(res.Produced))
		copy(out, res.Produced)
	}
	if len(out) > 0 && out[len(out)-1].Role == "assistant" {
		last := &out[len(out)-1]
		trimmed := strings.TrimSpace(last.Content)
		switch {
		case trimmed == "":
			last.Content = placeholder
		case !strings.HasSuffix(trimmed, placeholder):
			last.Content = last.Content + suffix
		}
		return out
	}
	return append(out, engine.RecordedMessage{
		ID:      "msg_" + nextServerRunID(),
		Role:    "assistant",
		Content: placeholder,
	})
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

func hasPrivilegedLogRole(actor ActorInfo) bool {
	for _, r := range actor.Roles {
		switch strings.ToLower(strings.TrimSpace(r)) {
		case "admin", "sre", "ops", "operator", "auditor":
			return true
		}
	}
	return false
}

func (h *Handler) handleListLogs(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.deps.GetAuditLogs == nil {
		writeJSON(w, http.StatusOK, []AuditEntry{})
		return
	}

	q := r.URL.Query()
	actorFilter := actor.ID
	if strings.EqualFold(strings.TrimSpace(q.Get("scope")), "all") {
		if !hasPrivilegedLogRole(actor) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden: scope=all requires privileged role"})
			return
		}
		actorFilter = ""
	}
	limit := 50
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		if n, err := strconv.Atoi(rawLimit); err == nil && n > 0 {
			limit = n
		}
	}
	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		if n, err := strconv.Atoi(rawOffset); err == nil && n >= 0 {
			offset = n
		}
	}

	entries, err := h.deps.GetAuditLogs(r.Context(), AuditLogQuery{
		ActorID:   actorFilter,
		SessionID: strings.TrimSpace(q.Get("sessionId")),
		Action:    strings.TrimSpace(q.Get("action")),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to query audit logs"})
		return
	}
	if entries == nil {
		entries = []AuditEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}

func (h *Handler) handleExecuteCommand(w http.ResponseWriter, r *http.Request, name string) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	cmdName := strings.TrimSpace(strings.TrimPrefix(name, "/"))
	if cmdName == "" || strings.Contains(cmdName, "/") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid command name"})
		return
	}
	if h.deps.ExecuteCommand == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "commands not configured"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		Args        string         `json:"args"`
		SessionID   string         `json:"sessionId"`
		PageContext map[string]any `json:"pageContext"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid command request body"})
			return
		}
	}

	start := time.Now()
	res, err := h.deps.ExecuteCommand(r.Context(), actor, cmdName, body.Args, body.SessionID, body.PageContext)
	dur := time.Since(start)
	redactedArgs := body.Args
	if h.deps.Guardrails != nil {
		g := h.deps.Guardrails(actor, body.SessionID, "cmd-"+cmdName)
		if g.Redact != nil && redactedArgs != "" {
			redactedArgs = g.Redact(redactedArgs)
		}
	}
	if err != nil {
		status := "error"
		code := http.StatusInternalServerError
		if errors.Is(err, ErrNotFound) {
			status = "not_found"
			code = http.StatusNotFound
		} else if errors.Is(err, ErrForbidden) {
			status = "denied"
			code = http.StatusForbidden
		}
		h.emitAudit(r.Context(), AuditEntry{
			SessionID: body.SessionID,
			Actor:     actor,
			Action:    "command.exec",
			ToolName:  "/" + cmdName,
			ToolArgs:  redactedArgs,
			Status:    status,
			Duration:  dur,
			Err:       err.Error(),
		})
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}

	h.emitAudit(r.Context(), AuditEntry{
		SessionID: body.SessionID,
		Actor:     actor,
		Action:    "command.exec",
		ToolName:  "/" + cmdName,
		ToolArgs:  redactedArgs,
		Status:    "ok",
		Duration:  dur,
	})
	writeJSON(w, http.StatusOK, res)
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
		h.emitAudit(r.Context(), AuditEntry{
			SessionID: sessionID,
			Actor:     actor,
			Action:    "session.get",
			Status:    "denied",
			Err:       "cross-actor session access",
		})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	populateSessionAttachmentURLs(sess.Messages)
	sysPrompt, _ := h.deps.BuildPrompt(r.Context(), actor, nil)
	usage := h.estimateStoredUsage(sysPrompt, sess.Messages)
	sess.ContextUsage = &usage
	sess.PendingInterrupt = h.loadPendingForSession(r.Context(), sessionID, actor.ID)
	if h.deps.Uploads != nil {
		if files, uerr := h.deps.Uploads.ListSession(actor.ID, sessionID, 50); uerr == nil && len(files) > 0 {
			atts := make([]datastream.WorkspaceAttachment, len(files))
			for i, f := range files {
				atts[i] = toWorkspaceAttachment(f)
			}
			sess.Attachments = atts
		}
	}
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
	slotCtx, releaseSession, slotStatus, slotMsg := h.acquireSessionSlot(r.Context(), sessionID, actor.ID, false)
	if releaseSession == nil {
		if slotStatus != 0 {
			writeJSON(w, slotStatus, map[string]string{"error": slotMsg})
		}
		return
	}
	defer releaseSession()

	sess, found, err := h.deps.GetSession(slotCtx, sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load session"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "session not found"})
		return
	}
	if sess.ActorID != actor.ID {
		h.emitAudit(r.Context(), AuditEntry{
			SessionID: sessionID,
			Actor:     actor,
			Action:    "session.compact",
			Status:    "denied",
			Err:       "cross-actor session compact",
		})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}

	sysPrompt, _ := h.deps.BuildPrompt(slotCtx, actor, nil)
	beforeUsage := h.estimateStoredUsage(sysPrompt, sess.Messages)

	compacted, didCompact, err := h.compactStoredMessages(slotCtx, sess.Messages, actor, sessionID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "compaction failed: " + err.Error()})
		return
	}
	if didCompact {
		if err := h.deps.ReplaceSession(slotCtx, sessionID, actor.ID, compacted...); err != nil {
			if errors.Is(err, ErrForbidden) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save compacted session"})
			return
		}
		h.emitAudit(slotCtx, AuditEntry{
			SessionID: sessionID,
			Actor:     actor,
			Action:    "session.compact",
			Status:    "ok",
		})
	}

	populateSessionAttachmentURLs(compacted)
	afterUsage := h.estimateStoredUsage(sysPrompt, compacted)
	sess.Messages = compacted
	sess.ContextUsage = &afterUsage

	respPayload := map[string]any{
		"compacted":    didCompact,
		"beforeTokens": beforeUsage.TotalTokens,
		"afterTokens":  afterUsage.TotalTokens,
		"session":      sess,
	}
	if didCompact && len(compacted) > 0 {
		respPayload["summary"] = compacted[0].Content
		respPayload["messageId"] = compacted[0].ID
	}
	writeJSON(w, http.StatusOK, respPayload)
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
	slotCtx, releaseSession, slotStatus, slotMsg := h.acquireSessionSlot(r.Context(), sessionID, actor.ID, true)
	if releaseSession == nil {
		if slotStatus != 0 {
			writeJSON(w, slotStatus, map[string]string{"error": slotMsg})
		}
		return
	}
	defer releaseSession()

	if err := h.deps.DeleteSession(slotCtx, sessionID, actor.ID); err != nil {
		if errors.Is(err, ErrForbidden) {
			h.emitAudit(slotCtx, AuditEntry{
				SessionID: sessionID,
				Actor:     actor,
				Action:    "session.delete",
				Status:    "denied",
				Err:       "cross-actor session delete",
			})
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete session"})
		return
	}
	h.clearPendingInterrupt(slotCtx, sessionID, "")
	if h.deps.Uploads != nil {
		_ = h.deps.Uploads.DeleteSession(actor.ID, sessionID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func toWorkspaceAttachment(f builtin.UploadedFile) datastream.WorkspaceAttachment {
	kind := f.Kind
	if kind == "" {
		kind = builtin.ClassifyMediaKind(f.MediaType, f.IsImage)
	}
	return datastream.WorkspaceAttachment{
		ID:         f.ID,
		Name:       f.Name,
		Path:       f.Path,
		MediaType:  f.MediaType,
		Kind:       kind,
		SizeBytes:  f.SizeBytes,
		IsImage:    f.IsImage,
		URL:        datastream.FormatAttachmentURL(f.Path),
		UploadedAt: f.UploadedAt,
	}
}

func writeUploadError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, builtin.ErrUploadDisabled):
		status = http.StatusNotImplemented
	case errors.Is(err, builtin.ErrUploadForbidden):
		status = http.StatusForbidden
	case errors.Is(err, builtin.ErrUploadNotFound):
		status = http.StatusNotFound
	case errors.Is(err, builtin.ErrUploadTooLarge):
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, builtin.ErrUploadInvalidPath), errors.Is(err, builtin.ErrUploadDisallowedType):
		status = http.StatusBadRequest
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (h *Handler) handleUpload(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.deps.Uploads == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "workspace uploads are not enabled"})
		return
	}

	maxFiles := h.deps.Uploads.MaxFilesPerRequest()
	if maxFiles <= 0 {
		maxFiles = builtin.DefaultMaxUploadFiles
	}
	maxFileBytes := h.deps.Uploads.MaxFileBytes()
	if maxFileBytes <= 0 {
		maxFileBytes = builtin.DefaultMaxUploadBytes
	}
	const hardMaxUploadBody int64 = 256 << 20
	maxBody := maxFileBytes*int64(maxFiles) + (2 << 20)
	if maxBody <= 0 || maxBody > hardMaxUploadBody {
		maxBody = hardMaxUploadBody
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	if err := r.ParseMultipartForm(4 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "upload request exceeds maximum allowed size"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid multipart upload payload"})
		return
	}
	if r.MultipartForm != nil {
		defer func() { _ = r.MultipartForm.RemoveAll() }()
	}

	sessionID := strings.TrimSpace(r.FormValue("sessionId"))
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.URL.Query().Get("sessionId"))
	}

	headers := make([]*multipart.FileHeader, 0, len(r.MultipartForm.File["files"])+len(r.MultipartForm.File["file"]))
	headers = append(headers, r.MultipartForm.File["files"]...)
	headers = append(headers, r.MultipartForm.File["file"]...)
	if len(headers) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no files provided in upload form"})
		return
	}
	if len(headers) > maxFiles {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("too many files in one upload (max %d)", maxFiles)})
		return
	}

	saved := make([]datastream.WorkspaceAttachment, 0, len(headers))
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			for _, prev := range saved {
				_ = h.deps.Uploads.DeleteActorFile(actor.ID, prev.Path)
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "failed to read uploaded file"})
			return
		}
		uf, saveErr := h.deps.Uploads.Save(actor.ID, sessionID, fh.Filename, f)
		_ = f.Close()
		if saveErr != nil {
			for _, prev := range saved {
				_ = h.deps.Uploads.DeleteActorFile(actor.ID, prev.Path)
			}
			writeUploadError(w, saveErr)
			return
		}
		saved = append(saved, toWorkspaceAttachment(uf))
	}

	for _, att := range saved {
		h.emitAudit(r.Context(), AuditEntry{
			SessionID: sessionID,
			Actor:     actor,
			Action:    "workspace.upload",
			ToolName:  att.Name,
			ToolArgs:  att.Path,
			Status:    "ok",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"attachments": saved})
}

func (h *Handler) handleGetUpload(w http.ResponseWriter, r *http.Request, relPath string) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.deps.Uploads == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	absPath, info, err := h.deps.Uploads.ResolveActorFile(actor.ID, relPath)
	if err != nil {
		writeUploadError(w, err)
		return
	}
	f, err := os.Open(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "attachment not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to open attachment"})
		return
	}
	defer f.Close()

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("Cache-Control", "private, max-age=3600")

	if info.IsImage || builtin.IsInlineAudioMime(info.MediaType) {
		w.Header().Set("Content-Type", info.MediaType)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": info.Name}))
	} else {
		ct := info.MediaType
		lowerCT := strings.ToLower(ct)
		if ct == "" || strings.Contains(lowerCT, "html") || strings.Contains(lowerCT, "svg") || strings.Contains(lowerCT, "javascript") || strings.Contains(lowerCT, "xml") {
			ct = "application/octet-stream"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name}))
	}
	http.ServeContent(w, r, info.Name, info.UploadedAt, f)
}

func (h *Handler) handleDeleteUpload(w http.ResponseWriter, r *http.Request, relPath string) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if h.deps.Uploads == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if err := h.deps.Uploads.DeleteActorFile(actor.ID, relPath); err != nil {
		writeUploadError(w, err)
		return
	}
	h.emitAudit(r.Context(), AuditEntry{
		Actor:    actor,
		Action:   "workspace.upload.delete",
		ToolArgs: relPath,
		Status:   "ok",
	})
	w.WriteHeader(http.StatusNoContent)
}

func normalizeBaseMIME(raw string) string {
	return strings.ToLower(strings.TrimSpace(strings.Split(raw, ";")[0]))
}

func (h *Handler) prepareTurnAttachments(ctx context.Context, actor ActorInfo, sessionID string, rawAtts []datastream.WorkspaceAttachment, userMsg datastream.UIMessage, policy MediaPolicy) ([]datastream.WorkspaceAttachment, []datastream.UIMessagePart, int, error) {
	policy = policy.Normalize()
	maxFiles := builtin.DefaultMaxUploadFiles
	if h.deps.Uploads != nil && h.deps.Uploads.MaxFilesPerRequest() > 0 {
		maxFiles = h.deps.Uploads.MaxFilesPerRequest()
	}
	fileParts := userMsg.FileParts()
	if len(rawAtts) > maxFiles || len(fileParts) > maxFiles {
		return nil, nil, http.StatusBadRequest, fmt.Errorf("too many attachments in a single request (max %d)", maxFiles)
	}

	seen := make(map[string]struct{})
	var out []datastream.WorkspaceAttachment
	var inlineOnly []datastream.UIMessagePart
	var newlySaved []string
	rollbackSaved := func() {
		if h.deps.Uploads == nil {
			return
		}
		for _, p := range newlySaved {
			_ = h.deps.Uploads.DeleteActorFile(actor.ID, p)
		}
	}

	mapChatAttErr := func(err error) int {
		switch {
		case errors.Is(err, builtin.ErrUploadForbidden):
			return http.StatusForbidden
		case errors.Is(err, builtin.ErrUploadTooLarge):
			return http.StatusRequestEntityTooLarge
		default:
			return http.StatusBadRequest
		}
	}

	if len(rawAtts) > 0 {
		if h.deps.Uploads == nil {
			return nil, nil, http.StatusBadRequest, errors.New("workspace uploads are not enabled")
		}
		for _, att := range rawAtts {
			relPath := strings.TrimSpace(strings.ReplaceAll(att.Path, "\\", "/"))
			if att.URL != "" {
				parsed, ok := datastream.ParseAttachmentURL(att.URL)
				if !ok {
					return nil, nil, http.StatusBadRequest, errors.New("external or unsupported attachment url; upload attachments via /api/uploads")
				}
				if relPath == "" {
					relPath = parsed
				} else if path.Clean(strings.TrimLeft(relPath, "/")) != path.Clean(strings.TrimLeft(parsed, "/")) {
					return nil, nil, http.StatusBadRequest, errors.New("attachment path does not match attachment url")
				}
			}
			if relPath == "" {
				return nil, nil, http.StatusBadRequest, errors.New("attachment path is required")
			}
			_, info, err := h.deps.Uploads.ResolveActorFile(actor.ID, relPath)
			if err != nil {
				return nil, nil, mapChatAttErr(err), err
			}
			if _, dup := seen[info.Path]; !dup {
				seen[info.Path] = struct{}{}
				wa := toWorkspaceAttachment(info)
				if att.DurationMs > 0 {
					wa.DurationMs = att.DurationMs
				}
				out = append(out, wa)
			}
		}
	}

	for _, fp := range fileParts {
		rawURL := strings.TrimSpace(fp.URL)
		if rawURL == "" {
			continue
		}
		if parsedPath, ok := datastream.ParseAttachmentURL(rawURL); ok {
			if h.deps.Uploads == nil {
				rollbackSaved()
				return nil, nil, http.StatusBadRequest, errors.New("workspace uploads are not enabled")
			}
			_, info, err := h.deps.Uploads.ResolveActorFile(actor.ID, parsedPath)
			if err != nil {
				rollbackSaved()
				return nil, nil, mapChatAttErr(err), err
			}
			if _, dup := seen[info.Path]; !dup {
				if len(out)+len(inlineOnly) >= maxFiles {
					rollbackSaved()
					return nil, nil, http.StatusBadRequest, fmt.Errorf("too many attachments in a single request (max %d)", maxFiles)
				}
				seen[info.Path] = struct{}{}
				out = append(out, toWorkspaceAttachment(info))
			}
			continue
		}

		if strings.HasPrefix(rawURL, "data:") {
			raw, headerMime, ok := decodeBase64DataURL(rawURL, "")
			if !ok || len(raw) == 0 {
				rollbackSaved()
				return nil, nil, http.StatusBadRequest, errors.New("invalid base64 data URL attachment")
			}
			declMime := normalizeBaseMIME(fp.MediaType)
			hdrMime := normalizeBaseMIME(headerMime)
			if declMime != "" && hdrMime != "" && declMime != hdrMime {
				rollbackSaved()
				return nil, nil, http.StatusBadRequest, errors.New("data URL media type mismatch")
			}
			mimeType := hdrMime
			if mimeType == "" {
				mimeType = declMime
			}
			if h.deps.Uploads == nil {
				if len(out)+len(inlineOnly) >= maxFiles {
					return nil, nil, http.StatusBadRequest, fmt.Errorf("too many attachments in a single request (max %d)", maxFiles)
				}
				sniffedMime, kind, supported := builtin.DetectInlineMediaMime(fp.Filename, raw)
				if !supported {
					return nil, nil, http.StatusBadRequest, errors.New("unsupported inline attachment content; only valid image or audio payloads are accepted")
				}
				if mimeType != "" && builtin.ClassifyMediaKind(mimeType, strings.HasPrefix(mimeType, "image/")) != kind {
					return nil, nil, http.StatusBadRequest, errors.New("inline attachment content does not match declared media type")
				}
				maxBytes := policy.MaxInlineImageBytes
				if kind == builtin.AttachmentKindAudio {
					maxBytes = policy.MaxInlineAudioBytes
				}
				if int64(len(raw)) > maxBytes {
					return nil, nil, http.StatusRequestEntityTooLarge, fmt.Errorf("inline %s attachment exceeds limit (%d bytes)", kind, maxBytes)
				}
				normPart := fp
				normPart.Type = "file"
				normPart.MediaType = sniffedMime
				inlineOnly = append(inlineOnly, normPart)
				continue
			}
			if len(out)+len(inlineOnly) >= maxFiles {
				rollbackSaved()
				return nil, nil, http.StatusBadRequest, fmt.Errorf("too many attachments in a single request (max %d)", maxFiles)
			}
			fname := strings.TrimSpace(fp.Filename)
			if fname == "" {
				fname = "attachment" + defaultExtForMime(mimeType)
			}
			uf, err := h.deps.Uploads.Save(actor.ID, sessionID, fname, bytes.NewReader(raw))
			if err != nil {
				rollbackSaved()
				return nil, nil, mapChatAttErr(err), err
			}
			newlySaved = append(newlySaved, uf.Path)
			att := toWorkspaceAttachment(uf)
			if _, dup := seen[att.Path]; !dup {
				seen[att.Path] = struct{}{}
				out = append(out, att)
			}
			h.emitAudit(ctx, AuditEntry{
				SessionID: sessionID,
				Actor:     actor,
				Action:    "workspace.upload",
				ToolName:  att.Name,
				ToolArgs:  att.Path,
				Status:    "ok",
			})
			continue
		}

		rollbackSaved()
		return nil, nil, http.StatusBadRequest, errors.New("external or unsupported attachment url; upload attachments via /api/uploads")
	}

	return out, inlineOnly, http.StatusOK, nil
}

// prepareVisionMessages has been superseded by MaterializeSessionMessages.

func decodeBase64DataURL(rawURL, fallbackMime string) ([]byte, string, bool) {
	if !strings.HasPrefix(rawURL, "data:") {
		return nil, "", false
	}
	header, payload, ok := strings.Cut(strings.TrimPrefix(rawURL, "data:"), ",")
	if !ok || !strings.Contains(strings.ToLower(header), ";base64") {
		return nil, "", false
	}
	mt := strings.TrimSpace(strings.Split(header, ";")[0])
	if mt == "" {
		mt = strings.TrimSpace(fallbackMime)
	}
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(payload)
		if err != nil {
			return nil, "", false
		}
	}
	return raw, mt, true
}

func defaultExtForMime(mimeType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0])) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "text/plain":
		return ".txt"
	case "text/markdown":
		return ".md"
	case "application/json":
		return ".json"
	case "application/pdf":
		return ".pdf"
	case "audio/mpeg", "audio/mp3", "audio/mpeg3", "audio/x-mpeg-3":
		return ".mp3"
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wav", "audio/vnd.wave", "audio/x-pn-wav":
		return ".wav"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/mp4", "audio/x-m4a":
		return ".m4a"
	case "audio/webm":
		return ".webm"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/aac":
		return ".aac"
	default:
		return ".bin"
	}
}

var serverRunIDSeq atomic.Uint64

func nextServerRunID() string {
	return fmt.Sprintf("run-%d-%d", time.Now().UnixNano(), serverRunIDSeq.Add(1))
}

func (h *Handler) handleChat(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	release, denyReason, allowed := h.acquireRunQuota(actor.ID)
	if !allowed {
		h.emitAudit(r.Context(), AuditEntry{
			Actor:  actor,
			Action: "run.quota",
			Status: "rate_limited",
			Err:    denyReason,
		})
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": denyReason})
		return
	}
	defer release()

	if h.deps.GetSession == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "server-managed session store is not configured"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 12<<20) // 12MB to support multimodal inline uploads
	var input datastream.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid chat request body"})
		return
	}
	input.ID = strings.TrimSpace(input.ID)
	userMsg, isRegenerate, parseErr := parseStrictChatTurn(input)
	if parseErr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": parseErr.Error()})
		return
	}
	if input.ID == "" {
		input.ID = "sess-" + nextServerRunID()
	}
	slotCtx, releaseSession, slotStatus, slotMsg := h.acquireSessionSlot(r.Context(), input.ID, actor.ID, true)
	if releaseSession == nil {
		if slotStatus != 0 {
			writeJSON(w, slotStatus, map[string]string{"error": slotMsg})
		}
		return
	}
	defer releaseSession()

	var priorHistory []SessionMessage
	existing, found, err := h.deps.GetSession(slotCtx, input.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load session"})
		return
	}
	if found && existing != nil {
		if existing.ActorID != "" && existing.ActorID != actor.ID {
			h.emitAudit(slotCtx, AuditEntry{
				SessionID: input.ID,
				Actor:     actor,
				Action:    "session.chat",
				Status:    "denied",
				Err:       "cross-actor session access",
			})
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		priorHistory = cloneSessionMessages(existing.Messages)
	}

	modelName, supportsVision, contextWindow, autoCompactThreshold := h.llmInfo()
	mediaPol := h.mediaPolicy(supportsVision)

	var currentUserStored SessionMessage
	var originalTail []SessionMessage
	var turnAttachments []datastream.WorkspaceAttachment
	var inlineOnlyParts []datastream.UIMessagePart
	var userTextForRun string
	if isRegenerate {
		if h.deps.ReplaceSession == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "session regeneration is not supported by store"})
			return
		}
		lastUserIdx := -1
		for i := len(priorHistory) - 1; i >= 0; i-- {
			if strings.EqualFold(strings.TrimSpace(priorHistory[i].Role), "user") {
				lastUserIdx = i
				break
			}
		}
		if lastUserIdx < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no previous user message to regenerate"})
			return
		}
		if targetID := strings.TrimSpace(input.MessageID); targetID != "" {
			lastAssistantID := ""
			for i := len(priorHistory) - 1; i > lastUserIdx; i-- {
				if strings.EqualFold(strings.TrimSpace(priorHistory[i].Role), "assistant") && strings.TrimSpace(priorHistory[i].ID) != "" {
					lastAssistantID = strings.TrimSpace(priorHistory[i].ID)
					break
				}
			}
			lastUserID := strings.TrimSpace(priorHistory[lastUserIdx].ID)
			if targetID != lastAssistantID && targetID != lastUserID {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "only the latest assistant turn can be regenerated"})
				return
			}
		}
		currentUserStored = cloneSessionMessage(priorHistory[lastUserIdx])
		originalTail = cloneSessionMessages(priorHistory[lastUserIdx+1:])
		priorHistory = cloneSessionMessages(priorHistory[:lastUserIdx])
		turnAttachments = sessionAttachmentsToWorkspace(currentUserStored.Attachments)
		userTextForRun = currentUserStored.Content
	} else {
		var attStatus int
		var attErr error
		turnAttachments, inlineOnlyParts, attStatus, attErr = h.prepareTurnAttachments(slotCtx, actor, input.ID, input.Attachments, userMsg, mediaPol)
		if attErr != nil {
			writeJSON(w, attStatus, map[string]string{"error": attErr.Error()})
			return
		}
		userTextForRun = userMsg.TextContent()
		storedContent := userTextForRun
		if storedContent == "" && len(turnAttachments) == 0 && len(inlineOnlyParts) > 0 {
			storedContent = formatInlineOnlyPlaceholder(inlineOnlyParts)
		}
		currentUserStored = SessionMessage{
			ID:          userMsg.ID,
			Role:        "user",
			Content:     storedContent,
			Attachments: workspaceAttachmentsToSession(turnAttachments),
			CreatedAt:   time.Now().UTC(),
		}
	}

	sysPrompt, err := h.deps.BuildPrompt(slotCtx, actor, input.PageContext)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build system prompt"})
		return
	}

	eng := h.currentEngine()
	if eng == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent engine not configured"})
		return
	}

	runID := nextServerRunID()
	start := time.Now()
	h.emitAudit(slotCtx, AuditEntry{
		SessionID: input.ID,
		RunID:     runID,
		Actor:     actor,
		Action:    "run.start",
		Model:     modelName,
		Status:    "ok",
	})

	sw := datastream.NewWriter(w)
	defer func() { _ = sw.WriteDone() }()
	stopHeartbeat := sw.StartHeartbeat(slotCtx, h.getSSEHeartbeatInterval())
	defer stopHeartbeat()

	h.clearPendingInterrupt(slotCtx, input.ID, "")
	guard := h.prepareRunGuardrails(slotCtx, actor, input.ID, runID, modelName, input.ApprovalMode)

	// Automatic context compaction runs strictly against server-managed session history.
	autoCompacted := false
	if autoCompactThreshold > 0 && len(priorHistory)+1 > 4 {
		estSlice := append(cloneSessionMessages(priorHistory), currentUserStored)
		est := h.estimateStoredUsage(sysPrompt, estSlice)
		if float64(est.TotalTokens)/float64(contextWindow) >= autoCompactThreshold {
			if compactedPrior, did, cerr := h.compactStoredMessagesWithTail(slotCtx, priorHistory, 3, false, actor, input.ID, "### 上下文已自动压缩摘要\n\n"); cerr == nil && did {
				afterSlice := append(cloneSessionMessages(compactedPrior), currentUserStored)
				afterTok := h.estimateStoredUsage(sysPrompt, afterSlice).TotalTokens
				priorHistory = compactedPrior
				autoCompacted = true
				h.emitAudit(slotCtx, AuditEntry{
					SessionID: input.ID,
					RunID:     runID,
					Actor:     actor,
					Action:    "session.auto_compact",
					Model:     modelName,
					Status:    "ok",
					Err:       fmt.Sprintf("%d->%d", est.TotalTokens, afterTok),
				})
				compactedData := map[string]any{
					"beforeTokens": est.TotalTokens,
					"afterTokens":  afterTok,
					"auto":         true,
				}
				if len(priorHistory) > 0 {
					compactedData["summary"] = priorHistory[0].Content
					compactedData["messageId"] = priorHistory[0].ID
				}
				_ = sw.WriteChunk(datastream.DataChunk{
					Type: "data-compacted",
					Data: compactedData,
				})
				if !isRegenerate && h.deps.ReplaceSession != nil && input.ID != "" && len(priorHistory) > 0 {
					_ = h.deps.ReplaceSession(slotCtx, input.ID, actor.ID, priorHistory...)
				}
			}
		}
	}

	currentUserForRun := cloneSessionMessage(currentUserStored)
	currentUserForRun.Content = userTextForRun
	combined := append(cloneSessionMessages(priorHistory), currentUserForRun)
	runMessages, updatedCombined, dirtyIndices := MaterializeSessionMessages(
		slotCtx,
		combined,
		inlineOnlyParts,
		mediaPol,
		h.actorAttachmentResolver(actor.ID),
		h.actorAudioTranscriber(actor, input.ID),
		guard.Redact,
	)
	priorDirty := false
	for idx := range dirtyIndices {
		if idx < len(priorHistory) {
			priorDirty = true
			priorHistory[idx] = updatedCombined[idx]
		} else if idx == len(priorHistory) {
			currentUserStored.Attachments = updatedCombined[idx].Attachments
			if isRegenerate {
				priorDirty = true
			}
		}
	}
	if !isRegenerate && priorDirty && h.deps.ReplaceSession != nil && input.ID != "" {
		_ = h.deps.ReplaceSession(slotCtx, input.ID, actor.ID, priorHistory...)
	}
	turnAttachments = sessionAttachmentsToWorkspace(currentUserStored.Attachments)

	var userToPersist *SessionMessage
	if !isRegenerate {
		cp := cloneSessionMessage(currentUserStored)
		userToPersist = &cp
	}
	userIntent := userTextForRun

	var sessionAttachments []datastream.WorkspaceAttachment
	if h.deps.Uploads != nil && strings.TrimSpace(input.ID) != "" {
		if files, lerr := h.deps.Uploads.ListSession(actor.ID, input.ID, 30); lerr == nil {
			sessionAttachments = make([]datastream.WorkspaceAttachment, len(files))
			for i, f := range files {
				sessionAttachments[i] = toWorkspaceAttachment(f)
			}
		}
	}
	turnCtx := datastream.FormatTurnContextWithCapabilities(h.now(), turnAttachments, sessionAttachments, supportsVision, mediaPol.SupportsAudio)
	runMessages = datastream.InjectUserTurnContext(runMessages, turnCtx)

	var res *engine.RunResult
	var runErr error
	var streamWriteErr error
	var lastUsage datastream.ContextUsage
	var pendingFinish *datastream.FinishChunk
	runCtx := withActorRunContext(slotCtx, actor, input.ID, input.PageContext)
	res, runErr = eng.RunStream(runCtx, engine.RunRequest{
		AgentName:       h.deps.AgentName,
		Description:     h.deps.Description,
		SystemPrompt:    sysPrompt,
		ThreadID:        input.ID,
		Messages:        runMessages,
		Tools:           h.getTools(runCtx, actor),
		Guardrails:      guard,
		CheckpointStore: h.deps.Checkpoint,
		EmitToolMeta:    true,
	}, func(ch datastream.Chunk) error {
		if fin, ok := ch.(datastream.FinishChunk); ok {
			cp := fin
			pendingFinish = &cp
			return nil
		}
		if err := sw.WriteChunk(ch); err != nil {
			streamWriteErr = err
			return err
		}
		return nil
	})
	if runErr == nil && pendingFinish != nil {
		lastUsage = h.computeRunUsage(sysPrompt, runMessages, res)
		if err := sw.WriteChunk(datastream.DataChunk{
			Type: "data-usage",
			Data: lastUsage,
		}); err == nil {
			_ = sw.WriteChunk(*pendingFinish)
		}
	}

	saveCtx, saveCancel := detachedSaveContext(slotCtx)
	defer saveCancel()

	saveChatOutcome := func(records []engine.RecordedMessage) {
		if isRegenerate {
			h.replaceTurnRecords(saveCtx, input.ID, actor.ID, modelName, lastUsage.TotalTokens, priorHistory, currentUserStored, records)
			return
		}
		h.persistTurnRecords(saveCtx, input.ID, actor.ID, modelName, lastUsage.TotalTokens, guard.Redact, userToPersist, records)
	}

	if runErr != nil {
		isCanceled := errors.Is(runErr, context.Canceled) || errors.Is(slotCtx.Err(), context.Canceled)
		isCancelLike := isCanceled || (streamWriteErr != nil && errors.Is(runErr, streamWriteErr))
		status := "error"
		if isCanceled {
			status = "canceled"
		} else if errors.Is(runErr, engine.ErrMaxStepsExceeded) ||
			errors.Is(runErr, engine.ErrToolConfirmationRequired) ||
			errors.Is(runErr, engine.ErrToolReadOnlyViolation) {
			status = "denied"
		}
		h.emitAudit(saveCtx, AuditEntry{
			SessionID: input.ID,
			RunID:     runID,
			Actor:     actor,
			Action:    "run.error",
			Model:     modelName,
			Status:    status,
			Duration:  time.Since(start),
			Err:       runErr.Error(),
		})
		if res != nil && res.Interrupted != nil {
			h.savePendingInterrupt(saveCtx, checkpointMeta{
				CheckpointID: res.Interrupted.CheckpointID,
				SessionID:    input.ID,
				ActorID:      actor.ID,
				ApprovalMode: guard.ApprovalMode,
				UserIntent:   userIntent,
				PageContext:  input.PageContext,
				Pending:      res.Interrupted,
				CreatedAt:    time.Now().UTC(),
			})
			saveChatOutcome(res.Produced)
			return
		}
		if hasProducedProgress(res) {
			saveChatOutcome(finalizeInterruptedProduced(res, isCancelLike))
			return
		}
		if isRegenerate {
			// Preserve the prior assistant reply when regeneration ends before making progress.
			if priorDirty && !autoCompacted && h.deps.ReplaceSession != nil && input.ID != "" {
				kept := append(cloneSessionMessages(priorHistory), currentUserStored)
				kept = append(kept, originalTail...)
				_ = h.deps.ReplaceSession(saveCtx, input.ID, actor.ID, kept...)
			}
			return
		}
		if isCancelLike {
			saveChatOutcome(finalizeInterruptedProduced(res, true))
		}
		return
	}

	var produced []engine.RecordedMessage
	if res != nil {
		produced = res.Produced
	}
	if res != nil && res.Interrupted != nil {
		h.savePendingInterrupt(saveCtx, checkpointMeta{
			CheckpointID: res.Interrupted.CheckpointID,
			SessionID:    input.ID,
			ActorID:      actor.ID,
			ApprovalMode: guard.ApprovalMode,
			UserIntent:   userIntent,
			PageContext:  input.PageContext,
			Pending:      res.Interrupted,
			CreatedAt:    time.Now().UTC(),
		})
		h.emitAudit(saveCtx, AuditEntry{
			SessionID: input.ID,
			RunID:     runID,
			Actor:     actor,
			Action:    "run.interrupted",
			Model:     modelName,
			Status:    "interrupted",
			Duration:  time.Since(start),
		})
		saveChatOutcome(produced)
		return
	}

	h.emitAudit(saveCtx, AuditEntry{
		SessionID:        input.ID,
		RunID:            runID,
		Actor:            actor,
		Action:           "run.finish",
		Model:            modelName,
		PromptTokens:     lastUsage.PromptTokens,
		CompletionTokens: lastUsage.CompletionTokens,
		TotalTokens:      lastUsage.TotalTokens,
		Status:           "ok",
		Duration:         time.Since(start),
	})
	saveChatOutcome(produced)
}

func (h *Handler) handleChatResume(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.authenticate(w, r)
	if !ok {
		return
	}

	release, denyReason, allowed := h.acquireRunQuota(actor.ID)
	if !allowed {
		h.emitAudit(r.Context(), AuditEntry{
			Actor:  actor,
			Action: "run.quota",
			Status: "rate_limited",
			Err:    denyReason,
		})
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": denyReason})
		return
	}
	defer release()

	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	var input datastream.ResumeRequest
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid resume request body"})
		return
	}
	input.CheckpointID = strings.TrimSpace(input.CheckpointID)
	input.SessionID = strings.TrimSpace(input.SessionID)
	if input.CheckpointID == "" || len(input.Decisions) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "checkpointId and decisions are required"})
		return
	}

	if h.deps.Checkpoint == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "checkpoint store not configured"})
		return
	}
	releaseResume, claimed := h.tryClaimResume(input.CheckpointID)
	if !claimed {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "checkpoint resume already in progress"})
		return
	}
	defer releaseResume()
	meta, found := h.loadCheckpointMeta(r.Context(), input.CheckpointID)
	if !found || meta == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "checkpoint not found or already resolved"})
		return
	}
	if meta.ActorID != actor.ID {
		h.emitAudit(r.Context(), AuditEntry{
			SessionID: meta.SessionID,
			Actor:     actor,
			Action:    "approval.resume",
			Status:    "denied",
			Err:       "cross-actor checkpoint resume",
		})
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	if input.SessionID != "" && meta.SessionID != "" && input.SessionID != meta.SessionID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "checkpoint does not match session"})
		return
	}
	sessionID := meta.SessionID
	if sessionID == "" {
		sessionID = input.SessionID
	}
	slotCtx, releaseSession, slotStatus, slotMsg := h.acquireSessionSlot(r.Context(), sessionID, actor.ID, false)
	if releaseSession == nil {
		if slotStatus != 0 {
			writeJSON(w, slotStatus, map[string]string{"error": slotMsg})
		}
		return
	}
	defer releaseSession()
	// Re-check checkpoint after acquiring the session slot in case a concurrent turn cleared it.
	if latestMeta, stillFound := h.loadCheckpointMeta(slotCtx, input.CheckpointID); !stillFound || latestMeta == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "checkpoint not found or already resolved"})
		return
	}

	eng := h.currentEngine()
	if eng == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent engine not configured"})
		return
	}
	sysPrompt, err := h.deps.BuildPrompt(slotCtx, actor, meta.PageContext)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to build system prompt"})
		return
	}

	modelName, _, _, _ := h.llmInfo()

	runID := nextServerRunID()
	start := time.Now()
	h.emitAudit(slotCtx, AuditEntry{
		SessionID: sessionID,
		RunID:     runID,
		Actor:     actor,
		Action:    "approval.resume",
		Model:     modelName,
		Status:    "ok",
	})

	modeOverride := input.ApprovalMode
	if modeOverride == "" {
		modeOverride = meta.ApprovalMode
	}
	guard := h.prepareRunGuardrails(slotCtx, actor, sessionID, runID, modelName, modeOverride)
	guard.UserIntent = meta.UserIntent

	decisions := make(map[string]engine.ResumeDecision, len(input.Decisions))
	for id, d := range input.Decisions {
		decisions[id] = engine.ResumeDecision{
			Approved: d.Approved,
			Comment:  d.Comment,
			FormData: d.FormData,
		}
	}

	sw := datastream.NewWriter(w)
	defer func() { _ = sw.WriteDone() }()
	stopHeartbeat := sw.StartHeartbeat(slotCtx, h.getSSEHeartbeatInterval())
	defer stopHeartbeat()

	var res *engine.RunResult
	var streamWriteErr error
	var resumeProgressed bool
	var lastUsage datastream.ContextUsage
	var pendingFinish *datastream.FinishChunk
	resumeCtx := withActorRunContext(slotCtx, actor, sessionID, meta.PageContext)
	res, runErr := eng.ResumeStream(resumeCtx, engine.ResumeRunRequest{
		AgentName:       h.deps.AgentName,
		Description:     h.deps.Description,
		SystemPrompt:    sysPrompt,
		ThreadID:        sessionID,
		CheckpointID:    input.CheckpointID,
		Decisions:       decisions,
		Tools:           h.getTools(resumeCtx, actor),
		Guardrails:      guard,
		CheckpointStore: h.deps.Checkpoint,
		EmitToolMeta:    true,
	}, func(ch datastream.Chunk) error {
		switch ch.(type) {
		case datastream.StartStepChunk, datastream.ToolOutputAvailableChunk, datastream.TextDeltaChunk, datastream.ReasoningDeltaChunk:
			resumeProgressed = true
		case datastream.FinishChunk:
			fin := ch.(datastream.FinishChunk)
			pendingFinish = &fin
			return nil
		}
		if err := sw.WriteChunk(ch); err != nil {
			streamWriteErr = err
			return err
		}
		return nil
	})
	if runErr == nil && pendingFinish != nil {
		lastUsage = h.computeRunUsage(sysPrompt, nil, res)
		if err := sw.WriteChunk(datastream.DataChunk{
			Type: "data-usage",
			Data: lastUsage,
		}); err == nil {
			_ = sw.WriteChunk(*pendingFinish)
		}
	}

	saveCtx, saveCancel := detachedSaveContext(slotCtx)
	defer saveCancel()

	if runErr != nil {
		isCanceled := errors.Is(runErr, context.Canceled) || errors.Is(slotCtx.Err(), context.Canceled)
		isCancelLike := isCanceled || (streamWriteErr != nil && errors.Is(runErr, streamWriteErr))
		status := "error"
		if isCanceled {
			status = "canceled"
		}
		h.emitAudit(saveCtx, AuditEntry{
			SessionID: sessionID,
			RunID:     runID,
			Actor:     actor,
			Action:    "run.error",
			Model:     modelName,
			Status:    status,
			Duration:  time.Since(start),
			Err:       runErr.Error(),
		})
		if res != nil && res.Interrupted != nil {
			if res.Interrupted.CheckpointID != input.CheckpointID {
				h.clearPendingInterrupt(saveCtx, sessionID, input.CheckpointID)
			}
			h.savePendingInterrupt(saveCtx, checkpointMeta{
				CheckpointID: res.Interrupted.CheckpointID,
				SessionID:    sessionID,
				ActorID:      actor.ID,
				ApprovalMode: guard.ApprovalMode,
				UserIntent:   meta.UserIntent,
				PageContext:  meta.PageContext,
				Pending:      res.Interrupted,
				CreatedAt:    time.Now().UTC(),
			})
			h.persistProducedRecords(saveCtx, sessionID, actor.ID, modelName, lastUsage.TotalTokens, res.Produced)
		} else if hasProducedProgress(res) || resumeProgressed {
			h.clearPendingInterrupt(saveCtx, sessionID, input.CheckpointID)
			h.persistProducedRecords(saveCtx, sessionID, actor.ID, modelName, lastUsage.TotalTokens, finalizeInterruptedProduced(res, isCancelLike))
		}
		if res == nil && streamWriteErr == nil {
			_ = sw.WriteChunk(datastream.ErrorChunk{
				Type:      "error",
				ErrorText: runErr.Error(),
			})
		}
		return
	}

	if res != nil && res.Interrupted != nil {
		if res.Interrupted.CheckpointID != input.CheckpointID {
			h.clearPendingInterrupt(saveCtx, sessionID, input.CheckpointID)
		}
		h.savePendingInterrupt(saveCtx, checkpointMeta{
			CheckpointID: res.Interrupted.CheckpointID,
			SessionID:    sessionID,
			ActorID:      actor.ID,
			ApprovalMode: guard.ApprovalMode,
			UserIntent:   meta.UserIntent,
			PageContext:  meta.PageContext,
			Pending:      res.Interrupted,
			CreatedAt:    time.Now().UTC(),
		})
		h.emitAudit(saveCtx, AuditEntry{
			SessionID: sessionID,
			RunID:     runID,
			Actor:     actor,
			Action:    "run.interrupted",
			Model:     modelName,
			Status:    "interrupted",
			Duration:  time.Since(start),
		})
		h.persistProducedMessages(saveCtx, sessionID, actor.ID, modelName, lastUsage.TotalTokens, res)
		return
	}

	h.clearPendingInterrupt(saveCtx, sessionID, input.CheckpointID)
	h.emitAudit(saveCtx, AuditEntry{
		SessionID:        sessionID,
		RunID:            runID,
		Actor:            actor,
		Action:           "run.finish",
		Model:            modelName,
		PromptTokens:     lastUsage.PromptTokens,
		CompletionTokens: lastUsage.CompletionTokens,
		TotalTokens:      lastUsage.TotalTokens,
		Status:           "ok",
		Duration:         time.Since(start),
	})
	h.persistProducedMessages(saveCtx, sessionID, actor.ID, modelName, lastUsage.TotalTokens, res)
}

func detachedSaveContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
}

func hasProducedProgress(res *engine.RunResult) bool {
	return res != nil && (len(res.Produced) > 0 || len(res.ToolDurations) > 0)
}

func (h *Handler) prepareRunGuardrails(ctx context.Context, actor ActorInfo, sessionID, runID, modelName, modeOverride string) engine.GuardrailOptions {
	var guard engine.GuardrailOptions
	if h.deps.Guardrails != nil {
		guard = h.deps.Guardrails(actor, sessionID, runID)
	}
	if guard.ApprovalMode == "" {
		if h.deps.ApprovalMode != "" {
			guard.ApprovalMode = h.deps.ApprovalMode
		} else {
			guard.ApprovalMode = engine.ApprovalModeAuto
		}
	}
	if h.canOverrideApprovalMode(ctx, actor) {
		switch strings.ToLower(strings.TrimSpace(modeOverride)) {
		case engine.ApprovalModeAuto, engine.ApprovalModeYolo, engine.ApprovalModeStrict:
			guard.ApprovalMode = strings.ToLower(strings.TrimSpace(modeOverride))
		}
	}
	if guard.JudgeApproval == nil && h.deps.JudgeApproval != nil {
		guard.JudgeApproval = h.deps.JudgeApproval
	}
	guard.SessionID = sessionID
	guard.OnAutoApproved = func(ctx context.Context, info engine.AutoApprovalInfo) {
		h.emitAudit(ctx, AuditEntry{
			SessionID: sessionID,
			RunID:     runID,
			Actor:     actor,
			Action:    "approval.auto",
			ToolName:  info.ToolName,
			Model:     modelName,
			Status:    info.Mode,
			Err:       info.Reason,
		})
	}
	guard.OnJudgeAudit = func(ctx context.Context, toolName, toolArgs string, res engine.ApprovalJudgeResult, err error, dur time.Duration) {
		status := "allow"
		msg := res.Reason
		if err != nil {
			status = "error"
			msg = err.Error()
		} else if res.RequireHuman {
			status = "require_human"
		}
		h.emitAudit(ctx, AuditEntry{
			SessionID: sessionID,
			RunID:     runID,
			Actor:     actor,
			Action:    "approval.judge",
			ToolName:  toolName,
			ToolArgs:  toolArgs,
			Model:     modelName,
			Status:    status,
			Duration:  dur,
			Err:       msg,
		})
	}
	return guard
}

type checkpointMeta struct {
	CheckpointID string                    `json:"checkpointId"`
	SessionID    string                    `json:"sessionId"`
	ActorID      string                    `json:"actorId"`
	ApprovalMode string                    `json:"approvalMode,omitempty"`
	UserIntent   string                    `json:"userIntent,omitempty"`
	PageContext  map[string]any            `json:"pageContext,omitempty"`
	Pending      *engine.InterruptedResult `json:"pending"`
	CreatedAt    time.Time                 `json:"createdAt"`
}

func withActorRunContext(ctx context.Context, actor ActorInfo, sessionID string, pageCtx map[string]any) context.Context {
	return builtin.WithRunContext(ctx, builtin.RunActor{
		ID:    actor.ID,
		Name:  actor.Name,
		Roles: actor.Roles,
		Meta:  actor.Meta,
	}, sessionID, pageCtx)
}

func cpMetaKey(checkpointID string) string  { return "ak:cpmeta:" + checkpointID }
func sessPendingKey(sessionID string) string { return "ak:sesspending:" + sessionID }

func (h *Handler) savePendingInterrupt(ctx context.Context, meta checkpointMeta) {
	if h.deps.Checkpoint == nil || meta.CheckpointID == "" {
		return
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return
	}
	_ = h.deps.Checkpoint.Set(ctx, cpMetaKey(meta.CheckpointID), b)
	if meta.SessionID != "" {
		_ = h.deps.Checkpoint.Set(ctx, sessPendingKey(meta.SessionID), []byte(meta.CheckpointID))
	}
	h.pruneCheckpointsIfDue(ctx)
}

func (h *Handler) loadCheckpointMeta(ctx context.Context, checkpointID string) (*checkpointMeta, bool) {
	if h.deps.Checkpoint == nil || checkpointID == "" {
		return nil, false
	}
	raw, ok, err := h.deps.Checkpoint.Get(ctx, cpMetaKey(checkpointID))
	if err != nil || !ok || len(raw) == 0 {
		return nil, false
	}
	var meta checkpointMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.CheckpointID == "" {
		return nil, false
	}
	return &meta, true
}

func (h *Handler) loadPendingForSession(ctx context.Context, sessionID, actorID string) *engine.InterruptedResult {
	if h.deps.Checkpoint == nil || sessionID == "" {
		return nil
	}
	rawID, ok, err := h.deps.Checkpoint.Get(ctx, sessPendingKey(sessionID))
	if err != nil || !ok || len(rawID) == 0 {
		return nil
	}
	cpID := strings.TrimSpace(string(rawID))
	if cpID == "" {
		return nil
	}
	meta, found := h.loadCheckpointMeta(ctx, cpID)
	if !found || meta == nil || meta.ActorID != actorID || meta.SessionID != sessionID {
		return nil
	}
	return meta.Pending
}

func (h *Handler) clearPendingInterrupt(ctx context.Context, sessionID, checkpointID string) {
	if h.deps.Checkpoint == nil {
		return
	}
	if checkpointID == "" && sessionID != "" {
		if rawID, ok, err := h.deps.Checkpoint.Get(ctx, sessPendingKey(sessionID)); err == nil && ok && len(rawID) > 0 {
			checkpointID = strings.TrimSpace(string(rawID))
		}
	}
	del := func(key string) {
		if cleaner, ok := h.deps.Checkpoint.(interface {
			Delete(context.Context, string) error
		}); ok {
			_ = cleaner.Delete(ctx, key)
			return
		}
		_ = h.deps.Checkpoint.Set(ctx, key, []byte{})
	}
	if sessionID != "" {
		del(sessPendingKey(sessionID))
	}
	if checkpointID != "" {
		del(cpMetaKey(checkpointID))
		del(checkpointID)
	}
}

func (h *Handler) pruneCheckpointsIfDue(ctx context.Context) {
	if h.deps.CheckpointTTL <= 0 || h.deps.Checkpoint == nil {
		return
	}
	pruner, ok := h.deps.Checkpoint.(interface {
		PruneCheckpoints(context.Context, time.Time) (int64, error)
	})
	if !ok {
		return
	}
	now := time.Now().Unix()
	last := h.lastPruneUnix.Load()
	if now-last < 600 {
		return
	}
	if !h.lastPruneUnix.CompareAndSwap(last, now) {
		return
	}
	cutoff := time.Now().UTC().Add(-h.deps.CheckpointTTL)
	_, _ = pruner.PruneCheckpoints(ctx, cutoff)
}

func (h *Handler) persistTurnRecords(ctx context.Context, sessionID, actorID, modelName string, totalTokens int, redact func(string) string, userMsg *SessionMessage, records []engine.RecordedMessage) {
	if h.deps.AppendSession == nil || sessionID == "" {
		return
	}
	var toStore []SessionMessage
	if userMsg != nil {
		stored := cloneSessionMessage(*userMsg)
		stored.Role = "user"
		if redact != nil {
			stored.Content = redact(stored.Content)
		}
		if stored.CreatedAt.IsZero() {
			stored.CreatedAt = time.Now().UTC()
		}
		toStore = append(toStore, stored)
	}
	h.appendRecordsAndMeta(ctx, sessionID, actorID, modelName, totalTokens, toStore, records)
}

func (h *Handler) persistProducedMessages(ctx context.Context, sessionID, actorID, modelName string, totalTokens int, res *engine.RunResult) {
	var records []engine.RecordedMessage
	if res != nil {
		records = res.Produced
	}
	h.persistProducedRecords(ctx, sessionID, actorID, modelName, totalTokens, records)
}

func (h *Handler) persistProducedRecords(ctx context.Context, sessionID, actorID, modelName string, totalTokens int, records []engine.RecordedMessage) {
	if h.deps.AppendSession == nil || sessionID == "" {
		return
	}
	h.appendRecordsAndMeta(ctx, sessionID, actorID, modelName, totalTokens, nil, records)
}

func (h *Handler) replaceTurnRecords(ctx context.Context, sessionID, actorID, modelName string, totalTokens int, prior []SessionMessage, userMsg SessionMessage, records []engine.RecordedMessage) {
	if h.deps.ReplaceSession == nil || sessionID == "" {
		return
	}
	toStore := append(cloneSessionMessages(prior), cloneSessionMessage(userMsg))
	toStore = append(toStore, recordedToSessionMessages(records)...)
	_ = h.deps.ReplaceSession(ctx, sessionID, actorID, toStore...)
	if h.deps.UpdateSessionMeta != nil && (modelName != "" || totalTokens > 0) {
		_ = h.deps.UpdateSessionMeta(ctx, sessionID, actorID, modelName, totalTokens)
	}
}

func recordedToSessionMessages(records []engine.RecordedMessage) []SessionMessage {
	if len(records) == 0 {
		return nil
	}
	out := make([]SessionMessage, 0, len(records))
	now := time.Now().UTC()
	for _, m := range records {
		out = append(out, SessionMessage{
			ID:         m.ID,
			Role:       m.Role,
			Content:    m.Content,
			Reasoning:  m.Reasoning,
			ToolCallID: m.ToolCallID,
			ToolName:   m.ToolName,
			ToolArgs:   m.ToolArgs,
			CreatedAt:  now,
		})
	}
	return out
}

func (h *Handler) appendRecordsAndMeta(ctx context.Context, sessionID, actorID, modelName string, totalTokens int, base []SessionMessage, records []engine.RecordedMessage) {
	toStore := append(base, recordedToSessionMessages(records)...)
	if len(toStore) > 0 {
		_ = h.deps.AppendSession(ctx, sessionID, actorID, toStore...)
	}
	if h.deps.UpdateSessionMeta != nil && (modelName != "" || totalTokens > 0) {
		_ = h.deps.UpdateSessionMeta(ctx, sessionID, actorID, modelName, totalTokens)
	}
}

func (h *Handler) llmInfo() (model string, supportsVision bool, contextWindow int, autoCompact float64) {
	if h.deps.GetLLMInfo != nil {
		model, supportsVision, contextWindow, autoCompact = h.deps.GetLLMInfo()
	}
	if model == "" {
		if eng := h.currentEngine(); eng != nil && eng.ModelName() != "" {
			model = eng.ModelName()
			supportsVision = eng.SupportsVision()
		}
	}
	if contextWindow <= 0 {
		contextWindow = 128000
	}
	if autoCompact == 0 {
		autoCompact = 0.85
	}
	return model, supportsVision, contextWindow, autoCompact
}

func (h *Handler) maxContextTokens() int {
	_, _, ctxWin, _ := h.llmInfo()
	return ctxWin
}

func (h *Handler) countTokens(s string) int {
	if h.deps.CountTokens != nil {
		return h.deps.CountTokens(s)
	}
	return (len(s) + 3) / 4
}

func (h *Handler) estimateStoredUsage(sysPrompt string, msgs []SessionMessage) datastream.ContextUsage {
	total := h.countTokens(sysPrompt)
	for _, m := range msgs {
		total += h.countTokens(formatStoredMessageForSummary(m)) + 6
	}
	maxTok := h.maxContextTokens()
	return datastream.ContextUsage{
		TotalTokens:      total,
		MaxContextTokens: maxTok,
		Percent:          roundPct(total, maxTok),
		Source:           "estimated",
	}
}

func (h *Handler) computeRunUsage(sysPrompt string, inputMsgs []datastream.UIMessage, res *engine.RunResult) datastream.ContextUsage {
	maxTok := h.maxContextTokens()
	if res != nil && res.TotalTokens > 0 {
		return datastream.ContextUsage{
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
	return datastream.ContextUsage{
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
	return h.compactStoredMessagesWithTail(ctx, msgs, 2, true, actor, sessionID, "### 上下文已压缩摘要\n\n")
}

func (h *Handler) compactStoredMessagesWithTail(ctx context.Context, msgs []SessionMessage, keepTail int, alignToUserBoundary bool, actor ActorInfo, sessionID, heading string) ([]SessionMessage, bool, error) {
	if keepTail < 1 {
		keepTail = 1
	}
	if len(msgs) <= keepTail {
		return msgs, false, nil
	}

	splitIdx := len(msgs) - keepTail
	if alignToUserBoundary {
		for splitIdx > 0 && !strings.EqualFold(msgs[splitIdx].Role, "user") {
			splitIdx--
		}
	} else {
		for splitIdx > 0 && strings.EqualFold(msgs[splitIdx].Role, "tool") {
			splitIdx--
		}
	}
	if splitIdx <= 0 {
		return msgs, false, nil
	}
	older := cloneSessionMessages(msgs[:splitIdx])
	if len(older) == 1 && strings.HasPrefix(older[0].ID, "compact-") {
		return msgs, false, nil
	}
	recent := cloneSessionMessages(msgs[splitIdx:])

	var redact func(string) string
	if h.deps.Guardrails != nil {
		redact = h.deps.Guardrails(actor, sessionID, "compact").Redact
	}
	pol := h.mediaPolicy(false)
	older, _ = ensureAudioTranscripts(ctx, older, h.actorAttachmentResolver(actor.ID), h.actorAudioTranscriber(actor, sessionID), redact, pol.MaxTranscribeAudioBytes)

	var transcript strings.Builder
	for _, m := range older {
		transcript.WriteString(fmt.Sprintf("[%s]: %s\n", m.Role, formatStoredMessageForSummary(m)))
	}

	summary := h.summarizeWithFallback(ctx, transcript.String())
	if redact != nil {
		summary = redact(summary)
	}

	now := time.Now().UTC()
	out := make([]SessionMessage, 0, len(recent)+1)
	out = append(out, SessionMessage{
		ID:        fmt.Sprintf("compact-%d", now.UnixNano()),
		Role:      "assistant",
		Content:   heading + summary,
		CreatedAt: now,
	})
	out = append(out, recent...)
	return out, true, nil
}

const maxSummarizeTranscriptRunes = 48000

func boundSummarizeTranscript(transcript string, maxRunes int) string {
	if maxRunes <= 0 || len(transcript) <= maxRunes {
		return transcript
	}
	runes := []rune(transcript)
	if len(runes) <= maxRunes {
		return transcript
	}
	return "…（更早的对话已截断，仅摘要以下近期内容）\n" + string(runes[len(runes)-maxRunes:])
}

func (h *Handler) summarizeWithFallback(ctx context.Context, transcript string) string {
	if eng := h.currentEngine(); eng != nil {
		bounded := boundSummarizeTranscript(transcript, maxSummarizeTranscriptRunes)
		sumCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		if summary, err := eng.Summarize(sumCtx, bounded); err == nil && strings.TrimSpace(summary) != "" {
			return summary
		}
	}
	trimmed := strings.TrimSpace(transcript)
	count := 0
	for i := range trimmed {
		if count == 600 {
			return trimmed[:i] + "\n…（已按长度截断压缩）"
		}
		count++
	}
	return trimmed
}

func (h *Handler) serveUI(w http.ResponseWriter, r *http.Request, cleanPath string) {
	if frameAncestors := strings.TrimSpace(h.deps.FrameAncestors); frameAncestors != "" {
		csp := "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'; frame-ancestors " + frameAncestors
		w.Header().Set("Content-Security-Policy", csp)
		if frameAncestors == "'self'" {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		} else {
			w.Header().Del("X-Frame-Options")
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
		h.indexHTMLOnce.Do(func() {
			h.indexHTMLBody, h.indexHTMLErr = h.renderIndexHTML()
		})
		if h.indexHTMLErr != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		h.serveCachedAssetBytes(w, r, "__index.html__", h.indexHTMLBody)
		return
	}

	if strings.HasPrefix(relPath, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		ext := strings.ToLower(path.Ext(relPath))
		if ext == ".js" || ext == ".css" || ext == ".svg" || ext == ".html" {
			if data, err := fs.ReadFile(h.staticFS, relPath); err == nil {
				ct := mime.TypeByExtension(ext)
				if ext == ".js" {
					ct = "application/javascript; charset=utf-8"
				} else if ext == ".css" {
					ct = "text/css; charset=utf-8"
				} else if ext == ".svg" {
					ct = "image/svg+xml"
				}
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				}
				h.serveCachedAssetBytes(w, r, relPath, data)
				return
			}
		}
	}

	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + relPath
	h.fileServer.ServeHTTP(w, r2)
}

func (h *Handler) serveCachedAssetBytes(w http.ResponseWriter, r *http.Request, cacheKey string, data []byte) {
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") && len(data) > 512 {
		var compressed []byte
		if cached, ok := h.gzipCache.Load(cacheKey); ok {
			compressed = cached.([]byte)
		} else {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			_, _ = gz.Write(data)
			_ = gz.Close()
			actual, _ := h.gzipCache.LoadOrStore(cacheKey, buf.Bytes())
			compressed = actual.([]byte)
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(compressed)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (h *Handler) renderIndexHTML() ([]byte, error) {
	data, err := fs.ReadFile(h.staticFS, "index.html")
	if err != nil {
		return nil, err
	}
	htmlStr := string(data)
	var links strings.Builder
	if h.hasCustomCSS() {
		links.WriteString(`    <link rel="stylesheet" href="./custom.css" />` + "\n")
	}
	if u := strings.TrimSpace(h.deps.CustomCSSURL); u != "" {
		links.WriteString(`    <link rel="stylesheet" href="` + html.EscapeString(u) + `" />` + "\n")
	}
	if links.Len() > 0 {
		if idx := strings.Index(htmlStr, "</head>"); idx >= 0 {
			htmlStr = htmlStr[:idx] + links.String() + htmlStr[idx:]
		} else {
			htmlStr = links.String() + htmlStr
		}
	}
	return []byte(htmlStr), nil
}

func (h *Handler) emitAudit(ctx context.Context, entry AuditEntry) {
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC()
	}
	if entry.DurationMs == 0 && entry.Duration > 0 {
		entry.DurationMs = entry.Duration.Milliseconds()
	}
	if h.deps.Audit != nil {
		h.deps.Audit(ctx, entry)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

const (
	defaultMaxContextImages        = 3
	defaultMaxInlineImageBytes     = int64(4 << 20)
	defaultMaxContextAudio               = 2
	defaultMaxInlineAudioBytes           = int64(8 << 20)
	defaultMaxTranscribeAudioBytes       = int64(20 << 20)
	defaultMaxTranscriptionsPerTurn      = 4
	defaultMaxTranscriptionsPerCompaction = 8

	triggerSubmitMessage     = "submit-message"
	triggerRegenerateMessage = "regenerate-message"
)

// SessionAttachment mirrors agentkit.StoredAttachment with an optional API playback URL.
type SessionAttachment struct {
	ID         string `json:"id,omitempty"`
	Path       string `json:"path"`
	Name       string `json:"name,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	Kind       string `json:"kind,omitempty"`
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	URL        string `json:"url,omitempty"`
}

// MediaPolicy controls multimodal context window sizing and inline byte limits.
type MediaPolicy struct {
	SupportsVision          bool
	SupportsAudio           bool
	MaxContextImages        int
	MaxInlineImageBytes     int64
	MaxContextAudio         int
	MaxInlineAudioBytes     int64
	MaxTranscribeAudioBytes int64
}

// Normalize fills zero or negative budgets with safe defaults.
func (p MediaPolicy) Normalize() MediaPolicy {
	if p.MaxContextImages <= 0 {
		p.MaxContextImages = defaultMaxContextImages
	}
	if p.MaxInlineImageBytes <= 0 {
		p.MaxInlineImageBytes = defaultMaxInlineImageBytes
	}
	if p.MaxContextAudio <= 0 {
		p.MaxContextAudio = defaultMaxContextAudio
	}
	if p.MaxInlineAudioBytes <= 0 {
		p.MaxInlineAudioBytes = defaultMaxInlineAudioBytes
	}
	if p.MaxTranscribeAudioBytes <= 0 {
		p.MaxTranscribeAudioBytes = defaultMaxTranscribeAudioBytes
	}
	return p
}

// AttachmentResolver resolves a stored relative path into a verified local filesystem path and metadata.
type AttachmentResolver func(relPath string) (absPath string, info builtin.UploadedFile, err error)

// AudioTranscribeFunc transcribes bounded audio bytes into plain text.
type AudioTranscribeFunc func(ctx context.Context, att SessionAttachment, data []byte) (string, error)

func (h *Handler) mediaPolicy(supportsVision bool) MediaPolicy {
	var pol MediaPolicy
	if h.deps.GetMediaPolicy != nil {
		pol = h.deps.GetMediaPolicy()
	}
	if supportsVision {
		pol.SupportsVision = true
	}
	if !pol.SupportsAudio {
		if eng := h.currentEngine(); eng != nil && eng.SupportsAudio() {
			pol.SupportsAudio = true
		}
	}
	return pol.Normalize()
}

func parseStrictChatTurn(input datastream.ChatRequest) (datastream.UIMessage, bool, error) {
	trigger := strings.TrimSpace(input.Trigger)
	switch trigger {
	case triggerRegenerateMessage:
		if strings.TrimSpace(input.ID) == "" {
			return datastream.UIMessage{}, false, errors.New("session id is required for regenerate-message")
		}
		if input.Message != nil || len(input.Messages) > 0 || len(input.Attachments) > 0 {
			return datastream.UIMessage{}, false, errors.New("regenerate-message does not accept client messages or attachments")
		}
		return datastream.UIMessage{}, true, nil
	case "", triggerSubmitMessage:
	default:
		return datastream.UIMessage{}, false, fmt.Errorf("unsupported trigger %q", trigger)
	}

	if input.Message != nil && len(input.Messages) > 0 {
		return datastream.UIMessage{}, false, errors.New("specify either message or messages, not both")
	}

	var msg datastream.UIMessage
	switch {
	case input.Message != nil:
		msg = *input.Message
	case len(input.Messages) == 1:
		msg = input.Messages[0]
	case len(input.Messages) > 1:
		return datastream.UIMessage{}, false, errors.New("conversation history is server-managed; send only the latest user message")
	default:
		return datastream.UIMessage{}, false, errors.New("a single user message is required")
	}

	if !strings.EqualFold(strings.TrimSpace(msg.Role), "user") {
		return datastream.UIMessage{}, false, errors.New("only a single message with role \"user\" is accepted")
	}
	if strings.TrimSpace(msg.TextContent()) == "" && len(msg.FileParts()) == 0 && len(input.Attachments) == 0 {
		return datastream.UIMessage{}, false, errors.New("user message content or attachment is required")
	}
	msg.Role = "user"
	if strings.TrimSpace(msg.ID) == "" {
		msg.ID = "u-" + nextServerRunID()
	}
	return msg, false, nil
}

func cloneSessionMessage(msg SessionMessage) SessionMessage {
	if len(msg.Attachments) > 0 {
		msg.Attachments = append([]SessionAttachment(nil), msg.Attachments...)
	}
	return msg
}

func cloneSessionMessages(msgs []SessionMessage) []SessionMessage {
	if len(msgs) == 0 {
		return nil
	}
	out := make([]SessionMessage, len(msgs))
	for i, m := range msgs {
		out[i] = cloneSessionMessage(m)
	}
	return out
}

func populateSessionAttachmentURLs(msgs []SessionMessage) {
	for i := range msgs {
		for j := range msgs[i].Attachments {
			att := &msgs[i].Attachments[j]
			if strings.TrimSpace(att.Name) == "" && strings.TrimSpace(att.Path) != "" {
				att.Name = path.Base(att.Path)
			}
			if strings.TrimSpace(att.Kind) == "" {
				att.Kind = attachmentKindOf(*att)
			}
			if strings.TrimSpace(att.URL) == "" && strings.TrimSpace(att.Path) != "" {
				att.URL = datastream.FormatAttachmentURL(att.Path)
			}
		}
	}
}

// WorkspaceAttachmentsToSession converts workspace attachments to lightweight persisted references.
func WorkspaceAttachmentsToSession(in []datastream.WorkspaceAttachment) []SessionAttachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]SessionAttachment, len(in))
	for i, a := range in {
		kind := strings.TrimSpace(a.Kind)
		if kind == "" {
			kind = builtin.ClassifyMediaKind(a.MediaType, a.IsImage)
		}
		out[i] = SessionAttachment{
			ID:         a.ID,
			Path:       a.Path,
			Name:       a.Name,
			MediaType:  a.MediaType,
			Kind:       kind,
			SizeBytes:  a.SizeBytes,
			DurationMs: a.DurationMs,
			Transcript: a.Transcript,
		}
	}
	return out
}

func workspaceAttachmentsToSession(in []datastream.WorkspaceAttachment) []SessionAttachment {
	return WorkspaceAttachmentsToSession(in)
}

// SessionAttachmentsToWorkspace adapts persisted session attachments for turn-context rendering.
func SessionAttachmentsToWorkspace(in []SessionAttachment) []datastream.WorkspaceAttachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]datastream.WorkspaceAttachment, len(in))
	for i, a := range in {
		kind := attachmentKindOf(a)
		url := strings.TrimSpace(a.URL)
		if url == "" && strings.TrimSpace(a.Path) != "" {
			url = datastream.FormatAttachmentURL(a.Path)
		}
		out[i] = datastream.WorkspaceAttachment{
			ID:         a.ID,
			Name:       attachmentDisplayName(a),
			Path:       a.Path,
			MediaType:  a.MediaType,
			Kind:       kind,
			SizeBytes:  a.SizeBytes,
			DurationMs: a.DurationMs,
			Transcript: a.Transcript,
			IsImage:    kind == builtin.AttachmentKindImage,
			URL:        url,
		}
	}
	return out
}

func sessionAttachmentsToWorkspace(in []SessionAttachment) []datastream.WorkspaceAttachment {
	return SessionAttachmentsToWorkspace(in)
}

func attachmentDisplayName(att SessionAttachment) string {
	if name := strings.TrimSpace(att.Name); name != "" {
		return name
	}
	if p := strings.TrimSpace(att.Path); p != "" {
		base := path.Base(strings.ReplaceAll(p, "\\", "/"))
		if base != "." && base != "/" && base != "" {
			return base
		}
	}
	return "attachment"
}

func attachmentKindOf(att SessionAttachment) string {
	switch strings.ToLower(strings.TrimSpace(att.Kind)) {
	case builtin.AttachmentKindImage:
		return builtin.AttachmentKindImage
	case builtin.AttachmentKindAudio:
		return builtin.AttachmentKindAudio
	case builtin.AttachmentKindFile:
		return builtin.AttachmentKindFile
	default:
		mt := strings.ToLower(strings.TrimSpace(att.MediaType))
		return builtin.ClassifyMediaKind(mt, strings.HasPrefix(mt, "image/"))
	}
}

func isAttachmentDeletedErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, builtin.ErrUploadNotFound)
}

func formatStoredMessageForSummary(m SessionMessage) string {
	var parts []string
	if text := strings.TrimSpace(m.Content); text != "" {
		parts = append(parts, text)
	}
	for _, att := range m.Attachments {
		name := attachmentDisplayName(att)
		switch attachmentKindOf(att) {
		case builtin.AttachmentKindImage:
			parts = append(parts, fmt.Sprintf("[图片附件: %s]", name))
		case builtin.AttachmentKindAudio:
			if tr := strings.TrimSpace(att.Transcript); tr != "" {
				parts = append(parts, fmt.Sprintf("[音频附件: %s | 转写: %s]", name, tr))
			} else {
				parts = append(parts, fmt.Sprintf("[音频附件: %s]", name))
			}
		default:
			parts = append(parts, fmt.Sprintf("[附件: %s]", name))
		}
	}
	return strings.Join(parts, "\n")
}

func transcribeAttachmentCached(
	ctx context.Context,
	att SessionAttachment,
	resolver AttachmentResolver,
	transcribe AudioTranscribeFunc,
	redact func(string) string,
	maxBytes int64,
) (transcript string, updated bool, deleted bool, forbidden bool, err error) {
	if tr := strings.TrimSpace(att.Transcript); tr != "" {
		return tr, false, false, false, nil
	}
	if resolver == nil || strings.TrimSpace(att.Path) == "" {
		return "", false, false, false, nil
	}
	absPath, info, rerr := resolver(att.Path)
	if rerr != nil {
		return "", false, isAttachmentDeletedErr(rerr), errors.Is(rerr, builtin.ErrUploadForbidden), rerr
	}
	if transcribe == nil {
		return "", false, false, false, nil
	}
	data, readErr := builtin.ReadFileBytesBounded(absPath, maxBytes)
	if readErr != nil {
		return "", false, isAttachmentDeletedErr(readErr), false, readErr
	}
	reqAtt := att
	if strings.TrimSpace(reqAtt.Name) == "" {
		reqAtt.Name = info.Name
	}
	if strings.TrimSpace(reqAtt.MediaType) == "" {
		reqAtt.MediaType = info.MediaType
	}
	if strings.TrimSpace(reqAtt.Kind) == "" {
		reqAtt.Kind = info.Kind
	}
	if reqAtt.SizeBytes == 0 {
		reqAtt.SizeBytes = info.SizeBytes
	}
	rawText, terr := transcribe(ctx, reqAtt, data)
	if terr != nil {
		return "", false, false, false, terr
	}
	text := strings.TrimSpace(rawText)
	if text == "" {
		return "", false, false, false, nil
	}
	if redact != nil {
		text = strings.TrimSpace(redact(text))
	}
	return text, text != "", false, false, nil
}

func ensureAudioTranscripts(
	ctx context.Context,
	msgs []SessionMessage,
	resolver AttachmentResolver,
	transcribe AudioTranscribeFunc,
	redact func(string) string,
	maxBytes int64,
) ([]SessionMessage, map[int]struct{}) {
	out := cloneSessionMessages(msgs)
	dirty := make(map[int]struct{})
	if transcribe == nil || resolver == nil {
		return out, dirty
	}
	attempts := 0
	countedTranscribe := func(ctx context.Context, att SessionAttachment, data []byte) (string, error) {
		attempts++
		return transcribe(ctx, att, data)
	}
	for i := range out {
		if !strings.EqualFold(strings.TrimSpace(out[i].Role), "user") {
			continue
		}
		for j := range out[i].Attachments {
			att := out[i].Attachments[j]
			if attachmentKindOf(att) != builtin.AttachmentKindAudio || strings.TrimSpace(att.Transcript) != "" {
				continue
			}
			if attempts >= defaultMaxTranscriptionsPerCompaction {
				return out, dirty
			}
			tr, changed, _, _, err := transcribeAttachmentCached(ctx, att, resolver, countedTranscribe, redact, maxBytes)
			if err == nil && changed && tr != "" {
				out[i].Attachments[j].Transcript = tr
				dirty[i] = struct{}{}
			}
		}
	}
	return out, dirty
}

// MaterializeSessionMessages transforms server-managed session messages into model input messages.
// It scans backward from the newest turn to fill image and audio sliding-window budgets, preferring
// native audio pass-through when enabled and falling back to cached or freshly computed transcripts.
func MaterializeSessionMessages(
	ctx context.Context,
	msgs []SessionMessage,
	latestInlineParts []datastream.UIMessagePart,
	policy MediaPolicy,
	resolver AttachmentResolver,
	transcribe AudioTranscribeFunc,
	redact func(string) string,
) ([]datastream.UIMessage, []SessionMessage, map[int]struct{}) {
	policy = policy.Normalize()
	updated := cloneSessionMessages(msgs)
	dirty := make(map[int]struct{})

	remainingImages := 0
	if policy.SupportsVision {
		remainingImages = policy.MaxContextImages
	}
	remainingAudio := 0
	if policy.SupportsAudio {
		remainingAudio = policy.MaxContextAudio
	}
	transcribeAttempts := 0
	var countedTranscribe AudioTranscribeFunc
	if transcribe != nil {
		countedTranscribe = func(ctx context.Context, att SessionAttachment, data []byte) (string, error) {
			transcribeAttempts++
			return transcribe(ctx, att, data)
		}
	}

	var reversedOut []datastream.UIMessage
	lastIdx := len(updated) - 1
	for i := lastIdx; i >= 0; i-- {
		m := updated[i]
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "assistant" {
			if m.Content == "" {
				continue
			}
			raw, _ := json.Marshal(m.Content)
			reversedOut = append(reversedOut, datastream.UIMessage{
				ID:      m.ID,
				Role:    "assistant",
				Content: raw,
			})
			continue
		}
		if role != "user" {
			continue
		}

		var revMedia []datastream.UIMessagePart
		var revNotes []string

		if i == lastIdx && len(latestInlineParts) > 0 {
			for j := len(latestInlineParts) - 1; j >= 0; j-- {
				p := latestInlineParts[j]
				mt := strings.ToLower(strings.TrimSpace(p.MediaType))
				name := strings.TrimSpace(p.Filename)
				if name == "" {
					name = "inline-attachment"
				}
				switch {
				case strings.HasPrefix(mt, "image/"):
					if remainingImages > 0 {
						revMedia = append(revMedia, p)
						remainingImages--
					} else if !policy.SupportsVision {
						revNotes = append(revNotes, fmt.Sprintf("[图片附件: %s（当前模型未启用视觉多模态）]", name))
					} else {
						revNotes = append(revNotes, fmt.Sprintf("[图片附件: %s（已超出多模态上下文窗口）]", name))
					}
				case strings.HasPrefix(mt, "audio/"):
					if remainingAudio > 0 && engine.IsNativeOpenAIAudioMIME(mt) {
						revMedia = append(revMedia, p)
						remainingAudio--
					} else if !policy.SupportsAudio {
						revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（当前模型未启用原生音频直传）]", name))
					} else if !engine.IsNativeOpenAIAudioMIME(mt) {
						revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（格式 %s 暂不支持原生音频直传）]", name, mt))
					} else {
						revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（已超出音频上下文窗口）]", name))
					}
				}
			}
		}

		for j := len(m.Attachments) - 1; j >= 0; j-- {
			att := m.Attachments[j]
			name := attachmentDisplayName(att)
			kind := attachmentKindOf(att)
			relPath := strings.TrimSpace(att.Path)

			switch kind {
			case builtin.AttachmentKindImage:
				if resolver != nil && relPath != "" {
					absPath, info, rerr := resolver(relPath)
					if rerr != nil {
						revNotes = append(revNotes, formatMissingAttachmentNote(name, "", rerr))
						continue
					}
					if remainingImages > 0 {
						mt := strings.TrimSpace(info.MediaType)
						if mt == "" {
							mt = att.MediaType
						}
						dataURL, encErr := builtin.EncodeDataURL(absPath, mt, policy.MaxInlineImageBytes)
						if encErr == nil {
							revMedia = append(revMedia, datastream.UIMessagePart{
								Type:      "file",
								MediaType: mt,
								Filename:  name,
								URL:       dataURL,
							})
							remainingImages--
							continue
						}
						if isAttachmentDeletedErr(encErr) {
							revNotes = append(revNotes, fmt.Sprintf("[附件已删除: %s]", name))
						} else {
							revNotes = append(revNotes, fmt.Sprintf("[图片附件: %s（超出内联大小限制，路径: %s）]", name, relPath))
						}
						continue
					}
				}
				if !policy.SupportsVision {
					revNotes = append(revNotes, fmt.Sprintf("[图片附件: %s（当前模型未启用视觉多模态，路径: %s）]", name, relPath))
				} else {
					revNotes = append(revNotes, fmt.Sprintf("[历史图片附件: %s（已超出多模态上下文窗口，路径: %s）]", name, relPath))
				}

			case builtin.AttachmentKindAudio:
				cachedTr := strings.TrimSpace(att.Transcript)
				effectiveMT := strings.TrimSpace(att.MediaType)
				var absPath string
				var info builtin.UploadedFile
				var resolveErr error
				resolved := false
				if resolver != nil && relPath != "" {
					absPath, info, resolveErr = resolver(relPath)
					resolved = true
					if resolveErr == nil && strings.TrimSpace(info.MediaType) != "" {
						effectiveMT = strings.TrimSpace(info.MediaType)
					}
				}
				if resolved && resolveErr != nil {
					revNotes = append(revNotes, formatMissingAttachmentNote(name, cachedTr, resolveErr))
					continue
				}
				if resolved && remainingAudio > 0 && engine.IsNativeOpenAIAudioMIME(effectiveMT) {
					dataURL, encErr := builtin.EncodeDataURL(absPath, effectiveMT, policy.MaxInlineAudioBytes)
					if encErr == nil {
						revMedia = append(revMedia, datastream.UIMessagePart{
							Type:      "file",
							MediaType: effectiveMT,
							Filename:  name,
							URL:       dataURL,
						})
						remainingAudio--
						continue
					}
					if isAttachmentDeletedErr(encErr) {
						revNotes = append(revNotes, formatMissingAttachmentNote(name, cachedTr, encErr))
						continue
					}
				}
				if cachedTr != "" {
					revNotes = append(revNotes, fmt.Sprintf("[音频附件转写 (%s): %s]", name, cachedTr))
					continue
				}
				asrFn := countedTranscribe
				asrCapped := false
				if asrFn != nil && transcribeAttempts >= defaultMaxTranscriptionsPerTurn {
					asrFn = nil
					asrCapped = true
				}
				tr, changed, deleted, forbidden, _ := transcribeAttachmentCached(ctx, att, resolver, asrFn, redact, policy.MaxTranscribeAudioBytes)
				if tr != "" {
					if changed {
						updated[i].Attachments[j].Transcript = tr
						dirty[i] = struct{}{}
					}
					revNotes = append(revNotes, fmt.Sprintf("[音频附件转写 (%s): %s]", name, tr))
					continue
				}
				if deleted {
					revNotes = append(revNotes, fmt.Sprintf("[附件已删除: %s]", name))
					continue
				}
				if forbidden {
					revNotes = append(revNotes, fmt.Sprintf("[附件不可访问: %s]", name))
					continue
				}
				switch {
				case asrCapped:
					revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（已超出单轮自动转写上限，路径: %s）]", name, relPath))
				case !policy.SupportsAudio:
					revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（当前模型未启用原生音频直传，且未生成转写，路径: %s）]", name, relPath))
				case remainingAudio == 0:
					revNotes = append(revNotes, fmt.Sprintf("[历史音频附件: %s（已超出音频上下文窗口，且未生成转写，路径: %s）]", name, relPath))
				case !engine.IsNativeOpenAIAudioMIME(effectiveMT):
					revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（格式 %s 暂不支持原生音频直传，且未生成转写，路径: %s）]", name, effectiveMT, relPath))
				default:
					revNotes = append(revNotes, fmt.Sprintf("[音频附件: %s（超出内联大小限制或读取失败，且未生成转写，路径: %s）]", name, relPath))
				}

			default:
				if resolver != nil && relPath != "" {
					if _, _, rerr := resolver(relPath); rerr != nil {
						revNotes = append(revNotes, formatMissingAttachmentNote(name, "", rerr))
						continue
					}
				}
				if i < lastIdx {
					revNotes = append(revNotes, fmt.Sprintf("[历史附件: %s（路径: %s）]", name, relPath))
				}
			}
		}

		reverseSlice(revMedia)
		reverseSlice(revNotes)

		text := m.Content
		if len(revNotes) > 0 {
			joined := strings.Join(revNotes, "\n")
			if strings.TrimSpace(text) == "" {
				text = joined
			} else {
				text += "\n\n" + joined
			}
		}
		if len(revMedia) > 0 {
			parts := make([]datastream.UIMessagePart, 0, len(revMedia)+1)
			if text != "" {
				parts = append(parts, datastream.UIMessagePart{Type: "text", Text: text})
			}
			parts = append(parts, revMedia...)
			reversedOut = append(reversedOut, datastream.UIMessage{
				ID:    m.ID,
				Role:  "user",
				Parts: parts,
			})
		} else {
			raw, _ := json.Marshal(text)
			reversedOut = append(reversedOut, datastream.UIMessage{
				ID:      m.ID,
				Role:    "user",
				Content: raw,
			})
		}
	}

	reverseSlice(reversedOut)
	return reversedOut, updated, dirty
}

func formatMissingAttachmentNote(name, cachedTranscript string, err error) string {
	prefix := "附件不可用"
	switch {
	case isAttachmentDeletedErr(err):
		prefix = "附件已删除"
	case errors.Is(err, builtin.ErrUploadForbidden):
		prefix = "附件不可访问"
	}
	if cachedTranscript != "" {
		return fmt.Sprintf("[%s: %s | 缓存转写: %s]", prefix, name, cachedTranscript)
	}
	return fmt.Sprintf("[%s: %s]", prefix, name)
}

func reverseSlice[T any](s []T) {
	for i, j := 0, len(s)-1; i < j; i, j = i+1, j-1 {
		s[i], s[j] = s[j], s[i]
	}
}

func formatInlineOnlyPlaceholder(parts []datastream.UIMessagePart) string {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		if n := strings.TrimSpace(p.Filename); n != "" {
			names = append(names, n)
			continue
		}
		mt := strings.ToLower(strings.TrimSpace(p.MediaType))
		switch {
		case strings.HasPrefix(mt, "image/"):
			names = append(names, "image")
		case strings.HasPrefix(mt, "audio/"):
			names = append(names, "audio")
		default:
			names = append(names, "attachment")
		}
	}
	return fmt.Sprintf("[内联附件（未持久化文件）: %s]", strings.Join(names, ", "))
}

func (h *Handler) actorAttachmentResolver(actorID string) AttachmentResolver {
	if h.deps.Uploads == nil {
		return nil
	}
	return func(relPath string) (string, builtin.UploadedFile, error) {
		return h.deps.Uploads.ResolveActorFile(actorID, relPath)
	}
}

func (h *Handler) actorAudioTranscriber(actor ActorInfo, sessionID string) AudioTranscribeFunc {
	if h.deps.TranscribeAudio == nil {
		return nil
	}
	return func(ctx context.Context, att SessionAttachment, data []byte) (string, error) {
		return h.deps.TranscribeAudio(ctx, actor, sessionID, att, data)
	}
}
