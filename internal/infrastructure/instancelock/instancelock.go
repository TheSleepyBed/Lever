// Package instancelock is the single-instance file lock leaf
// package (M12 step 3): it has nothing to do with workflow state,
// so it no longer lives in infrastructure/state. Zero business
// dependencies; registered as an ADR-0011-style leaf in the
// architecture test. Error strings keep their historical
// "state:" prefix verbatim (logs/tests match on them).
package instancelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// FileName is the lock file name inside the data directory.
const FileName = "instance.lock"

// Acquire takes the single-instance lock for dir
// (scheme 16.3: a second daemon must exit rather than double-write
// SQLite). It uses a real OS file lock (flock on Unix, LockFileEx
// on Windows) held on an open file descriptor for the daemon's
// lifetime: the kernel arbitrates, so concurrent starters cannot
// both win, a crashed owner's lock is released by the kernel (no
// stale-pid guessing, no pid-reuse false positive), and the pid
// written into the file is diagnostic only.
//
// The lock file is deliberately NOT removed on release: unlinking
// it while another starter has it open would let two daemons lock
// two different inodes. The file staying behind is harmless —
// only the kernel lock matters.
func Acquire(dir string) (release func(), err error) {
	if dir == "" {
		return nil, errors.New("state: instance lock dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("state: create lock dir: %w", err)
	}
	path := filepath.Join(dir, FileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("state: open instance lock: %w", err)
	}
	locked, err := tryLockFile(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("state: lock %s: %w", path, err)
	}
	if !locked {
		owner := "unknown"
		if data, rerr := os.ReadFile(path); rerr == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid > 0 {
				owner = strconv.Itoa(pid)
			}
		}
		f.Close()
		return nil, fmt.Errorf(
			"state: another instance (pid %s) already holds %s", owner, path)
	}
	// We hold the kernel lock; record our pid for diagnostics.
	if err := f.Truncate(0); err == nil {
		_, _ = f.Seek(0, 0)
		_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
		_ = f.Sync()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			unlockFile(f)
			f.Close()
		})
	}, nil
}
