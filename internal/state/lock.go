package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// InstanceLockFile is the lock file name inside the data directory.
const InstanceLockFile = "instance.lock"

// AcquireInstanceLock takes the single-instance lock for dir (scheme
// 16.3: a second daemon must exit rather than double-write SQLite). It
// uses O_CREATE|O_EXCL plus a pid file: if the file exists and its pid is
// still alive, acquisition fails; if the pid is dead (or the file is
// unreadable garbage from a crash mid-write), the stale lock is removed
// and acquisition retried once — O_EXCL arbitrates if two starters race
// to reclaim. The returned release func removes the lock file, but only
// if it still holds our pid, and is safe to call more than once.
//
// Known P0 limitation: pid reuse can make a stale lock look alive; the
// error names the pid and path so a human can delete the file.
func AcquireInstanceLock(dir string) (release func(), err error) {
	if dir == "" {
		return nil, errors.New("state: instance lock dir is required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("state: create lock dir: %w", err)
	}
	path := filepath.Join(dir, InstanceLockFile)
	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if _, werr := fmt.Fprintf(f, "%d\n", os.Getpid()); werr != nil {
				f.Close()
				os.Remove(path)
				return nil, fmt.Errorf("state: write instance lock: %w", werr)
			}
			if cerr := f.Close(); cerr != nil {
				os.Remove(path)
				return nil, fmt.Errorf("state: write instance lock: %w", cerr)
			}
			var once sync.Once
			return func() {
				once.Do(func() {
					// Only remove our own lock, never a successor's.
					if data, rerr := os.ReadFile(path); rerr == nil {
						if pid, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && pid == os.Getpid() {
							os.Remove(path)
						}
					}
				})
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("state: create instance lock: %w", err)
		}
		// Lock file exists: alive owner -> fail; stale -> reclaim.
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil, fmt.Errorf("state: read instance lock %s: %w", path, rerr)
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(data)))
		if perr == nil && pid > 0 && processAlive(pid) {
			return nil, fmt.Errorf(
				"state: another instance (pid %d) already holds %s", pid, path)
		}
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return nil, fmt.Errorf("state: remove stale instance lock %s: %w", path, rmErr)
		}
	}
	return nil, fmt.Errorf("state: could not acquire instance lock %s (contended)", path)
}
