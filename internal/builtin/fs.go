package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultMaxReadBytes   = 64 * 1024
	defaultMaxImageBytes  = 4 * 1024 * 1024
	defaultMaxListEntries = 200
	defaultMaxSearchHits  = 80
	defaultMaxGrepFileSz  = 1024 * 1024
	defaultMaxStatLineSz  = 2 * 1024 * 1024
	defaultMaxEditFileSz  = 4 * 1024 * 1024
	defaultUploadRelDir   = ".agentkit/uploads"
)

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".slim":        true,
	".agentkit":    true,
	"vendor":       true,
}

// FSOptions configures the sandboxed filesystem toolkit.
type FSOptions struct {
	RootDir        string
	AllowWrite     bool
	RequireConfirm *bool
	MaxReadBytes   int
	MaxImageBytes  int
	IgnoredDirs    []string
	UploadDir      string
}

func (o *FSOptions) applyDefaults() {
	if o.MaxReadBytes <= 0 {
		o.MaxReadBytes = defaultMaxReadBytes
	}
	if o.MaxImageBytes <= 0 {
		o.MaxImageBytes = defaultMaxImageBytes
	}
}

func (o FSOptions) writeRequiresConfirm() bool {
	if o.RequireConfirm == nil {
		return true
	}
	return *o.RequireConfirm
}

func (o FSOptions) ignoredSet() map[string]bool {
	m := make(map[string]bool, len(defaultIgnoredDirs)+len(o.IgnoredDirs))
	for k, v := range defaultIgnoredDirs {
		m[k] = v
	}
	for _, d := range o.IgnoredDirs {
		if d = strings.TrimSpace(d); d != "" {
			m[d] = true
		}
	}
	return m
}

// FSTools returns all configured filesystem tools (7 read-only tools + optional 4 write tools).
func FSTools(opts FSOptions) []ToolSpec {
	opts.applyDefaults()
	out := FSReadOnlyTools(opts)
	if opts.AllowWrite {
		out = append(out, FSWriteTools(opts)...)
	}
	return out
}

// FSReadOnlyTools returns the 7 sandboxed read-only filesystem tools.
func FSReadOnlyTools(opts FSOptions) []ToolSpec {
	opts.applyDefaults()
	return []ToolSpec{
		ReadFileTool(opts),
		ReadImageTool(opts),
		ListDirTool(opts),
		FindFilesTool(opts),
		GrepSearchTool(opts),
		StatFileTool(opts),
		TailFileTool(opts),
	}
}

// FSWriteTools returns the 4 sandboxed mutating filesystem tools.
func FSWriteTools(opts FSOptions) []ToolSpec {
	opts.applyDefaults()
	return []ToolSpec{
		WriteFileTool(opts),
		EditFileTool(opts),
		MoveFileTool(opts),
		DeleteFileTool(opts),
	}
}

func normalizeUploadPrefix(uploadDir string) string {
	trimmed := strings.Trim(strings.ReplaceAll(strings.TrimSpace(uploadDir), "\\", "/"), "/")
	if trimmed == "" {
		return defaultUploadRelDir
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return defaultUploadRelDir
	}
	return clean
}

func enforceUploadActorAccess(ctx context.Context, uploadDir, rel string) error {
	actor, ok := RunActorFromContext(ctx)
	if !ok || strings.TrimSpace(actor.ID) == "" {
		return nil
	}
	prefix := normalizeUploadPrefix(uploadDir)
	cleanRel := path.Clean(strings.Trim(strings.ReplaceAll(rel, "\\", "/"), "/"))
	if cleanRel == prefix {
		return fmt.Errorf("fs tool: access to shared uploads root %q is not allowed", rel)
	}
	if strings.HasPrefix(cleanRel, prefix+"/") {
		rest := strings.TrimPrefix(cleanRel, prefix+"/")
		actorSeg, _, _ := strings.Cut(rest, "/")
		if actorSeg != actorDirSegment(actor.ID) {
			return fmt.Errorf("fs tool: path %q belongs to another actor", rel)
		}
	}
	return nil
}

