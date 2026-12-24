package discovery_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"hydrastream/internal/adapters/secondary/discovery"
	"hydrastream/internal/domain"
)

func TestUDPDiscoveryHMACVerificationAndRedaction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	agent := discovery.NewUDPDiscoveryAgent(0, func() domain.DiscoveredRecordingServer {
		return domain.DiscoveredRecordingServer{
			NodeID:   "master-hmac",
			Role:     domain.NodeRoleMaster,
			IP:       "127.0.0.1",
			HTTPPort: 8080,
			NATSURL:  "nats://user:supersecret@127.0.0.1:4222",
		}
	})
	agent.SetHMACKey("shared-discovery-secret")
	if err := agent.Start(ctx); err != nil {
		t.Fatalf("agent start failed: %v", err)
	}
	defer agent.Stop()

	// Without matching DISCOVERY_HMAC_KEY, probe must be ignored (timeout/error)
	t.Setenv("DISCOVERY_HMAC_KEY", "")
	if url, err := discovery.FindMasterNATS(ctx, agent.Port(), 250*time.Millisecond); err == nil {
		t.Fatalf("expected unsigned probe to be rejected, got %q", url)
	}

	// With matching DISCOVERY_HMAC_KEY, probe succeeds and NATSURL has credentials redacted
	t.Setenv("DISCOVERY_HMAC_KEY", "shared-discovery-secret")
	foundURL, err := discovery.FindMasterNATS(ctx, agent.Port(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("expected signed probe to succeed, got %v", err)
	}
	if strings.Contains(foundURL, "supersecret") {
		t.Fatalf("discovery leaked NATS password in URL: %q", foundURL)
	}
}
