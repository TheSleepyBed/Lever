//go:build unix

package acp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// R04-08 (Unix): killTree kills the whole process group, not
// just the direct child — a grandchild must not survive.
func TestStartContainedKillTreeKillsGrandchild(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	cmd := exec.Command("sh", "-c",
		"sleep 30 & echo $! > "+pidFile+"; wait")
	contained, err := startContained(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer contained.cleanup()
	var gpid int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			gpid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if gpid > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if gpid <= 0 {
		t.Fatal("grandchild pid not recorded")
	}
	if err := contained.killTree(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if err := syscall.Kill(gpid, 0); err != nil {
			return // grandchild dead
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(gpid, syscall.SIGKILL)
	t.Fatalf("grandchild %d survived killTree", gpid)
}
