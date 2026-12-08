package agentkit

import "time"

const (
	// DefaultMaxSteps limits the maximum LLM/tool reasoning iterations per run.
	DefaultMaxSteps = 8
	// DefaultToolTimeout limits execution time of a single tool invocation.
	DefaultToolTimeout = 15 * time.Second
	// DefaultMaxToolOutputBytes caps tool output bytes before passing to the LLM or storage.
	DefaultMaxToolOutputBytes = 32 * 1024
	// DefaultLLMTimeout is the default HTTP timeout for LLM calls.
	DefaultLLMTimeout = 120 * time.Second
	// DefaultMaxConcurrentRunsPerActor caps simultaneous in-flight runs per authenticated actor.
	DefaultMaxConcurrentRunsPerActor = 4
	// DefaultRateLimitPerMinute caps AG-UI run requests per minute per authenticated actor.
	DefaultRateLimitPerMinute = 30
	// DefaultMaxContextTokens is the default context window size (256k tokens).
	DefaultMaxContextTokens = 256000
	// DefaultAutoCompactThreshold triggers automatic context compaction when usage exceeds 85%.
	DefaultAutoCompactThreshold = 0.85
)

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

	// SystemPrompt is a static system prompt used when PromptProvider is nil.
	SystemPrompt string
	// PromptProvider dynamically builds the system prompt from Actor and PageContext.
	PromptProvider PromptProvider

	// ActorResolver authenticates every API request.
	// Security default is fail-closed: if nil or returning an error, API requests are rejected with 401.
	ActorResolver ActorResolver
	// Redactor sanitizes tool outputs before they reach the LLM or SessionStore.
	// If nil, DefaultRedactor() is applied automatically.
	Redactor Redactor
	// AuditHook receives structured audit events for runs and tool invocations.
	AuditHook AuditHook

	// SessionStore persists conversation sessions. Defaults to an in-memory store if nil.
	SessionStore SessionStore
	// CheckpointStore persists interrupt/resume state for Phase 2 human-in-the-loop confirmation.
	// Defaults to an in-memory store if nil.
	CheckpointStore CheckpointStore

	// MaxSteps caps tool-calling iterations per run (default: DefaultMaxSteps).
	MaxSteps int
	// ToolTimeout caps single tool execution duration (default: DefaultToolTimeout).
	ToolTimeout time.Duration
	// MaxToolOutputBytes caps tool output size in bytes (default: DefaultMaxToolOutputBytes).
	MaxToolOutputBytes int

	// MaxConcurrentRunsPerActor limits simultaneous AG-UI runs per actor (default: 4; <0 disables).
	MaxConcurrentRunsPerActor int
	// RateLimitPerMinute limits AG-UI runs per minute per actor (default: 30; <0 disables).
	RateLimitPerMinute int

	// ReadOnlyMode, when true, blocks execution of any tool whose ReadOnly() returns false.
	ReadOnlyMode bool
	// AllowConfirmRequiredTools allows executing tools with RequireConfirm()==true without a Phase 2
	// human confirmation workflow. Defaults to false (fail-closed) in V1.
	AllowConfirmRequiredTools bool

	// WorkspaceDir optionally points to a project directory containing AGENTS.md and .agents/skills/*/SKILL.md.
	// When set, agentkit auto-loads project instructions and registers a progressive-disclosure load_skill tool.
	WorkspaceDir string

	// MaxContextTokens defines the model context window size for usage metering and auto-compaction
	// (default: 256000).
	MaxContextTokens int
	// AutoCompactThreshold triggers automatic context compaction before a run when estimated context
	// usage exceeds this ratio of MaxContextTokens (default: 0.85; set <0 to disable auto-compaction).
	AutoCompactThreshold float64
	// TokenCounter optionally overrides the built-in heuristic token estimator (e.g. with tiktoken-go).
	TokenCounter TokenCounter

	// FrameAncestors optionally overrides the Content-Security-Policy frame-ancestors directive
	// for the embedded UI (default: "'self'" to allow same-origin iframe embedding).
	FrameAncestors string
}

// LLMConfig configures the independent OpenAI-compatible LLM channel.
type LLMConfig struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature *float32
	MaxTokens   *int
	HTTPTimeout time.Duration
}

// UIConfig customizes the embedded Web UI behavior.
type UIConfig struct {
	Title       string   `json:"title"`
	Welcome     string   `json:"welcome"`
	Suggestions []string `json:"suggestions,omitempty"`
	DisableUI   bool     `json:"disableUI"`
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
	if c.MaxConcurrentRunsPerActor == 0 {
		c.MaxConcurrentRunsPerActor = DefaultMaxConcurrentRunsPerActor
	}
	if c.RateLimitPerMinute == 0 {
		c.RateLimitPerMinute = DefaultRateLimitPerMinute
	}
	if c.MaxContextTokens <= 0 {
		c.MaxContextTokens = DefaultMaxContextTokens
	}
	if c.AutoCompactThreshold == 0 {
		c.AutoCompactThreshold = DefaultAutoCompactThreshold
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
}
