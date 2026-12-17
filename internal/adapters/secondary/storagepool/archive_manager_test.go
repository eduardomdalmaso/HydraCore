package storagepool

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hydrastream/internal/domain"
)

func TestParity3AMDiskCrashDegradationCloudFlagAndSelfHealingRebuild(t *testing.T) {
	root := t.TempDir()
	d1 := filepath.Join(root, "disk1")
	d2 := filepath.Join(root, "disk2")
	d3 := filepath.Join(root, "disk3")

	var alerts []string
	mgr, err := NewArchiveManager(d1, func(_ domain.LogLevel, msg string) {
		alerts = append(alerts, msg)
	})
	if err != nil {
		t.Fatalf("NewArchiveManager failed: %v", err)
	}
	// Tag default disk with distinct simulated device ID so TempDir subdirs pass physical device check.
	mgr.mu.Lock()
	mgr.disks[0].Device = "sim-dev-1"
	mgr.mu.Unlock()

	if _, err := mgr.AddDisk(domain.StorageDisk{ID: "disk_2", Path: d2, Device: "sim-dev-2", Role: domain.DiskRoleWarm}); err != nil {
		t.Fatalf("AddDisk d2 failed: %v", err)
	}
	if _, err := mgr.AddDisk(domain.StorageDisk{ID: "disk_3", Path: d3, Device: "sim-dev-3", Role: domain.DiskRoleWarm}); err != nil {
		t.Fatalf("AddDisk d3 failed: %v", err)
	}

	// User activates XOR Parity via API config!
	st, err := mgr.UpdateConfig(domain.ArchiveStorageConfig{Mode: domain.ArchiveModeParity})
	if err != nil {
		t.Fatalf("UpdateConfig(parity) failed: %v", err)
	}
	if !st.ParityCompatible || st.PoolHealth != domain.PoolHealthHealthy {
		t.Fatalf("expected healthy parity-compatible pool, got %+v", st)
	}

	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	videoBeforeCrash := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF, 0x42}, 1024)
	frag1 := &domain.RecordingFragment{
		ID:              "seg_before_crash",
		StreamID:        "cam_gate_01",
		RecordingMode:   "continuous",
		StartTime:       t0,
		EndTime:         t0.Add(15 * time.Second),
		DurationSeconds: 15,
	}
	if err := mgr.Save(ctx, frag1, videoBeforeCrash); err != nil {
		t.Fatalf("Save before crash failed: %v", err)
	}

	// SIMULATE 3 AM PHYSICAL DISK CRASH: wipe Disk 2 completely!
	if err := os.RemoveAll(d2); err != nil {
		t.Fatalf("RemoveAll(d2) failed: %v", err)
	}

	// 1. Old video recorded BEFORE the disk crash must reconstruct 100% intact via XOR of Disk 1 + Disk 3!
	_, recovered, err := mgr.FindByID(ctx, "cam_gate_01", "seg_before_crash")
	if err != nil {
		t.Fatalf("FindByID after Disk 2 crash failed: %v", err)
	}
	if !bytes.Equal(recovered, videoBeforeCrash) {
		t.Fatal("XOR reconstructed video payload did not match original bytes!")
	}

	// 2. New video arriving at 3:01 AM MUST NOT STOP! Degrades gracefully onto Disks 1 & 3 + signals IsPoolDegraded().
	videoDuringOutage := bytes.Repeat([]byte{0xCA, 0xFE}, 1500)
	frag2 := &domain.RecordingFragment{
		ID:              "seg_during_3am_outage",
		StreamID:        "cam_gate_01",
		RecordingMode:   "continuous",
		StartTime:       t0.Add(15 * time.Second),
		EndTime:         t0.Add(30 * time.Second),
		DurationSeconds: 15,
	}
	if err := mgr.Save(ctx, frag2, videoDuringOutage); err != nil {
		t.Fatalf("expected uninterrupted Save during 3 AM disk crash, got error: %v", err)
	}
	if !mgr.IsPoolDegraded() {
		t.Fatal("expected IsPoolDegraded() == true so Cloud S3 backup engages")
	}
	if len(alerts) == 0 {
		t.Fatal("expected CRITICAL degradation alert to be emitted")
	}

	// 3. Administrator plugs in replacement Disk 4 via API -> background/manual XOR rebuild heals missing shard!
	_ = mgr.RemoveDisk("disk_2")
	d4 := filepath.Join(root, "disk4_replacement")
	if _, err := mgr.AddDisk(domain.StorageDisk{ID: "disk_4", Path: d4, Device: "sim-dev-4", Role: domain.DiskRoleWarm}); err != nil {
		t.Fatalf("AddDisk replacement d4 failed: %v", err)
	}
	_, _ = mgr.HealDegradedShards(ctx)

	_, stAfterHeal := mgr.ConfigAndStatus()
	if stAfterHeal.HealedParityShards == 0 {
		t.Fatalf("expected HealedParityShards >= 1 after replacement disk rebuild, got %+v", stAfterHeal)
	}
	if stAfterHeal.PoolHealth != domain.PoolHealthHealthy {
		t.Fatalf("expected pool health restored to 'healthy' after XOR rebuild, got %s (%s)", stAfterHeal.PoolHealth, stAfterHeal.DegradedReason)
	}
}

