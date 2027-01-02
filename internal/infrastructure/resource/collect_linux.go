//go:build linux

package resource

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Collect reads /proc/meminfo + /proc/self/status and statfs(diskPath).
func Collect(diskPath string) (Metrics, error) {
	m := Metrics{At: time.Now().UTC(), TotalBytes: -1, AvailableBytes: -1,
		CommitLimitBytes: -1, CommitUsedBytes: -1, ProcessRSSBytes: -1,
		PrivateBytes: -1, CompressedBytes: -1,
		CgroupWorkingSetBytes: -1, CgroupLimitBytes: -1, DiskFreeBytes: -1,
		DiskTotalBytes: -1, DiskPath: diskPath}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			kb, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				continue
			}
			switch fields[0] {
			case "MemTotal:":
				m.TotalBytes = kb * 1024
			case "MemAvailable:":
				m.AvailableBytes = kb * 1024
			case "CommitLimit:":
				m.CommitLimitBytes = kb * 1024
			case "Committed_AS:":
				m.CommitUsedBytes = kb * 1024
			}
		}
	}
	if raw, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						m.ProcessRSSBytes = kb * 1024
					}
				}
			}
		}
	}
	if m.ProcessRSSBytes < 0 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		m.ProcessRSSBytes = int64(ms.Sys)
	}
	if ws, limit, ok := collectCgroup("/sys/fs/cgroup", selfCgroupPath()); ok {
		m.CgroupWorkingSetBytes, m.CgroupLimitBytes = ws, limit
	}
	if diskPath != "" {
		var st unix.Statfs_t
		if err := unix.Statfs(diskPath, &st); err == nil {
			m.DiskTotalBytes = int64(st.Blocks) * int64(st.Bsize)
			m.DiskFreeBytes = int64(st.Bavail) * int64(st.Bsize)
		}
	}
	return m, nil
}

// selfCgroupPath returns this process's cgroup v2 path relative
// to the unified mount (the "0::" line of /proc/self/cgroup),
// or "" when unavailable (cgroup v1 / no proc).
func selfCgroupPath() string {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}

// collectCgroup reads cgroup v2 memory accounting from the
// process's own cgroup up through every ancestor: at each level
// working_set = memory.current - inactive_file (memory.stat),
// the Docker/K8s definition (inactive page cache is reclaimable
// and must not count as pressure). The reported pair is the
// level whose finite memory.max binds tightest (highest
// working_set/max ratio), because an ancestor limit OOM-kills
// just as surely as the leaf's. With no finite limit anywhere,
// the leaf working set is reported with limit -1 (informational,
// never gates). ok=false when the memory controller exposes
// nothing readable (absent controller, v1 hierarchy).
func collectCgroup(root, selfPath string) (workingSet, limit int64, ok bool) {
	if selfPath == "" {
		selfPath = "/"
	}
	dir := filepath.Join(root, selfPath)
	bestRatio := -1.0
	leafWS := int64(-1)
	for {
		ws, hasWS := cgroupWorkingSet(dir)
		if leafWS < 0 && hasWS {
			leafWS = ws
		}
		if hasWS {
			if max, finite := cgroupMemoryMax(dir); finite && max > 0 {
				if ratio := float64(ws) / float64(max); ratio > bestRatio {
					bestRatio, workingSet, limit, ok = ratio, ws, max, true
				}
			}
		}
		if dir == root {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir || !strings.HasPrefix(parent, root) {
			break
		}
		dir = parent
	}
	if ok {
		return workingSet, limit, true
	}
	if leafWS >= 0 {
		return leafWS, -1, true
	}
	return -1, -1, false
}

func cgroupWorkingSet(dir string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, false
	}
	current, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || current < 0 {
		return 0, false
	}
	inactive := int64(0)
	if stat, err := os.ReadFile(filepath.Join(dir, "memory.stat")); err == nil {
		for _, line := range strings.Split(string(stat), "\n") {
			if rest, found := strings.CutPrefix(line, "inactive_file "); found {
				if n, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil && n > 0 {
					inactive = n
				}
			}
		}
	}
	if ws := current - inactive; ws > 0 {
		return ws, true
	}
	return 0, true
}

// cgroupMemoryMax parses memory.max: a byte count, or "max"
// (unlimited) / unreadable -> finite=false.
func cgroupMemoryMax(dir string) (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return 0, false
	}
	text := strings.TrimSpace(string(raw))
	if text == "max" || text == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