func resolveLogicalRealPath(target string, symlinkDepth int) (string, error) {
	if symlinkDepth > 32 {
		return "", errors.New("fs tool: too many symlink levels")
	}
	if realTarget, err := filepath.EvalSymlinks(target); err == nil {
		return realTarget, nil
	}
	if info, err := os.Lstat(target); err == nil && info.Mode()&os.ModeSymlink != 0 {
		rawLink, rerr := os.Readlink(target)
		if rerr != nil {
			return "", rerr
		}
		next := rawLink
		if !filepath.IsAbs(next) {
			parentReal, perr := resolveLogicalRealPath(filepath.Dir(target), symlinkDepth+1)
			if perr != nil {
				return "", perr
			}
			next = filepath.Join(parentReal, rawLink)
		}
		return resolveLogicalRealPath(filepath.Clean(next), symlinkDepth+1)
	}
	parent := filepath.Dir(target)
	if parent == target {
		return target, nil
	}
	parentReal, err := resolveLogicalRealPath(parent, symlinkDepth)
	if err != nil {
		return "", err
	}
	return filepath.Join(parentReal, filepath.Base(target)), nil
}

func resolveActorSafePath(ctx context.Context, opts FSOptions, requested string) (string, string, error) {
	abs, rel, err := ResolveSafePath(opts.RootDir, requested)
	if err != nil {
		return "", "", err
	}
	if err := enforceUploadActorAccess(ctx, opts.UploadDir, rel); err != nil {
		return "", "", err
	}
	if actor, ok := RunActorFromContext(ctx); ok && strings.TrimSpace(actor.ID) != "" {
		absRoot, aerr := filepath.Abs(opts.RootDir)
		if aerr != nil {
			return "", "", aerr
		}
		realRoot, rerr := resolveLogicalRealPath(absRoot, 0)
		if rerr != nil {
			return "", "", rerr
		}
		logicalReal, lerr := resolveLogicalRealPath(abs, 0)
		if lerr != nil {
			return "", "", lerr
		}
		realRel, relErr := filepath.Rel(realRoot, logicalReal)
		if relErr != nil {
			return "", "", relErr
		}
		if err := enforceUploadActorAccess(ctx, opts.UploadDir, filepath.ToSlash(realRel)); err != nil {
			return "", "", err
		}
	}
	return abs, rel, nil
}

// ResolveSafePath verifies that requested resolves strictly inside rootDir,
// including after resolving symlinks on the target or nearest existing ancestor.
func ResolveSafePath(rootDir, requested string) (absPath string, relPath string, err error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", "", errors.New("fs tool: root directory is not configured")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", "", err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			realRoot = absRoot
		} else {
			return "", "", err
		}
	}

	reqTrim := strings.TrimSpace(requested)
	if reqTrim == "" {
		reqTrim = "."
	}
	if filepath.IsAbs(reqTrim) {
		return "", "", fmt.Errorf("fs tool: absolute path %q is not allowed", requested)
	}
	cleaned := filepath.Clean(reqTrim)
	if filepath.IsAbs(cleaned) {
		return "", "", fmt.Errorf("fs tool: absolute path %q is not allowed", requested)
	}

	candidate := filepath.Join(absRoot, cleaned)
	rel, err := filepath.Rel(absRoot, candidate)
	if err != nil {
		return "", "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("fs tool: path %q escapes workspace root", requested)
	}

	if err := verifySymlinkContainment(realRoot, candidate, requested); err != nil {
		return "", "", err
	}

	return candidate, filepath.ToSlash(rel), nil
}

func verifySymlinkContainment(realRoot, candidate, requested string) error {
	// If candidate exists (or is a symlink), resolve it directly.
	if info, err := os.Lstat(candidate); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			realTarget, evalErr := filepath.EvalSymlinks(candidate)
			if evalErr != nil {
				// Dangling symlink: resolve its raw link target relative to parent directory.
				rawLink, rerr := os.Readlink(candidate)
				if rerr != nil {
					return fmt.Errorf("fs tool: symlink %q escapes or cannot be resolved", requested)
				}
				if filepath.IsAbs(rawLink) {
					if !isWithinRoot(realRoot, rawLink) {
						return fmt.Errorf("fs tool: symlink %q escapes workspace root", requested)
					}
					return nil
				}
				parentReal, perr := nearestRealAncestor(filepath.Dir(candidate))
				if perr != nil || !isWithinRoot(realRoot, filepath.Join(parentReal, rawLink)) {
					return fmt.Errorf("fs tool: symlink %q escapes workspace root", requested)
				}
				return nil
			}
			if !isWithinRoot(realRoot, realTarget) {
				return fmt.Errorf("fs tool: symlink %q escapes workspace root", requested)
			}
			return nil
		}
		realTarget, evalErr := filepath.EvalSymlinks(candidate)
		if evalErr == nil && !isWithinRoot(realRoot, realTarget) {
			return fmt.Errorf("fs tool: path %q resolves outside workspace root", requested)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// Candidate does not exist yet: verify nearest existing ancestor directory stays inside realRoot.
	realAnc, err := nearestRealAncestor(filepath.Dir(candidate))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if !isWithinRoot(realRoot, realAnc) {
		return fmt.Errorf("fs tool: path %q resolves outside workspace root", requested)
	}
	return nil
}

