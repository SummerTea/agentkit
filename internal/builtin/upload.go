package builtin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultUploadDir is the default workspace-relative directory for uploaded attachments.
	DefaultUploadDir = ".agentkit/uploads"
	// DefaultMaxUploadBytes is the default per-file upload limit (20 MiB).
	DefaultMaxUploadBytes int64 = 20 * 1024 * 1024
	// DefaultMaxUploadFiles is the default maximum number of files per upload request.
	DefaultMaxUploadFiles = 10
)

var (
	// ErrUploadDisabled indicates workspace attachment uploads are disabled or unconfigured.
	ErrUploadDisabled = errors.New("upload: workspace uploads are disabled")
	// ErrUploadInvalidPath indicates a malformed, escaping, or symlink upload path.
	ErrUploadInvalidPath = errors.New("upload: invalid attachment path")
	// ErrUploadForbidden indicates missing actor identity or cross-actor attachment access.
	ErrUploadForbidden = errors.New("upload: forbidden attachment access")
	// ErrUploadNotFound indicates the requested attachment does not exist.
	ErrUploadNotFound = errors.New("upload: attachment not found")
	// ErrUploadTooLarge indicates the uploaded file exceeds the configured byte limit.
	ErrUploadTooLarge = errors.New("upload: file exceeds maximum allowed size")
	// ErrUploadDisallowedType indicates a file extension or type is not permitted.
	ErrUploadDisallowedType = errors.New("upload: file type not allowed")
)

// UploadConfig configures sandboxed attachment uploads inside a workspace root.
type UploadConfig struct {
	RootDir            string
	UploadDir          string
	MaxFileBytes       int64
	MaxFilesPerRequest int
	AllowedExtensions  []string
}

// UploadedFile describes an attachment stored inside the workspace.
type UploadedFile struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	MediaType  string    `json:"mediaType"`
	SizeBytes  int64     `json:"sizeBytes"`
	IsImage    bool      `json:"isImage"`
	UploadedAt time.Time `json:"uploadedAt"`
}

// UploadStore safely persists, lists, resolves, and deletes actor-isolated attachments in a workspace.
type UploadStore struct {
	rootDir            string
	uploadDir          string
	maxFileBytes       int64
	maxFilesPerRequest int
	allowedExts        []string
	allowedExtSet      map[string]struct{}
}

// NewUploadStore validates UploadConfig without creating directories on disk eagerly.
func NewUploadStore(cfg UploadConfig) (*UploadStore, error) {
	rawRoot := strings.TrimSpace(cfg.RootDir)
	if rawRoot == "" {
		return nil, errors.New("upload: RootDir is required")
	}
	absRoot, err := filepath.Abs(rawRoot)
	if err != nil {
		return nil, fmt.Errorf("upload: resolve RootDir: %w", err)
	}

	uploadDir, err := normalizeUploadDir(cfg.UploadDir)
	if err != nil {
		return nil, err
	}
	if _, _, err := ResolveSafePath(absRoot, uploadDir); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}

	maxFileBytes := cfg.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = DefaultMaxUploadBytes
	}
	maxFiles := cfg.MaxFilesPerRequest
	if maxFiles <= 0 {
		maxFiles = DefaultMaxUploadFiles
	}

	var exts []string
	var extSet map[string]struct{}
	if len(cfg.AllowedExtensions) > 0 {
		extSet = make(map[string]struct{}, len(cfg.AllowedExtensions))
		for _, raw := range cfg.AllowedExtensions {
			e := strings.ToLower(strings.TrimSpace(raw))
			if e == "" || e == "." {
				continue
			}
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			if _, ok := extSet[e]; ok {
				continue
			}
			extSet[e] = struct{}{}
			exts = append(exts, e)
		}
	}

	return &UploadStore{
		rootDir:            absRoot,
		uploadDir:          uploadDir,
		maxFileBytes:       maxFileBytes,
		maxFilesPerRequest: maxFiles,
		allowedExts:        exts,
		allowedExtSet:      extSet,
	}, nil
}

