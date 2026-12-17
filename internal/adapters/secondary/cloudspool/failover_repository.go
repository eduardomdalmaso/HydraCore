package cloudspool

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// FailoverStats exposes live telemetry of the Cloud Failover Spooler & Outbox WAL.
type FailoverStats struct {
	MasterOnline          bool   `json:"master_online"`
	FailoverActive        bool   `json:"failover_active"`
	PendingOutboxSegments int    `json:"pending_outbox_segments"`
	CloudUploadedSegments uint64 `json:"cloud_uploaded_segments"`
	CloudUploadedBytes    uint64 `json:"cloud_uploaded_bytes"`
	ReconciledSegments    uint64 `json:"reconciled_segments"`
}

// FailoverRepository implements ports.FragmentRepository with local hot spooling,
// autonomous S3 Cloud Failover when Master is offline, and batched Outbox WAL reconciliation.
type FailoverRepository struct {
	localRepo ports.FragmentRepository
	outbox    *OutboxWAL
	cloud     ports.ObjectStorageClient
	bucket    string
	health    ports.MasterHealthChecker
	publisher ports.RecordingEventPublisher
	cfg       domain.BulkSegmentConfig

	uploadedSegs   atomic.Uint64
	uploadedBytes  atomic.Uint64
	reconciledSegs atomic.Uint64

	mu     sync.RWMutex
	cancel context.CancelFunc
}

// NewFailoverRepository wires local hot spool + Cloud S3 client + Outbox WAL.
func NewFailoverRepository(
	baseDir string,
	bucket string,
	cloud ports.ObjectStorageClient,
	health ports.MasterHealthChecker,
	publisher ports.RecordingEventPublisher,
	cfg domain.BulkSegmentConfig,
) (*FailoverRepository, error) {
	if baseDir == "" {
		baseDir = "recordings"
	}
	return NewFailoverRepositoryWithLocal(memory.NewFragmentRepository(baseDir), baseDir, bucket, cloud, health, publisher, cfg)
}

// NewFailoverRepositoryWithLocal wraps any ports.FragmentRepository (e.g. ArchiveManager) with Cloud S3 Failover & Outbox WAL.
func NewFailoverRepositoryWithLocal(
	localRepo ports.FragmentRepository,
	outboxBaseDir string,
	bucket string,
	cloud ports.ObjectStorageClient,
	health ports.MasterHealthChecker,
	publisher ports.RecordingEventPublisher,
	cfg domain.BulkSegmentConfig,
) (*FailoverRepository, error) {
	if outboxBaseDir == "" {
		outboxBaseDir = "recordings"
	}
	wal, err := NewOutboxWAL(outboxBaseDir)
	if err != nil {
		return nil, err
	}
	return &FailoverRepository{
		localRepo: localRepo,
		outbox:    wal,
		cloud:     cloud,
		bucket:    bucket,
		health:    health,
		publisher: publisher,
		cfg:       cfg.Normalize(),
	}, nil
}

// SetPublisher updates the NATS RecordingEventPublisher dynamically (e.g. after reconnect).
func (r *FailoverRepository) SetPublisher(pub ports.RecordingEventPublisher) {
	r.mu.Lock()
	r.publisher = pub
	r.mu.Unlock()
}

// SetHealthChecker attaches or updates the MasterHealthChecker (e.g. BalancerService).
func (r *FailoverRepository) SetHealthChecker(h ports.MasterHealthChecker) {
	r.mu.Lock()
	r.health = h
	r.mu.Unlock()
}

// Start launches the background spillover & Master-recovery reconciliation worker.
func (r *FailoverRepository) Start(parentCtx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ctx, cancel := context.WithCancel(parentCtx)
	r.mu.Lock()
	r.cancel = cancel
	r.mu.Unlock()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.ReconcileOnce(ctx)
			}
		}
	}()
}

