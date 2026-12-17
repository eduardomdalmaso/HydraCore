package domain

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// ArchiveMode defines how a Recording Server stores video segments (chosen explicitly via API).
type ArchiveMode string

const (
	ArchiveModeJBOD       ArchiveMode = "jbod_spillover" // 1+ disks: Hot -> Warm sequential spillover
	ArchiveModeMirror     ArchiveMode = "mirror"         // 2+ compatible disks: 1:1 mirrored segments
	ArchiveModeParity     ArchiveMode = "parity"         // 3+ compatible disks: N-1 data + 1 XOR parity shard
	ArchiveModeInternalS3 ArchiveMode = "internal_s3"    // Internal S3 bucket (default port 19000)
	ArchiveModeExternalS3 ArchiveMode = "external_s3"    // External / Cloud S3 bucket
)

// DiskRole classifies local physical drives into high-speed NVMe or capacity HDD tiers.
type DiskRole string

const (
	DiskRoleHot  DiskRole = "hot"
	DiskRoleWarm DiskRole = "warm"
)

// WatermarkState reflects real-time disk occupancy thresholds.
type WatermarkState string

const (
	WatermarkNormal         WatermarkState = "normal"          // < 80%
	WatermarkWarning        WatermarkState = "warning"         // 80% - max_usage_pct
	WatermarkSpillover      WatermarkState = "spillover"       // >= max_usage_pct (default 90%)
	WatermarkCircuitBreaker WatermarkState = "circuit_breaker" // >= 95% (continuous paused; motion/events only)
	WatermarkHardLock       WatermarkState = "hard_lock"       // >= 98% (hard write lock)
)

// PoolHealthState reports redundancy and operational health of a Recording Server's storage pool.
type PoolHealthState string

const (
	PoolHealthHealthy  PoolHealthState = "healthy"
	PoolHealthDegraded PoolHealthState = "degraded"
	PoolHealthCritical PoolHealthState = "critical"
)

var (
	ErrNoWritableStorageDisk = errors.New("no writable storage disk available below safety watermark")
	ErrStoragePausedByQuota  = errors.New("storage quota >= 95%: continuous recording paused until space is freed")
	ErrIncompatiblePoolDisks = errors.New("selected disks do not meet redundancy compatibility requirements")
)

// StorageDisk represents a registered physical disk mount on a Recording Server.
type StorageDisk struct {
	ID          string         `json:"id"`
	Path        string         `json:"path"`
	Device      string         `json:"device,omitempty"`
	Role        DiskRole       `json:"role"`
	Filesystem  string         `json:"filesystem,omitempty"`
	MaxUsagePct float64        `json:"max_usage_pct"`
	Enabled     bool           `json:"enabled"`
	Online      bool           `json:"online"`
	TotalBytes  uint64         `json:"total_bytes"`
	UsedBytes   uint64         `json:"used_bytes"`
	FreeBytes   uint64         `json:"free_bytes"`
	UsagePct    float64        `json:"usage_pct"`
	Watermark   WatermarkState `json:"watermark"`
	AddedAt     time.Time      `json:"added_at"`
}

// DiskCandidate represents a mounted host partition discovered on the Recording Server.
type DiskCandidate struct {
	MountPath         string  `json:"mount_path"`
	Device            string  `json:"device"`
	Filesystem        string  `json:"filesystem"`
	TotalBytes        uint64  `json:"total_bytes"`
	FreeBytes         uint64  `json:"free_bytes"`
	UsagePct          float64 `json:"usage_pct"`
	AlreadyRegistered bool    `json:"already_registered"`
}

// StorageCleanerConfig defines automatic retention purge and the 95% Auto-Pause/Auto-Resume threshold.
type StorageCleanerConfig struct {
	Enabled       bool    `json:"enabled"`
	RetentionDays int     `json:"retention_days"`
	MaxUsagePct   float64 `json:"max_usage_pct"` // Default 90.0 (keep >= 10% free)
	PauseAtPct    float64 `json:"pause_at_pct"`  // Default 95.0 (Auto-Pause / Auto-Resume)
}

// DefaultStorageCleanerConfig returns VEZHA/VMS standard retention and quota thresholds.
func DefaultStorageCleanerConfig() StorageCleanerConfig {
	return StorageCleanerConfig{
		Enabled:       true,
		RetentionDays: 30,
		MaxUsagePct:   90.0,
		PauseAtPct:    95.0,
	}
}

