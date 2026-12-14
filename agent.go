// Package agentkit provides a domain-agnostic, embeddable Go Web Agent SDK.
package agentkit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SummerTea/agentkit/internal/builtin"
	"github.com/SummerTea/agentkit/internal/datastream"
	"github.com/SummerTea/agentkit/internal/engine"
	"github.com/SummerTea/agentkit/internal/server"
)

var monotonicIDSeq atomic.Uint64

func nextAuditID() string {
	return fmt.Sprintf("aud-%d-%d", time.Now().UnixNano(), monotonicIDSeq.Add(1))
}

func nextRunID() string {
	return fmt.Sprintf("run-%d-%d", time.Now().UnixNano(), monotonicIDSeq.Add(1))
}

// Attachment describes a file attached to a workspace session.
type Attachment struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	MediaType  string    `json:"mediaType"`
	Kind       string    `json:"kind,omitempty"`
	SizeBytes  int64     `json:"sizeBytes"`
	IsImage    bool      `json:"isImage"`
	URL        string    `json:"url,omitempty"`
	UploadedAt time.Time `json:"uploadedAt"`
}

// Agent represents an isolated, multi-instance-safe Web Agent instance.
// Multiple Agents can coexist in the same Go process and mount on different URL prefixes.
type Agent struct {
	cfg               Config
	mu                sync.RWMutex
	tools             []Tool
	toolIdx           map[string]int
	commands          []SlashCommand
	cmdIdx            map[string]int
	cmdAliases        map[string]string
	workspace         *WorkspaceContext
	uploads           *builtin.UploadStore
	promptProvider    PromptProvider
	extraSystemPrompt string
	promptExtenders   []PromptProvider
	now               func() time.Time
	eng               *engine.Engine
	ownedDB           *sql.DB
	handler           http.Handler
}

// New creates a new isolated Agent instance with the given configuration.
func New(cfg Config) (*Agent, error) {
	cfg.applyDefaults()

	ownedDB, err := initDatabaseAndStores(&cfg)
	if err != nil {
		return nil, err
	}

	eng, err := initEngine(cfg.LLM)
	if err != nil {
		if ownedDB != nil {
			_ = ownedDB.Close()
		}
		return nil, fmt.Errorf("agentkit: initialize llm engine: %w", err)
	}

	a, err := initAgentCore(cfg, eng, ownedDB)
	if err != nil {
		if ownedDB != nil {
			_ = ownedDB.Close()
		}
		return nil, err
	}
	return a, nil
}

// newWithEngine is an internal constructor used by unit tests to inject a mock engine.
func newWithEngine(cfg Config, eng *engine.Engine) (*Agent, error) {
	cfg.applyDefaults()
	ownedDB, err := initDatabaseAndStores(&cfg)
	if err != nil {
		return nil, err
	}
	a, err := initAgentCore(cfg, eng, ownedDB)
	if err != nil {
		if ownedDB != nil {
			_ = ownedDB.Close()
		}
		return nil, err
	}
	return a, nil
}

func initDatabaseAndStores(cfg *Config) (*sql.DB, error) {
	var ownedDB *sql.DB
	if cfg.Database.DB != nil || strings.TrimSpace(cfg.Database.DSN) != "" {
		db := cfg.Database.DB
		dialect := cfg.Database.Dialect
		if dialect == "" && cfg.Database.Driver != "" {
			dialect = inferDialect(cfg.Database.Driver)
		}
		if db == nil {
			driver := strings.TrimSpace(cfg.Database.Driver)
			if driver == "" {
				return nil, errors.New("agentkit: Database.Driver is required when Database.DSN is set")
			}
			opened, err := sql.Open(driver, cfg.Database.DSN)
			if err != nil {
				return nil, fmt.Errorf("agentkit: open database (%s): %w", driver, err)
			}
			if cfg.Database.MaxOpenConns > 0 {
				opened.SetMaxOpenConns(cfg.Database.MaxOpenConns)
			}
			if cfg.Database.MaxIdleConns > 0 {
				opened.SetMaxIdleConns(cfg.Database.MaxIdleConns)
			}
			pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err = opened.PingContext(pingCtx)
			cancel()
			if err != nil {
				_ = opened.Close()
				return nil, fmt.Errorf("agentkit: ping database: %w", err)
			}
			db = opened
			ownedDB = opened
		}
		if dialect == "" {
			dialect = DialectSQLite
		}
		sqlStore, err := NewSQLStore(db, dialect, cfg.Database.TablePrefix)
		if err != nil {
			if ownedDB != nil {
				_ = ownedDB.Close()
			}
			return nil, err
		}
		autoMigrate := cfg.Database.AutoMigrate == nil || *cfg.Database.AutoMigrate
		if autoMigrate {
			migCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := sqlStore.InitSchema(migCtx)
			cancel()
			if err != nil {
				if ownedDB != nil {
					_ = ownedDB.Close()
				}
				return nil, fmt.Errorf("agentkit: init database schema: %w", err)
			}
		}
		if cfg.SessionStore == nil {
			cfg.SessionStore = sqlStore
		}
		if cfg.CheckpointStore == nil {
			cfg.CheckpointStore = sqlStore
		}
		if cfg.AuditStore == nil {
			cfg.AuditStore = sqlStore
		}
	}

	// Reuse AuditStore from an explicitly supplied SessionStore (e.g. *SQLStore or *MemoryStore) when possible.
	if cfg.AuditStore == nil && cfg.SessionStore != nil {
		if as, ok := cfg.SessionStore.(AuditStore); ok {
			cfg.AuditStore = as
		}
	}

	if cfg.SessionStore == nil || cfg.CheckpointStore == nil || cfg.AuditStore == nil {
		mem := NewMemoryStore()
		if cfg.SessionStore == nil {
			cfg.SessionStore = mem
		}
		if cfg.CheckpointStore == nil {
			cfg.CheckpointStore = mem
		}
		if cfg.AuditStore == nil {
			cfg.AuditStore = mem
		}
	}
	return ownedDB, nil
}

func initEngine(llm LLMConfig) (*engine.Engine, error) {
	if llm.Model == "" && llm.BaseURL == "" && llm.APIKey == "" {
		return nil, nil
	}
	return engine.New(context.Background(), toEngineLLMOptions(llm))
}

func toEngineLLMOptions(llm LLMConfig) engine.LLMOptions {
	return toEngineLLMOptionsWithDefault(llm, DefaultLLMTimeout)
}

func toEngineLLMOptionsWithDefault(llm LLMConfig, defaultTimeout time.Duration) engine.LLMOptions {
	timeout := llm.HTTPTimeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	opts := engine.LLMOptions{
		BaseURL:         llm.BaseURL,
		APIKey:          llm.APIKey,
		Model:           llm.Model,
		Temperature:     llm.Temperature,
		MaxTokens:       llm.MaxTokens,
		HTTPTimeout:     timeout,
		HTTPClient:      llm.HTTPClient,
		Headers:         llm.Headers,
		SupportsVision:  llm.SupportsVision,
		SupportsAudio:   llm.SupportsAudio,
		ReasoningEffort: llm.ReasoningEffort,
		JudgeTimeout:    llm.JudgeTimeout,
	}
	if llm.SummaryModel != nil {
		// Preserve zero HTTPTimeout so engine.initSubChatModel inherits the primary model timeout.
		sub := toEngineLLMOptionsWithDefault(*llm.SummaryModel, 0)
		opts.SummaryModel = &sub
	}
	if llm.JudgeModel != nil {
		jm := toEngineLLMOptionsWithDefault(*llm.JudgeModel, 0)
		opts.JudgeModel = &jm
	}
	return opts
}

