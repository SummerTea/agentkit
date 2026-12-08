// Package fs provides optional, root-sandboxed filesystem tools for agentkit.
// All path operations enforce strict containment inside RootDir to prevent directory traversal.
package fs

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"agentkit"
)

const (
	defaultMaxReadBytes   = 64 * 1024
	defaultMaxListEntries = 200
	defaultMaxSearchHits  = 80
)

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	".slim":        true,
	"vendor":       true,
}

// ReadOnlyTools returns the sandboxed read-only filesystem toolset rooted at rootDir:
// read_file, list_dir, find_files, and grep_search.
func ReadOnlyTools(rootDir string) []agentkit.Tool {
	return []agentkit.Tool{
		ReadFileTool(rootDir),
		ListDirTool(rootDir),
		FindFilesTool(rootDir),
		GrepSearchTool(rootDir),
	}
}

// WriteTools returns optional mutating filesystem tools (write_file, edit_file) marked
// ReadOnly=false and RequireConfirm=true so V1 safety policies protect them by default.
func WriteTools(rootDir string) []agentkit.Tool {
	return []agentkit.Tool{
		WriteFileTool(rootDir),
		EditFileTool(rootDir),
	}
}

// ReadFileTool reads a text file inside rootDir with optional 1-based start_line / end_line bounds.
func ReadFileTool(rootDir string) agentkit.Tool {
	return agentkit.NewFuncTool(
		"read_file",
		"Read a UTF-8 text file inside the workspace directory, optionally specifying 1-based start_line and end_line.",
		agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"path":       {Type: "string", Description: "Relative path inside the workspace (e.g. go.mod or internal/server/server.go)"},
			"start_line": {Type: "integer", Description: "Optional 1-based starting line number"},
			"end_line":   {Type: "integer", Description: "Optional 1-based ending line number (inclusive)"},
		}, "path"),
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path      string `json:"path"`
				StartLine int    `json:"start_line"`
				EndLine   int    `json:"end_line"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			abs, rel, err := resolveSafePath(rootDir, in.Path)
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

			f, err := os.Open(abs)
			if err != nil {
				return "", err
			}
			defer f.Close()

			start := in.StartLine
			if start <= 0 {
				start = 1
			}
			end := in.EndLine

			var sb strings.Builder
			scanner := bufio.NewScanner(f)
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			lineNo := 0
			totalLines := 0
			truncated := false

			for scanner.Scan() {
				lineNo++
				totalLines = lineNo
				if lineNo < start {
					continue
				}
				if end > 0 && lineNo > end {
					continue
				}
				entry := fmt.Sprintf("%d: %s\n", lineNo, scanner.Text())
				if sb.Len()+len(entry) > defaultMaxReadBytes {
					truncated = true
					break
				}
				sb.WriteString(entry)
			}
			if err := scanner.Err(); err != nil {
				return "", err
			}

			out := map[string]any{
				"path":        rel,
				"total_lines": totalLines,
				"truncated":   truncated,
				"content":     sb.String(),
			}
			b, err := json.Marshal(out)
			return string(b), err
		},
	)
}

// ListDirTool lists files and subdirectories inside a directory within rootDir.
func ListDirTool(rootDir string) agentkit.Tool {
	return agentkit.NewFuncTool(
		"list_dir",
		"List files and subdirectories inside a workspace directory.",
		agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"path": {Type: "string", Description: "Relative directory path (empty or '.' for workspace root)"},
		}),
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(args, &in)
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			abs, rel, err := resolveSafePath(rootDir, in.Path)
			if err != nil {
				return "", err
			}
			entries, err := os.ReadDir(abs)
			if err != nil {
				return "", err
			}

			type item struct {
				Name  string `json:"name"`
				IsDir bool   `json:"is_dir"`
				Size  int64  `json:"size,omitempty"`
			}
			items := make([]item, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() && defaultIgnoredDirs[e.Name()] {
					continue
				}
				it := item{Name: e.Name(), IsDir: e.IsDir()}
				if !e.IsDir() {
					if info, err := e.Info(); err == nil {
						it.Size = info.Size()
					}
				}
				items = append(items, it)
				if len(items) >= defaultMaxListEntries {
					break
				}
			}
			b, err := json.Marshal(map[string]any{
				"path":    rel,
				"entries": items,
				"count":   len(items),
			})
			return string(b), err
		},
	)
}

// FindFilesTool finds files matching a glob pattern (e.g. "*.go") under rootDir.
func FindFilesTool(rootDir string) agentkit.Tool {
	return agentkit.NewFuncTool(
		"find_files",
		"Find files inside the workspace matching a filename glob pattern (e.g. '*.go', '*test*').",
		agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"pattern": {Type: "string", Description: "Filename glob pattern (e.g. '*.go', 'README*')"},
			"path":    {Type: "string", Description: "Optional subdirectory to search in (default '.')"},
		}, "pattern"),
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Pattern string `json:"pattern"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			if strings.TrimSpace(in.Pattern) == "" {
				return "", errors.New("pattern is required")
			}
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			abs, _, err := resolveSafePath(rootDir, in.Path)
			if err != nil {
				return "", err
			}
			absRoot, err := filepath.Abs(rootDir)
			if err != nil {
				return "", err
			}

			var matches []string
			err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if d.IsDir() {
					if defaultIgnoredDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				ok, err := filepath.Match(in.Pattern, d.Name())
				if err != nil {
					return err
				}
				if ok {
					if rel, rerr := filepath.Rel(absRoot, p); rerr == nil {
						matches = append(matches, filepath.ToSlash(rel))
					}
					if len(matches) >= defaultMaxSearchHits {
						return fs.SkipAll
					}
				}
				return nil
			})
			if err != nil && !errors.Is(err, fs.SkipAll) {
				return "", err
			}
			b, err := json.Marshal(map[string]any{
				"pattern": in.Pattern,
				"matches": matches,
				"count":   len(matches),
			})
			return string(b), err
		},
	)
}