func normalizeUploadDir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultUploadDir, nil
	}
	slashed := filepath.ToSlash(trimmed)
	if filepath.IsAbs(trimmed) || strings.HasPrefix(slashed, "/") {
		return "", fmt.Errorf("%w: upload directory %q must be relative", ErrUploadInvalidPath, raw)
	}
	cleaned := path.Clean(strings.TrimSuffix(slashed, "/"))
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: invalid upload directory %q", ErrUploadInvalidPath, raw)
	}
	return cleaned, nil
}

// RootDir returns the absolute workspace root directory.
func (s *UploadStore) RootDir() string {
	if s == nil {
		return ""
	}
	return s.rootDir
}

// UploadDir returns the workspace-relative upload directory (slash-separated).
func (s *UploadStore) UploadDir() string {
	if s == nil {
		return ""
	}
	return s.uploadDir
}

// MaxFileBytes returns the per-file size limit in bytes.
func (s *UploadStore) MaxFileBytes() int64 {
	if s == nil {
		return 0
	}
	return s.maxFileBytes
}

// MaxFilesPerRequest returns the maximum files allowed in one request.
func (s *UploadStore) MaxFilesPerRequest() int {
	if s == nil {
		return 0
	}
	return s.maxFilesPerRequest
}

// AllowedExtensions returns a copy of the configured lowercase dot-prefixed extensions.
func (s *UploadStore) AllowedExtensions() []string {
	if s == nil || len(s.allowedExts) == 0 {
		return nil
	}
	out := make([]string, len(s.allowedExts))
	copy(out, s.allowedExts)
	return out
}

// Save stores a file under <UploadDir>/<actorDir>/<sessionDir>/<ts>-<hex>-<safeName>.
func (s *UploadStore) Save(actorID, sessionID, originalName string, r io.Reader) (UploadedFile, error) {
	if s == nil {
		return UploadedFile{}, ErrUploadDisabled
	}
	if strings.TrimSpace(actorID) == "" {
		return UploadedFile{}, ErrUploadForbidden
	}
	if r == nil {
		return UploadedFile{}, fmt.Errorf("%w: nil reader", ErrUploadInvalidPath)
	}

	safeName := sanitizeUploadFilename(originalName)
	if len(s.allowedExtSet) > 0 {
		ext := strings.ToLower(path.Ext(safeName))
		if ext == "" {
			return UploadedFile{}, fmt.Errorf("%w: extension required", ErrUploadDisallowedType)
		}
		if _, ok := s.allowedExtSet[ext]; !ok {
			return UploadedFile{}, fmt.Errorf("%w: extension %q is not allowed", ErrUploadDisallowedType, ext)
		}
	}

	relDir := path.Join(s.uploadDir, actorDirSegment(actorID), sessionDirSegment(sessionID))
	absDir, cleanRelDir, err := ResolveSafePath(s.rootDir, relDir)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}
	if err := verifyNoSymlinksBelowRoot(s.rootDir, cleanRelDir); err != nil {
		return UploadedFile{}, err
	}

	now := time.Now().UTC()
	var randBytes [3]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		return UploadedFile{}, fmt.Errorf("upload: generate id: %w", err)
	}
	uniqueName := fmt.Sprintf("%s-%s-%s", now.Format("20060102-150405"), hex.EncodeToString(randBytes[:]), safeName)
	relPath := path.Join(relDir, uniqueName)

	absFile, cleanRel, err := ResolveSafePath(s.rootDir, relPath)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}

	if err := os.MkdirAll(absDir, 0o750); err != nil {
		return UploadedFile{}, fmt.Errorf("upload: create directory: %w", err)
	}

	f, err := os.OpenFile(absFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return UploadedFile{}, fmt.Errorf("upload: create file: %w", err)
	}

	var head [512]byte
	headLen := 0
	var written int64
	buf := make([]byte, 32*1024)
	lr := io.LimitReader(r, s.maxFileBytes+1)

	for {
		n, rerr := lr.Read(buf)
		if n > 0 {
			if headLen < len(head) {
				take := len(head) - headLen
				if n < take {
					take = n
				}
				copy(head[headLen:], buf[:take])
				headLen += take
			}
			written += int64(n)
			if written > s.maxFileBytes {
				_ = f.Close()
				_ = os.Remove(absFile)
				return UploadedFile{}, fmt.Errorf("%w: limit is %d bytes", ErrUploadTooLarge, s.maxFileBytes)
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				_ = os.Remove(absFile)
				return UploadedFile{}, fmt.Errorf("upload: write file: %w", werr)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			_ = f.Close()
			_ = os.Remove(absFile)
			return UploadedFile{}, fmt.Errorf("upload: read stream: %w", rerr)
		}
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(absFile)
		return UploadedFile{}, fmt.Errorf("upload: close file: %w", err)
	}

	mediaType, isImage := detectUploadedFileMime(safeName, head[:headLen])
	return UploadedFile{
		ID:         attachmentIDForPath(cleanRel),
		Name:       safeName,
		Path:       cleanRel,
		MediaType:  mediaType,
		SizeBytes:  written,
		IsImage:    isImage,
		UploadedAt: now,
	}, nil
}