// Normalize ensures StorageCleanerConfig boundaries are safe and deterministic.
func (c StorageCleanerConfig) Normalize() StorageCleanerConfig {
	if c.RetentionDays <= 0 {
		c.RetentionDays = 30
	}
	if c.MaxUsagePct <= 0 || c.MaxUsagePct > 98 {
		c.MaxUsagePct = 90.0
	}
	if c.PauseAtPct <= 0 || c.PauseAtPct > 99 {
		c.PauseAtPct = 95.0
	}
	if c.MaxUsagePct > c.PauseAtPct {
		c.MaxUsagePct = c.PauseAtPct - 5.0
	}
	return c
}

// ArchiveStorageConfig holds the user-selected storage mode and optional S3 credentials.
type ArchiveStorageConfig struct {
	Mode            ArchiveMode `json:"mode"`
	StrictSizeCheck bool        `json:"strict_size_check"`
	S3Endpoint      string      `json:"s3_endpoint,omitempty"`
	S3Host          string      `json:"s3_host,omitempty"`
	S3Port          int         `json:"s3_port,omitempty"`
	S3UseTLS        bool        `json:"s3_use_tls"`
	S3Region        string      `json:"s3_region,omitempty"`
	S3Bucket        string      `json:"s3_bucket,omitempty"`
	S3AccessKey     string      `json:"s3_access_key,omitempty"`
	S3SecretKey     string      `json:"s3_secret_key,omitempty"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

// ResolveS3Endpoint returns the effective HTTP(S) S3 base URL for internal_s3 (:19000) or external_s3.
func (c ArchiveStorageConfig) ResolveS3Endpoint() string {
	if ep := strings.TrimSpace(c.S3Endpoint); ep != "" {
		return strings.TrimRight(ep, "/")
	}
	host := strings.TrimSpace(c.S3Host)
	if host == "" {
		return ""
	}
	port := c.S3Port
	if port <= 0 {
		if c.Mode == ArchiveModeInternalS3 {
			port = 19000
		} else if c.S3UseTLS {
			port = 443
		} else {
			port = 9000
		}
	}
	scheme := "http"
	if c.S3UseTLS {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, host, port)
}

// ArchiveStorageStatus summarizes live capacity, redundancy health, and cleaner metrics of a Recording Server.
type ArchiveStorageStatus struct {
	ActiveMode         ArchiveMode          `json:"active_mode"`
	PoolHealth         PoolHealthState      `json:"pool_health"`
	DegradedReason     string               `json:"degraded_reason,omitempty"`
	PausedByQuota      bool                 `json:"paused_by_quota"`
	MirrorCompatible   bool                 `json:"mirror_compatible"`
	ParityCompatible   bool                 `json:"parity_compatible"`
	TotalBytes         uint64               `json:"total_bytes"`
	EffectiveUsable    uint64               `json:"effective_usable_bytes"`
	UsedBytes          uint64               `json:"used_bytes"`
	FreeBytes          uint64               `json:"free_bytes"`
	UsagePct           float64              `json:"usage_pct"`
	Disks              []StorageDisk        `json:"disks"`
	Cleaner            StorageCleanerConfig `json:"cleaner"`
	PurgedSegments     uint64               `json:"purged_segments"`
	HealedParityShards uint64               `json:"healed_parity_shards"`
	LastCleanedAt      *time.Time           `json:"last_cleaned_at,omitempty"`
}

// DiscoveredRecordingServer holds LAN 40400/UDP auto-discovery metadata for a Recording Server.
type DiscoveredRecordingServer struct {
	NodeID        string   `json:"node_id"`
	Role          NodeRole `json:"role"`
	Hostname      string   `json:"hostname"`
	OS            string   `json:"os"`
	IP            string   `json:"ip"`
	ExternalIP    string   `json:"external_ip,omitempty"`
	HTTPPort      int      `json:"http_port"`
	LiveViewPort  int      `json:"live_view_port"`
	RTSPRelayPort int      `json:"rtsp_relay_port"`
	NATSURL       string   `json:"nats_url,omitempty"`
	NATSConnected bool     `json:"nats_connected"`
	ActiveStreams int      `json:"active_streams"`
	LoadScore     float64  `json:"load_score"`
}

// EvaluateDiskWatermark classifies a disk's usage percentage into its operational safety state.
func EvaluateDiskWatermark(usagePct, maxUsagePct float64) WatermarkState {
	if maxUsagePct <= 0 || maxUsagePct > 95 {
		maxUsagePct = 90.0
	}
	switch {
	case usagePct >= 98.0:
		return WatermarkHardLock
	case usagePct >= 95.0:
		return WatermarkCircuitBreaker
	case usagePct >= maxUsagePct:
		return WatermarkSpillover
	case usagePct >= 80.0:
		return WatermarkWarning
	default:
		return WatermarkNormal
	}
}

// ValidatePoolCompatibility checks whether enabled disks satisfy Mirror (>=2) or Parity (>=3) rules.
func ValidatePoolCompatibility(mode ArchiveMode, disks []StorageDisk, strictSize bool) error {
	switch mode {
	case ArchiveModeJBOD, "":
		if len(disks) == 0 {
			return fmt.Errorf("%w: at least 1 disk is required", ErrIncompatiblePoolDisks)
		}
		return nil
	case ArchiveModeInternalS3, ArchiveModeExternalS3:
		return nil
	case ArchiveModeMirror, ArchiveModeParity:
		minDisks := 2
		if mode == ArchiveModeParity {
			minDisks = 3
		}
		var enabled []StorageDisk
		seenDevices := make(map[string]string)
		seenPaths := make(map[string]bool)
		for _, d := range disks {
			if !d.Enabled {
				continue
			}
			cleanP := strings.TrimRight(strings.TrimSpace(d.Path), "/\\")
			if seenPaths[cleanP] {
				return fmt.Errorf("%w: duplicate disk path %q", ErrIncompatiblePoolDisks, d.Path)
			}
			seenPaths[cleanP] = true
			if dev := strings.TrimSpace(d.Device); dev != "" {
				if prevID, dup := seenDevices[dev]; dup {
					return fmt.Errorf("%w: disks %q and %q share physical device %q", ErrIncompatiblePoolDisks, prevID, d.ID, dev)
				}
				seenDevices[dev] = d.ID
			}
			enabled = append(enabled, d)
		}
		if len(enabled) < minDisks {
			return fmt.Errorf("%w: mode %q requires at least %d enabled disks (have %d)", ErrIncompatiblePoolDisks, mode, minDisks, len(enabled))
		}
		if strictSize {
			var minCap, maxCap uint64
			for _, d := range enabled {
				if d.TotalBytes == 0 {
					continue
				}
				if minCap == 0 || d.TotalBytes < minCap {
					minCap = d.TotalBytes
				}
				if d.TotalBytes > maxCap {
					maxCap = d.TotalBytes
				}
			}
			if minCap > 0 && maxCap > 0 {
				spread := float64(maxCap-minCap) / float64(maxCap)
				if spread > 0.25 {
					return fmt.Errorf("%w: disk size variance %.1f%% exceeds 25%% strict parity tolerance", ErrIncompatiblePoolDisks, spread*100)
				}
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported archive mode %q", mode)
	}
}

// SelectWritableDisk chooses the optimal disk for JBOD/Spillover (Hot < maxUsagePct -> Warm -> Event emergency).
func SelectWritableDisk(disks []StorageDisk, recordingMode string, pauseAtPct float64) (StorageDisk, error) {
	if pauseAtPct <= 0 {
		pauseAtPct = 95.0
	}
	isContinuous := strings.EqualFold(recordingMode, "continuous") || recordingMode == ""

	var hotHealthy, warmHealthy, emergency []StorageDisk
	sawQuotaPause := false

	for _, d := range disks {
		if !d.Enabled || !d.Online {
			continue
		}
		maxPct := d.MaxUsagePct
		if maxPct <= 0 {
			maxPct = 90.0
		}
		if d.UsagePct >= 98.0 {
			continue
		}
		if d.UsagePct >= pauseAtPct {
			sawQuotaPause = true
			if !isContinuous {
				emergency = append(emergency, d)
			}
			continue
		}
		if d.UsagePct < maxPct {
			if d.Role == DiskRoleWarm {
				warmHealthy = append(warmHealthy, d)
			} else {
				hotHealthy = append(hotHealthy, d)
			}
		} else {
			emergency = append(emergency, d)
		}
	}

	pickLeastUsed := func(list []StorageDisk) StorageDisk {
		sort.SliceStable(list, func(i, j int) bool {
			if math.Abs(list[i].UsagePct-list[j].UsagePct) > 0.1 {
				return list[i].UsagePct < list[j].UsagePct
			}
			return list[i].FreeBytes > list[j].FreeBytes
		})
		return list[0]
	}

	if len(hotHealthy) > 0 {
		return pickLeastUsed(hotHealthy), nil
	}
	if len(warmHealthy) > 0 {
		return pickLeastUsed(warmHealthy), nil
	}
	if len(emergency) > 0 {
		return pickLeastUsed(emergency), nil
	}
	if sawQuotaPause && isContinuous {
		return StorageDisk{}, ErrStoragePausedByQuota
	}
	return StorageDisk{}, ErrNoWritableStorageDisk
}
