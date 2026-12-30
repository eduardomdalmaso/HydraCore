package http_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIngestStatsListAndFilter(t *testing.T) {
	mux := setupTestServer()
	token := "Bearer " + generateTestToken("tenant_alpha", "viewer")

	// 1. List endpoint (no filter)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ingest/stats", nil)
	req.Header.Set("Authorization", token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on list, got %d (%s)", rec.Code, rec.Body.String())
	}
	var listResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("invalid list JSON: %v", err)
	}
	if _, ok := listResp["streams"]; !ok {
		t.Fatalf("expected streams field in list response")
	}

	// 2. Filter via query param for missing stream -> 404
	req = httptest.NewRequest(http.MethodGet, "/api/v1/ingest/stats?stream_id=missing_cam", nil)
	req.Header.Set("Authorization", token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for query stream_id=missing_cam, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. Filter via path param for missing stream -> 404
	req = httptest.NewRequest(http.MethodGet, "/api/v1/ingest/stats/missing_cam", nil)
	req.Header.Set("Authorization", token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for path missing_cam, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 4. Invalid stream_id -> 400
	req = httptest.NewRequest(http.MethodGet, "/api/v1/ingest/stats?stream_id=bad$id", nil)
	req.Header.Set("Authorization", token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid stream_id, got %d (%s)", rec.Code, rec.Body.String())
	}
}