func initAgentCore(cfg Config, eng *engine.Engine, ownedDB *sql.DB) (*Agent, error) {
	if cfg.PromptProvider == nil {
		cfg.PromptProvider = DefaultPromptProvider(cfg.SystemPrompt)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	wc, err := LoadWorkspace(cfg.Workspace)
	if err != nil {
		return nil, fmt.Errorf("agentkit: load workspace context: %w", err)
	}

	uploads, err := initUploadStore(cfg)
	if err != nil {
		return nil, err
	}

	var extenders []PromptProvider
	for _, ext := range cfg.PromptExtenders {
		if ext != nil {
			extenders = append(extenders, ext)
		}
	}

	a := &Agent{
		cfg:               cfg,
		toolIdx:           make(map[string]int),
		cmdIdx:            make(map[string]int),
		cmdAliases:        make(map[string]string),
		workspace:         wc,
		uploads:           uploads,
		promptProvider:    cfg.PromptProvider,
		extraSystemPrompt: cfg.ExtraSystemPrompt,
		promptExtenders:   extenders,
		now:               nowFn,
		eng:               eng,
		ownedDB:           ownedDB,
	}

	if wc != nil {
		if loadSkillTool := wc.LoadSkillTool(); loadSkillTool != nil {
			a.RegisterTools(loadSkillTool)
		}
	}

	a.registerBuiltinTools()
	a.RegisterCommands(defaultSlashCommands(a)...)

	h, err := a.buildHandler()
	if err != nil {
		return nil, err
	}
	a.handler = h
	return a, nil
}

func resolveUploadRootDir(cfg Config) string {
	if root := strings.TrimSpace(cfg.Workspace.Dir); root != "" {
		return root
	}
	if cfg.Builtins.FS != nil && cfg.Builtins.FS.Enabled {
		if root := strings.TrimSpace(cfg.Builtins.FS.RootDir); root != "" {
			return root
		}
	}
	return ""
}

func initUploadStore(cfg Config) (*builtin.UploadStore, error) {
	if cfg.Workspace.Uploads.Enabled == nil || !*cfg.Workspace.Uploads.Enabled {
		return nil, nil
	}
	rootDir := resolveUploadRootDir(cfg)
	if rootDir == "" {
		return nil, errors.New("agentkit: workspace uploads require Workspace.Dir or Builtins.FS.RootDir")
	}
	store, err := builtin.NewUploadStore(builtin.UploadConfig{
		RootDir:            rootDir,
		UploadDir:          cfg.Workspace.Uploads.Dir,
		MaxFileBytes:       cfg.Workspace.Uploads.MaxFileBytes,
		MaxFilesPerRequest: cfg.Workspace.Uploads.MaxFilesPerRequest,
		AllowedExtensions:  cfg.Workspace.Uploads.AllowedExtensions,
	})
	if err != nil {
		return nil, fmt.Errorf("agentkit: init workspace uploads: %w", err)
	}
	return store, nil
}

func fromBuiltinUploadedFile(f builtin.UploadedFile) Attachment {
	return Attachment{
		ID:         f.ID,
		Name:       f.Name,
		Path:       f.Path,
		MediaType:  f.MediaType,
		Kind:       f.Kind,
		SizeBytes:  f.SizeBytes,
		IsImage:    f.IsImage,
		URL:        datastream.FormatAttachmentURL(f.Path),
		UploadedAt: f.UploadedAt,
	}
}

func toDatastreamAttachment(a Attachment) datastream.WorkspaceAttachment {
	kind := a.Kind
	if kind == "" {
		kind = builtin.ClassifyMediaKind(a.MediaType, a.IsImage)
	}
	return datastream.WorkspaceAttachment{
		ID:         a.ID,
		Name:       a.Name,
		Path:       a.Path,
		MediaType:  a.MediaType,
		Kind:       kind,
		SizeBytes:  a.SizeBytes,
		IsImage:    a.IsImage,
		URL:        a.URL,
		UploadedAt: a.UploadedAt,
	}
}

func (a *Agent) registerBuiltinTools() {
	b := a.cfg.Builtins
	uploadDir := a.cfg.Workspace.Uploads.Dir
	if a.uploads != nil {
		uploadDir = a.uploads.UploadDir()
	}
	if b.FS != nil && b.FS.Enabled {
		root := strings.TrimSpace(b.FS.RootDir)
		if root == "" {
			root = strings.TrimSpace(a.cfg.Workspace.Dir)
		}
		if root == "" {
			root = "."
		}
		specs := builtin.FSTools(builtin.FSOptions{
			RootDir:        root,
			AllowWrite:     b.FS.AllowWrite,
			RequireConfirm: b.FS.RequireConfirm,
			MaxReadBytes:   b.FS.MaxReadBytes,
			MaxImageBytes:  b.FS.MaxImageBytes,
			IgnoredDirs:    b.FS.IgnoredDirs,
			UploadDir:      uploadDir,
		})
		for _, s := range specs {
			a.RegisterTools(wrapBuiltinSpec(s))
		}
	}

	if b.Exec != nil && b.Exec.Enabled {
		wd := strings.TrimSpace(b.Exec.WorkDir)
		if wd == "" {
			wd = strings.TrimSpace(a.cfg.Workspace.Dir)
		}
		if wd == "" {
			wd = "."
		}
		execOpts := builtin.ExecOptions{
			WorkDir:             wd,
			UploadDir:           uploadDir,
			AllowedCommands:     b.Exec.AllowedCommands,
			Timeout:             b.Exec.Timeout,
			MaxOutputBytes:      b.Exec.MaxOutputBytes,
			ReadOnly:            !b.Exec.AllowWrite,
			RequireConfirm:      b.Exec.RequireConfirm,
			EnableShell:         b.Exec.EnableShell,
			Shell:               b.Exec.Shell,
			ShellRequireConfirm: b.Exec.ShellRequireConfirm,
			ShellDenyPatterns:   b.Exec.ShellDenyPatterns,
		}
		a.RegisterTools(wrapBuiltinSpec(builtin.RunCmdTool(execOpts)))
		if b.Exec.EnableShell {
			a.RegisterTools(wrapBuiltinSpec(builtin.RunShellTool(execOpts)))
		}
	}

	if b.Runtime {
		wd := strings.TrimSpace(a.cfg.Workspace.Dir)
		for _, s := range builtin.RuntimeTools(wd) {
			a.RegisterTools(wrapBuiltinSpec(s))
		}
	}

	if b.HumanForm {
		a.RegisterTools(AskUserTool())
	}

	if b.HTTP != nil && b.HTTP.Enabled {
		for _, s := range builtin.HTTPTools(builtin.HTTPOptions{
			AllowedHosts:     b.HTTP.AllowedHosts,
			AllowPrivateIPs:  b.HTTP.AllowPrivateIPs,
			AllowMethods:     b.HTTP.AllowMethods,
			RequireConfirm:   b.HTTP.RequireConfirm,
			Timeout:          b.HTTP.Timeout,
			MaxResponseBytes: b.HTTP.MaxResponseBytes,
			DefaultHeaders:   b.HTTP.DefaultHeaders,
		}) {
			a.RegisterTools(wrapBuiltinSpec(s))
		}
	}
}

type builtinMultimodalWrapper struct {
	spec builtin.MultimodalToolSpec
}

func (w *builtinMultimodalWrapper) Name() string                      { return w.spec.Name() }
func (w *builtinMultimodalWrapper) Description() string               { return w.spec.Description() }
func (w *builtinMultimodalWrapper) ParametersSchema() json.RawMessage { return w.spec.ParametersSchema() }
func (w *builtinMultimodalWrapper) ReadOnly() bool                    { return w.spec.ReadOnly() }
func (w *builtinMultimodalWrapper) RequireConfirm() bool              { return w.spec.RequireConfirm() }
func (w *builtinMultimodalWrapper) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return w.spec.Execute(ctx, args)
}
func (w *builtinMultimodalWrapper) ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*ToolOutput, error) {
	out, err := w.spec.ExecuteMultimodal(ctx, args)
	if err != nil || out == nil {
		return nil, err
	}
	res := &ToolOutput{
		Text:   out.Text,
		Images: make([]ToolImage, len(out.Images)),
	}
	for i, img := range out.Images {
		res.Images[i] = ToolImage{
			Path:      img.Path,
			MimeType:  img.MimeType,
			Base64:    img.Base64,
			URL:       img.URL,
			Width:     img.Width,
			Height:    img.Height,
			SizeBytes: img.SizeBytes,
		}
	}
	return res, nil
}

func wrapBuiltinSpec(spec builtin.ToolSpec) Tool {
	if mt, ok := spec.(builtin.MultimodalToolSpec); ok {
		return &builtinMultimodalWrapper{spec: mt}
	}
	return spec
}

