//go:build !windows

package storagepool

import (
	"math"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"hydrastream/internal/domain"
)

var allowedRealFS = map[string]bool{
	"ext4": true, "ext3": true, "xfs": true, "btrfs": true, "zfs": true,
	"ntfs": true, "vfat": true, "exfat": true, "fuseblk": true,
	"nfs": true, "nfs4": true, "cifs": true, "smb3": true,
}

var blockedSystemPaths = map[string]bool{
	"/": true, "/etc": true, "/boot": true, "/proc": true, "/sys": true,
	"/dev": true, "/usr": true, "/bin": true, "/sbin": true, "/lib": true, "/lib64": true,
}

func isForbiddenSystemPath(cleanPath string) bool {
	p := filepath.Clean(strings.TrimSpace(cleanPath))
	if blockedSystemPaths[p] {
		return true
	}
	for _, prefix := range []string{"/etc/", "/proc/", "/sys/", "/dev/", "/boot/"} {
		if strings.HasPrefix(p+"/", prefix) && !strings.HasPrefix(p, "/dev/shm") {
			return true
		}
	}
	return false
}

func probeFilesystemUsage(path string) (total, used, free uint64, usagePct float64, ok bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil || st.Blocks == 0 {
		return 0, 0, 0, 0, false
	}
	bsize := uint64(st.Bsize)
	total = st.Blocks * bsize
	free = st.Bavail * bsize
	if total >= st.Bfree*bsize {
		used = total - (st.Bfree * bsize)
	}
	if total > 0 {
		usagePct = math.Round((float64(used)/float64(total))*1000) / 10
	}
	return total, used, free, usagePct, true
}

func resolveMountDeviceAndFS(targetPath string) (device, fsType string) {
	abs, err := filepath.Abs(targetPath)
	if err != nil {
		abs = filepath.Clean(targetPath)
	}
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", ""
	}
	bestLen := -1
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		dev, mnt, fs := fields[0], fields[1], fields[2]
		if abs == mnt || strings.HasPrefix(abs, strings.TrimRight(mnt, "/")+"/") || mnt == "/" {
			if len(mnt) > bestLen {
				bestLen = len(mnt)
				device = dev
				fsType = fs
			}
		}
	}
	return device, fsType
}

func discoverMountedCandidates(registeredPaths map[string]bool) []domain.DiskCandidate {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	seenMounts := make(map[string]bool)
	var out []domain.DiskCandidate

	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		dev, mnt, fs := fields[0], fields[1], strings.ToLower(fields[2])
		if !allowedRealFS[fs] || seenMounts[mnt] || isForbiddenSystemPath(mnt) {
			continue
		}
		seenMounts[mnt] = true
		total, _, free, pct, ok := probeFilesystemUsage(mnt)
		if !ok || total == 0 {
			continue
		}
		cleanMnt := filepath.Clean(mnt)
		out = append(out, domain.DiskCandidate{
			MountPath:         cleanMnt,
			Device:            dev,
			Filesystem:        fs,
			TotalBytes:        total,
			FreeBytes:         free,
			UsagePct:          pct,
			AlreadyRegistered: registeredPaths[cleanMnt],
		})
	}
	return out
}
