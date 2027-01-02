//go:build !windows

package browser

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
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

// processCmdline returns the live command line of pid, or an
// error when the process is gone/unreadable. Used only to prove
// a profile occupant is a Lever-launched orphan before cleaning
// it (recovery.go); never to hunt processes by name.
func processCmdline(pid int) (string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		// Non-Linux unix (macOS): fall back to ps for one pid.
		out, perr := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
		if perr != nil || len(out) == 0 {
			return "", err
		}
		return string(out), nil
	}
	return strings.ReplaceAll(string(raw), "\x00", " "), nil
}
