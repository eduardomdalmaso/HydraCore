package rust

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

const defaultControlTimeout = 5 * time.Second

// UDSMediaEngineClient implements ports.MediaEngineClient over a local Unix Domain Socket (0600)
// on Unix, or a loopback TCP endpoint with ephemeral token file on Windows.
// Ephemeral credentials travel ONLY in the JSON request body and are never placed in CLI args or logs.
type UDSMediaEngineClient struct {
	sockPath     string
	mu           sync.RWMutex
	controlAddr  string
	controlToken string
	client       *http.Client
}

type windowsControlEndpoint struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

func readWindowsEndpoint(sockPath string) (string, string, error) {
	raw, err := os.ReadFile(sockPath)
	if err != nil {
		return "", "", fmt.Errorf("read control endpoint file %s: %w", sockPath, err)
	}
	var ep windowsControlEndpoint
	if err := json.Unmarshal(raw, &ep); err != nil {
		return "", "", fmt.Errorf("invalid control endpoint JSON: %w", err)
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(ep.Addr))
	if err != nil {
		return "", "", fmt.Errorf("invalid control endpoint addr %q: %w", ep.Addr, err)
	}
	if !strings.EqualFold(host, "localhost") {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return "", "", fmt.Errorf("refusing non-loopback control endpoint host %q", host)
		}
	}
	token := strings.TrimSpace(ep.Token)
	if token == "" {
		return "", "", errors.New("control endpoint token is empty")
	}
	return strings.TrimSpace(ep.Addr), token, nil
}

func (c *UDSMediaEngineClient) loadWindowsEndpoint() (string, string, error) {
	c.mu.RLock()
	addr, tok := c.controlAddr, c.controlToken
	c.mu.RUnlock()
	if addr != "" && tok != "" {
		return addr, tok, nil
	}
	addr, tok, err := readWindowsEndpoint(c.sockPath)
	if err != nil {
		return "", "", err
	}
	c.mu.Lock()
	c.controlAddr = addr
	c.controlToken = tok
	c.mu.Unlock()
	return addr, tok, nil
}

// NewUDSMediaEngineClient creates a MediaEngineClient communicating over the given Unix socket path
// (or loopback TCP endpoint file on Windows).
func NewUDSMediaEngineClient(sockPath string) *UDSMediaEngineClient {
	dialer := &net.Dialer{Timeout: defaultControlTimeout}
	c := &UDSMediaEngineClient{sockPath: sockPath}
	dialFn := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", sockPath)
	}
	if runtime.GOOS == "windows" {
		dialFn = func(ctx context.Context, _, _ string) (net.Conn, error) {
			addr, _, err := c.loadWindowsEndpoint()
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, "tcp", addr)
		}
	}
	c.client = &http.Client{
		Timeout: defaultControlTimeout,
		Transport: &http.Transport{
			Proxy:       nil,
			DialContext: dialFn,
		},
	}
	return c
}

