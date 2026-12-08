// Package agentkit provides a domain-agnostic, embeddable Go Web Agent SDK.
package agentkit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"agentkit/internal/engine"
	"agentkit/internal/server"
)

// Agent represents an isolated, multi-instance-safe Web Agent instance.
// Multiple Agents can coexist in the same Go process and mount on different URL prefixes.
type Agent struct {
	cfg       Config
	mu        sync.RWMutex
	tools     []Tool
	toolIdx   map[string]int
	workspace *WorkspaceContext
	eng       *engine.Engine
	handler   http.Handler
}

// New creates a new isolated Agent instance with the given configuration.
func New(cfg Config) (*Agent, error) {
	cfg.applyDefaults()

	if cfg.SessionStore == nil || cfg.CheckpointStore == nil {
		mem := NewMemoryStore()
		if cfg.SessionStore == nil {
			cfg.SessionStore = mem
		}
		if cfg.CheckpointStore == nil {
			cfg.CheckpointStore = mem
		}
	}

	if cfg.PromptProvider == nil {
		cfg.PromptProvider = DefaultPromptProvider(cfg.SystemPrompt)
	}

	var wc *WorkspaceContext
	if cfg.WorkspaceDir != "" {
		var err error
		wc, err = LoadWorkspaceContext(cfg.WorkspaceDir)
		if err != nil {
			return nil, fmt.Errorf("agentkit: load workspace context: %w", err)
		}
	}

	var eng *engine.Engine
	if cfg.LLM.Model != "" || cfg.LLM.BaseURL != "" || cfg.LLM.APIKey != "" {
		var err error
		eng, err = engine.New(context.Background(), engine.LLMOptions{
			BaseURL:     cfg.LLM.BaseURL,
			APIKey:      cfg.LLM.APIKey,
			Model:       cfg.LLM.Model,
			Temperature: cfg.LLM.Temperature,
			MaxTokens:   cfg.LLM.MaxTokens,
			HTTPTimeout: cfg.LLM.HTTPTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("agentkit: initialize llm engine: %w", err)
		}
	}

	a := &Agent{
		cfg:       cfg,
		toolIdx:   make(map[string]int),
		workspace: wc,
		eng:       eng,
	}

	if wc != nil {
		if loadSkillTool := wc.LoadSkillTool(); loadSkillTool != nil {
			a.RegisterTools(loadSkillTool)
		}
	}

	h, err := a.buildHandler()
	if err != nil {
		return nil, err
	}
	a.handler = h
	return a, nil
}

// newWithEngine is an internal constructor used by unit tests to inject a mock engine.
func newWithEngine(cfg Config, eng *engine.Engine) (*Agent, error) {
	cfg.applyDefaults()
	if cfg.SessionStore == nil || cfg.CheckpointStore == nil {
		mem := NewMemoryStore()
		if cfg.SessionStore == nil {
			cfg.SessionStore = mem
		}
		if cfg.CheckpointStore == nil {
			cfg.CheckpointStore = mem
		}
	}
	if cfg.PromptProvider == nil {
		cfg.PromptProvider = DefaultPromptProvider(cfg.SystemPrompt)
	}
	var wc *WorkspaceContext
	if cfg.WorkspaceDir != "" {
		var err error
		wc, err = LoadWorkspaceContext(cfg.WorkspaceDir)
		if err != nil {
			return nil, err
		}
	}
	a := &Agent{
		cfg:       cfg,
		toolIdx:   make(map[string]int),
		workspace: wc,
		eng:       eng,
	}
	if wc != nil {
		if loadSkillTool := wc.LoadSkillTool(); loadSkillTool != nil {
			a.RegisterTools(loadSkillTool)
		}
	}
	h, err := a.buildHandler()
	if err != nil {
		return nil, err
	}
	a.handler = h
	return a, nil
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

// Handler returns a standard net/http.Handler exposing the Data Stream API and embedded UI.
func (a *Agent) Handler() http.Handler {
	return a.handler
}

func (a *Agent) snapshotTools() []engine.ToolSpec {
	a.mu.RLock()
	defer a.mu.RUnlock()

	specs := make([]engine.ToolSpec, len(a.tools))
	for i, t := range a.tools {
		specs[i] = t
	}
	return specs
}

func (a *Agent) snapshotSkills() []server.SkillSummary {
	if a.workspace == nil || len(a.workspace.Skills) == 0 {
		return nil
	}
	out := make([]server.SkillSummary, len(a.workspace.Skills))
	for i, s := range a.workspace.Skills {
		out[i] = server.SkillSummary{
			Name:        s.Name,
			Description: s.Description,
			Path:        s.Path,
			References:  s.References,
		}
	}
	return out
}

func (a *Agent) buildHandler() (http.Handler, error) {
	var resolveActor func(ctx context.Context, r *http.Request) (server.ActorInfo, error)
	if a.cfg.ActorResolver != nil {
		resolveActor = func(ctx context.Context, r *http.Request) (server.ActorInfo, error) {
			actor, err := a.cfg.ActorResolver(ctx, r)
			if err != nil {
				return server.ActorInfo{}, err
			}
			return server.ActorInfo{
				ID:    actor.ID,
				Name:  actor.Name,
				Roles: actor.Roles,
				Meta:  actor.Meta,
			}, nil
		}
	}

	buildPrompt := func(ctx context.Context, actor server.ActorInfo, pageCtx map[string]any) (string, error) {
		base, err := a.cfg.PromptProvider.SystemPrompt(ctx, Actor{
			ID:    actor.ID,
			Name:  actor.Name,
			Roles: actor.Roles,
			Meta:  actor.Meta,
		}, PageContext(pageCtx))
		if err != nil {
			return "", err
		}
		if a.workspace != nil {
			if supp := a.workspace.PromptSupplement(); supp != "" {
				base += supp
			}
		}
		return base, nil
	}

	auditFn := func(ctx context.Context, sessionID, runID string, actor server.ActorInfo, action, toolName, status string, dur time.Duration, errMsg string) {
		if a.cfg.AuditHook == nil {
			return
		}
		a.cfg.AuditHook(ctx, AuditEvent{
			Timestamp: time.Now().UTC(),
			SessionID: sessionID,
			RunID:     runID,
			Actor: Actor{
				ID:    actor.ID,
				Name:  actor.Name,
				Roles: actor.Roles,
				Meta:  actor.Meta,
			},
			Action:   action,
			ToolName: toolName,
			Status:   status,
			Duration: dur,
			Err:      errMsg,
		})
	}

	guardrailsFn := func(actor server.ActorInfo, sessionID, runID string) engine.GuardrailOptions {
		return engine.GuardrailOptions{
			MaxSteps:                  a.cfg.MaxSteps,
			ToolTimeout:               a.cfg.ToolTimeout,
			MaxToolOutputBytes:        a.cfg.MaxToolOutputBytes,
			ReadOnlyMode:              a.cfg.ReadOnlyMode,
			AllowConfirmRequiredTools: a.cfg.AllowConfirmRequiredTools,
			Redact: func(s string) string {
				if a.cfg.Redactor == nil {
					return s
				}
				return a.cfg.Redactor.Redact(s)
			},
			OnAudit: func(ctx context.Context, toolName, status string, dur time.Duration, errMsg string) {
				auditFn(ctx, sessionID, runID, actor, "tool.call", toolName, status, dur, errMsg)
			},
		}
	}

	getSession := func(ctx context.Context, sessionID string) (*server.SessionSummary, bool, error) {
		if a.cfg.SessionStore == nil {
			return nil, false, nil
		}
		s, ok, err := a.cfg.SessionStore.GetSession(ctx, sessionID)
		if err != nil || !ok {
			return nil, ok, err
		}
		msgs := make([]server.SessionMessage, len(s.Messages))
		for i, m := range s.Messages {
			msgs[i] = server.SessionMessage{
				ID:         m.ID,
				Role:       m.Role,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName,
				CreatedAt:  m.CreatedAt,
			}
		}
		return &server.SessionSummary{
			ID:        s.ID,
			ActorID:   s.ActorID,
			Title:     s.Title,
			CreatedAt: s.CreatedAt,
			UpdatedAt: s.UpdatedAt,
			Messages:  msgs,
		}, true, nil
	}

	convertMsgs := func(msgs []server.SessionMessage) []StoredMessage {
		converted := make([]StoredMessage, len(msgs))
		for i, m := range msgs {
			converted[i] = StoredMessage{
				ID:         m.ID,
				Role:       m.Role,
				Content:    m.Content,
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName,
				CreatedAt:  m.CreatedAt,
			}
		}
		return converted
	}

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
				ID:        s.ID,
				ActorID:   s.ActorID,
				Title:     s.Title,
				CreatedAt: s.CreatedAt,
				UpdatedAt: s.UpdatedAt,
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
		Title:                a.cfg.UI.Title,
		Welcome:              a.cfg.UI.Welcome,
		Suggestions:          a.cfg.UI.Suggestions,
		DisableUI:            a.cfg.UI.DisableUI,
		MaxContextTokens:     a.cfg.MaxContextTokens,
		AutoCompactThreshold: a.cfg.AutoCompactThreshold,
	}
	if a.workspace != nil && a.workspace.AgentsMDPath != "" {
		uiPayload.AgentsMDPath = a.workspace.AgentsMDPath
		preview := a.workspace.AgentsMDContent
		runes := []rune(preview)
		if len(runes) > 800 {
			preview = string(runes[:800]) + "\n…"
		}
		uiPayload.AgentsMDPreview = preview
	}

	return server.New(server.Dependencies{
		AgentName:                 a.cfg.Name,
		Description:               a.cfg.Description,
		UI:                        uiPayload,
		FrameAncestors:            a.cfg.FrameAncestors,
		UIFS:                      uiDistFS,
		Engine:                    a.eng,
		MaxConcurrentRunsPerActor: a.cfg.MaxConcurrentRunsPerActor,
		RateLimitPerMinute:        a.cfg.RateLimitPerMinute,
		MaxContextTokens:          a.cfg.MaxContextTokens,
		AutoCompactThreshold:      a.cfg.AutoCompactThreshold,
		CountTokens:               a.cfg.TokenCounter.Count,
		ResolveActor:              resolveActor,
		BuildPrompt:               buildPrompt,
		GetTools:                  a.snapshotTools,
		GetSkills:                 a.snapshotSkills,
		Guardrails:                guardrailsFn,
		Checkpoint:                a.cfg.CheckpointStore,
		GetSession:                getSession,
		AppendSession:             appendSession,
		ReplaceSession:            replaceSession,
		ListSessions:              listSessions,
		DeleteSession:             deleteSession,
		Audit:                     auditFn,
	})
}