// ResolveActorFile validates that relPath lies inside the actor's upload directory,
// is not a symlink or directory, and returns its absolute disk path and metadata.
func (s *UploadStore) ResolveActorFile(actorID, relPath string) (string, UploadedFile, error) {
	if s == nil {
		return "", UploadedFile{}, ErrUploadDisabled
	}
	if strings.TrimSpace(actorID) == "" {
		return "", UploadedFile{}, ErrUploadForbidden
	}

	cleaned, err := cleanRelativeSlashPath(relPath)
	if err != nil {
		return "", UploadedFile{}, err
	}

	prefix := s.uploadDir + "/"
	if !strings.HasPrefix(cleaned, prefix) {
		return "", UploadedFile{}, fmt.Errorf("%w: path must reside under %s", ErrUploadInvalidPath, s.uploadDir)
	}
	rem := strings.TrimPrefix(cleaned, prefix)
	actorSeg, rest, hasRest := strings.Cut(rem, "/")
	if !hasRest || rest == "" {
		return "", UploadedFile{}, ErrUploadInvalidPath
	}
	if actorSeg != actorDirSegment(actorID) {
		return "", UploadedFile{}, ErrUploadForbidden
	}

	absPath, cleanRel, err := ResolveSafePath(s.rootDir, cleaned)
	if err != nil {
		return "", UploadedFile{}, fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}
	if err := verifyNoSymlinksBelowRoot(s.rootDir, cleanRel); err != nil {
		return "", UploadedFile{}, err
	}

	stat, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", UploadedFile{}, ErrUploadNotFound
		}
		return "", UploadedFile{}, err
	}
	if stat.Mode()&os.ModeSymlink != 0 || stat.IsDir() || !stat.Mode().IsRegular() {
		return "", UploadedFile{}, ErrUploadInvalidPath
	}

	displayName := stripSavedPrefix(path.Base(cleanRel))
	head, err := readFileHead(absPath, 512)
	if err != nil {
		return "", UploadedFile{}, err
	}
	mediaType, isImage := detectUploadedFileMime(displayName, head)

	return absPath, UploadedFile{
		ID:         attachmentIDForPath(cleanRel),
		Name:       displayName,
		Path:       cleanRel,
		MediaType:  mediaType,
		SizeBytes:  stat.Size(),
		IsImage:    isImage,
		UploadedAt: stat.ModTime().UTC(),
	}, nil
}

