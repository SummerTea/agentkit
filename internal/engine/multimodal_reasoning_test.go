package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/SummerTea/agentkit/internal/datastream"

	"github.com/cloudwego/eino/schema"
)

type stubMultiTool struct {
	name string
}

func (s *stubMultiTool) Name() string                      { return s.name }
func (s *stubMultiTool) Description() string               { return "reads mock image" }
func (s *stubMultiTool) ParametersSchema() json.RawMessage { return nil }
func (s *stubMultiTool) ReadOnly() bool                    { return true }
func (s *stubMultiTool) RequireConfirm() bool              { return false }
func (s *stubMultiTool) Execute(_ context.Context, _ json.RawMessage) (string, error) {
	return `{"path":"arch.png","width":10,"height":10}`, nil
}
func (s *stubMultiTool) ExecuteMultimodal(_ context.Context, _ json.RawMessage) (*ToolOutput, error) {
	return &ToolOutput{
		Text: `{"path":"arch.png","width":10,"height":10}`,
		Images: []ToolImage{
			{Path: "arch.png", MimeType: "image/png", Base64: "AAAA", Width: 10, Height: 10, SizeBytes: 4},
		},
	}, nil
}

func TestEngineReasoningStreamingAndToolMeta(t *testing.T) {
	idx0 := 0
	mock := &mockChatModel{
		turns: [][]*schema.Message{
			{
				{Role: schema.Assistant, ReasoningContent: "Let me "},
				{Role: schema.Assistant, ReasoningContent: "check."},
				{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx0,
							ID:       "call_r1",
							Type:     "function",
							Function: schema.FunctionCall{Name: "ping", Arguments: `{"host":"db"}`},
						},
					},
				},
			},
			{
				{Role: schema.Assistant, Content: "All healthy."},
			},
		},
	}

	eng := NewWithModel(mock)
	var chunks []string
	var sawToolMeta bool
	res, err := eng.RunStream(context.Background(), RunRequest{
		AgentName:    "reason-agent",
		SystemPrompt: "test",
		ThreadID:     "t-rsn",
		EmitToolMeta: true,
		Messages:     []datastream.UIMessage{{ID: "u1", Role: "user", Parts: []datastream.UIMessagePart{{Type: "text", Text: "check"}}}},
		Tools: []ToolSpec{
			&stubTool{name: "ping", desc: "ping", exec: func(_ context.Context, _ json.RawMessage) (string, error) { return `{"ok":true}`, nil }},
		},
		Guardrails: GuardrailOptions{MaxSteps: 3},
	}, func(ch datastream.Chunk) error {
		b, _ := json.Marshal(ch)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		tp, _ := m["type"].(string)
		chunks = append(chunks, tp)
		if tp == "data-tool-meta" {
			sawToolMeta = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunStream failed: %v", err)
	}
	joined := strings.Join(chunks, ",")
	if !strings.Contains(joined, "reasoning-start,reasoning-delta,reasoning-delta,reasoning-end") {
		t.Fatalf("expected reasoning chunks before tool/text, got: %s", joined)
	}
	if !sawToolMeta {
		t.Fatal("expected data-tool-meta chunk when EmitToolMeta=true")
	}
	if len(res.Produced) != 3 || res.Produced[0].Reasoning != "Let me check." || res.Produced[1].ToolArgs != `{"host":"db"}` {
		t.Fatalf("unexpected Produced records: %+v", res.Produced)
	}
}

func TestEngineMultimodalVisionAndTextOnlyFallback(t *testing.T) {
	idx0 := 0
	makeTurns := func() [][]*schema.Message {
		return [][]*schema.Message{
			{
				{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							Index:    &idx0,
							ID:       "call_img",
							Type:     "function",
							Function: schema.FunctionCall{Name: "read_image", Arguments: `{"path":"arch.png"}`},
						},
					},
				},
			},
			{{Role: schema.Assistant, Content: "I see the diagram."}},
		}
	}

	userMsgWithFile := []datastream.UIMessage{
		{
			ID:   "u1",
			Role: "user",
			Parts: []datastream.UIMessagePart{
				{Type: "text", Text: "inspect"},
				{Type: "file", MediaType: "image/png", Filename: "shot.png", URL: "data:image/png;base64,BBBB"},
			},
		},
	}

	// 1. Vision enabled: sends UserInputMultiContent to model AND _images in SSE tool-output-available.
	visionMock := &mockChatModel{turns: makeTurns()}
	engVision := NewWithVisionModel(visionMock, true)
	var sseHasImages bool
	resVision, err := engVision.RunStream(context.Background(), RunRequest{
		AgentName: "v",
		Messages:  userMsgWithFile,
		Tools:     []ToolSpec{&stubMultiTool{name: "read_image"}},
		Guardrails: GuardrailOptions{
			MaxSteps: 3,
		},
	}, func(ch datastream.Chunk) error {
		if outCh, ok := ch.(datastream.ToolOutputAvailableChunk); ok {
			b, _ := json.Marshal(outCh.Output)
			if strings.Contains(string(b), `"_images"`) {
				sseHasImages = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("vision RunStream failed: %v", err)
	}
	if !sseHasImages {
		t.Fatal("expected _images in SSE tool-output-available")
	}
	if len(visionMock.seenMessages[0][0].UserInputMultiContent) != 2 {
		t.Fatalf("expected multimodal user input parts when SupportsVision=true, got %+v", visionMock.seenMessages[0][0])
	}
	// Tool result message in second turn must carry multimodal parts (text + image).
	toolTurnMsg := visionMock.seenMessages[1][len(visionMock.seenMessages[1])-1]
	if len(toolTurnMsg.UserInputMultiContent) != 2 {
		t.Fatalf("expected multimodal tool result sent to vision model, got %+v", toolTurnMsg)
	}
	// Stored Produced message must NOT retain base64 blob.
	if strings.Contains(resVision.Produced[0].Content, "AAAA") {
		t.Fatalf("stored tool message should not contain raw base64 image data: %s", resVision.Produced[0].Content)
	}

	// 2. Vision disabled: NEVER sends UserInputMultiContent image to text-only model, still sends _images to UI!
	textMock := &mockChatModel{turns: makeTurns()}
	engText := NewWithVisionModel(textMock, false)
	sseHasImages = false
	_, err = engText.RunStream(context.Background(), RunRequest{
		AgentName: "t",
		Messages:  userMsgWithFile,
		Tools:     []ToolSpec{&stubMultiTool{name: "read_image"}},
		Guardrails: GuardrailOptions{
			MaxSteps: 3,
		},
	}, func(ch datastream.Chunk) error {
		if outCh, ok := ch.(datastream.ToolOutputAvailableChunk); ok {
			b, _ := json.Marshal(outCh.Output)
			if strings.Contains(string(b), `"_images"`) {
				sseHasImages = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("text-only RunStream failed: %v", err)
	}
	if !sseHasImages {
		t.Fatal("expected UI to still receive _images even when SupportsVision=false")
	}
	if len(textMock.seenMessages[0][0].UserInputMultiContent) != 0 {
		t.Fatal("must NOT send UserInputMultiContent when SupportsVision=false")
	}
	toolMsgTextOnly := textMock.seenMessages[1][len(textMock.seenMessages[1])-1]
	if len(toolMsgTextOnly.UserInputMultiContent) != 0 || !strings.Contains(toolMsgTextOnly.Content, `"width":10`) {
		t.Fatalf("expected text metadata only for text-only model, got %+v", toolMsgTextOnly)
	}

	// 3. Relative workspace upload URLs must not be sent as image_url parts (data:/http(s): only),
	// and when SupportsVision=false, redundant "[已附带图片...]" notes are skipped for ./api/uploads/ parts.
	if imgPart := buildInputImagePart("image/png", "./api/uploads/.agentkit/uploads/a/s/pic.png"); imgPart != nil {
		t.Fatalf("expected nil Image part for relative upload URL, got %+v", imgPart)
	}
	uploadMsg := []datastream.UIMessage{
		{
			ID:   "u-up",
			Role: "user",
			Parts: []datastream.UIMessagePart{
				{Type: "text", Text: "check upload"},
				{Type: "file", MediaType: "image/png", Filename: "pic.png", URL: "./api/uploads/.agentkit/uploads/a/s/pic.png"},
			},
		},
	}
	noVisionSchema := toSchemaMessages(uploadMsg, false)
	if strings.Contains(noVisionSchema[0].Content, "当前模型未开启 SupportsVision") {
		t.Fatalf("expected workspace upload URL to omit redundant vision disabled note, got %q", noVisionSchema[0].Content)
	}
	visionSchema := toSchemaMessages(uploadMsg, true)
	if len(visionSchema[0].UserInputMultiContent) != 1 || visionSchema[0].UserInputMultiContent[0].Type != schema.ChatMessagePartTypeText {
		t.Fatalf("expected relative URL to be skipped from UserInputMultiContent, got %+v", visionSchema[0].UserInputMultiContent)
	}
}
