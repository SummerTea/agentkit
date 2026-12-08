package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"agentkit/internal/agui"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

// LLMOptions configures the underlying OpenAI-compatible ChatModel inside internal/engine.
type LLMOptions struct {
	BaseURL     string
	APIKey      string
	Model       string
	Temperature *float32
	MaxTokens   *int
	HTTPTimeout time.Duration
}

// CheckpointStore mirrors adk.CheckPointStore for Phase 2 interrupt/resume persistence.
type CheckpointStore interface {
	Get(ctx context.Context, checkpointID string) ([]byte, bool, error)
	Set(ctx context.Context, checkpointID string, data []byte) error
}

// RunRequest describes a single agent execution turn.
type RunRequest struct {
	AgentName       string
	Description     string
	SystemPrompt    string
	ThreadID        string
	RunID           string
	Messages        []agui.InputMessage
	Tools           []ToolSpec
	Guardrails      GuardrailOptions
	CheckpointStore CheckpointStore
}

// RecordedMessage captures a sanitized assistant or tool message produced during a run.
type RecordedMessage struct {
	ID         string
	Role       string
	Content    string
	ToolCallID string
	ToolName   string
}

// RunResult summarizes the messages produced during a run for persistence.
type RunResult struct {
	Produced         []RecordedMessage
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Engine encapsulates Eino ADK execution and AG-UI event translation.
type Engine struct {
	chatModel model.ToolCallingChatModel
}

// NewOpenAIChatModel constructs an Eino OpenAI-compatible ChatModel.
func NewOpenAIChatModel(ctx context.Context, opts LLMOptions) (*openai.ChatModel, error) {
	timeout := opts.HTTPTimeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return openai.NewChatModel(ctx, &openai.ChatModelConfig{
		BaseURL:     opts.BaseURL,
		APIKey:      opts.APIKey,
		Model:       opts.Model,
		Temperature: opts.Temperature,
		MaxTokens:   opts.MaxTokens,
		HTTPClient:  &http.Client{Timeout: timeout},
	})
}

// New creates an Engine backed by an OpenAI-compatible ChatModel.
func New(ctx context.Context, opts LLMOptions) (*Engine, error) {
	cm, err := NewOpenAIChatModel(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Engine{chatModel: cm}, nil
}

// NewWithModel creates an Engine with an injected ToolCallingChatModel (for deterministic testing).
func NewWithModel(cm model.ToolCallingChatModel) *Engine {
	return &Engine{chatModel: cm}
}

// NewChatAgent constructs an Eino ADK ChatModelAgent and Runner (helper kept for internal tests).
func NewChatAgent(ctx context.Context, name, description, instruction string, cm model.ToolCallingChatModel, tools []tool.BaseTool, maxIterations int, cpStore CheckpointStore) (*adk.Runner, error) {
	if maxIterations <= 0 {
		maxIterations = 8
	}
	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name:          name,
		Description:   description,
		Instruction:   instruction,
		Model:         cm,
		MaxIterations: maxIterations,
		ToolsConfig: adk.ToolsConfig{
			ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools: tools,
			},
		},
	})
	if err != nil {
		return nil, err
	}
	runnerCfg := adk.RunnerConfig{
		Agent:           agent,
		EnableStreaming: true,
	}
	if cpStore != nil {
		runnerCfg.CheckPointStore = cpStore
	}
	return adk.NewRunner(ctx, runnerCfg), nil
}

// UserMessage creates a schema.Message with role User (kept internal to engine).
func UserMessage(content string) *schema.Message {
	return schema.UserMessage(content)
}

// Summarize condenses older conversation history into a concise, structured summary using the LLM.
func (e *Engine) Summarize(ctx context.Context, transcript string) (string, error) {
	if e.chatModel == nil {
		return "", errors.New("engine: chat model is not configured")
	}
	msgs := []*schema.Message{
		schema.SystemMessage(
			"You are a conversation compactor. Summarize the prior conversation concisely in the same language as the user, preserving key facts, decisions, file paths, tool findings, error messages, and open tasks. Output plain Markdown bullet points under 400 words.",
		),
		schema.UserMessage("Compact the following conversation history:\n\n" + transcript),
	}
	resp, err := e.chatModel.Generate(ctx, msgs)
	if err != nil {
		return "", err
	}
	if resp == nil || strings.TrimSpace(resp.Content) == "" {
		return "", errors.New("engine: empty compaction summary")
	}
	return strings.TrimSpace(resp.Content), nil
}