// UpdateLLM hot-swaps the underlying LLM channel without recreating the HTTP Handler.
func (a *Agent) UpdateLLM(llm LLMConfig) error {
	if llm.HTTPTimeout <= 0 {
		llm.HTTPTimeout = DefaultLLMTimeout
	}
	if llm.JudgeTimeout <= 0 {
		llm.JudgeTimeout = DefaultJudgeTimeout
	}
	a.mu.RLock()
	prevWindow := a.cfg.LLM.ContextWindow
	prevCompact := a.cfg.LLM.AutoCompactThreshold
	prevMaxImages := a.cfg.LLM.MaxContextImages
	prevMaxImageBytes := a.cfg.LLM.MaxInlineImageBytes
	prevMaxAudio := a.cfg.LLM.MaxContextAudio
	prevMaxAudioBytes := a.cfg.LLM.MaxInlineAudioBytes
	a.mu.RUnlock()
	if llm.ContextWindow <= 0 {
		llm.ContextWindow = prevWindow
		if llm.ContextWindow <= 0 {
			llm.ContextWindow = DefaultMaxContextTokens
		}
	}
	if llm.AutoCompactThreshold == 0 {
		llm.AutoCompactThreshold = prevCompact
		if llm.AutoCompactThreshold == 0 {
			llm.AutoCompactThreshold = DefaultAutoCompactThreshold
		}
	}
	if llm.MaxContextImages <= 0 {
		llm.MaxContextImages = prevMaxImages
	}
	if llm.MaxInlineImageBytes <= 0 {
		llm.MaxInlineImageBytes = prevMaxImageBytes
	}
	if llm.MaxContextAudio <= 0 {
		llm.MaxContextAudio = prevMaxAudio
	}
	if llm.MaxInlineAudioBytes <= 0 {
		llm.MaxInlineAudioBytes = prevMaxAudioBytes
	}
	nextEng, err := initEngine(llm)
	if err != nil {
		return fmt.Errorf("agentkit: update llm: %w", err)
	}
	a.mu.Lock()
	a.cfg.LLM = llm
	a.eng = nextEng
	a.mu.Unlock()
	return nil
}

