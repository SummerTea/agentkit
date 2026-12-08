package exec_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	exectools "github.com/SummerTea/agentkit/tools/exec"
)

func TestReadOnlyCmdToolAllowlistAndExecution(t *testing.T) {
	tool := exectools.ReadOnlyCmdTool(t.TempDir(), "pwd", "git", "go", "cat")

	// Disallowed command must be rejected.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"rm","args":["-rf","/"]}`)); err == nil {
		t.Fatal("expected disallowed command to fail")
	}
	// Mutating git subcommand must be rejected in read-only mode.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"git","args":["reset","--hard"]}`)); err == nil {
		t.Fatal("expected mutating git subcommand to be blocked")
	}
	// go run and cat /etc/passwd must be rejected in read-only mode.
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"go","args":["run","." ]}`)); err == nil {
		t.Fatal("expected go run to be blocked in read-only mode")
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"cat","args":["/etc/passwd"]}`)); err == nil {
		t.Fatal("expected cat /etc/passwd to be blocked in read-only mode")
	}
	// Allowed command succeeds.
	out, err := tool.Execute(context.Background(), json.RawMessage(`{"command":"pwd"}`))
	if err != nil {
		t.Fatalf("pwd failed: %v", err)
	}
	if !strings.Contains(out, `"exit_code":0`) {
		t.Fatalf("unexpected pwd output: %s", out)
	}

	// RunShellTool checks dangerous patterns and executes safe scripts.
	sh := exectools.RunShellTool(exectools.ShellOptions{WorkDir: t.TempDir()})
	if !sh.RequireConfirm() || sh.ReadOnly() {
		t.Fatal("expected RunShellTool to default to ReadOnly=false RequireConfirm=true")
	}
	if _, err := sh.Execute(context.Background(), json.RawMessage(`{"script":"rm -rf /"}`)); err == nil {
		t.Fatal("expected rm -rf / to be blocked")
	}
	shOut, err := sh.Execute(context.Background(), json.RawMessage(`{"script":"echo shell-ok"}`))
	if err != nil || !strings.Contains(shOut, "shell-ok") {
		t.Fatalf("RunShellTool failed: err=%v out=%s", err, shOut)
	}
}
