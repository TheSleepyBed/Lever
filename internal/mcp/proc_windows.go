//go:build windows

package mcp

import "os/exec"

// Windows: Job Object containment lives in internal/tools'
// RunLimited for one-shot commands. For a long-lived MCP stdio
// server we kill the process directly; children it spawned may
// survive — documented limitation until P1-13 real-machine checks.
func prepareCmd(cmd *exec.Cmd) {}

func killTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
