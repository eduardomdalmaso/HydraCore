//go:build windows

package storagepool

import (
	"math"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"hydrastream/internal/domain"
)

func isForbiddenSystemPath(cleanPath string) bool {
	up := strings.ToUpper(filepath.Clean(strings.TrimSpace(cleanPath)))
	return strings.HasPrefix(up, `C:\WINDOWS`) || strings.HasPrefix(up, `C:\PROGRAM FILES`)
}

func probeFilesystemUsage(path string) (total, used, free uint64, usagePct float64, ok bool) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, 0, 0, false
	}
	var freeAvail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &totalBytes, &totalFree); err != nil || totalBytes == 0 {
		return 0, 0, 0, 0, false
	}
	used = totalBytes - totalFree
	usagePct = math.Round((float64(used)/float64(totalBytes))*1000) / 10
	return totalBytes, used, freeAvail, usagePct, true
}

func resolveMountDeviceAndFS(targetPath string) (device, fsType string) {
	vol := filepath.VolumeName(targetPath)
	if vol == "" {
		vol = "win_vol"
	}
	return strings.ToUpper(vol), "ntfs"
}

func discoverMountedCandidates(registeredPaths map[string]bool) []domain.DiskCandidate {
	var out []domain.DiskCandidate
	for c := 'C'; c <= 'Z'; c++ {
		drive := string(c) + `:\`
		if _, err := os.Stat(drive); err != nil {
			continue
		}
		total, _, free, pct, ok := probeFilesystemUsage(drive)
		if !ok || total == 0 {
			continue
		}
		clean := filepath.Clean(drive)
		out = append(out, domain.DiskCandidate{
			MountPath:         clean,
			Device:            string(c) + ":",
			Filesystem:        "ntfs",
			TotalBytes:        total,
			FreeBytes:         free,
			UsagePct:          pct,
			AlreadyRegistered: registeredPaths[clean],
		})
	}
	return out
}