// Stop halts the background reconciliation loop cleanly.
func (r *FailoverRepository) Stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Save writes the coalesced bulk segment sequentially to local spool first, and when Master is offline,
// spills over via 1 single S3 PUT to Cloud Storage and records an atomic Outbox WAL entry.
func (r *FailoverRepository) Save(ctx context.Context, frag *domain.RecordingFragment, data []byte) error {
	if err := r.localRepo.Save(ctx, frag, data); err != nil {
		return err
	}

	masterOnline := r.isMasterOnline()
	pub := r.getPublisher()
	poolDegraded := false
	if deg, ok := r.localRepo.(interface{ IsPoolDegraded() bool }); ok && deg.IsPoolDegraded() {
		poolDegraded = true
	}

	// If local parity/mirror pool degraded at 3 AM and Cloud S3 is configured, back up segment to Cloud S3 too!
	if poolDegraded && r.cloud != nil && len(data) > 0 {
		durSec := int(math.Max(1.0, math.Round(frag.DurationSeconds)))
		objKey := domain.BuildCloudObjectKey(frag.TenantID, frag.StreamID, frag.RecordingMode, frag.StartTime, durSec)
		if err := r.cloud.PutObject(ctx, objKey, data, frag.ContentType); err == nil {
			frag.CloudKey = objKey
			frag.CloudBacked = true
			r.uploadedSegs.Add(1)
			r.uploadedBytes.Add(uint64(len(data)))
		}
	}

	// Normal mode: Master is healthy. Publish directly; only enter Outbox WAL failover if publish fails or Master is down.
	if masterOnline && pub != nil {
		durSec := int(math.Max(1.0, math.Round(frag.DurationSeconds)))
		if err := pub.PublishRecordingSegment(
			ctx, frag.TenantID, frag.StreamID, frag.RecordingMode,
			frag.StoragePath, frag.StartTime, frag.EndTime, durSec, frag.FileSizeBytes,
		); err == nil {
			return nil
		}
	}

	// Master is offline (or NATS unreachable): trigger autonomous Cloud Failover + Outbox WAL!
	durSec := int(math.Max(1.0, math.Round(frag.DurationSeconds)))
	objKey := domain.BuildCloudObjectKey(frag.TenantID, frag.StreamID, frag.RecordingMode, frag.StartTime, durSec)
	s3URI := objKey
	if r.bucket != "" {
		s3URI = fmt.Sprintf("s3://%s/%s", r.bucket, objKey)
	}

	entry := domain.OutboxSegmentEntry{
		FragmentID:      frag.ID,
		TenantID:        frag.TenantID,
		StreamID:        frag.StreamID,
		RecordingMode:   frag.RecordingMode,
		S3Key:           objKey,
		LocalSpoolPath:  frag.StoragePath,
		ContentType:     frag.ContentType,
		Codec:           frag.Codec,
		StartTime:       frag.StartTime,
		EndTime:         frag.EndTime,
		DurationSeconds: frag.DurationSeconds,
		FileSizeBytes:   frag.FileSizeBytes,
		SubFragments:    frag.SubFragments,
		CloudUploaded:   false,
		EventPublished:  false,
		CreatedAt:       time.Now().UTC(),
	}

	// 1. Persist WAL before network call so zero metadata is lost on crash.
	if err := r.outbox.Save(entry); err != nil {
		return err
	}

	// 2. Upload coalesced bulk segment in 1 single S3 PUT if Cloud client is configured.
	if r.cloud != nil && len(data) > 0 {
		if err := r.cloud.PutObject(ctx, objKey, data, frag.ContentType); err != nil {
			log.Printf("⚠️ [CloudFailover] S3 PUT deferred to background retry for '%s': %v\n", frag.ID, err)
			return nil
		}
		entry.CloudUploaded = true
		_ = r.outbox.Save(entry)
		frag.CloudKey = objKey
		frag.CloudBacked = true
		frag.StoragePath = s3URI
		r.uploadedSegs.Add(1)
		r.uploadedBytes.Add(uint64(len(data)))
	}

	return nil
}

