package builtin

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUploadStoreSaveResolveListDeleteAndSecurity(t *testing.T) {
	root := t.TempDir()
	store, err := NewUploadStore(UploadConfig{
		RootDir:      root,
		MaxFileBytes: 1024,
	})
	if err != nil {
		t.Fatalf("NewUploadStore failed: %v", err)
	}

	// Lazy creation: .agentkit/uploads must not exist before Save.
	if _, err := os.Stat(filepath.Join(root, ".agentkit")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected upload directory not to be created eagerly, stat err=%v", err)
	}

	// 1. Save regular text file with CJK + spaces and verify display name preservation.
	savedTxt, err := store.Save("alice@acme", "sess-1", `C:\tmp\服务 日志 2026.log`, strings.NewReader("line 1\nerror line 2\n"))
	if err != nil {
		t.Fatalf("Save text failed: %v", err)
	}
	if savedTxt.Name != "服务 日志 2026.log" {
		t.Fatalf("unexpected display name: %q", savedTxt.Name)
	}
	if savedTxt.IsImage || !strings.HasPrefix(savedTxt.MediaType, "text/plain") {
		t.Fatalf("unexpected text metadata: %+v", savedTxt)
	}
	if !strings.HasPrefix(savedTxt.Path, ".agentkit/uploads/") {
		t.Fatalf("unexpected path: %q", savedTxt.Path)
	}

	// ResolveActorFile succeeds for owner and recovers display name.
	absTxt, resolved, err := store.ResolveActorFile("alice@acme", savedTxt.Path)
	if err != nil {
		t.Fatalf("ResolveActorFile owner failed: %v", err)
	}
	if resolved.Name != savedTxt.Name || resolved.ID != savedTxt.ID || resolved.SizeBytes != savedTxt.SizeBytes {
		t.Fatalf("resolved mismatch: got %+v, want %+v", resolved, savedTxt)
	}
	if _, err := os.Stat(absTxt); err != nil {
		t.Fatalf("saved file missing on disk: %v", err)
	}

	// Cross-actor access must fail with ErrUploadForbidden.
	if _, _, err := store.ResolveActorFile("bob@acme", savedTxt.Path); !errors.Is(err, ErrUploadForbidden) {
		t.Fatalf("expected ErrUploadForbidden for cross-actor access, got %v", err)
	}
	if err := store.DeleteActorFile("bob@acme", savedTxt.Path); !errors.Is(err, ErrUploadForbidden) {
		t.Fatalf("expected ErrUploadForbidden for cross-actor delete, got %v", err)
	}

	// Traversal & outside paths must fail with ErrUploadInvalidPath.
	for _, bad := range []string{"", "../secret.txt", "/etc/passwd", "README.md", ".agentkit/uploads/../secret.txt"} {
		if _, _, err := store.ResolveActorFile("alice@acme", bad); !errors.Is(err, ErrUploadInvalidPath) {
			t.Fatalf("expected ErrUploadInvalidPath for %q, got %v", bad, err)
		}
	}

	// 2. Save PNG image and verify ReadImageDataURL.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	savedImg, err := store.Save("alice@acme", "sess-1", "arch.png", bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("Save png failed: %v", err)
	}
	if !savedImg.IsImage || savedImg.MediaType != "image/png" {
		t.Fatalf("expected image/png, got %+v", savedImg)
	}
	dataURL, mt, err := store.ReadImageDataURL("alice@acme", savedImg.Path, 4096)
	if err != nil || mt != "image/png" || !strings.HasPrefix(dataURL, "data:image/png;base64,") {
		t.Fatalf("ReadImageDataURL failed: err=%v mt=%q url=%q", err, mt, dataURL)
	}
	// Non-image ReadImageDataURL must fail.
	if _, _, err := store.ReadImageDataURL("alice@acme", savedTxt.Path, 4096); !errors.Is(err, ErrUploadDisallowedType) {
		t.Fatalf("expected ErrUploadDisallowedType for non-image, got %v", err)
	}

	// 3. Size limit enforcement must clean up partial file.
	oversized := bytes.Repeat([]byte("A"), 1025)
	if _, err := store.Save("alice@acme", "sess-1", "huge.log", bytes.NewReader(oversized)); !errors.Is(err, ErrUploadTooLarge) {
		t.Fatalf("expected ErrUploadTooLarge, got %v", err)
	}
	// Exact size limit succeeds.
	exact, err := store.Save("alice@acme", "sess-1", "exact.log", bytes.NewReader(bytes.Repeat([]byte("B"), 1024)))
	if err != nil {
		t.Fatalf("exact size Save failed: %v", err)
	}

	// 4. ListSession ordering (oldest-to-newest) and limit (keeps most recent).
	time.Sleep(15 * time.Millisecond)
	_ = os.Chtimes(absTxt, time.Now().Add(-2*time.Minute), time.Now().Add(-2*time.Minute))
	all, err := store.ListSession("alice@acme", "sess-1", 0)
	if err != nil {
		t.Fatalf("ListSession failed: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 files in session (oversized cleaned up), got %d", len(all))
	}
	if all[0].Path != savedTxt.Path {
		t.Fatalf("expected oldest file first, got %s", all[0].Path)
	}
	limited, err := store.ListSession("alice@acme", "sess-1", 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("ListSession(limit=2) failed: err=%v len=%d", err, len(limited))
	}
	if limited[0].Path == savedTxt.Path || limited[1].Path == savedTxt.Path {
		t.Fatalf("expected limit=2 to keep most recent 2 files, got %+v", limited)
	}

	// 5. Symlink escape inside upload dir must be rejected.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	symPath := filepath.Join(filepath.Dir(absTxt), "20260101-010101-abcdef-link.txt")
	if err := os.Symlink(outside, symPath); err == nil {
		relSym, _ := filepath.Rel(root, symPath)
		if _, _, err := store.ResolveActorFile("alice@acme", filepath.ToSlash(relSym)); !errors.Is(err, ErrUploadInvalidPath) {
			t.Fatalf("expected ErrUploadInvalidPath for symlink, got %v", err)
		}
		listed, err := store.ListSession("alice@acme", "sess-1", 0)
		if err != nil || len(listed) != 3 {
			t.Fatalf("expected symlink to be skipped in ListSession, got err=%v len=%d", err, len(listed))
		}
		_ = os.Remove(symPath)
	}

	// 6. DeleteActorFile and DeleteSession.
	if err := store.DeleteActorFile("alice@acme", exact.Path); err != nil {
		t.Fatalf("DeleteActorFile failed: %v", err)
	}
	if _, _, err := store.ResolveActorFile("alice@acme", exact.Path); !errors.Is(err, ErrUploadNotFound) {
		t.Fatalf("expected ErrUploadNotFound after delete, got %v", err)
	}
	if err := store.DeleteSession("alice@acme", "sess-1"); err != nil {
		t.Fatalf("DeleteSession failed: %v", err)
	}
	afterDel, err := store.ListSession("alice@acme", "sess-1", 0)
	if err != nil || len(afterDel) != 0 {
		t.Fatalf("expected empty ListSession after DeleteSession, got err=%v len=%d", err, len(afterDel))
	}
}

