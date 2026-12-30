package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"hydrastream/internal/adapters/secondary/proc"
	"hydrastream/internal/adapters/secondary/rust"
)

func isPortInUse(port string) bool {
	ln, err := net.Listen("tcp", port)
	if err != nil {
		return true
	}
	_ = ln.Close()
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func buildOrFindRustEngine() string {
	targetBin := "hydra-engine"
	if runtime.GOOS == "windows" {
		targetBin += ".exe"
	}

	candidates := []string{
		filepath.Join("target", "release", targetBin),
		filepath.Join("target", "debug", targetBin),
		filepath.Join("bin", targetBin),
		targetBin,
	}

	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}

	log.Println("🔨 [HydraStream] Rust hydra-engine binary not found. Compiling via cargo...")
	buildCmd := exec.Command("cargo", "build", "--release", "--manifest-path", "crates/hydra-engine/Cargo.toml")
	proc.SetHideWindow(buildCmd)
	buildCmd.Stdout = os.Stdout
	buildCmd.Stderr = os.Stderr
	if err := buildCmd.Run(); err != nil {
		log.Printf("⚠️ [HydraStream] Failed to compile hydra-engine via cargo: %v\n", err)
		return ""
	}

	releasePath := filepath.Join("target", "release", targetBin)
	if fileExists(releasePath) {
		return releasePath
	}
	return ""
}

func resolveEnginePorts() (bindHost, port, rtmpBindHost, rtmpPort string) {
	bindHost = os.Getenv("WSP_BIND_HOST")
	if bindHost == "" {
		bindHost = "127.0.0.1"
	}
	rtmpBindHost = os.Getenv("RTMP_BIND_HOST")
	if rtmpBindHost == "" {
		rtmpBindHost = "127.0.0.1"
	}
	port = os.Getenv("WSP_PORT")
	if port == "" {
		if isPortInUse(net.JoinHostPort(bindHost, "8085")) {
			port = "8086"
		} else {
			port = "8085"
		}
	}
	rtmpPort = os.Getenv("RTMP_PORT")
	if rtmpPort == "" {
		if isPortInUse(net.JoinHostPort(rtmpBindHost, "1935")) {
			rtmpPort = "1936"
		} else {
			rtmpPort = "1935"
		}
	}
	return bindHost, port, rtmpBindHost, rtmpPort
}

func waitForEngineHealthy(ctx context.Context, client *rust.UDSMediaEngineClient, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		checkCtx, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
		err := client.HealthCheck(checkCtx)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("hydra-engine failed health check within %s: %w", timeout, lastErr)
}

func stopEngineCmd(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		_ = cmd.Process.Kill()
	}
}

func startRustEngineProcess(binPath, controlSock, port, rtmpPort string) (*exec.Cmd, error) {
	if err := os.MkdirAll(filepath.Dir(controlSock), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir control dir: %w", err)
	}
	cmd := exec.Command(binPath, "server", "--port", port, "--rtmp-port", rtmpPort)
	cmd.Env = append(os.Environ(), "HYDRA_CONTROL_SOCK="+controlSock)
	proc.SetHideWindow(cmd)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// startAndSuperviseRustEngine ensures the Rust hydra-engine control API is reachable and healthy
// before returning. It attaches to an existing healthy daemon if present, or launches and
// supervises a managed child process with backoff restarts.
func startAndSuperviseRustEngine(parentCtx context.Context) (func(), error) {
	controlSock := rust.DefaultControlSockPath()
	client := rust.NewUDSMediaEngineClient(controlSock)

	probeCtx, cancelProbe := context.WithTimeout(parentCtx, 500*time.Millisecond)
	if err := client.HealthCheck(probeCtx); err == nil {
		cancelProbe()
		log.Printf("ℹ️ [HydraStream] Existing healthy hydra-engine detected at %s. Attaching.\n", controlSock)
		return func() {}, nil
	}
	cancelProbe()

	binPath := buildOrFindRustEngine()
	if binPath == "" {
		return nil, fmt.Errorf("hydra-engine binary not available and failed to compile")
	}

	bindHost, port, rtmpBindHost, rtmpPort := resolveEnginePorts()
	cmd, err := startRustEngineProcess(binPath, controlSock, port, rtmpPort)
	if err != nil {
		return nil, fmt.Errorf("failed to start hydra-engine: %w", err)
	}
	if err := waitForEngineHealthy(parentCtx, client, 10*time.Second); err != nil {
		stopEngineCmd(cmd)
		return nil, err
	}

	log.Printf("🚀 [HydraStream] Managed hydra-engine healthy (PID %d) | control=%s | ws://%s:%s | rtmp://%s:%s\n",
		cmd.Process.Pid, controlSock, bindHost, port, rtmpBindHost, rtmpPort)

	ctx, cancel := context.WithCancel(parentCtx)
	var mu sync.Mutex
	active := cmd
	done := make(chan struct{})

	go func() {
		defer close(done)
		backoff := 1 * time.Second
		for {
			mu.Lock()
			curr := active
			mu.Unlock()
			_ = curr.Wait()
			if ctx.Err() != nil {
				return
			}
			log.Printf("⚠️ [HydraStream] hydra-engine exited unexpectedly. Restarting in %s...\n", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			next, err := startRustEngineProcess(binPath, controlSock, port, rtmpPort)
			if err != nil {
				log.Printf("❌ [HydraStream] Failed to restart hydra-engine: %v\n", err)
				if backoff < 15*time.Second {
					backoff *= 2
				}
				continue
			}
			if err := waitForEngineHealthy(ctx, client, 10*time.Second); err != nil {
				stopEngineCmd(next)
				log.Printf("❌ [HydraStream] Restarted hydra-engine failed health check: %v\n", err)
				if backoff < 15*time.Second {
					backoff *= 2
				}
				continue
			}
			mu.Lock()
			active = next
			mu.Unlock()
			backoff = 1 * time.Second
			log.Printf("✅ [HydraStream] hydra-engine restarted and healthy (PID %d)\n", next.Process.Pid)
		}
	}()

	stop := func() {
		cancel()
		mu.Lock()
		curr := active
		mu.Unlock()
		stopEngineCmd(curr)
		<-done
	}
	return stop, nil
}
