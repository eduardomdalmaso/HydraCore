package nats

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/netguard"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

// EmbeddedJetStreamServer hosts an in-process official NATS v2 + JetStream broker inside the Go binary.
type EmbeddedJetStreamServer struct {
	ns *natsserver.Server
}

// StartEmbeddedJetStream launches an embedded NATS v2 server with JetStream persistence enabled
// and provisions Hydra's default durable JetStream streams (HYDRA_EVENTS, HYDRA_RECORDINGS).
func StartEmbeddedJetStream(host string, port int, storeDir string) (*EmbeddedJetStreamServer, error) {
	authToken := strings.TrimSpace(os.Getenv("NATS_AUTH_TOKEN"))
	if port == 0 {
		port = 4222
	}
	checkPort := port
	if checkPort < 0 {
		checkPort = 0
	}
	validatedAddr, _, err := netguard.ValidateServiceBind(host, checkPort, authToken != "")
	if err != nil {
		return nil, fmt.Errorf("embedded NATS bind rejected: %w", err)
	}
	resolvedHost := host
	if h, _, splitErr := strings.Cut(validatedAddr, ":"); splitErr && h != "" {
		resolvedHost = strings.Trim(h, "[]")
	}
	if strings.HasPrefix(validatedAddr, "[") {
		if end := strings.Index(validatedAddr, "]"); end > 1 {
			resolvedHost = validatedAddr[1:end]
		}
	}
	host = resolvedHost
	if storeDir == "" {
		storeDir = "storage/nats-jetstream"
	}
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		return nil, fmt.Errorf("create jetstream store dir: %w", err)
	}

	opts := &natsserver.Options{
		ServerName:    "hydrastream-master-jetstream",
		Host:          host,
		Port:          port,
		Authorization: authToken,
		JetStream:     true,
		StoreDir:      storeDir,
		NoSigs:        true,
		NoLog:         true,
		MaxPayload:    8 * 1024 * 1024,
	}

	ns, err := natsserver.NewServer(opts)
	if err != nil {
		return nil, fmt.Errorf("init embedded nats-server: %w", err)
	}

	go ns.Start()
	if !ns.ReadyForConnections(5 * time.Second) {
		ns.Shutdown()
		return nil, fmt.Errorf("embedded nats-server did not become ready on %s:%d", host, port)
	}

	srv := &EmbeddedJetStreamServer{ns: ns}
	_ = ensureDefaultJetStreamStreams(srv.LocalClientURL(), authToken)
	return srv, nil
}

// ClientURL returns the server's advertised client URL.
func (s *EmbeddedJetStreamServer) ClientURL() string {
	if s == nil || s.ns == nil {
		return ""
	}
	return s.ns.ClientURL()
}

// LocalClientURL returns a loopback client URL suitable for local in-process connections even when bound to 0.0.0.0.
func (s *EmbeddedJetStreamServer) LocalClientURL() string {
	raw := s.ClientURL()
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	p := u.Port()
	if p == "" {
		p = "4222"
	}
	return "nats://127.0.0.1:" + p
}

// Close gracefully shuts down the embedded NATS + JetStream broker.
func (s *EmbeddedJetStreamServer) Close() {
	if s != nil && s.ns != nil {
		s.ns.Shutdown()
		s.ns.WaitForShutdown()
	}
}

// IsLocalNATSEndpoint reports whether natsURL targets loopback/0.0.0.0 and extracts its TCP port.
func IsLocalNATSEndpoint(natsURL string) (bool, int) {
	u, err := url.Parse(strings.TrimSpace(natsURL))
	if err != nil {
		return false, 4222
	}
	host := strings.ToLower(u.Hostname())
	local := host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0"
	port := 4222
	if p := u.Port(); p != "" {
		if parsed, errP := strconv.Atoi(p); errP == nil && parsed > 0 {
			port = parsed
		}
	}
	return local, port
}

func ensureDefaultJetStreamStreams(clientURL, authToken string) error {
	opts := []nats.Option{nats.Timeout(2 * time.Second)}
	if authToken != "" {
		opts = append(opts, nats.Token(authToken))
	}
	nc, err := nats.Connect(clientURL, opts...)
	if err != nil {
		return err
	}
	defer nc.Close()

	js, err := nc.JetStream()
	if err != nil {
		return err
	}

	streams := []*nats.StreamConfig{
		{
			Name:      "HYDRA_EVENTS",
			Subjects:  []string{"hydra.v1.*.events.>", "hydra.v1.*.cameras.*.events"},
			Storage:   nats.FileStorage,
			Retention: nats.LimitsPolicy,
			MaxAge:    7 * 24 * time.Hour,
			MaxBytes:  256 * 1024 * 1024,
			Discard:   nats.DiscardOld,
		},
		{
			Name:      "HYDRA_RECORDINGS",
			Subjects:  []string{"hydra.recordings.>", "hydra.v1.*.cameras.*.recordings.>"},
			Storage:   nats.FileStorage,
			Retention: nats.LimitsPolicy,
			MaxAge:    30 * 24 * time.Hour,
			MaxBytes:  512 * 1024 * 1024,
			Discard:   nats.DiscardOld,
		},
	}

	for _, cfg := range streams {
		if _, errInfo := js.StreamInfo(cfg.Name); errInfo != nil {
			_, _ = js.AddStream(cfg)
		}
	}
	return nil
}
