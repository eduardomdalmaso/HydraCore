package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

type activeLease struct {
	lease       domain.SourceLease
	lastAckedAt time.Time
	cancel      context.CancelFunc
	onLost      func(sourceID string)
}

// LeaseManager manages per-SourceID distributed leases with ttl/2 renewal,
// a local monotonic safety deadline for transient renewal failures, and
// isolated per-source handleLockLost termination.
type LeaseManager struct {
	nodeID string
	store  ports.LeaseStore
	cfg    domain.LeaseConfig

	mu             sync.Mutex
	active         map[string]*activeLease
	lastAcquiredAt map[string]time.Time
	onOwnerChanged func(domain.OwnerChangedEvent)
	idemp          *IdempotencyCache
}

// NewLeaseManager constructs a LeaseManager using the provided LeaseStore port.
func NewLeaseManager(nodeID string, store ports.LeaseStore, cfg domain.LeaseConfig) *LeaseManager {
	if cfg.TTL <= 0 {
		cfg = domain.DefaultLeaseConfig()
	}
	if cfg.RenewInterval <= 0 || cfg.RenewInterval >= cfg.TTL {
		cfg.RenewInterval = cfg.TTL / 2
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 20 * time.Second
	}
	return &LeaseManager{
		nodeID:         nodeID,
		store:          store,
		cfg:            cfg,
		active:         make(map[string]*activeLease),
		lastAcquiredAt: make(map[string]time.Time),
		idemp:          NewIdempotencyCache(cfg.DedupWindowSize, cfg.DedupTTL),
	}
}

// SetOwnerChangedHandler registers a listener invoked when this node acquires ownership.
func (m *LeaseManager) SetOwnerChangedHandler(fn func(domain.OwnerChangedEvent)) {
	m.mu.Lock()
	m.onOwnerChanged = fn
	m.mu.Unlock()
}

// Idempotency returns the bounded in-memory command iid cache (process-lifetime scope).
func (m *LeaseManager) Idempotency() *IdempotencyCache {
	return m.idemp
}

// CanMigrate reports whether cooldown has elapsed since the source was last acquired here.
func (m *LeaseManager) CanMigrate(sourceID string) bool {
	m.mu.Lock()
	last, ok := m.lastAcquiredAt[sourceID]
	m.mu.Unlock()
	return !ok || time.Since(last) >= m.cfg.Cooldown
}

// AcquireAndWatch acquires an exclusive lease for sourceID and starts a ttl/2 renewal loop.
// If the lease is definitively lost or the local monotonic renew deadline expires during
// transient errors, onLost(sourceID) is called without affecting other sources on this node.
func (m *LeaseManager) AcquireAndWatch(
	parentCtx context.Context,
	sourceID string,
	onLost func(sourceID string),
) (domain.SourceLease, error) {
	if m.store == nil {
		return domain.SourceLease{}, errors.New("lease store unavailable")
	}
	token, err := newOwnerToken()
	if err != nil {
		return domain.SourceLease{}, err
	}
	lease, err := m.store.Acquire(parentCtx, sourceID, m.nodeID, token, m.cfg.TTL)
	if err != nil {
		return domain.SourceLease{}, err
	}

	now := time.Now()
	renewCtx, cancel := context.WithCancel(parentCtx)
	entry := &activeLease{
		lease:       lease,
		lastAckedAt: now,
		cancel:      cancel,
		onLost:      onLost,
	}

	m.mu.Lock()
	if prev, exists := m.active[sourceID]; exists {
		prev.cancel()
	}
	m.active[sourceID] = entry
	m.lastAcquiredAt[sourceID] = now
	handler := m.onOwnerChanged
	m.mu.Unlock()

	if handler != nil {
		handler(domain.OwnerChangedEvent{
			SourceID:         sourceID,
			OwnerNodeID:      m.nodeID,
			FencingToken:     lease.FencingToken,
			StreamEpoch:      lease.StreamEpoch,
			RequiresKeyframe: true,
			OccurredAt:       now.UTC(),
		})
	}

	go m.renewLoop(renewCtx, sourceID, entry)
	return lease, nil
}

// Release cancels renewal for sourceID and conditionally releases the lease in the store.
func (m *LeaseManager) Release(ctx context.Context, sourceID string) error {
	m.mu.Lock()
	entry, ok := m.active[sourceID]
	if ok {
		delete(m.active, sourceID)
	}
	m.mu.Unlock()

	if !ok {
		return nil
	}
	entry.cancel()
	if m.store == nil {
		return nil
	}
	return m.store.Release(ctx, entry.lease)
}

// StopAll cancels every active renewal goroutine without deleting leases (use Release for graceful handoff).
func (m *LeaseManager) StopAll() {
	m.mu.Lock()
	entries := make([]*activeLease, 0, len(m.active))
	for id, entry := range m.active {
		entries = append(entries, entry)
		delete(m.active, id)
	}
	m.mu.Unlock()
	for _, entry := range entries {
		entry.cancel()
	}
}

// ActiveLease returns the currently held lease for sourceID, if any.
func (m *LeaseManager) ActiveLease(sourceID string) (domain.SourceLease, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.active[sourceID]
	if !ok {
		return domain.SourceLease{}, false
	}
	return entry.lease, true
}

func (m *LeaseManager) renewLoop(ctx context.Context, sourceID string, entry *activeLease) {
	ticker := time.NewTicker(m.cfg.RenewInterval)
	defer ticker.Stop()
	deadline := m.cfg.RenewDeadline()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			if m.active[sourceID] != entry {
				m.mu.Unlock()
				return
			}
			cur := entry.lease
			lastAck := entry.lastAckedAt
			m.mu.Unlock()

			// Local monotonic safety check before attempting renewal.
			if time.Since(lastAck) >= deadline {
				m.handleLockLost(sourceID, entry)
				return
			}

			updated, err := m.store.Renew(ctx, cur, m.cfg.TTL)
			if err != nil {
				if errors.Is(err, domain.ErrLeaseLost) || time.Since(lastAck) >= deadline {
					m.handleLockLost(sourceID, entry)
					return
				}
				continue
			}

			m.mu.Lock()
			if m.active[sourceID] == entry {
				entry.lease = updated
				entry.lastAckedAt = time.Now()
			}
			m.mu.Unlock()
		}
	}
}

// handleLockLost removes only the affected SourceID lease and invokes its isolated callback.
func (m *LeaseManager) handleLockLost(sourceID string, entry *activeLease) {
	m.mu.Lock()
	if m.active[sourceID] != entry {
		m.mu.Unlock()
		return
	}
	delete(m.active, sourceID)
	onLost := entry.onLost
	m.mu.Unlock()

	entry.cancel()
	if onLost != nil {
		onLost(sourceID)
	}
}

func newOwnerToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate owner token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
