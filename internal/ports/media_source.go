package ports

import (
	"context"

	"hydrastream/internal/domain"
)

// MediaSourceRepository persists unified MediaSource definitions (1:N relative to Device).
type MediaSourceRepository interface {
	Create(ctx context.Context, src *domain.MediaSource) error
	Save(ctx context.Context, src *domain.MediaSource) error
	FindByID(ctx context.Context, tenantID, sourceID string) (*domain.MediaSource, error)
	ListByTenant(ctx context.Context, tenantID string) ([]*domain.MediaSource, error)
	ListByDevice(ctx context.Context, tenantID, deviceID string) ([]*domain.MediaSource, error)
	Delete(ctx context.Context, tenantID, sourceID string) error
}

// SessionStopper is an optional lifecycle hook used to stop active ingest sessions
// before a MediaSource is removed (e.g. during device cascade deletion).
type SessionStopper interface {
	StopSourceSession(ctx context.Context, sourceID string) error
}

// MediaSourceUseCase defines the application boundary for managing MediaSource records.
type MediaSourceUseCase interface {
	CreateSource(ctx context.Context, src *domain.MediaSource) error
	GetSource(ctx context.Context, tenantID, sourceID string) (*domain.MediaSource, error)
	ListSources(ctx context.Context, tenantID string) ([]*domain.MediaSource, error)
	ListSourcesByDevice(ctx context.Context, tenantID, deviceID string) ([]*domain.MediaSource, error)
	DeleteSource(ctx context.Context, tenantID, sourceID string) error
}
