//go:build !windows

package browser

import (
	"os/exec"
	"syscall"
)

// Own process group so idle-close/shutdown kills the whole browser
// tree (zygote, GPU, renderer children), not just the launcher.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// Negative pid = whole process group.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}
