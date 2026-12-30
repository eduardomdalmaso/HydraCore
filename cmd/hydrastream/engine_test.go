package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hydrastream/internal/adapters/secondary/rust"
)

func TestRustEngineCheckinNormalAndError(t *testing.T) {
	// Scenario 1: Error path — endpoint file missing / engine never comes up.
	t.Run("error_missing_engine_fails_fast", func(t *testing.T) {
		badSock := filepath.Join(t.TempDir(), "missing.sock")
		client := rust.NewUDSMediaEngineClient(badSock)
		err := waitForEngineHealthy(context.Background(), client, 500*time.Millisecond)
		if err == nil {
			t.Fatalf("expected health check failure when engine is absent, got nil")
		}
		if !strings.Contains(err.Error(), "hydra-engine failed health check within") {
			t.Fatalf("unexpected error message: %v", err)
		}
		t.Logf("FAIL-FAST OK (missing engine): %v", err)
	})

	// Scenario 2: Normal path — real hydra-engine binary starts, passes /internal/v1/health, rejects bad token, stops cleanly.
	t.Run("normal_startup_and_bad_token_rejected", func(t *testing.T) {
		sockPath := filepath.Join(t.TempDir(), "engine.sock")
		t.Setenv("HYDRA_CONTROL_SOCK", sockPath)
		t.Setenv("WSP_PORT", "18085")
		t.Setenv("RTMP_PORT", "11935")

		// Ensure target/release binary is resolvable from cmd/hydrastream test cwd.
		binPath := filepath.Join("..", "..", "target", "release", "hydra-engine.exe")
		if _, err := os.Stat(binPath); err != nil {
			binPath = filepath.Join("..", "..", "target", "release", "hydra-engine")
		}
		if _, err := os.Stat(binPath); err != nil {
			t.Skipf("release hydra-engine binary not found at %s", binPath)
		}

		cmd, err := startRustEngineProcess(binPath, sockPath, "18085", "11935")
		if err != nil {
			t.Fatalf("failed to start hydra-engine: %v", err)
		}
		defer stopEngineCmd(cmd)

		client := rust.NewUDSMediaEngineClient(sockPath)
		if err := waitForEngineHealthy(context.Background(), client, 5*time.Second); err != nil {
			t.Fatalf("expected healthy hydra-engine on startup, got: %v", err)
		}
		t.Logf("NORMAL CHECK-IN OK: PID=%d sock=%s", cmd.Process.Pid, sockPath)

		// Verify real engine rejects wrong control token with 401.
		raw, err := os.ReadFile(sockPath)
		if err != nil {
			t.Fatalf("read endpoint file: %v", err)
		}
		var ep struct {
			Addr  string `json:"addr"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(raw, &ep); err != nil {
			t.Fatalf("parse endpoint JSON: %v", err)
		}
		req, _ := http.NewRequest(http.MethodGet, "http://"+ep.Addr+"/internal/v1/health", nil)
		req.Header.Set("X-Hydra-Control-Token", "wrong-token")
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("bad-token request failed: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 for wrong token, got %d", resp.StatusCode)
		}
		t.Logf("SECURITY CHECK OK: wrong token rejected with HTTP %d on %s", resp.StatusCode, ep.Addr)
	})
}