// Close releases resources owned by the Agent (such as a *sql.DB opened from DatabaseConfig.Driver+DSN).
func (a *Agent) Close() error {
	var firstErr error
	if a.cfg.SessionStore != nil {
		if err := a.cfg.SessionStore.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if a.ownedDB != nil {
		if err := a.ownedDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RegisterTools registers one or more domain tools on this Agent instance.
// If a tool with the same name already exists, it is replaced.
func (a *Agent) RegisterTools(tools ...Tool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for _, t := range tools {
		if t == nil || t.Name() == "" {
			continue
		}
		if idx, exists := a.toolIdx[t.Name()]; exists {
			a.tools[idx] = t
			continue
		}
		a.toolIdx[t.Name()] = len(a.tools)
		a.tools = append(a.tools, t)
	}
}

// Workspace returns the currently loaded workspace instructions and skills context.
func (a *Agent) Workspace() *WorkspaceContext {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.workspace
}

// ReloadWorkspace re-scans Config.Workspace from FS/Dir and refreshes the workspace prompt supplement and load_skill tool.
func (a *Agent) ReloadWorkspace() error {
	wc, err := LoadWorkspace(a.cfg.Workspace)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.workspace = wc
	if wc != nil {
		if lt := wc.LoadSkillTool(); lt != nil {
			if idx, exists := a.toolIdx[lt.Name()]; exists {
				a.tools[idx] = lt
			} else {
				a.toolIdx[lt.Name()] = len(a.tools)
				a.tools = append(a.tools, lt)
			}
		}
	}
	a.mu.Unlock()
	return nil
}

// SetPromptProvider replaces the base PromptProvider at runtime.
// Passing nil restores DefaultPromptProvider(cfg.SystemPrompt).
func (a *Agent) SetPromptProvider(provider PromptProvider) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if provider == nil {
		provider = DefaultPromptProvider(a.cfg.SystemPrompt)
	}
	a.promptProvider = provider
}

// AppendSystemPrompt appends one or more static system prompt sections at runtime.
func (a *Agent) AppendSystemPrompt(sections ...string) {
	var nonEmpty []string
	for _, s := range sections {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	if len(nonEmpty) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	joined := strings.Join(nonEmpty, "\n\n")
	if strings.TrimSpace(a.extraSystemPrompt) != "" {
		a.extraSystemPrompt = strings.TrimSpace(a.extraSystemPrompt) + "\n\n" + joined
	} else {
		a.extraSystemPrompt = joined
	}
}

// ExtendSystemPrompt appends dynamic PromptProviders evaluated after the base prompt and workspace context.
func (a *Agent) ExtendSystemPrompt(extenders ...PromptProvider) {
	var valid []PromptProvider
	for _, ext := range extenders {
		if ext != nil {
			valid = append(valid, ext)
		}
	}
	if len(valid) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.promptExtenders = append(a.promptExtenders, valid...)
}

// SaveAttachment stores an uploaded file into the actor/session workspace directory.
func (a *Agent) SaveAttachment(_ context.Context, actor Actor, sessionID, filename string, r io.Reader) (Attachment, error) {
	if a.uploads == nil {
		return Attachment{}, builtin.ErrUploadDisabled
	}
	saved, err := a.uploads.Save(actor.ID, sessionID, filename, r)
	if err != nil {
		return Attachment{}, err
	}
	return fromBuiltinUploadedFile(saved), nil
}

// ListSessionAttachments returns attachments uploaded by actor in sessionID.
func (a *Agent) ListSessionAttachments(_ context.Context, actor Actor, sessionID string) ([]Attachment, error) {
	if a.uploads == nil {
		return nil, nil
	}
	files, err := a.uploads.ListSession(actor.ID, sessionID, 0)
	if err != nil {
		return nil, err
	}
	out := make([]Attachment, len(files))
	for i, f := range files {
		out[i] = fromBuiltinUploadedFile(f)
	}
	return out, nil
}

// RegisterCommands registers one or more /xxx slash commands on this Agent instance.
// Commands with the same normalized name replace prior registrations.
func (a *Agent) RegisterCommands(cmds ...SlashCommand) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for _, c := range cmds {
		norm := normalizeCommandName(c.Name)
		if norm == "" {
			continue
		}
		c.Name = norm
		if c.Kind == "" {
			c.Kind = CommandKindPrompt
		}
		if idx, exists := a.cmdIdx[norm]; exists {
			// Clear old aliases pointing to this command before updating.
			for al, target := range a.cmdAliases {
				if target == norm {
					delete(a.cmdAliases, al)
				}
			}
			a.commands[idx] = c
		} else {
			a.cmdIdx[norm] = len(a.commands)
			a.commands = append(a.commands, c)
		}
		for _, al := range c.Aliases {
			nal := normalizeCommandName(al)
			if nal != "" && nal != norm {
				a.cmdAliases[nal] = norm
			}
		}
	}
}

// Handler returns a standard net/http.Handler exposing the Data Stream API and embedded UI.
func (a *Agent) Handler() http.Handler {
	return a.handler
}

// HandlerAt wraps Handler() with http.StripPrefix for the given mount path (e.g. "/_agent").
func (a *Agent) HandlerAt(prefix string) http.Handler {
	norm := normalizeMountPrefix(prefix)
	if norm == "" || norm == "/" {
		return a.handler
	}
	return http.StripPrefix(norm, a.handler)
}

// Mount registers this Agent onto a standard http.ServeMux at prefix (handling both
// exact "/prefix" and subtree "/prefix/" requests).
func (a *Agent) Mount(mux *http.ServeMux, prefix string) {
	if mux == nil {
		return
	}
	norm := normalizeMountPrefix(prefix)
	if norm == "" || norm == "/" {
		mux.Handle("/", a.handler)
		return
	}
	h := http.StripPrefix(norm, a.handler)
	mux.Handle(norm, h)
	mux.Handle(norm+"/", h)
}

func normalizeMountPrefix(prefix string) string {
	p := strings.TrimSpace(prefix)
	if p == "" || p == "/" {
		return p
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "/"
	}
	return p
}

// AutoApprovalRecord describes an operation automatically approved under Auto or YOLO mode.
type AutoApprovalRecord struct {
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	Mode       string `json:"mode"`
	RiskLevel  string `json:"riskLevel,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// InterruptRequestInfo describes one pending human approval or form request.
type InterruptRequestInfo struct {
	InterruptID string    `json:"interruptId"`
	Kind        string    `json:"kind"`
	ToolCallID  string    `json:"toolCallId,omitempty"`
	ToolName    string    `json:"toolName"`
	ToolDesc    string    `json:"toolDesc,omitempty"`
	Arguments   string    `json:"arguments,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	RiskLevel   string    `json:"riskLevel,omitempty"`
	Form        *FormSpec `json:"form,omitempty"`
}

// InterruptedSummary reports a paused programmatic run awaiting human confirmation or form input.
type InterruptedSummary struct {
	CheckpointID string                 `json:"checkpointId"`
	Requests     []InterruptRequestInfo `json:"requests"`
}

// RunInput configures a direct Go in-process invocation via Agent.Run.
type RunInput struct {
	SessionID         string
	Actor             Actor
	Prompt            string
	PageContext       PageContext
	ApprovalMode      ApprovalMode
	ExtraSystemPrompt string
	Attachments       []Attachment
	OnTextDelta       func(delta string)
}

// RunOutput summarizes the completed (or paused) result of Agent.Run.
type RunOutput struct {
	SessionID        string
	Text             string
	Reasoning        string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	ToolDurations    map[string]int64
	AutoApprovals    []AutoApprovalRecord
	Interrupted      *InterruptedSummary
}

// Ask executes a single programmatic prompt in-process without HTTP transport and returns the assistant text.
func (a *Agent) Ask(ctx context.Context, actor Actor, prompt string) (string, error) {
	out, err := a.Run(ctx, RunInput{
		Actor:  actor,
		Prompt: prompt,
	})
	if err != nil {
		return "", err
	}
	if out.Interrupted != nil {
		return "", fmt.Errorf("agentkit: run paused for human input (checkpoint=%s)", out.Interrupted.CheckpointID)
	}
	return out.Text, nil
}

// Run executes an agent turn programmatically inside the Go process (reusing configured prompt,
// workspace, tools, guardrails, session persistence, and audit hooks).
func (a *Agent) Run(ctx context.Context, in RunInput) (*RunOutput, error) {
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" && len(in.Attachments) == 0 {
		return nil, errors.New("agentkit: RunInput.Prompt is required")
	}
	eng := a.snapshotEngine()
	if eng == nil {
		return nil, errors.New("agentkit: llm engine not configured")
	}

	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		sessionID = nextRunID()
	}

	modelName := eng.ModelName()
	cfgModel, supportsVision, _, _ := a.snapshotLLMInfo()
	if modelName == "" {
		modelName = cfgModel
	}
	if !supportsVision {
		supportsVision = eng.SupportsVision()
	}

	turnAtts, err := a.resolveRunAttachments(in.Actor.ID, in.Attachments)
	if err != nil {
		return nil, err
	}
	var sessAtts []datastream.WorkspaceAttachment
	if a.uploads != nil && strings.TrimSpace(in.Actor.ID) != "" {
		if files, lerr := a.uploads.ListSession(in.Actor.ID, sessionID, 30); lerr == nil {
			for _, f := range files {
				sessAtts = append(sessAtts, toDatastreamAttachment(fromBuiltinUploadedFile(f)))
			}
		}
	}

	var priorHistory []server.SessionMessage
	if a.cfg.SessionStore != nil {
		if sess, ok, err := a.cfg.SessionStore.GetSession(ctx, sessionID); err == nil && ok && sess != nil {
			if in.Actor.ID != "" && sess.ActorID != "" && sess.ActorID != in.Actor.ID {
				return nil, ErrForbidden
			}
			priorHistory = storedMessagesToServer(sess.Messages)
		}
	}
	userMsgID := fmt.Sprintf("u-%d", time.Now().UnixNano())
	currentUserServer := server.SessionMessage{
		ID:          userMsgID,
		Role:        "user",
		Content:     prompt,
		Attachments: server.WorkspaceAttachmentsToSession(turnAtts),
		CreatedAt:   time.Now().UTC(),
	}

	mediaPol := a.snapshotMediaPolicy()
	if supportsVision {
		mediaPol.SupportsVision = true
	}
	if eng.SupportsAudio() {
		mediaPol.SupportsAudio = true
	}

	runID := nextRunID()
	start := time.Now()
	guard := a.buildGuardrails(in.Actor, sessionID, runID, modelName, in.ApprovalMode)

	combined := make([]server.SessionMessage, 0, len(priorHistory)+1)
	combined = append(combined, priorHistory...)
	combined = append(combined, currentUserServer)
	uiMsgs, updatedCombined, dirtyIndices := server.MaterializeSessionMessages(
		ctx,
		combined,
		nil,
		mediaPol,
		a.runAttachmentResolver(in.Actor.ID),
		a.runAudioTranscriber(in.Actor, sessionID),
		guard.Redact,
	)
	priorDirty := false
	for idx := range dirtyIndices {
		if idx < len(priorHistory) {
			priorDirty = true
			priorHistory[idx] = updatedCombined[idx]
		} else if idx == len(priorHistory) {
			currentUserServer.Attachments = updatedCombined[idx].Attachments
		}
	}
	if priorDirty && a.cfg.SessionStore != nil {
		_ = a.cfg.SessionStore.ReplaceMessages(ctx, sessionID, in.Actor.ID, serverMessagesToStored(priorHistory)...)
	}
	turnAtts = server.SessionAttachmentsToWorkspace(currentUserServer.Attachments)

	turnCtx := datastream.FormatTurnContextWithCapabilities(a.now(), turnAtts, sessAtts, mediaPol.SupportsVision, mediaPol.SupportsAudio)
	engMsgs := datastream.InjectUserTurnContext(uiMsgs, turnCtx)

	sysPrompt, err := a.buildSystemPrompt(ctx, in.Actor, in.PageContext, in.ExtraSystemPrompt)
	if err != nil {
		return nil, err
	}

	a.recordAuditEvent(ctx, AuditEvent{
		SessionID: sessionID,
		RunID:     runID,
		Actor:     in.Actor,
		Action:    "run.start",
		Model:     modelName,
		Status:    "ok",
	})

	runCtx := WithRunContext(ctx, in.Actor, sessionID, in.PageContext)

	var textBuf, reasonBuf strings.Builder
	res, runErr := eng.RunStream(runCtx, engine.RunRequest{
		AgentName:       a.cfg.Name,
		Description:     a.cfg.Description,
		SystemPrompt:    sysPrompt,
		ThreadID:        sessionID,
		Messages:        engMsgs,
		Guardrails:      guard,
		CheckpointStore: a.cfg.CheckpointStore,
		Tools:           a.snapshotToolsForActor(ctx, in.Actor),
		EmitToolMeta:    false,
	}, func(ch datastream.Chunk) error {
		switch c := ch.(type) {
		case datastream.TextDeltaChunk:
			textBuf.WriteString(c.Delta)
			if in.OnTextDelta != nil {
				in.OnTextDelta(c.Delta)
			}
		case datastream.ReasoningDeltaChunk:
			reasonBuf.WriteString(c.Delta)
		}
		return nil
	})
	if runErr != nil {
		auditCtx := ctx
		if ctx.Err() != nil {
			var auditCancel context.CancelFunc
			auditCtx, auditCancel = context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer auditCancel()
		}
		a.recordAuditEvent(auditCtx, AuditEvent{
			SessionID: sessionID,
			RunID:     runID,
			Actor:     in.Actor,
			Action:    "run.error",
			Model:     modelName,
			Status:    "error",
			Duration:  time.Since(start),
			Err:       runErr.Error(),
		})
		return nil, runErr
	}

	out := &RunOutput{
		SessionID: sessionID,
		Text:      textBuf.String(),
		Reasoning: reasonBuf.String(),
	}
	if res != nil {
		out.PromptTokens = res.PromptTokens
		out.CompletionTokens = res.CompletionTokens
		out.TotalTokens = res.TotalTokens
		out.ToolDurations = res.ToolDurations
		for _, aa := range res.AutoApprovals {
			out.AutoApprovals = append(out.AutoApprovals, AutoApprovalRecord{
				ToolCallID: aa.ToolCallID,
				ToolName:   aa.ToolName,
				Mode:       aa.Mode,
				RiskLevel:  aa.RiskLevel,
				Reason:     aa.Reason,
			})
		}
		if res.Interrupted != nil {
			sum := &InterruptedSummary{CheckpointID: res.Interrupted.CheckpointID}
			for _, r := range res.Interrupted.Requests {
				sum.Requests = append(sum.Requests, InterruptRequestInfo{
					InterruptID: r.InterruptID,
					Kind:        string(r.Kind),
					ToolCallID:  r.ToolCallID,
					ToolName:    r.ToolName,
					ToolDesc:    r.ToolDesc,
					Arguments:   r.Arguments,
					Reason:      r.Reason,
					RiskLevel:   r.RiskLevel,
					Form:        r.Form,
				})
			}
			out.Interrupted = sum
		} else if out.Text == "" {
			for i := len(res.Produced) - 1; i >= 0; i-- {
				if res.Produced[i].Role == "assistant" && res.Produced[i].Content != "" {
					out.Text = res.Produced[i].Content
					break
				}
			}
		}
	}

	if a.cfg.SessionStore != nil {
		storedUser := prompt
		if guard.Redact != nil {
			storedUser = guard.Redact(storedUser)
		}
		toSave := []StoredMessage{{
			ID:          userMsgID,
			Role:        "user",
			Content:     storedUser,
			Attachments: serverAttachmentsToStored(currentUserServer.Attachments),
			CreatedAt:   time.Now().UTC(),
		}}
		if res != nil {
			for _, m := range res.Produced {
				toSave = append(toSave, StoredMessage{
					ID:         m.ID,
					Role:       m.Role,
					Content:    m.Content,
					Reasoning:  m.Reasoning,
					ToolCallID: m.ToolCallID,
					ToolName:   m.ToolName,
					ToolArgs:   m.ToolArgs,
					CreatedAt:  time.Now().UTC(),
				})
			}
		}
		_ = a.cfg.SessionStore.AppendMessages(ctx, sessionID, in.Actor.ID, toSave...)
		if ms, ok := a.cfg.SessionStore.(sessionMetaStore); ok && (modelName != "" || out.TotalTokens > 0) {
			_ = ms.UpdateSessionMeta(ctx, sessionID, in.Actor.ID, modelName, out.TotalTokens)
		}
	}

	action := "run.finish"
	status := "ok"
	if out.Interrupted != nil {
		action = "run.interrupted"
		status = "interrupted"
	}
	a.recordAuditEvent(ctx, AuditEvent{
		SessionID:        sessionID,
		RunID:            runID,
		Actor:            in.Actor,
		Action:           action,
		Model:            modelName,
		PromptTokens:     out.PromptTokens,
		CompletionTokens: out.CompletionTokens,
		TotalTokens:      out.TotalTokens,
		Status:           status,
		Duration:         time.Since(start),
	})
	return out, nil
}

