package storagepool

import (
	"encoding/json"
	"math"
	"os"

	"hydrastream/internal/adapters/secondary/cloudspool"
	"hydrastream/internal/domain"
)

// IsPoolDegraded signals FailoverRepository to mirror writes to Cloud S3 when a disk in a redundant pool fails.
func (m *ArchiveManager) IsPoolDegraded() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.computePoolHealthLocked() != domain.PoolHealthHealthy
}

// SetUsageOverrideForTest overrides a disk's reported UsagePct for deterministic quota/watermark tests.
func (m *ArchiveManager) SetUsageOverrideForTest(diskID string, pct float64) {
	m.mu.Lock()
	if m.usageOverride == nil {
		m.usageOverride = make(map[string]float64)
	}
	if pct < 0 {
		delete(m.usageOverride, diskID)
	} else {
		m.usageOverride[diskID] = pct
	}
	m.refreshDiskStatsLocked()
	m.mu.Unlock()
}

func (m *ArchiveManager) rebuildS3ClientLocked() {
	if m.config.Mode != domain.ArchiveModeInternalS3 && m.config.Mode != domain.ArchiveModeExternalS3 {
		m.s3Client = nil
		return
	}
	cli, err := cloudspool.NewS3SigV4Client(cloudspool.S3Config{
		Endpoint:  m.config.ResolveS3Endpoint(),
		Region:    m.config.S3Region,
		Bucket:    m.config.S3Bucket,
		AccessKey: m.config.S3AccessKey,
		SecretKey: m.config.S3SecretKey,
	})
	if err == nil {
		m.s3Client = cli
	}
}

func (m *ArchiveManager) refreshDiskStatsLocked() {
	allAbovePause := len(m.disks) > 0
	onlineAny := false
	for i := range m.disks {
		d := &m.disks[i]
		fi, statErr := os.Stat(d.Path)
		if statErr != nil || !fi.IsDir() {
			d.Online = false
			continue
		}
		d.Online = true
		onlineAny = true
		tot, used, free, pct, ok := probeFilesystemUsage(d.Path)
		if ok {
			d.TotalBytes, d.UsedBytes, d.FreeBytes, d.UsagePct = tot, used, free, pct
		}
		if ov, has := m.usageOverride[d.ID]; has {
			d.UsagePct = ov
			if d.TotalBytes == 0 {
				d.TotalBytes = 100 * 1024 * 1024 * 1024
			}
			d.UsedBytes = uint64(float64(d.TotalBytes) * (ov / 100.0))
			d.FreeBytes = d.TotalBytes - d.UsedBytes
		}
		d.Watermark = domain.EvaluateDiskWatermark(d.UsagePct, d.MaxUsagePct)
		if d.Enabled && d.UsagePct < m.cleaner.PauseAtPct {
			allAbovePause = false
		}
	}
	m.pausedQuota.Store(onlineAny && allAbovePause)
}

func (m *ArchiveManager) computePoolHealthLocked() domain.PoolHealthState {
	if m.pausedQuota.Load() {
		return domain.PoolHealthCritical
	}
	onlineEnabled := 0
	totalEnabled := 0
	for _, d := range m.disks {
		if d.Enabled {
			totalEnabled++
			if d.Online {
				onlineEnabled++
			}
		}
	}
	switch m.config.Mode {
	case domain.ArchiveModeParity:
		if onlineEnabled < 2 {
			return domain.PoolHealthCritical
		}
		if onlineEnabled < totalEnabled || onlineEnabled < 3 || m.degradedMsg != "" {
			return domain.PoolHealthDegraded
		}
	case domain.ArchiveModeMirror:
		if onlineEnabled == 0 {
			return domain.PoolHealthCritical
		}
		if onlineEnabled < 2 || m.degradedMsg != "" {
			return domain.PoolHealthDegraded
		}
	}
	return domain.PoolHealthHealthy
}

func (m *ArchiveManager) statusLocked() domain.ArchiveStorageStatus {
	var tot, used, free, minDisk uint64
	onlineEnabled := 0
	disksCopy := make([]domain.StorageDisk, len(m.disks))
	copy(disksCopy, m.disks)

	for _, d := range disksCopy {
		if !d.Enabled || !d.Online {
			continue
		}
		onlineEnabled++
		tot += d.TotalBytes
		used += d.UsedBytes
		free += d.FreeBytes
		if minDisk == 0 || (d.TotalBytes > 0 && d.TotalBytes < minDisk) {
			minDisk = d.TotalBytes
		}
	}
	usable := tot
	switch m.config.Mode {
	case domain.ArchiveModeMirror:
		if onlineEnabled >= 2 {
			usable = minDisk
		}
	case domain.ArchiveModeParity:
		if onlineEnabled >= 3 {
			usable = minDisk * uint64(onlineEnabled-1)
		}
	}
	var pct float64
	if tot > 0 {
		pct = math.Round((float64(used)/float64(tot))*1000) / 10
	}
	return domain.ArchiveStorageStatus{
		ActiveMode:         m.config.Mode,
		PoolHealth:         m.computePoolHealthLocked(),
		DegradedReason:     m.degradedMsg,
		PausedByQuota:      m.pausedQuota.Load(),
		MirrorCompatible:   domain.ValidatePoolCompatibility(domain.ArchiveModeMirror, disksCopy, false) == nil,
		ParityCompatible:   domain.ValidatePoolCompatibility(domain.ArchiveModeParity, disksCopy, false) == nil,
		TotalBytes:         tot,
		EffectiveUsable:    usable,
		UsedBytes:          used,
		FreeBytes:          free,
		UsagePct:           pct,
		Disks:              disksCopy,
		Cleaner:            m.cleaner,
		PurgedSegments:     m.purgedCount.Load(),
		HealedParityShards: m.healedShards.Load(),
		LastCleanedAt:      m.lastCleaned,
	}
}

func (m *ArchiveManager) saveStateLocked() error {
	raw, err := json.MarshalIndent(persistedPoolState{Config: m.config, Cleaner: m.cleaner, Disks: m.disks}, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.stateFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, m.stateFile)
}

func (m *ArchiveManager) loadState() error {
	raw, err := os.ReadFile(m.stateFile)
	if err != nil {
		return err
	}
	var st persistedPoolState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	m.config = st.Config
	m.cleaner = st.Cleaner.Normalize()
	m.disks = st.Disks
	return nil
}
