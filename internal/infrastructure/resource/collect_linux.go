//go:build linux

package resource

import (
	"os"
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
		PrivateBytes: -1, CompressedBytes: -1, DiskFreeBytes: -1,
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
	if diskPath != "" {
		var st unix.Statfs_t
		if err := unix.Statfs(diskPath, &st); err == nil {
			m.DiskTotalBytes = int64(st.Blocks) * int64(st.Bsize)
			m.DiskFreeBytes = int64(st.Bavail) * int64(st.Bsize)
		}
	}
	return m, nil
}
