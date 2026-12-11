package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLimitedBufferCapsMemory(t *testing.T) {
	b := newLimitedBuffer(64)
	chunk := bytes.Repeat([]byte("a"), 1024)
	for i := 0; i < 2048; i++ {
		n, err := b.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("Write returned (%d, %v), want (%d, nil)", n, err, len(chunk))
		}
	}
	if len(b.buf) != 64 {
		t.Fatalf("internal buffer grew to %d bytes, want 64", len(b.buf))
	}
	out, truncated := b.Result()
	if !truncated || len(out) != 64 {
		t.Fatalf("Result() = (len=%d, truncated=%v), want (64, true)", len(out), truncated)
	}
}

func TestValidateReadOnlyCmdArgsRejectsSymlinkEscape(t *testing.T) {
	workDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("topsecret"), 0o600); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(workDir, "ok.txt")
	if err := os.WriteFile(inside, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(workDir, "escape.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	if err := validateReadOnlyCmdArgsInDir("cat", workDir, []string{"ok.txt"}); err != nil {
		t.Fatalf("expected in-workspace file to be allowed, got %v", err)
	}
	for _, args := range [][]string{{"escape.txt"}, {"--", "escape.txt"}} {
		if err := validateReadOnlyCmdArgsInDir("cat", workDir, args); err == nil {
			t.Fatalf("expected symlink escape %v to be rejected", args)
		}
	}
}

