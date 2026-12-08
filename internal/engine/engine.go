package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"agentkit/internal/datastream"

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
	Messages        []datastream.UIMessage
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

// RunResult summarizes the messages and token usage produced during a run.
type RunResult struct {
	Produced         []RecordedMessage
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
}

// Engine encapsulates Eino ADK execution and AI SDK UI Message Stream v1 translation.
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

// NewChatAgent constructs an Eino ADK ChatModelAgent and Runner.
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

// RunStream executes the Eino ADK Runner and emits AI SDK UI Message Stream v1 chunks via emit.
func (e *Engine) RunStream(ctx context.Context, req RunRequest, emit func(datastream.Chunk) error) (*RunResult, error) {
	if e.chatModel == nil {
		return nil, errors.New("engine: chat model is not configured")
	}

	var stepBudget atomic.Int64
	einoTools := make([]tool.BaseTool, 0, len(req.Tools))
	for _, ts := range req.Tools {
		einoTools = append(einoTools, newGuardedTool(ts, req.Guardrails, &stepBudget))
	}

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

	assistantMsgID := "msg_" + uuid.NewString()
	if err := emit(datastream.StartChunk{
		Type:      "start",
		MessageID: assistantMsgID,
	}); err != nil {
		return nil, err
	}

	result := &RunResult{}
	iter := runner.Run(ctx, inputMsgs)
	stepOpen := false

	for {
		ev, ok := iter.Next()
		if !ok {
			break
		}
		if ev == nil {
			continue
		}
		if ev.Err != nil {
			if stepOpen {
				_ = emit(datastream.FinishStepChunk{Type: "finish-step"})
			}
			_ = emit(datastream.ErrorChunk{
				Type:      "error",
				ErrorText: formatErrorText(ev.Err),
			})
			return result, ev.Err
		}
		if ev.Output == nil || ev.Output.MessageOutput == nil {
			continue
		}

		mv := ev.Output.MessageOutput
		if mv.Role != schema.Tool {
			if stepOpen {
				if err := emit(datastream.FinishStepChunk{Type: "finish-step"}); err != nil {
					return result, err
				}
			}
			if err := emit(datastream.StartStepChunk{Type: "start-step"}); err != nil {
				return result, err
			}
			stepOpen = true
		}

		if err := handleMessageVariant(mv, req.Guardrails.Redact, emit, result); err != nil {
			if stepOpen {
				_ = emit(datastream.FinishStepChunk{Type: "finish-step"})
			}
			_ = emit(datastream.ErrorChunk{
				Type:      "error",
				ErrorText: formatErrorText(err),
			})
			return result, err
		}
	}

	if stepOpen {
		if err := emit(datastream.FinishStepChunk{Type: "finish-step"}); err != nil {
			return result, err
		}
	}

	if err := emit(datastream.FinishChunk{
		Type:         "finish",
		FinishReason: "stop",
	}); err != nil {
		return result, err
	}
	return result, nil
}

func handleMessageVariant(mv *adk.MessageVariant, redact func(string) string, emit func(datastream.Chunk) error, result *RunResult) error {
	if mv == nil {
		return nil
	}

	// Tool result message -> tool-output-available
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
		toolCallID := msg.ToolCallID
		if toolCallID == "" {
			toolCallID = "call_" + uuid.NewString()
		}

		var parsedOutput any = content
		var jsonVal any
		if err := json.Unmarshal([]byte(content), &jsonVal); err == nil {
			parsedOutput = jsonVal
		}

		if err := emit(datastream.ToolOutputAvailableChunk{
			Type:       "tool-output-available",
			ToolCallID: toolCallID,
			Output:     parsedOutput,
		}); err != nil {
			return err
		}
		result.Produced = append(result.Produced, RecordedMessage{
			ID:         "msg_" + uuid.NewString(),
			Role:       "tool",
			Content:    content,
			ToolCallID: toolCallID,
			ToolName:   msg.ToolName,
		})
		return nil
	}

	// Assistant message (streaming or non-streaming).
	textPartID := "txt_" + uuid.NewString()
	var textBuf strings.Builder
	textStarted := false

	type activeToolCall struct {
		id      string
		name    string
		started bool
		argsBuf strings.Builder
	}
	toolCallsByKey := make(map[string]*activeToolCall)
	var toolCallOrder []string

	closeText := func() error {
		if textStarted {
			textStarted = false
			return emit(datastream.TextEndChunk{
				Type: "text-end",
				ID:   textPartID,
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
				if err := emit(datastream.TextStartChunk{
					Type: "text-start",
					ID:   textPartID,
				}); err != nil {
					return err
				}
			}
			textBuf.WriteString(chunk.Content)
			if err := emit(datastream.TextDeltaChunk{
				Type:  "text-delta",
				ID:    textPartID,
				Delta: chunk.Content,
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
				if err := emit(datastream.ToolInputStartChunk{
					Type:       "tool-input-start",
					ToolCallID: active.id,
					ToolName:   active.name,
				}); err != nil {
					return err
				}
			}
			if tc.Function.Arguments != "" && active.started {
				active.argsBuf.WriteString(tc.Function.Arguments)
				if err := emit(datastream.ToolInputDeltaChunk{
					Type:           "tool-input-delta",
					ToolCallID:     active.id,
					InputTextDelta: tc.Function.Arguments,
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
						ID:      "msg_" + uuid.NewString(),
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
			rawArgs := strings.TrimSpace(active.argsBuf.String())
			var parsedInput any = map[string]any{}
			if rawArgs != "" {
				var v any
				if err := json.Unmarshal([]byte(rawArgs), &v); err == nil {
					parsedInput = v
				} else {
					parsedInput = map[string]any{"raw": rawArgs}
				}
			}
			if err := emit(datastream.ToolInputAvailableChunk{
				Type:       "tool-input-available",
				ToolCallID: active.id,
				ToolName:   active.name,
				Input:      parsedInput,
			}); err != nil {
				return err
			}
		}
	}

	if textBuf.Len() > 0 {
		result.Produced = append(result.Produced, RecordedMessage{
			ID:      "msg_" + uuid.NewString(),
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

func toSchemaMessages(in []datastream.UIMessage) []*schema.Message {
	out := make([]*schema.Message, 0, len(in))
	for _, m := range in {
		content := m.TextContent()
		switch strings.ToLower(m.Role) {
		case "system", "developer":
			continue
		case "user":
			out = append(out, schema.UserMessage(content))
		case "assistant":
			if content != "" {
				out = append(out, schema.AssistantMessage(content, nil))
			}
		case "tool":
			out = append(out, schema.ToolMessage(content, m.ID))
		}
	}
	return out
}

func formatErrorText(err error) string {
	switch {
	case errors.Is(err, ErrMaxStepsExceeded):
		return "[MAX_STEPS_EXCEEDED] " + err.Error()
	case errors.Is(err, ErrToolConfirmationRequired):
		return "[CONFIRMATION_REQUIRED] " + err.Error()
	case errors.Is(err, ErrToolReadOnlyViolation):
		return "[READ_ONLY_VIOLATION] " + err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "[TIMEOUT] " + err.Error()
	case errors.Is(err, context.Canceled):
		return "[CANCELED] " + err.Error()
	default:
		return err.Error()
	}
}