func (a *Agent) snapshotEngine() *engine.Engine {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.eng
}

func (a *Agent) snapshotLLMInfo() (string, bool, int, float64) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg.LLM.Model, a.cfg.LLM.SupportsVision, a.cfg.LLM.ContextWindow, a.cfg.LLM.AutoCompactThreshold
}

func (a *Agent) snapshotMediaPolicy() server.MediaPolicy {
	a.mu.RLock()
	llm := a.cfg.LLM
	a.mu.RUnlock()
	return server.MediaPolicy{
		SupportsVision:          llm.SupportsVision,
		SupportsAudio:           llm.SupportsAudio,
		MaxContextImages:        llm.MaxContextImages,
		MaxInlineImageBytes:     llm.MaxInlineImageBytes,
		MaxContextAudio:         llm.MaxContextAudio,
		MaxInlineAudioBytes:     llm.MaxInlineAudioBytes,
		MaxTranscribeAudioBytes: DefaultMaxTranscribeAudioBytes,
	}.Normalize()
}

func storedAttachmentsToServer(in []StoredAttachment) []server.SessionAttachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]server.SessionAttachment, len(in))
	for i, att := range in {
		out[i] = server.SessionAttachment{
			ID:         att.ID,
			Path:       att.Path,
			Name:       att.Name,
			MediaType:  att.MediaType,
			Kind:       att.Kind,
			SizeBytes:  att.SizeBytes,
			DurationMs: att.DurationMs,
			Transcript: att.Transcript,
		}
	}
	return out
}

func serverAttachmentsToStored(in []server.SessionAttachment) []StoredAttachment {
	if len(in) == 0 {
		return nil
	}
	out := make([]StoredAttachment, len(in))
	for i, att := range in {
		out[i] = StoredAttachment{
			ID:         att.ID,
			Path:       att.Path,
			Name:       att.Name,
			MediaType:  att.MediaType,
			Kind:       att.Kind,
			SizeBytes:  att.SizeBytes,
			DurationMs: att.DurationMs,
			Transcript: att.Transcript,
		}
	}
	return out
}

func storedMessagesToServer(in []StoredMessage) []server.SessionMessage {
	if len(in) == 0 {
		return nil
	}
	out := make([]server.SessionMessage, len(in))
	for i, m := range in {
		out[i] = server.SessionMessage{
			ID:          m.ID,
			Seq:         m.Seq,
			Role:        m.Role,
			Content:     m.Content,
			Reasoning:   m.Reasoning,
			Attachments: storedAttachmentsToServer(m.Attachments),
			ToolCallID:  m.ToolCallID,
			ToolName:    m.ToolName,
			ToolArgs:    m.ToolArgs,
			CreatedAt:   m.CreatedAt,
		}
	}
	return out
}

func serverMessagesToStored(in []server.SessionMessage) []StoredMessage {
	if len(in) == 0 {
		return nil
	}
	out := make([]StoredMessage, len(in))
	for i, m := range in {
		out[i] = StoredMessage{
			ID:          m.ID,
			Seq:         m.Seq,
			Role:        m.Role,
			Content:     m.Content,
			Reasoning:   m.Reasoning,
			Attachments: serverAttachmentsToStored(m.Attachments),
			ToolCallID:  m.ToolCallID,
			ToolName:    m.ToolName,
			ToolArgs:    m.ToolArgs,
			CreatedAt:   m.CreatedAt,
		}
	}
	return out
}

func (a *Agent) runAttachmentResolver(actorID string) server.AttachmentResolver {
	wsRoot := resolveUploadRootDir(a.cfg)
	if a.uploads == nil && wsRoot == "" {
		return nil
	}
	return func(relPath string) (string, builtin.UploadedFile, error) {
		rel := strings.TrimSpace(strings.ReplaceAll(relPath, "\\", "/"))
		if a.uploads != nil && strings.HasPrefix(path.Clean(strings.TrimLeft(rel, "/")), a.uploads.UploadDir()+"/") {
			return a.uploads.ResolveActorFile(actorID, rel)
		}
		if wsRoot != "" {
			return builtin.InspectWorkspaceFile(wsRoot, rel)
		}
		return "", builtin.UploadedFile{}, builtin.ErrUploadDisabled
	}
}

func (a *Agent) runAudioTranscriber(actor Actor, sessionID string) server.AudioTranscribeFunc {
	if a.cfg.AudioTranscriber == nil {
		return nil
	}
	return func(ctx context.Context, att server.SessionAttachment, data []byte) (string, error) {
		return a.cfg.AudioTranscriber.Transcribe(ctx, AudioTranscriptionInput{
			Actor:     actor,
			SessionID: sessionID,
			Attachment: StoredAttachment{
				ID:         att.ID,
				Path:       att.Path,
				Name:       att.Name,
				MediaType:  att.MediaType,
				Kind:       att.Kind,
				SizeBytes:  att.SizeBytes,
				DurationMs: att.DurationMs,
				Transcript: att.Transcript,
			},
			Data: data,
		})
	}
}

type engineMultimodalAdapter struct {
	mt MultimodalTool
}

func (e *engineMultimodalAdapter) Name() string                      { return e.mt.Name() }
func (e *engineMultimodalAdapter) Description() string               { return e.mt.Description() }
func (e *engineMultimodalAdapter) ParametersSchema() json.RawMessage { return e.mt.ParametersSchema() }
func (e *engineMultimodalAdapter) ReadOnly() bool                    { return e.mt.ReadOnly() }
func (e *engineMultimodalAdapter) RequireConfirm() bool              { return e.mt.RequireConfirm() }
func (e *engineMultimodalAdapter) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return e.mt.Execute(ctx, args)
}
func (e *engineMultimodalAdapter) ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*engine.ToolOutput, error) {
	out, err := e.mt.ExecuteMultimodal(ctx, args)
	if err != nil || out == nil {
		return nil, err
	}
	res := &engine.ToolOutput{
		Text:   out.Text,
		Images: make([]engine.ToolImage, len(out.Images)),
	}
	for i, img := range out.Images {
		res.Images[i] = engine.ToolImage{
			Path:      img.Path,
			MimeType:  img.MimeType,
			Base64:    img.Base64,
			URL:       img.URL,
			Width:     img.Width,
			Height:    img.Height,
			SizeBytes: img.SizeBytes,
		}
	}
	return res, nil
}

func (a *Agent) isToolAllowed(ctx context.Context, actor Actor, t Tool) bool {
	if t == nil {
		return false
	}
	if auth, ok := t.(ToolAuthorizer); ok {
		if !auth.Allowed(ctx, actor) {
			return false
		}
	}
	if a.cfg.ToolFilter != nil && !a.cfg.ToolFilter(ctx, actor, t) {
		return false
	}
	return true
}

