//go:build windows

package resource

import (
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows collection via GlobalMemoryStatusEx (kernel32) and
// GetProcessMemoryInfo (psapi, same approach as internal/obs).
// x/sys/windows v0.28 wraps neither, so lazy procs are used.
//
// PagefileUsage is the process commit charge, used as the closest
// available Private-Bytes proxy; it is NOT identical to Private Bytes
// and compressed memory is not exposed by these APIs, so
// CompressedBytes stays -1 (unknown). All values need real-Windows
// verification (P1-13) before thresholds are trusted.
type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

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

var (
	procGlobalMemoryStatusEx = windows.NewLazySystemDLL("kernel32.dll").
					NewProc("GlobalMemoryStatusEx")
	procGetProcessMemoryInfo = windows.NewLazySystemDLL("psapi.dll").
					NewProc("GetProcessMemoryInfo")
)

func Collect(diskPath string) (Metrics, error) {
	m := Metrics{At: time.Now().UTC(), TotalBytes: -1, AvailableBytes: -1,
		CommitLimitBytes: -1, CommitUsedBytes: -1, ProcessRSSBytes: -1,
		PrivateBytes: -1, CompressedBytes: -1, CgroupWorkingSetBytes: -1,
		CgroupLimitBytes: -1, DiskFreeBytes: -1,
		DiskTotalBytes: -1, DiskPath: diskPath}
	var st memoryStatusEx
	st.Length = uint32(unsafe.Sizeof(st))
	if r1, _, _ := procGlobalMemoryStatusEx.Call(
		uintptr(unsafe.Pointer(&st))); r1 != 0 {
		m.TotalBytes = int64(st.TotalPhys)
		m.AvailableBytes = int64(st.AvailPhys)
		// TotalPageFile is the commit limit (RAM + pagefile).
		m.CommitLimitBytes = int64(st.TotalPageFile)
		if st.TotalPageFile >= st.AvailPageFile {
			m.CommitUsedBytes = int64(st.TotalPageFile - st.AvailPageFile)
		}
	}
	if h, err := windows.GetCurrentProcess(); err == nil {
		var c processMemoryCounters
		c.CB = uint32(unsafe.Sizeof(c))
		if r1, _, _ := procGetProcessMemoryInfo.Call(uintptr(h),
			uintptr(unsafe.Pointer(&c)), uintptr(c.CB)); r1 != 0 {
			if c.WorkingSetSize > 0 {
				m.ProcessRSSBytes = int64(c.WorkingSetSize)
			}
			if c.PagefileUsage > 0 {
				m.PrivateBytes = int64(c.PagefileUsage) // proxy, see above
			}
		}
	}
	if m.ProcessRSSBytes < 0 {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		m.ProcessRSSBytes = int64(ms.Sys)
	}
	if diskPath != "" {
		p, err := windows.UTF16PtrFromString(diskPath)
		if err == nil {
			var freeAvail, total, free uint64
			if err := windows.GetDiskFreeSpaceEx(p, &freeAvail, &total, &free); err == nil {
				m.DiskTotalBytes = int64(total)
				m.DiskFreeBytes = int64(freeAvail)
			}
		}
	}
	return m, nil
}
