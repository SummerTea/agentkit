package fs_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fstools "agentkit/tools/fs"
)

func TestReadOnlyFSToolsAndTraversalBlock(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("line1\nhello agentkit\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "app.go"), []byte("package sub\n// needle here\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tools := fstools.ReadOnlyTools(dir)
	if len(tools) != 4 {
		t.Fatalf("expected 4 read-only fs tools, got %d", len(tools))
	}
	for _, tl := range tools {
		if !tl.ReadOnly() || tl.RequireConfirm() {
			t.Fatalf("tool %q must be ReadOnly=true RequireConfirm=false", tl.Name())
		}
	}

	// Path traversal must fail.
	readTool := fstools.ReadFileTool(dir)
	if _, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":"../../etc/passwd"}`)); err == nil {
		t.Fatal("expected traversal error")
	}
	if _, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":"/etc/passwd"}`)); err == nil {
		t.Fatal("expected absolute path error")
	}

	// Valid read with line range.
	out, err := readTool.Execute(context.Background(), json.RawMessage(`{"path":"hello.txt","start_line":2,"end_line":2}`))
	if err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	if !strings.Contains(out, "2: hello agentkit") {
		t.Fatalf("unexpected read_file output: %s", out)
	}

	// Find & Grep.
	findOut, err := fstools.FindFilesTool(dir).Execute(context.Background(), json.RawMessage(`{"pattern":"*.go"}`))
	if err != nil || !strings.Contains(findOut, "sub/app.go") {
		t.Fatalf("find_files failed: err=%v out=%s", err, findOut)
	}
	grepOut, err := fstools.GrepSearchTool(dir).Execute(context.Background(), json.RawMessage(`{"query":"needle"}`))
	if err != nil || !strings.Contains(grepOut, "sub/app.go") {
		t.Fatalf("grep_search failed: err=%v out=%s", err, grepOut)
	}

	// Write tools must be marked RequireConfirm=true and ReadOnly=false.
	for _, wt := range fstools.WriteTools(dir) {
		if wt.ReadOnly() || !wt.RequireConfirm() {
			t.Fatalf("write tool %q must be ReadOnly=false RequireConfirm=true", wt.Name())
		}
	}
}
