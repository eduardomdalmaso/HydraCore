package domain

import (
	"errors"
	"fmt"
	"time"
)

var (
	// ErrLeaseHeld indicates another node currently owns a valid lease for the source.
	ErrLeaseHeld = errors.New("source lease already held by another owner")
	// ErrLeaseLost indicates the caller no longer owns the lease (expired, revoked, or CAS mismatch).
	ErrLeaseLost = errors.New("source lease lost")
	// ErrStaleFencingToken indicates a state write carried an older fencing token than currently stored.
	ErrStaleFencingToken = errors.New("stale fencing token")
	// ErrDuplicateCommand indicates a command with the same producer iid was already processed.
	ErrDuplicateCommand = errors.New("duplicate command iid")
)

// LeaseConfig holds timing and bounded-window parameters for per-SourceID distributed leases.
type LeaseConfig struct {
	TTL             time.Duration `json:"ttl"`
	RenewInterval   time.Duration `json:"renew_interval"`
	SafetyMargin    time.Duration `json:"safety_margin"`
	Cooldown        time.Duration `json:"cooldown"`
	Replicas        int           `json:"replicas"` // 1 for single-node/embedded; 3 or 5 for clustered JetStream KV
	DedupWindowSize int           `json:"dedup_window_size"`
	DedupTTL        time.Duration `json:"dedup_ttl"`
}

// DefaultLeaseConfig returns production-safe defaults well above Linux TCP_RTO_MIN (200ms).
func DefaultLeaseConfig() LeaseConfig {
	return LeaseConfig{
		TTL:             12 * time.Second,
		RenewInterval:   6 * time.Second, // ttl / 2
		SafetyMargin:    1 * time.Second, // local monotonic deadline = ttl - SafetyMargin
		Cooldown:        20 * time.Second,
		Replicas:        1,
		DedupWindowSize: 1024,
		DedupTTL:        5 * time.Minute,
	}
}

// RenewDeadline returns the safe local monotonic duration after which a lease without
// a confirmed renewal must be treated as lost to avoid split-brain publishing.
func (c LeaseConfig) RenewDeadline() time.Duration {
	ttl := c.TTL
	if ttl <= 0 {
		ttl = 12 * time.Second
	}
	margin := c.SafetyMargin
	if margin <= 0 || margin >= ttl {
		margin = ttl / 6
		if margin <= 0 {
			margin = time.Millisecond
		}
	}
	return ttl - margin
}

// SourceLease represents exclusive ownership of a single MediaSource (by SourceID).
// FencingToken and StreamEpoch are derived atomically from the KV stream revision on Acquire
// so they remain strictly monotonic across expirations without a separate counter key.
type SourceLease struct {
	SourceID     string    `json:"source_id"`
	OwnerNodeID  string    `json:"owner_node_id"`
	OwnerToken   string    `json:"owner_token"`
	FencingToken uint64    `json:"fencing_token"`
	StreamEpoch  uint64    `json:"stream_epoch"`
	Revision     uint64    `json:"revision"`
	AcquiredAt   time.Time `json:"acquired_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// OwnerChangedEvent notifies consumers and recorders when source ownership transitions.
type OwnerChangedEvent struct {
	SourceID            string    `json:"source_id"`
	OwnerNodeID         string    `json:"owner_node_id"`
	PreviousOwnerNodeID string    `json:"previous_owner_node_id,omitempty"`
	FencingToken        uint64    `json:"fencing_token"`
	StreamEpoch         uint64    `json:"stream_epoch"`
	RequiresKeyframe    bool      `json:"requires_keyframe"`
	OccurredAt          time.Time `json:"occurred_at"`
}

// ClusterCommandEnvelope wraps distributed commands with a producer-generated idempotency ID (iid).
type ClusterCommandEnvelope struct {
	IID          string    `json:"iid"`
	SourceID     string    `json:"source_id"`
	FencingToken uint64    `json:"fencing_token,omitempty"`
	StreamEpoch  uint64    `json:"stream_epoch,omitempty"`
	IssuedAt     time.Time `json:"issued_at"`
}

// RecordingSegmentKey builds a collision-free segment identifier across owner failovers.
func RecordingSegmentKey(sourceID string, streamEpoch, fencingToken, seq uint64) string {
	return fmt.Sprintf("%s_e%d_f%d_s%d", sourceID, streamEpoch, fencingToken, seq)
}