func TestFSToolsCrossActorUploadIsolation(t *testing.T) {
	root := t.TempDir()
	aliceDir := filepath.Join(root, ".agentkit", "uploads", actorDirSegment("alice"), "s1")
	bobDir := filepath.Join(root, ".agentkit", "uploads", actorDirSegment("bob"), "s1")
	if err := os.MkdirAll(aliceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(aliceDir, "mine.log"), []byte("alice-log"), 0o600); err != nil {
		t.Fatal(err)
	}
	bobFile := filepath.Join(bobDir, "secret.log")
	if err := os.WriteFile(bobFile, []byte("bob-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(bobFile, filepath.Join(root, "peek.log"))

	opts := FSOptions{RootDir: root}
	aliceCtx := WithRunContext(context.Background(), RunActor{ID: "alice"}, "s1", nil)

	listOut, err := ListDirTool(opts).Execute(aliceCtx, json.RawMessage(`{"path":".","include_hidden":true,"depth":3}`))
	if err != nil {
		t.Fatalf("list_dir root failed: %v", err)
	}
	if strings.Contains(listOut, ".agentkit") || strings.Contains(listOut, "secret.log") {
		t.Fatalf("expected .agentkit to be hidden from list_dir, got %s", listOut)
	}

	if _, err := ListDirTool(opts).Execute(aliceCtx, json.RawMessage(`{"path":".agentkit/uploads"}`)); err == nil {
		t.Fatal("expected list_dir on shared uploads root to be denied")
	}

	bobRel := ".agentkit/uploads/" + actorDirSegment("bob") + "/s1/secret.log"
	if _, err := ReadFileTool(opts).Execute(aliceCtx, json.RawMessage(`{"path":"`+bobRel+`"}`)); err == nil {
		t.Fatal("expected cross-actor read_file to be denied")
	}
	if _, err := ReadFileTool(opts).Execute(aliceCtx, json.RawMessage(`{"path":"peek.log"}`)); err == nil {
		t.Fatal("expected symlink to another actor's upload to be denied")
	}

	aliceRel := ".agentkit/uploads/" + actorDirSegment("alice") + "/s1/mine.log"
	got, err := ReadFileTool(opts).Execute(aliceCtx, json.RawMessage(`{"path":"`+aliceRel+`"}`))
	if err != nil || !strings.Contains(got, "alice-log") {
		t.Fatalf("expected actor to read own upload, err=%v out=%s", err, got)
	}

	// Non-existent destination inside a workspace symlink pointing to another actor's upload dir must also be blocked.
	if err := os.Symlink(bobDir, filepath.Join(root, "bob-dir-link")); err != nil {
		t.Fatal(err)
	}
	writeOpts := FSOptions{RootDir: root, AllowWrite: true}
	if _, err := WriteFileTool(writeOpts).Execute(aliceCtx, json.RawMessage(`{"path":"bob-dir-link/nested/new.log","content":"pwn"}`)); err == nil {
		t.Fatal("expected write_file through symlinked dir to another actor's upload to be denied")
	}
	if err := os.WriteFile(filepath.Join(root, "alice-src.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MoveFileTool(writeOpts).Execute(aliceCtx, json.RawMessage(`{"from":"alice-src.txt","to":"bob-dir-link/moved.log"}`)); err == nil {
		t.Fatal("expected move_file through symlinked dir to another actor's upload to be denied")
	}
}

func TestReadFileStopsPastEndLine(t *testing.T) {
	root := t.TempDir()
	lines := make([]string, 10)
	for i := range lines {
		lines[i] = "line"
	}
	if err := os.WriteFile(filepath.Join(root, "sample.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := ReadFileTool(FSOptions{RootDir: root}).Execute(context.Background(), json.RawMessage(`{"path":"sample.txt","start_line":1,"end_line":2}`))
	if err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	var resp struct {
		TotalLines int  `json:"total_lines"`
		HasMore    bool `json:"has_more"`
		Truncated  bool `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TotalLines != 2 || !resp.HasMore || resp.Truncated {
		t.Fatalf("unexpected read_file metadata: %+v", resp)
	}
}

func TestEditFileSizeCapAndPreservesPerm(t *testing.T) {
	root := t.TempDir()
	secretPath := filepath.Join(root, "secret.conf")
	if err := os.WriteFile(secretPath, []byte("mode=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := FSOptions{RootDir: root, AllowWrite: true}
	if _, err := EditFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"secret.conf","target":"old","replacement":"new"}`)); err != nil {
		t.Fatalf("edit_file failed: %v", err)
	}
	info, err := os.Stat(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected mode 0600 preserved, got %o", info.Mode().Perm())
	}

	bigPath := filepath.Join(root, "big.txt")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(defaultMaxEditFileSz + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := EditFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"big.txt","target":"a","replacement":"b"}`)); err == nil {
		t.Fatal("expected edit_file to reject oversized file")
	}
}

func TestFSToolsRespectCanceledContext(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	opts := FSOptions{RootDir: root}

	cases := []struct {
		name string
		tool ToolSpec
		args string
	}{
		{"read_file", ReadFileTool(opts), `{"path":"a.txt"}`},
		{"list_dir", ListDirTool(opts), `{"path":"."}`},
		{"find_files", FindFilesTool(opts), `{"pattern":"*.txt"}`},
		{"grep_search", GrepSearchTool(opts), `{"query":"hello"}`},
	}
	for _, tc := range cases {
		if _, err := tc.tool.Execute(ctx, json.RawMessage(tc.args)); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: expected context.Canceled, got %v", tc.name, err)
		}
	}
}

func TestHTTPRedirectStripsDefaultHeadersCrossHost(t *testing.T) {
	var targetAuth string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("ok"))
	}))
	defer targetSrv.Close()

	var originAuth string
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originAuth = r.Header.Get("Authorization")
		http.Redirect(w, r, targetSrv.URL+"/dest", http.StatusFound)
	}))
	defer originSrv.Close()

	opts := HTTPOptions{
		AllowedHosts:    []string{"127.0.0.1"},
		AllowPrivateIPs: true,
		DefaultHeaders:  map[string]string{"Authorization": "Bearer secret-token"},
	}
	opts.applyDefaults()
	if _, err := executeAllowlistedHTTP(context.Background(), opts, http.MethodGet, originSrv.URL+"/start", nil, ""); err != nil {
		t.Fatalf("executeAllowlistedHTTP failed: %v", err)
	}
	if originAuth != "Bearer secret-token" {
		t.Fatalf("expected origin to receive default Authorization header, got %q", originAuth)
	}
	if targetAuth != "" {
		t.Fatalf("expected cross-host redirect to strip Authorization header, got %q", targetAuth)
	}
}