// ListSession returns files uploaded by actorID in sessionID, sorted oldest-to-newest.
// When limit > 0, only the most recent limit files are returned.
func (s *UploadStore) ListSession(actorID, sessionID string, limit int) ([]UploadedFile, error) {
	if s == nil {
		return nil, nil
	}
	if strings.TrimSpace(actorID) == "" {
		return nil, ErrUploadForbidden
	}

	relDir := path.Join(s.uploadDir, actorDirSegment(actorID), sessionDirSegment(sessionID))
	absDir, cleanRelDir, err := ResolveSafePath(s.rootDir, relDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}
	if err := verifyNoSymlinksBelowRoot(s.rootDir, cleanRelDir); err != nil {
		return nil, err
	}
	if stat, err := os.Lstat(absDir); err == nil {
		if stat.Mode()&os.ModeSymlink != 0 || !stat.IsDir() {
			return nil, ErrUploadInvalidPath
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else {
		return nil, err
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	type uploadCandidate struct {
		name       string
		relPath    string
		absFile    string
		sizeBytes  int64
		uploadedAt time.Time
	}
	candidates := make([]uploadCandidate, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		candidates = append(candidates, uploadCandidate{
			name:       entry.Name(),
			relPath:    path.Join(cleanRelDir, entry.Name()),
			absFile:    filepath.Join(absDir, entry.Name()),
			sizeBytes:  info.Size(),
			uploadedAt: info.ModTime().UTC(),
		})
	}

	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].uploadedAt.Equal(candidates[j].uploadedAt) {
			return candidates[i].uploadedAt.Before(candidates[j].uploadedAt)
		}
		return candidates[i].relPath < candidates[j].relPath
	})

	capHint := len(candidates)
	if limit > 0 && limit < capHint {
		capHint = limit
	}
	files := make([]UploadedFile, 0, capHint)
	for i := len(candidates) - 1; i >= 0; i-- {
		if limit > 0 && len(files) >= limit {
			break
		}
		c := candidates[i]
		head, herr := readFileHead(c.absFile, 512)
		if herr != nil {
			continue
		}
		displayName := stripSavedPrefix(c.name)
		mediaType, isImage := detectUploadedFileMime(displayName, head)
		files = append(files, UploadedFile{
			ID:         attachmentIDForPath(c.relPath),
			Name:       displayName,
			Path:       c.relPath,
			MediaType:  mediaType,
			SizeBytes:  c.sizeBytes,
			IsImage:    isImage,
			UploadedAt: c.uploadedAt,
		})
	}
	for i, j := 0, len(files)-1; i < j; i, j = i+1, j-1 {
		files[i], files[j] = files[j], files[i]
	}
	return files, nil
}

// DeleteActorFile deletes a single attachment owned by actorID.
func (s *UploadStore) DeleteActorFile(actorID, relPath string) error {
	absPath, _, err := s.ResolveActorFile(actorID, relPath)
	if err != nil {
		return err
	}
	if err := os.Remove(absPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrUploadNotFound
		}
		return err
	}
	return nil
}

