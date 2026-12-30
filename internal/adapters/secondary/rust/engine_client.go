package rust

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"hydrastream/internal/adapters/secondary/proc"
)

type RustProbeResult struct {
	Online     bool   `json:"online"`
	Codec      string `json:"codec"`
	Resolution string `json:"resolution"`
	FPS        int    `json:"fps"`
	LatencyMs  int64  `json:"latency_ms"`
	SDP        string `json:"sdp"`
}

func getHydraEnginePath() string {
	candidates := []string{
		filepath.Join("bin", "hydra-engine"),
		filepath.Join("target", "release", "hydra-engine"),
		filepath.Join("target", "debug", "hydra-engine"),
		filepath.Join("bin", "hydra-engine.exe"),
		filepath.Join("target", "release", "hydra-engine.exe"),
		filepath.Join("target", "debug", "hydra-engine.exe"),
		"hydra-engine",
		"hydra-engine.exe",
		filepath.Join("..", "bin", "hydra-engine"),
		filepath.Join("..", "bin", "hydra-engine.exe"),
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return "hydra-engine"
}

// ProbeRTSPNativeRust executes a probe exclusively through the managed hydra-engine control API
// (fail-closed, zero CLI subprocess fallback, zero credentials in argv).
func ProbeRTSPNativeRust(rawURL string, timeout time.Duration) (*RustProbeResult, error) {
	return DefaultControlClient().ProbeRTSP(context.Background(), rawURL, timeout)
}

// CaptureSnapshotNativeRust captures a snapshot exclusively through the managed hydra-engine control API
// (fail-closed, zero CLI subprocess fallback, zero credentials in argv).
func CaptureSnapshotNativeRust(rawURL string, outFile string, timeout time.Duration) ([]byte, error) {
	data, err := DefaultControlClient().CaptureSnapshot(context.Background(), rawURL, timeout)
	if err != nil {
		return nil, err
	}
	if outFile != "" {
		if err := os.WriteFile(outFile, data, 0o644); err != nil {
			return nil, fmt.Errorf("failed to write captured snapshot file: %w", err)
		}
	}
	return data, nil
}

func buildStreamPipeCmd(ctx context.Context, rawURL string) *exec.Cmd {
	engineBin := getHydraEnginePath()
	cmd := exec.CommandContext(ctx, engineBin, "stream")
	cmd.Env = append(os.Environ(), "HYDRA_RTSP_URL="+rawURL)
	proc.SetHideWindow(cmd)
	return cmd
}

// SpawnStreamPipe starts `hydra-engine stream` passing the RTSP URL strictly via HYDRA_RTSP_URL env var.
func SpawnStreamPipe(ctx context.Context, rawURL string) (io.ReadCloser, func(), error) {
	cmd := buildStreamPipeCmd(ctx, rawURL)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	return stdout, cleanup, nil
}
