package application

import (
	"sync"
	"time"
)

// IdempotencyCache is a bounded in-memory FIFO+TTL set of producer iid values.
// Scope: deduplicates network retries while this process is alive. It does NOT
// survive process crashes or restarts; restart-safe deduplication requires
// persisting iids in a durable store (e.g., JetStream KV with TTL).
type IdempotencyCache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	order   []string
	entries map[string]time.Time
}

// NewIdempotencyCache constructs a bounded idempotency cache.
func NewIdempotencyCache(maxSize int, ttl time.Duration) *IdempotencyCache {
	if maxSize <= 0 {
		maxSize = 1024
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &IdempotencyCache{
		maxSize: maxSize,
		ttl:     ttl,
		order:   make([]string, 0, maxSize),
		entries: make(map[string]time.Time, maxSize),
	}
}

// CheckAndRecord returns true if iid is new and records it.
// Returns false if iid was already seen and has not expired.
// An empty iid is never deduplicated and always returns true.
func (c *IdempotencyCache) CheckAndRecord(iid string) bool {
	if iid == "" {
		return true
	}
	now := time.Now()

	c.mu.Lock()
	defer c.mu.Unlock()

	c.evictExpiredLocked(now)

	if exp, ok := c.entries[iid]; ok && now.Before(exp) {
		return false
	}

	for len(c.entries) >= c.maxSize && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}

	c.entries[iid] = now.Add(c.ttl)
	c.order = append(c.order, iid)
	return true
}

// Len returns the number of currently tracked entries (including un-evicted expired ones).
func (c *IdempotencyCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *IdempotencyCache) evictExpiredLocked(now time.Time) {
	kept := 0
	for i := 0; i < len(c.order); i++ {
		id := c.order[i]
		exp, ok := c.entries[id]
		if !ok || !now.Before(exp) {
			delete(c.entries, id)
			continue
		}
		c.order[kept] = id
		kept++
	}
	c.order = c.order[:kept]
}