func nearestRealAncestor(dir string) (string, error) {
	cur := dir
	for {
		if _, err := os.Lstat(cur); err == nil {
			return filepath.EvalSymlinks(cur)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", os.ErrNotExist
		}
		cur = parent
	}
}

func isWithinRoot(realRoot, target string) bool {
	rel, err := filepath.Rel(realRoot, filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isBinarySample(head []byte) bool {
	if len(head) == 0 {
		return false
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return true
	}
	// Trim possible partial UTF-8 sequence at end of 512-byte sniff window.
	n := len(head)
	for n > 0 && n > len(head)-4 && !utf8.RuneStart(head[n-1]) {
		n--
	}
	if n > 0 && !utf8.Valid(head[:n]) {
		// Re-check keeping partial rune before last RuneStart.
		if n > 1 && utf8.RuneStart(head[n-1]) {
			if utf8.Valid(head[:n-1]) {
				return false
			}
		}
		return true
	}
	return false
}

// ReadFileTool reads a UTF-8 text file inside rootDir with optional 1-based start_line / end_line bounds.
func ReadFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "read_file",
		ToolDesc:     "Read a UTF-8 text file inside the workspace directory, optionally specifying 1-based start_line and end_line.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"path":       {Type: "string", Description: "Relative path inside the workspace (e.g. go.mod or internal/server/server.go)"},
			"start_line": {Type: "integer", Description: "Optional 1-based starting line number"},
			"end_line":   {Type: "integer", Description: "Optional 1-based ending line number (inclusive)"},
		}, "path"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path      string `json:"path"`
				StartLine int    `json:"start_line"`
				EndLine   int    `json:"end_line"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Path) == "" {
				return "", errors.New("path is required")
			}
			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(abs)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return "", fmt.Errorf("path %q is a directory; use list_dir instead", rel)
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("path %q is not a regular file", rel)
			}

			f, err := os.Open(abs)
			if err != nil {
				return "", err
			}
			defer f.Close()

			head := make([]byte, 512)
			hn, err := io.ReadFull(f, head)
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return "", err
			}
			head = head[:hn]
			if mime := detectImageMime(rel, head); mime != "" {
				return "", fmt.Errorf("path %q is an image (%s); use read_image instead", rel, mime)
			}
			if isBinarySample(head) {
				return "", fmt.Errorf("path %q appears to be a binary file (%s); cannot read as UTF-8 text", rel, http.DetectContentType(head))
			}

			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return "", err
			}

			start := in.StartLine
			if start <= 0 {
				start = 1
			}
			end := in.EndLine

			var sb strings.Builder
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
			lineNo := 0
			totalLines := 0
			truncated := false
			hasMore := false

			for scanner.Scan() {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				lineNo++
				if end > 0 && lineNo > end {
					hasMore = true
					break
				}
				totalLines = lineNo
				if lineNo < start {
					continue
				}
				entry := fmt.Sprintf("%d: %s\n", lineNo, scanner.Text())
				if sb.Len()+len(entry) > opts.MaxReadBytes {
					if sb.Len() == 0 {
						sb.WriteString(TruncateUTF8(entry, opts.MaxReadBytes))
					}
					truncated = true
					hasMore = true
					break
				}
				sb.WriteString(entry)
			}
			if err := scanner.Err(); err != nil {
				return "", err
			}

			out := map[string]any{
				"path":        rel,
				"start_line":  start,
				"end_line":    end,
				"total_lines": totalLines,
				"has_more":    hasMore,
				"truncated":   truncated,
				"content":     sb.String(),
			}
			b, err := json.Marshal(out)
			return string(b), err
		},
	}
}

// ListDirTool lists files and subdirectories inside rootDir with optional depth (1-3) and hidden filter.
func ListDirTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	ignored := opts.ignoredSet()
	return &FuncTool{
		ToolName:     "list_dir",
		ToolDesc:     "List files and subdirectories inside a workspace directory (supports depth 1-3 and hidden file toggle).",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"path":           {Type: "string", Description: "Relative directory path (empty or '.' for workspace root)"},
			"depth":          {Type: "integer", Description: "Optional traversal depth between 1 and 3 (default 1)"},
			"include_hidden": {Type: "boolean", Description: "Include dotfiles/hidden entries (default false)"},
		}),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path          string `json:"path"`
				Depth         int    `json:"depth"`
				IncludeHidden bool   `json:"include_hidden"`
			}
			_ = json.Unmarshal(args, &in)
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			depth := in.Depth
			if depth <= 0 {
				depth = 1
			}
			if depth > 3 {
				depth = 3
			}

			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			absRoot, _ := filepath.Abs(opts.RootDir)
			realRoot, rerr := filepath.EvalSymlinks(absRoot)
			if rerr != nil {
				realRoot = absRoot
			}

			type item struct {
				Name    string `json:"name"`
				Path    string `json:"path"`
				IsDir   bool   `json:"is_dir"`
				Size    int64  `json:"size,omitempty"`
				ModTime string `json:"mod_time,omitempty"`
			}
			items := make([]item, 0, 32)
			truncated := false

			var walk func(dirAbs, dirRel string, level int) error
			walk = func(dirAbs, dirRel string, level int) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				entries, err := os.ReadDir(dirAbs)
				if err != nil {
					return err
				}
				sort.Slice(entries, func(i, j int) bool {
					if entries[i].IsDir() != entries[j].IsDir() {
						return entries[i].IsDir()
					}
					return entries[i].Name() < entries[j].Name()
				})
				for _, e := range entries {
					name := e.Name()
					if !in.IncludeHidden && strings.HasPrefix(name, ".") {
						continue
					}
					if e.IsDir() && ignored[name] {
						continue
					}
					if len(items) >= defaultMaxListEntries {
						truncated = true
						return nil
					}
					childAbs := filepath.Join(dirAbs, name)
					if e.Type()&fs.ModeSymlink != 0 {
						if realTarget, err := filepath.EvalSymlinks(childAbs); err != nil || !isWithinRoot(realRoot, realTarget) {
							continue
						}
					}
					childRel := name
					if dirRel != "" && dirRel != "." {
						childRel = dirRel + "/" + name
					}
					if err := enforceUploadActorAccess(ctx, opts.UploadDir, childRel); err != nil {
						continue
					}
					it := item{
						Name:  name,
						Path:  childRel,
						IsDir: e.IsDir(),
					}
					if info, err := e.Info(); err == nil {
						it.ModTime = info.ModTime().UTC().Format(time.RFC3339)
						if !e.IsDir() {
							it.Size = info.Size()
						}
					}
					items = append(items, it)
					if e.IsDir() && level < depth {
						if err := walk(childAbs, childRel, level+1); err != nil {
							return err
						}
						if truncated {
							return nil
						}
					}
				}
				return nil
			}

			if err := walk(abs, rel, 1); err != nil {
				return "", err
			}
			b, err := json.Marshal(map[string]any{
				"path":      rel,
				"depth":     depth,
				"entries":   items,
				"count":     len(items),
				"truncated": truncated,
			})
			return string(b), err
		},
	}
}

// FindFilesTool finds files matching a filename or double-star path glob (e.g. "*.go", "internal/**/*.go").
func FindFilesTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	ignored := opts.ignoredSet()
	return &FuncTool{
		ToolName:     "find_files",
		ToolDesc:     "Find files inside the workspace matching a glob pattern (supports filename globs like '*.go' and path globs like 'internal/**/*.go').",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"pattern": {Type: "string", Description: "Glob pattern (e.g. '*.go', 'internal/**/*.go', '*test*')"},
			"path":    {Type: "string", Description: "Optional subdirectory to search in (default '.')"},
		}, "pattern"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			pat := filepath.ToSlash(strings.TrimSpace(in.Pattern))
			if pat == "" {
				return "", errors.New("pattern is required")
			}
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			abs, _, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			absRoot, err := filepath.Abs(opts.RootDir)
			if err != nil {
				return "", err
			}
			realRoot, rerr := filepath.EvalSymlinks(absRoot)
			if rerr != nil {
				realRoot = absRoot
			}

			var matches []string
			truncated := false
			err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if walkErr != nil {
					return nil
				}
				if relCheck, rerr := filepath.Rel(absRoot, p); rerr == nil {
					if err := enforceUploadActorAccess(ctx, opts.UploadDir, filepath.ToSlash(relCheck)); err != nil {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
				if d.IsDir() {
					if ignored[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type()&fs.ModeSymlink != 0 {
					if realTarget, err := filepath.EvalSymlinks(p); err != nil || !isWithinRoot(realRoot, realTarget) {
						return nil
					}
				}
				rel, rerr := filepath.Rel(absRoot, p)
				if rerr != nil {
					return nil
				}
				relSlash := filepath.ToSlash(rel)
				ok, merr := matchGlob(pat, relSlash)
				if merr != nil {
					return merr
				}
				if ok {
					matches = append(matches, relSlash)
					if len(matches) >= defaultMaxSearchHits {
						truncated = true
						return fs.SkipAll
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, fs.SkipAll) {
				return "", err
			}
			b, err := json.Marshal(map[string]any{
				"pattern":   in.Pattern,
				"matches":   matches,
				"count":     len(matches),
				"truncated": truncated,
			})
			return string(b), err
		},
	}
}

func matchGlob(pattern, relSlash string) (bool, error) {
	pattern = strings.TrimPrefix(pattern, "./")
	if !strings.Contains(pattern, "/") {
		return filepath.Match(pattern, filepath.Base(relSlash))
	}
	patSegs := strings.Split(pattern, "/")
	pathSegs := strings.Split(relSlash, "/")
	return matchSegments(patSegs, pathSegs)
}

func matchSegments(patSegs, pathSegs []string) (bool, error) {
	collapsed := make([]string, 0, len(patSegs))
	for _, seg := range patSegs {
		if seg == "**" && len(collapsed) > 0 && collapsed[len(collapsed)-1] == "**" {
			continue
		}
		collapsed = append(collapsed, seg)
	}
	m, n := len(collapsed), len(pathSegs)
	// memo states: 0 = unvisited, 1 = false, 2 = true.
	memo := make([]uint8, (m+1)*(n+1))
	var dp func(pi, si int) (bool, error)
	dp = func(pi, si int) (bool, error) {
		if pi == m {
			return si == n, nil
		}
		idx := pi*(n+1) + si
		if state := memo[idx]; state != 0 {
			return state == 2, nil
		}
		var matched bool
		if collapsed[pi] == "**" {
			if pi == m-1 {
				matched = true
			} else {
				ok, err := dp(pi+1, si)
				if err != nil {
					return false, err
				}
				if ok {
					matched = true
				} else if si < n {
					ok, err = dp(pi, si+1)
					if err != nil {
						return false, err
					}
					matched = ok
				}
			}
		} else if si < n {
			ok, err := filepath.Match(collapsed[pi], pathSegs[si])
			if err != nil {
				return false, err
			}
			if ok {
				matched, err = dp(pi+1, si+1)
				if err != nil {
					return false, err
				}
			}
		}
		if matched {
			memo[idx] = 2
		} else {
			memo[idx] = 1
		}
		return matched, nil
	}
	return dp(0, 0)
}

// GrepSearchTool searches across text files with substring or regex mode, file_pattern filter, and binary skip.
func GrepSearchTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	ignored := opts.ignoredSet()
	return &FuncTool{
		ToolName:     "grep_search",
		ToolDesc:     "Search for text or a regular expression across workspace files (supports file_pattern, regex, case_sensitive, skips binaries).",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"query":          {Type: "string", Description: "Search keyword or regular expression"},
			"path":           {Type: "string", Description: "Optional subdirectory or file to search within (default '.')"},
			"regex":          {Type: "boolean", Description: "Treat query as a Go regular expression (default false)"},
			"file_pattern":   {Type: "string", Description: "Optional filename/path glob filter (e.g. '*.go')"},
			"case_sensitive": {Type: "boolean", Description: "Match case sensitively (default false)"},
		}, "query"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Query         string `json:"query"`
				Path          string `json:"path"`
				Regex         bool   `json:"regex"`
				FilePattern   string `json:"file_pattern"`
				CaseSensitive bool   `json:"case_sensitive"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			rawQ := strings.TrimSpace(in.Query)
			if rawQ == "" {
				return "", errors.New("query is required")
			}
			var re *regexp.Regexp
			if in.Regex {
				expr := rawQ
				if !in.CaseSensitive && !strings.HasPrefix(expr, "(?i)") {
					expr = "(?i)" + expr
				}
				var err error
				re, err = regexp.Compile(expr)
				if err != nil {
					return "", fmt.Errorf("invalid regex: %w", err)
				}
			}
			needle := rawQ
			if !in.CaseSensitive {
				needle = strings.ToLower(rawQ)
			}

			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			abs, _, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			absRoot, err := filepath.Abs(opts.RootDir)
			if err != nil {
				return "", err
			}
			realRoot, rerr := filepath.EvalSymlinks(absRoot)
			if rerr != nil {
				realRoot = absRoot
			}
			filePat := filepath.ToSlash(strings.TrimSpace(in.FilePattern))

			type hit struct {
				Path string `json:"path"`
				Line int    `json:"line"`
				Text string `json:"text"`
			}
			var hits []hit
			truncated := false
			skippedLarge := 0

			err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if walkErr != nil {
					return nil
				}
				if relCheck, rerr := filepath.Rel(absRoot, p); rerr == nil {
					if err := enforceUploadActorAccess(ctx, opts.UploadDir, filepath.ToSlash(relCheck)); err != nil {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
				}
				if d.IsDir() {
					if ignored[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type()&fs.ModeSymlink != 0 {
					if realTarget, err := filepath.EvalSymlinks(p); err != nil || !isWithinRoot(realRoot, realTarget) {
						return nil
					}
				}
				info, err := os.Stat(p)
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				if info.Size() > defaultMaxGrepFileSz {
					skippedLarge++
					return nil
				}
				rel, _ := filepath.Rel(absRoot, p)
				rel = filepath.ToSlash(rel)
				if filePat != "" {
					ok, merr := matchGlob(filePat, rel)
					if merr != nil {
						return merr
					}
					if !ok {
						return nil
					}
				}

				f, err := os.Open(p)
				if err != nil {
					return nil
				}
				defer f.Close()

				head := make([]byte, 512)
				hn, _ := io.ReadFull(f, head)
				if isBinarySample(head[:hn]) {
					return nil
				}
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					return nil
				}

				scanner := bufio.NewScanner(f)
				scanner.Buffer(make([]byte, 0, 32*1024), defaultMaxGrepFileSz)
				lineNo := 0
				for scanner.Scan() {
					if err := ctx.Err(); err != nil {
						return err
					}
					lineNo++
					line := scanner.Text()
					matched := false
					if re != nil {
						matched = re.MatchString(line)
					} else if in.CaseSensitive {
						matched = strings.Contains(line, needle)
					} else {
						matched = strings.Contains(strings.ToLower(line), needle)
					}
					if matched {
						text := strings.TrimSpace(line)
						if len(text) > 220 {
							text = TruncateUTF8(text, 220)
						}
						hits = append(hits, hit{Path: rel, Line: lineNo, Text: text})
						if len(hits) >= defaultMaxSearchHits {
							truncated = true
							return fs.SkipAll
						}
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, fs.SkipAll) {
				return "", err
			}

			b, err := json.Marshal(map[string]any{
				"query":               in.Query,
				"hits":                hits,
				"count":               len(hits),
				"truncated":           truncated,
				"skipped_large_files": skippedLarge,
			})
			return string(b), err
		},
	}
}

// StatFileTool inspects metadata (existence, size, mode, MIME type, line count) without dumping content.
func StatFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "stat_file",
		ToolDesc:     "Inspect metadata of a workspace path (exists, is_dir, size_bytes, mode, mod_time, mime_type, line_count).",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"path": {Type: "string", Description: "Relative path inside the workspace"},
		}, "path"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Path) == "" {
				return "", errors.New("path is required")
			}
			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(abs)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					b, _ := json.Marshal(map[string]any{
						"path":   rel,
						"exists": false,
					})
					return string(b), nil
				}
				return "", err
			}
			res := map[string]any{
				"path":       rel,
				"exists":     true,
				"is_dir":     info.IsDir(),
				"size_bytes": info.Size(),
				"mode":       info.Mode().String(),
				"mod_time":   info.ModTime().UTC().Format(time.RFC3339),
			}
			if info.Mode().IsRegular() {
				if f, err := os.Open(abs); err == nil {
					defer f.Close()
					head := make([]byte, 512)
					hn, _ := io.ReadFull(f, head)
					head = head[:hn]
					mime := detectImageMime(rel, head)
					if mime == "" {
						mime = http.DetectContentType(head)
					}
					res["mime_type"] = mime
					if !isBinarySample(head) && info.Size() <= defaultMaxStatLineSz {
						if _, err := f.Seek(0, io.SeekStart); err == nil {
							lines := 0
							sc := bufio.NewScanner(f)
							sc.Buffer(make([]byte, 0, 32*1024), defaultMaxStatLineSz)
							for sc.Scan() {
								lines++
							}
							res["line_count"] = lines
						}
					}
				}
			}
			b, err := json.Marshal(res)
			return string(b), err
		},
	}
}

