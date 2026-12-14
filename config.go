package agentkit

import (
	"context"
	"database/sql"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultMaxSteps limits the maximum LLM/tool reasoning iterations per run.
	DefaultMaxSteps = 16
	// DefaultToolTimeout limits execution time of a single tool invocation.
	DefaultToolTimeout = 30 * time.Second
	// DefaultMaxToolOutputBytes caps tool output bytes before passing to the LLM or storage.
	DefaultMaxToolOutputBytes = 64 * 1024
	// DefaultLLMTimeout is the default HTTP timeout for LLM calls.
	DefaultLLMTimeout = 120 * time.Second
	// DefaultJudgeTimeout is the default timeout for the sidecar ApprovalModeAuto judge call.
	DefaultJudgeTimeout = 30 * time.Second
	// DefaultMaxConcurrentRunsPerActor caps simultaneous in-flight runs per authenticated actor.
	DefaultMaxConcurrentRunsPerActor = 4
	// DefaultRateLimitPerMinute caps chat run requests per minute per authenticated actor.
	DefaultRateLimitPerMinute = 30
	// DefaultMaxContextTokens is the conservative default context window size (128k tokens).
	DefaultMaxContextTokens = 128000
	// DefaultAutoCompactThreshold triggers automatic context compaction when usage exceeds 85%.
	DefaultAutoCompactThreshold = 0.85
	// DefaultMaxPromptSkillBytes caps total inline SKILL.md bytes injected when SkillPromptMode is "auto".
	DefaultMaxPromptSkillBytes = 16 * 1024
	// DefaultCheckpointTTL controls best-effort cleanup of stale HITL checkpoints.
	DefaultCheckpointTTL = 24 * time.Hour
	// DefaultUploadDir is the default workspace-relative directory for uploaded attachments.
	DefaultUploadDir = ".agentkit/uploads"
	// DefaultMaxUploadBytes is the default per-file attachment upload limit (20 MiB).
	DefaultMaxUploadBytes int64 = 20 * 1024 * 1024
	// DefaultMaxUploadFiles is the default maximum number of files per upload request.
	DefaultMaxUploadFiles = 10
	// DefaultMaxContextImages is the default sliding-window cap of inline images sent to a vision model.
	DefaultMaxContextImages = 3
	// DefaultMaxInlineImageBytes is the default per-image byte cap for inline model materialization (4 MiB).
	DefaultMaxInlineImageBytes int64 = 4 * 1024 * 1024
	// DefaultMaxContextAudio is the default sliding-window cap of inline audio clips sent to an audio-capable model.
	DefaultMaxContextAudio = 2
	// DefaultMaxInlineAudioBytes is the default per-audio byte cap for inline model materialization (8 MiB).
	DefaultMaxInlineAudioBytes int64 = 8 * 1024 * 1024
	// DefaultMaxTranscribeAudioBytes is the default per-audio byte cap passed to AudioTranscriber (20 MiB).
	DefaultMaxTranscribeAudioBytes int64 = 20 * 1024 * 1024
)

// Bool returns a pointer to v (convenience helper for optional boolean config fields).
func Bool(v bool) *bool { return &v }

// AudioTranscriptionInput passes bounded audio bytes and metadata to AudioTranscriber.
type AudioTranscriptionInput struct {
	Actor      Actor
	SessionID  string
	Attachment StoredAttachment
	Data       []byte
}

// AudioTranscriber optionally converts audio attachment bytes into plain text transcripts.
type AudioTranscriber interface {
	Transcribe(ctx context.Context, in AudioTranscriptionInput) (string, error)
}

// AudioTranscriberFunc adapts a function to the AudioTranscriber interface.
type AudioTranscriberFunc func(ctx context.Context, in AudioTranscriptionInput) (string, error)

// Transcribe implements AudioTranscriber.
func (f AudioTranscriberFunc) Transcribe(ctx context.Context, in AudioTranscriptionInput) (string, error) {
	return f(ctx, in)
}