func (a *Agent) snapshotToolsForActor(ctx context.Context, actor Actor) []engine.ToolSpec {
	a.mu.RLock()
	tools := append([]Tool(nil), a.tools...)
	a.mu.RUnlock()

	specs := make([]engine.ToolSpec, 0, len(tools))
	for _, t := range tools {
		if !a.isToolAllowed(ctx, actor, t) {
			continue
		}
		if mt, ok := t.(MultimodalTool); ok {
			specs = append(specs, &engineMultimodalAdapter{mt: mt})
		} else {
			specs = append(specs, t)
		}
	}
	return specs
}

func (a *Agent) snapshotSkills() []server.SkillSummary {
	wc := a.Workspace()
	if wc == nil || len(wc.Skills) == 0 {
		return nil
	}
	out := make([]server.SkillSummary, len(wc.Skills))
	for i, s := range wc.Skills {
		out[i] = server.SkillSummary{
			Name:        s.Name,
			Description: s.Description,
			Path:        s.Path,
			References:  s.References,
		}
	}
	return out
}

func (a *Agent) listVisibleCommands(ctx context.Context, actor Actor) []SlashCommand {
	a.mu.RLock()
	cmds := append([]SlashCommand(nil), a.commands...)
	a.mu.RUnlock()

	out := make([]SlashCommand, 0, len(cmds))
	for _, c := range cmds {
		if c.Hidden != nil && c.Hidden(ctx, actor) {
			continue
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool {
		// Keep built-in "基础指令" after custom business commands or preserve nice ordering?
		// Stable sort keeps custom commands grouped cleanly while preserving registration order inside categories.
		ci := out[i].Category == "基础指令"
		cj := out[j].Category == "基础指令"
		if ci != cj {
			return !ci // custom categories first,基础指令 second
		}
		return false
	})
	return out
}

func (a *Agent) lookupCommand(name string) (SlashCommand, bool) {
	norm := normalizeCommandName(name)
	a.mu.RLock()
	defer a.mu.RUnlock()

	if target, ok := a.cmdAliases[norm]; ok {
		norm = target
	}
	idx, ok := a.cmdIdx[norm]
	if !ok || idx < 0 || idx >= len(a.commands) {
		return SlashCommand{}, false
	}
	return a.commands[idx], true
}

func toServerActor(actor Actor) server.ActorInfo {
	return server.ActorInfo{
		ID:    actor.ID,
		Name:  actor.Name,
		Roles: actor.Roles,
		Meta:  actor.Meta,
	}
}

func toPublicActor(actor server.ActorInfo) Actor {
	return Actor{
		ID:    actor.ID,
		Name:  actor.Name,
		Roles: actor.Roles,
		Meta:  actor.Meta,
	}
}

func toServerWelcome(w WelcomeConfig) server.WelcomePayload {
	cards := make([]server.WelcomeCardPayload, len(w.Cards))
	for i, c := range w.Cards {
		cards[i] = server.WelcomeCardPayload{
			Category:    c.Category,
			Icon:        c.Icon,
			Title:       c.Title,
			Description: c.Description,
			Prompt:      c.Prompt,
			Command:     c.Command,
		}
	}
	return server.WelcomePayload{
		Layout:     w.Layout,
		Badge:      w.Badge,
		LogoURL:    w.LogoURL,
		LogoSVG:    w.LogoSVG,
		Title:      w.Title,
		Subtitle:   w.Subtitle,
		Cards:      cards,
		FooterNote: w.FooterNote,
	}
}

func (a *Agent) buildSystemPrompt(ctx context.Context, actor Actor, pageCtx PageContext, extraRunPrompt string) (string, error) {
	a.mu.RLock()
	provider := a.promptProvider
	extraSys := a.extraSystemPrompt
	extenders := append([]PromptProvider(nil), a.promptExtenders...)
	var candidateAttachTools []Tool
	for _, name := range []string{"read_file", "tail_file", "grep_search", "stat_file", "read_image", "list_dir"} {
		if idx, ok := a.toolIdx[name]; ok && idx >= 0 && idx < len(a.tools) {
			candidateAttachTools = append(candidateAttachTools, a.tools[idx])
		}
	}
	a.mu.RUnlock()

	var attachTools []string
	for _, t := range candidateAttachTools {
		if a.isToolAllowed(ctx, actor, t) {
			attachTools = append(attachTools, "`"+t.Name()+"`")
		}
	}

	if provider == nil {
		provider = DefaultPromptProvider(a.cfg.SystemPrompt)
	}

	var sb strings.Builder
	base, err := provider.SystemPrompt(ctx, actor, pageCtx)
	if err != nil {
		return "", err
	}
	appendPromptBlock(&sb, base)

	if a.cfg.Workspace.AutoReload {
		_ = a.ReloadWorkspace()
	}
	if wc := a.Workspace(); wc != nil {
		appendPromptBlock(&sb, wc.PromptSupplement())
	}

	if a.uploads != nil {
		var wsAtt strings.Builder
		wsAtt.WriteString("[Workspace Attachments]\n")
		wsAtt.WriteString(fmt.Sprintf("- User-uploaded attachments are saved inside the workspace under `%s/` using workspace-relative paths.\n", a.uploads.UploadDir()))
		wsAtt.WriteString("- Always pass those workspace-relative paths (not absolute OS paths) when calling workspace tools.")
		if len(attachTools) > 0 {
			wsAtt.WriteString(fmt.Sprintf("\n- Available attachment inspection tools: %s.", strings.Join(attachTools, ", ")))
		}
		appendPromptBlock(&sb, wsAtt.String())
	}

	appendPromptBlock(&sb, extraSys)

	for _, ext := range extenders {
		if ext == nil {
			continue
		}
		part, err := ext.SystemPrompt(ctx, actor, pageCtx)
		if err != nil {
			return "", err
		}
		appendPromptBlock(&sb, part)
	}

	appendPromptBlock(&sb, extraRunPrompt)
	return sb.String(), nil
}

func appendPromptBlock(sb *strings.Builder, section string) {
	trimmed := strings.TrimSpace(section)
	if trimmed == "" {
		return
	}
	if sb.Len() > 0 {
		sb.WriteString("\n\n")
	}
	sb.WriteString(trimmed)
}

func (a *Agent) resolveRunAttachments(actorID string, in []Attachment) ([]datastream.WorkspaceAttachment, error) {
	if len(in) == 0 {
		return nil, nil
	}
	wsRoot := resolveUploadRootDir(a.cfg)
	seen := make(map[string]struct{}, len(in))
	out := make([]datastream.WorkspaceAttachment, 0, len(in))

	for _, att := range in {
		rel := strings.TrimSpace(strings.ReplaceAll(att.Path, "\\", "/"))
		if rel == "" && att.URL != "" {
			if parsed, ok := datastream.ParseAttachmentURL(att.URL); ok {
				rel = parsed
			}
		}
		if rel == "" {
			return nil, errors.New("agentkit: RunInput.Attachments path is required")
		}

		var info builtin.UploadedFile
		var err error
		if a.uploads != nil && strings.HasPrefix(path.Clean(strings.TrimLeft(rel, "/")), a.uploads.UploadDir()+"/") {
			_, info, err = a.uploads.ResolveActorFile(actorID, rel)
			if err != nil {
				if errors.Is(err, builtin.ErrUploadForbidden) {
					return nil, ErrForbidden
				}
				return nil, err
			}
		} else if wsRoot != "" {
			_, info, err = builtin.InspectWorkspaceFile(wsRoot, rel)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(att.Name) != "" {
				info.Name = strings.TrimSpace(att.Name)
			}
		} else {
			return nil, errors.New("agentkit: workspace root is required for RunInput.Attachments")
		}

		if _, dup := seen[info.Path]; dup {
			continue
		}
		seen[info.Path] = struct{}{}

		url := att.URL
		if url == "" && a.uploads != nil && strings.HasPrefix(info.Path, a.uploads.UploadDir()+"/") {
			url = datastream.FormatAttachmentURL(info.Path)
		}
		kind := info.Kind
		if kind == "" {
			kind = builtin.ClassifyMediaKind(info.MediaType, info.IsImage)
		}
		out = append(out, datastream.WorkspaceAttachment{
			ID:         info.ID,
			Name:       info.Name,
			Path:       info.Path,
			MediaType:  info.MediaType,
			Kind:       kind,
			SizeBytes:  info.SizeBytes,
			IsImage:    info.IsImage,
			URL:        url,
			UploadedAt: info.UploadedAt,
		})
	}
	return out, nil
}

func (a *Agent) recordAuditEvent(ctx context.Context, ev AuditEvent) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	if ev.ID == "" {
		ev.ID = nextAuditID()
	}
	if ev.DurationMs == 0 && ev.Duration > 0 {
		ev.DurationMs = ev.Duration.Milliseconds()
	}
	if a.cfg.AuditStore != nil {
		if err := a.cfg.AuditStore.AppendAudit(ctx, ev); err != nil && a.cfg.Logger != nil {
			a.cfg.Logger.Warn("agentkit: append audit failed", "err", err)
		}
	}
	if a.cfg.AuditHook != nil {
		a.cfg.AuditHook(ctx, ev)
	}
}

