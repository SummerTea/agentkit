// Package exec provides optional, sandboxed command (run_cmd) and controlled shell (run_shell) tools for agentkit.
package exec

import (
	"time"

	"github.com/SummerTea/agentkit"
	"github.com/SummerTea/agentkit/internal/builtin"
)

// DefaultReadOnlyCommands is a conservative allowlist of diagnostic commands.
var DefaultReadOnlyCommands = builtin.DefaultReadOnlyCommands

// Options configures the sandboxed run_cmd tool.
type Options struct {
	WorkDir         string
	AllowedCommands []string
	Timeout         time.Duration
	MaxOutputBytes  int
	ReadOnly        bool
	RequireConfirm  bool
}

// ShellOptions configures the controlled run_shell tool.
type ShellOptions struct {
	WorkDir        string
	Shell          string
	Timeout        time.Duration
	MaxOutputBytes int
	RequireConfirm *bool
	DenyPatterns   []string
}

// ReadOnlyCmdTool returns a run_cmd tool restricted to DefaultReadOnlyCommands (or custom allowlist).
func ReadOnlyCmdTool(workDir string, allowedCommands ...string) agentkit.Tool {
	if len(allowedCommands) == 0 {
		allowedCommands = DefaultReadOnlyCommands
	}
	return RunCmdTool(Options{
		WorkDir:         workDir,
		AllowedCommands: allowedCommands,
		Timeout:         10 * time.Second,
		MaxOutputBytes:  16 * 1024,
		ReadOnly:        true,
		RequireConfirm:  false,
	})
}

// RunCmdTool constructs a sandboxed command execution tool with direct argv execution (no shell injection).
func RunCmdTool(opts Options) agentkit.Tool {
	reqConfirm := opts.RequireConfirm
	return builtin.RunCmdTool(builtin.ExecOptions{
		WorkDir:         opts.WorkDir,
		AllowedCommands: opts.AllowedCommands,
		Timeout:         opts.Timeout,
		MaxOutputBytes:  opts.MaxOutputBytes,
		ReadOnly:        opts.ReadOnly,
		RequireConfirm:  &reqConfirm,
	})
}

// RunShellTool constructs a controlled shell tool (`/bin/sh -c`) with denylist, scrubbed env, and timeout.
func RunShellTool(opts ShellOptions) agentkit.Tool {
	return builtin.RunShellTool(builtin.ExecOptions{
		WorkDir:             opts.WorkDir,
		Shell:               opts.Shell,
		Timeout:             opts.Timeout,
		MaxOutputBytes:      opts.MaxOutputBytes,
		EnableShell:         true,
		ShellRequireConfirm: opts.RequireConfirm,
		ShellDenyPatterns:   opts.DenyPatterns,
	})
}
