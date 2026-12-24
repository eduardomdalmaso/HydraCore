package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

const leaseKVBucket = "hydra_source_leases"

// NATSLeaseStore implements ports.LeaseStore on top of a single NATS JetStream KV bucket.
// FencingToken and StreamEpoch are derived atomically from the KV stream revision returned
// by kv.Create, avoiding any two-key race across expirations.
type NATSLeaseStore struct {
	kv       nats.KeyValue
	mu       sync.Mutex
	watchers []nats.KeyWatcher
}

// NewNATSLeaseStore creates or binds the JetStream KV bucket for source leases.
// Note: JetStream MaxAge applies per bucket, so ttl configures the bucket TTL.
// For single-node/embedded servers it uses Replicas=1; for clustered JetStream
// deployments, call NewNATSLeaseStoreWithReplicas with 3 or 5.
func NewNATSLeaseStore(nc *nats.Conn, ttl time.Duration) (*NATSLeaseStore, error) {
	return NewNATSLeaseStoreWithReplicas(nc, ttl, 1)
}

// NewNATSLeaseStoreWithReplicas creates or binds the JetStream KV bucket with explicit Raft replicas.
func NewNATSLeaseStoreWithReplicas(nc *nats.Conn, ttl time.Duration, replicas int) (*NATSLeaseStore, error) {
	if nc == nil {
		return nil, errors.New("nats connection unavailable")
	}
	if ttl <= 0 {
		ttl = domain.DefaultLeaseConfig().TTL
	}
	if replicas <= 0 {
		replicas = 1
	}
	js, err := nc.JetStream()
	if err != nil {
		return nil, fmt.Errorf("jetstream context: %w", err)
	}
	kv, err := js.KeyValue(leaseKVBucket)
	if err != nil {
		kv, err = js.CreateKeyValue(&nats.KeyValueConfig{
			Bucket:   leaseKVBucket,
			History:  1,
			TTL:      ttl,
			Replicas: replicas,
		})
		if err != nil {
			return nil, fmt.Errorf("create lease kv bucket: %w", err)
		}
	}
	return &NATSLeaseStore{kv: kv}, nil
}

func (s *NATSLeaseStore) Acquire(_ context.Context, sourceID, ownerNodeID, ownerToken string, ttl time.Duration) (domain.SourceLease, error) {
	if sourceID == "" || ownerNodeID == "" || ownerToken == "" {
		return domain.SourceLease{}, errors.New("sourceID, ownerNodeID, and ownerToken are required")
	}
	if ttl <= 0 {
		ttl = domain.DefaultLeaseConfig().TTL
	}
	now := time.Now().UTC()
	lease := domain.SourceLease{
		SourceID:    sourceID,
		OwnerNodeID: ownerNodeID,
		OwnerToken:  ownerToken,
		AcquiredAt:  now,
		ExpiresAt:   now.Add(ttl),
	}
	data, err := json.Marshal(lease)
	if err != nil {
		return domain.SourceLease{}, err
	}
	rev, err := s.kv.Create(sourceID, data)
	if err != nil {
		if errors.Is(err, nats.ErrKeyExists) || isWrongLastSequence(err) {
			return domain.SourceLease{}, domain.ErrLeaseHeld
		}
		return domain.SourceLease{}, err
	}
	lease.FencingToken = rev
	lease.StreamEpoch = rev
	lease.Revision = rev

	// Stamp the atomic acquisition revision as FencingToken/StreamEpoch so later renewals keep it stable.
	// Only the winner of Create holds rev; if this Update fails, Get falls back to entry.Revision().
	if stamped, err := json.Marshal(lease); err == nil {
		if updatedRev, err := s.kv.Update(sourceID, stamped, rev); err == nil {
			lease.Revision = updatedRev
		}
	}
	return lease, nil
}

