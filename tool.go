package agentkit

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/SummerTea/agentkit/internal/builtin"
)

// Tool defines a framework-agnostic tool executable by the Agent.
// Implementations use only Go standard library types; Eino internals are never exposed.
type Tool interface {
	// Name returns the unique identifier for this tool (e.g. "runtime_stats").
	Name() string
	// Description explains to the LLM what this tool does and when to call it.
	Description() string
	// ParametersSchema returns a JSON Schema object describing the tool's arguments.
	// Return nil or empty slice if the tool takes no arguments.
	ParametersSchema() json.RawMessage
	// ReadOnly reports whether this tool only reads state without mutating data.
	ReadOnly() bool
	// RequireConfirm reports whether this tool requires HITL confirmation before execution.
	RequireConfirm() bool
	// Execute runs the tool with raw JSON arguments and returns a string/JSON result.
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// ToolImage describes an image returned by a MultimodalTool (e.g. read_image).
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

// MultimodalTool extends Tool for implementations that emit images alongside text.
type MultimodalTool interface {
	Tool
	ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*ToolOutput, error)
}

// FormField defines a single field inside an interactive human feedback form.
type FormField = builtin.FormField

// FormSpec defines a schema-driven human feedback form rendered in the Web UI.
type FormSpec = builtin.FormSpec

// FormSubmission holds user-submitted values attached to ctx after resuming a FormTool.
type FormSubmission = builtin.FormSubmission

// FormTool extends Tool for interactive human-in-the-loop form collection.
type FormTool interface {
	Tool
	BuildForm(ctx context.Context, args json.RawMessage) (FormSpec, error)
}

// FormSubmissionFromContext extracts user-submitted form answers inside a FormTool's Execute call.
func FormSubmissionFromContext(ctx context.Context) (FormSubmission, bool) {
	return builtin.FormSubmissionFromContext(ctx)
}

// AskUserTool returns the built-in schema-driven human feedback tool ("ask_user").
func AskUserTool() FormTool {
	return builtin.AskUserTool()
}

// ToolAuthorizer is an optional interface that a Tool can implement to restrict visibility
// and execution to authorized Actors.
type ToolAuthorizer interface {
	Allowed(ctx context.Context, actor Actor) bool
}

// ToolFunc is a function signature for executing a tool.
type ToolFunc func(ctx context.Context, args json.RawMessage) (string, error)

// FuncTool is a convenience implementation of Tool backed by a Go function.
type FuncTool struct {
	ToolName      string
	ToolDesc      string
	Schema        json.RawMessage
	IsReadOnly    bool
	NeedsConfirm  bool
	RequiredRoles []string
	AllowFunc     func(ctx context.Context, actor Actor) bool
	Handler       ToolFunc
}

// NewFuncTool constructs a read-only FuncTool with the given name, description, JSON schema, and handler.
func NewFuncTool(name, description string, schema json.RawMessage, handler ToolFunc) *FuncTool {
	return &FuncTool{
		ToolName:   name,
		ToolDesc:   description,
		Schema:     schema,
		IsReadOnly: true,
		Handler:    handler,
	}
}

func (f *FuncTool) Name() string                      { return f.ToolName }
func (f *FuncTool) Description() string               { return f.ToolDesc }
func (f *FuncTool) ParametersSchema() json.RawMessage { return f.Schema }
func (f *FuncTool) ReadOnly() bool                    { return f.IsReadOnly }
func (f *FuncTool) RequireConfirm() bool              { return f.NeedsConfirm }

// Writable marks the tool as mutating (ReadOnly() == false).
func (f *FuncTool) Writable() *FuncTool {
	if f != nil {
		f.IsReadOnly = false
	}
	return f
}

// ReadOnlyTool marks the tool as read-only (ReadOnly() == true).
func (f *FuncTool) ReadOnlyTool() *FuncTool {
	if f != nil {
		f.IsReadOnly = true
	}
	return f
}

// WithConfirm requires human confirmation / HITL check before execution.
func (f *FuncTool) WithConfirm() *FuncTool {
	if f != nil {
		f.NeedsConfirm = true
	}
	return f
}

// WithoutConfirm disables confirmation gating for this tool.
func (f *FuncTool) WithoutConfirm() *FuncTool {
	if f != nil {
		f.NeedsConfirm = false
	}
	return f
}

// RequireRoles restricts this tool to Actors holding at least one of the listed roles (case-insensitive).
func (f *FuncTool) RequireRoles(roles ...string) *FuncTool {
	if f != nil {
		var cleaned []string
		for _, r := range roles {
			if tr := strings.TrimSpace(r); tr != "" {
				cleaned = append(cleaned, tr)
			}
		}
		f.RequiredRoles = cleaned
	}
	return f
}

