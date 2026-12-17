package domain

import (
	"bytes"
	"testing"
	"time"
)

func TestXORParityEncodeAndReconstructAnyMissingDisk(t *testing.T) {
	original := bytes.Repeat([]byte("HYDRA_BULK_VIDEO_FRAME_NALU_IDR_2026_"), 137) // non-aligned size (5069 bytes)

	for _, numDisks := range []int{3, 4, 5} {
		shards, err := EncodeParityShards(original, numDisks)
		if err != nil {
			t.Fatalf("EncodeParityShards(%d) failed: %v", numDisks, err)
		}
		if len(shards) != numDisks {
			t.Fatalf("expected %d shards, got %d", numDisks, len(shards))
		}

		// Simulate complete physical loss of EVERY single disk one by one (data disks and parity disk).
		for deadDisk := 0; deadDisk < numDisks; deadDisk++ {
			damaged := make([][]byte, numDisks)
			copy(damaged, shards)
			damaged[deadDisk] = nil

			recovered, err := ReconstructParityPayload(damaged)
			if err != nil {
				t.Fatalf("ReconstructParityPayload(%d disks, dead=%d) failed: %v", numDisks, deadDisk, err)
			}
			if !bytes.Equal(recovered, original) {
				t.Fatalf("reconstructed payload mismatch for %d disks (dead=%d)", numDisks, deadDisk)
			}
		}
	}
}

func TestValidatePoolCompatibilityRejectsSameDeviceOrTooFewDisks(t *testing.T) {
	twoDisks := []StorageDisk{
		{ID: "d1", Path: "/mnt/d1", Device: "/dev/nvme0n1", Enabled: true, TotalBytes: 1000},
		{ID: "d2", Path: "/mnt/d2", Device: "/dev/nvme1n1", Enabled: true, TotalBytes: 1000},
	}
	if err := ValidatePoolCompatibility(ArchiveModeParity, twoDisks, true); err == nil {
		t.Fatal("expected parity validation to fail with only 2 disks")
	}

	sameDevice := []StorageDisk{
		{ID: "d1", Path: "/mnt/a", Device: "/dev/sda1", Enabled: true, TotalBytes: 1000},
		{ID: "d2", Path: "/mnt/b", Device: "/dev/sda1", Enabled: true, TotalBytes: 1000},
		{ID: "d3", Path: "/mnt/c", Device: "/dev/sdb1", Enabled: true, TotalBytes: 1000},
	}
	if err := ValidatePoolCompatibility(ArchiveModeParity, sameDevice, false); err == nil {
		t.Fatal("expected parity validation to reject folders sharing the same physical block device")
	}
}

func TestVEZHACluster90PercentCapAndOfflineFailoverRespectingPinnedNode(t *testing.T) {
	now := time.Now().UTC()
	nodes := []ClusterNodeMetrics{
		{NodeID: "slave-gpu-hot", Role: NodeRoleSlave, Status: NodeStatusOnline, GPUDetected: true, GPUUtilPct: 92, LoadScore: 30, LastHeartbeat: now},
		{NodeID: "slave-healthy", Role: NodeRoleSlave, Status: NodeStatusOnline, GPUDetected: true, GPUUtilPct: 45, CPUUsagePct: 30, LoadScore: 40, LastHeartbeat: now},
		{NodeID: "slave-dead", Role: NodeRoleSlave, Status: NodeStatusOffline, LastHeartbeat: now.Add(-30 * time.Second)},
	}

	// 1. Admission must skip node with GPU > 90% even if its composite LoadScore is lower.
	picked, ok := SelectLeastLoadedNode(nodes, true)
	if !ok || picked.NodeID != "slave-healthy" {
		t.Fatalf("expected slave-healthy (skipping >90%% GPU node), got %+v", picked)
	}

	// 2. Offline failover must move unpinned stream off slave-dead, but NEVER move pinned stream!
	assignments := []StreamAssignment{
		{StreamID: "cam_movable", NodeID: "slave-dead"},
		{StreamID: "cam_pinned", NodeID: "slave-dead", PinnedNodeID: "slave-dead"},
	}
	plan := PlanRebalance(nodes, assignments, DefaultBalancerConfig())
	if len(plan) != 1 {
		t.Fatalf("expected exactly 1 offline failover migration (skipping pinned), got %+v", plan)
	}
	if plan[0].StreamID != "cam_movable" || plan[0].ToNode != "slave-healthy" || plan[0].Reason != "node_offline_failover" {
		t.Fatalf("unexpected failover plan item: %+v", plan[0])
	}
}
