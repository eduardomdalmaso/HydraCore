package application

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/discovery"
	"hydrastream/internal/adapters/secondary/storagepool"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// SubscribeStreamRTP exposes non-blocking raw RTP packets for zero-decode WSP WebCodecs streaming.
func (s *StreamService) SubscribeStreamRTP(streamID string) (<-chan []byte, func()) {
	if src, ok := s.ingestor.(ports.RTPStreamSource); ok && src != nil {
		return src.SubscribeRTP(streamID)
	}
	ch := make(chan []byte)
	close(ch)
	return ch, func() {}
}

// SubscribeStreamAnnexB exposes complete Annex-B access units with cached GOP replay and 90kHz RTP timestamps.
func (s *StreamService) SubscribeStreamAnnexB(streamID string) (<-chan domain.AnnexBFrame, func()) {
	if src, ok := s.ingestor.(ports.AnnexBStreamSource); ok && src != nil {
		return src.SubscribeAnnexB(streamID)
	}
	ch := make(chan domain.AnnexBFrame)
	close(ch)
	return ch, func() {}
}

// SetArchiveManager attaches an initialized Recording Server ArchiveManager to StreamService.
func (s *StreamService) SetArchiveManager(mgr *storagepool.ArchiveManager) {
	s.mu.Lock()
	s.archiveMgr = mgr
	s.mu.Unlock()
}

// SetClusterPairHandler registers the runtime callback that connects NATS dynamically on /api/v1/cluster/pair.
func (s *StreamService) SetClusterPairHandler(fn func(ctx context.Context, natsURL string) error) {
	s.mu.Lock()
	s.pairCallback = fn
	s.mu.Unlock()
}

// SetDiscoveryUDPPort overrides the LAN UDP port used by DiscoverRecordingServers (default 40400).
func (s *StreamService) SetDiscoveryUDPPort(port int) {
	s.mu.Lock()
	s.discoveryPort = port
	s.mu.Unlock()
}

func (s *StreamService) getOrInitArchiveManager() (*storagepool.ArchiveManager, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.archiveMgr != nil {
		return s.archiveMgr, nil
	}
	mgr, err := storagepool.NewArchiveManager("recordings", func(level domain.LogLevel, msg string) {
		s.RecordLog(level, "storage_pool", msg, nil)
	})
	if err != nil {
		return nil, err
	}
	s.archiveMgr = mgr
	return mgr, nil
}

func (s *StreamService) GetArchiveStorageStatus(_ context.Context) (*domain.ArchiveStorageConfig, *domain.ArchiveStorageStatus, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return nil, nil, err
	}
	cfg, st := mgr.ConfigAndStatus()
	return &cfg, &st, nil
}

func (s *StreamService) UpdateArchiveStorageConfig(_ context.Context, cfg domain.ArchiveStorageConfig) (*domain.ArchiveStorageStatus, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return nil, err
	}
	st, err := mgr.UpdateConfig(cfg)
	if err != nil {
		s.RecordLog(domain.LogLevelWarn, "storage_pool", fmt.Sprintf("Rejected archive config update (%s): %v", cfg.Mode, err), nil)
		return nil, err
	}
	s.RecordLog(domain.LogLevelInfo, "storage_pool", fmt.Sprintf("Archive storage mode updated to '%s'", cfg.Mode), nil)
	return st, nil
}

func (s *StreamService) ListDiskCandidates(_ context.Context) ([]domain.DiskCandidate, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return nil, err
	}
	return mgr.ListCandidates(), nil
}

func (s *StreamService) AddStorageDisk(_ context.Context, disk domain.StorageDisk) (*domain.StorageDisk, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return nil, err
	}
	added, err := mgr.AddDisk(disk)
	if err != nil {
		return nil, err
	}
	s.RecordLog(domain.LogLevelInfo, "storage_pool", fmt.Sprintf("Added storage disk '%s' (%s, role=%s)", added.ID, added.Path, added.Role), nil)
	return added, nil
}

func (s *StreamService) RemoveStorageDisk(_ context.Context, diskID string) error {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return err
	}
	if err := mgr.RemoveDisk(diskID); err != nil {
		return err
	}
	s.RecordLog(domain.LogLevelInfo, "storage_pool", fmt.Sprintf("Removed storage disk '%s' from active rotation", diskID), nil)
	return nil
}

func (s *StreamService) UpdateStorageCleaner(_ context.Context, cfg domain.StorageCleanerConfig) (*domain.ArchiveStorageStatus, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return nil, err
	}
	return mgr.UpdateCleaner(cfg)
}

func (s *StreamService) RunStorageCleaner(ctx context.Context) (*domain.ArchiveStorageStatus, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return nil, err
	}
	return mgr.RunCleanerOnce(ctx)
}

func (s *StreamService) TriggerParityRebuild(ctx context.Context) (int, error) {
	mgr, err := s.getOrInitArchiveManager()
	if err != nil {
		return 0, err
	}
	return mgr.HealDegradedShards(ctx)
}

func (s *StreamService) ExportRecordingClip(ctx context.Context, streamID string, from, to time.Time) ([]byte, string, error) {
	s.mu.Lock()
	mgr := s.archiveMgr
	repo := s.fragRepo
	s.mu.Unlock()

	if mgr != nil {
		if b, ct, err := mgr.ExportClip(ctx, streamID, from, to); err == nil && len(b) > 0 {
			return b, ct, nil
		}
	}
	if repo == nil {
		return nil, "", domain.ErrFragmentNotFound
	}
	list, err := repo.ListByStream(ctx, streamID, from, to, 1000)
	if err != nil || len(list) == 0 {
		return nil, "", domain.ErrFragmentNotFound
	}
	sort.Slice(list, func(i, j int) bool { return list[i].StartTime.Before(list[j].StartTime) })

	var buf bytes.Buffer
	ct := "video/mp4"
	for _, f := range list {
		if f.ContentType != "" {
			ct = f.ContentType
		}
		if _, data, err := repo.FindByID(ctx, streamID, f.ID); err == nil && len(data) > 0 {
			_, _ = buf.Write(data)
		}
	}
	if buf.Len() == 0 {
		return nil, "", domain.ErrFragmentNotFound
	}
	return buf.Bytes(), ct, nil
}

func (s *StreamService) DiscoverRecordingServers(ctx context.Context) ([]domain.DiscoveredRecordingServer, error) {
	s.mu.Lock()
	port := s.discoveryPort
	s.mu.Unlock()
	return discovery.ScanRecordingServers(ctx, port, 400*time.Millisecond)
}

func (s *StreamService) PairClusterNATS(ctx context.Context, natsURL string) error {
	clean := strings.TrimSpace(natsURL)
	u, err := url.Parse(clean)
	if err != nil || (u.Scheme != "nats" && u.Scheme != "tls") || u.Host == "" {
		return fmt.Errorf("invalid nats_url %q: expected nats://host:port", natsURL)
	}
	s.mu.Lock()
	cb := s.pairCallback
	s.mu.Unlock()
	if cb == nil {
		return fmt.Errorf("runtime NATS pairing callback not configured on this instance")
	}
	if err := cb(ctx, clean); err != nil {
		return err
	}
	s.RecordLog(domain.LogLevelInfo, "cluster", fmt.Sprintf("Paired Recording Server dynamically to Master NATS (%s)", clean), nil)
	return nil
}
