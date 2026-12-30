//go:build windows

package gpu

import (
	"math"
	"syscall"
	"unsafe"

	"hydrastream/internal/domain"
)

type memoryStatusEx struct {
	length    uint32
	_         uint32 // memoryLoad
	totalPhys uint64
	availPhys uint64
	_         uint64 // totalPageFile
	_         uint64 // availPageFile
	_         uint64 // totalVirtual
	_         uint64 // availVirtual
	_         uint64 // availExtendedVirtual
}

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procGlobalMemoryStatus = kernel32.NewProc("GlobalMemoryStatusEx")
)

// GetSHMTelemetry returns real host memory statistics on Windows systems.
func GetSHMTelemetry() domain.StorageSHMTelemetry {
	tel := domain.StorageSHMTelemetry{
		MountPoint:       "Windows Memory-Mapped File (%TEMP%)",
		RingBufferStatus: "ONLINE (File-Backed / memmap2)",
		LockFreeMode:     true,
	}

	var ms memoryStatusEx
	ms.length = uint32(unsafe.Sizeof(ms))
	ret, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&ms)))
	if ret != 0 && ms.totalPhys > 0 {
		used := ms.totalPhys - ms.availPhys
		tel.TotalBytes = ms.totalPhys
		tel.FreeBytes = ms.availPhys
		tel.UsedBytes = used
		tel.OccupancyPct = math.Round((float64(used)/float64(ms.totalPhys))*1000.0) / 10.0
	}
	return tel
}