func (a *Agent) buildApprovalJudge() engine.ApprovalJudgeFunc {
	if a.cfg.ApprovalJudge == nil {
		return nil
	}
	customJudge := a.cfg.ApprovalJudge
	return func(ctx context.Context, in engine.ApprovalJudgeInput) (engine.ApprovalJudgeResult, error) {
		res, err := customJudge(ctx, ApprovalJudgeInput{
			SessionID:   in.SessionID,
			UserIntent:  in.UserIntent,
			ToolName:    in.ToolName,
			Description: in.Description,
			Arguments:   in.Arguments,
			ReadOnly:    in.ReadOnly,
		})
		return engine.ApprovalJudgeResult{
			RequireHuman: res.RequireHuman,
			Reason:       res.Reason,
			RiskLevel:    res.RiskLevel,
		}, err
	}
}

func (a *Agent) buildGuardrails(actor Actor, sessionID, runID, modelName string, modeOverride ApprovalMode) engine.GuardrailOptions {
	mode := a.cfg.ApprovalMode
	if norm, ok := NormalizeApprovalMode(string(modeOverride)); ok {
		mode = norm
	}
	return engine.GuardrailOptions{
		MaxSteps:           a.cfg.MaxSteps,
		ToolTimeout:        a.cfg.ToolTimeout,
		MaxToolOutputBytes: a.cfg.MaxToolOutputBytes,
		ReadOnlyMode:       a.cfg.ReadOnlyMode,
		ApprovalMode:       string(mode),
		SessionID:          sessionID,
		JudgeApproval:      a.buildApprovalJudge(),
		Redact: func(s string) string {
			if a.cfg.Redactor == nil {
				return s
			}
			return a.cfg.Redactor.Redact(s)
		},
		OnAudit: func(ctx context.Context, toolName, toolArgs, status string, dur time.Duration, errMsg string) {
			a.recordAuditEvent(ctx, AuditEvent{
				SessionID: sessionID,
				RunID:     runID,
				Actor:     actor,
				Action:    "tool.call",
				ToolName:  toolName,
				ToolArgs:  toolArgs,
				Model:     modelName,
				Status:    status,
				Duration:  dur,
				Err:       errMsg,
			})
		},
	}
}

