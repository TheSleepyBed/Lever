package tools

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"time"
)

// Shell executors (P1-06). A shell is never assumed: each kind is an
// explicit configuration choice, disabled unless enabled, because
// PowerShell / WSL / Git Bash semantics differ and Windows behavior
// is not yet verified on a real machine (P1-13). Shell commands are
// inherently approval-gated (policy L2/L3); this layer only builds
// the argv and runs it under the same containment as structured
// commands.
type ShellKind string

const (
	ShellNone       ShellKind = "none"       // structured argv only
	ShellPowerShell ShellKind = "powershell" // Windows PowerShell 5.1
	ShellPwsh       ShellKind = "pwsh"       // PowerShell 7+
	ShellWSL        ShellKind = "wsl"        // wsl.exe -> bash in a distro
	ShellGitBash    ShellKind = "gitbash"    // Git for Windows bash
	ShellBash       ShellKind = "bash"       // POSIX bash (Linux/macOS)
	ShellSh         ShellKind = "sh"
)

// ShellKinds lists every legal executor kind.
func ShellKinds() []ShellKind {
	return []ShellKind{ShellNone, ShellPowerShell, ShellPwsh, ShellWSL,
		ShellGitBash, ShellBash, ShellSh}
}

func (k ShellKind) Valid() bool {
	for _, v := range ShellKinds() {
		if k == v {
			return true
		}
	}
	return false
}

// ShellConfig configures one shell executor. Enabled=false (default)
// refuses to run: enabling a shell is a deliberate user choice.
type ShellConfig struct {
	Kind    ShellKind
	Enabled bool
	// Program overrides the executable path (e.g. a Git Bash install
	// path). Empty uses the conventional name.
	Program string
	// WSLDistro selects the WSL distribution ("" = default distro).
	WSLDistro string
}

// Validate checks the configuration, including platform sanity.
// Windows-only kinds on other platforms are a configuration error,
// not a silent fallback.
func (c ShellConfig) Validate() error {
	if !c.Kind.Valid() {
		return fmt.Errorf("tools: shell kind %q not in {none, powershell, pwsh, wsl, gitbash, bash, sh}", c.Kind)
	}
	if c.Kind == ShellNone {
		return nil
	}
	switch c.Kind {
	case ShellPowerShell, ShellWSL, ShellGitBash:
		if runtime.GOOS != "windows" && c.Program == "" {
			return fmt.Errorf("tools: shell %q requires Windows (or an explicit program path); current platform is %s", c.Kind, runtime.GOOS)
		}
	}
	if strings.ContainsAny(c.WSLDistro, " \t\r\n\x00;&|") {
		return fmt.Errorf("tools: WSL distro name %q is malformed", c.WSLDistro)
	}
	return nil
}

// Argv builds the structured argv for running script under this shell.
// The script travels as a single argument; no additional quoting is
// invented here.
func (c ShellConfig) Argv(script string) (program string, args []string, err error) {
	if err := c.Validate(); err != nil {
		return "", nil, err
	}
	if c.Kind == ShellNone {
		return "", nil, fmt.Errorf("tools: no shell configured (kind=none); use structured argv")
	}
	if !c.Enabled {
		return "", nil, fmt.Errorf("tools: shell %q is configured but not enabled", c.Kind)
	}
	if strings.TrimSpace(script) == "" {
		return "", nil, fmt.Errorf("tools: shell script is empty")
	}
	if strings.ContainsRune(script, '\x00') {
		return "", nil, fmt.Errorf("tools: shell script contains NUL")
	}
	program = c.Program
	switch c.Kind {
	case ShellPowerShell:
		if program == "" {
			program = "powershell.exe"
		}
		// -NoProfile/-NonInteractive: deterministic, no profile
		// side effects, never blocks on a prompt.
		args = []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script}
	case ShellPwsh:
		if program == "" {
			program = "pwsh"
		}
		args = []string{"-NoProfile", "-NonInteractive", "-Command", script}
	case ShellWSL:
		if program == "" {
			program = "wsl.exe"
		}
		if c.WSLDistro != "" {
			args = append(args, "-d", c.WSLDistro)
		}
		args = append(args, "--", "bash", "-lc", script)
	case ShellGitBash:
		if program == "" {
			program = "bash.exe" // Git for Windows, resolved from its install dir
		}
		args = []string{"-lc", script}
	case ShellBash:
		if program == "" {
			program = "bash"
		}
		args = []string{"-lc", script}
	case ShellSh:
		if program == "" {
			program = "sh"
		}
		args = []string{"-c", script}
	}
	return program, args, nil
}

// ShellExecutor runs scripts through one configured shell under the
// controlled executor's containment (allowed dirs, cleared env,
// tree kill, output cap/spill). The shell program itself must be
// allowlisted in the ControlledExecutor by its resolved name/path.
type ShellExecutor struct {
	Config ShellConfig
	Exec   *ControlledExecutor
}

// Run executes script in dir ("" = workspace).
func (s *ShellExecutor) Run(ctx context.Context, script, dir string, timeout time.Duration) (*CommandResult, error) {
	program, args, err := s.Config.Argv(script)
	if err != nil {
		return nil, err
	}
	if s.Exec == nil {
		return nil, fmt.Errorf("tools: shell executor has no controlled executor")
	}
	return s.Exec.Run(ctx, Command{Program: program, Args: args, Dir: dir, Timeout: timeout})
}
