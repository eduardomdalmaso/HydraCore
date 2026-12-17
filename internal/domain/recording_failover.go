package domain

import (
	"fmt"
	"strings"
	"time"
)

// MicroFragmentSpan indexes a 1s-5s IDR-aligned sub-fragment inside a coalesced bulk segment.
type MicroFragmentSpan struct {
	Index           int       `json:"index"`
	OffsetBytes     int64     `json:"offset_bytes"`
	SizeBytes       int64     `json:"size_bytes"`
	StartTime       time.Time `json:"start_time"`
	DurationSeconds float64   `json:"duration_seconds"`
	StartsWithIDR   bool      `json:"starts_with_idr"`
}

// BulkSegmentConfig defines dynamic micro-fragment (1s-5s) and bulk coalescing thresholds.
type BulkSegmentConfig struct {
	MinMicroDuration   time.Duration `json:"min_micro_duration"`
	MaxMicroDuration   time.Duration `json:"max_micro_duration"`
	BulkFlushDuration  time.Duration `json:"bulk_flush_duration"`
	BulkMaxBytes       int64         `json:"bulk_max_bytes"`
	PreBufferDuration  time.Duration `json:"pre_buffer_duration"`
	ReconcileBatchSize int           `json:"reconcile_batch_size"`
}

// DefaultBulkSegmentConfig returns safe defaults (1s-5s micro-fragments, 15s or 4MB bulk flush).
func DefaultBulkSegmentConfig() BulkSegmentConfig {
	return BulkSegmentConfig{
		MinMicroDuration:   1 * time.Second,
		MaxMicroDuration:   5 * time.Second,
		BulkFlushDuration:  15 * time.Second,
		BulkMaxBytes:       4 * 1024 * 1024,
		PreBufferDuration:  5 * time.Second,
		ReconcileBatchSize: 100,
	}
}

// Normalize ensures BulkSegmentConfig boundaries remain valid and deterministic.
func (c BulkSegmentConfig) Normalize() BulkSegmentConfig {
	def := DefaultBulkSegmentConfig()
	if c.MinMicroDuration <= 0 {
		c.MinMicroDuration = def.MinMicroDuration
	}
	if c.MaxMicroDuration < c.MinMicroDuration {
		c.MaxMicroDuration = def.MaxMicroDuration
		if c.MaxMicroDuration < c.MinMicroDuration {
			c.MaxMicroDuration = c.MinMicroDuration * 5
		}
	}
	if c.BulkFlushDuration < c.MaxMicroDuration {
		c.BulkFlushDuration = def.BulkFlushDuration
		if c.BulkFlushDuration < c.MaxMicroDuration {
			c.BulkFlushDuration = c.MaxMicroDuration * 3
		}
	}
	if c.BulkMaxBytes <= 0 {
		c.BulkMaxBytes = def.BulkMaxBytes
	}
	if c.PreBufferDuration <= 0 {
		c.PreBufferDuration = def.PreBufferDuration
	}
	if c.ReconcileBatchSize <= 0 {
		c.ReconcileBatchSize = def.ReconcileBatchSize
	}
	return c
}

// ShouldCutMicroFragment decides deterministically when to close the current 1s-5s micro-fragment.
// It waits at least MinMicroDuration for a clean IDR keyframe, or forces a cut at MaxMicroDuration.
func ShouldCutMicroFragment(elapsed time.Duration, isIDR bool, cfg BulkSegmentConfig) bool {
	cfg = cfg.Normalize()
	if elapsed < cfg.MinMicroDuration {
		return false
	}
	if isIDR {
		return true
	}
	return elapsed >= cfg.MaxMicroDuration
}

// ShouldFlushBulk decides when accumulated RAM micro-fragments should be flushed sequentially.
func ShouldFlushBulk(totalElapsed time.Duration, totalBytes int64, cfg BulkSegmentConfig) bool {
	cfg = cfg.Normalize()
	if totalBytes <= 0 {
		return false
	}
	return totalElapsed >= cfg.BulkFlushDuration || totalBytes >= cfg.BulkMaxBytes
}

// BuildCloudObjectKey builds the canonical vms-recording object hierarchy key:
// {tenant_id}/{camera_id}/{mode}/{YYYY}/{MM}/{DD}/{YYYYMMDD_HHMMSS}_{duration_s}.mp4
func BuildCloudObjectKey(tenantID, streamID, mode string, start time.Time, durationSec int) string {
	cleanTenant := sanitizeKeySegment(tenantID, "00000000-0000-0000-0000-000000000001")
	cleanStream := sanitizeKeySegment(streamID, "unknown_stream")
	cleanMode := sanitizeKeySegment(strings.ToLower(mode), "continuous")
	if durationSec <= 0 {
		durationSec = 1
	}
	t := start.UTC()
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return fmt.Sprintf(
		"%s/%s/%s/%04d/%02d/%02d/%s_%ds.mp4",
		cleanTenant,
		cleanStream,
		cleanMode,
		t.Year(),
		int(t.Month()),
		t.Day(),
		t.Format("20060102_150405"),
		durationSec,
	)
}

func sanitizeKeySegment(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "/")
	s = strings.ReplaceAll(s, "..", "")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	if s == "" {
		return fallback
	}
	return s
}

// OutboxSegmentEntry represents a durable WAL record queued on a Slave during Master outage.
type OutboxSegmentEntry struct {
	FragmentID      string              `json:"fragment_id"`
	TenantID        string              `json:"tenant_id"`
	StreamID        string              `json:"stream_id"`
	RecordingMode   string              `json:"recording_mode"`
	S3Key           string              `json:"s3_key"`
	LocalSpoolPath  string              `json:"local_spool_path,omitempty"`
	ContentType     string              `json:"content_type,omitempty"`
	Codec           string              `json:"codec,omitempty"`
	StartTime       time.Time           `json:"start_time"`
	EndTime         time.Time           `json:"end_time"`
	DurationSeconds float64             `json:"duration_seconds"`
	FileSizeBytes   int64               `json:"file_size_bytes"`
	SubFragments    []MicroFragmentSpan `json:"sub_fragments,omitempty"`
	CloudUploaded   bool                `json:"cloud_uploaded"`
	EventPublished  bool                `json:"event_published"`
	CreatedAt       time.Time           `json:"created_at"`
}