// Allow attaches a custom per-actor authorization predicate to this tool.
func (f *FuncTool) Allow(fn func(ctx context.Context, actor Actor) bool) *FuncTool {
	if f != nil {
		f.AllowFunc = fn
	}
	return f
}

// Allowed implements ToolAuthorizer, checking AllowFunc and RequiredRoles against actor.
func (f *FuncTool) Allowed(ctx context.Context, actor Actor) bool {
	if f == nil {
		return false
	}
	if f.AllowFunc != nil && !f.AllowFunc(ctx, actor) {
		return false
	}
	if len(f.RequiredRoles) == 0 {
		return true
	}
	for _, need := range f.RequiredRoles {
		for _, have := range actor.Roles {
			if strings.EqualFold(strings.TrimSpace(have), need) {
				return true
			}
		}
	}
	return false
}

// NewMutationTool constructs a typed mutating *FuncTool that defaults to ReadOnly=false and RequireConfirm=true.
func NewMutationTool[In any](name, description string, handler func(ctx context.Context, in In) (any, error)) *FuncTool {
	return NewTypedTool(name, description, handler).Writable().WithConfirm()
}

func (f *FuncTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if f.Handler == nil {
		return "", nil
	}
	return f.Handler(ctx, args)
}

// NewTypedTool builds a read-only *FuncTool from a typed Go input struct and handler.
// Struct fields support `json`, `desc`/`description`, `enum` (comma-separated), and `required` tags.
func NewTypedTool[In any](name, description string, handler func(ctx context.Context, in In) (any, error)) *FuncTool {
	var zero In
	schema := buildStructSchema(reflect.TypeOf(zero))
	return &FuncTool{
		ToolName:   name,
		ToolDesc:   description,
		Schema:     schema,
		IsReadOnly: true,
		Handler: func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
			var in In
			trimmed := strings.TrimSpace(string(rawArgs))
			if trimmed != "" && trimmed != "null" {
				if err := json.Unmarshal(rawArgs, &in); err != nil {
					return "", fmt.Errorf("invalid arguments for %s: %w", name, err)
				}
			}
			if handler == nil {
				return "", nil
			}
			out, err := handler(ctx, in)
			if err != nil {
				return "", err
			}
			switch v := out.(type) {
			case nil:
				return "", nil
			case string:
				return v, nil
			case []byte:
				return string(v), nil
			default:
				b, err := json.Marshal(v)
				if err != nil {
					return "", err
				}
				return string(b), nil
			}
		},
	}
}

func buildStructSchema(t reflect.Type) json.RawMessage {
	for t != nil && t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}

	props := make(map[string]any)
	var required []string

	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		jsonTag := sf.Tag.Get("json")
		if jsonTag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(jsonTag, ",")
		if name == "" {
			name = sf.Name
		}
		hasOmitempty := strings.Contains(opts, "omitempty")

		prop := schemaForType(sf.Type)
		if desc := sf.Tag.Get("desc"); desc != "" {
			prop["description"] = desc
		} else if desc := sf.Tag.Get("description"); desc != "" {
			prop["description"] = desc
		}
		if enumRaw := sf.Tag.Get("enum"); enumRaw != "" {
			var vals []string
			for _, item := range strings.Split(enumRaw, ",") {
				if v := strings.TrimSpace(item); v != "" {
					vals = append(vals, v)
				}
			}
			if len(vals) > 0 {
				prop["enum"] = vals
			}
		}

		props[name] = prop

		reqTag := strings.ToLower(strings.TrimSpace(sf.Tag.Get("required")))
		switch reqTag {
		case "true", "yes", "1":
			required = append(required, name)
		case "false", "no", "0":
		default:
			if !hasOmitempty && sf.Type.Kind() != reflect.Ptr {
				required = append(required, name)
			}
		}
	}

	if len(props) == 0 {
		return nil
	}
	schema := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	b, _ := json.Marshal(schema)
	return b
}

func schemaForType(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice, reflect.Array:
		return map[string]any{
			"type":  "array",
			"items": schemaForType(t.Elem()),
		}
	case reflect.Map, reflect.Struct:
		return map[string]any{"type": "object"}
	default:
		return map[string]any{"type": "string"}
	}
}

// JSONSchemaProperty describes a single property in a JSON Schema object.
type JSONSchemaProperty struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
}

// ObjectSchema builds a standard JSON Schema ("type": "object") as json.RawMessage.
func ObjectSchema(properties map[string]JSONSchemaProperty, required ...string) json.RawMessage {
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
