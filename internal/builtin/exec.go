package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// limitedBuffer caps captured subprocess output in memory while draining excess bytes
// so noisy commands neither exhaust host RAM nor stall on a full pipe.
type limitedBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       []byte
	truncated bool
}

func newLimitedBuffer(limit int) *limitedBuffer {
	return &limitedBuffer{limit: limit}
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		if len(p) > 0 {
			b.truncated = true
		}
		return len(p), nil
	}
	rem := b.limit - len(b.buf)
	if rem > 0 {
		if len(p) <= rem {
			b.buf = append(b.buf, p...)
			return len(p), nil
		}
		b.buf = append(b.buf, p[:rem]...)
	}
	if len(p) > rem {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) Result() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return string(b.buf), false
	}
	return TruncateUTF8(string(b.buf), b.limit), true
}

// DefaultReadOnlyCommands is a conservative allowlist of diagnostic commands.
var DefaultReadOnlyCommands = []string{
	"git", "ls", "cat", "head", "tail", "wc", "pwd", "uname", "date", "df", "ps", "go",
}

var defaultShellDenyPatterns = []string{
	"rm -rf /",
	"rm -fr /",
	"rm -rf /*",
	"mkfs",
	"dd if=",
	":(){",
	"shutdown",
	"reboot",
	"halt",
	"poweroff",
	"chmod -r 777 /",
	"> /dev/sd",
	"> /dev/nvme",
	"curl|sh",
	"wget|sh",
}

var sensitiveEnvSubstrings = []string{
	"API_KEY",
	"SECRET",
	"TOKEN",
	"PASSWORD",
	"PASSWD",
	"PRIVATE_KEY",
	"DSN",
	"CREDENTIAL",
	"AUTH",
}

// ExecOptions configures the sandboxed run_cmd and optional run_shell tools.
type ExecOptions struct {
	WorkDir             string
	UploadDir           string
	AllowedCommands     []string
	Timeout             time.Duration
	MaxOutputBytes      int
	ReadOnly            bool
	RequireConfirm      *bool
	EnableShell         bool
	Shell               string
	ShellRequireConfirm *bool
	ShellDenyPatterns   []string
}

func (o *ExecOptions) applyDefaults() {
	if len(o.AllowedCommands) == 0 {
		o.AllowedCommands = DefaultReadOnlyCommands
	}
	if o.Timeout <= 0 {
		o.Timeout = 30 * time.Second
	}
	if o.MaxOutputBytes <= 0 {
		o.MaxOutputBytes = 32 * 1024
	}
	if strings.TrimSpace(o.Shell) == "" {
		o.Shell = "/bin/sh"
	}
}

func (o ExecOptions) cmdRequiresConfirm() bool {
	if o.RequireConfirm != nil {
		return *o.RequireConfirm
	}
	return !o.ReadOnly
}

func (o ExecOptions) shellRequiresConfirm() bool {
	if o.ShellRequireConfirm != nil {
		return *o.ShellRequireConfirm
	}
	return true
}

// ScrubbedEnv returns os.Environ() with secret-bearing environment variables removed.
func ScrubbedEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if isSensitiveEnvKey(upper) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isSensitiveEnvKey(upperKey string) bool {
	for _, marker := range sensitiveEnvSubstrings {
		if strings.Contains(upperKey, marker) {
			return true
		}
	}
	return false
}