func (a *Agent) buildHandler() (http.Handler, error) {
	var resolveActor func(ctx context.Context, r *http.Request) (server.ActorInfo, error)
	if a.cfg.ActorResolver != nil {
		resolveActor = func(ctx context.Context, r *http.Request) (server.ActorInfo, error) {
			actor, err := a.cfg.ActorResolver(ctx, r)
			if err != nil {
				if errors.Is(err, ErrForbidden) {
					return server.ActorInfo{}, server.ErrForbidden
				}
				return server.ActorInfo{}, err
			}
			return toServerActor(actor), nil
		}
	}

	buildPrompt := func(ctx context.Context, actor server.ActorInfo, pageCtx map[string]any) (string, error) {
		return a.buildSystemPrompt(ctx, toPublicActor(actor), PageContext(pageCtx), "")
	}

	buildWelcome := func(ctx context.Context, actor server.ActorInfo, pageCtx map[string]any) server.WelcomePayload {
		w := a.cfg.UI.WelcomePage
		if a.cfg.UI.WelcomeProvider != nil {
			dyn := a.cfg.UI.WelcomeProvider(ctx, toPublicActor(actor), PageContext(pageCtx))
			if dyn.Layout != "" {
				w.Layout = dyn.Layout
			}
			if dyn.Badge != "" {
				w.Badge = dyn.Badge
			}
			if dyn.LogoURL != "" {
				w.LogoURL = dyn.LogoURL
			}
			if dyn.LogoSVG != "" {
				w.LogoSVG = dyn.LogoSVG
			}
			if dyn.Title != "" {
				w.Title = dyn.Title
			}
			if dyn.Subtitle != "" {
				w.Subtitle = dyn.Subtitle
			}
			if len(dyn.Cards) > 0 {
				w.Cards = dyn.Cards
			}
			if dyn.FooterNote != "" {
				w.FooterNote = dyn.FooterNote
			}
		}
		return toServerWelcome(w)
	}

	getCommands := func(ctx context.Context, actor server.ActorInfo) []server.CommandSummary {
		cmds := a.listVisibleCommands(ctx, toPublicActor(actor))
		out := make([]server.CommandSummary, len(cmds))
		for i, c := range cmds {
			out[i] = server.CommandSummary{
				Name:        c.Name,
				Aliases:     c.Aliases,
				Category:    c.Category,
				ArgsHint:    c.ArgsHint,
				Description: c.Description,
				Kind:        string(c.Kind),
			}
		}
		return out
	}

	executeCommand := func(ctx context.Context, actor server.ActorInfo, name, args, sessionID string, pageCtx map[string]any) (server.CommandResultPayload, error) {
		cmd, ok := a.lookupCommand(name)
		if !ok {
			return server.CommandResultPayload{}, server.ErrNotFound
		}
		pubActor := toPublicActor(actor)
		if cmd.Hidden != nil && cmd.Hidden(ctx, pubActor) {
			return server.CommandResultPayload{}, server.ErrForbidden
		}
		if cmd.Handler == nil {
			if cmd.Kind == CommandKindPrompt {
				prompt := "/" + cmd.Name
				if strings.TrimSpace(args) != "" {
					prompt += " " + strings.TrimSpace(args)
				}
				return server.CommandResultPayload{Prompt: prompt}, nil
			}
			return server.CommandResultPayload{}, nil
		}
		res, err := cmd.Handler(ctx, CommandRequest{
			Command:     cmd.Name,
			Args:        strings.TrimSpace(args),
			SessionID:   sessionID,
			Actor:       pubActor,
			PageContext: PageContext(pageCtx),
		})
		if err != nil {
			return server.CommandResultPayload{}, err
		}
		return server.CommandResultPayload{
			Markdown:     res.Markdown,
			Notice:       res.Notice,
			Prompt:       res.Prompt,
			ClientAction: res.ClientAction,
		}, nil
	}

	auditFn := func(ctx context.Context, entry server.AuditEntry) {
		a.recordAuditEvent(ctx, AuditEvent{
			ID:               entry.ID,
			Timestamp:        entry.Timestamp,
			SessionID:        entry.SessionID,
			RunID:            entry.RunID,
			Actor:            toPublicActor(entry.Actor),
			Action:           entry.Action,
			ToolName:         entry.ToolName,
			ToolArgs:         entry.ToolArgs,
			Model:            entry.Model,
			PromptTokens:     entry.PromptTokens,
			CompletionTokens: entry.CompletionTokens,
			TotalTokens:      entry.TotalTokens,
			Status:           entry.Status,
			Duration:         entry.Duration,
			DurationMs:       entry.DurationMs,
			Err:              entry.Err,
		})
	}

	getAuditLogs := func(ctx context.Context, query server.AuditLogQuery) ([]server.AuditEntry, error) {
		if a.cfg.AuditStore == nil {
			return []server.AuditEntry{}, nil
		}
		events, err := a.cfg.AuditStore.ListAudits(ctx, AuditQuery{
			ActorID:   query.ActorID,
			SessionID: query.SessionID,
			Action:    query.Action,
			Limit:     query.Limit,
			Offset:    query.Offset,
		})
		if err != nil {
			return nil, err
		}
		out := make([]server.AuditEntry, len(events))
		for i, ev := range events {
			out[i] = server.AuditEntry{
				ID:               ev.ID,
				Timestamp:        ev.Timestamp,
				SessionID:        ev.SessionID,
				RunID:            ev.RunID,
				Actor:            toServerActor(ev.Actor),
				Action:           ev.Action,
				ToolName:         ev.ToolName,
				ToolArgs:         ev.ToolArgs,
				Model:            ev.Model,
				PromptTokens:     ev.PromptTokens,
				CompletionTokens: ev.CompletionTokens,
				TotalTokens:      ev.TotalTokens,
				Status:           ev.Status,
				Duration:         ev.Duration,
				DurationMs:       ev.DurationMs,
				Err:              ev.Err,
			}
		}
		return out, nil
	}

	canOverrideApprovalMode := func(ctx context.Context, actor server.ActorInfo) bool {
		if a.cfg.ApprovalModeOverridePolicy != nil {
			return a.cfg.ApprovalModeOverridePolicy(ctx, toPublicActor(actor))
		}
		return a.cfg.AllowApprovalModeOverride
	}

	getSession := func(ctx context.Context, sessionID string) (*server.SessionSummary, bool, error) {
		if a.cfg.SessionStore == nil {
			return nil, false, nil
		}
		s, ok, err := a.cfg.SessionStore.GetSession(ctx, sessionID)
		if err != nil || !ok {
			return nil, ok, err
		}
		return &server.SessionSummary{
			ID:          s.ID,
			ActorID:     s.ActorID,
			Title:       s.Title,
			Model:       s.Model,
			TotalTokens: s.TotalTokens,
			CreatedAt:   s.CreatedAt,
			UpdatedAt:   s.UpdatedAt,
			Messages:    storedMessagesToServer(s.Messages),
		}, true, nil
	}

	convertMsgs := serverMessagesToStored

	appendSession := func(ctx context.Context, sessionID, actorID string, msgs ...server.SessionMessage) error {
		if a.cfg.SessionStore == nil {
			return nil
		}
		return a.cfg.SessionStore.AppendMessages(ctx, sessionID, actorID, convertMsgs(msgs)...)
	}

	replaceSession := func(ctx context.Context, sessionID, actorID string, msgs ...server.SessionMessage) error {
		if a.cfg.SessionStore == nil {
			return nil
		}
		err := a.cfg.SessionStore.ReplaceMessages(ctx, sessionID, actorID, convertMsgs(msgs)...)
		if errors.Is(err, ErrForbidden) {
			return server.ErrForbidden
		}
		return err
	}

	updateSessionMeta := func(ctx context.Context, sessionID, actorID, model string, totalTokens int) error {
		if ms, ok := a.cfg.SessionStore.(sessionMetaStore); ok {
			err := ms.UpdateSessionMeta(ctx, sessionID, actorID, model, totalTokens)
			if errors.Is(err, ErrForbidden) {
				return server.ErrForbidden
			}
			return err
		}
		return nil
	}

	listSessions := func(ctx context.Context, actorID string) ([]server.SessionSummary, error) {
		if a.cfg.SessionStore == nil {
			return nil, nil
		}
		sessions, err := a.cfg.SessionStore.ListSessions(ctx, actorID)
		if err != nil {
			return nil, err
		}
		out := make([]server.SessionSummary, len(sessions))
		for i, s := range sessions {
			out[i] = server.SessionSummary{
				ID:          s.ID,
				ActorID:     s.ActorID,
				Title:       s.Title,
				Model:       s.Model,
				TotalTokens: s.TotalTokens,
				CreatedAt:   s.CreatedAt,
				UpdatedAt:   s.UpdatedAt,
			}
		}
		return out, nil
	}

	deleteSession := func(ctx context.Context, sessionID, actorID string) error {
		if a.cfg.SessionStore == nil {
			return nil
		}
		err := a.cfg.SessionStore.DeleteSession(ctx, sessionID, actorID)
		if errors.Is(err, ErrForbidden) {
			return server.ErrForbidden
		}
		return err
	}

	uiPayload := server.UIConfigPayload{
		Title:                     a.cfg.UI.Title,
		Welcome:                   a.cfg.UI.Welcome,
		Suggestions:               a.cfg.UI.Suggestions,
		DisableUI:                 a.cfg.UI.DisableUI,
		Model:                     a.cfg.LLM.Model,
		SupportsVision:            a.cfg.LLM.SupportsVision,
		SupportsAudio:             a.cfg.LLM.SupportsAudio,
		MaxContextTokens:          a.cfg.LLM.ContextWindow,
		AutoCompactThreshold:      a.cfg.LLM.AutoCompactThreshold,
		ApprovalMode:              string(a.cfg.ApprovalMode),
		AllowApprovalModeOverride: a.cfg.AllowApprovalModeOverride,
		SkillPromptMode:           a.cfg.Workspace.SkillPromptMode,
		Theme: server.ThemePayload{
			DefaultMode: a.cfg.UI.Theme.DefaultMode,
			AccentColor: a.cfg.UI.Theme.AccentColor,
			SurfaceBg:   a.cfg.UI.Theme.SurfaceBg,
			SidebarBg:   a.cfg.UI.Theme.SidebarBg,
			Tokens:      a.cfg.UI.Theme.Tokens,
			DarkTokens:  a.cfg.UI.Theme.DarkTokens,
		},
		WelcomePage: toServerWelcome(a.cfg.UI.WelcomePage),
	}

	getWorkspaceMeta := func() (root, agentsPath, agentsPreview string) {
		wc := a.Workspace()
		if wc == nil {
			return "", "", ""
		}
		preview := wc.AgentsMDContent
		runes := []rune(preview)
		if len(runes) > 800 {
			preview = string(runes[:800]) + "\n…"
		}
		return wc.RootDir, wc.AgentsMDPath, preview
	}

	var transcribeAudio func(ctx context.Context, actor server.ActorInfo, sessionID string, att server.SessionAttachment, data []byte) (string, error)
	if a.cfg.AudioTranscriber != nil {
		transcribeAudio = func(ctx context.Context, actor server.ActorInfo, sessionID string, att server.SessionAttachment, data []byte) (string, error) {
			return a.runAudioTranscriber(toPublicActor(actor), sessionID)(ctx, att, data)
		}
	}

	return server.New(server.Dependencies{
		AgentName:                 a.cfg.Name,
		Description:               a.cfg.Description,
		HasAuditLogs:              a.cfg.AuditStore != nil,
		ApprovalMode:              string(a.cfg.ApprovalMode),
		AllowApprovalModeOverride: a.cfg.AllowApprovalModeOverride,
		CanOverrideApprovalMode:   canOverrideApprovalMode,
		RequireAuthForConfig:      a.cfg.RequireAuthForConfig,
		JudgeApproval:             a.buildApprovalJudge(),
		GetWorkspaceMeta:          getWorkspaceMeta,
		Uploads:                   a.uploads,
		Now:                       a.now,
		UI:                        uiPayload,
		CustomCSS:                 a.cfg.UI.CustomCSS,
		CustomCSSURL:              a.cfg.UI.CustomCSSURL,
		AssetsFS:                  a.cfg.UI.AssetsFS,
		FrameAncestors:            a.cfg.FrameAncestors,
		UIFS:                      uiDistFS,
		GetEngine:                 a.snapshotEngine,
		GetLLMInfo:                a.snapshotLLMInfo,
		GetMediaPolicy:            a.snapshotMediaPolicy,
		TranscribeAudio:           transcribeAudio,
		MaxConcurrentRunsPerActor: a.cfg.MaxConcurrentRunsPerActor,
		RateLimitPerMinute:        a.cfg.RateLimitPerMinute,
		CountTokens:               a.cfg.TokenCounter.Count,
		ResolveActor:              resolveActor,
		BuildPrompt:               buildPrompt,
		BuildWelcome:              buildWelcome,
		GetTools: func(ctx context.Context, actor server.ActorInfo) []engine.ToolSpec {
			return a.snapshotToolsForActor(ctx, toPublicActor(actor))
		},
		GetSkills:         a.snapshotSkills,
		GetCommands:       getCommands,
		ExecuteCommand:    executeCommand,
		Guardrails: func(actor server.ActorInfo, sessionID, runID string) engine.GuardrailOptions {
			modelName, _, _, _ := a.snapshotLLMInfo()
			return a.buildGuardrails(toPublicActor(actor), sessionID, runID, modelName, "")
		},
		Checkpoint:        a.cfg.CheckpointStore,
		CheckpointTTL:     a.cfg.CheckpointTTL,
		GetSession:        getSession,
		AppendSession:     appendSession,
		ReplaceSession:    replaceSession,
		UpdateSessionMeta: updateSessionMeta,
		ListSessions:      listSessions,
		DeleteSession:     deleteSession,
		Audit:             auditFn,
		GetAuditLogs:      getAuditLogs,
	})
}
