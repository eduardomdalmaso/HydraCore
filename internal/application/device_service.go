package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/adapters/secondary/netguard"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// deviceLocker serializes CreateSource, SetCredentials, and DeleteDevice per (tenantID, deviceID).
type deviceLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newDeviceLocker() *deviceLocker {
	return &deviceLocker{locks: make(map[string]*sync.Mutex)}
}

func (l *deviceLocker) lock(tenantID, deviceID string) func() {
	key := tenantID + "\x00" + deviceID
	l.mu.Lock()
	m, ok := l.locks[key]
	if !ok {
		m = &sync.Mutex{}
		l.locks[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// DeviceService implements HydraDevice (ports.DeviceUseCase): discovery, probing,
// profile inspection, credential management, lifecycle checks, and URI resolution.
type DeviceService struct {
	repo       ports.DeviceRepository
	sources    ports.MediaSourceRepository
	discoverer ports.ONVIFDiscoverer
	vault      ports.SecretVault
	stopper    ports.SessionStopper
	policy     netguard.Policy
	locker     *deviceLocker
}

// NewDeviceService constructs a DeviceService with shared device locking and default netguard policy.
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
		policy:     netguard.MustDefaultPolicy(),
		locker:     newDeviceLocker(),
	}
}

// SharedLocker exposes the per-device mutex registry so MediaSourceService coordinates CreateSource with DeleteDevice.
func (s *DeviceService) SharedLocker() *deviceLocker {
	return s.locker
}

// SetSessionStopper configures an optional lifecycle hook invoked before cascade deleting sources.
func (s *DeviceService) SetSessionStopper(stopper ports.SessionStopper) {
	s.stopper = stopper
}

// SetPolicy overrides the outbound SSRF validation policy (useful in tests).
func (s *DeviceService) SetPolicy(policy netguard.Policy) {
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

// ProbeDevice validates target IP/DNS against SSRF rules before issuing SOAP queries.
// Credentials are used strictly in memory and never persisted by ProbeDevice.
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
	return domain.DeviceFromONVIF(rawDev, tenantID), nil
}

// CreateDevice validates XAddr against netguard, stores optional credentials in SecretVault,
// and rolls back the stored secret if device creation fails (e.g., ErrAlreadyExists).
func (s *DeviceService) CreateDevice(ctx context.Context, dev *domain.Device, username string, secret domain.Secret) error {
	if dev == nil {
		return domain.ErrInvalidDevice
	}
	if err := dev.Validate(); err != nil {
		return err
	}
	if dev.Kind == domain.DeviceKindONVIF {
		host := extractHostFromURL(dev.XAddr)
		if _, err := s.policy.ResolveAndValidate(ctx, host); err != nil {
			return err
		}
	}

	unlock := s.locker.lock(dev.TenantID, dev.DeviceID)
	defer unlock()

	var storedRef *domain.CredentialRef
	if username != "" || secret.Reveal() != "" {
		if s.vault == nil {
			return domain.ErrSecretVaultUnavailable
		}
		ref, err := s.vault.Store(ctx, dev.TenantID, username, secret)
		if err != nil {
			return err
		}
		storedRef = &ref
		dev.CredentialRef = storedRef
	}

	now := time.Now().UTC()
	if dev.DiscoveredAt.IsZero() {
		dev.DiscoveredAt = now
	}
	dev.UpdatedAt = now

	if err := s.repo.Create(ctx, dev); err != nil {
		if storedRef != nil && s.vault != nil {
			_ = s.vault.Delete(ctx, dev.TenantID, storedRef.CredentialID)
		}
		return err
	}
	return nil
}

// SetCredentials atomically replaces a device's credential under the shared device lock.
// If updating the device fails, the newly stored credential is rolled back.
func (s *DeviceService) SetCredentials(ctx context.Context, tenantID, deviceID, username string, secret domain.Secret) error {
	if s.vault == nil {
		return domain.ErrSecretVaultUnavailable
	}
	unlock := s.locker.lock(tenantID, deviceID)
	defer unlock()

	dev, err := s.repo.FindByID(ctx, tenantID, deviceID)
	if err != nil {
		return err
	}
	oldRef := dev.CredentialRef
	newRef, err := s.vault.Store(ctx, tenantID, username, secret)
	if err != nil {
		return err
	}
	dev.CredentialRef = &newRef
	dev.UpdatedAt = time.Now().UTC()
	if err := s.repo.Save(ctx, dev); err != nil {
		_ = s.vault.Delete(ctx, tenantID, newRef.CredentialID)
		return err
	}
	if oldRef != nil && oldRef.CredentialID != "" {
		_ = s.vault.Delete(ctx, tenantID, oldRef.CredentialID)
	}
	return nil
}

// GetDevice returns a single tenant-scoped Device.
func (s *DeviceService) GetDevice(ctx context.Context, tenantID, deviceID string) (*domain.Device, error) {
	return s.repo.FindByID(ctx, tenantID, deviceID)
}

// ListDevices lists all Devices belonging to tenantID.
func (s *DeviceService) ListDevices(ctx context.Context, tenantID string) ([]*domain.Device, error) {
	return s.repo.ListByTenant(ctx, tenantID)
}

// DeleteDevice enforces dependent-source protection under the shared device lock:
// returns ErrDeviceHasDependentSources unless cascade=true.
// Order on cascade: dependent sources -> device -> credential.
func (s *DeviceService) DeleteDevice(ctx context.Context, tenantID, deviceID string, cascade bool) error {
	unlock := s.locker.lock(tenantID, deviceID)
	defer unlock()

	dev, err := s.repo.FindByID(ctx, tenantID, deviceID)
	if err != nil {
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
	if err := s.repo.Delete(ctx, tenantID, deviceID); err != nil {
		return err
	}
	if dev.CredentialRef != nil && dev.CredentialRef.CredentialID != "" && s.vault != nil {
		_ = s.vault.Delete(ctx, tenantID, dev.CredentialRef.CredentialID)
	}
	return nil
}

// GetDeviceProfiles returns the profiles exposed by a tenant-scoped Device.
func (s *DeviceService) GetDeviceProfiles(ctx context.Context, tenantID, deviceID string) ([]domain.DeviceProfile, error) {
	dev, err := s.repo.FindByID(ctx, tenantID, deviceID)
	if err != nil {
		return nil, err
	}
	return dev.Profiles, nil
}

// ResolveStreamURI resolves the effective stream URI using ONLY the device's own CredentialRef.
// Callers cannot supply or select an arbitrary CredentialRef from SecretVault.
func (s *DeviceService) ResolveStreamURI(ctx context.Context, tenantID, deviceID, profileToken string) (string, error) {
	if s.discoverer == nil {
		return "", errors.New("onvif discoverer not configured")
	}
	dev, err := s.repo.FindByID(ctx, tenantID, deviceID)
	if err != nil {
		return "", err
	}
	if dev.Kind != domain.DeviceKindONVIF {
		return "", domain.ErrUnsupportedForDeviceKind
	}
	if strings.TrimSpace(dev.XAddr) == "" {
		return "", domain.ErrInvalidDevice
	}
	if _, err := s.policy.ResolveAndValidate(ctx, extractHostFromURL(dev.XAddr)); err != nil {
		return "", err
	}
	var user string
	var secret domain.Secret
	if dev.CredentialRef != nil {
		if s.vault == nil {
			return "", domain.ErrSecretVaultUnavailable
		}
		user, secret, err = s.vault.Resolve(ctx, tenantID, *dev.CredentialRef)
		if err != nil {
			return "", err
		}
	}
	uri, err := s.discoverer.GetStreamURI(ctx, dev.XAddr, user, secret.Reveal(), profileToken)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "401") || strings.Contains(strings.ToLower(err.Error()), "unauthorized") {
			return "", domain.ErrDeviceAuthFailed
		}
		return "", sanitizeCredentialError(err, secret.Reveal())
	}
	cleaned, err := domain.StripUserInfo(uri)
	if err != nil {
		return "", domain.ErrInvalidSource
	}
	return domain.RedactURLCredentials(cleaned), nil
}

func extractHostFromURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if idx := strings.Index(trimmed, "://"); idx >= 0 {
		trimmed = trimmed[idx+3:]
	}
	if idx := strings.IndexAny(trimmed, "/?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if strings.HasPrefix(trimmed, "[") {
		if end := strings.Index(trimmed, "]"); end > 1 {
			return trimmed[1:end]
		}
	}
	if idx := strings.LastIndex(trimmed, ":"); idx >= 0 {
		return trimmed[:idx]
	}
	return trimmed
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
