package storagepool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

type persistedPoolState struct {
	Config  domain.ArchiveStorageConfig `json:"config"`
	Cleaner domain.StorageCleanerConfig `json:"cleaner"`
	Disks   []domain.StorageDisk        `json:"disks"`
}

type indexedFragment struct {
	frag     *domain.RecordingFragment
	mode     domain.ArchiveMode
	paths    []string
	diskIDs  []string
	s3Object string
}

// ArchiveManager implements ports.FragmentRepository with API-controlled Multi-Disk JBOD,
// Mirror (1:1), Parity (N-1 + 1 XOR with self-healing rebuild), S3, and 95% Auto-Pause Cleaner.
type ArchiveManager struct {
	mu          sync.RWMutex
	stateFile   string
	config      domain.ArchiveStorageConfig
	cleaner     domain.StorageCleanerConfig
	disks       []domain.StorageDisk
	s3Client    ports.ObjectStorageClient
	index       map[string]map[string]*indexedFragment
	degradedMsg string

	usageOverride map[string]float64
	alertFn       func(level domain.LogLevel, msg string)

	purgedCount  atomic.Uint64
	healedShards atomic.Uint64
	pausedQuota  atomic.Bool
	lastCleaned  *time.Time
	cancel       context.CancelFunc
}

// NewArchiveManager loads or initializes a Recording Server's Archive Storage state.
func NewArchiveManager(defaultDir string, alertFn func(domain.LogLevel, string)) (*ArchiveManager, error) {
	if strings.TrimSpace(defaultDir) == "" {
		defaultDir = "recordings"
	}
	if err := os.MkdirAll(defaultDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create archive base dir: %w", err)
	}

	m := &ArchiveManager{
		stateFile: filepath.Join(defaultDir, "recording_server_storage.json"),
		config: domain.ArchiveStorageConfig{
			Mode:      domain.ArchiveModeJBOD,
			UpdatedAt: time.Now().UTC(),
		},
		cleaner: domain.DefaultStorageCleanerConfig(),
		index:   make(map[string]map[string]*indexedFragment),
		alertFn: alertFn,
	}

	if err := m.loadState(); err != nil || len(m.disks) == 0 {
		dev, fs := resolveMountDeviceAndFS(defaultDir)
		m.disks = []domain.StorageDisk{{
			ID:          "disk_default",
			Path:        filepath.Clean(defaultDir),
			Device:      dev,
			Role:        domain.DiskRoleHot,
			Filesystem:  fs,
			MaxUsagePct: 90.0,
			Enabled:     true,
			Online:      true,
			AddedAt:     time.Now().UTC(),
		}}
		_ = m.saveStateLocked()
	}
	m.mu.Lock()
	m.rebuildS3ClientLocked()
	m.refreshDiskStatsLocked()
	m.mu.Unlock()
	return m, nil
}

// AddDisk validates write access and adds a physical disk mount at runtime without restarting the engine.
func (m *ArchiveManager) AddDisk(req domain.StorageDisk) (*domain.StorageDisk, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(req.Path))
	if cleanPath == "" || cleanPath == "." || isForbiddenSystemPath(cleanPath) {
		return nil, fmt.Errorf("forbidden or invalid disk path %q", req.Path)
	}
	if err := os.MkdirAll(cleanPath, 0755); err != nil {
		return nil, fmt.Errorf("cannot access disk path %q: %w", cleanPath, err)
	}
	probeFile := filepath.Join(cleanPath, ".hydra_write_probe")
	if err := os.WriteFile(probeFile, []byte("ok"), 0644); err != nil {
		return nil, fmt.Errorf("disk path %q is not writable: %w", cleanPath, err)
	}
	_ = os.Remove(probeFile)

	m.mu.Lock()
	for _, existing := range m.disks {
		if filepath.Clean(existing.Path) == cleanPath {
			m.mu.Unlock()
			return nil, fmt.Errorf("disk path %q is already registered as %q", cleanPath, existing.ID)
		}
	}

	dev, fs := resolveMountDeviceAndFS(cleanPath)
	if strings.TrimSpace(req.Device) != "" {
		dev = strings.TrimSpace(req.Device)
	}
	if strings.TrimSpace(req.Filesystem) != "" {
		fs = strings.TrimSpace(req.Filesystem)
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = fmt.Sprintf("disk_%d", len(m.disks)+1)
	}
	role := req.Role
	if role != domain.DiskRoleWarm {
		role = domain.DiskRoleHot
	}
	maxPct := req.MaxUsagePct
	if maxPct <= 0 || maxPct > 95 {
		maxPct = 90.0
	}

	disk := domain.StorageDisk{
		ID:          id,
		Path:        cleanPath,
		Device:      dev,
		Role:        role,
		Filesystem:  fs,
		MaxUsagePct: maxPct,
		Enabled:     true,
		Online:      true,
		AddedAt:     time.Now().UTC(),
	}
	m.disks = append(m.disks, disk)
	m.refreshDiskStatsLocked()
	_ = m.saveStateLocked()
	needHeal := m.config.Mode == domain.ArchiveModeParity
	out := m.disks[len(m.disks)-1]
	m.mu.Unlock()

	if needHeal {
		m.triggerAsyncHeal()
	}
	return &out, nil
}

