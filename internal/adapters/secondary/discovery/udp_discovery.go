package discovery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/domain"
)

const (
	DefaultDiscoveryUDPPort = 40400
	maxDiscoveryPacketBytes = 2048
	rateLimitWindow         = 10 * time.Second
	rateLimitMaxPackets     = 10
	msgFindMaster           = "HYDRA_FIND_MASTER_V1"
	msgDiscoverServers      = "HYDRA_RECORDING_DISCOVER_V1"
)

type masterAnnounce struct {
	Type     string `json:"type"`
	MasterID string `json:"master_id"`
	NATSURL  string `json:"nats_url"`
}

type signedEnvelope struct {
	Payload   json.RawMessage `json:"payload"`
	Signature string          `json:"sig"`
}

// NodeInfoProvider supplies live Recording Server / Master metadata to UDP discovery responders.
type NodeInfoProvider func() domain.DiscoveredRecordingServer

// UDPDiscoveryAgent answers LAN 40400/UDP discovery probes with optional HMAC-SHA256 authentication,
// packet size limits, per-IP rate limiting, and sanitized minimal payloads.
type UDPDiscoveryAgent struct {
	port     int
	provider NodeInfoProvider
	hmacKey  string

	mu        sync.Mutex
	conn      *net.UDPConn
	rateState map[string][]time.Time
}

// NewUDPDiscoveryAgent creates a 40400/UDP discovery responder & scanner (pass 0 for OS-assigned ephemeral port).
func NewUDPDiscoveryAgent(port int, provider NodeInfoProvider) *UDPDiscoveryAgent {
	if port < 0 {
		port = DefaultDiscoveryUDPPort
	}
	return &UDPDiscoveryAgent{
		port:      port,
		provider:  provider,
		hmacKey:   strings.TrimSpace(os.Getenv("DISCOVERY_HMAC_KEY")),
		rateState: make(map[string][]time.Time),
	}
}

// SetHMACKey configures the shared HMAC-SHA256 secret required on discovery probes and responses.
func (a *UDPDiscoveryAgent) SetHMACKey(key string) {
	a.mu.Lock()
	a.hmacKey = strings.TrimSpace(key)
	a.mu.Unlock()
}

// Port returns the bound UDP port (useful when started on ephemeral port 0 in tests).
func (a *UDPDiscoveryAgent) Port() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		if ua, ok := a.conn.LocalAddr().(*net.UDPAddr); ok {
			return ua.Port
		}
	}
	return a.port
}

// Start begins listening for UDP discovery and Master-NATS lookup beacons.
func (a *UDPDiscoveryAgent) Start(ctx context.Context) error {
	addr := &net.UDPAddr{IP: net.IPv4zero, Port: a.port}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.conn = conn
	a.mu.Unlock()

	go a.serveLoop(ctx, conn)
	return nil
}

// Stop closes the UDP socket.
func (a *UDPDiscoveryAgent) Stop() {
	a.mu.Lock()
	c := a.conn
	a.conn = nil
	a.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (a *UDPDiscoveryAgent) allowSource(remote *net.UDPAddr) bool {
	if remote == nil {
		return false
	}
	ip := remote.IP.String()
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	prev := a.rateState[ip]
	kept := prev[:0]
	for _, ts := range prev {
		if now.Sub(ts) < rateLimitWindow {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= rateLimitMaxPackets {
		a.rateState[ip] = kept
		return false
	}
	a.rateState[ip] = append(kept, now)
	return true
}

func computeHMAC(key string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

func verifyHMAC(key string, payload []byte, sigHex string) bool {
	expected := computeHMAC(key, payload)
	return hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(sigHex))), []byte(expected))
}

func formatProbeMessage(msg, hmacKey string) []byte {
	if hmacKey == "" {
		return []byte(msg)
	}
	return []byte(msg + "|hmac:" + computeHMAC(hmacKey, []byte(msg)))
}

func verifyProbeMessage(raw, hmacKey string) (string, bool) {
	if hmacKey == "" {
		return raw, true
	}
	msg, sig, ok := strings.Cut(raw, "|hmac:")
	if !ok || !verifyHMAC(hmacKey, []byte(msg), sig) {
		return "", false
	}
	return msg, true
}

func wrapResponse(payload []byte, hmacKey string) []byte {
	if hmacKey == "" {
		return payload
	}
	env, err := json.Marshal(signedEnvelope{
		Payload:   json.RawMessage(payload),
		Signature: computeHMAC(hmacKey, payload),
	})
	if err != nil {
		return payload
	}
	return env
}

func unwrapResponse(raw []byte, hmacKey string) ([]byte, bool) {
	if hmacKey == "" {
		return raw, true
	}
	var env signedEnvelope
	if err := json.Unmarshal(raw, &env); err != nil || len(env.Payload) == 0 {
		return nil, false
	}
	if !verifyHMAC(hmacKey, env.Payload, env.Signature) {
		return nil, false
	}
	return env.Payload, true
}

func (a *UDPDiscoveryAgent) serveLoop(ctx context.Context, conn *net.UDPConn) {
	buf := make([]byte, maxDiscoveryPacketBytes+1)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, remote, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		if n <= 0 || n > maxDiscoveryPacketBytes {
			continue
		}
		if !a.allowSource(remote) {
			continue
		}
		a.mu.Lock()
		key := a.hmacKey
		a.mu.Unlock()

		msg, valid := verifyProbeMessage(strings.TrimSpace(string(buf[:n])), key)
		if !valid || a.provider == nil {
			continue
		}
		info := a.provider()
		info.NATSURL = domain.RedactURLCredentials(info.NATSURL)

		switch msg {
		case msgFindMaster:
			if info.Role != domain.NodeRoleMaster {
				continue
			}
			natsURL := domain.RedactURLCredentials(rewriteLocalhostNATS(info.NATSURL, info.IP))
			if natsURL == "" {
				continue
			}
			resp, _ := json.Marshal(masterAnnounce{
				Type:     "HYDRA_MASTER_ANNOUNCE_V1",
				MasterID: info.NodeID,
				NATSURL:  natsURL,
			})
			_, _ = conn.WriteToUDP(wrapResponse(resp, key), remote)

		case msgDiscoverServers:
			resp, err := json.Marshal(info)
			if err == nil {
				_, _ = conn.WriteToUDP(wrapResponse(resp, key), remote)
			}
		}
	}
}

