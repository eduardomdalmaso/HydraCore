package application

import (
	"context"
	"os"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/netguard"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// MediaSourceService implements unified MediaSource CRUD and projects legacy Streams
// read-only during the migration window without maintaining diverging state.
type MediaSourceService struct {
	repo    ports.MediaSourceRepository
	devices ports.DeviceRepository
	streams ports.StreamUseCase
	locker  *deviceLocker
	policy  netguard.Policy
}

// NewMediaSourceService constructs a MediaSourceService.
// The streams parameter is optional and enables read-only legacy /api/v1/streams projection.
func NewMediaSourceService(repo ports.MediaSourceRepository, streams ports.StreamUseCase) *MediaSourceService {
	return &MediaSourceService{
		repo:    repo,
		streams: streams,
		locker:  newDeviceLocker(),
		policy:  netguard.MustDefaultPolicy(),
	}
}

// AttachDeviceCoordination links DeviceRepository and shared device lock so CreateSource and DeleteDevice serialize.
func (s *MediaSourceService) AttachDeviceCoordination(devices ports.DeviceRepository, locker *deviceLocker) {
	s.devices = devices
	if locker != nil {
		s.locker = locker
	}
}

// CreateSource validates and inserts a MediaSource (returning ErrAlreadyExists on duplicate ID).
// For device-backed sources, it locks (tenantID, deviceID) to prevent orphans during concurrent DeleteDevice.
// For Kind=file, HYDRA_MEDIA_ROOT must be set and the relative path is verified using os.Root.
func (s *MediaSourceService) CreateSource(ctx context.Context, src *domain.MediaSource) error {
	if src == nil {
		return domain.ErrInvalidSource
	}
	if err := src.Validate(); err != nil {
		return err
	}
	if s.streams != nil {
		if st, err := s.streams.GetStream(ctx, src.SourceID); err == nil && st != nil {
			return domain.ErrAlreadyExists
		}
	}
	if src.Kind == domain.SourceKindFile {
		if err := validateConfinedFileSource(src.Endpoint); err != nil {
			return err
		}
	} else if src.Endpoint != "" {
		host := extractHostFromURL(src.Endpoint)
		if _, err := s.policy.ResolveAndValidate(ctx, host); err != nil {
			return err
		}
	}

	if src.DeviceID != "" {
		unlock := s.locker.lock(src.TenantID, src.DeviceID)
		defer unlock()
		if s.devices != nil {
			if _, err := s.devices.FindByID(ctx, src.TenantID, src.DeviceID); err != nil {
				return err
			}
		}
	}

	now := time.Now().UTC()
	if src.CreatedAt.IsZero() {
		src.CreatedAt = now
	}
	src.UpdatedAt = now
	src.Status = domain.SourceStatusStopped
	return s.repo.Create(ctx, src)
}

func validateConfinedFileSource(endpoint string) error {
	rootDir := strings.TrimSpace(os.Getenv("HYDRA_MEDIA_ROOT"))
	if rootDir == "" {
		return domain.ErrInvalidSource
	}
	rel := strings.TrimPrefix(endpoint, "file://")
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return domain.ErrInvalidSource
	}
	defer root.Close()
	if _, err := root.Stat(rel); err != nil {
		return domain.ErrInvalidSource
	}
	return nil
}

// GetSource returns a sanitized MediaSource scoped to tenantID, falling back to legacy streams read-only.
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

// DeleteSource removes a tenant-scoped MediaSource; legacy streams return ErrLegacySourceReadOnly.
func (s *MediaSourceService) DeleteSource(ctx context.Context, tenantID, sourceID string) error {
	if err := s.repo.Delete(ctx, tenantID, sourceID); err == nil {
		return nil
	}
	if s.streams != nil {
		if st, err := s.streams.GetStream(ctx, sourceID); err == nil && st != nil && (tenantID == "" || st.TenantID == tenantID) {
			return domain.ErrLegacySourceReadOnly
		}
	}
	return domain.ErrMediaSourceNotFound
}

// StopSourceSession implements ports.SessionStopper by delegating active session teardown to StreamUseCase.
func (s *MediaSourceService) StopSourceSession(ctx context.Context, sourceID string) error {
	if s.streams == nil {
		return nil
	}
	return s.streams.DeleteStream(ctx, sourceID)
}
