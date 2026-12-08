// Package fs provides optional, root-sandboxed filesystem and image tools for agentkit.
// All path operations enforce strict symlink-safe containment inside RootDir.
package fs

import (
	"context"
	"encoding/json"

	"github.com/SummerTea/agentkit"
	"github.com/SummerTea/agentkit/internal/builtin"
)

type multimodalAdapter struct {
	spec builtin.MultimodalToolSpec
}

func (m *multimodalAdapter) Name() string                      { return m.spec.Name() }
func (m *multimodalAdapter) Description() string               { return m.spec.Description() }
func (m *multimodalAdapter) ParametersSchema() json.RawMessage { return m.spec.ParametersSchema() }
func (m *multimodalAdapter) ReadOnly() bool                    { return m.spec.ReadOnly() }
func (m *multimodalAdapter) RequireConfirm() bool              { return m.spec.RequireConfirm() }
func (m *multimodalAdapter) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return m.spec.Execute(ctx, args)
}
func (m *multimodalAdapter) ExecuteMultimodal(ctx context.Context, args json.RawMessage) (*agentkit.ToolOutput, error) {
	out, err := m.spec.ExecuteMultimodal(ctx, args)
	if err != nil || out == nil {
		return nil, err
	}
	res := &agentkit.ToolOutput{
		Text:   out.Text,
		Images: make([]agentkit.ToolImage, len(out.Images)),
	}
	for i, img := range out.Images {
		res.Images[i] = agentkit.ToolImage{
			Path:      img.Path,
			MimeType:  img.MimeType,
			Base64:    img.Base64,
			URL:       img.URL,
			Width:     img.Width,
			Height:    img.Height,
			SizeBytes: img.SizeBytes,
		}
	}
	return res, nil
}

func wrapSpec(spec builtin.ToolSpec) agentkit.Tool {
	if mt, ok := spec.(builtin.MultimodalToolSpec); ok {
		return &multimodalAdapter{spec: mt}
	}
	return spec
}

func wrapAll(specs []builtin.ToolSpec) []agentkit.Tool {
	out := make([]agentkit.Tool, len(specs))
	for i, s := range specs {
		out[i] = wrapSpec(s)
	}
	return out
}

// ReadOnlyTools returns the 7 sandboxed read-only filesystem tools rooted at rootDir:
// read_file, read_image, list_dir, find_files, grep_search, stat_file, and tail_file.
func ReadOnlyTools(rootDir string) []agentkit.Tool {
	return wrapAll(builtin.FSReadOnlyTools(builtin.FSOptions{RootDir: rootDir}))
}

// WriteTools returns optional mutating filesystem tools (write_file, edit_file, move_file, delete_file)
// marked ReadOnly=false and RequireConfirm=true by default.
func WriteTools(rootDir string) []agentkit.Tool {
	return wrapAll(builtin.FSWriteTools(builtin.FSOptions{RootDir: rootDir, AllowWrite: true}))
}

// ReadFileTool reads a text file inside rootDir with optional 1-based start_line / end_line bounds.
func ReadFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.ReadFileTool(builtin.FSOptions{RootDir: rootDir}))
}

// ReadImageTool reads a PNG, JPEG, GIF, or WebP image inside rootDir as a MultimodalTool.
func ReadImageTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.ReadImageTool(builtin.FSOptions{RootDir: rootDir}))
}

// ListDirTool lists files and subdirectories inside a directory within rootDir.
func ListDirTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.ListDirTool(builtin.FSOptions{RootDir: rootDir}))
}

// FindFilesTool finds files matching a filename or path glob (including **) under rootDir.
func FindFilesTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.FindFilesTool(builtin.FSOptions{RootDir: rootDir}))
}

// GrepSearchTool searches across text files under rootDir with substring or regex mode.
func GrepSearchTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.GrepSearchTool(builtin.FSOptions{RootDir: rootDir}))
}

// StatFileTool inspects metadata of a workspace path.
func StatFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.StatFileTool(builtin.FSOptions{RootDir: rootDir}))
}

// TailFileTool reads the trailing lines of a workspace text or log file.
func TailFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.TailFileTool(builtin.FSOptions{RootDir: rootDir}))
}

// WriteFileTool creates or overwrites a file inside rootDir.
func WriteFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.WriteFileTool(builtin.FSOptions{RootDir: rootDir, AllowWrite: true}))
}

// EditFileTool replaces an exact target snippet inside a file in rootDir.
func EditFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.EditFileTool(builtin.FSOptions{RootDir: rootDir, AllowWrite: true}))
}

// MoveFileTool renames or moves a file inside rootDir.
func MoveFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.MoveFileTool(builtin.FSOptions{RootDir: rootDir, AllowWrite: true}))
}

// DeleteFileTool deletes a single file inside rootDir.
func DeleteFileTool(rootDir string) agentkit.Tool {
	return wrapSpec(builtin.DeleteFileTool(builtin.FSOptions{RootDir: rootDir, AllowWrite: true}))
}
