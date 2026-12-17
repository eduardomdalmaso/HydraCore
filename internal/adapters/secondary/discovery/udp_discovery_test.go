package discovery

import (
	"context"
	"fmt"
	"testing"
	"time"

	"hydrastream/internal/domain"
)

func TestZeroTouchSlaveFindsMasterNATSAndScannerFindsRecordingServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	masterAgent := NewUDPDiscoveryAgent(0, func() domain.DiscoveredRecordingServer {
		return domain.DiscoveredRecordingServer{
			NodeID:        "master-core",
			Role:          domain.NodeRoleMaster,
			Hostname:      "hydra-master",
			OS:            "linux",
			IP:            "10.20.30.1",
			HTTPPort:      8080,
			LiveViewPort:  8085,
			RTSPRelayPort: 8554,
			NATSURL:       "nats://localhost:4222",
			NATSConnected: true,
		}
	})
	if err := masterAgent.Start(ctx); err != nil {
		t.Fatalf("masterAgent.Start failed: %v", err)
	}
	defer masterAgent.Stop()

	masterTarget := fmt.Sprintf("127.0.0.1:%d", masterAgent.Port())

	// 1. Slave with NATS_URL=auto finds Master's real rewritten NATS URL!
	natsURL, err := FindMasterNATS(ctx, masterAgent.Port(), 500*time.Millisecond, masterTarget)
	if err != nil {
		t.Fatalf("FindMasterNATS failed: %v", err)
	}
	if natsURL != "nats://10.20.30.1:4222" {
		t.Fatalf("expected rewritten Master NATS URL nats://10.20.30.1:4222, got %q", natsURL)
	}

	// 2. Master scans LAN and discovers Recording Server metadata.
	slaveAgent := NewUDPDiscoveryAgent(0, func() domain.DiscoveredRecordingServer {
		return domain.DiscoveredRecordingServer{
			NodeID:        "rec-slave-01",
			Role:          domain.NodeRoleSlave,
			Hostname:      "ubuntu-nvr-01",
			OS:            "linux",
			IP:            "10.20.30.55",
			HTTPPort:      8080,
			LiveViewPort:  8085,
			RTSPRelayPort: 8554,
			NATSConnected: true,
			ActiveStreams: 12,
			LoadScore:     28.5,
		}
	})
	if err := slaveAgent.Start(ctx); err != nil {
		t.Fatalf("slaveAgent.Start failed: %v", err)
	}
	defer slaveAgent.Stop()

	found, err := ScanRecordingServers(ctx, slaveAgent.Port(), 350*time.Millisecond, fmt.Sprintf("127.0.0.1:%d", slaveAgent.Port()))
	if err != nil {
		t.Fatalf("ScanRecordingServers failed: %v", err)
	}
	if len(found) == 0 || found[0].NodeID != "rec-slave-01" || found[0].RTSPRelayPort != 8554 {
		t.Fatalf("unexpected discovered servers: %+v", found)
	}
}