// RunStream executes the Eino ADK Runner and emits AG-UI events in real time via emit.
func (e *Engine) RunStream(ctx context.Context, req RunRequest, emit func(agui.Event) error) (*RunResult, error) {
	if e.chatModel == nil {
		return nil, errors.New("engine: chat model is not configured")
	}
	threadID := req.ThreadID
	if threadID == "" {
		threadID = "thread_" + uuid.NewString()
	}
	runID := req.RunID
	if runID == "" {
		runID = "run_" + uuid.NewString()
	}

	var stepBudget atomic.Int64
	einoTools := make([]tool.BaseTool, 0, len(req.Tools))
	for _, ts := range req.Tools {
		einoTools = append(einoTools, newGuardedTool(ts, req.Guardrails, &stepBudget))
	}

	// Eino MaxIterations counts model+tool iterations; allow MaxSteps+2 so tool-step budget
	// or final answer after MaxSteps tool calls has room, while still hard-capping runaway loops.
	maxIter := req.Guardrails.MaxSteps + 2
	if req.Guardrails.MaxSteps <= 0 {
		maxIter = 10
	}

	runner, err := NewChatAgent(
		ctx,
		req.AgentName,
		req.Description,
		req.SystemPrompt,
		e.chatModel,
		einoTools,
		maxIter,
		req.CheckpointStore,
	)
	if err != nil {
		return nil, fmt.Errorf("engine: build chat agent: %w", err)
	}

	inputMsgs := toSchemaMessages(req.Messages)
	if len(inputMsgs) == 0 {
		return nil, errors.New("engine: at least one input message is required")
	}

	if err := emit(agui.RunStartedEvent{
		Type:     agui.EventRunStarted,
		ThreadID: threadID,
		RunID:    runID,
	}); err != nil {
		return nil, err
	}

	result := &RunResult{}
	iter := runner.Run(ctx, inputMsgs)

	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev == nil {
			continue
		}
		if ev.Err != nil {
			_ = emit(agui.RunErrorEvent{
				Type:    agui.EventRunError,
				Message: ev.Err.Error(),
				Code:    errorCodeFor(ev.Err),
			})
			return result, ev.Err
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}

		if err := handleMessageVariant(ev.Output.MessageOutput, req.Guardrails.Redact, emit, result); err != nil {
			_ = emit(agui.RunErrorEvent{
				Type:    agui.EventRunError,
				Message: err.Error(),
				Code:    errorCodeFor(err),
			})
			return result, err
		}
	}

	if err := emit(agui.RunFinishedEvent{
		Type:     agui.EventRunFinished,
		ThreadID: threadID,
		RunID:    runID,
	}); err != nil {
		return result, err
	}
	return result, nil
}

