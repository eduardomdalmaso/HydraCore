package storagepool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"hydrastream/internal/domain"
)

func (m *ArchiveManager) triggerAsyncHeal() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		_, _ = m.HealDegradedShards(ctx)
	}()
}

// HealDegradedShards scans parity segments missing 1 shard and rebuilds the missing shard via XOR
// onto the corresponding active/replacement disk with low-I/O throttling between segments.
func (m *ArchiveManager) HealDegradedShards(ctx context.Context) (int, error) {
	m.mu.Lock()
	m.refreshDiskStatsLocked()
	onlineDisks := make([]domain.StorageDisk, 0, len(m.disks))
	for _, d := range m.disks {
		if d.Enabled && d.Online {
			onlineDisks = append(onlineDisks, d)
		}
	}
	var parityRecords []*indexedFragment
	for _, sm := range m.index {
		for _, rec := range sm {
			if rec.mode == domain.ArchiveModeParity {
				parityRecords = append(parityRecords, rec)
			}
		}
	}
	m.mu.Unlock()

	if len(onlineDisks) < 3 {
		return 0, nil
	}

	healed := 0
	unhealed := 0
	for _, rec := range parityRecords {
		if ctx.Err() != nil {
			break
		}
		if len(rec.paths) < 3 || len(onlineDisks) < len(rec.paths) {
			continue
		}
		shards := make([][]byte, len(rec.paths))
		missingCount := 0
		for i, p := range rec.paths {
			if p != "" {
				if b, err := os.ReadFile(p); err == nil {
					shards[i] = b
					continue
				}
			}
			missingCount++
		}
		if missingCount == 0 {
			continue
		}
		if missingCount > 1 {
			unhealed++
			continue
		}

		missingIdx, rebuilt, err := domain.ReconstructMissingShard(shards)
		if err != nil || missingIdx < 0 {
			unhealed++
			continue
		}

		targetDisk := m.pickReplacementDiskForSlot(rec, missingIdx, onlineDisks)
		dir := filepath.Join(targetDisk.Path, rec.frag.StreamID)
		if err := os.MkdirAll(dir, 0755); err != nil {
			unhealed++
			continue
		}
		newShardPath := filepath.Join(dir, fmt.Sprintf("%s.shard_%d", rec.frag.ID, missingIdx))
		if err := os.WriteFile(newShardPath, rebuilt, 0644); err != nil {
			unhealed++
			continue
		}

		m.mu.Lock()
		rec.paths[missingIdx] = newShardPath
		if missingIdx < len(rec.diskIDs) {
			rec.diskIDs[missingIdx] = targetDisk.ID
		}
		m.mu.Unlock()

		m.healedShards.Add(1)
		healed++

		select {
		case <-ctx.Done():
			return healed, ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}

	if unhealed == 0 && len(onlineDisks) >= 3 {
		m.clearDegradedReason()
	}
	return healed, nil
}

func (m *ArchiveManager) pickReplacementDiskForSlot(rec *indexedFragment, missingIdx int, onlineDisks []domain.StorageDisk) domain.StorageDisk {
	usedByOtherShards := make(map[string]bool, len(rec.diskIDs))
	for i, id := range rec.diskIDs {
		if i != missingIdx && id != "" {
			usedByOtherShards[id] = true
		}
	}
	for _, d := range onlineDisks {
		if !usedByOtherShards[d.ID] {
			return d
		}
	}
	return onlineDisks[missingIdx%len(onlineDisks)]
}

func (m *ArchiveManager) healthyWritableDisks(recordingMode string, pauseAt float64) []domain.StorageDisk {
	isContinuous := stringsEqualFoldContinuous(recordingMode)
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []domain.StorageDisk
	for _, d := range m.disks {
		if !d.Enabled || !d.Online || d.UsagePct >= 98.0 {
			continue
		}
		if isContinuous && d.UsagePct >= pauseAt {
			continue
		}
		out = append(out, d)
	}
	return out
}

func (m *ArchiveManager) setDegradedReason(msg string) {
	m.mu.Lock()
	changed := m.degradedMsg != msg
	m.degradedMsg = msg
	m.mu.Unlock()
	if changed {
		m.emitAlert(domain.LogLevelCritical, msg)
	}
}

func (m *ArchiveManager) clearDegradedReason() {
	m.mu.Lock()
	m.degradedMsg = ""
	m.mu.Unlock()
}