// Config holds the configuration for an isolated Agent instance.
// All fields use Go standard library types or agentkit's own framework-agnostic interfaces.
type Config struct {
	// Name identifies this agent instance (used in logs and audit events).
	Name string
	// Description briefly describes the agent's role.
	Description string

	// LLM configures the dedicated OpenAI-compatible model channel.
	LLM LLMConfig
	// UI configures the embedded Web UI (or disables it for headless API mode).
	UI UIConfig

	// Database provides one-stop PostgreSQL or SQLite persistence for sessions, checkpoints, and audit logs.
	Database DatabaseConfig
	// Builtins optionally enables hardened native toolkits (filesystem + image, exec/shell, runtime).
	Builtins BuiltinToolsConfig

	// SystemPrompt is a static system prompt used when PromptProvider is nil.
	SystemPrompt string
	// PromptProvider dynamically builds the system prompt from Actor and PageContext.
	PromptProvider PromptProvider
	// ExtraSystemPrompt appends static instructions after the base system prompt and workspace context.
	ExtraSystemPrompt string
	// PromptExtenders appends dynamic PromptProviders evaluated after ExtraSystemPrompt.
	PromptExtenders []PromptProvider
	// Now optionally overrides the server clock used for per-turn [System Time Context] injection.
	Now func() time.Time

	// ActorResolver authenticates every API request.
	// Security default is fail-closed: if nil or returning an error, API requests are rejected with 401.
	// Returning ErrForbidden rejects the authenticated caller with 403 Forbidden.
	ActorResolver ActorResolver
	// RequireAuthForConfig enforces ActorResolver authentication on GET /api/config as well.
	// Even when false, unauthenticated callers never receive tools, skills, uploads, or workspace metadata.
	RequireAuthForConfig bool
	// ToolFilter optionally restricts which registered tools are visible and executable for each Actor.
	ToolFilter func(ctx context.Context, actor Actor, t Tool) bool
	// ApprovalModeOverridePolicy optionally governs per-actor approval mode override permission.
	// When nil, AllowApprovalModeOverride is used globally.
	ApprovalModeOverridePolicy func(ctx context.Context, actor Actor) bool
	// Redactor sanitizes tool outputs before they reach the LLM or SessionStore.
	// If nil, DefaultRedactor() is applied automatically.
	Redactor Redactor
	// AuditHook receives structured audit events for runs, tools, and slash commands.
	AuditHook AuditHook
	// AuditStore persists structured audit events (auto-wired from Database or MemoryStore when nil).
	AuditStore AuditStore

	// SessionStore persists conversation sessions. Overrides Database-derived store when set.
	SessionStore SessionStore
	// CheckpointStore persists interrupt/resume state for HITL approval and interactive forms.
	CheckpointStore CheckpointStore
	// CheckpointTTL controls automatic pruning of stale HITL checkpoints (default: DefaultCheckpointTTL; <0 disables).
	CheckpointTTL time.Duration

	// MaxSteps caps tool-calling iterations per run (default: DefaultMaxSteps).
	MaxSteps int
	// ToolTimeout caps single tool execution duration (default: DefaultToolTimeout).
	ToolTimeout time.Duration
	// MaxToolOutputBytes caps tool output size in bytes (default: DefaultMaxToolOutputBytes).
	MaxToolOutputBytes int

	// MaxConcurrentRunsPerActor limits simultaneous chat runs per actor (default: 4; <0 disables).
	MaxConcurrentRunsPerActor int
	// RateLimitPerMinute limits chat runs per minute per actor (default: 30; <0 disables).
	RateLimitPerMinute int

	// ReadOnlyMode, when true, blocks execution of any tool whose ReadOnly() returns false.
	ReadOnlyMode bool

	// Workspace configures proactive AGENTS.md and skills loading into the agent system prompt.
	Workspace WorkspaceConfig
	// ApprovalMode controls HITL gating for tools marked RequireConfirm() ("auto", "yolo", or "strict"). Defaults to "auto".
	ApprovalMode ApprovalMode
	// AllowApprovalModeOverride allows clients to select an ApprovalMode per chat request (e.g., via UI composer).
	AllowApprovalModeOverride bool
	// ApprovalJudge optionally overrides the lightweight sidecar LLM check used in ApprovalModeAuto.
	ApprovalJudge ApprovalJudgeFunc

	// TokenCounter optionally overrides the built-in heuristic token estimator.
	TokenCounter TokenCounter
	// AudioTranscriber optionally transcribes uploaded audio attachments to plain text.
	// When LLMConfig.SupportsAudio is enabled, native audio pass-through takes precedence
	// for in-window supported formats; AudioTranscriber serves as the cached fallback when
	// native audio is disabled, unsupported, outside the window, or during context compaction.
	AudioTranscriber AudioTranscriber

	// FrameAncestors optionally overrides the Content-Security-Policy frame-ancestors directive
	// for the embedded UI (default: "'self'" to allow same-origin iframe embedding).
	FrameAncestors string

	// Logger receives SDK diagnostic logs if provided.
	Logger *slog.Logger
}