// FindMasterNATS broadcasts HYDRA_FIND_MASTER_V1 (signed when DISCOVERY_HMAC_KEY is set)
// and returns the discovered Master's NATS URL.
func FindMasterNATS(ctx context.Context, port int, timeout time.Duration, extraTargets ...string) (string, error) {
	if port <= 0 {
		port = DefaultDiscoveryUDPPort
	}
	if timeout <= 0 {
		timeout = 800 * time.Millisecond
	}
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", err
	}
	defer sock.Close()

	key := strings.TrimSpace(os.Getenv("DISCOVERY_HMAC_KEY"))
	probe := formatProbeMessage(msgFindMaster, key)
	for _, t := range buildUDPTargets(port, extraTargets...) {
		_, _ = sock.WriteToUDP(probe, t)
	}

	deadline := time.Now().Add(timeout)
	buf := make([]byte, maxDiscoveryPacketBytes)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		_ = sock.SetReadDeadline(deadline)
		n, remote, err := sock.ReadFromUDP(buf)
		if err != nil {
			break
		}
		payload, ok := unwrapResponse(buf[:n], key)
		if !ok {
			continue
		}
		var ann masterAnnounce
		if json.Unmarshal(payload, &ann) == nil && ann.NATSURL != "" {
			resolved := ann.NATSURL
			if remote != nil && !remote.IP.IsLoopback() {
				resolved = rewriteLocalhostNATS(resolved, remote.IP.String())
			}
			return resolved, nil
		}
	}
	return "", fmt.Errorf("no HydraStream Master responded on UDP port %d", port)
}

// ScanRecordingServers discovers all active Recording Servers on the LAN over 40400/UDP.
func ScanRecordingServers(ctx context.Context, port int, timeout time.Duration, extraTargets ...string) ([]domain.DiscoveredRecordingServer, error) {
	if port <= 0 {
		port = DefaultDiscoveryUDPPort
	}
	if timeout <= 0 {
		timeout = 450 * time.Millisecond
	}
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return nil, err
	}
	defer sock.Close()

	key := strings.TrimSpace(os.Getenv("DISCOVERY_HMAC_KEY"))
	probe := formatProbeMessage(msgDiscoverServers, key)
	for _, t := range buildUDPTargets(port, extraTargets...) {
		_, _ = sock.WriteToUDP(probe, t)
	}

	seen := make(map[string]bool)
	var found []domain.DiscoveredRecordingServer
	deadline := time.Now().Add(timeout)
	buf := make([]byte, maxDiscoveryPacketBytes)

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		_ = sock.SetReadDeadline(deadline)
		n, remote, err := sock.ReadFromUDP(buf)
		if err != nil {
			break
		}
		payload, ok := unwrapResponse(buf[:n], key)
		if !ok {
			continue
		}
		var srv domain.DiscoveredRecordingServer
		if json.Unmarshal(payload, &srv) != nil || srv.NodeID == "" {
			continue
		}
		if (srv.IP == "" || srv.IP == "127.0.0.1") && remote != nil && !remote.IP.IsLoopback() {
			srv.IP = remote.IP.String()
		}
		keyID := srv.NodeID + "@" + fmt.Sprintf("%s:%d", srv.IP, srv.HTTPPort)
		if !seen[keyID] {
			seen[keyID] = true
			found = append(found, srv)
		}
	}
	return found, nil
}

func buildUDPTargets(port int, extra ...string) []*net.UDPAddr {
	var out []*net.UDPAddr
	out = append(out,
		&net.UDPAddr{IP: net.IPv4bcast, Port: port},
		&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port},
	)
	for _, raw := range extra {
		if ua, err := net.ResolveUDPAddr("udp4", raw); err == nil {
			out = append(out, ua)
		}
	}
	return out
}

func rewriteLocalhostNATS(natsURL, realIP string) string {
	raw := strings.TrimSpace(natsURL)
	if raw == "" {
		if realIP == "" || realIP == "127.0.0.1" {
			return ""
		}
		return fmt.Sprintf("nats://%s:4222", realIP)
	}
	if realIP == "" || realIP == "127.0.0.1" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	h := u.Hostname()
	if h == "localhost" || h == "127.0.0.1" || h == "0.0.0.0" {
		port := u.Port()
		if port == "" {
			port = "4222"
		}
		u.Host = net.JoinHostPort(realIP, port)
		return u.String()
	}
	return raw
}
