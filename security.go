package agentkit

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"
)

var (
	// ErrUnauthenticated indicates the incoming request could not be authenticated.
	ErrUnauthenticated = errors.New("agentkit: unauthenticated request")
	// ErrForbidden indicates the authenticated actor is not authorized to perform the action.
	ErrForbidden = errors.New("agentkit: forbidden")
)

// Actor identifies the authenticated caller invoking the Agent.
type Actor struct {
	ID    string
	Name  string
	Roles []string
	Meta  map[string]string
}

// ActorResolver authenticates an incoming HTTP request.
// Fail-closed: returning an error or an Actor with an empty ID rejects the request with 401.
type ActorResolver func(ctx context.Context, r *http.Request) (Actor, error)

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

// AuditEvent represents a single auditable agent or tool event.
type AuditEvent struct {
	Timestamp time.Time
	SessionID string
	RunID     string
	Actor     Actor
	Action    string // e.g. "run.start", "run.finish", "run.error", "tool.call"
	ToolName  string
	Status    string // e.g. "ok", "error", "denied", "truncated"
	Duration  time.Duration
	Err       string
}

// AuditHook receives audit events emitted during agent execution.
type AuditHook func(ctx context.Context, event AuditEvent)