func handleMessageVariant(mv *adk.MessageVariant, redact func(string) string, emit func(agui.Event) error, result *RunResult) error {
	if mv == nil {
		return nil
	}

	// Tool result message (always materialized, already redacted & truncated by guardedTool,
	// with a second redaction pass as defense-in-depth).
	if mv.Role == schema.Tool {
		msg, err := mv.GetMessage()
		if err != nil {
			return err
		}
		if msg == nil {
			return nil
		}
		content := msg.Content
		if redact != nil {
			content = redact(content)
		}
		msgID := "msg_" + uuid.NewString()
		toolCallID := msg.ToolCallID
		if toolCallID == "" {
			toolCallID = "call_" + uuid.NewString()
		}
		if err := emit(agui.ToolCallResultEvent{
			Type:       agui.EventToolCallResult,
			MessageID:  msgID,
			ToolCallID: toolCallID,
			Content:    content,
			Role:       "tool",
		}); err != nil {
			return err
		}
		result.Produced = append(result.Produced, RecordedMessage{
			ID:         msgID,
			Role:       "tool",
			Content:    content,
			ToolCallID: toolCallID,
			ToolName:   msg.ToolName,
		})
		return nil
	}

	// Assistant message (streaming or non-streaming).
	msgID := "msg_" + uuid.NewString()
	var textBuf strings.Builder
	textStarted := false

	type activeToolCall struct {
		id      string
		name    string
		started bool
	}
	toolCallsByKey := make(map[string]*activeToolCall)
	var toolCallOrder []string

	closeText := func() error {
		if textStarted {
			textStarted = false
			return emit(agui.TextMessageEndEvent{
				Type:      agui.EventTextMessageEnd,
				MessageID: msgID,
			})
		}
		return nil
	}

	processChunk := func(chunk *schema.Message) error {
		if chunk == nil {
			return nil
		}
		if chunk.ResponseMeta != nil && chunk.ResponseMeta.Usage != nil {
			u := chunk.ResponseMeta.Usage
			if u.PromptTokens > 0 {
				result.PromptTokens = u.PromptTokens
			}
			if u.CompletionTokens > 0 {
				result.CompletionTokens = u.CompletionTokens
			}
			if u.TotalTokens > 0 {
				result.TotalTokens = u.TotalTokens
			}
		}
		if chunk.Content != "" {
			if !textStarted {
				textStarted = true
				if err := emit(agui.TextMessageStartEvent{
					Type:      agui.EventTextMessageStart,
					MessageID: msgID,
					Role:      "assistant",
				}); err != nil {
					return err
				}
			}
			textBuf.WriteString(chunk.Content)
			if err := emit(agui.TextMessageContentEvent{
				Type:      agui.EventTextMessageContent,
				MessageID: msgID,
				Delta:     chunk.Content,
			}); err != nil {
				return err
			}
		}

		for i, tc := range chunk.ToolCalls {
			key := toolCallKey(tc, i)
			active, exists := toolCallsByKey[key]
			if !exists {
				tcID := tc.ID
				if tcID == "" {
					tcID = "call_" + uuid.NewString()
				}
				active = &activeToolCall{id: tcID, name: tc.Function.Name}
				toolCallsByKey[key] = active
				toolCallOrder = append(toolCallOrder, key)
			} else {
				if tc.ID != "" {
					active.id = tc.ID
				}
				if tc.Function.Name != "" {
					active.name = tc.Function.Name
				}
			}
			if !active.started && active.name != "" {
				if err := closeText(); err != nil {
					return err
				}
				active.started = true
				if err := emit(agui.ToolCallStartEvent{
					Type:            agui.EventToolCallStart,
					ToolCallID:      active.id,
					ToolCallName:    active.name,
					ParentMessageID: msgID,
				}); err != nil {
					return err
				}
			}
			if tc.Function.Arguments != "" && active.started {
				if err := emit(agui.ToolCallArgsEvent{
					Type:       agui.EventToolCallArgs,
					ToolCallID: active.id,
					Delta:      tc.Function.Arguments,
				}); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if mv.IsStreaming && mv.MessageStream != nil {
		defer mv.MessageStream.Close()
		for {
			chunk, err := mv.MessageStream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				if textBuf.Len() > 0 {
					result.Produced = append(result.Produced, RecordedMessage{
						ID:      msgID,
						Role:    "assistant",
						Content: textBuf.String(),
					})
				}
				return err
			}
			if err := processChunk(chunk); err != nil {
				return err
			}
		}
	} else if mv.Message != nil {
		if err := processChunk(mv.Message); err != nil {
			return err
		}
	}

	if err := closeText(); err != nil {
		return err
	}
	for _, key := range toolCallOrder {
		active := toolCallsByKey[key]
		if active.started {
			if err := emit(agui.ToolCallEndEvent{
				Type:       agui.EventToolCallEnd,
				ToolCallID: active.id,
			}); err != nil {
				return err
			}
		}
	}

	if textBuf.Len() > 0 {
		result.Produced = append(result.Produced, RecordedMessage{
			ID:      msgID,
			Role:    "assistant",
			Content: textBuf.String(),
		})
	}
	return nil
}

func toolCallKey(tc schema.ToolCall, fallbackIdx int) string {
	if tc.Index != nil {
		return fmt.Sprintf("idx:%d", *tc.Index)
	}
	if tc.ID != "" {
		return "id:" + tc.ID
	}
	return fmt.Sprintf("pos:%d", fallbackIdx)
}

func toSchemaMessages(in []agui.InputMessage) []*schema.Message {
	out := make([]*schema.Message, 0, len(in))
	for _, m := range in {
		content := m.TextContent()
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			// System prompts are controlled server-side by PromptProvider.
			continue
		case "user":
			out = append(out, schema.UserMessage(content))
		case "assistant":
			msg := schema.AssistantMessage(content, nil)
			for _, tc := range m.ToolCalls {
				msg.ToolCalls = append(msg.ToolCalls, schema.ToolCall{
					ID:   tc.ID,
					Type: tc.Type,
					Function: schema.FunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
			out = append(out, msg)
		case "tool":
			out = append(out, schema.ToolMessage(content, m.ToolCallID))
		}
	}
	return out
}

func errorCodeFor(err error) string {
	switch {
	case errors.Is(err, ErrMaxStepsExceeded):
		return "MAX_STEPS_EXCEEDED"
	case errors.Is(err, ErrToolConfirmationRequired):
		return "CONFIRMATION_REQUIRED"
	case errors.Is(err, ErrToolReadOnlyViolation):
		return "READ_ONLY_VIOLATION"
	case errors.Is(err, context.DeadlineExceeded):
		return "TIMEOUT"
	case errors.Is(err, context.Canceled):
		return "CANCELED"
	default:
		return "RUN_ERROR"
	}
}
