package agentkit

import (
	"context"
	"encoding/json"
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
	// RequireConfirm reserves Phase 2 human-in-the-loop confirmation metadata.
	RequireConfirm() bool
	// Execute runs the tool with raw JSON arguments and returns a string/JSON result.
	Execute(ctx context.Context, args json.RawMessage) (string, error)
}

// ToolFunc is a function signature for executing a tool.
type ToolFunc func(ctx context.Context, args json.RawMessage) (string, error)

// FuncTool is a convenience implementation of Tool backed by a Go function.
type FuncTool struct {
	ToolName       string
	ToolDesc       string
	Schema         json.RawMessage
	IsReadOnly     bool
	NeedsConfirm   bool
	Handler        ToolFunc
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

func (f *FuncTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if f.Handler == nil {
		return "", nil
	}
	return f.Handler(ctx, args)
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
