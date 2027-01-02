//go:build !linux && !windows

package resource

import (
	"runtime"
	"time"
)

// Collect on unsupported platforms: process RSS approximation only,
// everything else unknown (-1) so the gate never fabricates a tier.
func Collect(diskPath string) (Metrics, error) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return Metrics{At: time.Now().UTC(), TotalBytes: -1, AvailableBytes: -1,
		CommitLimitBytes: -1, CommitUsedBytes: -1,
		ProcessRSSBytes: int64(ms.Sys), PrivateBytes: -1,
		CompressedBytes: -1, CgroupWorkingSetBytes: -1,
		CgroupLimitBytes: -1, DiskFreeBytes: -1, DiskTotalBytes: -1,
		DiskPath: diskPath}, nil
}