// ReconcileOnce retries pending Cloud S3 uploads and replays Outbox WAL in batches once Master returns.
func (r *FailoverRepository) ReconcileOnce(ctx context.Context) int {
	pending, err := r.outbox.ListPending(r.cfg.ReconcileBatchSize)
	if err != nil || len(pending) == 0 {
		return 0
	}

	masterOnline := r.isMasterOnline()
	pub := r.getPublisher()
	reconciled := 0

	for _, item := range pending {
		if ctx.Err() != nil {
			break
		}
		// Step A: Ensure Cloud S3 upload completed if Cloud storage is configured.
		if !item.CloudUploaded && r.cloud != nil && item.LocalSpoolPath != "" {
			if raw, readErr := os.ReadFile(item.LocalSpoolPath); readErr == nil && len(raw) > 0 {
				if putErr := r.cloud.PutObject(ctx, item.S3Key, raw, item.ContentType); putErr == nil {
					item.CloudUploaded = true
					_ = r.outbox.Save(item)
					r.uploadedSegs.Add(1)
					r.uploadedBytes.Add(uint64(len(raw)))
				}
			}
		}

		// Step B: Once Master & NATS are back online, publish segment metadata in chronological order.
		if !masterOnline || pub == nil {
			continue
		}
		if r.cloud != nil && !item.CloudUploaded {
			continue
		}

		targetURI := item.LocalSpoolPath
		if item.CloudUploaded {
			if r.bucket != "" {
				targetURI = fmt.Sprintf("s3://%s/%s", r.bucket, item.S3Key)
			} else {
				targetURI = item.S3Key
			}
		}
		durSec := int(math.Max(1.0, math.Round(item.DurationSeconds)))
		if err := pub.PublishRecordingSegment(
			ctx, item.TenantID, item.StreamID, item.RecordingMode,
			targetURI, item.StartTime, item.EndTime, durSec, item.FileSizeBytes,
		); err == nil {
			_ = r.outbox.Remove(item.FragmentID)
			r.reconciledSegs.Add(1)
			reconciled++
		}
	}
	return reconciled
}

// FindByID serves from local hot spool first, falling back transparently to Cloud S3 if evicted locally.
func (r *FailoverRepository) FindByID(ctx context.Context, streamID, fragmentID string) (*domain.RecordingFragment, []byte, error) {
	frag, data, err := r.localRepo.FindByID(ctx, streamID, fragmentID)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 && frag.CloudBacked && frag.CloudKey != "" && r.cloud != nil {
		if cloudBytes, getErr := r.cloud.GetObject(ctx, frag.CloudKey); getErr == nil {
			data = cloudBytes
		}
	}
	return frag, data, nil
}

// ListByStream delegates to the local index.
func (r *FailoverRepository) ListByStream(ctx context.Context, streamID string, start, end time.Time, limit int) ([]*domain.RecordingFragment, error) {
	return r.localRepo.ListByStream(ctx, streamID, start, end, limit)
}

// Delete removes the fragment from the local repository and any pending Outbox WAL record.
func (r *FailoverRepository) Delete(ctx context.Context, streamID, fragmentID string) error {
	_ = r.outbox.Remove(fragmentID)
	return r.localRepo.Delete(ctx, streamID, fragmentID)
}

// HandlesRecordingEvents signals StreamService that FailoverRepository manages at-least-once Outbox WAL publishing.
func (r *FailoverRepository) HandlesRecordingEvents() bool {
	return true
}

// Stats returns live failover and outbox telemetry.
func (r *FailoverRepository) Stats() FailoverStats {
	online := r.isMasterOnline()
	return FailoverStats{
		MasterOnline:          online,
		FailoverActive:        !online,
		PendingOutboxSegments: r.outbox.Count(),
		CloudUploadedSegments: r.uploadedSegs.Load(),
		CloudUploadedBytes:    r.uploadedBytes.Load(),
		ReconciledSegments:    r.reconciledSegs.Load(),
	}
}

func (r *FailoverRepository) isMasterOnline() bool {
	r.mu.RLock()
	h := r.health
	r.mu.RUnlock()
	if h == nil {
		return true
	}
	return h.IsMasterOnline()
}

func (r *FailoverRepository) getPublisher() ports.RecordingEventPublisher {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.publisher
}
