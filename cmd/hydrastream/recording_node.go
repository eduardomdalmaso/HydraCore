package main

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/adapters/secondary/cloudspool"
	"hydrastream/internal/adapters/secondary/discovery"
	"hydrastream/internal/adapters/secondary/ingest"
	natsAdapter "hydrastream/internal/adapters/secondary/nats"
	"hydrastream/internal/adapters/secondary/netguard"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
)

type persistedPairConfig struct {
	NATSURL   string    `json:"nats_url"`
	UpdatedAt time.Time `json:"updated_at"`
}

func resolveInitialNATSURL(clusterRole domain.NodeRole) (string, bool) {
	raw := strings.TrimSpace(os.Getenv("NATS_URL"))
	if raw != "" && !strings.EqualFold(raw, "auto") {
		return raw, false
	}
	if saved := loadSavedPairNATS(); saved != "" {
		return saved, clusterRole == domain.NodeRoleSlave
	}
	if clusterRole == domain.NodeRoleSlave {
		// Standalone hydra-recording-server.deb with NATS_URL=auto: auto-discover Master on 40400/UDP!
		return "", true
	}
	return "nats://localhost:4222", false
}

func connectOrStartEmbeddedJetStream(
	clusterRole domain.NodeRole,
	natsURL string,
) (*natsAdapter.StreamNATSPublisher, *natsAdapter.EmbeddedJetStreamServer) {
	if natsURL == "" {
		return nil, nil
	}
	pub, err := natsAdapter.NewStreamNATSPublisher(natsURL)
	if err == nil {
		return pub, nil
	}

	// Auto-boot embedded NATS v2 + JetStream in-process on Master when targeting local endpoint
	if clusterRole == domain.NodeRoleMaster && !strings.EqualFold(strings.TrimSpace(os.Getenv("EMBEDDED_NATS")), "false") {
		if isLocal, port := natsAdapter.IsLocalNATSEndpoint(natsURL); isLocal {
			jsDir := strings.TrimSpace(os.Getenv("NATS_JETSTREAM_DIR"))
			if jsDir == "" {
				jsDir = filepath.Join("storage", "nats-jetstream")
			}
			bindHost := strings.TrimSpace(os.Getenv("NATS_BIND_HOST"))
			if bindHost == "" {
				bindHost = "127.0.0.1"
			}
			srv, errSrv := natsAdapter.StartEmbeddedJetStream(bindHost, port, jsDir)
			if errSrv == nil {
				log.Printf("🚀 [HydraStream] Embedded NATS JetStream Broker active on nats://%s:%d (StoreDir=%s)\n", bindHost, port, jsDir)
				if pub2, err2 := natsAdapter.NewStreamNATSPublisher(srv.LocalClientURL()); err2 == nil {
					return pub2, srv
				}
				srv.Close()
			} else if bindHost != "127.0.0.1" && bindHost != "::1" && !strings.EqualFold(bindHost, "localhost") {
				log.Fatalf("❌ [FATAL] Embedded NATS refused insecure external bind on %s:%d: %v", bindHost, port, errSrv)
			} else {
				log.Printf("⚠️ [HydraStream] Embedded NATS JetStream failed to bind :%d: %v\n", port, errSrv)
			}
		}
	}

	log.Printf("⚠️ [HydraStream] NATS Event Mesh (%s) not reachable: %v (auto-discovery/standalone active)\n", natsURL, err)
	return nil, nil
}

func loadSavedPairNATS() string {
	dir := strings.TrimSpace(os.Getenv("CLOUD_FAILOVER_SPOOL_DIR"))
	if dir == "" {
		dir = "recordings"
	}
	b, err := os.ReadFile(filepath.Join(dir, "cluster_pair.json"))
	if err != nil {
		return ""
	}
	var cfg persistedPairConfig
	if json.Unmarshal(b, &cfg) == nil {
		return strings.TrimSpace(cfg.NATSURL)
	}
	return ""
}

func savePairNATS(natsURL string) {
	dir := strings.TrimSpace(os.Getenv("CLOUD_FAILOVER_SPOOL_DIR"))
	if dir == "" {
		dir = "recordings"
	}
	_ = os.MkdirAll(dir, 0755)
	raw, err := json.MarshalIndent(persistedPairConfig{NATSURL: natsURL, UpdatedAt: time.Now().UTC()}, "", "  ")
	if err == nil {
		_ = os.WriteFile(filepath.Join(dir, "cluster_pair.json"), raw, 0644)
	}
}

