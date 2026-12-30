//go:build unix

package daemon

import (
	"fmt"
	"os/exec"
	"syscall"
	"time"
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
	// Graceful first (supervised children), escalate to SIGKILL
	// if the tree ignores SIGTERM.
	_ = syscall.Kill(-p.pid, syscall.SIGTERM)
	go func(pid int) {
		time.Sleep(2 * time.Second)
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}(p.pid)
	return nil
}

func (p *unixProc) cleanup() {}
