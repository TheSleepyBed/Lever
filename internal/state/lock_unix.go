//go:build !windows

package state

import (
	"errors"
	"os"
	"syscall"
)

// processAlive reports whether pid exists. Signal 0 performs the
// permission/existence check without delivering a signal; EPERM means the
// process exists but belongs to another user.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM) || errors.Is(err, os.ErrPermission)
}