// RemoveDisk disables future writes on diskID while keeping historical fragments readable.
func (m *ArchiveManager) RemoveDisk(diskID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	idx := -1
	enabledCount := 0
	for i, d := range m.disks {
		if d.Enabled {
			enabledCount++
		}
		if d.ID == diskID {
			idx = i
		}
	}
	if idx == -1 {
		return fmt.Errorf("storage disk %q not found", diskID)
	}
	if enabledCount <= 1 && (m.config.Mode == domain.ArchiveModeJBOD || m.config.Mode == "") {
		return fmt.Errorf("cannot remove the last active disk in local storage mode")
	}
	m.disks = append(m.disks[:idx], m.disks[idx+1:]...)
	m.refreshDiskStatsLocked()
	return m.saveStateLocked()
}

// ListCandidates lists mounted physical host partitions and marks whether each is already in the pool.
func (m *ArchiveManager) ListCandidates() []domain.DiskCandidate {
	m.mu.RLock()
	reg := make(map[string]bool, len(m.disks))
	for _, d := range m.disks {
		reg[filepath.Clean(d.Path)] = true
	}
	m.mu.RUnlock()
	return discoverMountedCandidates(reg)
}

// UpdateConfig switches archive mode (jbod_spillover, mirror, parity, internal_s3, external_s3) via API at runtime.
func (m *ArchiveManager) UpdateConfig(cfg domain.ArchiveStorageConfig) (*domain.ArchiveStorageStatus, error) {
	if cfg.Mode == "" {
		cfg.Mode = domain.ArchiveModeJBOD
	}
	m.mu.Lock()
	m.refreshDiskStatsLocked()
	if cfg.S3SecretKey == "********" || cfg.S3SecretKey == "" {
		cfg.S3SecretKey = m.config.S3SecretKey
	}
	if err := domain.ValidatePoolCompatibility(cfg.Mode, m.disks, cfg.StrictSizeCheck); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if cfg.Mode == domain.ArchiveModeInternalS3 || cfg.Mode == domain.ArchiveModeExternalS3 {
		ep := cfg.ResolveS3Endpoint()
		if ep == "" || strings.TrimSpace(cfg.S3Bucket) == "" {
			m.mu.Unlock()
			return nil, fmt.Errorf("s3_endpoint (or s3_host) and s3_bucket are required for mode %q", cfg.Mode)
		}
	}
	cfg.UpdatedAt = time.Now().UTC()
	m.config = cfg
	m.degradedMsg = ""
	m.rebuildS3ClientLocked()
	_ = m.saveStateLocked()
	st := m.statusLocked()
	m.mu.Unlock()
	return &st, nil
}

// ConfigAndStatus returns a safe copy of current config (with secret masked) and live storage status.
func (m *ArchiveManager) ConfigAndStatus() (domain.ArchiveStorageConfig, domain.ArchiveStorageStatus) {
	m.mu.Lock()
	m.refreshDiskStatsLocked()
	cfg := m.config
	if cfg.S3SecretKey != "" {
		cfg.S3SecretKey = "********"
	}
	st := m.statusLocked()
	m.mu.Unlock()
	return cfg, st
}