// TailFileTool reads the last N lines of a file by seeking backward in chunks (safe for large logs).
func TailFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "tail_file",
		ToolDesc:     "Read the last N lines of a text or log file inside the workspace efficiently without loading the whole file.",
		IsReadOnly:   true,
		NeedsConfirm: false,
		Schema: ObjectSchema(map[string]SchemaProp{
			"path":  {Type: "string", Description: "Relative path inside the workspace"},
			"lines": {Type: "integer", Description: "Number of trailing lines to read (default 100, max 500)"},
		}, "path"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path  string `json:"path"`
				Lines int    `json:"lines"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Path) == "" {
				return "", errors.New("path is required")
			}
			wantLines := in.Lines
			if wantLines <= 0 {
				wantLines = 100
			}
			if wantLines > 500 {
				wantLines = 500
			}

			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(abs)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return "", fmt.Errorf("path %q is a directory", rel)
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("path %q is not a regular file", rel)
			}

			f, err := os.Open(abs)
			if err != nil {
				return "", err
			}
			defer f.Close()

			const chunkSize int64 = 32 * 1024
			size := info.Size()
			if size == 0 {
				b, _ := json.Marshal(map[string]any{"path": rel, "lines": 0, "truncated": false, "content": ""})
				return string(b), nil
			}

			var collected []byte
			offset := size
			newlineCount := 0
			maxTailBytes := int64(opts.MaxReadBytes)
			if maxTailBytes < chunkSize {
				maxTailBytes = chunkSize
			}
			// Read backwards until enough lines or maxReadBytes reached.
			for offset > 0 && int64(len(collected)) < maxTailBytes {
				readLen := chunkSize
				if offset < readLen {
					readLen = offset
				}
				offset -= readLen
				buf := make([]byte, readLen)
				n, rerr := f.ReadAt(buf, offset)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return "", rerr
				}
				buf = buf[:n]
				collected = append(buf, collected...)
				newlineCount += bytes.Count(buf, []byte{'\n'})
				// Need wantLines + 1 newlines (accounting for possible trailing newline).
				if newlineCount >= wantLines+1 {
					break
				}
			}

			if isBinarySample(collected[:minInt(len(collected), 512)]) {
				return "", fmt.Errorf("path %q appears to be a binary file", rel)
			}

			// Trim leading partial UTF-8 bytes if we stopped mid-file.
			for len(collected) > 0 && !utf8.RuneStart(collected[0]) {
				collected = collected[1:]
			}

			text := strings.TrimSuffix(string(collected), "\n")
			allLines := strings.Split(text, "\n")
			if len(allLines) > wantLines {
				allLines = allLines[len(allLines)-wantLines:]
			}
			joined := strings.Join(allLines, "\n")
			if joined != "" {
				joined += "\n"
			}
			truncated := false
			if len(joined) > opts.MaxReadBytes {
				joined = TruncateUTF8(joined, opts.MaxReadBytes)
				truncated = true
			}

			b, err := json.Marshal(map[string]any{
				"path":      rel,
				"lines":     len(allLines),
				"truncated": truncated,
				"content":   joined,
			})
			return string(b), err
		},
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// WriteFileTool creates or overwrites a file inside rootDir.
func WriteFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "write_file",
		ToolDesc:     "Create or overwrite a text file inside the workspace directory.",
		IsReadOnly:   false,
		NeedsConfirm: opts.writeRequiresConfirm(),
		Schema: ObjectSchema(map[string]SchemaProp{
			"path":    {Type: "string", Description: "Relative file path inside the workspace"},
			"content": {Type: "string", Description: "Full file content to write"},
		}, "path", "content"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(abs, []byte(in.Content), 0o644); err != nil {
				return "", err
			}
			b, err := json.Marshal(map[string]any{"path": rel, "bytes_written": len(in.Content)})
			return string(b), err
		},
	}
}

// EditFileTool replaces an exact unique target snippet inside a file in rootDir.
func EditFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "edit_file",
		ToolDesc:     "Replace an exact unique target string inside a file within the workspace directory.",
		IsReadOnly:   false,
		NeedsConfirm: opts.writeRequiresConfirm(),
		Schema: ObjectSchema(map[string]SchemaProp{
			"path":        {Type: "string", Description: "Relative file path inside the workspace"},
			"target":      {Type: "string", Description: "Exact existing text to replace (must occur once)"},
			"replacement": {Type: "string", Description: "Replacement text"},
		}, "path", "target", "replacement"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path        string `json:"path"`
				Target      string `json:"target"`
				Replacement string `json:"replacement"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if in.Target == "" {
				return "", errors.New("target must not be empty")
			}
			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			info, err := os.Stat(abs)
			if err != nil {
				return "", err
			}
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("path %q is not a regular file", rel)
			}
			if info.Size() > defaultMaxEditFileSz {
				return "", fmt.Errorf("file %q is %d bytes (exceeds edit limit %d bytes)", rel, info.Size(), defaultMaxEditFileSz)
			}
			f, err := os.Open(abs)
			if err != nil {
				return "", err
			}
			data, err := io.ReadAll(io.LimitReader(f, defaultMaxEditFileSz+1))
			_ = f.Close()
			if err != nil {
				return "", err
			}
			if int64(len(data)) > defaultMaxEditFileSz {
				return "", fmt.Errorf("file %q exceeds edit limit %d bytes", rel, defaultMaxEditFileSz)
			}
			perm := info.Mode().Perm()
			if perm == 0 {
				perm = 0o644
			}
			src := string(data)
			count := strings.Count(src, in.Target)
			if count == 0 {
				return "", fmt.Errorf("target text not found in %q", rel)
			}
			if count > 1 {
				return "", fmt.Errorf("target text matched %d times in %q; provide more surrounding context", count, rel)
			}
			linesBefore := strings.Count(src, "\n") + 1
			updated := strings.Replace(src, in.Target, in.Replacement, 1)
			linesAfter := strings.Count(updated, "\n") + 1
			if err := os.WriteFile(abs, []byte(updated), perm); err != nil {
				return "", err
			}
			diffPreview := buildDiffPreview(in.Target, in.Replacement)
			b, err := json.Marshal(map[string]any{
				"path":         rel,
				"replaced":     1,
				"lines_before": linesBefore,
				"lines_after":  linesAfter,
				"diff_preview": diffPreview,
			})
			return string(b), err
		},
	}
}

