// Package exec provides an optional, sandboxed command execution tool (run_cmd) for agentkit.
package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentkit"
)

// DefaultReadOnlyCommands is a conservative allowlist of diagnostic commands.
var DefaultReadOnlyCommands = []string{
	"git", "ls", "cat", "head", "tail", "wc", "pwd", "uname", "date", "df", "ps", "go",
}

// Options configures the sandboxed run_cmd tool.
type Options struct {
	WorkDir         string
	AllowedCommands []string
	Timeout         time.Duration
	MaxOutputBytes  int
	ReadOnly        bool
	RequireConfirm  bool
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
	if len(opts.AllowedCommands) == 0 {
		opts.AllowedCommands = DefaultReadOnlyCommands
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if opts.MaxOutputBytes <= 0 {
		opts.MaxOutputBytes = 16 * 1024
	}

	allowed := make(map[string]bool, len(opts.AllowedCommands))
	for _, c := range opts.AllowedCommands {
		allowed[strings.TrimSpace(c)] = true
	}

	desc := fmt.Sprintf(
		"Run an allowed command inside the workspace directory without a shell. Allowed executables: %s.",
		strings.Join(opts.AllowedCommands, ", "),
	)

	return &agentkit.FuncTool{
		ToolName:     "run_cmd",
		ToolDesc:     desc,
		IsReadOnly:   opts.ReadOnly,
		NeedsConfirm: opts.RequireConfirm,
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"command": {"type": "string", "description": "Executable name from the allowlist (e.g. git, ls, go)"},
				"args": {"type": "array", "items": {"type": "string"}, "description": "Command arguments array (e.g. [\"status\", \"-s\"])"}
			},
			"required": ["command"]
		}`),
		Handler: func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
			var in struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return "", err
			}
			cmdName := strings.TrimSpace(in.Command)
			if cmdName == "" {
				return "", errors.New("run_cmd: command is required")
			}
			if strings.ContainsAny(cmdName, "/\\") || !allowed[cmdName] {
				return "", fmt.Errorf("run_cmd: command %q is not in allowlist (%s)", cmdName, strings.Join(opts.AllowedCommands, ", "))
			}

			if opts.ReadOnly && cmdName == "git" && len(in.Args) > 0 {
				sub := strings.ToLower(in.Args[0])
				switch sub {
				case "status", "log", "diff", "show", "branch", "rev-parse", "ls-files":
				default:
					return "", fmt.Errorf("run_cmd: git subcommand %q is blocked in read-only mode", sub)
				}
			}

			runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
			defer cancel()

			cmd := osexec.CommandContext(runCtx, cmdName, in.Args...)
			if opts.WorkDir != "" {
				absDir, err := filepath.Abs(opts.WorkDir)
				if err != nil {
					return "", err
				}
				cmd.Dir = absDir
			}

			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf

			err := cmd.Run()
			output := buf.String()
			truncated := false
			if len(output) > opts.MaxOutputBytes {
				output = output[:opts.MaxOutputBytes] + "\n...[truncated]"
				truncated = true
			}

			exitCode := 0
			if err != nil {
				var ee *osexec.ExitError
				if errors.As(err, &ee) {
					exitCode = ee.ExitCode()
				} else {
					return "", err
				}
			}

			b, mErr := json.Marshal(map[string]any{
				"command":   cmdName,
				"args":      in.Args,
				"exit_code": exitCode,
				"truncated": truncated,
				"output":    output,
			})
			return string(b), mErr
		},
	}
}
