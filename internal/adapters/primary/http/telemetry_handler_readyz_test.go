package http_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReadyzReflectsMediaEngineHealth(t *testing.T) {
	mux := setupTestServer()

	// 1. Engine offline -> 503 NOT_READY with media_engine="down".
	t.Run("down_returns_503", func(t *testing.T) {
		t.Setenv("HYDRA_CONTROL_SOCK", filepath.Join(t.TempDir(), "missing.sock"))
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503 when engine is down, got %d (%s)", rec.Code, rec.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if body["status"] != "NOT_READY" || body["media_engine"] != "down" {
			t.Fatalf("unexpected body: %+v", body)
		}
	})

	// 2. Engine healthy -> 200 READY with media_engine="ok".
	t.Run("up_returns_200", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("Windows TCP control endpoint mock")
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/internal/v1/health" && r.Header.Get("X-Hydra-Control-Token") == "tok-readyz" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status":"ok","engine":"hydra-engine","sessions":0}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer srv.Close()

		epFile := filepath.Join(t.TempDir(), "engine.sock")
		epJSON, _ := json.Marshal(map[string]string{
			"addr":  strings.TrimPrefix(srv.URL, "http://"),
			"token": "tok-readyz",
		})
		if err := os.WriteFile(epFile, epJSON, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HYDRA_CONTROL_SOCK", epFile)

		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 when engine is healthy, got %d (%s)", rec.Code, rec.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if body["status"] != "READY" || body["media_engine"] != "ok" {
			t.Fatalf("unexpected body: %+v", body)
		}
	})
}