func TestUploadStoreConfigValidationAndExtensions(t *testing.T) {
	root := t.TempDir()
	for _, badDir := range []string{"/tmp/uploads", "../escape", "."} {
		if _, err := NewUploadStore(UploadConfig{RootDir: root, UploadDir: badDir}); !errors.Is(err, ErrUploadInvalidPath) {
			t.Fatalf("expected ErrUploadInvalidPath for UploadDir=%q, got %v", badDir, err)
		}
	}

	store, err := NewUploadStore(UploadConfig{
		RootDir:           root,
		UploadDir:         "uploads/files",
		AllowedExtensions: []string{"log", ".JSON", ".md"},
	})
	if err != nil {
		t.Fatalf("NewUploadStore failed: %v", err)
	}
	if store.UploadDir() != "uploads/files" {
		t.Fatalf("unexpected UploadDir: %q", store.UploadDir())
	}
	if _, err := store.Save("u1", "s1", "script.sh", strings.NewReader("echo hi")); !errors.Is(err, ErrUploadDisallowedType) {
		t.Fatalf("expected ErrUploadDisallowedType for .sh, got %v", err)
	}
	okFile, err := store.Save("u1", "s1", ".env.json", strings.NewReader(`{"ok":true}`))
	if err != nil {
		t.Fatalf("expected .json to be allowed, got %v", err)
	}
	if !strings.HasPrefix(okFile.Name, "file_") {
		t.Fatalf("expected leading dot filename to be prefixed with file_, got %q", okFile.Name)
	}
}