// RunCmdTool constructs a sandboxed argv execution tool (no shell injection).
func RunCmdTool(opts ExecOptions) ToolSpec {
	opts.applyDefaults()
	allowed := make(map[string]bool, len(opts.AllowedCommands))
	for _, c := range opts.AllowedCommands {
		if c = strings.TrimSpace(c); c != "" {
			allowed[c] = true
		}
	}
	defaultReadOnly := make(map[string]bool, len(DefaultReadOnlyCommands))
	for _, c := range DefaultReadOnlyCommands {
		defaultReadOnly[c] = true
	}

	desc := fmt.Sprintf(
		"Run an allowed command inside the workspace directory without a shell. Allowed executables: %s.",
		strings.Join(opts.AllowedCommands, ", "),
	)

	return &FuncTool{
		ToolName:     "run_cmd",
		ToolDesc:     desc,
		IsReadOnly:   opts.ReadOnly,
		NeedsConfirm: opts.cmdRequiresConfirm(),
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"command": {"type": "string", "description": "Executable name from the allowlist (e.g. git, ls, go)"},
				"args": {"type": "array", "items": {"type": "string"}, "description": "Command arguments array (e.g. [\"status\", \"-s\"])"}
			},
			"required": ["command"]
		}`),
		AutoApproveExempt: func(rawArgs json.RawMessage) (bool, string) {
			var in struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return false, ""
			}
			cmdName := strings.TrimSpace(in.Command)
			if cmdName == "" || strings.ContainsAny(cmdName, "/\\") || !allowed[cmdName] || !defaultReadOnly[cmdName] {
				return false, ""
			}
			if err := validateReadOnlyCmdArgsInDir(cmdName, opts.WorkDir, in.Args); err != nil {
				return false, ""
			}
			return true, fmt.Sprintf("read-only %s command exempt from sidecar judge", cmdName)
		},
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

			if opts.ReadOnly {
				if err := validateReadOnlyCmdArgsForActor(ctx, cmdName, opts.WorkDir, opts.UploadDir, in.Args); err != nil {
					return "", err
				}
			}

			runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
			defer cancel()

			cmd := osexec.Command(cmdName, in.Args...)
			if opts.WorkDir != "" {
				absDir, err := filepath.Abs(opts.WorkDir)
				if err != nil {
					return "", err
				}
				cmd.Dir = absDir
			}
			cmd.Env = ScrubbedEnv()

			buf := newLimitedBuffer(opts.MaxOutputBytes)
			cmd.Stdout = buf
			cmd.Stderr = buf

			start := time.Now()
			err := runCommandWithProcessGroup(runCtx, cmd)
			durMs := time.Since(start).Milliseconds()

			output, truncated := buf.Result()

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
				"command":     cmdName,
				"args":        in.Args,
				"exit_code":   exitCode,
				"duration_ms": durMs,
				"truncated":   truncated,
				"output":      output,
			})
			return string(b), mErr
		},
	}
}

func validateReadOnlyCmdArgs(cmdName string, args []string) error {
	return validateReadOnlyCmdArgsInDir(cmdName, "", args)
}

func validateReadOnlyCmdArgsInDir(cmdName, workDir string, args []string) error {
	return validateReadOnlyCmdArgsForActor(context.Background(), cmdName, workDir, "", args)
}

func validateReadOnlyCmdArgsForActor(ctx context.Context, cmdName, workDir, uploadDir string, args []string) error {
	switch cmdName {
	case "git":
		if len(args) == 0 {
			return nil
		}
		sub := strings.ToLower(strings.TrimSpace(args[0]))
		switch sub {
		case "status", "rev-parse", "ls-files", "describe":
			return nil
		case "log", "diff", "show":
			for _, a := range args[1:] {
				la := strings.ToLower(strings.TrimSpace(a))
				if la == "--ext-diff" || la == "--output" || strings.HasPrefix(la, "--output=") {
					return fmt.Errorf("run_cmd: git %s flag %q is blocked in read-only mode", sub, a)
				}
			}
			return nil
		case "branch":
			return validateReadOnlyGitListCmd("branch", args[1:],
				[]string{"-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy", "-f", "--force", "--set-upstream-to", "-u", "--unset-upstream", "--edit-description", "--create-reflog"},
				[]string{"-l", "--list", "-a", "--all", "-r", "--remotes", "-v", "--verbose", "-vv", "--show-current", "--contains", "--no-contains", "--merged", "--no-merged", "--points-at"},
			)
		case "tag":
			return validateReadOnlyGitListCmd("tag", args[1:],
				[]string{"-a", "--annotate", "-s", "--sign", "-u", "--local-user", "-d", "--delete", "-f", "--force", "-m", "-F", "--file", "--create-reflog"},
				[]string{"-l", "--list", "--contains", "--no-contains", "--merged", "--no-merged", "--points-at"},
			)
		default:
			return fmt.Errorf("run_cmd: git subcommand %q is blocked in read-only mode", sub)
		}
	case "go":
		if len(args) == 0 {
			return errors.New("run_cmd: go requires a read-only subcommand (version, env, list, doc, vet)")
		}
		sub := strings.ToLower(strings.TrimSpace(args[0]))
		switch sub {
		case "version", "env", "list", "doc", "vet":
			return nil
		default:
			return fmt.Errorf("run_cmd: go subcommand %q is blocked in read-only mode", sub)
		}
	case "ls", "cat", "head", "tail", "wc":
		baseDir := strings.TrimSpace(workDir)
		if baseDir == "" {
			baseDir, _ = os.Getwd()
		}
		afterDoubleDash := false
		for _, arg := range args {
			if !afterDoubleDash && arg == "--" {
				afterDoubleDash = true
				continue
			}
			check := arg
			if !afterDoubleDash && strings.HasPrefix(arg, "-") {
				if _, val, ok := strings.Cut(arg, "="); ok {
					check = val
				} else {
					continue
				}
			}
			if check == "" {
				continue
			}
			if filepath.IsAbs(check) || strings.HasPrefix(check, "/") || strings.HasPrefix(check, "~") || strings.Contains(check, "..") {
				return fmt.Errorf("run_cmd: path argument %q escapes workspace in read-only mode", arg)
			}
			if baseDir != "" {
				if _, _, err := resolveActorSafePath(ctx, FSOptions{RootDir: baseDir, UploadDir: uploadDir}, check); err != nil {
					return fmt.Errorf("run_cmd: path argument %q is not allowed in read-only mode: %w", arg, err)
				}
			}
		}
	}
	return nil
}

func validateReadOnlyGitListCmd(sub string, rest, blockedFlags, listFlags []string) error {
	hasListMode := false
	takesFilterValue := false
	for _, raw := range rest {
		a := strings.TrimSpace(raw)
		if a == "" {
			continue
		}
		if takesFilterValue {
			takesFilterValue = false
			continue
		}
		flagName, _, _ := strings.Cut(a, "=")
		for _, bf := range blockedFlags {
			if a == bf || flagName == bf || (strings.HasPrefix(bf, "-") && len(bf) == 2 && strings.HasPrefix(a, bf) && !strings.HasPrefix(a, "--")) {
				return fmt.Errorf("run_cmd: git %s flag %q is blocked in read-only mode", sub, a)
			}
		}
		if strings.HasPrefix(a, "-") {
			for _, lf := range listFlags {
				if a == lf || flagName == lf {
					hasListMode = true
					if (lf == "-l" || lf == "--list" || lf == "--contains" || lf == "--no-contains" || lf == "--merged" || lf == "--no-merged" || lf == "--points-at") && !strings.Contains(a, "=") {
						takesFilterValue = true
					}
					break
				}
			}
			continue
		}
		if !hasListMode {
			return fmt.Errorf("run_cmd: git %s with positional argument %q is blocked in read-only mode (use --list)", sub, a)
		}
	}
	return nil
}

// RunShellTool constructs a controlled shell execution tool (`/bin/sh -c`) with
// denylist filtering, scrubbed environment, and process-group timeout termination.
func RunShellTool(opts ExecOptions) ToolSpec {
	opts.applyDefaults()
	denyPatterns := make([]string, 0, len(defaultShellDenyPatterns)+len(opts.ShellDenyPatterns))
	denyPatterns = append(denyPatterns, defaultShellDenyPatterns...)
	for _, p := range opts.ShellDenyPatterns {
		if p = strings.TrimSpace(p); p != "" {
			denyPatterns = append(denyPatterns, p)
		}
	}

	return &FuncTool{
		ToolName:     "run_shell",
		ToolDesc:     "Execute a shell script inside the workspace directory (supports pipes and redirects; protected by denylist, scrubbed env, and timeout).",
		IsReadOnly:   false,
		NeedsConfirm: opts.shellRequiresConfirm(),
		Schema: ObjectSchema(map[string]SchemaProp{
			"script": {Type: "string", Description: "Shell command or pipeline to execute via sh -c inside the workspace"},
		}, "script"),
		Handler: func(ctx context.Context, rawArgs json.RawMessage) (string, error) {
			var in struct {
				Script string `json:"script"`
			}
			if err := json.Unmarshal(rawArgs, &in); err != nil {
				return "", err
			}
			script := strings.TrimSpace(in.Script)
			if script == "" {
				return "", errors.New("run_shell: script is required")
			}
			if pat := matchShellDenyPattern(script, denyPatterns); pat != "" {
				return "", fmt.Errorf("run_shell: script blocked by safety policy (matched %q)", pat)
			}

			runCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
			defer cancel()

			cmd := osexec.Command(opts.Shell, "-c", script)
			if opts.WorkDir != "" {
				absDir, err := filepath.Abs(opts.WorkDir)
				if err != nil {
					return "", err
				}
				cmd.Dir = absDir
			}
			cmd.Env = ScrubbedEnv()

			buf := newLimitedBuffer(opts.MaxOutputBytes)
			cmd.Stdout = buf
			cmd.Stderr = buf

			start := time.Now()
			err := runCommandWithProcessGroup(runCtx, cmd)
			durMs := time.Since(start).Milliseconds()

			output, truncated := buf.Result()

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
				"shell":       opts.Shell,
				"script":      script,
				"exit_code":   exitCode,
				"duration_ms": durMs,
				"truncated":   truncated,
				"output":      output,
			})
			return string(b), mErr
		},
	}
}

func matchShellDenyPattern(script string, patterns []string) string {
	// Normalize multiple whitespace to single spaces and lowercase for reliable matching.
	collapsed := strings.ToLower(strings.Join(strings.Fields(script), " "))
	noPipeSpace := strings.ReplaceAll(collapsed, " | ", "|")
	for _, pat := range patterns {
		lp := strings.ToLower(strings.TrimSpace(pat))
		if lp == "" {
			continue
		}
		if strings.Contains(collapsed, lp) || strings.Contains(noPipeSpace, lp) {
			return pat
		}
	}
	return ""
}
