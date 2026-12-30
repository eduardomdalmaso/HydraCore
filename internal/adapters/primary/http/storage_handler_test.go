package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	httpAdapter "hydrastream/internal/adapters/primary/http"
	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/adapters/secondary/storagepool"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
)

func TestStoragePoolParityAPIExportAndLivePairing(t *testing.T) {
	root := t.TempDir()
	initDir := filepath.Join(root, "init")
	d1 := filepath.Join(root, "d1")
	d2 := filepath.Join(root, "d2")
	d3 := filepath.Join(root, "d3")

	archiveMgr, err := storagepool.NewArchiveManager(initDir, nil)
	if err != nil {
		t.Fatalf("NewArchiveManager failed: %v", err)
	}
	// Add first disk with explicit simulated device ID via service/API.
	svc := application.NewStreamService(memory.NewStreamRepository(), nil, nil)
	svc.SetArchiveManager(archiveMgr)
	svc.SetFragmentRepository(archiveMgr)

	var pairedURL string
	svc.SetClusterPairHandler(func(_ context.Context, natsURL string) error {
		pairedURL = natsURL
		return nil
	})

	_ = svc.RegisterStream(context.Background(), &domain.Stream{
		StreamID:  "cam_export_01",
		TenantID:  "00000000-0000-0000-0000-000000000001",
		SourceURL: "synthetic://export",
	})

	mux := http.NewServeMux()
	httpAdapter.NewHandler(svc).RegisterRoutes(mux)
	token := generateTestToken("00000000-0000-0000-0000-000000000001", "admin")

	doJSON := func(method, path string, payload interface{}) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Forbidden system path must be rejected with HTTP 400 on the current OS!
	forbiddenPath := "/etc"
	if runtime.GOOS == "windows" {
		forbiddenPath = `C:\Windows`
	}
	if rec := doJSON(http.MethodPost, "/api/v1/storage/disks", map[string]string{"path": forbiddenPath}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for %s, got %d", forbiddenPath, rec.Code)
	}

	// 2. Add 3 compatible disks via POST /api/v1/storage/disks and activate XOR Parity via PUT /api/v1/storage/config!
	for i, p := range []string{d1, d2, d3} {
		rec := doJSON(http.MethodPost, "/api/v1/storage/disks", map[string]interface{}{
			"id":     "disk_api_" + string(rune('1'+i)),
			"path":   p,
			"device": "sim_nvme_" + string(rune('1'+i)),
			"role":   "hot",
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("add disk %d failed (%d): %s", i+1, rec.Code, rec.Body.String())
		}
	}
	// Remove initial default disk if still present so only our 3 distinct-device disks remain.
	_ = doJSON(http.MethodDelete, "/api/v1/storage/disks/disk_default", nil)

	recCfg := doJSON(http.MethodPut, "/api/v1/storage/config", map[string]interface{}{
		"mode": "parity",
	})
	if recCfg.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/storage/config(parity) failed (%d): %s", recCfg.Code, recCfg.Body.String())
	}

	// 3. Save 2 segments and export concatenated clip directly over :8080!
	t0 := time.Date(2026, 12, 17, 16, 0, 0, 0, time.UTC)
	_ = svc.SaveRecordingFragment(context.Background(), &domain.RecordingFragment{
		ID: "exp_1", StreamID: "cam_export_01", StartTime: t0, EndTime: t0.Add(5 * time.Second), DurationSeconds: 5,
	}, []byte("PART_ONE_"))
	_ = svc.SaveRecordingFragment(context.Background(), &domain.RecordingFragment{
		ID: "exp_2", StreamID: "cam_export_01", StartTime: t0.Add(5 * time.Second), EndTime: t0.Add(10 * time.Second), DurationSeconds: 5,
	}, []byte("PART_TWO"))

	recExp := doJSON(http.MethodGet, "/api/v1/streams/cam_export_01/recordings/export", nil)
	if recExp.Code != http.StatusOK || recExp.Body.String() != "PART_ONE_PART_TWO" {
		t.Fatalf("unexpected clip export (%d): %q", recExp.Code, recExp.Body.String())
	}

	// 4. Live NATS Pairing via POST /api/v1/cluster/pair!
	recPair := doJSON(http.MethodPost, "/api/v1/cluster/pair", map[string]string{
		"nats_url": "nats://10.0.0.50:4222",
	})
	if recPair.Code != http.StatusOK || pairedURL != "nats://10.0.0.50:4222" {
		t.Fatalf("POST /api/v1/cluster/pair failed (%d): %s", recPair.Code, recPair.Body.String())
	}
}
