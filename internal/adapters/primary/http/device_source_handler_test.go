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

func TestHardeningV32SSRFAuthRBACAndTenantIsolation(t *testing.T) {
	spy := &spyONVIF{}
	devRepo := memory.NewDeviceRepository()
	srcRepo := memory.NewMediaSourceRepository()
	vault := memory.NewMemorySecretVaultForEnv(true)

	streamSvc := application.NewStreamService(memory.NewStreamRepository(), ingest.NewRTSPIngestor(), spy)
	devSvc := application.NewDeviceService(devRepo, srcRepo, spy, vault)
	srcSvc := application.NewMediaSourceService(srcRepo, streamSvc)
	srcSvc.AttachDeviceCoordination(devRepo, devSvc.SharedLocker())

	h := httpAdapter.NewHandler(streamSvc)
	h.SetDeviceUseCase(devSvc)
	h.SetMediaSourceUseCase(srcSvc)

	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	adminA := generateTestToken("tenant-a", "admin")
	adminB := generateTestToken("tenant-b", "admin")
	viewerA := generateTestToken("tenant-a", "viewer")

	// 1. Loopback without token must be 401 when ALLOW_LOCAL_AUTH_BYPASS is not set
	t.Setenv("HYDRA_ENV", "")
	t.Setenv("ALLOW_LOCAL_AUTH_BYPASS", "")
	noAuth := httptest.NewRequest(http.MethodGet, "/api/v1/devices", nil)
	noAuth.RemoteAddr = "127.0.0.1:54321"
	noAuthRec := httptest.NewRecorder()
	mux.ServeHTTP(noAuthRec, noAuth)
	if noAuthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated loopback, got %d", noAuthRec.Code)
	}

	// 2. Viewer role blocked (403) on new and legacy probe/discover routes
	for _, route := range []string{
		"/api/v1/devices/probe",
		"/api/v1/devices/discover",
		"/api/v1/onvif/probe",
		"/api/v1/onvif/discover",
		"/api/v1/streams/probe",
	} {
		req := httptest.NewRequest(http.MethodPost, route, bytes.NewBufferString(`{}`))
		req.Header.Set("Authorization", "Bearer "+viewerA)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for viewer on %s, got %d", route, rec.Code)
		}
	}

	// 3. SSRF block (403) on /streams/probe (file:// and metadata IP) and /onvif/probe alias
	for _, tc := range []struct {
		route string
		body  string
	}{
		{"/api/v1/streams/probe", `{"url":"file:///etc/passwd"}`},
		{"/api/v1/streams/probe", `{"url":"rtsp://169.254.169.254:554/stream1"}`},
		{"/api/v1/onvif/probe", `{"ip_address":"169.254.169.254"}`},
		{"/api/v1/devices/probe", `{"ip_address":"169.254.169.254"}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.route, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer "+adminA)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s %s, got %d: %s", tc.route, tc.body, rec.Code, rec.Body.String())
		}
	}
	if spy.probeCalls.Load() != 0 {
		t.Fatalf("expected RTSP probe not to invoke ONVIF, got %d calls", spy.probeCalls.Load())
	}

	// 4. Create device -> duplicate returns 409 Conflict -> tenant-b gets 404
	createBody := `{"device_id":"cam-a1","kind":"manual","ip_address":"192.168.1.25"}`
	req1 := httptest.NewRequest(http.MethodPost, "/api/v1/devices", bytes.NewBufferString(createBody))
	req1.Header.Set("Authorization", "Bearer "+adminA)
	rec1 := httptest.NewRecorder()
	mux.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", rec1.Code, rec1.Body.String())
	}
	reqDup := httptest.NewRequest(http.MethodPost, "/api/v1/devices", bytes.NewBufferString(createBody))
	reqDup.Header.Set("Authorization", "Bearer "+adminA)
	recDup := httptest.NewRecorder()
	mux.ServeHTTP(recDup, reqDup)
	if recDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on duplicate POST /devices, got %d", recDup.Code)
	}
	getB := httptest.NewRequest(http.MethodGet, "/api/v1/devices/cam-a1", nil)
	getB.Header.Set("Authorization", "Bearer "+adminB)
	recB := httptest.NewRecorder()
	mux.ServeHTTP(recB, getB)
	if recB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recB.Code)
	}

	// 5. Query password in Endpoint rejected (400)
	badSrc := httptest.NewRequest(http.MethodPost, "/api/v1/sources", bytes.NewBufferString(`{"source_id":"s1","kind":"rtsp","endpoint":"rtsp://192.168.1.25/stream1?password=pw"}`))
	badSrc.Header.Set("Authorization", "Bearer "+adminA)
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, badSrc)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for query password in endpoint, got %d", badRec.Code)
	}

	// 6. Managed source + 409 Conflict on delete + cascade delete
	okSrc := httptest.NewRequest(http.MethodPost, "/api/v1/sources", bytes.NewBufferString(`{"source_id":"cam-a1-main","kind":"rtsp","device_id":"cam-a1","profile_token":"main"}`))
	okSrc.Header.Set("Authorization", "Bearer "+adminA)
	okRec := httptest.NewRecorder()
	mux.ServeHTTP(okRec, okSrc)
	if okRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", okRec.Code, okRec.Body.String())
	}
	delConflict := httptest.NewRequest(http.MethodDelete, "/api/v1/devices/cam-a1", nil)
	delConflict.Header.Set("Authorization", "Bearer "+adminA)
	delConflictRec := httptest.NewRecorder()
	mux.ServeHTTP(delConflictRec, delConflict)
	if delConflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", delConflictRec.Code)
	}
	delCascade := httptest.NewRequest(http.MethodDelete, "/api/v1/devices/cam-a1?cascade=true", nil)
	delCascade.Header.Set("Authorization", "Bearer "+adminA)
	delCascadeRec := httptest.NewRecorder()
	mux.ServeHTTP(delCascadeRec, delCascade)
	if delCascadeRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 No Content, got %d", delCascadeRec.Code)
	}

	// 7. Root descriptor advertises devices & sources
	rootRec := httptest.NewRecorder()
	mux.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/", nil))
	var root map[string]any
	_ = json.Unmarshal(rootRec.Body.Bytes(), &root)
	endpoints, _ := root["endpoints"].(map[string]any)
	if endpoints["devices"] != "/api/v1/devices" || endpoints["sources"] != "/api/v1/sources" {
		t.Fatalf("root endpoints missing devices/sources: %+v", endpoints)
	}
}
