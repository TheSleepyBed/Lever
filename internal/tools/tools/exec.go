package tools

import (
	"context"
	"fmt"
	"lever/internal/infrastructure/env"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ControlledExecutor runs allowlisted programs with structured argv
// (P1-05). There is no shell-string entry point here: a command is a
// program name plus an argument vector, so shell metacharacters in
// arguments are inert data. Shell execution exists only through the
// explicitly configured shell executors (shell.go, P1-06), which are
// approval-gated by policy.
//
// Defenses, in order:
//   - program must be on the allowlist (bare name -> resolved path,
//     or an exact absolute path); path separators / metacharacters in
//     a bare name are rejected;
//   - working directory must be inside an allowed root (symlinks
//     resolved, same confinement as file tools);
//   - environment is cleared, then rebuilt from an allowlist of
//     variable names; secret-looking names are refused even if asked;
//   - self-protection: kill-like programs are denied outright, and
//     any argument naming a protected PID (this process, its parent,
//     configured host/model PIDs) is rejected;
//   - whole-tree kill on timeout/cancel via RunLimitedOpts;
//   - output capped in memory, full output spilled to a file.
type ControlledExecutor struct {
	// AllowedPrograms maps a bare program name to its resolved
	// absolute path ("" = look up in PATH at construction time is
	// NOT done; empty means resolve via PATH on each run but only
	// for this exact name). Absolute-path keys allow that exact path.
	AllowedPrograms map[string]string
	// AllowedDirs are roots the working directory must stay inside.
	// Empty means the workspace only (set via NewControlledExecutor).
	AllowedDirs []string
	// EnvAllowlist names environment variables passed through from
	// the parent environment. Everything else is cleared.
	EnvAllowlist []string
	// OutputDir receives spill files for truncated output. Empty
	// disables spilling (output is still capped).
	OutputDir string
	// MaxOutput caps in-memory output; <=0 means MaxOutputBytes.
	MaxOutput int
	// ProtectedPIDs are never valid kill targets. This process and
	// its parent are always protected.
	ProtectedPIDs []int
	// DefaultTimeout applies when a command sets none.
	DefaultTimeout time.Duration

	workspace string
}

// Command is one structured invocation.
type Command struct {
	Program string
	Args    []string
	Dir     string            // workspace-relative or absolute inside an allowed root; "" = workspace
	Env     map[string]string // extra vars; names must be allowlisted
	Timeout time.Duration
}

// CommandResult is the outcome plus accounting.
type CommandResult struct {
	Output     string
	ExitCode   int
	TotalBytes int64
	Truncated  bool
	SpillPath  string
	Program    string // resolved program path actually run
}

// deniedPrograms can kill/stop the host or the model; never allowlisted
// into existence by accident — they are refused even if configured.
var deniedPrograms = map[string]bool{
	"kill": true, "killall": true, "pkill": true, "taskkill": true,
	"shutdown": true, "reboot": true, "poweroff": true, "halt": true,
	"stop-process": true, "wmic": true,
}

// NewControlledExecutor binds the executor to a workspace root.
func NewControlledExecutor(workspace string, cfg ControlledExecutor) (*ControlledExecutor, error) {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, fmt.Errorf("tools: workspace %q: %w", workspace, err)
	}
	cfg.workspace = real
	if len(cfg.AllowedDirs) == 0 {
		cfg.AllowedDirs = []string{real}
	} else {
		for i, d := range cfg.AllowedDirs {
			rd, err := filepath.EvalSymlinks(d)
			if err != nil {
				return nil, fmt.Errorf("tools: allowed dir %q: %w", d, err)
			}
			cfg.AllowedDirs[i] = rd
		}
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = DefaultRunTimeout
	}
	return &cfg, nil
}

// Validate checks a command without running it (preview/approval UI).
func (e *ControlledExecutor) Validate(cmd Command) (resolved string, dir string, err error) {
	resolved, err = e.resolveProgram(cmd.Program)
	if err != nil {
		return "", "", err
	}
	if err := e.checkArgs(cmd); err != nil {
		return "", "", err
	}
	dir, err = e.resolveDir(cmd.Dir)
	if err != nil {
		return "", "", err
	}
	if _, err := e.buildEnv(cmd.Env); err != nil {
		return "", "", err
	}
	return resolved, dir, nil
}

// Run validates then executes the command under containment.
func (e *ControlledExecutor) Run(ctx context.Context, cmd Command) (*CommandResult, error) {
	resolved, dir, err := e.Validate(cmd)
	if err != nil {
		return nil, err
	}
	env, err := e.buildEnv(cmd.Env)
	if err != nil {
		return nil, err
	}
	timeout := cmd.Timeout
	if timeout <= 0 {
		timeout = e.DefaultTimeout
	}
	spill := ""
	if e.OutputDir != "" {
		if err := os.MkdirAll(e.OutputDir, 0o700); err == nil {
			spill = filepath.Join(e.OutputDir,
				fmt.Sprintf("cmd-%d.log", time.Now().UnixNano()))
		}
	}
	res, runErr := RunLimitedOpts(ctx, RunOptions{
		Name: resolved, Args: cmd.Args, Dir: dir, Timeout: timeout,
		Env: env, MaxOutput: e.MaxOutput, SpillPath: spill,
	})
	out := &CommandResult{
		Output: res.Output, ExitCode: res.ExitCode,
		TotalBytes: res.TotalBytes, Truncated: res.Truncated,
		SpillPath: res.SpillPath, Program: resolved,
	}
	// A spill file that captured nothing extra is noise; remove it
	// when output was not truncated.
	if spill != "" && !res.Truncated {
		_ = os.Remove(spill)
		out.SpillPath = ""
	}
	return out, runErr
}

