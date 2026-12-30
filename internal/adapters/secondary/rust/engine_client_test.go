package rust

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBuildStreamPipeCmdNeverUsesArgvURL(t *testing.T) {
	secretURL := "rtsp://admin:supersecret@10.0.0.64:554/stream1"
	cmd := buildStreamPipeCmd(context.Background(), secretURL)
	for _, arg := range cmd.Args {
		if arg == "--url" || strings.Contains(arg, "supersecret") || strings.Contains(arg, "rtsp://") {
			t.Fatalf("unexpected credential/URL in argv: %v", cmd.Args)
		}
	}
	if !slices.Contains(cmd.Env, "HYDRA_RTSP_URL="+secretURL) {
		t.Fatalf("expected HYDRA_RTSP_URL in cmd.Env")
	}
}

func TestControlClientHealthProbeSnapshotOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows TCP control endpoint test")
	}

	jpegRaw := []byte{0xff, 0xd8, 0xff, 0xe0, 0x01, 0x02}
	var gotTokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTokens = append(gotTokens, r.Header.Get("X-Hydra-Control-Token"))
		switch r.URL.Path {
		case "/internal/v1/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status":"ok","engine":"hydra-engine","sessions":0}`))
		case "/internal/v1/probe":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["url"] != "rtsp://user:pass@127.0.0.1:554/ch1" {
				t.Errorf("unexpected probe url: %v", req["url"])
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"online":true,"codec":"h264","resolution":"1280x720","fps":25,"latency_ms":12,"sdp":""}`))
		case "/internal/v1/sessions":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[{"source_id":"cam_01","codec":"h264","health":"healthy","rx_bytes_total":1024,"tx_bytes_total":2048,"ingest_fps":25.0,"ingest_bitrate_kbps":120.5,"egress_bitrate_kbps":241.0}]`))
		case "/internal/v1/snapshot":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"jpeg_b64": base64.StdEncoding.EncodeToString(jpegRaw),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	epFile := filepath.Join(t.TempDir(), "engine.sock")
	body, _ := json.Marshal(windowsControlEndpoint{
		Addr:  strings.TrimPrefix(srv.URL, "http://"),
		Token: "tok-wave1",
	})
	if err := os.WriteFile(epFile, body, 0o600); err != nil {
		t.Fatal(err)
	}

	client := NewUDSMediaEngineClient(epFile)
	if err := client.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
	res, err := client.ProbeRTSP(context.Background(), "rtsp://user:pass@127.0.0.1:554/ch1", 2*time.Second)
	if err != nil || !res.Online || res.Codec != "h264" {
		t.Fatalf("ProbeRTSP unexpected result: res=%+v err=%v", res, err)
	}
	snap, err := client.CaptureSnapshot(context.Background(), "rtsp://user:pass@127.0.0.1:554/ch1", 3*time.Second)
	if err != nil || string(snap) != string(jpegRaw) {
		t.Fatalf("CaptureSnapshot unexpected result: len=%d err=%v", len(snap), err)
	}
	sessions, err := client.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0].SourceID != "cam_01" || sessions[0].Health != "healthy" || sessions[0].TXBytesTotal != 2048 {
		t.Fatalf("ListSessions unexpected result: sessions=%+v err=%v", sessions, err)
	}
	for _, tok := range gotTokens {
		if tok != "tok-wave1" {
			t.Fatalf("missing/wrong token header: %q", tok)
		}
	}
}
