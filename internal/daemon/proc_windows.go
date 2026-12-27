//go:build windows

package daemon

import "os/exec"

// Windows process-tree cleanup uses Job Objects in internal/tools
// for tool processes; supervised children here are killed directly.
// (Job Object assignment for daemon children is P1-13 territory,
// pending real-machine verification.)
func setProcessGroup(cmd *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