func (c *UDSMediaEngineClient) doJSON(ctx context.Context, method, path string, body any, out any) (int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://hydra-engine.local"+path, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if runtime.GOOS == "windows" {
		if _, tok, err := c.loadWindowsEndpoint(); err == nil {
			req.Header.Set("X-Hydra-Control-Token", tok)
		}
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("control UDS request %s %s failed: %w", method, path, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("control API error %d: %s", resp.StatusCode, string(respBytes))
	}
	if out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// StartSession starts an ingest session on the Rust Data Plane, explicitly revealing the ephemeral
// secret only inside the local UDS JSON payload.
func (c *UDSMediaEngineClient) StartSession(ctx context.Context, req ports.StartSessionRequest) error {
	payload := map[string]any{
		"source_id": req.SourceID,
		"tenant_id": req.TenantID,
		"kind":      string(req.Kind),
		"host_ip":   req.HostIP,
		"port":      req.Port,
		"path":      req.Path,
	}
	if req.Codec != "" {
		payload["codec"] = req.Codec
	}
	if req.Username != "" {
		payload["username"] = req.Username
	}
	if req.Secret.Reveal() != "" {
		payload["secret"] = req.Secret.Reveal()
	}
	status, err := c.doJSON(ctx, http.MethodPost, "/internal/v1/sessions", payload, nil)
	if status == http.StatusConflict {
		return domain.ErrAlreadyExists
	}
	return err
}

// StopSession stops an ingest session and cleans up its consumers and decoders.
func (c *UDSMediaEngineClient) StopSession(ctx context.Context, sourceID string) error {
	if sourceID == "" {
		return errors.New("source_id is required")
	}
	status, err := c.doJSON(ctx, http.MethodDelete, "/internal/v1/sessions/"+url.PathEscape(sourceID), nil, nil)
	if status == http.StatusNotFound {
		return domain.ErrMediaSourceNotFound
	}
	return err
}

// RegisterConsumer attaches a compressed or decoded consumer to an active Rust session.
func (c *UDSMediaEngineClient) RegisterConsumer(ctx context.Context, sourceID string, policy ports.ConsumerPolicy) (*ports.ConsumerHandle, error) {
	var handle ports.ConsumerHandle
	path := "/internal/v1/sessions/" + url.PathEscape(sourceID) + "/consumers"
	_, err := c.doJSON(ctx, http.MethodPost, path, policy, &handle)
	if err != nil {
		return nil, err
	}
	return &handle, nil
}

// UnregisterConsumer detaches a consumer from an active Rust session.
func (c *UDSMediaEngineClient) UnregisterConsumer(ctx context.Context, sourceID, consumerID string) error {
	path := "/internal/v1/sessions/" + url.PathEscape(sourceID) + "/consumers/" + url.PathEscape(consumerID)
	_, err := c.doJSON(ctx, http.MethodDelete, path, nil, nil)
	return err
}

// GetSessionMetrics fetches live non-sensitive telemetry from the Rust Data Plane.
func (c *UDSMediaEngineClient) GetSessionMetrics(ctx context.Context, sourceID string) (*ports.SessionMetrics, error) {
	var metrics ports.SessionMetrics
	path := "/internal/v1/sessions/" + url.PathEscape(sourceID) + "/metrics"
	status, err := c.doJSON(ctx, http.MethodGet, path, nil, &metrics)
	if status == http.StatusNotFound {
		return nil, domain.ErrMediaSourceNotFound
	}
	if err != nil {
		return nil, err
	}
	return &metrics, nil
}

// ListSessions fetches live metrics for all active sessions managed by the Rust Data Plane.
func (c *UDSMediaEngineClient) ListSessions(ctx context.Context) ([]*ports.SessionMetrics, error) {
	var list []*ports.SessionMetrics
	_, err := c.doJSON(ctx, http.MethodGet, "/internal/v1/sessions", nil, &list)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []*ports.SessionMetrics{}
	}
	return list, nil
}

// DefaultControlSockPath returns the local control API socket/endpoint file path.
func DefaultControlSockPath() string {
	if p := strings.TrimSpace(os.Getenv("HYDRA_CONTROL_SOCK")); p != "" {
		return p
	}
	return filepath.Join(os.TempDir(), "hydracore", "engine.sock")
}

// DefaultControlClient returns a client pointing at DefaultControlSockPath().
func DefaultControlClient() *UDSMediaEngineClient {
	return NewUDSMediaEngineClient(DefaultControlSockPath())
}

// HealthCheck verifies that the Rust hydra-engine control API is reachable and healthy.
func (c *UDSMediaEngineClient) HealthCheck(ctx context.Context) error {
	var resp struct {
		Status string `json:"status"`
		Engine string `json:"engine"`
	}
	_, err := c.doJSON(ctx, http.MethodGet, "/internal/v1/health", nil, &resp)
	if err != nil {
		return err
	}
	if resp.Status != "ok" {
		return fmt.Errorf("hydra-engine unhealthy: status=%q", resp.Status)
	}
	return nil
}

// ProbeRTSP executes a native RTSP probe via the Rust control API without placing credentials in argv.
func (c *UDSMediaEngineClient) ProbeRTSP(ctx context.Context, rawURL string, timeout time.Duration) (*RustProbeResult, error) {
	if timeout <= 0 {
		timeout = 2500 * time.Millisecond
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout+500*time.Millisecond)
	defer cancel()
	payload := map[string]any{
		"url":        rawURL,
		"timeout_ms": timeout.Milliseconds(),
	}
	var res RustProbeResult
	_, err := c.doJSON(reqCtx, http.MethodPost, "/internal/v1/probe", payload, &res)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// CaptureSnapshot fetches a native JPEG snapshot via the Rust control API without placing credentials in argv.
func (c *UDSMediaEngineClient) CaptureSnapshot(ctx context.Context, rawURL string, timeout time.Duration) ([]byte, error) {
	secs := int(timeout.Seconds())
	if secs < 1 {
		secs = 4
	}
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(secs+2)*time.Second)
	defer cancel()
	payload := map[string]any{
		"url":          rawURL,
		"timeout_secs": secs,
	}
	var out struct {
		JPEGB64 string `json:"jpeg_b64"`
	}
	_, err := c.doJSON(reqCtx, http.MethodPost, "/internal/v1/snapshot", payload, &out)
	if err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(out.JPEGB64)
	if err != nil {
		return nil, fmt.Errorf("decode snapshot base64 failed: %w", err)
	}
	return data, nil
}

var _ ports.MediaEngineClient = (*UDSMediaEngineClient)(nil)
