package cloudspool

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hydrastream/internal/domain"
)

type mockMasterHealth struct {
	online atomic.Bool
}

func (m *mockMasterHealth) IsMasterOnline() bool {
	return m.online.Load()
}

type publishedEvent struct {
	streamID string
	s3Key    string
	size     int64
}

type mockRecPublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (p *mockRecPublisher) PublishRecordingSegment(
	_ context.Context, _, cameraID, _, s3Key string, _, _ time.Time, _ int, fileSizeBytes int64,
) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, publishedEvent{
		streamID: cameraID,
		s3Key:    s3Key,
		size:     fileSizeBytes,
	})
	return nil
}

func (p *mockRecPublisher) snapshot() []publishedEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := make([]publishedEvent, len(p.events))
	copy(cp, p.events)
	return cp
}

func TestCloudFailoverSpoolsToS3OnMasterCrashAndReconcilesInOrder(t *testing.T) {
	// 1. Local mock S3 server validating AWS4-HMAC-SHA256 headers and storing objects.
	var s3Mu sync.Mutex
	s3Store := make(map[string][]byte)
	var putCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=test-access/") {
			http.Error(w, "missing SigV4 authorization", http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			s3Mu.Lock()
			s3Store[r.URL.Path] = body
			s3Mu.Unlock()
			putCount.Add(1)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			s3Mu.Lock()
			b, ok := s3Store[r.URL.Path]
			s3Mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(b)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	s3Client, err := NewS3SigV4Client(S3Config{
		Endpoint:  srv.URL,
		Region:    "us-east-1",
		Bucket:    "hydravms-cloud-failover",
		AccessKey: "test-access",
		SecretKey: "test-secret",
	})
	if err != nil {
		t.Fatalf("failed to create S3 client: %v", err)
	}

	health := &mockMasterHealth{}
	health.online.Store(false) // Simulate Master CRASHED!

	pub := &mockRecPublisher{}
	tmpDir := t.TempDir()

	repo, err := NewFailoverRepository(tmpDir, "hydravms-cloud-failover", s3Client, health, pub, domain.DefaultBulkSegmentConfig())
	if err != nil {
		t.Fatalf("failed to create failover repo: %v", err)
	}

	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)

	// Save 2 coalesced bulk segments (each containing multiple 1s-5s sub-fragments) while Master is OFFLINE.
	payload1 := bytes.Repeat([]byte{0xAA}, 2048)
	frag1 := &domain.RecordingFragment{
		ID:              "bulk_cam01_1",
		TenantID:        "tenant_1",
		StreamID:        "cam_01",
		RecordingMode:   "continuous",
		StartTime:       t0,
		EndTime:         t0.Add(15 * time.Second),
		DurationSeconds: 15,
		SubFragments: []domain.MicroFragmentSpan{
			{Index: 0, OffsetBytes: 0, SizeBytes: 1024, DurationSeconds: 3, StartsWithIDR: true},
			{Index: 1, OffsetBytes: 1024, SizeBytes: 1024, DurationSeconds: 3, StartsWithIDR: true},
		},
	}
	if err := repo.Save(ctx, frag1, payload1); err != nil {
		t.Fatalf("Save frag1 failed: %v", err)
	}

	payload2 := bytes.Repeat([]byte{0xBB}, 1024)
	frag2 := &domain.RecordingFragment{
		ID:              "bulk_cam01_2",
		TenantID:        "tenant_1",
		StreamID:        "cam_01",
		RecordingMode:   "continuous",
		StartTime:       t0.Add(15 * time.Second),
		EndTime:         t0.Add(30 * time.Second),
		DurationSeconds: 15,
	}
	if err := repo.Save(ctx, frag2, payload2); err != nil {
		t.Fatalf("Save frag2 failed: %v", err)
	}

	// Verify exactly 2 single bulk PUTs hit S3, 2 entries queued in Outbox WAL, and 0 NATS events while Master is down.
	if got := putCount.Load(); got != 2 {
		t.Fatalf("expected 2 bulk S3 PUTs, got %d", got)
	}
	stats := repo.Stats()
	if !stats.FailoverActive || stats.PendingOutboxSegments != 2 || stats.CloudUploadedSegments != 2 {
		t.Fatalf("unexpected failover stats during Master outage: %+v", stats)
	}
	if len(pub.snapshot()) != 0 {
		t.Fatalf("expected 0 NATS events while Master is offline, got %d", len(pub.snapshot()))
	}

	// Now simulate Master RECOVERY!
	health.online.Store(true)
	reconciled := repo.ReconcileOnce(ctx)
	if reconciled != 2 {
		t.Fatalf("expected 2 reconciled segments on Master recovery, got %d", reconciled)
	}

	events := pub.snapshot()
	if len(events) != 2 {
		t.Fatalf("expected 2 NATS events after reconciliation, got %d", len(events))
	}
	if !strings.HasPrefix(events[0].s3Key, "s3://hydravms-cloud-failover/tenant_1/cam_01/continuous/") {
		t.Fatalf("expected s3:// URI in reconciled event, got %q", events[0].s3Key)
	}
	if events[0].size != 2048 || events[1].size != 1024 {
		t.Fatalf("expected chronological replay order (2048 then 1024), got %+v", events)
	}
	if repo.Stats().PendingOutboxSegments != 0 {
		t.Fatalf("expected Outbox WAL to be empty after reconciliation, got %d", repo.Stats().PendingOutboxSegments)
	}
}
