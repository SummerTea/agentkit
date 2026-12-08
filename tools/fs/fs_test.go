package fs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SummerTea/agentkit"
	fstools "github.com/SummerTea/agentkit/tools/fs"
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
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var imgBuf bytes.Buffer
	_ = png.Encode(&imgBuf, img)
	if err := os.WriteFile(filepath.Join(dir, "logo.png"), imgBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	tools := fstools.ReadOnlyTools(dir)
	if len(tools) != 7 {
		t.Fatalf("expected 7 read-only fs tools, got %d", len(tools))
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

	// ReadImageTool implements MultimodalTool.
	mt, ok := fstools.ReadImageTool(dir).(agentkit.MultimodalTool)
	if !ok {
		t.Fatal("expected ReadImageTool to implement agentkit.MultimodalTool")
	}
	imgOut, err := mt.ExecuteMultimodal(context.Background(), json.RawMessage(`{"path":"logo.png"}`))
	if err != nil || len(imgOut.Images) != 1 || imgOut.Images[0].MimeType != "image/png" {
		t.Fatalf("ReadImageTool failed: err=%v out=%+v", err, imgOut)
	}

	// Find & Grep & Stat & Tail.
	findOut, err := fstools.FindFilesTool(dir).Execute(context.Background(), json.RawMessage(`{"pattern":"*.go"}`))
	if err != nil || !strings.Contains(findOut, "sub/app.go") {
		t.Fatalf("find_files failed: err=%v out=%s", err, findOut)
	}
	grepOut, err := fstools.GrepSearchTool(dir).Execute(context.Background(), json.RawMessage(`{"query":"needle"}`))
	if err != nil || !strings.Contains(grepOut, "sub/app.go") {
		t.Fatalf("grep_search failed: err=%v out=%s", err, grepOut)
	}
	statOut, err := fstools.StatFileTool(dir).Execute(context.Background(), json.RawMessage(`{"path":"hello.txt"}`))
	if err != nil || !strings.Contains(statOut, `"line_count":3`) {
		t.Fatalf("stat_file failed: err=%v out=%s", err, statOut)
	}
	tailOut, err := fstools.TailFileTool(dir).Execute(context.Background(), json.RawMessage(`{"path":"hello.txt","lines":1}`))
	if err != nil || !strings.Contains(tailOut, "line3") {
		t.Fatalf("tail_file failed: err=%v out=%s", err, tailOut)
	}

	// Write tools must be marked RequireConfirm=true and ReadOnly=false.
	writeTools := fstools.WriteTools(dir)
	if len(writeTools) != 4 {
		t.Fatalf("expected 4 write tools, got %d", len(writeTools))
	}
	for _, wt := range writeTools {
		if wt.ReadOnly() || !wt.RequireConfirm() {
			t.Fatalf("write tool %q must be ReadOnly=false RequireConfirm=true", wt.Name())
		}
	}
}