// LLMConfig configures the independent OpenAI-compatible LLM channel.
type LLMConfig struct {
	BaseURL              string
	APIKey               string
	Model                string
	Temperature          *float32
	MaxTokens            *int
	HTTPTimeout          time.Duration
	HTTPClient           *http.Client
	Headers              map[string]string
	ContextWindow        int
	AutoCompactThreshold float64
	SupportsVision       bool
	SupportsAudio        bool
	MaxContextImages     int
	MaxInlineImageBytes  int64
	MaxContextAudio      int
	MaxInlineAudioBytes  int64
	SupportsReasoning    bool
	ReasoningEffort      string // "low" | "medium" | "high"
	SummaryModel         *LLMConfig
	JudgeModel           *LLMConfig
	JudgeTimeout         time.Duration
}

// DatabaseConfig provides unified PostgreSQL or SQLite storage setup via SDK config.
type DatabaseConfig struct {
	// DB reuses a host-managed *sql.DB connection pool (zero driver dependency in agentkit).
	DB *sql.DB
	// Driver and DSN open a database connection when DB is nil (requires host binary to import the SQL driver).
	Driver string
	DSN    string
	// Dialect specifies DialectPostgres or DialectSQLite (auto-inferred from Driver when empty).
	Dialect SQLDialect
	// TablePrefix prefixes created tables (default: "agentkit_").
	TablePrefix string
	// AutoMigrate creates/migrates tables on startup (default: true).
	AutoMigrate *bool
	// MaxOpenConns and MaxIdleConns apply only when agentkit opens the DB via Driver+DSN.
	MaxOpenConns int
	MaxIdleConns int
}

// BuiltinsReadOnly returns a safe read-only builtin toolkit preset (FS read-only,
// Exec read-only allowlist, Runtime diagnostics, and ask_user form tool).
func BuiltinsReadOnly(workDir string) BuiltinToolsConfig {
	return BuiltinToolsConfig{
		FS:        &BuiltinFSConfig{Enabled: true, RootDir: workDir},
		Exec:      &BuiltinExecConfig{Enabled: true, WorkDir: workDir},
		Runtime:   true,
		HumanForm: true,
	}
}

// BuiltinsStandard returns a balanced operational toolkit preset (FS read+write with confirmation,
// Exec read+shell with confirmation, Runtime diagnostics, and ask_user form tool).
func BuiltinsStandard(workDir string) BuiltinToolsConfig {
	return BuiltinToolsConfig{
		FS: &BuiltinFSConfig{
			Enabled:    true,
			RootDir:    workDir,
			AllowWrite: true,
		},
		Exec: &BuiltinExecConfig{
			Enabled:     true,
			WorkDir:     workDir,
			AllowWrite:  true,
			EnableShell: true,
		},
		Runtime:   true,
		HumanForm: true,
	}
}

// LLMConfigFromEnv populates LLMConfig from environment variables prefixed with prefix
// (default "AGENTKIT_LLM": _BASE_URL, _API_KEY, _MODEL, _CONTEXT_WINDOW, _VISION, _REASONING, _REASONING_EFFORT).
func LLMConfigFromEnv(prefix string) LLMConfig {
	p := strings.TrimRight(strings.TrimSpace(prefix), "_")
	if p == "" {
		p = "AGENTKIT_LLM"
	}
	get := func(suffix string) string {
		return strings.TrimSpace(os.Getenv(p + "_" + suffix))
	}
	cfg := LLMConfig{
		BaseURL:         get("BASE_URL"),
		APIKey:          get("API_KEY"),
		Model:           get("MODEL"),
		ReasoningEffort: get("REASONING_EFFORT"),
	}
	if rawWin := get("CONTEXT_WINDOW"); rawWin != "" {
		if n, err := strconv.Atoi(rawWin); err == nil && n > 0 {
			cfg.ContextWindow = n
		}
	}
	if rawVis := get("VISION"); rawVis != "" {
		cfg.SupportsVision = strings.EqualFold(rawVis, "true") || rawVis == "1"
	}
	if rawAud := get("AUDIO"); rawAud != "" {
		cfg.SupportsAudio = strings.EqualFold(rawAud, "true") || rawAud == "1"
	}
	if rawRsn := get("REASONING"); rawRsn != "" {
		cfg.SupportsReasoning = strings.EqualFold(rawRsn, "true") || rawRsn == "1"
	}
	return cfg
}

