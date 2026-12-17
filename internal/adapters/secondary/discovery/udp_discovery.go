package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/domain"
)

const (
	DefaultDiscoveryUDPPort = 40400
	msgFindMaster           = "HYDRA_FIND_MASTER_V1"
	msgDiscoverServers      = "HYDRA_RECORDING_DISCOVER_V1"
)

type masterAnnounce struct {
	Type     string `json:"type"`
	MasterID string `json:"master_id"`
	NATSURL  string `json:"nats_url"`
}

// NodeInfoProvider supplies live Recording Server / Master metadata to UDP discovery responders.
type NodeInfoProvider func() domain.DiscoveredRecordingServer

// UDPDiscoveryAgent answers LAN 40400/UDP discovery probes and allows Slaves to locate the Master's NATS URL automatically.
type UDPDiscoveryAgent struct {
	port     int
	provider NodeInfoProvider

	mu   sync.Mutex
	conn *net.UDPConn
}

// NewUDPDiscoveryAgent creates a 40400/UDP discovery responder & scanner (pass 0 for OS-assigned ephemeral port).
func NewUDPDiscoveryAgent(port int, provider NodeInfoProvider) *UDPDiscoveryAgent {
	if port < 0 {
		port = DefaultDiscoveryUDPPort
	}
	return &UDPDiscoveryAgent{
		port:     port,
		provider: provider,
	}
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

func (a *UDPDiscoveryAgent) serveLoop(ctx context.Context, conn *net.UDPConn) {
	buf := make([]byte, 2048)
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
		msg := strings.TrimSpace(string(buf[:n]))
		if a.provider == nil {
			continue
		}
		info := a.provider()

		switch msg {
		case msgFindMaster:
			if info.Role != domain.NodeRoleMaster {
				continue
			}
			natsURL := rewriteLocalhostNATS(info.NATSURL, info.IP)
			if natsURL == "" {
				continue
			}
			resp, _ := json.Marshal(masterAnnounce{
				Type:     "HYDRA_MASTER_ANNOUNCE_V1",
				MasterID: info.NodeID,
				NATSURL:  natsURL,
			})
			_, _ = conn.WriteToUDP(resp, remote)

		case msgDiscoverServers:
			resp, err := json.Marshal(info)
			if err == nil {
				_, _ = conn.WriteToUDP(resp, remote)
			}
		}
	}
}

// FindMasterNATS broadcasts HYDRA_FIND_MASTER_V1 to targetAddrs (defaults to 255.255.255.255:<port> + 127.0.0.1:<port>)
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

	targets := buildUDPTargets(port, extraTargets...)
	for _, t := range targets {
		_, _ = sock.WriteToUDP([]byte(msgFindMaster), t)
	}

	deadline := time.Now().Add(timeout)
	buf := make([]byte, 2048)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		_ = sock.SetReadDeadline(deadline)
		n, remote, err := sock.ReadFromUDP(buf)
		if err != nil {
			break
		}
		var ann masterAnnounce
		if json.Unmarshal(buf[:n], &ann) == nil && ann.NATSURL != "" {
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

	for _, t := range buildUDPTargets(port, extraTargets...) {
		_, _ = sock.WriteToUDP([]byte(msgDiscoverServers), t)
	}

	seen := make(map[string]bool)
	var found []domain.DiscoveredRecordingServer
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 4096)

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		_ = sock.SetReadDeadline(deadline)
		n, remote, err := sock.ReadFromUDP(buf)
		if err != nil {
			break
		}
		var srv domain.DiscoveredRecordingServer
		if json.Unmarshal(buf[:n], &srv) != nil || srv.NodeID == "" {
			continue
		}
		if (srv.IP == "" || srv.IP == "127.0.0.1") && remote != nil && !remote.IP.IsLoopback() {
			srv.IP = remote.IP.String()
		}
		key := srv.NodeID + "@" + fmt.Sprintf("%s:%d", srv.IP, srv.HTTPPort)
		if !seen[key] {
			seen[key] = true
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
