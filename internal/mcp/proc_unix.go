//go:build unix

package mcp

import (
	"fmt"
	"os/exec"
	"syscall"
)

// procContainment is the OS handle that lets us kill a started
// process AND its descendants (R04-08): a process group on Unix,
// a Job Object on Windows. cleanup releases OS handles after the
// process exited (on Windows closing the job also kills survivors).
type procContainment interface {
	killTree() error
	cleanup()
}

type unixProc struct{ pid int }

// startContained starts cmd in its own process group so killTree
// can signal the whole tree (-pid), reaching grandchildren that
// stayed in the group (a descendant calling setsid escapes —
// documented limitation, same as internal/tools RunLimited).
func startContained(cmd *exec.Cmd) (procContainment, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	return &unixProc{pid: cmd.Process.Pid}, nil
}

func (p *unixProc) killTree() error {
	if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil {
		return syscall.Kill(p.pid, syscall.SIGKILL)
	}
	return nil
}

func (p *unixProc) cleanup() {}
