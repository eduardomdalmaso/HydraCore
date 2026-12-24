package application

import (
	"context"
	"errors"
	"time"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// MediaSourceService implements unified MediaSource CRUD and projects legacy Streams
// during the Phase-1 migration window without maintaining diverging state.
type MediaSourceService struct {
	repo    ports.MediaSourceRepository
	streams ports.StreamUseCase
}

// NewMediaSourceService constructs a MediaSourceService.
// The streams parameter is optional and enables legacy /api/v1/streams compatibility projection.
func NewMediaSourceService(repo ports.MediaSourceRepository, streams ports.StreamUseCase) *MediaSourceService {
	return &MediaSourceService{
		repo:    repo,
		streams: streams,
	}
}

// CreateSource validates and upserts a MediaSource idempotently under its tenant namespace.
func (s *MediaSourceService) CreateSource(ctx context.Context, src *domain.MediaSource) error {
	if src == nil {
		return errors.New("media source is required")
	}
	now := time.Now().UTC()
	if src.CreatedAt.IsZero() {
		src.CreatedAt = now
	}
	src.UpdatedAt = now
	return s.repo.Save(ctx, src)
}

// GetSource returns a sanitized MediaSource scoped to tenantID, falling back to legacy streams if absent.
func (s *MediaSourceService) GetSource(ctx context.Context, tenantID, sourceID string) (*domain.MediaSource, error) {
	src, err := s.repo.FindByID(ctx, tenantID, sourceID)
	if err == nil {
		return src, nil
	}
	if s.streams != nil {
		st, stErr := s.streams.GetStream(ctx, sourceID)
		if stErr == nil && st != nil && (tenantID == "" || st.TenantID == tenantID) {
			return domain.MediaSourceFromStream(st), nil
		}
	}
	return nil, domain.ErrMediaSourceNotFound
}

// ListSources returns all MediaSources for tenantID plus any non-overlapping legacy Streams.
func (s *MediaSourceService) ListSources(ctx context.Context, tenantID string) ([]*domain.MediaSource, error) {
	list, err := s.repo.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(list))
	for _, src := range list {
		seen[src.SourceID] = struct{}{}
	}
	if s.streams != nil {
		streams, _, stErr := s.streams.ListStreams(ctx, "", tenantID, "", 1, 1000)
		if stErr == nil {
			for _, st := range streams {
				if _, exists := seen[st.StreamID]; exists {
					continue
				}
				seen[st.StreamID] = struct{}{}
				list = append(list, domain.MediaSourceFromStream(st))
			}
		}
	}
	return list, nil
}

// ListSourcesByDevice returns all MediaSources linked to deviceID within tenantID.
func (s *MediaSourceService) ListSourcesByDevice(ctx context.Context, tenantID, deviceID string) ([]*domain.MediaSource, error) {
	return s.repo.ListByDevice(ctx, tenantID, deviceID)
}

// DeleteSource removes a tenant-scoped MediaSource.
func (s *MediaSourceService) DeleteSource(ctx context.Context, tenantID, sourceID string) error {
	return s.repo.Delete(ctx, tenantID, sourceID)
}

// StopSourceSession implements ports.SessionStopper by delegating active session teardown to StreamUseCase.
func (s *MediaSourceService) StopSourceSession(ctx context.Context, sourceID string) error {
	if s.streams == nil {
		return nil
	}
	return s.streams.DeleteStream(ctx, sourceID)
}
