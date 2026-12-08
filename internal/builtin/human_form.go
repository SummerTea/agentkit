package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// FormField defines a single input control inside a human feedback form rendered by ask_user.
type FormField struct {
	Name        string   `json:"name"`
	Label       string   `json:"label"`
	Type        string   `json:"type"` // text | textarea | number | boolean | select | multiselect
	Description string   `json:"description,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	Required    bool     `json:"required,omitempty"`
	Options     []string `json:"options,omitempty"`
	Default     any      `json:"default,omitempty"`
}

// FormSpec defines the structured human feedback form schema for UI rendering.
type FormSpec struct {
	Title       string      `json:"title"`
	Description string      `json:"description,omitempty"`
	SubmitLabel string      `json:"submitLabel,omitempty"`
	CancelLabel string      `json:"cancelLabel,omitempty"`
	Fields      []FormField `json:"fields"`
}

// FormToolSpec extends ToolSpec for tools that pause execution to collect structured user input via a form.
type FormToolSpec interface {
	ToolSpec
	BuildForm(ctx context.Context, args json.RawMessage) (FormSpec, error)
}

// FormSubmission holds user-submitted answers attached to context upon resuming a FormToolSpec interrupt.
type FormSubmission struct {
	Values  map[string]any
	Comment string
}

type formSubmissionCtxKey struct{}

// WithFormSubmission attaches submitted form values to ctx when resuming a FormToolSpec execution.
func WithFormSubmission(ctx context.Context, values map[string]any, comment string) context.Context {
	return context.WithValue(ctx, formSubmissionCtxKey{}, FormSubmission{
		Values:  values,
		Comment: comment,
	})
}

// FormSubmissionFromContext retrieves submitted form values from ctx if running on resume.
func FormSubmissionFromContext(ctx context.Context) (FormSubmission, bool) {
	if ctx == nil {
		return FormSubmission{}, false
	}
	sub, ok := ctx.Value(formSubmissionCtxKey{}).(FormSubmission)
	return sub, ok
}

type askUserTool struct{}

var askUserSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "title": {
      "type": "string",
      "description": "Short heading shown at the top of the human feedback form."
    },
    "description": {
      "type": "string",
      "description": "Optional context explaining why input is needed and how it will be used."
    },
    "submitLabel": {
      "type": "string",
      "description": "Optional custom label for the submit button."
    },
    "cancelLabel": {
      "type": "string",
      "description": "Optional custom label for the cancel button."
    },
    "fields": {
      "type": "array",
      "description": "Ordered list of form fields to render for the operator.",
      "items": {
        "type": "object",
        "properties": {
          "name": { "type": "string", "description": "Unique machine-readable key returned in submitted values." },
          "label": { "type": "string", "description": "Human-friendly field label." },
          "type": {
            "type": "string",
            "enum": ["text", "textarea", "number", "boolean", "select", "multiselect"],
            "description": "Input control type."
          },
          "description": { "type": "string", "description": "Helper text displayed beneath the input." },
          "placeholder": { "type": "string", "description": "Placeholder text for text/textarea/number fields." },
          "required": { "type": "boolean", "description": "Whether a non-empty value is required." },
          "options": {
            "type": "array",
            "items": { "type": "string" },
            "description": "Allowed choices for select and multiselect fields."
          },
          "default": { "description": "Optional default value matching the field type." }
        },
        "required": ["name", "type"]
      }
    }
  },
  "required": ["title", "fields"]
}`)

// AskUserTool returns the built-in human feedback form tool ("ask_user").
func AskUserTool() FormToolSpec {
	return &askUserTool{}
}

func (a *askUserTool) Name() string { return "ask_user" }

func (a *askUserTool) Description() string {
	return "Pause and ask the human user for structured input via an interactive form (supports text, textarea, number, boolean, select, and multiselect fields). Use when clarification, missing parameters, or an explicit decision is required before proceeding."
}

func (a *askUserTool) ParametersSchema() json.RawMessage {
	return askUserSchema
}

func (a *askUserTool) ReadOnly() bool { return true }

func (a *askUserTool) RequireConfirm() bool { return false }

func (a *askUserTool) BuildForm(_ context.Context, args json.RawMessage) (FormSpec, error) {
	if len(strings.TrimSpace(string(args))) == 0 {
		return FormSpec{}, errors.New("ask_user requires JSON arguments with title and fields")
	}
	var spec FormSpec
	if err := json.Unmarshal(args, &spec); err != nil {
		return FormSpec{}, fmt.Errorf("invalid ask_user arguments: %w", err)
	}
	return ValidateFormSpec(spec)
}

func (a *askUserTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if sub, ok := FormSubmissionFromContext(ctx); ok {
		payload := map[string]any{
			"status": "submitted",
			"values": sub.Values,
		}
		if strings.TrimSpace(sub.Comment) != "" {
			payload["comment"] = sub.Comment
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	spec, err := a.BuildForm(ctx, args)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ValidateFormSpec validates and normalizes a FormSpec for HITL checkpointing and UI rendering.
func ValidateFormSpec(spec FormSpec) (FormSpec, error) {
	spec.Title = strings.TrimSpace(spec.Title)
	if spec.Title == "" {
		spec.Title = "Human Feedback Required"
	}
	spec.Description = strings.TrimSpace(spec.Description)
	spec.SubmitLabel = strings.TrimSpace(spec.SubmitLabel)
	spec.CancelLabel = strings.TrimSpace(spec.CancelLabel)

	if len(spec.Fields) == 0 {
		return FormSpec{}, errors.New("form requires at least one field")
	}

	seen := make(map[string]struct{}, len(spec.Fields))
	normalized := make([]FormField, 0, len(spec.Fields))
	for i, f := range spec.Fields {
		name := strings.TrimSpace(f.Name)
		if name == "" {
			return FormSpec{}, fmt.Errorf("field[%d] requires a non-empty name", i)
		}
		if _, dup := seen[name]; dup {
			return FormSpec{}, fmt.Errorf("duplicate field name %q", name)
		}
		seen[name] = struct{}{}

		label := strings.TrimSpace(f.Label)
		if label == "" {
			label = name
		}

		ftype := strings.ToLower(strings.TrimSpace(f.Type))
		if ftype == "" {
			ftype = "text"
		}
		switch ftype {
		case "text", "textarea", "number", "boolean", "select", "multiselect":
		default:
			return FormSpec{}, fmt.Errorf("field %q has unsupported type %q", name, f.Type)
		}

		var opts []string
		for _, opt := range f.Options {
			if trimmed := strings.TrimSpace(opt); trimmed != "" {
				opts = append(opts, trimmed)
			}
		}
		if (ftype == "select" || ftype == "multiselect") && len(opts) == 0 {
			return FormSpec{}, fmt.Errorf("field %q (%s) requires non-empty options", name, ftype)
		}

		normalized = append(normalized, FormField{
			Name:        name,
			Label:       label,
			Type:        ftype,
			Description: strings.TrimSpace(f.Description),
			Placeholder: strings.TrimSpace(f.Placeholder),
			Required:    f.Required,
			Options:     opts,
			Default:     normalizeGobDefault(f.Default),
		})
	}
	spec.Fields = normalized
	return spec, nil
}

// normalizeGobDefault ensures values inside Default use gob-friendly concrete types
// (e.g., converting JSON-decoded []any to []string).
func normalizeGobDefault(v any) any {
	switch tv := v.(type) {
	case nil, string, bool, float64, int, int64:
		return tv
	case []string:
		return tv
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			out = append(out, fmt.Sprint(item))
		}
		return out
	default:
		return fmt.Sprint(tv)
	}
}