func TestCleaner95PercentAutoPauseAndAutoResume(t *testing.T) {
	mgr, err := NewArchiveManager(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewArchiveManager failed: %v", err)
	}
	ctx := context.Background()
	oldTime := time.Now().UTC().Add(-40 * 24 * time.Hour) // 40 days old (> 30d default retention)

	oldFrag := &domain.RecordingFragment{
		ID:              "old_seg_40d",
		StreamID:        "cam_01",
		RecordingMode:   "continuous",
		StartTime:       oldTime,
		EndTime:         oldTime.Add(15 * time.Second),
		DurationSeconds: 15,
	}
	if err := mgr.Save(ctx, oldFrag, []byte("expired_video_bytes")); err != nil {
		t.Fatalf("Save oldFrag failed: %v", err)
	}

	// Simulate disk reaching 96% (>= 95% Auto-Pause threshold)!
	mgr.SetUsageOverrideForTest("disk_default", 96.0)

	newContinuous := &domain.RecordingFragment{
		ID:              "blocked_cont",
		StreamID:        "cam_01",
		RecordingMode:   "continuous",
		DurationSeconds: 15,
	}
	if err := mgr.Save(ctx, newContinuous, []byte("live")); !errors.Is(err, domain.ErrStoragePausedByQuota) {
		t.Fatalf("expected ErrStoragePausedByQuota at 96%% usage, got: %v", err)
	}

	// Motion / AI Event clip between 95% and 98% is still preserved!
	alarmClip := &domain.RecordingFragment{
		ID:              "critical_ai_event",
		StreamID:        "cam_01",
		RecordingMode:   "ai_event",
		DurationSeconds: 15,
	}
	if err := mgr.Save(ctx, alarmClip, []byte("intrusion_evidence")); err != nil {
		t.Fatalf("expected critical ai_event clip to be preserved at 96%%, got: %v", err)
	}

	// Run StorageCleaner and simulate freed space dropping to 84% -> Auto-Resume!
	mgr.SetUsageOverrideForTest("disk_default", 84.0)
	st, err := mgr.RunCleanerOnce(ctx)
	if err != nil {
		t.Fatalf("RunCleanerOnce failed: %v", err)
	}
	if st.PausedByQuota || st.PurgedSegments == 0 {
		t.Fatalf("expected PausedByQuota=false and expired segment purged, got %+v", st)
	}
	if err := mgr.Save(ctx, newContinuous, []byte("resumed_live")); err != nil {
		t.Fatalf("expected continuous recording to Auto-Resume below 95%%, got: %v", err)
	}
}