// BuiltinToolsConfig controls native built-in toolkits registered automatically by agentkit.New.
type BuiltinToolsConfig struct {
	FS        *BuiltinFSConfig
	Exec      *BuiltinExecConfig
	HTTP      *BuiltinHTTPConfig
	Runtime   bool
	HumanForm bool
}

// ApprovalMode controls human-in-the-loop gating for tools marked RequireConfirm().
type ApprovalMode string

const (
	// ApprovalModeAuto uses a small sidecar LLM risk check to decide whether human approval is required.
	ApprovalModeAuto ApprovalMode = "auto"
	// ApprovalModeYolo bypasses confirmation prompts for RequireConfirm tools (still enforces ReadOnlyMode and ask_user forms).
	ApprovalModeYolo ApprovalMode = "yolo"
	// ApprovalModeStrict always requires explicit human approval for RequireConfirm tools.
	ApprovalModeStrict ApprovalMode = "strict"
)

// NormalizeApprovalMode canonicalizes an approval mode string and reports whether it matched a known mode.
func NormalizeApprovalMode(v string) (ApprovalMode, bool) {
	switch ApprovalMode(strings.ToLower(strings.TrimSpace(v))) {
	case ApprovalModeAuto:
		return ApprovalModeAuto, true
	case ApprovalModeYolo:
		return ApprovalModeYolo, true
	case ApprovalModeStrict:
		return ApprovalModeStrict, true
	default:
		return "", false
	}
}

// ApprovalJudgeInput describes a pending RequireConfirm tool invocation evaluated in ApprovalModeAuto.
type ApprovalJudgeInput struct {
	SessionID   string
	UserIntent  string
	ToolName    string
	Description string
	Arguments   string
	ReadOnly    bool
}

// ApprovalJudgeResult captures the approval judge decision for a tool call.
type ApprovalJudgeResult struct {
	RequireHuman bool   `json:"requireHuman"`
	Reason       string `json:"reason"`
	RiskLevel    string `json:"riskLevel,omitempty"`
}

// ApprovalJudgeFunc decides whether a RequireConfirm tool call needs human approval in ApprovalModeAuto.
type ApprovalJudgeFunc func(ctx context.Context, in ApprovalJudgeInput) (ApprovalJudgeResult, error)

// WorkspaceConfig configures automatic discovery of AGENTS.md and workspace skills.
type WorkspaceConfig struct {
	// Dir points to a host directory containing AGENTS.md and .agents/skills or skills directories.
	Dir string
	// FS provides an embedded fs.FS containing AGENTS.md and skills for single-binary deployments.
	// Layered before Dir so embedded skills/instructions and workspace overrides can combine.
	FS fs.FS
	// AgentsMD provides inline project instructions appended to AGENTS.md.
	AgentsMD string
	// SkillsDirs specifies extra relative skill directories inside the workspace (in addition to ".agents/skills" and "skills").
	SkillsDirs []string
	// SkillPromptMode controls how discovered skills are injected into the system prompt:
	// "auto" (default: inline full SKILL.md bodies when total bytes <= MaxPromptSkillBytes, else summary),
	// "full" (always inline SKILL.md bodies up to MaxPromptSkillBytes), or "summary" (index + load_skill tool).
	SkillPromptMode string
	// MaxPromptSkillBytes caps total inline skill body bytes when injecting into the system prompt. Defaults to 16384.
	MaxPromptSkillBytes int
	// AutoReload reloads workspace AGENTS.md and skills from Dir/FS when building prompts.
	AutoReload bool
	// Uploads configures sandboxed attachment uploads inside Workspace.Dir (or Builtins.FS.RootDir).
	Uploads WorkspaceUploadConfig
}

