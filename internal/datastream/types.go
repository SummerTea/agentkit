// Package datastream implements the Vercel AI SDK UI Message Stream Protocol v1
// (x-vercel-ai-ui-message-stream: v1) for streaming Eino agent runs to assistant-ui.
package datastream

import (
	"encoding/json"
	"strings"
)

// Stream protocol header required by AI SDK v5+ / @assistant-ui/react-ai-sdk.
const (
	HeaderStreamProtocol        = "x-vercel-ai-ui-message-stream"
	HeaderStreamProtocolVersion = "v1"
)

// ChatRequest represents the JSON body sent by AI SDK useChat / DefaultChatTransport to POST /api/chat.
type ChatRequest struct {
	ID          string         `json:"id"`
	Messages    []UIMessage    `json:"messages"`
	PageContext map[string]any `json:"pageContext,omitempty"`
	Trigger     string         `json:"trigger,omitempty"`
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

// DataChunk emits custom `data-*` parts (e.g., "data-usage", "data-compacted").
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
