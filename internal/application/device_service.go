package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/onvif"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// DeviceService implements HydraDevice (ports.DeviceUseCase): discovery, probing,
// profile inspection, lifecycle checks, and credential-safe stream URI resolution.
type DeviceService struct {
	repo       ports.DeviceRepository
	sources    ports.MediaSourceRepository
	discoverer ports.ONVIFDiscoverer
	vault      ports.SecretVault
	stopper    ports.SessionStopper
	policy     onvif.TargetPolicy
}

// NewDeviceService constructs a DeviceService with default RFC 1918 anti-SSRF policy.
func NewDeviceService(
	repo ports.DeviceRepository,
	sources ports.MediaSourceRepository,
	discoverer ports.ONVIFDiscoverer,
	vault ports.SecretVault,
) *DeviceService {
	return &DeviceService{
		repo:       repo,
		sources:    sources,
		discoverer: discoverer,
		vault:      vault,
		policy:     onvif.DefaultTargetPolicy(),
	}
}

// SetSessionStopper configures an optional lifecycle hook invoked before cascade deleting sources.
func (s *DeviceService) SetSessionStopper(stopper ports.SessionStopper) {
	s.stopper = stopper
}

// SetTargetPolicy overrides the outbound SSRF validation policy (useful in tests or custom deployments).
func (s *DeviceService) SetTargetPolicy(policy onvif.TargetPolicy) {
	s.policy = policy
}

// DiscoverDevices broadcasts ONVIF WS-Discovery and upserts discovered devices under tenantID.
func (s *DeviceService) DiscoverDevices(ctx context.Context, tenantID string, timeout time.Duration) ([]*domain.Device, error) {
	if s.discoverer == nil {
		return nil, errors.New("onvif discoverer not configured")
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	found, err := s.discoverer.Discover(ctx, timeout)
	if err != nil {
		return nil, err
	}
	out := make([]*domain.Device, 0, len(found))
	for i := range found {
		dev := domain.DeviceFromONVIF(&found[i], tenantID)
		if dev == nil {
			continue
		}
		if err := s.repo.Save(ctx, dev); err == nil {
			out = append(out, dev)
		}
	}
	return out, nil
}

// ProbeDevice validates target IP/DNS against SSRF rules before issuing SOAP queries,
// persists device metadata without profile StreamURIs, and never leaks passwords in errors.
func (s *DeviceService) ProbeDevice(ctx context.Context, tenantID string, req domain.ONVIFProbeRequest) (*domain.Device, error) {
	if s.discoverer == nil {
		return nil, errors.New("onvif discoverer not configured")
	}
	if _, err := s.policy.ResolveAndValidate(ctx, req.IPAddress); err != nil {
		return nil, err
	}
	port := req.Port
	if port <= 0 {
		port = 80
	}
	rawDev, err := s.discoverer.ProbeDevice(ctx, req.IPAddress, port, req.Username, req.Password)
	if err != nil {
		return nil, sanitizeCredentialError(err, req.Password)
	}
	if rawDev == nil {
		return nil, domain.ErrDeviceNotFound
	}
	dev := domain.DeviceFromONVIF(rawDev, tenantID)
	if s.vault != nil && req.Username != "" {
		if ref, vErr := s.vault.Store(ctx, tenantID, req.Username, req.Password); vErr == nil {
			dev.CredentialRef = &ref
		}
	}
	if err := s.repo.Save(ctx, dev); err != nil {
		return nil, err
	}
	return dev, nil
}

// RegisterDevice upserts a manual or discovered Device under its tenant.
func (s *DeviceService) RegisterDevice(ctx context.Context, dev *domain.Device) error {
	if dev == nil {
		return errors.New("device is required")
	}
	now := time.Now().UTC()
	if dev.DiscoveredAt.IsZero() {
		dev.DiscoveredAt = now
	}
	dev.UpdatedAt = now
	return s.repo.Save(ctx, dev)
}

// GetDevice returns a single tenant-scoped Device.
func (s *DeviceService) GetDevice(ctx context.Context, tenantID, deviceID string) (*domain.Device, error) {
	return s.repo.FindByID(ctx, tenantID, deviceID)
}

// ListDevices lists all Devices belonging to tenantID.
func (s *DeviceService) ListDevices(ctx context.Context, tenantID string) ([]*domain.Device, error) {
	return s.repo.ListByTenant(ctx, tenantID)
}

// DeleteDevice enforces dependent-source protection: returns ErrDeviceHasDependentSources unless cascade=true.
// When cascade=true, active ingest sessions are stopped via SessionStopper (if wired) before removing sources.
func (s *DeviceService) DeleteDevice(ctx context.Context, tenantID, deviceID string, cascade bool) error {
	if _, err := s.repo.FindByID(ctx, tenantID, deviceID); err != nil {
		return err
	}
	if s.sources != nil {
		deps, err := s.sources.ListByDevice(ctx, tenantID, deviceID)
		if err != nil {
			return err
		}
		if len(deps) > 0 && !cascade {
			return fmt.Errorf("%w: %d dependent source(s)", domain.ErrDeviceHasDependentSources, len(deps))
		}
		for _, src := range deps {
			if s.stopper != nil {
				_ = s.stopper.StopSourceSession(ctx, src.SourceID)
			}
			_ = s.sources.Delete(ctx, tenantID, src.SourceID)
		}
	}
	return s.repo.Delete(ctx, tenantID, deviceID)
}

// GetDeviceProfiles returns the profiles exposed by a tenant-scoped Device.
func (s *DeviceService) GetDeviceProfiles(ctx context.Context, tenantID, deviceID string) ([]domain.DeviceProfile, error) {
	dev, err := s.repo.FindByID(ctx, tenantID, deviceID)
	if err != nil {
		return nil, err
	}
	return dev.Profiles, nil
}

// ResolveStreamURI resolves the effective RTSP stream URI for a profile token using an opaque CredentialRef.
// Plaintext username/password are never accepted as arguments; SecretVault resolves them internally.
func (s *DeviceService) ResolveStreamURI(ctx context.Context, tenantID, deviceID, profileToken string, ref *domain.CredentialRef) (string, error) {
	if s.discoverer == nil {
		return "", errors.New("onvif discoverer not configured")
	}
	dev, err := s.repo.FindByID(ctx, tenantID, deviceID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(dev.XAddr) == "" {
		return "", errors.New("device has no ONVIF xaddr configured")
	}
	effectiveRef := ref
	if effectiveRef == nil {
		effectiveRef = dev.CredentialRef
	}
	var user, secret string
	if effectiveRef != nil {
		if s.vault == nil {
			return "", domain.ErrSecretVaultUnavailable
		}
		user, secret, err = s.vault.Resolve(ctx, tenantID, *effectiveRef)
		if err != nil {
			return "", err
		}
	}
	uri, err := s.discoverer.GetStreamURI(ctx, dev.XAddr, user, secret, profileToken)
	if err != nil {
		return "", sanitizeCredentialError(err, secret)
	}
	return domain.RedactURLCredentials(uri), nil
}

func sanitizeCredentialError(err error, secret string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if secret != "" && strings.Contains(msg, secret) {
		msg = strings.ReplaceAll(msg, secret, "***")
		return errors.New(msg)
	}
	return err
}
