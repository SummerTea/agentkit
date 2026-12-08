package exec_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	exectools "agentkit/tools/exec"
)

func TestReadOnlyCmdToolAllowlistAndExecution(t *testing.T) {
	tool := exectools.ReadOnlyCmdTool(t.TempDir(), "pwd", "git")

	// Disallowed command must be rejected.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"rm","args":["-rf","/"]}`)); err == nil {
		t.Fatal("expected disallowed command to fail")
	}
	// Mutating git subcommand must be rejected in read-only mode.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"git","args":["reset","--hard"]}`)); err == nil {
		t.Fatal("expected mutating git subcommand to be blocked")
	}
	// Allowed command succeeds.
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"pwd"}`))
	if err != nil {
		t.Fatalf("pwd failed: %v", err)
	}
	if !strings.Contains(out, `"exit_code":0`) {
		t.Fatalf("unexpected pwd output: %s", out)
	}
}
