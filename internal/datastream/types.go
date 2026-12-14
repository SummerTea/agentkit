// Package datastream implements the Vercel AI SDK UI Message Stream Protocol v1
// (x-vercel-ai-ui-message-stream: v1) for streaming Eino agent runs to assistant-ui.
package datastream

import (
	"encoding/json"
	"strings"
	"time"
)

// Stream protocol header required by AI SDK v5+ / @assistant-ui/react-ai-sdk.
const (
	HeaderStreamProtocol        = "x-vercel-ai-ui-message-stream"
	HeaderStreamProtocolVersion = "v1"
)

// WorkspaceAttachment describes a file uploaded to and persisted inside the workspace.
type WorkspaceAttachment struct {
	ID         string    `json:"id,omitempty"`
	Name       string    `json:"name,omitempty"`
	Path       string    `json:"path"`
	MediaType  string    `json:"mediaType,omitempty"`
	Kind       string    `json:"kind,omitempty"`
	SizeBytes  int64     `json:"sizeBytes,omitempty"`
	DurationMs int64     `json:"durationMs,omitempty"`
	Transcript string    `json:"transcript,omitempty"`
	IsImage    bool      `json:"isImage,omitempty"`
	URL        string    `json:"url,omitempty"`
	UploadedAt time.Time `json:"uploadedAt,omitempty"`
}

// ChatRequest represents the single-turn JSON body sent to POST /api/chat.
// Conversation history is strictly server-managed via SessionStore; callers may supply
// either Message or a single-element Messages slice with role "user" (or omit both when
// Trigger is "regenerate-message").
type ChatRequest struct {
	ID           string                `json:"id"`
	MessageID    string                `json:"messageId,omitempty"`
	Message      *UIMessage            `json:"message,omitempty"`
	Messages     []UIMessage           `json:"messages,omitempty"`
	PageContext  map[string]any        `json:"pageContext,omitempty"`
	Attachments  []WorkspaceAttachment `json:"attachments,omitempty"`
	Trigger      string                `json:"trigger,omitempty"`
	ApprovalMode string                `json:"approvalMode,omitempty"`
}

// ResumeDecisionPayload carries the operator's approval or structured form submission for one interrupt ID.
type ResumeDecisionPayload struct {
	Approved bool           `json:"approved"`
	Comment  string         `json:"comment,omitempty"`
	FormData map[string]any `json:"formData,omitempty"`
}

// ResumeRequest represents the JSON body sent to POST /api/chat/resume.
type ResumeRequest struct {
	SessionID    string                           `json:"sessionId"`
	CheckpointID string                           `json:"checkpointId"`
	ApprovalMode string                           `json:"approvalMode,omitempty"`
	Decisions    map[string]ResumeDecisionPayload `json:"decisions"`
}

// UIMessage matches AI SDK v5/v6/v7 UIMessage shape (parts array) while also accepting
// plain content strings for simple headless API callers.
type UIMessage struct {
	ID      string          `json:"id,omitempty"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content,omitempty"`
	Parts   []UIMessagePart `json:"parts,omitempty"`
}

// UIMessagePart represents a typed part inside UIMessage.Parts.
type UIMessagePart struct {
	Type       string          `json:"type"`
	Text       string          `json:"text,omitempty"`
	MediaType  string          `json:"mediaType,omitempty"`
	Filename   string          `json:"filename,omitempty"`
	URL        string          `json:"url,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"`
	ToolName   string          `json:"toolName,omitempty"`
	Input      json.RawMessage `json:"input,omitempty"`
	Output     json.RawMessage `json:"output,omitempty"`
}

// TextContent extracts plain text from UIMessage (preferring Parts, falling back to Content).
func (m UIMessage) TextContent() string {
	if len(m.Parts) > 0 {
		var sb strings.Builder
		for _, p := range m.Parts {
			if p.Type == "text" && p.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(p.Text)
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	if len(m.Content) == 0 || string(m.Content) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Content, &parts); err == nil {
		var sb strings.Builder
		for _, p := range parts {
			if p.Type == "text" && p.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return string(m.Content)
}

// FileParts returns all file/image attachment parts attached to this message.
func (m UIMessage) FileParts() []UIMessagePart {
	if len(m.Parts) == 0 {
		return nil
	}
	var out []UIMessagePart
	for _, p := range m.Parts {
		if (p.Type == "file" || p.Type == "image") && strings.TrimSpace(p.URL) != "" {
			out = append(out, p)
		}
	}
	return out
}

// ContextUsage reports token consumption against MaxContextTokens.
type ContextUsage struct {
	PromptTokens     int     `json:"promptTokens,omitempty"`
	CompletionTokens int     `json:"completionTokens,omitempty"`
	TotalTokens      int     `json:"totalTokens"`
	MaxContextTokens int     `json:"maxContextTokens"`
	Percent          float64 `json:"percent"`
	Source           string  `json:"source,omitempty"` // "model" or "estimated"
}

// Chunk is any AI SDK UI Message Stream v1 event payload.
type Chunk any

type StartChunk struct {
	Type      string `json:"type"` // "start"
	MessageID string `json:"messageId,omitempty"`
}

type StartStepChunk struct {
	Type string `json:"type"` // "start-step"
}

type FinishStepChunk struct {
	Type string `json:"type"` // "finish-step"
}

type TextStartChunk struct {
	Type string `json:"type"` // "text-start"
	ID   string `json:"id"`
}

type TextDeltaChunk struct {
	Type  string `json:"type"` // "text-delta"
	ID    string `json:"id"`
	Delta string `json:"delta"`
}

type TextEndChunk struct {
	Type string `json:"type"` // "text-end"
	ID   string `json:"id"`
}

type ReasoningStartChunk struct {
	Type string `json:"type"` // "reasoning-start"
	ID   string `json:"id"`
}

type ReasoningDeltaChunk struct {
	Type  string `json:"type"` // "reasoning-delta"
	ID    string `json:"id"`
	Delta string `json:"delta"`
}

type ReasoningEndChunk struct {
	Type string `json:"type"` // "reasoning-end"
	ID   string `json:"id"`
}

type ToolInputStartChunk struct {
	Type       string `json:"type"` // "tool-input-start"
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
}

type ToolInputDeltaChunk struct {
	Type           string `json:"type"` // "tool-input-delta"
	ToolCallID     string `json:"toolCallId"`
	InputTextDelta string `json:"inputTextDelta"`
}

type ToolInputAvailableChunk struct {
	Type       string `json:"type"` // "tool-input-available"
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	Input      any    `json:"input"`
}

type ToolOutputAvailableChunk struct {
	Type       string `json:"type"` // "tool-output-available"
	ToolCallID string `json:"toolCallId"`
	Output     any    `json:"output"`
}

type ToolOutputErrorChunk struct {
	Type       string `json:"type"` // "tool-output-error"
	ToolCallID string `json:"toolCallId"`
	ErrorText  string `json:"errorText"`
}

// DataChunk emits custom `data-*` parts (e.g., "data-usage", "data-compacted", "data-tool-meta").
type DataChunk struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

type FinishChunk struct {
	Type         string `json:"type"` // "finish"
	FinishReason string `json:"finishReason,omitempty"`
}

type ErrorChunk struct {
	Type      string `json:"type"` // "error"
	ErrorText string `json:"errorText"`
}
