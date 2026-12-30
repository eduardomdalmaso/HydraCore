package rust

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

func TestReadWindowsEndpoint(t *testing.T) {
	dir := t.TempDir()

	validFile := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(validFile, []byte(`{"addr":"127.0.0.1:41234","token":"abc123"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	addr, tok, err := readWindowsEndpoint(validFile)
	if err != nil {
		t.Fatalf("expected valid endpoint, got err: %v", err)
	}
	if addr != "127.0.0.1:41234" || tok != "abc123" {
		t.Fatalf("unexpected endpoint values: addr=%q tok=%q", addr, tok)
	}

	cases := []struct {
		name string
		body string
	}{
		{"invalid_json", `{not json`},
		{"non_loopback_ip", `{"addr":"10.0.0.1:8080","token":"abc123"}`},
		{"wildcard_ip", `{"addr":"0.0.0.0:8080","token":"abc123"}`},
		{"empty_token", `{"addr":"127.0.0.1:8080","token":"   "}`},
		{"bad_addr", `{"addr":"not-a-host-port","token":"abc123"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(p, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := readWindowsEndpoint(p); err == nil {
				t.Fatalf("expected error for case %s", tc.name)
			}
		})
	}
}

func TestStartSessionSendsTokenAndCodecOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows TCP control endpoint test")
	}

	var gotToken string
	var gotPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Hydra-Control-Token")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"started"}`))
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	epFile := filepath.Join(t.TempDir(), "engine.sock")
	epBody, _ := json.Marshal(windowsControlEndpoint{Addr: addr, Token: "tok-secret-test"})
	if err := os.WriteFile(epFile, epBody, 0o600); err != nil {
		t.Fatal(err)
	}

	client := NewUDSMediaEngineClient(epFile)
	err := client.StartSession(context.Background(), ports.StartSessionRequest{
		SourceID: "cam_01",
		TenantID: "t1",
		Kind:     domain.SourceKindRTSP,
		Codec:    "h265",
		HostIP:   "127.0.0.1",
		Port:     554,
		Path:     "/stream1",
	})
	if err != nil {
		t.Fatalf("StartSession failed: %v", err)
	}
	if gotToken != "tok-secret-test" {
		t.Fatalf("expected X-Hydra-Control-Token=%q, got %q", "tok-secret-test", gotToken)
	}
	if gotPayload["codec"] != "h265" {
		t.Fatalf("expected codec=h265, got %v", gotPayload["codec"])
	}
}
