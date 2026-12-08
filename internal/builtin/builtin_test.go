package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeTinyPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 29, G: 78, B: 216, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestSymlinkEscapeBlocked(t *testing.T) {
	outside := t.TempDir()
	secretFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("TOP_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.Symlink(secretFile, filepath.Join(root, "link_secret.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "nonexistent.txt"), filepath.Join(root, "dangling_out.txt")); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{
		"link_secret.txt",
		"link_dir/secret.txt",
		"link_dir/new_file.txt",
		"dangling_out.txt",
		"../secret.txt",
		"/etc/passwd",
	} {
		if _, _, err := ResolveSafePath(root, bad); err == nil {
			t.Fatalf("expected ResolveSafePath(%q) to reject symlink/escape", bad)
		}
	}

	// Internal symlink pointing inside root must work.
	if err := os.WriteFile(filepath.Join(root, "real.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real.txt"), filepath.Join(root, "ok_link.txt")); err != nil {
		t.Fatal(err)
	}
	if _, rel, err := ResolveSafePath(root, "ok_link.txt"); err != nil || rel != "ok_link.txt" {
		t.Fatalf("expected internal symlink to succeed, got rel=%q err=%v", rel, err)
	}
}

func TestFSReadImageAndBinaryDetection(t *testing.T) {
	dir := t.TempDir()
	pngBytes := makeTinyPNG(t, 12, 8)
	if err := os.WriteFile(filepath.Join(dir, "arch.png"), pngBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0x00, 0x01, 0x02, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}

	opts := FSOptions{RootDir: dir}
	// read_file on PNG should suggest read_image.
	_, err := ReadFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"arch.png"}`))
	if err == nil || !strings.Contains(err.Error(), "read_image") {
		t.Fatalf("expected read_file on PNG to hint read_image, got %v", err)
	}
	// read_file on binary dat should fail cleanly.
	if _, err := ReadFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"bin.dat"}`)); err == nil {
		t.Fatal("expected read_file on binary file to fail")
	}

	// read_image returns metadata + base64 image.
	imgTool := ReadImageTool(opts).(MultimodalToolSpec)
	out, err := imgTool.ExecuteMultimodal(context.Background(), json.RawMessage(`{"path":"arch.png"}`))
	if err != nil {
		t.Fatalf("read_image failed: %v", err)
	}
	if !strings.Contains(out.Text, `"width":12`) || !strings.Contains(out.Text, `"height":8`) || !strings.Contains(out.Text, `"mime_type":"image/png"`) {
		t.Fatalf("unexpected image metadata: %s", out.Text)
	}
	if len(out.Images) != 1 || out.Images[0].Width != 12 || out.Images[0].Height != 8 {
		t.Fatalf("unexpected ToolImages: %+v", out.Images)
	}
	decoded, err := base64.StdEncoding.DecodeString(out.Images[0].Base64)
	if err != nil || !bytes.Equal(decoded, pngBytes) {
		t.Fatalf("base64 round-trip mismatch: err=%v", err)
	}
}