// GrepSearchTool searches for a case-insensitive substring across text files under rootDir.
func GrepSearchTool(rootDir string) agentkit.Tool {
	return agentkit.NewFuncTool(
		"grep_search",
		"Search for a text keyword across files inside the workspace and return matching file paths and line numbers.",
		agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"query": {Type: "string", Description: "Text substring to search for (case-insensitive)"},
			"path":  {Type: "string", Description: "Optional subdirectory or file to search within (default '.')"},
		}, "query"),
		func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Query string `json:"query"`
				Path  string `json:"path"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			q := strings.ToLower(strings.TrimSpace(in.Query))
			if q == "" {
				return "", errors.New("query is required")
			}
			if strings.TrimSpace(in.Path) == "" {
				in.Path = "."
			}
			abs, _, err := resolveSafePath(rootDir, in.Path)
			if err != nil {
				return "", err
			}
			absRoot, err := filepath.Abs(rootDir)
			if err != nil {
				return "", err
			}

			type hit struct {
				Path string `json:"path"`
				Line int    `json:"line"`
				Text string `json:"text"`
			}
			var hits []hit

			_ = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if d.IsDir() {
					if defaultIgnoredDirs[d.Name()] {
						return filepath.SkipDir
					}
					return nil
				}
				info, err := d.Info()
				if err != nil || info.Size() > 512*1024 {
					return nil
				}
				f, err := os.Open(p)
				if err != nil {
					return nil
				}
				defer f.Close()

				rel, _ := filepath.Rel(absRoot, p)
				rel = filepath.ToSlash(rel)

				scanner := bufio.NewScanner(f)
				scanner.Buffer(make([]byte, 0, 32*1024), 512*1024)
				lineNo := 0
				for scanner.Scan() {
					lineNo++
					line := scanner.Text()
					if strings.Contains(strings.ToLower(line), q) {
						text := strings.TrimSpace(line)
						if len(text) > 200 {
							text = text[:200] + "…"
						}
						hits = append(hits, hit{Path: rel, Line: lineNo, Text: text})
						if len(hits) >= defaultMaxSearchHits {
							return fs.SkipAll
						}
					}
				}
				return nil
			})

			b, err := json.Marshal(map[string]any{
				"query": in.Query,
				"hits":  hits,
				"count": len(hits),
			})
			return string(b), err
		},
	)
}

// WriteFileTool creates or overwrites a file inside rootDir (marked ReadOnly=false, RequireConfirm=true).
func WriteFileTool(rootDir string) agentkit.Tool {
	return &agentkit.FuncTool{
		ToolName:     "write_file",
		ToolDesc:     "Create or overwrite a text file inside the workspace directory.",
		IsReadOnly:   false,
		NeedsConfirm: true,
		Schema: agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"path":    {Type: "string", Description: "Relative file path inside the workspace"},
			"content": {Type: "string", Description: "Full file content to write"},
		}, "path", "content"),
		Handler: func(_ context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return "", err
			}
			abs, rel, err := resolveSafePath(rootDir, in.Path)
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

// EditFileTool replaces an exact target snippet inside a file in rootDir (ReadOnly=false, RequireConfirm=true).
func EditFileTool(rootDir string) agentkit.Tool {
	return &agentkit.FuncTool{
		ToolName:     "edit_file",
		ToolDesc:     "Replace an exact unique target string inside a file within the workspace directory.",
		IsReadOnly:   false,
		NeedsConfirm: true,
		Schema: agentkit.ObjectSchema(map[string]agentkit.JSONSchemaProperty{
			"path":        {Type: "string", Description: "Relative file path inside the workspace"},
			"target":      {Type: "string", Description: "Exact existing text to replace (must occur once)"},
			"replacement": {Type: "string", Description: "Replacement text"},
		}, "path", "target", "replacement"),
		Handler: func(_ context.Context, args json.RawMessage) (string, error) {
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
			abs, rel, err := resolveSafePath(rootDir, in.Path)
			if err != nil {
				return "", err
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				return "", err
			}
			src := string(data)
			count := strings.Count(src, in.Target)
			if count == 0 {
				return "", fmt.Errorf("target text not found in %q", rel)
			}
			if count > 1 {
				return "", fmt.Errorf("target text matched %d times in %q; provide more surrounding context", count, rel)
			}
			updated := strings.Replace(src, in.Target, in.Replacement, 1)
			if err := os.WriteFile(abs, []byte(updated), 0o644); err != nil {
				return "", err
			}
			b, err := json.Marshal(map[string]any{"path": rel, "replaced": 1})
			return string(b), err
		},
	}
}

func resolveSafePath(rootDir, requested string) (absPath string, relPath string, err error) {
	if strings.TrimSpace(rootDir) == "" {
		return "", "", errors.New("fs tool: root directory is not configured")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", "", err
	}
	cleaned := filepath.Clean(requested)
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
	return candidate, filepath.ToSlash(rel), nil
}
