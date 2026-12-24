package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	httpAdapter "hydrastream/internal/adapters/primary/http"
	"hydrastream/internal/adapters/secondary/ingest"
	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
)

type spyONVIF struct {
	probeCalls atomic.Int32
}

func (s *spyONVIF) Discover(_ context.Context, _ time.Duration) ([]domain.ONVIFDevice, error) {
	return nil, nil
}
func (s *spyONVIF) ProbeDevice(_ context.Context, ip string, port int, _, _ string) (*domain.ONVIFDevice, error) {
	s.probeCalls.Add(1)
	return &domain.ONVIFDevice{
		DeviceID:  "onvif_spy_1",
		IPAddress: ip,
		Port:      port,
		XAddr:     "http://" + ip + "/onvif/device_service",
	}, nil
}
func (s *spyONVIF) GetStreamURI(_ context.Context, _, _, _, _ string) (string, error) {
	return "rtsp://admin:secret@192.168.1.25:554/main", nil
}

func TestRTSPProbeDoesNotTriggerONVIFAndTenantIsolation(t *testing.T) {
	spy := &spyONVIF{}
	devRepo := memory.NewDeviceRepository()
	srcRepo := memory.NewMediaSourceRepository()
	vault := memory.NewMemorySecretVaultForEnv(true)

	streamSvc := application.NewStreamService(memory.NewStreamRepository(), ingest.NewRTSPIngestor(), spy)
	devSvc := application.NewDeviceService(devRepo, srcRepo, spy, vault)
	srcSvc := application.NewMediaSourceService(srcRepo, streamSvc)

	h := httpAdapter.NewHandler(streamSvc)
	h.SetDeviceUseCase(devSvc)
	h.SetMediaSourceUseCase(srcSvc)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	tokenA := generateTestToken("tenant-a", "admin")
	tokenB := generateTestToken("tenant-b", "admin")

	// 1. RTSP probe must NOT invoke ONVIF ProbeDevice
	probeBody := bytes.NewBufferString(`{"url":"rtsp://127.0.0.1:65530/nonexistent"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/streams/probe", probeBody)
	req.Header.Set("Authorization", "Bearer "+tokenA)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if spy.probeCalls.Load() != 0 {
		t.Fatalf("expected RTSP probe not to trigger ONVIF auto-scan, got %d calls", spy.probeCalls.Load())
	}

	// 2. SSRF block on /api/v1/devices/probe
	ssrfReq := httptest.NewRequest(http.MethodPost, "/api/v1/devices/probe", bytes.NewBufferString(`{"ip_address":"169.254.169.254"}`))
	ssrfReq.Header.Set("Authorization", "Bearer "+tokenA)
	ssrfRec := httptest.NewRecorder()
	mux.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for SSRF metadata target, got %d: %s", ssrfRec.Code, ssrfRec.Body.String())
	}

	// 3. Register device as tenant-a and verify tenant-b cannot access it
	regReq := httptest.NewRequest(http.MethodPost, "/api/v1/devices", bytes.NewBufferString(`{"device_id":"cam-a1","kind":"manual","ip_address":"192.168.1.25"}`))
	regReq.Header.Set("Authorization", "Bearer "+tokenA)
	regRec := httptest.NewRecorder()
	mux.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", regRec.Code, regRec.Body.String())
	}

	getB := httptest.NewRequest(http.MethodGet, "/api/v1/devices/cam-a1", nil)
	getB.Header.Set("Authorization", "Bearer "+tokenB)
	recB := httptest.NewRecorder()
	mux.ServeHTTP(recB, getB)
	if recB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant device access, got %d", recB.Code)
	}

	// 4. Create source with embedded credentials must be rejected with 400
	badSrc := httptest.NewRequest(http.MethodPost, "/api/v1/sources", bytes.NewBufferString(`{"source_id":"s1","kind":"rtsp","endpoint":"rtsp://admin:pw@192.168.1.25/stream1"}`))
	badSrc.Header.Set("Authorization", "Bearer "+tokenA)
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badSrc)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for embedded credentials in endpoint, got %d", badRec.Code)
	}

	// 5. Create dependent source and verify 409 Conflict then cascade delete
	okSrc := httptest.NewRequest(http.MethodPost, "/api/v1/sources", bytes.NewBufferString(`{"source_id":"cam-a1-main","kind":"rtsp","device_id":"cam-a1","profile_token":"main"}`))
	okSrc.Header.Set("Authorization", "Bearer "+tokenA)
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okSrc)
	if okRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created for managed source, got %d: %s", okRec.Code, okRec.Body.String())
	}

	delConflict := httptest.NewRequest(http.MethodDelete, "/api/v1/devices/cam-a1", nil)
	delConflict.Header.Set("Authorization", "Bearer "+tokenA)
	delConflictRec := httptest.NewRecorder()
	mux.ServeHTTP(delConflictRec, delConflict)
	if delConflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when deleting device with dependent source, got %d", delConflictRec.Code)
	}

	delCascade := httptest.NewRequest(http.MethodDelete, "/api/v1/devices/cam-a1?cascade=true", nil)
	delCascade.Header.Set("Authorization", "Bearer "+tokenA)
	delCascadeRec := httptest.NewRecorder()
	mux.ServeHTTP(delCascadeRec, delCascade)
	if delCascadeRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 No Content for cascade delete, got %d", delCascadeRec.Code)
	}

	// 6. Verify root descriptor advertises devices & sources
	rootRec := httptest.NewRecorder()
	mux.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/", nil))
	var root map[string]any
	_ = json.Unmarshal(rootRec.Body.Bytes(), &root)
	endpoints, _ := root["endpoints"].(map[string]any)
	if endpoints["devices"] != "/api/v1/devices" || endpoints["sources"] != "/api/v1/sources" {
		t.Fatalf("root endpoints missing devices/sources: %+v", endpoints)
	}
}
