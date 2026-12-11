package agentkit

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/SummerTea/agentkit/internal/builtin"
)

var (
	// ErrUnauthenticated indicates the incoming request could not be authenticated.
	ErrUnauthenticated = errors.New("agentkit: unauthenticated request")
	// ErrForbidden indicates the authenticated actor is not authorized to perform the action.
	ErrForbidden = errors.New("agentkit: forbidden")
)

// Actor identifies the authenticated caller invoking the Agent.
type Actor struct {
	ID    string            `json:"id"`
	Name  string            `json:"name,omitempty"`
	Roles []string          `json:"roles,omitempty"`
	Meta  map[string]string `json:"meta,omitempty"`
}

// ActorResolver authenticates an incoming HTTP request.
// Fail-closed: returning an error or an Actor with an empty ID rejects the request with 401.
type ActorResolver func(ctx context.Context, r *http.Request) (Actor, error)

// StaticActorResolver always authenticates requests as the supplied Actor (useful for
// single-tenant embedded consoles behind an already authenticated network/reverse proxy).
func StaticActorResolver(actor Actor) ActorResolver {
	return func(_ context.Context, _ *http.Request) (Actor, error) {
		if strings.TrimSpace(actor.ID) == "" {
			return Actor{}, ErrUnauthenticated
		}
		return actor, nil
	}
}

// BearerTokenResolver authenticates requests carrying `Authorization: Bearer <token>` against
// a static token-to-Actor map using constant-time comparison.
func BearerTokenResolver(tokens map[string]Actor) ActorResolver {
	type entry struct {
		tok   []byte
		actor Actor
	}
	entries := make([]entry, 0, len(tokens))
	for tok, actor := range tokens {
		if tok == "" || strings.TrimSpace(actor.ID) == "" {
			continue
		}
		entries = append(entries, entry{tok: []byte(tok), actor: actor})
	}
	return func(_ context.Context, r *http.Request) (Actor, error) {
		if r == nil || len(entries) == 0 {
			return Actor{}, ErrUnauthenticated
		}
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
			return Actor{}, ErrUnauthenticated
		}
		presented := []byte(strings.TrimSpace(auth[7:]))
		matchedIdx := -1
		for i, e := range entries {
			if len(presented) == len(e.tok) && subtle.ConstantTimeCompare(presented, e.tok) == 1 {
				matchedIdx = i
			}
		}
		if matchedIdx >= 0 {
			return entries[matchedIdx].actor, nil
		}
		return Actor{}, ErrUnauthenticated
	}
}

// HeaderActorResolver constructs an Actor from trusted upstream gateway headers (e.g., X-User-Id).
// idHeader is required; nameHeader and rolesHeader (comma-separated) are optional.
func HeaderActorResolver(idHeader, nameHeader, rolesHeader string) ActorResolver {
	idKey := strings.TrimSpace(idHeader)
	nameKey := strings.TrimSpace(nameHeader)
	rolesKey := strings.TrimSpace(rolesHeader)
	return func(_ context.Context, r *http.Request) (Actor, error) {
		if r == nil || idKey == "" {
			return Actor{}, ErrUnauthenticated
		}
		id := strings.TrimSpace(r.Header.Get(idKey))
		if id == "" {
			return Actor{}, ErrUnauthenticated
		}
		var name string
		if nameKey != "" {
			name = strings.TrimSpace(r.Header.Get(nameKey))
		}
		var roles []string
		if rolesKey != "" {
			for _, part := range strings.Split(r.Header.Get(rolesKey), ",") {
				if role := strings.TrimSpace(part); role != "" {
					roles = append(roles, role)
				}
			}
		}
		return Actor{ID: id, Name: name, Roles: roles}, nil
	}
}

// ChainActorResolvers tries resolvers in order and returns the first non-empty authenticated Actor.
func ChainActorResolvers(resolvers ...ActorResolver) ActorResolver {
	return func(ctx context.Context, r *http.Request) (Actor, error) {
		for _, res := range resolvers {
			if res == nil {
				continue
			}
			actor, err := res(ctx, r)
			if err == nil && strings.TrimSpace(actor.ID) != "" {
				return actor, nil
			}
			if errors.Is(err, ErrForbidden) {
				return Actor{}, err
			}
		}
		return Actor{}, ErrUnauthenticated
	}
}

// WithRunContext attaches the caller Actor, session ID, and PageContext onto ctx so tools
// invoked during an agent turn can inspect identity and UI context via ActorFromContext,
// SessionIDFromContext, and PageContextFromContext.
func WithRunContext(ctx context.Context, actor Actor, sessionID string, pageCtx PageContext) context.Context {
	return builtin.WithRunContext(ctx, builtin.RunActor{
		ID:    actor.ID,
		Name:  actor.Name,
		Roles: actor.Roles,
		Meta:  actor.Meta,
	}, sessionID, map[string]any(pageCtx))
}

