package agentkit

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// PageContext carries optional host-page context forwarded from the embedded UI
// (via postMessage bridge) or headless AG-UI callers.
type PageContext map[string]any

// PromptProvider dynamically builds the system prompt for each agent run.
type PromptProvider interface {
	SystemPrompt(ctx context.Context, actor Actor, pageCtx PageContext) (string, error)
}

// PromptFunc adapts an ordinary function to PromptProvider.
type PromptFunc func(ctx context.Context, actor Actor, pageCtx PageContext) (string, error)

func (f PromptFunc) SystemPrompt(ctx context.Context, actor Actor, pageCtx PageContext) (string, error) {
	return f(ctx, actor, pageCtx)
}

// StaticPrompt returns a PromptProvider that always yields the given static prompt.
func StaticPrompt(prompt string) PromptProvider {
	return PromptFunc(func(_ context.Context, _ Actor, _ PageContext) (string, error) {
		return prompt, nil
	})
}

// DefaultPromptProvider returns a PromptProvider that starts from basePrompt and
// appends authenticated actor metadata and any host PageContext in a structured block.
func DefaultPromptProvider(basePrompt string) PromptProvider {
	return PromptFunc(func(_ context.Context, actor Actor, pageCtx PageContext) (string, error) {
		var sb strings.Builder
		base := strings.TrimSpace(basePrompt)
		if base == "" {
			base = "You are a helpful embedded operations and diagnostics assistant. Use registered tools to answer accurately and concisely."
		}
		sb.WriteString(base)

		if actor.ID != "" || actor.Name != "" || len(actor.Roles) > 0 {
			sb.WriteString("\n\n[Authenticated Actor]")
			if actor.ID != "" {
				sb.WriteString(fmt.Sprintf("\n- ID: %s", actor.ID))
			}
			if actor.Name != "" {
				sb.WriteString(fmt.Sprintf("\n- Name: %s", actor.Name))
			}
			if len(actor.Roles) > 0 {
				sb.WriteString(fmt.Sprintf("\n- Roles: %s", strings.Join(actor.Roles, ", ")))
			}
		}

		if len(pageCtx) > 0 {
			if raw, err := json.Marshal(pageCtx); err == nil {
				sb.WriteString("\n\n[Current Host Page Context]\n")
				sb.Write(raw)
			}
		}
		return sb.String(), nil
	})
}
