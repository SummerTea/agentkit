package agui

import (
	"encoding/json"
	"strings"
)

// AG-UI 1.0 event type constants.
const (
	EventRunStarted         = "RUN_STARTED"
	EventTextMessageStart   = "TEXT_MESSAGE_START"
	EventTextMessageContent = "TEXT_MESSAGE_CONTENT"
	EventTextMessageEnd     = "TEXT_MESSAGE_END"
	EventToolCallStart      = "TOOL_CALL_START"
	EventToolCallArgs       = "TOOL_CALL_ARGS"
	EventToolCallEnd        = "TOOL_CALL_END"
	EventToolCallResult     = "TOOL_CALL_RESULT"
	EventRunFinished        = "RUN_FINISHED"
	EventRunError           = "RUN_ERROR"
	EventCustom             = "CUSTOM"
)

// RunAgentInput represents the AG-UI HTTP POST request payload.
type RunAgentInput struct {
	ThreadID       string          `json:"threadId"`
	RunID          string          `json:"runId"`
	ParentRunID    string          `json:"parentRunId,omitempty"`
	State          json.RawMessage `json:"state,omitempty"`
	Messages       []InputMessage  `json:"messages"`
	Tools          []InputTool     `json:"tools,omitempty"`
	Context        []ContextItem   `json:"context,omitempty"`
	ForwardedProps map[string]any  `json:"forwardedProps,omitempty"`
}

// InputMessage represents a single AG-UI message in RunAgentInput.
type InputMessage struct {
	ID         string          `json:"id,omitempty"`
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []InputToolCall `json:"toolCalls,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"`
}

// TextContent extracts plain text whether Content is a JSON string or an array of ContentParts.
func (m InputMessage) TextContent() string {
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

// InputToolCall represents an assistant tool call in message history.
type InputToolCall struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Function InputFunctionCall `json:"function"`
}

// InputFunctionCall describes the function name and JSON arguments string.
type InputFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// InputTool describes a client-declared tool in RunAgentInput.
type InputTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ContextItem is an AG-UI context entry sent from the frontend.
type ContextItem struct {
	Description string `json:"description"`
	Value       string `json:"value"`
}

// Event is any AG-UI SSE event payload.
type Event any

type RunStartedEvent struct {
	Type     string `json:"type"`
	ThreadID string `json:"threadId"`
	RunID    string `json:"runId"`
}

type TextMessageStartEvent struct {
	Type      string `json:"type"`
	MessageID string `json:"messageId"`
	Role      string `json:"role"`
}

type TextMessageContentEvent struct {
	Type      string `json:"type"`
	MessageID string `json:"messageId"`
	Delta     string `json:"delta"`
}

type TextMessageEndEvent struct {
	Type      string `json:"type"`
	MessageID string `json:"messageId"`
}

type ToolCallStartEvent struct {
	Type            string `json:"type"`
	ToolCallID      string `json:"toolCallId"`
	ToolCallName    string `json:"toolCallName"`
	ParentMessageID string `json:"parentMessageId,omitempty"`
}

type ToolCallArgsEvent struct {
	Type       string `json:"type"`
	ToolCallID string `json:"toolCallId"`
	Delta      string `json:"delta"`
}

type ToolCallEndEvent struct {
	Type       string `json:"type"`
	ToolCallID string `json:"toolCallId"`
}

type ToolCallResultEvent struct {
	Type       string `json:"type"`
	MessageID  string `json:"messageId"`
	ToolCallID string `json:"toolCallId"`
	Content    string `json:"content"`
	Role       string `json:"role,omitempty"`
}

type ContextUsage struct {
	PromptTokens     int     `json:"promptTokens,omitempty"`
	CompletionTokens int     `json:"completionTokens,omitempty"`
	TotalTokens      int     `json:"totalTokens"`
	MaxContextTokens int     `json:"maxContextTokens"`
	Percent          float64 `json:"percent"`
	Source           string  `json:"source,omitempty"` // "model" or "estimated"
}

type RunFinishedEvent struct {
	Type     string        `json:"type"`
	ThreadID string        `json:"threadId"`
	RunID    string        `json:"runId"`
	Usage    *ContextUsage `json:"usage,omitempty"`
}

type CustomEvent struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value any    `json:"value,omitempty"`
}

type RunErrorEvent struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}