func TestFSFindGrepStatTailAndWriteTools(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "internal", "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "internal", "sub", "handler.go"), []byte("package sub\nfunc ServeHTTP() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "internal", "sub", "blob.bin"), []byte("ServeHTTP\x00binary"), 0o644); err != nil {
		t.Fatal(err)
	}

	var logLines []string
	for i := 1; i <= 250; i++ {
		logLines = append(logLines, "2026-12-08 INFO line-"+string(rune('A'+(i%26))))
	}
	if err := os.WriteFile(filepath.Join(dir, "app.log"), []byte(strings.Join(logLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := FSOptions{RootDir: dir, AllowWrite: true}

	// Double-star glob find_files.
	findOut, err := FindFilesTool(opts).Execute(context.Background(), json.RawMessage(`{"pattern":"internal/**/*.go"}`))
	if err != nil || !strings.Contains(findOut, "internal/sub/handler.go") {
		t.Fatalf("find_files ** glob failed: err=%v out=%s", err, findOut)
	}

	// grep_search with regex + file_pattern skips binary.
	grepOut, err := GrepSearchTool(opts).Execute(context.Background(), json.RawMessage(`{"query":"func\\s+Serve[A-Z]+","regex":true,"file_pattern":"*.go"}`))
	if err != nil || !strings.Contains(grepOut, "handler.go") || strings.Contains(grepOut, "blob.bin") {
		t.Fatalf("grep_search failed: err=%v out=%s", err, grepOut)
	}

	// stat_file on existing & non-existing path.
	statOut, err := StatFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"internal/sub/handler.go"}`))
	if err != nil || !strings.Contains(statOut, `"exists":true`) || !strings.Contains(statOut, `"line_count":2`) {
		t.Fatalf("stat_file failed: err=%v out=%s", err, statOut)
	}
	statMissing, err := StatFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"missing.txt"}`))
	if err != nil || !strings.Contains(statMissing, `"exists":false`) {
		t.Fatalf("stat_file missing failed: err=%v out=%s", err, statMissing)
	}

	// tail_file last 5 lines.
	tailOut, err := TailFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"app.log","lines":5}`))
	if err != nil || !strings.Contains(tailOut, `"lines":5`) {
		t.Fatalf("tail_file failed: err=%v out=%s", err, tailOut)
	}

	// list_dir depth 2.
	listOut, err := ListDirTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"internal","depth":2}`))
	if err != nil || !strings.Contains(listOut, "internal/sub/handler.go") {
		t.Fatalf("list_dir depth=2 failed: err=%v out=%s", err, listOut)
	}

	// write -> edit -> move -> delete lifecycle.
	if _, err := WriteFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"tmp/a.txt","content":"hello world\nsecond line"}`)); err != nil {
		t.Fatalf("write_file: %v", err)
	}
	editOut, err := EditFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"tmp/a.txt","target":"hello world","replacement":"hello agentkit"}`))
	if err != nil || !strings.Contains(editOut, "diff_preview") {
		t.Fatalf("edit_file: err=%v out=%s", err, editOut)
	}
	if _, err := MoveFileTool(opts).Execute(context.Background(), json.RawMessage(`{"from":"tmp/a.txt","to":"tmp/b.txt"}`)); err != nil {
		t.Fatalf("move_file: %v", err)
	}
	if _, err := DeleteFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"tmp/b.txt"}`)); err != nil {
		t.Fatalf("delete_file: %v", err)
	}
	if _, err := DeleteFileTool(opts).Execute(context.Background(), json.RawMessage(`{"path":"tmp"}`)); err == nil {
		t.Fatal("expected delete_file on directory to fail")
	}
}

func TestExecReadOnlyGuardsAndShellSafety(t *testing.T) {
	dir := t.TempDir()
	cmdTool := RunCmdTool(ExecOptions{WorkDir: dir, ReadOnly: true})

	// go run must be blocked in read-only mode.
	if _, err := cmdTool.Execute(context.Background(), json.RawMessage(`{"command":"go","args":["run","." ]}`)); err == nil {
		t.Fatal("expected go run to be blocked in read-only mode")
	}
	// go version is allowed.
	out, err := cmdTool.Execute(context.Background(), json.RawMessage(`{"command":"go","args":["version"]}`))
	if err != nil || !strings.Contains(out, `"exit_code":0`) {
		t.Fatalf("expected go version to succeed: err=%v out=%s", err, out)
	}
	// cat /etc/passwd and ls .. must be blocked in read-only mode.
	if _, err := cmdTool.Execute(context.Background(), json.RawMessage(`{"command":"cat","args":["/etc/passwd"]}`)); err == nil {
		t.Fatal("expected cat /etc/passwd to be blocked in read-only mode")
	}
	if _, err := cmdTool.Execute(context.Background(), json.RawMessage(`{"command":"ls","args":["../"]}`)); err == nil {
		t.Fatal("expected ls ../ to be blocked in read-only mode")
	}

	// Env scrubbing strips API_KEY/SECRET/TOKEN/PASSWORD.
	t.Setenv("AGENTKIT_FAKE_API_KEY", "secret-val-123")
	for _, kv := range ScrubbedEnv() {
		if strings.HasPrefix(kv, "AGENTKIT_FAKE_API_KEY=") {
			t.Fatal("expected AGENTKIT_FAKE_API_KEY to be stripped by ScrubbedEnv")
		}
	}

	// run_shell blocks dangerous patterns and kills timed-out subprocesses.
	shellTool := RunShellTool(ExecOptions{
		WorkDir:     dir,
		Timeout:     150 * time.Millisecond,
		EnableShell: true,
	})
	if !shellTool.RequireConfirm() || shellTool.ReadOnly() {
		t.Fatal("run_shell must default to ReadOnly=false RequireConfirm=true")
	}
	if _, err := shellTool.Execute(context.Background(), json.RawMessage(`{"script":"rm -rf /"}`)); err == nil {
		t.Fatal("expected dangerous shell pattern to be blocked")
	}
	if _, err := shellTool.Execute(context.Background(), json.RawMessage(`{"script":"sleep 2"}`)); err == nil {
		t.Fatal("expected slow shell command to time out")
	}
	shOut, err := shellTool.Execute(context.Background(), json.RawMessage(`{"script":"echo hello | tr a-z A-Z"}`))
	if err != nil || !strings.Contains(shOut, "HELLO") {
		t.Fatalf("expected shell pipeline to work: err=%v out=%s", err, shOut)
	}
}

func TestRuntimeAndSystemInfoTools(t *testing.T) {
	tools := RuntimeTools(".")
	if len(tools) != 5 {
		t.Fatalf("expected 5 runtime tools, got %d", len(tools))
	}
	for _, tl := range tools {
		out, err := tl.Execute(context.Background(), json.RawMessage(`{}`))
		if err != nil || out == "" {
			t.Fatalf("runtime tool %s failed: err=%v out=%q", tl.Name(), err, out)
		}
	}

	gt := RuntimeGoroutinesTool()
	out, err := gt.Execute(context.Background(), json.RawMessage(`{"limit":3,"filter":"testing"}`))
	if err != nil {
		t.Fatalf("runtime_goroutines filtered execute: %v", err)
	}
	var parsed struct {
		TotalGoroutines int `json:"total_goroutines"`
		ReturnedGroups  int `json:"returned_groups"`
		Groups          []struct {
			Count int    `json:"count"`
			Stack string `json:"stack"`
		} `json:"groups"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.TotalGoroutines < 1 || parsed.ReturnedGroups > 3 {
		t.Fatalf("unexpected runtime_goroutines output: %s err=%v", out, err)
	}
}

func TestBuiltinHTTPTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"service":"gatex","hdr":"` + r.Header.Get("X-Default") + `"}`))
		case "/mutate":
			_, _ = w.Write([]byte("mutated:" + r.Method))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("a", 500)))
		case "/redirect-evil":
			http.Redirect(w, r, "http://evil.example.com/steal", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)

	// 1. Fail-closed when AllowedHosts is empty.
	emptyTool := HTTPGetTool(HTTPOptions{})
	if _, err := emptyTool.Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/ok"}`)); err == nil {
		t.Fatal("expected empty AllowedHosts to fail-closed")
	}

	// 2. Private IP SSRF blocked when AllowPrivateIPs=false (default).
	ssrfBlocked := HTTPGetTool(HTTPOptions{
		AllowedHosts: []string{u.Host},
	})
	if _, err := ssrfBlocked.Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/ok"}`)); err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected SSRF block on loopback when AllowPrivateIPs=false, got err=%v", err)
	}

	// 3. Cloud metadata endpoint always blocked even with AllowPrivateIPs=true.
	metaBlocked := HTTPGetTool(HTTPOptions{
		AllowedHosts:    []string{"169.254.169.254"},
		AllowPrivateIPs: true,
	})
	if _, err := metaBlocked.Execute(context.Background(), json.RawMessage(`{"url":"http://169.254.169.254/latest/meta-data/"}`)); err == nil {
		t.Fatal("expected metadata IP blocked even when AllowPrivateIPs=true")
	}

	// 4. AllowPrivateIPs=true allows allowlisted GET + POST mutation, enforces redirect allowlist, and truncates large bodies.
	tools := HTTPTools(HTTPOptions{
		AllowedHosts:     []string{u.Host},
		AllowPrivateIPs:  true,
		AllowMethods:     []string{"POST"},
		MaxResponseBytes: 120,
		DefaultHeaders:   map[string]string{"X-Default": "demo"},
	})
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools (http_get + http_request), got %d", len(tools))
	}
	getTool, mutTool := tools[0], tools[1]
	if !getTool.ReadOnly() || getTool.RequireConfirm() {
		t.Fatal("http_get must be ReadOnly=true RequireConfirm=false")
	}
	if mutTool.ReadOnly() || !mutTool.RequireConfirm() {
		t.Fatal("http_request must be ReadOnly=false RequireConfirm=true by default")
	}

	resOK, err := getTool.Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/ok"}`))
	if err != nil || !strings.Contains(resOK, "gatex") || !strings.Contains(resOK, "demo") {
		t.Fatalf("http_get /ok failed: err=%v out=%s", err, resOK)
	}

	if _, err := getTool.Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/redirect-evil"}`)); err == nil {
		t.Fatal("expected redirect to non-allowlisted host to fail")
	}

	resBig, err := getTool.Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/big"}`))
	if err != nil || !strings.Contains(resBig, `"truncated":true`) {
		t.Fatalf("expected truncated=true on /big, err=%v out=%s", err, resBig)
	}

	resMut, err := mutTool.Execute(context.Background(), json.RawMessage(`{"url":"`+srv.URL+`/mutate","method":"POST"}`))
	if err != nil || !strings.Contains(resMut, "mutated:POST") {
		t.Fatalf("http_request POST failed: err=%v out=%s", err, resMut)
	}
}