func buildDiffPreview(target, replacement string) string {
	var sb strings.Builder
	for _, line := range strings.Split(target, "\n") {
		sb.WriteString("- " + line + "\n")
	}
	for _, line := range strings.Split(replacement, "\n") {
		sb.WriteString("+ " + line + "\n")
	}
	return TruncateUTF8(sb.String(), 2048)
}

// MoveFileTool renames or moves a file or directory strictly inside rootDir.
func MoveFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "move_file",
		ToolDesc:     "Rename or move a file within the workspace directory.",
		IsReadOnly:   false,
		NeedsConfirm: opts.writeRequiresConfirm(),
		Schema: ObjectSchema(map[string]SchemaProp{
			"from": {Type: "string", Description: "Relative source path"},
			"to":   {Type: "string", Description: "Relative destination path"},
		}, "from", "to"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				From string `json:"from"`
				To   string `json:"to"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			absFrom, relFrom, err := resolveActorSafePath(ctx, opts, in.From)
			if err != nil {
				return "", err
			}
			absTo, relTo, err := resolveActorSafePath(ctx, opts, in.To)
			if err != nil {
				return "", err
			}
			if _, err := os.Stat(absFrom); err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(absTo), 0o755); err != nil {
				return "", err
			}
			if err := os.Rename(absFrom, absTo); err != nil {
				return "", err
			}
			b, err := json.Marshal(map[string]any{"from": relFrom, "to": relTo, "moved": true})
			return string(b), err
		},
	}
}

// DeleteFileTool deletes a single file inside rootDir (directories are rejected).
func DeleteFileTool(opts FSOptions) ToolSpec {
	opts.applyDefaults()
	return &FuncTool{
		ToolName:     "delete_file",
		ToolDesc:     "Delete a single file inside the workspace directory (directories are refused).",
		IsReadOnly:   false,
		NeedsConfirm: opts.writeRequiresConfirm(),
		Schema: ObjectSchema(map[string]SchemaProp{
			"path": {Type: "string", Description: "Relative file path inside the workspace"},
		}, "path"),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			abs, rel, err := resolveActorSafePath(ctx, opts, in.Path)
			if err != nil {
				return "", err
			}
			info, err := os.Lstat(abs)
			if err != nil {
				return "", err
			}
			if info.IsDir() {
				return "", fmt.Errorf("fs tool: refusing to delete directory %q", rel)
			}
			if err := os.Remove(abs); err != nil {
				return "", err
			}
			b, err := json.Marshal(map[string]any{"path": rel, "deleted": true})
			return string(b), err
		},
	}
}
