package memory

import (
	"context"
	"sync"

	"hydrastream/internal/domain"
)

// MediaSourceRepository is a thread-safe, tenant-isolated in-memory store for MediaSources.
type MediaSourceRepository struct {
	mu      sync.RWMutex
	sources map[string]*domain.MediaSource // key: tenantID + "\x00" + sourceID
}

// NewMediaSourceRepository constructs an empty in-memory MediaSourceRepository.
func NewMediaSourceRepository() *MediaSourceRepository {
	return &MediaSourceRepository{
		sources: make(map[string]*domain.MediaSource),
	}
}

func sourceKey(tenantID, sourceID string) string {
	return tenantID + "\x00" + sourceID
}

// Create inserts a new MediaSource under its tenant namespace, returning domain.ErrAlreadyExists on collision.
func (r *MediaSourceRepository) Create(_ context.Context, src *domain.MediaSource) error {
	if err := src.Validate(); err != nil {
		return err
	}
	k := sourceKey(src.TenantID, src.SourceID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.sources[k]; exists {
		return domain.ErrAlreadyExists
	}
	r.sources[k] = src.SanitizedCopy()
	return nil
}

// Save upserts a MediaSource idempotently under its tenant namespace.
func (r *MediaSourceRepository) Save(_ context.Context, src *domain.MediaSource) error {
	if err := src.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	r.sources[sourceKey(src.TenantID, src.SourceID)] = src.SanitizedCopy()
	r.mu.Unlock()
	return nil
}

// FindByID returns a sanitized copy of the MediaSource owned by tenantID, or domain.ErrMediaSourceNotFound.
func (r *MediaSourceRepository) FindByID(_ context.Context, tenantID, sourceID string) (*domain.MediaSource, error) {
	r.mu.RLock()
	s, ok := r.sources[sourceKey(tenantID, sourceID)]
	r.mu.RUnlock()
	if !ok {
		return nil, domain.ErrMediaSourceNotFound
	}
	return s.SanitizedCopy(), nil
}

// ListByTenant returns sanitized copies of all MediaSources owned by tenantID.
func (r *MediaSourceRepository) ListByTenant(_ context.Context, tenantID string) ([]*domain.MediaSource, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*domain.MediaSource, 0)
	for _, s := range r.sources {
		if tenantID == "" || s.TenantID == tenantID {
			out = append(out, s.SanitizedCopy())
		}
	}
	return out, nil
}

// ListByDevice returns all MediaSources linked to a given DeviceID within tenantID.
func (r *MediaSourceRepository) ListByDevice(_ context.Context, tenantID, deviceID string) ([]*domain.MediaSource, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*domain.MediaSource, 0)
	for _, s := range r.sources {
		if s.TenantID == tenantID && s.DeviceID == deviceID {
			out = append(out, s.SanitizedCopy())
		}
	}
	return out, nil
}

// Delete removes the MediaSource owned by tenantID, or returns domain.ErrMediaSourceNotFound.
func (r *MediaSourceRepository) Delete(_ context.Context, tenantID, sourceID string) error {
	k := sourceKey(tenantID, sourceID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.sources[k]; !ok {
		return domain.ErrMediaSourceNotFound
	}
	delete(r.sources, k)
	return nil
}