// WorkspaceUploadConfig configures sandboxed attachment uploads into the workspace.
type WorkspaceUploadConfig struct {
	// Enabled turns workspace attachment uploads on or off.
	// Defaults to disabled when nil; set Enabled to Bool(true) explicitly to allow uploads.
	Enabled *bool
	// Dir sets the workspace-relative directory where uploaded files are stored (default: DefaultUploadDir).
	Dir string
	// MaxFileBytes caps individual uploaded file size in bytes (default: DefaultMaxUploadBytes).
	MaxFileBytes int64
	// MaxFilesPerRequest caps the number of files accepted in a single upload request (default: DefaultMaxUploadFiles).
	MaxFilesPerRequest int
	// AllowedExtensions optionally restricts uploads to specific extensions (e.g. ".log", ".txt", ".png").
	AllowedExtensions []string
}

// BuiltinFSConfig configures native sandboxed filesystem and image tools.
type BuiltinFSConfig struct {
	Enabled        bool
	RootDir        string // defaults to Config.Workspace.Dir or "."
	AllowWrite     bool   // false -> 7 read-only tools only; true -> adds write/edit/move/delete
	RequireConfirm *bool  // defaults to true for write tools
	MaxReadBytes   int
	MaxImageBytes  int
	IgnoredDirs    []string
}

// BuiltinExecConfig configures native sandboxed command (run_cmd) and optional shell (run_shell) tools.
type BuiltinExecConfig struct {
	Enabled             bool
	WorkDir             string // defaults to Config.Workspace.Dir or "."
	AllowedCommands     []string
	Timeout             time.Duration
	MaxOutputBytes      int
	AllowWrite          bool     // false -> strict read-only run_cmd allowlist & arg checks (default)
	RequireConfirm      *bool    // nil -> !AllowWrite ? false : true
	EnableShell         bool     // registers run_shell (/bin/sh -c) when true
	Shell               string   // default "/bin/sh"
	ShellRequireConfirm *bool    // nil -> true
	ShellDenyPatterns   []string // extra denylist substrings
}

// BuiltinHTTPConfig configures allowlisted, SSRF-hardened HTTP probing and optional mutation tools.
type BuiltinHTTPConfig struct {
	Enabled          bool
	AllowedHosts     []string          // required non-empty allowlist (host, host:port, or *.domain)
	AllowPrivateIPs  bool              // false by default: blocks loopback, RFC1918, link-local IPs
	AllowMethods     []string          // non-empty POST/PUT/PATCH/DELETE enables mutating http_request tool
	RequireConfirm   *bool             // defaults to true for mutating http_request
	Timeout          time.Duration     // defaults to 10s
	MaxResponseBytes int               // defaults to 32 KiB
	DefaultHeaders   map[string]string // optional headers included on every outbound request
}

// ThemeConfig customizes colors and CSS tokens of the embedded Enterprise Console UI.
type ThemeConfig struct {
	DefaultMode string            `json:"defaultMode,omitempty"` // "light" | "dark" | "system"
	AccentColor string            `json:"accentColor,omitempty"` // primary accent hex/CSS color
	SurfaceBg   string            `json:"surfaceBg,omitempty"`
	SidebarBg   string            `json:"sidebarBg,omitempty"`
	Tokens      map[string]string `json:"tokens,omitempty"`     // overrides for :root
	DarkTokens  map[string]string `json:"darkTokens,omitempty"` // overrides for :root[data-theme="dark"]
}

