//go:build windows

package browser

import (
	"os/exec"
	"strconv"
)

// Windows: no process groups for GUI apps; taskkill /T kills the
// tree. (Job Objects would be stronger; unverified on real Windows
// for the browser child tree, taskkill is the pragmatic fallback.)
func setProcessGroup(cmd *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = exec.Command("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F").Run()
	_ = cmd.Process.Kill()
}
