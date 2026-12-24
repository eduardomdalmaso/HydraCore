package memory

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"

	"hydrastream/internal/adapters/secondary/vault"
	"hydrastream/internal/domain"
)

// FileDeviceRepository wraps DeviceRepository with atomic 0600 JSON persistence so managed Devices
// (carrying only opaque CredentialRefs) survive restarts alongside HYDRA_VAULT_FILE.
type FileDeviceRepository struct {
	*DeviceRepository
	persistMu sync.Mutex
	filePath  string
}

// NewFileDeviceRepository loads existing devices from filePath (if present) and persists every mutation atomically.
func NewFileDeviceRepository(filePath string) (*FileDeviceRepository, error) {
	r := &FileDeviceRepository{
		DeviceRepository: NewDeviceRepository(),
		filePath:         strings.TrimSpace(filePath),
	}
	if r.filePath != "" {
		data, err := os.ReadFile(r.filePath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if len(data) > 0 {
			var list []*domain.Device
			if err := json.Unmarshal(data, &list); err != nil {
				return nil, err
			}
			for _, d := range list {
				if d != nil {
					_ = r.DeviceRepository.Save(context.Background(), d)
				}
			}
		}
	}
	return r, nil
}

func (r *FileDeviceRepository) Create(ctx context.Context, dev *domain.Device) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	if err := r.DeviceRepository.Create(ctx, dev); err != nil {
		return err
	}
	return r.flush()
}

func (r *FileDeviceRepository) Save(ctx context.Context, dev *domain.Device) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	if err := r.DeviceRepository.Save(ctx, dev); err != nil {
		return err
	}
	return r.flush()
}

func (r *FileDeviceRepository) Delete(ctx context.Context, tenantID, deviceID string) error {
	r.persistMu.Lock()
	defer r.persistMu.Unlock()
	if err := r.DeviceRepository.Delete(ctx, tenantID, deviceID); err != nil {
		return err
	}
	return r.flush()
}

func (r *FileDeviceRepository) flush() error {
	if r.filePath == "" {
		return nil
	}
	all, err := r.DeviceRepository.ListByTenant(context.Background(), "")
	if err != nil {
		return err
	}
	raw, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	return vault.WriteFileAtomic(r.filePath, raw)
}
