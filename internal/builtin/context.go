package builtin

import "context"

// RunActor identifies the authenticated caller executing the current agent run.
type RunActor struct {
	ID    string            `json:"id"`
	Name  string            `json:"name,omitempty"`
	Roles []string          `json:"roles,omitempty"`
	Meta  map[string]string `json:"meta,omitempty"`
}

type runContextPayload struct {
	actor     RunActor
	hasActor  bool
	sessionID string
	pageCtx   map[string]any
}

type runCtxKey struct{}

// WithRunContext attaches actor, sessionID, and pageContext onto ctx for downstream tools.
func WithRunContext(ctx context.Context, actor RunActor, sessionID string, pageCtx map[string]any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	var clonedMeta map[string]string
	if len(actor.Meta) > 0 {
		clonedMeta = make(map[string]string, len(actor.Meta))
		for k, v := range actor.Meta {
			clonedMeta[k] = v
		}
	}
	clonedActor := RunActor{
		ID:    actor.ID,
		Name:  actor.Name,
		Roles: append([]string(nil), actor.Roles...),
		Meta:  clonedMeta,
	}
	var clonedPage map[string]any
	if len(pageCtx) > 0 {
		clonedPage = make(map[string]any, len(pageCtx))
		for k, v := range pageCtx {
			clonedPage[k] = v
		}
	}
	return context.WithValue(ctx, runCtxKey{}, runContextPayload{
		actor:     clonedActor,
		hasActor:  actor.ID != "" || actor.Name != "" || len(actor.Roles) > 0 || len(actor.Meta) > 0,
		sessionID: sessionID,
		pageCtx:   clonedPage,
	})
}

// RunActorFromContext extracts the authenticated RunActor attached to ctx.
func RunActorFromContext(ctx context.Context) (RunActor, bool) {
	if ctx == nil {
		return RunActor{}, false
	}
	p, ok := ctx.Value(runCtxKey{}).(runContextPayload)
	if !ok || !p.hasActor {
		return RunActor{}, false
	}
	return p.actor, true
}

// SessionIDFromContext extracts the active session ID attached to ctx.
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	p, ok := ctx.Value(runCtxKey{}).(runContextPayload)
	if !ok {
		return ""
	}
	return p.sessionID
}

// PageContextFromContext extracts a shallow clone of the host PageContext attached to ctx.
func PageContextFromContext(ctx context.Context) map[string]any {
	if ctx == nil {
		return nil
	}
	p, ok := ctx.Value(runCtxKey{}).(runContextPayload)
	if !ok || len(p.pageCtx) == 0 {
		return nil
	}
	out := make(map[string]any, len(p.pageCtx))
	for k, v := range p.pageCtx {
		out[k] = v
	}
	return out
}