// WelcomeCard represents an interactive quick-start card on the welcome screen.
type WelcomeCard struct {
	Category    string `json:"category,omitempty"`
	Icon        string `json:"icon,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	Command     string `json:"command,omitempty"`
}

// WelcomeConfig customizes the embedded UI welcome page.
type WelcomeConfig struct {
	Layout     string        `json:"layout,omitempty"` // "console" | "centered" | "compact"
	Badge      string        `json:"badge,omitempty"`
	LogoURL    string        `json:"logoUrl,omitempty"`
	LogoSVG    string        `json:"logoSvg,omitempty"`
	Title      string        `json:"title,omitempty"`
	Subtitle   string        `json:"subtitle,omitempty"`
	Cards      []WelcomeCard `json:"cards,omitempty"`
	FooterNote string        `json:"footerNote,omitempty"`
}

// UIConfig customizes the embedded Web UI behavior, theming, and welcome page.
type UIConfig struct {
	Title           string                                                           `json:"title"`
	Welcome         string                                                           `json:"welcome"`
	Suggestions     []string                                                         `json:"suggestions,omitempty"`
	DisableUI       bool                                                             `json:"disableUI"`
	Theme           ThemeConfig                                                      `json:"theme,omitempty"`
	WelcomePage     WelcomeConfig                                                    `json:"welcomePage,omitempty"`
	WelcomeProvider func(ctx context.Context, actor Actor, pageCtx PageContext) WelcomeConfig `json:"-"`
	CustomCSS       string                                                           `json:"-"`
	CustomCSSURL    string                                                           `json:"-"`
	AssetsFS        fs.FS                                                            `json:"-"`
}

func (c *Config) applyDefaults() {
	if c.Name == "" {
		c.Name = "agentkit"
	}
	if c.Description == "" {
		c.Description = "Embedded diagnostic and operations AI assistant."
	}
	if c.MaxSteps <= 0 {
		c.MaxSteps = DefaultMaxSteps
	}
	if c.ToolTimeout <= 0 {
		c.ToolTimeout = DefaultToolTimeout
	}
	if c.MaxToolOutputBytes <= 0 {
		c.MaxToolOutputBytes = DefaultMaxToolOutputBytes
	}
	if c.LLM.HTTPTimeout <= 0 {
		c.LLM.HTTPTimeout = DefaultLLMTimeout
	}
	if c.LLM.JudgeTimeout <= 0 {
		c.LLM.JudgeTimeout = DefaultJudgeTimeout
	}
	if c.CheckpointTTL == 0 {
		c.CheckpointTTL = DefaultCheckpointTTL
	}
	if c.MaxConcurrentRunsPerActor == 0 {
		c.MaxConcurrentRunsPerActor = DefaultMaxConcurrentRunsPerActor
	}
	if c.RateLimitPerMinute == 0 {
		c.RateLimitPerMinute = DefaultRateLimitPerMinute
	}

	if c.LLM.ContextWindow <= 0 {
		c.LLM.ContextWindow = DefaultMaxContextTokens
	}
	if c.LLM.AutoCompactThreshold == 0 {
		c.LLM.AutoCompactThreshold = DefaultAutoCompactThreshold
	}

	if c.TokenCounter == nil {
		c.TokenCounter = TokenCounterFunc(EstimateTokens)
	}
	if c.UI.Title == "" {
		c.UI.Title = "AgentKit Assistant"
	}
	if c.UI.Welcome == "" {
		c.UI.Welcome = "Ask me to inspect system state, diagnose issues, or query registered tools."
	}
	if c.FrameAncestors == "" {
		c.FrameAncestors = "'self'"
	}
	if c.Redactor == nil {
		c.Redactor = DefaultRedactor()
	}

	if mode, ok := NormalizeApprovalMode(string(c.ApprovalMode)); ok {
		c.ApprovalMode = mode
	} else {
		c.ApprovalMode = ApprovalModeAuto
	}

	switch strings.ToLower(strings.TrimSpace(c.Workspace.SkillPromptMode)) {
	case "full":
		c.Workspace.SkillPromptMode = "full"
	case "summary":
		c.Workspace.SkillPromptMode = "summary"
	default:
		c.Workspace.SkillPromptMode = "auto"
	}
	if c.Workspace.MaxPromptSkillBytes <= 0 {
		c.Workspace.MaxPromptSkillBytes = DefaultMaxPromptSkillBytes
	}
	if strings.TrimSpace(c.Workspace.Uploads.Dir) == "" {
		c.Workspace.Uploads.Dir = DefaultUploadDir
	}
	if c.Workspace.Uploads.MaxFileBytes <= 0 {
		c.Workspace.Uploads.MaxFileBytes = DefaultMaxUploadBytes
	}
	if c.Workspace.Uploads.MaxFilesPerRequest <= 0 {
		c.Workspace.Uploads.MaxFilesPerRequest = DefaultMaxUploadFiles
	}
}
