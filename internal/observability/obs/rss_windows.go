package obs

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processMemoryCounters mirrors Win32 PROCESS_MEMORY_COUNTERS (psapi.h).
// x/sys/windows v0.28 does not wrap GetProcessMemoryInfo, so it is
// called through a lazy psapi.dll proc.
type processMemoryCounters struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

var procGetProcessMemoryInfo = windows.NewLazySystemDLL("psapi.dll").NewProc("GetProcessMemoryInfo")

// processRSSBytes returns the working set size via
// GetProcessMemoryInfo. NOTE: this is the working set, not Private
// Bytes; the resource budget in the design doc is ultimately about
// Private Bytes, so treat this as an approximation on Windows until
// it is measured on a real Windows host (P0 spike, design §16.1/16.2).
// NOT yet verified on real Windows hardware — cross-compiled only.
// Falls back to runtime MemStats.Sys on any error.
func processRSSBytes() int64 {
	if h, err := windows.GetCurrentProcess(); err == nil {
		var counters processMemoryCounters
		counters.CB = uint32(unsafe.Sizeof(counters))
		r1, _, _ := procGetProcessMemoryInfo.Call(
			uintptr(h),
			uintptr(unsafe.Pointer(&counters)),
			uintptr(counters.CB),
		)
		if r1 != 0 && counters.WorkingSetSize > 0 {
			return int64(counters.WorkingSetSize)
		}
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return int64(ms.Sys)
}
