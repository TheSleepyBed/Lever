package obs

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// processRSSBytes returns the resident set size from /proc/self/status
// (VmRSS). If that is unavailable it falls back to runtime MemStats.Sys,
// which overstates RSS (it includes released-but-retained heap) — the
// fallback is a last resort, not the normal path on Linux.
func processRSSBytes() int64 {
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						return kb * 1024
					}
				}
			}
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}