func startRecordingServerServices(
	parentCtx context.Context,
	streamService *application.StreamService,
	rtspIngestor *ingest.RTSPIngestor,
	balancer *application.BalancerService,
	failoverRepo *cloudspool.FailoverRepository,
	initialNATS *natsAdapter.StreamNATSPublisher,
	initialNATSURL string,
	autoDiscoverMaster bool,
) func() {
	ctx, cancel := context.WithCancel(parentCtx)

	var mu sync.Mutex
	activeNATS := initialNATS
	currentNATSURL := initialNATSURL

	pairLive := func(pCtx context.Context, targetNATS string) error {
		pub, err := natsAdapter.NewStreamNATSPublisher(targetNATS)
		if err != nil {
			return err
		}
		mesh := natsAdapter.NewClusterNATSMesh(pub.Conn())
		rtspIngestor.SetPublisher(pub)
		streamService.SetRecordingPublisher(pub)
		if failoverRepo != nil {
			failoverRepo.SetPublisher(pub)
		}
		balancer.AttachMesh(pCtx, mesh)
		savePairNATS(targetNATS)

		mu.Lock()
		old := activeNATS
		activeNATS = pub
		currentNATSURL = targetNATS
		mu.Unlock()
		if old != nil && old != pub {
			old.Close()
		}
		log.Printf("✅ [RecordingServer] Live-paired with Master NATS at %s!\n", targetNATS)
		return nil
	}
	streamService.SetClusterPairHandler(pairLive)

	// 1. Start RTSP Retransmitter (:8554) with shared bind policy (127.0.0.1 default; auth required if exposed).
	relayPort := parseEnvPort("RTSP_RELAY_PORT", 8554)
	relayBindHost := strings.TrimSpace(os.Getenv("RTSP_RELAY_BIND_HOST"))
	relayUser := strings.TrimSpace(os.Getenv("RTSP_RELAY_AUTH_USER"))
	relayPass := strings.TrimSpace(os.Getenv("RTSP_RELAY_AUTH_PASS"))
	hasRelayAuth := relayUser != "" && relayPass != ""
	relayAddr, _, bindErr := netguard.ValidateServiceBind(relayBindHost, relayPort, hasRelayAuth)
	if bindErr != nil {
		log.Fatalf("❌ [FATAL] RTSP Relay bind rejected: %v", bindErr)
	}
	retransmitter := ingest.NewRTSPRetransmitter(rtspIngestor, relayAddr)
	if hasRelayAuth {
		retransmitter.SetBasicAuth(relayUser, relayPass)
	}
	if err := retransmitter.Start(ctx); err != nil {
		log.Printf("⚠️ [RTSP Relay] Could not bind %s (%v)\n", relayAddr, err)
	} else {
		log.Printf("📡 [RTSP Relay] Zero-camera-load retransmission listening on rtsp://%s/<stream_id> (auth=%v)\n", relayAddr, hasRelayAuth)
	}

	// 2. 40400/UDP Auto-Discovery Responder: DISABLED by default; requires ENABLE_UDP_DISCOVERY=true
	// and DISCOVERY_HMAC_KEY outside HYDRA_ENV=development.
	udpPort := parseEnvPort("DISCOVERY_UDP_PORT", discovery.DefaultDiscoveryUDPPort)
	streamService.SetDiscoveryUDPPort(udpPort)
	var udpAgent *discovery.UDPDiscoveryAgent
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ENABLE_UDP_DISCOVERY")), "true") {
		hmacKey := strings.TrimSpace(os.Getenv("DISCOVERY_HMAC_KEY"))
		if hmacKey == "" && !isExplicitDevelopmentMode() {
			log.Fatalf("❌ [FATAL] ENABLE_UDP_DISCOVERY=true requires DISCOVERY_HMAC_KEY outside HYDRA_ENV=development")
		}
		hostname, _ := os.Hostname()
		httpPort := parseEnvPort("PORT", 8080)
		livePort := parseEnvPort("WSP_PORT", 8085)

		udpAgent = discovery.NewUDPDiscoveryAgent(udpPort, func() domain.DiscoveredRecordingServer {
			mu.Lock()
			nURL := currentNATSURL
			mu.Unlock()
			snap, _ := streamService.GetClusterMetrics(ctx)
			var streams int
			var score float64
			if snap != nil && len(snap.Nodes) > 0 {
				streams = snap.TotalStreams
				score = snap.Nodes[0].LoadScore
			}
			return domain.DiscoveredRecordingServer{
				NodeID:        balancer.NodeID(),
				Role:          balancer.Role(),
				Hostname:      hostname,
				OS:            runtime.GOOS,
				IP:            balancer.LocalIP(),
				ExternalIP:    strings.TrimSpace(os.Getenv("EXTERNAL_IP")),
				HTTPPort:      httpPort,
				LiveViewPort:  livePort,
				RTSPRelayPort: relayPort,
				NATSURL:       domain.RedactURLCredentials(nURL),
				NATSConnected: balancer.HasMesh(),
				ActiveStreams: streams,
				LoadScore:     score,
			}
		})
		udpAgent.SetHMACKey(hmacKey)
		if err := udpAgent.Start(ctx); err != nil {
			log.Printf("⚠️ [Discovery] Could not bind UDP %d (%v)\n", udpPort, err)
		} else {
			log.Printf("🔍 [Discovery] Recording Server LAN responder listening on %d/UDP (hmac=%v)\n", udpPort, hmacKey != "")
		}
	} else {
		log.Println("🔒 [Discovery] 40400/UDP LAN responder disabled by default (set ENABLE_UDP_DISCOVERY=true to enable)")
	}

	// 3. Zero-Touch Auto-Join: Slave discovers Master's NATS URL only when UDP discovery is explicitly enabled.
	if udpAgent != nil && balancer.Role() == domain.NodeRoleSlave && (autoDiscoverMaster || !balancer.HasMesh()) {
		go func() {
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			for {
				if balancer.HasMesh() {
					return
				}
				if foundURL, err := discovery.FindMasterNATS(ctx, udpPort, 900*time.Millisecond); err == nil && foundURL != "" {
					if err := pairLive(ctx, foundURL); err == nil {
						return
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}

	return func() {
		cancel()
		if udpAgent != nil {
			udpAgent.Stop()
		}
		retransmitter.Stop()
		mu.Lock()
		pub := activeNATS
		activeNATS = nil
		mu.Unlock()
		if pub != nil {
			pub.Close()
		}
	}
}

func parseEnvPort(key string, def int) int {
	raw := strings.TrimPrefix(strings.TrimSpace(os.Getenv(key)), ":")
	if v, err := strconv.Atoi(raw); err == nil && v > 0 {
		return v
	}
	return def
}