func TestAskUserHumanFormTool(t *testing.T) {
	tool := AskUserTool()
	if tool.Name() != "ask_user" || !tool.ReadOnly() || tool.RequireConfirm() {
		t.Fatalf("unexpected ask_user metadata: name=%s ro=%v confirm=%v", tool.Name(), tool.ReadOnly(), tool.RequireConfirm())
	}

	// Valid multi-type form schema + normalization of default array for gob.
	validArgs := json.RawMessage(`{
		"title": "Deploy Target",
		"description": "Confirm rollout settings",
		"fields": [
			{"name": "env", "label": "Environment", "type": "select", "options": ["staging", "prod"], "required": true},
			{"name": "regions", "type": "multiselect", "options": ["us-east", "eu-west"], "default": ["us-east"]},
			{"name": "dryRun", "type": "boolean", "default": true},
			{"name": "notes", "type": "textarea"},
			{"name": "replicas", "type": "number", "default": 3},
			{"name": "ticket", "type": "text"}
		]
	}`)
	spec, err := tool.BuildForm(context.Background(), validArgs)
	if err != nil {
		t.Fatalf("BuildForm valid failed: %v", err)
	}
	if len(spec.Fields) != 6 || spec.Fields[1].Label != "regions" {
		t.Fatalf("unexpected normalized spec: %+v", spec)
	}
	if _, ok := spec.Fields[1].Default.([]string); !ok {
		t.Fatalf("expected []any default normalized to []string, got %T", spec.Fields[1].Default)
	}

	// Submission via context returns submitted values.
	resumedCtx := WithFormSubmission(context.Background(), map[string]any{"env": "prod", "replicas": 5}, "approved for canary")
	out, err := tool.Execute(resumedCtx, validArgs)
	if err != nil || !strings.Contains(out, `"status":"submitted"`) || !strings.Contains(out, `"prod"`) {
		t.Fatalf("Execute on resumed context failed: err=%v out=%s", err, out)
	}

	// Invalid schemas rejected cleanly.
	for _, bad := range []string{
		`{}`,
		`{"title":"Empty","fields":[]}`,
		`{"title":"BadType","fields":[{"name":"x","type":"datepicker"}]}`,
		`{"title":"MissingOpts","fields":[{"name":"x","type":"select"}]}`,
		`{"title":"Dup","fields":[{"name":"x","type":"text"},{"name":"x","type":"text"}]}`,
	} {
		if _, err := tool.BuildForm(context.Background(), json.RawMessage(bad)); err == nil {
			t.Fatalf("expected BuildForm error for %s", bad)
		}
	}
}

