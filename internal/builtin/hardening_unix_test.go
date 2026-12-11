//go:build unix

package builtin

import (
	"context"
	"encoding/json"
	"path/filepath"
	"syscall"
	"testing"
)

func TestFSToolsDoNotBlockOnFIFO(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	opts := FSOptions{RootDir: root, AllowWrite: true}
	ctx := context.Background()

	if _, err := ReadFileTool(opts).Execute(ctx, json.RawMessage(`{"path":"pipe.fifo"}`)); err == nil {
		t.Fatal("expected read_file to reject FIFO")
	}
	if _, err := TailFileTool(opts).Execute(ctx, json.RawMessage(`{"path":"pipe.fifo"}`)); err == nil {
		t.Fatal("expected tail_file to reject FIFO")
	}
	if _, err := EditFileTool(opts).Execute(ctx, json.RawMessage(`{"path":"pipe.fifo","target":"a","replacement":"b"}`)); err == nil {
		t.Fatal("expected edit_file to reject FIFO")
	}
	if _, err := ReadImageTool(opts).(MultimodalToolSpec).ExecuteMultimodal(ctx, json.RawMessage(`{"path":"pipe.fifo"}`)); err == nil {
		t.Fatal("expected read_image to reject FIFO")
	}
	if _, err := StatFileTool(opts).Execute(ctx, json.RawMessage(`{"path":"pipe.fifo"}`)); err != nil {
		t.Fatalf("expected stat_file to succeed without opening FIFO, got %v", err)
	}
}