// DeleteSession deletes all uploaded attachments for actorID's sessionID.
func (s *UploadStore) DeleteSession(actorID, sessionID string) error {
	if s == nil {
		return nil
	}
	if strings.TrimSpace(actorID) == "" {
		return ErrUploadForbidden
	}
	relDir := path.Join(s.uploadDir, actorDirSegment(actorID), sessionDirSegment(sessionID))
	absDir, cleanRelDir, err := ResolveSafePath(s.rootDir, relDir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}
	if err := verifyNoSymlinksBelowRoot(s.rootDir, cleanRelDir); err != nil {
		return err
	}
	if stat, err := os.Lstat(absDir); err == nil {
		if stat.Mode()&os.ModeSymlink != 0 {
			return ErrUploadInvalidPath
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return os.RemoveAll(absDir)
}

// ReadImageDataURL loads an actor-owned raster image attachment as a base64 data URL.
func (s *UploadStore) ReadImageDataURL(actorID, relPath string, maxBytes int64) (string, string, error) {
	absPath, info, err := s.ResolveActorFile(actorID, relPath)
	if err != nil {
		return "", "", err
	}
	if !info.IsImage {
		return "", "", fmt.Errorf("%w: %q is not a supported raster image", ErrUploadDisallowedType, info.Path)
	}
	if maxBytes > 0 && info.SizeBytes > maxBytes {
		return "", "", fmt.Errorf("%w: image %q (%d bytes) exceeds limit %d", ErrUploadTooLarge, info.Path, info.SizeBytes, maxBytes)
	}
	dataURL, err := EncodeImageDataURL(absPath, info.MediaType, maxBytes)
	if err != nil {
		return "", "", err
	}
	return dataURL, info.MediaType, nil
}

// InspectWorkspaceFile verifies that relPath resides safely inside rootDir (no symlinks/escapes)
// and returns its absolute path and detected metadata.
func InspectWorkspaceFile(rootDir, relPath string) (string, UploadedFile, error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", UploadedFile{}, ErrUploadDisabled
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", UploadedFile{}, err
	}
	cleaned, err := cleanRelativeSlashPath(relPath)
	if err != nil {
		return "", UploadedFile{}, err
	}
	absPath, cleanRel, err := ResolveSafePath(absRoot, cleaned)
	if err != nil {
		return "", UploadedFile{}, fmt.Errorf("%w: %v", ErrUploadInvalidPath, err)
	}
	if err := verifyNoSymlinksBelowRoot(absRoot, cleanRel); err != nil {
		return "", UploadedFile{}, err
	}
	stat, err := os.Lstat(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", UploadedFile{}, ErrUploadNotFound
		}
		return "", UploadedFile{}, err
	}
	if stat.Mode()&os.ModeSymlink != 0 || stat.IsDir() || !stat.Mode().IsRegular() {
		return "", UploadedFile{}, ErrUploadInvalidPath
	}
	head, err := readFileHead(absPath, 512)
	if err != nil {
		return "", UploadedFile{}, err
	}
	name := path.Base(cleanRel)
	mediaType, isImage := detectUploadedFileMime(name, head)
	return absPath, UploadedFile{
		ID:         attachmentIDForPath(cleanRel),
		Name:       name,
		Path:       cleanRel,
		MediaType:  mediaType,
		SizeBytes:  stat.Size(),
		IsImage:    isImage,
		UploadedAt: stat.ModTime().UTC(),
	}, nil
}

func readFileUpTo(absPath string, maxBytes int64) ([]byte, bool, error) {
	if maxBytes <= 0 {
		data, err := os.ReadFile(absPath)
		return data, false, err
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, false, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	_ = f.Close()
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > maxBytes {
		return nil, true, nil
	}
	return data, false, nil
}

// EncodeImageDataURL reads an image file up to maxBytes and returns a base64 data URL.
func EncodeImageDataURL(absPath, mediaType string, maxBytes int64) (string, error) {
	stat, err := os.Stat(absPath)
	if err != nil {
		return "", err
	}
	if maxBytes > 0 && stat.Size() > maxBytes {
		return "", fmt.Errorf("%w: image (%d bytes) exceeds limit %d", ErrUploadTooLarge, stat.Size(), maxBytes)
	}
	data, tooLarge, err := readFileUpTo(absPath, maxBytes)
	if err != nil {
		return "", err
	}
	if tooLarge {
		return "", fmt.Errorf("%w: image exceeds limit %d", ErrUploadTooLarge, maxBytes)
	}
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func verifyNoSymlinksBelowRoot(absRoot, cleanRel string) error {
	cur := absRoot
	for _, seg := range strings.Split(cleanRel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink not allowed in upload path", ErrUploadInvalidPath)
		}
	}
	return nil
}

func cleanRelativeSlashPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ErrUploadInvalidPath
	}
	if strings.ContainsRune(trimmed, '\\') || filepath.IsAbs(trimmed) {
		return "", ErrUploadInvalidPath
	}
	if strings.HasPrefix(trimmed, "/") {
		return "", ErrUploadInvalidPath
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", ErrUploadInvalidPath
	}
	return cleaned, nil
}

func actorDirSegment(actorID string) string {
	sum := sha256.Sum256([]byte(actorID))
	hashPrefix := hex.EncodeToString(sum[:4])
	slug := sanitizeSlug(actorID, 24, "actor")
	return slug + "-" + hashPrefix
}

