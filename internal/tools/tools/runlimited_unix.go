//go:build unix

package tools

import (
	"fmt"
	"os/exec"
	"syscall"
)

// Unix containment: the child becomes a process-group leader
// (Setpgid), and killTree SIGKILLs the whole group (-pid), which
// reaches grandchildren that stayed in the group. A descendant that
// calls setsid escapes — documented in the package doc.
type unixProc struct{ pid int }

func startContained(cmd *exec.Cmd) (platformProc, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("tools: RunLimited: start %s: %w", cmd.Path, err)
	}
	return &unixProc{pid: cmd.Process.Pid}, nil
}

func (p *unixProc) killTree() error {
	// Negative pid = whole process group.
	if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil {
		// Group may already be gone; fall back to the leader.
		return syscall.Kill(p.pid, syscall.SIGKILL)
	}
	return nil
}

func (p *unixProc) cleanup() {}
