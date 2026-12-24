package ports

import (
	"context"
	"time"

	"hydrastream/internal/domain"
)

// LeaseStore defines the driven port for consensus-backed per-SourceID distributed leases.
// Implementations must guarantee atomic CAS acquisition, conditional renewal, and conditional release
// (e.g., NATS JetStream KV, etcd, or Consul — never hand-rolled consensus).
type LeaseStore interface {
	Acquire(ctx context.Context, sourceID, ownerNodeID, ownerToken string, ttl time.Duration) (domain.SourceLease, error)
	Renew(ctx context.Context, lease domain.SourceLease, ttl time.Duration) (domain.SourceLease, error)
	Release(ctx context.Context, lease domain.SourceLease) error
	Get(ctx context.Context, sourceID string) (domain.SourceLease, error)
	Watch(ctx context.Context, handler func(lease domain.SourceLease, deleted bool)) error
	Close() error
}
