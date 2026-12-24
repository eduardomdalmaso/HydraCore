package ports

import (
	"context"
	"time"

	"hydrastream/internal/domain"
)

// DeviceRepository persists managed Device metadata (never credentials or profile StreamURIs).
type DeviceRepository interface {
	Create(ctx context.Context, dev *domain.Device) error
	Save(ctx context.Context, dev *domain.Device) error
	FindByID(ctx context.Context, tenantID, deviceID string) (*domain.Device, error)
	ListByTenant(ctx context.Context, tenantID string) ([]*domain.Device, error)
	Delete(ctx context.Context, tenantID, deviceID string) error
}

// DeviceUseCase defines the HydraDevice application boundary for discovery, probing,
// profile inspection, credential management, and credential-safe stream URI resolution.
type DeviceUseCase interface {
	DiscoverDevices(ctx context.Context, tenantID string, timeout time.Duration) ([]*domain.Device, error)
	ProbeDevice(ctx context.Context, tenantID string, req domain.ONVIFProbeRequest) (*domain.Device, error)
	CreateDevice(ctx context.Context, dev *domain.Device, username string, secret domain.Secret) error
	GetDevice(ctx context.Context, tenantID, deviceID string) (*domain.Device, error)
	ListDevices(ctx context.Context, tenantID string) ([]*domain.Device, error)
	SetCredentials(ctx context.Context, tenantID, deviceID, username string, secret domain.Secret) error
	DeleteDevice(ctx context.Context, tenantID, deviceID string, cascade bool) error
	GetDeviceProfiles(ctx context.Context, tenantID, deviceID string) ([]domain.DeviceProfile, error)
	ResolveStreamURI(ctx context.Context, tenantID, deviceID, profileToken string) (string, error)
}
