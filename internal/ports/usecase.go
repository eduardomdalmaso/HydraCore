package ports

import (
	"context"
	"time"

	"hydrastream/internal/domain"
)


// StreamUseCase defines primary port interface for application services.
type StreamUseCase interface {
	RegisterStream(ctx context.Context, stream *domain.Stream) error
	GetStream(ctx context.Context, streamID string) (*domain.Stream, error)
	ListStreams(ctx context.Context, searchQuery, tenantFilter, sortBy string, page, limit int) ([]*domain.Stream, int, error)
	DeleteStream(ctx context.Context, streamID string) error
	AcquireStream(ctx context.Context, streamID, consumerID string) (int, error)
	ReleaseStream(ctx context.Context, streamID, consumerID string) (int, error)
	UpdateConsumer(ctx context.Context, streamID, analyticType string, targetFPS float64, format string) error
	GetClusterTopology(ctx context.Context, streamID string) (*domain.ClusterTopology, error)
	GetSystemInfo(ctx context.Context) (*domain.SystemInfo, error)
	GetControlPanelTelemetry(ctx context.Context) (*domain.ControlPanelTelemetry, error)
	GetIngestStats(ctx context.Context, streamID string) (*domain.IngestStats, error)
	ListActiveIngests(ctx context.Context) ([]*domain.IngestStats, error)
	InjectChaos(ctx context.Context, injection *domain.ChaosInjection) (*domain.ChaosResult, error)
	ResetChaos(ctx context.Context) error

	// Observability, Health & Telemetry
	GetHealth(ctx context.Context) (*domain.SystemHealth, error)
	GetHardwareTelemetry(ctx context.Context) (*domain.HardwareTelemetry, error)
	GetUnifiedTelemetry(ctx context.Context) (*domain.UnifiedTelemetry, error)
	GetClusterMetrics(ctx context.Context) (*domain.ClusterMetricsSnapshot, error)
	GetLogs(ctx context.Context, filter domain.LogFilter) (*domain.LogQueryResult, error)
	GetErrorSummary(ctx context.Context) (*domain.ErrorSummary, error)
	RecordLog(level domain.LogLevel, component, message string, details map[string]interface{})

	// ONVIF discovery and probing
	DiscoverONVIFDevices(ctx context.Context) ([]domain.ONVIFDevice, error)
	ProbeONVIFDevice(ctx context.Context, req domain.ONVIFProbeRequest) (*domain.ONVIFDevice, error)

	// Recording Fragments (Video Segments)
	SaveRecordingFragment(ctx context.Context, frag *domain.RecordingFragment, data []byte) error
	GetRecordingFragment(ctx context.Context, streamID, fragmentID string) (*domain.RecordingFragment, []byte, error)
	ListRecordingFragments(ctx context.Context, streamID string, start, end time.Time, limit int) ([]*domain.RecordingFragment, error)

	// WebRTC HTTP Egress Protocol (WHEP)
	HandleWHEPOffer(ctx context.Context, streamID string, sdpOffer string) (*domain.WHEPAnswer, error)
	HandleWHEPPatch(ctx context.Context, streamID, sessionID string, patchData string) error
	HandleWHEPDelete(ctx context.Context, streamID, sessionID string) error

	// Stream Diagnostics & Anomaly Detection
	GetStreamDiagnostics(ctx context.Context, streamID string) (*domain.AppError, error)
	GetSystemDiagnostics(ctx context.Context) ([]*domain.AppError, error)

	// Recording Server Archive Storage (Multi-Disk JBOD/Mirror/Parity, S3 & Cleaner)
	GetArchiveStorageStatus(ctx context.Context) (*domain.ArchiveStorageConfig, *domain.ArchiveStorageStatus, error)
	UpdateArchiveStorageConfig(ctx context.Context, cfg domain.ArchiveStorageConfig) (*domain.ArchiveStorageStatus, error)
	ListDiskCandidates(ctx context.Context) ([]domain.DiskCandidate, error)
	AddStorageDisk(ctx context.Context, disk domain.StorageDisk) (*domain.StorageDisk, error)
	RemoveStorageDisk(ctx context.Context, diskID string) error
	UpdateStorageCleaner(ctx context.Context, cfg domain.StorageCleanerConfig) (*domain.ArchiveStorageStatus, error)
	RunStorageCleaner(ctx context.Context) (*domain.ArchiveStorageStatus, error)
	TriggerParityRebuild(ctx context.Context) (int, error)
	ExportRecordingClip(ctx context.Context, streamID string, from, to time.Time) ([]byte, string, error)

	// Recording Server LAN Auto-Discovery (40400/UDP) & Live NATS Pairing
	DiscoverRecordingServers(ctx context.Context) ([]domain.DiscoveredRecordingServer, error)
	PairClusterNATS(ctx context.Context, natsURL string) error
	SubscribeStreamRTP(streamID string) (<-chan []byte, func())
	SubscribeStreamAnnexB(streamID string) (<-chan domain.AnnexBFrame, func())
}


