package main

import (
	"context"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	httpAdapter "hydrastream/internal/adapters/primary/http"
	"hydrastream/internal/adapters/secondary/gpu"
	"hydrastream/internal/adapters/secondary/ingest"
	"hydrastream/internal/adapters/secondary/logger"
	"hydrastream/internal/adapters/secondary/memory"
	natsAdapter "hydrastream/internal/adapters/secondary/nats"
	"hydrastream/internal/adapters/secondary/onvif"
	webrtcAdapter "hydrastream/internal/adapters/secondary/webrtc"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

func main() {
	ringLogger := logger.NewRingLogger(1000)
	log.SetOutput(io.MultiWriter(os.Stdout, ringLogger))

	log.Println("[HydraStream] Initializing Data Plane Engine (Hexagonal Architecture + DDD)...")
	httpAdapter.StopAllH264Bridges()

	hw := gpu.DetectHardware()

	streamRepo := memory.NewStreamRepository()
	secretVault, deviceRepo := initVaultAndDeviceRepo()
	sourceRepo := memory.NewMediaSourceRepository()
	rtspIngestor := ingest.NewRTSPIngestor()
	onvifAdapter := onvif.NewONVIFAdapter()

	streamService := application.NewStreamService(streamRepo, rtspIngestor, onvifAdapter, ringLogger)
	whepGW := webrtcAdapter.NewPionWHEPGateway(rtspIngestor)
	streamService.SetWebRTCGateway(whepGW)

	sourceService := application.NewMediaSourceService(sourceRepo, streamService)
	deviceService := application.NewDeviceService(deviceRepo, sourceRepo, onvifAdapter, secretVault)
	deviceService.SetSessionStopper(sourceService)
	sourceService.AttachDeviceCoordination(deviceRepo, deviceService.SharedLocker())

	apiHandler := httpAdapter.NewHandler(streamService)
	apiHandler.SetDeviceUseCase(deviceService)
	apiHandler.SetMediaSourceUseCase(sourceService)

	mux := http.NewServeMux()
	apiHandler.RegisterRoutes(mux)

	engineCtx, cancelEngine := context.WithCancel(context.Background())
	defer cancelEngine()
	stopRustEngine, err := startAndSuperviseRustEngine(engineCtx)
	if err != nil {
		log.Fatalf("❌ [HydraStream] Refusing to start without healthy hydra-engine: %v", err)
	}

	go func() {
		time.Sleep(1 * time.Second)
		syncCamerasFromDB(streamService)
	}()

	clusterRole := domain.NodeRole(strings.ToLower(os.Getenv("CLUSTER_ROLE")))
	if clusterRole != domain.NodeRoleSlave {
		clusterRole = domain.NodeRoleMaster
	}

	natsURL, autoDiscoverMaster := resolveInitialNATSURL(clusterRole)
	natsPub, embeddedNATS := connectOrStartEmbeddedJetStream(clusterRole, natsURL)
	if natsPub != nil {
		log.Printf("✅ [HydraStream] NATS Event Mesh (JetStream) connected to %s!\n", natsURL)
		rtspIngestor.SetPublisher(natsPub)
		streamService.SetRecordingPublisher(natsPub)
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = ":8080"
	} else if !strings.HasPrefix(port, ":") {
		port = ":" + port
	}

	var mesh ports.ClusterMesh
	if natsPub != nil {
		mesh = natsAdapter.NewClusterNATSMesh(natsPub.Conn())
	}
	nodeID := os.Getenv("NODE_ID")
	balancer := application.NewBalancerService(
		nodeID,
		clusterRole,
		"http://localhost"+port,
		streamService,
		mesh,
		domain.DefaultBalancerConfig(),
	)
	streamService.SetClusterBalancer(balancer)
	balancer.Start(context.Background())

	var recPub ports.RecordingEventPublisher
	if natsPub != nil {
		recPub = natsPub
	}
	failoverRepo, stopStorage := setupStorageAndCloudFailover(streamService, balancer, recPub)
	stopRecordingNode := startRecordingServerServices(
		context.Background(), streamService, rtspIngestor, balancer, failoverRepo, natsPub, natsURL, autoDiscoverMaster,
	)

	server := &http.Server{
		Addr:         port,
		Handler:      httpAdapter.WithCORS(mux),
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}

	go func() {
		log.Printf("[HydraStream] Data Plane API & Telemetry listening on http://localhost%s\n", port)
		log.Printf("[HydraStream] Status: ONLINE | Active Hardware: %s [%s]\n", hw.Model, hw.EngineName)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[HydraStream] Server failed: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("🛑 [HydraStream] Shutting down Data Plane gracefully...")
	stopRecordingNode()
	stopStorage()
	whepGW.CloseAll()
	balancer.Stop()
	if embeddedNATS != nil {
		log.Println("🛑 [HydraStream] Shutting down embedded NATS JetStream Broker...")
		embeddedNATS.Close()
	}
	httpAdapter.StopAllH264Bridges()
	log.Println("🛑 [HydraStream] Terminating managed Rust hydra-engine...")
	stopRustEngine()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	log.Println("✅ [HydraStream] Stopped.")
}
