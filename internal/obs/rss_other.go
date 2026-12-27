//go:build !linux && !windows

package obs

import "runtime"

// processRSSBytes on platforms without a dedicated implementation
// falls back to runtime MemStats.Sys, which overstates true RSS.
// Linux and Windows (the P0 targets) have real implementations.
func processRSSBytes() int64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}
