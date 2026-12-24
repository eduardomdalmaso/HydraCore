package application

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hydrastream/internal/domain"
)

type fakeLeaseStore struct {
	mu      sync.Mutex
	leases  map[string]domain.SourceLease
	rev     uint64
	renewFn func(ctx context.Context, lease domain.SourceLease, ttl time.Duration) (domain.SourceLease, error)
}

func newFakeLeaseStore() *fakeLeaseStore {
	return &fakeLeaseStore{leases: make(map[string]domain.SourceLease)}
}

func (f *fakeLeaseStore) Acquire(_ context.Context, sourceID, ownerNodeID, ownerToken string, ttl time.Duration) (domain.SourceLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, exists := f.leases[sourceID]; exists {
		return domain.SourceLease{}, domain.ErrLeaseHeld
	}
	f.rev++
	now := time.Now().UTC()
	l := domain.SourceLease{
		SourceID:     sourceID,
		OwnerNodeID:  ownerNodeID,
		OwnerToken:   ownerToken,
		FencingToken: f.rev,
		StreamEpoch:  f.rev,
		Revision:     f.rev,
		AcquiredAt:   now,
		ExpiresAt:    now.Add(ttl),
	}
	f.leases[sourceID] = l
	return l, nil
}

func (f *fakeLeaseStore) Renew(ctx context.Context, lease domain.SourceLease, ttl time.Duration) (domain.SourceLease, error) {
	if f.renewFn != nil {
		return f.renewFn(ctx, lease, ttl)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.leases[lease.SourceID]
	if !ok || cur.OwnerToken != lease.OwnerToken || cur.Revision != lease.Revision {
		return domain.SourceLease{}, domain.ErrLeaseLost
	}
	f.rev++
	cur.Revision = f.rev
	cur.ExpiresAt = time.Now().UTC().Add(ttl)
	f.leases[lease.SourceID] = cur
	return cur, nil
}

func (f *fakeLeaseStore) Release(_ context.Context, lease domain.SourceLease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.leases[lease.SourceID]
	if !ok || cur.OwnerToken != lease.OwnerToken || cur.Revision != lease.Revision {
		return domain.ErrLeaseLost
	}
	delete(f.leases, lease.SourceID)
	return nil
}

func (f *fakeLeaseStore) Get(_ context.Context, sourceID string) (domain.SourceLease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.leases[sourceID]
	if !ok {
		return domain.SourceLease{}, domain.ErrLeaseLost
	}
	return cur, nil
}

func (f *fakeLeaseStore) Watch(context.Context, func(domain.SourceLease, bool)) error { return nil }
func (f *fakeLeaseStore) Close() error                                                { return nil }

func TestLeaseManagerIsolatedLossOnTransientRenewDeadline(t *testing.T) {
	store := newFakeLeaseStore()
	var transientFail atomic.Bool
	store.renewFn = func(ctx context.Context, lease domain.SourceLease, ttl time.Duration) (domain.SourceLease, error) {
		if lease.SourceID == "cam_1" && transientFail.Load() {
			return domain.SourceLease{}, errors.New("temporary network timeout")
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		cur, ok := store.leases[lease.SourceID]
		if !ok || cur.OwnerToken != lease.OwnerToken || cur.Revision != lease.Revision {
			return domain.SourceLease{}, domain.ErrLeaseLost
		}
		store.rev++
		cur.Revision = store.rev
		cur.ExpiresAt = time.Now().UTC().Add(ttl)
		store.leases[lease.SourceID] = cur
		return cur, nil
	}

	cfg := domain.LeaseConfig{
		TTL:             140 * time.Millisecond,
		RenewInterval:   35 * time.Millisecond,
		SafetyMargin:    30 * time.Millisecond, // deadline = 110ms (< TTL)
		Cooldown:        200 * time.Millisecond,
		DedupWindowSize: 8,
		DedupTTL:        time.Second,
	}
	mgr := NewLeaseManager("node-1", store, cfg)
	defer mgr.StopAll()

	lostCh := make(chan string, 4)
	if _, err := mgr.AcquireAndWatch(context.Background(), "cam_1", func(id string) { lostCh <- id }); err != nil {
		t.Fatalf("acquire cam_1 failed: %v", err)
	}
	if _, err := mgr.AcquireAndWatch(context.Background(), "cam_2", func(id string) { lostCh <- id }); err != nil {
		t.Fatalf("acquire cam_2 failed: %v", err)
	}

	if mgr.CanMigrate("cam_1") {
		t.Fatal("expected cooldown to block immediate migration")
	}

	// Simulate prolonged transient error (NOT ErrLeaseLost) on cam_1 only.
	transientFail.Store(true)

	select {
	case lostID := <-lostCh:
		if lostID != "cam_1" {
			t.Fatalf("expected cam_1 lost, got %s", lostID)
		}
	case <-time.After(600 * time.Millisecond):
		t.Fatal("expected handleLockLost to trigger on local monotonic deadline during transient errors")
	}

	if _, ok := mgr.ActiveLease("cam_1"); ok {
		t.Fatal("expected cam_1 removed from active leases")
	}
	if _, ok := mgr.ActiveLease("cam_2"); !ok {
		t.Fatal("expected cam_2 to remain active and unaffected")
	}
}

func TestIdempotencyCacheBoundedAndTTLAndSegmentKey(t *testing.T) {
	c := NewIdempotencyCache(2, 80*time.Millisecond)
	if !c.CheckAndRecord("") {
		t.Fatal("empty iid must never be deduplicated")
	}
	if !c.CheckAndRecord("iid-1") || c.CheckAndRecord("iid-1") {
		t.Fatal("expected iid-1 first accepted, second rejected")
	}
	if !c.CheckAndRecord("iid-2") {
		t.Fatal("expected iid-2 accepted")
	}
	// Capacity=2 -> inserting iid-3 evicts iid-1.
	if !c.CheckAndRecord("iid-3") {
		t.Fatal("expected iid-3 accepted")
	}
	if c.Len() > 2 {
		t.Fatalf("expected bounded cache <= 2, got %d", c.Len())
	}
	if !c.CheckAndRecord("iid-1") {
		t.Fatal("expected evicted iid-1 to be accepted again")
	}
	time.Sleep(100 * time.Millisecond)
	if !c.CheckAndRecord("iid-3") {
		t.Fatal("expected expired iid-3 to be accepted again")
	}

	k1 := domain.RecordingSegmentKey("cam_1", 10, 10, 1)
	k2 := domain.RecordingSegmentKey("cam_1", 11, 11, 1)
	if k1 == k2 {
		t.Fatalf("expected non-colliding recording segment keys across epochs, got %s", k1)
	}
}
