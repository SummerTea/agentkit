package engine

import (
	"context"
	"runtime"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/eino/schema"
)

func TestStep0EnvironmentCompatibility(t *testing.T) {
	t.Logf("Go runtime version: %s", runtime.Version())

	// 1. Verify Sonic map serialization/deserialization on Go 1.26+/1.27 Swiss Table runtime.
	payload := map[string]any{
		"runtime": runtime.Version(),
		"nested": map[string]string{
			"engine": "eino",
			"codec":  "sonic",
		},
		"count": 42,
	}
	raw, err := sonic.Marshal(payload)
	if err != nil {
		t.Fatalf("sonic.Marshal(map) failed: %v", err)
	}
	var decoded map[string]any
	if err := sonic.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("sonic.Unmarshal(map) failed: %v", err)
	}
	if decoded["runtime"] != runtime.Version() {
		t.Fatalf("unexpected decoded runtime: got %v, want %s", decoded["runtime"], runtime.Version())
	}

	// 2. Verify Eino schema.Message round-trip with Sonic.
	msg := UserMessage("ping")
	msgBytes, err := sonic.Marshal(msg)
	if err != nil {
		t.Fatalf("sonic.Marshal(schema.Message) failed: %v", err)
	}
	var decodedMsg schema.Message
	if err := sonic.Unmarshal(msgBytes, &decodedMsg); err != nil {
		t.Fatalf("sonic.Unmarshal(schema.Message) failed: %v", err)
	}
	if decodedMsg.Content != "ping" {
		t.Fatalf("unexpected message content: got %q, want %q", decodedMsg.Content, "ping")
	}

	// 3. Verify OpenAI ChatModel + Eino ADK ChatModelAgent + Runner construction (no network call).
	ctx := context.Background()
	model, err := NewOpenAIChatModel(ctx, LLMOptions{
		BaseURL: "http://127.0.0.1:1/v1",
		APIKey:  "test-key",
		Model:   "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAIChatModel failed: %v", err)
	}
	runner, err := NewChatAgent(ctx, "smoke-agent", "Step 0 compatibility check", "You are a test agent.", model, nil, 8, nil)
	if err != nil {
		t.Fatalf("NewChatAgent failed: %v", err)
	}
	if runner == nil {
		t.Fatal("expected non-nil adk.Runner")
	}
}