// ActorFromContext returns the authenticated Actor running the current agent turn, if present.
func ActorFromContext(ctx context.Context) (Actor, bool) {
	ra, ok := builtin.RunActorFromContext(ctx)
	if !ok {
		return Actor{}, false
	}
	return Actor{
		ID:    ra.ID,
		Name:  ra.Name,
		Roles: ra.Roles,
		Meta:  ra.Meta,
	}, true
}

// SessionIDFromContext returns the active session ID for the current tool invocation, if present.
func SessionIDFromContext(ctx context.Context) string {
	return builtin.SessionIDFromContext(ctx)
}

// PageContextFromContext returns the host PageContext attached to the current turn, if any.
func PageContextFromContext(ctx context.Context) PageContext {
	m := builtin.PageContextFromContext(ctx)
	if m == nil {
		return nil
	}
	return PageContext(m)
}

// Redactor sanitizes sensitive content before tool output enters the LLM or SessionStore.
type Redactor interface {
	Redact(input string) string
}

// RedactorFunc adapts an ordinary function to Redactor.
type RedactorFunc func(input string) string

func (f RedactorFunc) Redact(input string) string {
	if f == nil {
		return input
	}
	return f(input)
}

// ChainRedactors applies multiple Redactors sequentially.
func ChainRedactors(redactors ...Redactor) Redactor {
	return RedactorFunc(func(input string) string {
		out := input
		for _, r := range redactors {
			if r != nil {
				out = r.Redact(out)
			}
		}
		return out
	})
}

// RegexRedactor replaces matches of regular expressions with "[REDACTED]".
type RegexRedactor struct {
	patterns []*regexp.Regexp
}

var defaultRedactionPatterns = []*regexp.Regexp{
	// Bearer tokens
	regexp.MustCompile(`(?i)(bearer\s+)[a-z0-9._\-+/=]{8,}`),
	// Common API keys (sk-..., pk-..., ghp_..., xoxb-...)
	regexp.MustCompile(`\b(?:sk|pk|rk|ghp|gho|xoxb|xoxp)[-_][A-Za-z0-9_\-]{12,}\b`),
	// JWTs (three base64url segments)
	regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\b`),
	// JSON or key=value secrets for password/secret/token/api_key fields
	regexp.MustCompile(`(?i)("(?:password|passwd|secret|api_key|apikey|access_token|refresh_token|private_key|authorization)"\s*:\s*")([^"]{4,})(")`),
	regexp.MustCompile(`(?i)(\b(?:password|passwd|secret|api_key|apikey|access_token|token)\s*=\s*)([^\s&;,]{4,})`),
}

// DefaultRedactor returns a built-in Redactor that masks Bearer tokens, API keys, JWTs,
// and common password/secret/token JSON or key=value fields.
func DefaultRedactor() Redactor {
	return &RegexRedactor{patterns: defaultRedactionPatterns}
}

func (r *RegexRedactor) Redact(input string) string {
	if input == "" {
		return input
	}
	out := input
	for i, re := range r.patterns {
		switch i {
		case 0:
			out = re.ReplaceAllString(out, "${1}[REDACTED]")
		case 3:
			out = re.ReplaceAllString(out, "${1}[REDACTED]${3}")
		case 4:
			out = re.ReplaceAllString(out, "${1}[REDACTED]")
		default:
			out = re.ReplaceAllString(out, "[REDACTED]")
		}
	}
	return out
}

// AuditEvent represents a single auditable agent, tool, or command event.
type AuditEvent struct {
	ID               string        `json:"id,omitempty"`
	Timestamp        time.Time     `json:"timestamp"`
	SessionID        string        `json:"sessionId,omitempty"`
	RunID            string        `json:"runId,omitempty"`
	Actor            Actor         `json:"actor"`
	Action           string        `json:"action"` // e.g. "run.start", "run.finish", "run.error", "tool.call", "command.exec"
	ToolName         string        `json:"toolName,omitempty"`
	ToolArgs         string        `json:"toolArgs,omitempty"`
	Model            string        `json:"model,omitempty"`
	PromptTokens     int           `json:"promptTokens,omitempty"`
	CompletionTokens int           `json:"completionTokens,omitempty"`
	TotalTokens      int           `json:"totalTokens,omitempty"`
	Status           string        `json:"status"` // e.g. "ok", "error", "denied", "truncated"
	Duration         time.Duration `json:"-"`
	DurationMs       int64         `json:"durationMs"`
	Err              string        `json:"error,omitempty"`
}

// AuditHook receives audit events emitted during agent execution.
type AuditHook func(ctx context.Context, event AuditEvent)
