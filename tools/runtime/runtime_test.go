package runtime_test

import (
	"context"
	"encoding/json"
	"testing"

	runtimetools "github.com/SummerTea/agentkit/tools/runtime"
)

func TestRuntimeTools(t *testing.T) {
	tools := runtimetools.All()
	if len(tools) != 5 {
		t.Fatalf("expected 5 runtime tools, got %d", len(tools))
	}

	for _, tool := range tools {
		if !tool.ReadOnly() {
			t.Errorf("tool %q must be ReadOnly", tool.Name())
		}
		if tool.RequireConfirm() {
			t.Errorf("tool %q should not RequireConfirm", tool.Name())
		}
		out, err := tool.Execute(context.Background(), json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("tool %q Execute failed: %v", tool.Name(), err)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(out), &parsed); err != nil {
			t.Fatalf("tool %q returned invalid JSON %q: %v", tool.Name(), out, err)
		}
		if len(parsed) == 0 {
			t.Errorf("tool %q returned empty JSON object", tool.Name())
		}
	}
}
