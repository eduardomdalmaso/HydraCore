package application

import (
	"testing"
	"time"

	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/domain"
)

func TestSlaveBalancerDetectsMasterOnlineAndCrashExpiry(t *testing.T) {
	mesh := newFakeClusterMesh()
	svc := NewStreamService(memory.NewStreamRepository(), nil, nil, nil)
	cfg := domain.DefaultBalancerConfig()
	cfg.NodeTTL = 80 * time.Millisecond

	slave := NewBalancerService("slave-01", domain.NodeRoleSlave, "http://localhost:8080", svc, mesh, cfg)

	// Record a fresh Master heartbeat.
	slave.recordNodeHeartbeat(domain.ClusterNodeMetrics{
		NodeID:        "master-01",
		Role:          domain.NodeRoleMaster,
		Status:        domain.NodeStatusOnline,
		LastHeartbeat: time.Now().UTC(),
	})

	if !slave.IsMasterOnline() {
		t.Fatal("expected Slave to see Master online right after Master heartbeat")
	}

	// Wait past NodeTTL without any new Master heartbeat -> Slave must detect Master crash!
	time.Sleep(110 * time.Millisecond)
	if slave.IsMasterOnline() {
		t.Fatal("expected Slave IsMasterOnline() == false after Master heartbeat TTL expired")
	}

	// Master recovers and sends a new heartbeat -> Slave restores normal state!
	slave.recordNodeHeartbeat(domain.ClusterNodeMetrics{
		NodeID:        "master-01",
		Role:          domain.NodeRoleMaster,
		Status:        domain.NodeStatusOnline,
		LastHeartbeat: time.Now().UTC(),
	})
	if !slave.IsMasterOnline() {
		t.Fatal("expected Slave IsMasterOnline() == true after Master recovery heartbeat")
	}
}
