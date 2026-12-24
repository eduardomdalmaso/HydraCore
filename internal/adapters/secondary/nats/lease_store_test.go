package nats_test

import (
	"context"
	"errors"
	"testing"
	"time"

	natsAdapter "hydrastream/internal/adapters/secondary/nats"
	"hydrastream/internal/domain"
)

func TestNATSLeaseStoreExclusiveRenewReleaseAndMonotonicFencing(t *testing.T) {
	t.Setenv("NATS_AUTH_TOKEN", "")
	srv, err := natsAdapter.StartEmbeddedJetStream("127.0.0.1", -1, t.TempDir())
	if err != nil {
		t.Fatalf("StartEmbeddedJetStream failed: %v", err)
	}
	defer srv.Close()

	pub, err := natsAdapter.NewStreamNATSPublisher(srv.LocalClientURL())
	if err != nil {
		t.Fatalf("NewStreamNATSPublisher failed: %v", err)
	}
	defer pub.Close()

	ctx := context.Background()
	ttl := 350 * time.Millisecond
	store, err := natsAdapter.NewNATSLeaseStore(pub.Conn(), ttl)
	if err != nil {
		t.Fatalf("NewNATSLeaseStore failed: %v", err)
	}
	defer func() { _ = store.Close() }()

	// 1. Exclusive acquire: node-a wins, node-b gets ErrLeaseHeld.
	leaseA, err := store.Acquire(ctx, "cam_01", "node-a", "tok-a", ttl)
	if err != nil {
		t.Fatalf("Acquire node-a failed: %v", err)
	}
	if leaseA.FencingToken == 0 || leaseA.StreamEpoch == 0 {
		t.Fatalf("expected non-zero fencing/epoch, got %+v", leaseA)
	}
	if _, err := store.Acquire(ctx, "cam_01", "node-b", "tok-b", ttl); !errors.Is(err, domain.ErrLeaseHeld) {
		t.Fatalf("expected ErrLeaseHeld for node-b, got %v", err)
	}

	// 2. Renew advances Revision while keeping FencingToken/StreamEpoch stable.
	renewedA, err := store.Renew(ctx, leaseA, ttl)
	if err != nil {
		t.Fatalf("Renew node-a failed: %v", err)
	}
	if renewedA.Revision <= leaseA.Revision {
		t.Fatalf("expected revision to advance: old=%d new=%d", leaseA.Revision, renewedA.Revision)
	}
	if renewedA.FencingToken != leaseA.FencingToken || renewedA.StreamEpoch != leaseA.StreamEpoch {
		t.Fatalf("expected fencing/epoch stable across renew: old=%+v new=%+v", leaseA, renewedA)
	}

	// Stale revision or wrong owner token must fail with ErrLeaseLost.
	if _, err := store.Renew(ctx, leaseA, ttl); !errors.Is(err, domain.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for stale revision renew, got %v", err)
	}
	badToken := renewedA
	badToken.OwnerToken = "wrong-token"
	if _, err := store.Renew(ctx, badToken, ttl); !errors.Is(err, domain.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for wrong token renew, got %v", err)
	}

	// 3. Wait past bucket TTL so node-a's lease expires naturally.
	time.Sleep(ttl + 250*time.Millisecond)

	leaseB, err := store.Acquire(ctx, "cam_01", "node-b", "tok-b", ttl)
	if err != nil {
		t.Fatalf("Acquire node-b after expiry failed: %v", err)
	}
	if leaseB.FencingToken <= leaseA.FencingToken || leaseB.StreamEpoch <= leaseA.StreamEpoch {
		t.Fatalf("expected strictly monotonic fencing/epoch after expiry: A=%+v B=%+v", leaseA, leaseB)
	}

	// 4. Expired node-a MUST NOT release node-b's lease.
	if err := store.Release(ctx, renewedA); !errors.Is(err, domain.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost when expired owner releases, got %v", err)
	}
	cur, err := store.Get(ctx, "cam_01")
	if err != nil || cur.OwnerToken != "tok-b" {
		t.Fatalf("expected node-b to still hold lease, got cur=%+v err=%v", cur, err)
	}

	// 5. Valid owner releases cleanly.
	if err := store.Release(ctx, leaseB); err != nil {
		t.Fatalf("Release node-b failed: %v", err)
	}
	if _, err := store.Get(ctx, "cam_01"); !errors.Is(err, domain.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost after release, got %v", err)
	}

	// 6. Re-acquire immediately after Delete tombstone must succeed with higher FencingToken/StreamEpoch.
	leaseC, err := store.Acquire(ctx, "cam_01", "node-c", "tok-c", ttl)
	if err != nil {
		t.Fatalf("Acquire node-c after delete tombstone failed: %v", err)
	}
	if leaseC.FencingToken <= leaseB.FencingToken || leaseC.StreamEpoch <= leaseB.StreamEpoch {
		t.Fatalf("expected monotonic fencing/epoch after delete tombstone: B=%+v C=%+v", leaseB, leaseC)
	}
	_ = store.Release(ctx, leaseC)
}

func TestClusterMeshRejectsStaleFencingToken(t *testing.T) {
	t.Setenv("NATS_AUTH_TOKEN", "")
	srv, err := natsAdapter.StartEmbeddedJetStream("127.0.0.1", -1, t.TempDir())
	if err != nil {
		t.Fatalf("StartEmbeddedJetStream failed: %v", err)
	}
	defer srv.Close()

	pub, err := natsAdapter.NewStreamNATSPublisher(srv.LocalClientURL())
	if err != nil {
		t.Fatalf("NewStreamNATSPublisher failed: %v", err)
	}
	defer pub.Close()

	mesh := natsAdapter.NewClusterNATSMesh(pub.Conn())
	defer mesh.Close()

	ctx := context.Background()
	if err := mesh.SaveClusterAssignment(ctx, domain.StreamAssignment{
		StreamID:     "cam_fence_01",
		NodeID:       "node-b",
		FencingToken: 10,
		StreamEpoch:  10,
	}); err != nil {
		t.Fatalf("SaveClusterAssignment fencing=10 failed: %v", err)
	}
	err = mesh.SaveClusterAssignment(ctx, domain.StreamAssignment{
		StreamID:     "cam_fence_01",
		NodeID:       "node-a",
		FencingToken: 5,
		StreamEpoch:  5,
	})
	if !errors.Is(err, domain.ErrStaleFencingToken) {
		t.Fatalf("expected ErrStaleFencingToken for older fencing token, got %v", err)
	}
}
