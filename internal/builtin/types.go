// Package builtin provides hardened, standard-library-only toolkits used by
// both root agentkit (Config.Builtins) and optional public packages under tools/*.
package builtin

import (
	"context"
	"encoding/json"
	"unicode/utf8"
)

const truncationSuffix = "\n...[truncated]"

// ToolImage represents a binary image returned by a multimodal tool (e.g. read_image).
type ToolImage struct {
	Path      string `json:"path,omitempty"`
	MimeType  string `json:"mimeType"`
	Base64    string `json:"base64,omitempty"`
	URL       string `json:"url,omitempty"`
	Width     int    `json:"width,omitempty"`
	Height    int    `json:"height,omitempty"`
	SizeBytes int64  `json:"sizeBytes,omitempty"`
}

// ToolOutput carries structured multimodal tool output (text + images).
type ToolOutput struct {
	Text   string      `json:"text"`
	Images []ToolImage `json:"images,omitempty"`
}

// ToolSpec matches agentkit.Tool and engine.ToolSpec without circular imports.
type ToolSpec interface {
	Name() string
	Description() string
	ParametersSchema() json.RawMessage
	ReadOnly() bool
	RequireConfirm() bool
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// MultimodalToolSpec extends ToolSpec for tools returning image attachments alongside text.
type MultimodalToolSpec interface {
	ToolSpec
	ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*ToolOutput, error)
}

// FuncTool is a standard implementation of ToolSpec backed by a Go function.
type FuncTool struct {
	ToolName          string
	ToolDesc          string
	Schema            json.RawMessage
	IsReadOnly        bool
	NeedsConfirm      bool
	AutoApproveExempt func(args json.RawMessage) (bool, string)
	Handler           func(ctx context.Context, args json.RawMessage) (string, error)
}

func (f *FuncTool) Name() string                      { return f.ToolName }
func (f *FuncTool) Description() string               { return f.ToolDesc }
func (f *FuncTool) ParametersSchema() json.RawMessage { return f.Schema }
func (f *FuncTool) ReadOnly() bool                    { return f.IsReadOnly }
func (f *FuncTool) RequireConfirm() bool              { return f.NeedsConfirm }

// ExemptAutoApproval checks whether a specific call's arguments statically qualify for
// bypassing the sidecar LLM judge in ApprovalModeAuto.
func (f *FuncTool) ExemptAutoApproval(args json.RawMessage) (bool, string) {
	if f.AutoApproveExempt == nil {
		return false, ""
	}
	return f.AutoApproveExempt(args)
}

func (f *FuncTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if f.Handler == nil {
		return "", nil
	}
	return f.Handler(ctx, args)
}

// MultimodalFuncTool implements MultimodalToolSpec.
type MultimodalFuncTool struct {
	ToolName     string
	ToolDesc     string
	Schema       json.RawMessage
	IsReadOnly   bool
	NeedsConfirm bool
	Handler      func(ctx context.Context, args json.RawMessage) (*ToolOutput, error)
}

func (m *MultimodalFuncTool) Name() string                      { return m.ToolName }
func (m *MultimodalFuncTool) Description() string               { return m.ToolDesc }
func (m *MultimodalFuncTool) ParametersSchema() json.RawMessage { return m.Schema }
func (m *MultimodalFuncTool) ReadOnly() bool                    { return m.IsReadOnly }
func (m *MultimodalFuncTool) RequireConfirm() bool              { return m.NeedsConfirm }

func (m *MultimodalFuncTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	out, err := m.ExecuteMultimodal(ctx, args)
	if err != nil {
		return "", err
	}
	if out == nil {
		return "", nil
	}
	return out.Text, nil
}

func (m *MultimodalFuncTool) ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*ToolOutput, error) {
	if m.Handler == nil {
		return &ToolOutput{}, nil
	}
	return m.Handler(ctx, args)
}

// SchemaProp describes a JSON Schema property.
type SchemaProp struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
}

// ObjectSchema builds a standard JSON Schema object.
func ObjectSchema(properties map[string]SchemaProp, required ...string) json.RawMessage {
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	b, _ := json.Marshal(schema)
	return b
}

// TruncateUTF8 truncates s so the total byte length is <= maxBytes without splitting a UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncationSuffix) {
		limit := maxBytes
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		return s[:limit]
	}
	limit := maxBytes - len(truncationSuffix)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + truncationSuffix
}
