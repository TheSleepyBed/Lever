//go:build windows

package browser

import (
	"os/exec"
	"strconv"
	"strings"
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

// processCmdline returns the live command line of pid via CIM,
// or an error when the process is gone/unreadable. Used only to
// prove a profile occupant is a Lever-launched orphan before
// cleaning it (recovery.go); never to hunt processes by name.
// Unverified on real Windows (no Windows host in CI).
func processCmdline(pid int) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
		"(Get-CimInstance Win32_Process -Filter \"ProcessId="+strconv.Itoa(pid)+"\").CommandLine").Output()
	if err != nil {
		return "", err
	}
	cmdline := strings.TrimSpace(string(out))
	if cmdline == "" {
		return "", exec.ErrNotFound
	}
	return cmdline, nil
}
