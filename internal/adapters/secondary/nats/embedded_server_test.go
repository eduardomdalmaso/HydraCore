package nats_test

import (
	"context"
	"testing"
	"time"

	natsAdapter "hydrastream/internal/adapters/secondary/nats"

	"github.com/nats-io/nats.go"
)

func TestEmbeddedJetStreamAuthAndExternalBindPolicy(t *testing.T) {
	storeDir := t.TempDir()
	// External bind without NATS_AUTH_TOKEN must fail closed.
	t.Setenv("NATS_AUTH_TOKEN", "")
	if srv, err := natsAdapter.StartEmbeddedJetStream("0.0.0.0", -1, storeDir); err == nil {
		srv.Close()
		t.Fatalf("expected external bind without NATS_AUTH_TOKEN to fail")
	}

	// With NATS_AUTH_TOKEN, unauthenticated client must be rejected while token client succeeds.
	t.Setenv("NATS_AUTH_TOKEN", "test-cluster-token-123")
	srv, err := natsAdapter.StartEmbeddedJetStream("127.0.0.1", -1, t.TempDir())
	if err != nil {
		t.Fatalf("StartEmbeddedJetStream with token failed: %v", err)
	}
	defer srv.Close()

	if nc, err := nats.Connect(srv.LocalClientURL(), nats.Timeout(500*time.Millisecond)); err == nil {
		nc.Close()
		t.Fatalf("expected unauthenticated NATS connection to be rejected")
	}
	pub, err := natsAdapter.NewStreamNATSPublisher(srv.LocalClientURL())
	if err != nil {
		t.Fatalf("expected authenticated NATS publisher to connect: %v", err)
	}
	pub.Close()
}

func TestEmbeddedJetStreamServerAndDurableStreams(t *testing.T) {
	t.Setenv("NATS_AUTH_TOKEN", "")
	storeDir := t.TempDir()
	srv, err := natsAdapter.StartEmbeddedJetStream("127.0.0.1", -1, storeDir)
	if err != nil {
		t.Fatalf("StartEmbeddedJetStream failed: %v", err)
	}
	defer srv.Close()

	pub, err := natsAdapter.NewStreamNATSPublisher(srv.LocalClientURL())
	if err != nil {
		t.Fatalf("NewStreamNATSPublisher failed: %v", err)
	}
	defer pub.Close()

	// Publish camera online & recording segment events and verify JetStream persisted both!
	if err := pub.PublishCameraOnline(context.Background(), "tenant_alpha", "cam_01"); err != nil {
		t.Fatalf("PublishCameraOnline failed: %v", err)
	}
	now := time.Now().UTC()
	if err := pub.PublishRecordingSegment(context.Background(), "tenant_alpha", "cam_01", "continuous", "seg_001.bin", now.Add(-15*time.Second), now, 15, 1048576); err != nil {
		t.Fatalf("PublishRecordingSegment failed: %v", err)
	}
	_ = pub.Conn().FlushTimeout(2 * time.Second)

	js, err := pub.Conn().JetStream()
	if err != nil {
		t.Fatalf("JetStream context failed: %v", err)
	}

	evInfo, err := js.StreamInfo("HYDRA_EVENTS")
	if err != nil || evInfo.State.Msgs == 0 {
		t.Fatalf("expected HYDRA_EVENTS JetStream messages > 0, err=%v info=%+v", err, evInfo)
	}
	recInfo, err := js.StreamInfo("HYDRA_RECORDINGS")
	if err != nil || recInfo.State.Msgs == 0 {
		t.Fatalf("expected HYDRA_RECORDINGS JetStream messages > 0, err=%v info=%+v", err, recInfo)
	}

	// Verify durable replay consumer works out of the box
	sub, err := js.PullSubscribe("hydra.recordings.segment", "TEST_CONSUMER", nats.BindStream("HYDRA_RECORDINGS"))
	if err != nil {
		t.Fatalf("PullSubscribe failed: %v", err)
	}
	msgs, err := sub.Fetch(1, nats.MaxWait(2*time.Second))
	if err != nil || len(msgs) != 1 {
		t.Fatalf("expected 1 replayed JetStream recording message, got len=%d err=%v", len(msgs), err)
	}
}