func sessionDirSegment(sessionID string) string {
	s := strings.TrimSpace(sessionID)
	if s == "" {
		return "general"
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 64 {
			break
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" || out == "." || out == ".." {
		return "general"
	}
	return out
}

func sanitizeSlug(raw string, maxLen int, fallback string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxLen {
			break
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return fallback
	}
	return out
}

func sanitizeUploadFilename(raw string) string {
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	base := path.Base(s)
	if base == "" || base == "." || base == ".." || base == "/" {
		return "attachment"
	}

	var b strings.Builder
	lastSpace := false
	for _, r := range base {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			continue
		}
		switch r {
		case '<', '>', ':', '"', '|', '?', '*':
			b.WriteByte('_')
			lastSpace = false
		case ' ', '\t':
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
		default:
			if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
				b.WriteRune(r)
				lastSpace = false
			} else {
				b.WriteByte('_')
				lastSpace = false
			}
		}
	}

	clean := strings.TrimSpace(b.String())
	if clean == "" || clean == "." || clean == ".." {
		return "attachment"
	}
	if strings.HasPrefix(clean, ".") {
		clean = "file_" + clean
	}

	const maxRunes = 120
	runes := []rune(clean)
	if len(runes) > maxRunes {
		ext := path.Ext(clean)
		extRunes := []rune(ext)
		if len(extRunes) > 0 && len(extRunes) <= 20 && len(extRunes) < maxRunes {
			stem := strings.TrimSuffix(clean, ext)
			stemRunes := []rune(stem)
			keep := maxRunes - len(extRunes)
			if len(stemRunes) > keep {
				stemRunes = stemRunes[:keep]
			}
			clean = string(stemRunes) + ext
		} else {
			clean = string(runes[:maxRunes])
		}
	}
	return clean
}

func stripSavedPrefix(name string) string {
	// Format: YYYYMMDD-HHMMSS-xxxxxx-<displayName> (23-byte prefix)
	if len(name) <= 23 || name[8] != '-' || name[15] != '-' || name[22] != '-' {
		return name
	}
	for i := 0; i < 8; i++ {
		if name[i] < '0' || name[i] > '9' {
			return name
		}
	}
	for i := 9; i < 15; i++ {
		if name[i] < '0' || name[i] > '9' {
			return name
		}
	}
	for i := 16; i < 22; i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return name
		}
	}
	return name[23:]
}

func attachmentIDForPath(relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	return "att_" + hex.EncodeToString(sum[:6])
}

func readFileHead(absPath string, limit int) ([]byte, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, limit)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:n], nil
}

var textExtMimeMap = map[string]string{
	".md":   "text/markdown; charset=utf-8",
	".txt":  "text/plain; charset=utf-8",
	".log":  "text/plain; charset=utf-8",
	".json": "application/json; charset=utf-8",
	".yaml": "application/yaml; charset=utf-8",
	".yml":  "application/yaml; charset=utf-8",
	".toml": "application/toml; charset=utf-8",
	".csv":  "text/csv; charset=utf-8",
	".tsv":  "text/tab-separated-values; charset=utf-8",
	".xml":  "application/xml; charset=utf-8",
	".sql":  "application/sql; charset=utf-8",
	".go":   "text/x-go; charset=utf-8",
	".py":   "text/x-python; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".ts":   "text/plain; charset=utf-8",
	".tsx":  "text/plain; charset=utf-8",
	".jsx":  "text/plain; charset=utf-8",
	".sh":   "text/x-shellscript; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
}

var binaryExtMimeMap = map[string]string{
	".pdf": "application/pdf",
	".zip": "application/zip",
	".gz":  "application/gzip",
	".svg": "image/svg+xml",
}

func detectUploadedFileMime(filename string, head []byte) (string, bool) {
	if imgMime := detectImageMime(filename, head); imgMime != "" {
		return imgMime, true
	}
	ext := strings.ToLower(path.Ext(filename))
	if mt, ok := binaryExtMimeMap[ext]; ok {
		return mt, false
	}
	if mt, ok := textExtMimeMap[ext]; ok && !isBinarySample(head) {
		return mt, false
	}
	if ext != "" {
		if mt := mime.TypeByExtension(ext); mt != "" {
			return mt, false
		}
	}
	if len(head) > 0 {
		return http.DetectContentType(head), false
	}
	return "application/octet-stream", false
}
