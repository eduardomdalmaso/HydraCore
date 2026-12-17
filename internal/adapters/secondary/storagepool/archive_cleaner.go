package storagepool

import (
	"context"
	"os"
	"sort"
	"strings"
	"time"

	"hydrastream/internal/domain"
)

func stringsEqualFoldContinuous(mode string) bool {
	return mode == "" || strings.EqualFold(mode, "continuous")
}

// UpdateCleaner updates RetentionDays, MaxUsagePct (90%), and PauseAtPct (95%) at runtime.
func (m *ArchiveManager) UpdateCleaner(cfg domain.StorageCleanerConfig) (*domain.ArchiveStorageStatus, error) {
	norm := cfg.Normalize()
	m.mu.Lock()
	m.cleaner = norm
	m.refreshDiskStatsLocked()
	_ = m.saveStateLocked()
	st := m.statusLocked()
	m.mu.Unlock()
	return &st, nil
}

// Start launches the periodic Storage Cleaner and 95% Auto-Pause / Auto-Resume monitor.
func (m *ArchiveManager) Start(parentCtx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ctx, cancel := context.WithCancel(parentCtx)
	m.mu.Lock()
	m.cancel = cancel
	m.mu.Unlock()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, _ = m.RunCleanerOnce(ctx)
			}
		}
	}()
}

// Stop halts background cleaner workers cleanly.
func (m *ArchiveManager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// RunCleanerOnce purges segments older than RetentionDays and enforces MaxUsagePct (90%),
// automatically clearing PausedByQuota when disk usage drops back below 95%.
func (m *ArchiveManager) RunCleanerOnce(_ context.Context) (*domain.ArchiveStorageStatus, error) {
	now := time.Now().UTC()

	m.mu.Lock()
	m.refreshDiskStatsLocked()
	cleanerCfg := m.cleaner
	cutoff := now.Add(-time.Duration(cleanerCfg.RetentionDays) * 24 * time.Hour)

	var all []*indexedFragment
	for _, sm := range m.index {
		for _, rec := range sm {
			all = append(all, rec)
		}
	}
	stBefore := m.statusLocked()
	m.mu.Unlock()

	if !cleanerCfg.Enabled {
		return &stBefore, nil
	}

	sort.Slice(all, func(i, j int) bool {
		return all[i].frag.StartTime.Before(all[j].frag.StartTime)
	})

	var toPurge []*indexedFragment
	var remaining []*indexedFragment

	// 1. Purge expired segments beyond RetentionDays.
	for _, rec := range all {
		if rec.frag.EndTime.Before(cutoff) {
			toPurge = append(toPurge, rec)
		} else {
			remaining = append(remaining, rec)
		}
	}

	// 2. If overall or disk usage exceeds MaxUsagePct (e.g. >= 90% or >= 95% paused), purge oldest FIFO segments.
	overLimit := stBefore.UsagePct > cleanerCfg.MaxUsagePct || stBefore.PausedByQuota
	if overLimit && len(remaining) > 0 {
		var freedBytes int64
		targetFree := int64(0)
		if stBefore.TotalBytes > 0 && stBefore.UsagePct > cleanerCfg.MaxUsagePct {
			excessPct := stBefore.UsagePct - cleanerCfg.MaxUsagePct
			targetFree = int64(float64(stBefore.TotalBytes) * (excessPct / 100.0))
		}
		if targetFree <= 0 {
			targetFree = 1
		}
		for _, rec := range remaining {
			toPurge = append(toPurge, rec)
			freedBytes += rec.frag.FileSizeBytes
			if freedBytes >= targetFree {
				break
			}
		}
	}

	for _, rec := range toPurge {
		for _, p := range rec.paths {
			if p != "" {
				_ = os.Remove(p)
			}
		}
		m.mu.Lock()
		if sm := m.index[rec.frag.StreamID]; sm != nil {
			delete(sm, rec.frag.ID)
		}
		m.mu.Unlock()
		m.purgedCount.Add(1)
	}

	m.mu.Lock()
	m.lastCleaned = &now
	m.refreshDiskStatsLocked()
	stAfter := m.statusLocked()
	m.mu.Unlock()
	return &stAfter, nil
}