func (s *NATSLeaseStore) Renew(_ context.Context, lease domain.SourceLease, ttl time.Duration) (domain.SourceLease, error) {
	if lease.SourceID == "" || lease.OwnerToken == "" {
		return domain.SourceLease{}, domain.ErrLeaseLost
	}
	if ttl <= 0 {
		ttl = domain.DefaultLeaseConfig().TTL
	}
	cur, err := s.kv.Get(lease.SourceID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return domain.SourceLease{}, domain.ErrLeaseLost
		}
		return domain.SourceLease{}, err
	}
	existing, err := decodeLeaseEntry(cur)
	if err != nil {
		return domain.SourceLease{}, err
	}
	if existing.OwnerToken != lease.OwnerToken || cur.Revision() != lease.Revision {
		return domain.SourceLease{}, domain.ErrLeaseLost
	}

	next := lease
	if next.FencingToken == 0 {
		next.FencingToken = existing.FencingToken
	}
	if next.StreamEpoch == 0 {
		next.StreamEpoch = existing.StreamEpoch
	}
	next.ExpiresAt = time.Now().UTC().Add(ttl)

	data, err := json.Marshal(next)
	if err != nil {
		return domain.SourceLease{}, err
	}
	newRev, err := s.kv.Update(lease.SourceID, data, lease.Revision)
	if err != nil {
		if isWrongLastSequence(err) || errors.Is(err, nats.ErrKeyNotFound) {
			return domain.SourceLease{}, domain.ErrLeaseLost
		}
		return domain.SourceLease{}, err
	}
	next.Revision = newRev
	return next, nil
}

func (s *NATSLeaseStore) Release(_ context.Context, lease domain.SourceLease) error {
	if lease.SourceID == "" || lease.OwnerToken == "" {
		return domain.ErrLeaseLost
	}
	cur, err := s.kv.Get(lease.SourceID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return domain.ErrLeaseLost
		}
		return err
	}
	existing, err := decodeLeaseEntry(cur)
	if err != nil {
		return err
	}
	if existing.OwnerToken != lease.OwnerToken || cur.Revision() != lease.Revision {
		return domain.ErrLeaseLost
	}
	err = s.kv.Delete(lease.SourceID, nats.LastRevision(lease.Revision))
	if err != nil {
		if isWrongLastSequence(err) || errors.Is(err, nats.ErrKeyNotFound) {
			return domain.ErrLeaseLost
		}
		return err
	}
	return nil
}

func (s *NATSLeaseStore) Get(_ context.Context, sourceID string) (domain.SourceLease, error) {
	entry, err := s.kv.Get(sourceID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return domain.SourceLease{}, domain.ErrLeaseLost
		}
		return domain.SourceLease{}, err
	}
	return decodeLeaseEntry(entry)
}

func (s *NATSLeaseStore) Watch(ctx context.Context, handler func(domain.SourceLease, bool)) error {
	w, err := s.kv.WatchAll(nats.UpdatesOnly())
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.watchers = append(s.watchers, w)
	s.mu.Unlock()

	go func() {
		defer func() { _ = w.Stop() }()
		for {
			select {
			case <-ctx.Done():
				return
			case entry, ok := <-w.Updates():
				if !ok {
					return
				}
				if entry == nil {
					continue
				}
				if entry.Operation() == nats.KeyValueDelete || entry.Operation() == nats.KeyValuePurge {
					handler(domain.SourceLease{SourceID: entry.Key(), Revision: entry.Revision()}, true)
					continue
				}
				if lease, err := decodeLeaseEntry(entry); err == nil {
					handler(lease, false)
				}
			}
		}
	}()
	return nil
}

func (s *NATSLeaseStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.watchers {
		_ = w.Stop()
	}
	s.watchers = nil
	return nil
}

func decodeLeaseEntry(entry nats.KeyValueEntry) (domain.SourceLease, error) {
	var lease domain.SourceLease
	if err := json.Unmarshal(entry.Value(), &lease); err != nil {
		return domain.SourceLease{}, err
	}
	lease.Revision = entry.Revision()
	if lease.FencingToken == 0 {
		lease.FencingToken = entry.Revision()
	}
	if lease.StreamEpoch == 0 {
		lease.StreamEpoch = entry.Revision()
	}
	return lease, nil
}

func isWrongLastSequence(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "wrong last sequence") || strings.Contains(msg, "10071")
}

var _ ports.LeaseStore = (*NATSLeaseStore)(nil)