func TestReadOnlyGitArgsAndRunContext(t *testing.T) {
	// Blocked mutating git branch/tag invocations in read-only mode.
	for _, tc := range []struct {
		cmd  string
		args []string
	}{
		{"git", []string{"branch", "-D", "main"}},
		{"git", []string{"branch", "new-feat"}},
		{"git", []string{"tag", "v1.0.0"}},
		{"git", []string{"tag", "-d", "v1.0.0"}},
		{"git", []string{"show", "--output=/tmp/x"}},
	} {
		if err := validateReadOnlyCmdArgs(tc.cmd, tc.args); err == nil {
			t.Fatalf("expected read-only validation error for %s %v", tc.cmd, tc.args)
		}
	}

	// Safe inspection invocations stay allowed.
	for _, tc := range []struct {
		cmd  string
		args []string
	}{
		{"git", []string{"branch"}},
		{"git", []string{"branch", "-a"}},
		{"git", []string{"branch", "--show-current"}},
		{"git", []string{"branch", "--list", "feat/*"}},
		{"git", []string{"tag"}},
		{"git", []string{"tag", "-l", "v*"}},
	} {
		if err := validateReadOnlyCmdArgs(tc.cmd, tc.args); err != nil {
			t.Fatalf("expected safe read-only command %s %v to pass, got %v", tc.cmd, tc.args, err)
		}
	}

	ctx := WithRunContext(context.Background(), RunActor{
		ID:    "alice",
		Name:  "Alice",
		Roles: []string{"sre"},
		Meta:  map[string]string{"tenant": "t1"},
	}, "sess-42", map[string]any{"service": "gatex"})
	actor, ok := RunActorFromContext(ctx)
	if !ok || actor.ID != "alice" || len(actor.Roles) != 1 || actor.Meta["tenant"] != "t1" {
		t.Fatalf("unexpected RunActorFromContext: ok=%v actor=%+v", ok, actor)
	}
	if SessionIDFromContext(ctx) != "sess-42" {
		t.Fatalf("unexpected SessionIDFromContext: %q", SessionIDFromContext(ctx))
	}
	if pc := PageContextFromContext(ctx); pc["service"] != "gatex" {
		t.Fatalf("unexpected PageContextFromContext: %+v", pc)
	}

	cmdTool := RunCmdTool(ExecOptions{
		WorkDir:         t.TempDir(),
		ReadOnly:        false,
		AllowedCommands: append(append([]string(nil), DefaultReadOnlyCommands...), "custom_diag"),
	}).(*FuncTool)
	for _, safeArgs := range []string{
		`{"command":"date"}`,
		`{"command":"pwd"}`,
		`{"command":"uname","args":["-a"]}`,
		`{"command":"git","args":["status","-s"]}`,
		`{"command":"go","args":["version"]}`,
	} {
		exempt, reason := cmdTool.ExemptAutoApproval([]byte(safeArgs))
		if !exempt || reason == "" {
			t.Fatalf("expected %s to be exempt from sidecar judge, got exempt=%v reason=%q", safeArgs, exempt, reason)
		}
	}
	for _, nonExemptArgs := range []string{
		`{"command":"git","args":["commit","-m","x"]}`,
		`{"command":"go","args":["test","./..."]}`,
		`{"command":"ls","args":["/etc"]}`,
		`{"command":"custom_diag","args":["--check"]}`,
		`{not-json}`,
	} {
		if exempt, _ := cmdTool.ExemptAutoApproval([]byte(nonExemptArgs)); exempt {
			t.Fatalf("expected %s NOT to be exempt from sidecar judge", nonExemptArgs)
		}
	}
}