func (e *ControlledExecutor) resolveProgram(program string) (string, error) {
	if program == "" {
		return "", fmt.Errorf("tools: program is required")
	}
	if strings.ContainsRune(program, '\x00') {
		return "", fmt.Errorf("tools: program contains NUL")
	}
	base := strings.ToLower(filepath.Base(program))
	base = strings.TrimSuffix(strings.TrimSuffix(base, ".exe"), ".bat")
	if deniedPrograms[base] {
		return "", fmt.Errorf("tools: program %q is on the self-protection denylist", program)
	}
	// Exact absolute path allowlist entry.
	if filepath.IsAbs(program) || isWindowsAbs(program) {
		if _, ok := e.AllowedPrograms[program]; ok {
			return program, nil
		}
		return "", fmt.Errorf("tools: program path %q is not allowlisted", program)
	}
	// Bare names only: no separators, no shell metacharacters.
	if strings.ContainsAny(program, `/\;&|<>$`+"`"+`"' `+"\t\r\n") {
		return "", fmt.Errorf("tools: program %q must be a bare allowlisted name", program)
	}
	path, ok := e.AllowedPrograms[program]
	if !ok {
		return "", fmt.Errorf("tools: program %q is not allowlisted", program)
	}
	if path != "" {
		return path, nil
	}
	return program, nil // PATH lookup of this exact name only
}

func (e *ControlledExecutor) checkArgs(cmd Command) error {
	protected := map[string]bool{
		strconv.Itoa(os.Getpid()):  true,
		strconv.Itoa(os.Getppid()): true,
	}
	for _, pid := range e.ProtectedPIDs {
		if pid > 0 {
			protected[strconv.Itoa(pid)] = true
		}
	}
	for _, arg := range cmd.Args {
		if strings.ContainsRune(arg, '\x00') {
			return fmt.Errorf("tools: argument contains NUL")
		}
		// Self-protection: an argument that is exactly a protected
		// PID (kill target shape) is refused for every program.
		if protected[strings.TrimSpace(arg)] {
			return fmt.Errorf("tools: argument %q names a protected process (self-protection)", arg)
		}
	}
	return nil
}

func (e *ControlledExecutor) resolveDir(dir string) (string, error) {
	if dir == "" {
		return e.workspace, nil
	}
	if strings.ContainsRune(dir, '\x00') {
		return "", fmt.Errorf("tools: dir contains NUL")
	}
	abs := dir
	if !filepath.IsAbs(abs) {
		if isWindowsAbs(abs) {
			return "", fmt.Errorf("tools: dir %q escapes allowed roots", dir)
		}
		abs = filepath.Join(e.workspace, filepath.Clean(dir))
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("tools: dir %q: %w", dir, err)
	}
	for _, root := range e.AllowedDirs {
		if within(root, real) {
			return real, nil
		}
	}
	return "", fmt.Errorf("tools: dir %q is outside allowed roots", dir)
}

// secretEnvPattern refuses credential-bearing variable names even if a
// caller allowlists them by mistake.
func isSecretEnvName(name string) bool {
	upper := strings.ToUpper(name)
	for _, frag := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "COOKIE", "SESSION", "PRIVATE"} {
		if strings.Contains(upper, frag) {
			return true
		}
	}
	return false
}

// buildEnv clears the environment and rebuilds it from the allowlist:
// parent values for allowlisted names, overridden by cmd.Env entries
// whose names are also allowlisted. Nothing else leaks to the child.
func (e *ControlledExecutor) buildEnv(extra map[string]string) ([]string, error) {
	allowed := map[string]bool{}
	for _, name := range e.EnvAllowlist {
		allowed[name] = true
	}
	childEnv := []string{} // non-nil: exact environment, never inherit-all
	seen := map[string]bool{}
	for _, name := range e.EnvAllowlist {
		if isSecretEnvName(name) {
			return nil, fmt.Errorf("tools: env var %q looks like a secret and is refused", name)
		}
		if v, ok := env.Lookup(name); ok {
			childEnv = append(childEnv, name+"="+v)
			seen[name] = true
		}
	}
	for name, v := range extra {
		if !allowed[name] {
			return nil, fmt.Errorf("tools: env var %q is not allowlisted", name)
		}
		if isSecretEnvName(name) {
			return nil, fmt.Errorf("tools: env var %q looks like a secret and is refused", name)
		}
		if strings.ContainsAny(name, "=\x00") || strings.ContainsRune(v, '\x00') {
			return nil, fmt.Errorf("tools: env var %q is malformed", name)
		}
		if seen[name] {
			// Replace the inherited value.
			for i, kv := range childEnv {
				if strings.HasPrefix(kv, name+"=") {
					childEnv[i] = name + "=" + v
				}
			}
		} else {
			childEnv = append(childEnv, name+"="+v)
			seen[name] = true
		}
	}
	return childEnv, nil
}
