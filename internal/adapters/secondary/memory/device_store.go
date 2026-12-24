package memory

import (
	"context"
	"sync"

	"hydrastream/internal/domain"
)

// DeviceRepository is a thread-safe, tenant-isolated in-memory store for managed Devices.
type DeviceRepository struct {
	mu      sync.RWMutex
	devices map[string]*domain.Device // key: tenantID + "\x00" + deviceID
}

// NewDeviceRepository constructs an empty in-memory DeviceRepository.
func NewDeviceRepository() *DeviceRepository {
	return &DeviceRepository{
		devices: make(map[string]*domain.Device),
	}
}

func deviceKey(tenantID, deviceID string) string {
	return tenantID + "\x00" + deviceID
}

func cloneDevice(d *domain.Device) *domain.Device {
	if d == nil {
		return nil
	}
	cp := *d
	if d.CredentialRef != nil {
		ref := *d.CredentialRef
		cp.CredentialRef = &ref
	}
	if d.Profiles != nil {
		cp.Profiles = make([]domain.DeviceProfile, len(d.Profiles))
		copy(cp.Profiles, d.Profiles)
	}
	return &cp
}

// Create inserts a new Device under its tenant namespace, returning domain.ErrAlreadyExists on collision.
func (r *DeviceRepository) Create(_ context.Context, dev *domain.Device) error {
	if err := dev.Validate(); err != nil {
		return err
	}
	k := deviceKey(dev.TenantID, dev.DeviceID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.devices[k]; exists {
		return domain.ErrAlreadyExists
	}
	r.devices[k] = cloneDevice(dev)
	return nil
}

// Save upserts a Device idempotently under its tenant namespace.
func (r *DeviceRepository) Save(_ context.Context, dev *domain.Device) error {
	if err := dev.Validate(); err != nil {
		return err
	}
	r.mu.Lock()
	r.devices[deviceKey(dev.TenantID, dev.DeviceID)] = cloneDevice(dev)
	r.mu.Unlock()
	return nil
}

// FindByID returns a copy of the Device owned by tenantID, or domain.ErrDeviceNotFound.
func (r *DeviceRepository) FindByID(_ context.Context, tenantID, deviceID string) (*domain.Device, error) {
	r.mu.RLock()
	d, ok := r.devices[deviceKey(tenantID, deviceID)]
	r.mu.RUnlock()
	if !ok {
		return nil, domain.ErrDeviceNotFound
	}
	return cloneDevice(d), nil
}

// ListByTenant returns copies of all Devices owned by tenantID.
func (r *DeviceRepository) ListByTenant(_ context.Context, tenantID string) ([]*domain.Device, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*domain.Device, 0)
	for _, d := range r.devices {
		if tenantID == "" || d.TenantID == tenantID {
			out = append(out, cloneDevice(d))
		}
	}
	return out, nil
}

// Delete removes the Device owned by tenantID, or returns domain.ErrDeviceNotFound.
func (r *DeviceRepository) Delete(_ context.Context, tenantID, deviceID string) error {
	k := deviceKey(tenantID, deviceID)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.devices[k]; !ok {
		return domain.ErrDeviceNotFound
	}
	delete(r.devices, k)
	return nil
}
