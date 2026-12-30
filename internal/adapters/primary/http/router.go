package http

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"hydrastream/internal/adapters/primary/http/middleware"
)

// RegisterRoutes attaches REST API endpoints to a ServeMux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Telemetry & Health Handler
	telH := NewTelemetryHandler(h.useCase)
	onvifH := NewONVIFHandler(h.useCase)
	diagH := NewDiagnosticsHandler(h.useCase)
	storageH := NewStorageHandler(h.useCase)

	// Helper to protect endpoints with Auth and optional RBAC middlewares
	authEndpoint := func(pattern string, fn http.HandlerFunc, roles ...string) {
		var handler http.Handler = http.HandlerFunc(fn)
		if len(roles) > 0 {
			handler = middleware.RequireRole(roles...)(handler)
		}
		handler = middleware.AuthMiddleware(handler)
		mux.Handle(pattern, handler)
	}

	// 1. Public Endpoints (Root Discovery, Health, Metrics, Swagger, Samples)
	mux.HandleFunc("/", telH.HandleRoot)
	mux.HandleFunc("/healthz", telH.HandleHealthz)
	mux.HandleFunc("/readyz", telH.HandleReadyz)
	mux.HandleFunc("/metrics", h.handleMetrics)
	mux.HandleFunc("/swagger/", ServeSwaggerUI)
	mux.HandleFunc("/swagger/doc.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(OpenAPI3Spec))
	})
	mux.HandleFunc("/samples/", func(w http.ResponseWriter, r *http.Request) {
		relPath := strings.TrimPrefix(r.URL.Path, "/samples/")
		target, ok := resolveSamplePath("samples", relPath)
		if !ok {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		if fi, err := os.Stat(target); err == nil && !fi.IsDir() {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			http.ServeFile(w, r, target)
			return
		}
		http.NotFound(w, r)
	})

	// 2. Protected Stream Management Endpoints (Auth Required)
	authEndpoint("/api/v1/streams", h.handleStreams)
	authEndpoint("/api/v1/streams/", h.handleStreamByID)
	authEndpoint("/api/v1/streams/publish", h.HandlePublishStream, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/streams/probe", h.HandleProbeStream, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/streams/samples", h.HandleListSamples)
	authEndpoint("/api/v1/ingest/stats", h.handleIngestStats)
	authEndpoint("/api/v1/ingest/stats/", h.handleIngestStats)
	authEndpoint("/api/v1/cluster/topology", h.handleClusterTopology)
	authEndpoint("/api/v1/cluster/metrics", h.handleClusterMetrics)
	authEndpoint("/api/v1/cluster/discover", storageH.HandleDiscoverServers)
	authEndpoint("/api/v1/cluster/pair", storageH.HandlePairCluster, "admin", "superadmin", "system")
	authEndpoint("/api/v1/info", h.handleSystemInfo)

	// 2b. Recording Server Archive Storage (Multi-Disk JBOD, Mirror, Parity, S3 & Cleaner)
	authEndpoint("/api/v1/storage/candidates", storageH.HandleCandidates)
	authEndpoint("/api/v1/storage/config", storageH.HandleConfig, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/storage/disks", storageH.HandleDisks, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/storage/disks/", storageH.HandleDiskByID, "admin", "superadmin", "system")
	authEndpoint("/api/v1/storage/cleaner", storageH.HandleCleaner, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/storage/cleaner/run", storageH.HandleRunCleaner, "admin", "superadmin", "system")
	authEndpoint("/api/v1/storage/rebuild", storageH.HandleParityRebuild, "admin", "superadmin", "system")

	// 3. Chaos Injection Endpoints (Admin Required)
	authEndpoint("/api/v1/chaos/inject", h.handleChaosInject, "admin", "superadmin")
	authEndpoint("/api/v1/chaos/reset", h.handleChaosReset, "admin", "superadmin")

	// 4. Protected Telemetry, Hardware & Logs Endpoints
	authEndpoint("/api/v1/health", telH.HandleHealth)
	authEndpoint("/api/v1/telemetry", telH.HandleUnifiedTelemetry)
	authEndpoint("/api/v1/telemetry/hardware", telH.HandleHardware)
	authEndpoint("/api/v1/telemetry/logs", telH.HandleLogs)
	authEndpoint("/api/v1/telemetry/errors", telH.HandleErrors)
	authEndpoint("/api/v1/telemetry/stats", h.handleControlPanelTelemetry)
	authEndpoint("/api/v1/diagnostics", diagH.HandleSystemDiagnostics)

	// 5. Protected ONVIF Discovery & Ingestion (legacy aliases)
	authEndpoint("/api/v1/onvif/discover", onvifH.HandleDiscover, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/onvif/probe", onvifH.HandleProbe, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/onvif/import", onvifH.HandleImport, "admin", "operator", "superadmin")

	// 5b. Protected HydraDevice & Unified MediaSource Endpoints (1:N Device -> MediaSource)
	authEndpoint("/api/v1/devices", h.handleDevices)
	authEndpoint("/api/v1/devices/discover", h.handleDeviceDiscover, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/devices/probe", h.handleDeviceProbe, "admin", "operator", "superadmin", "system")
	authEndpoint("/api/v1/devices/", h.handleDeviceByID)
	authEndpoint("/api/v1/sources", h.handleSources)
	authEndpoint("/api/v1/sources/", h.handleSourceByID)

	// 6. Direct Recording Fragments Ingestion
	authEndpoint("/api/v1/recordings/fragments", h.fragHandler.HandleGeneralRecordingsIngest, "admin", "operator", "superadmin", "system")

	// 7. WebRTC HTTP Egress Protocol (WHEP) Egress Gateway
	mux.HandleFunc("/whep", h.whepHandler.HandleRootWHEP)
	mux.HandleFunc("/whep/", h.whepHandler.HandleRootWHEP)
}


// resolveSamplePath resolves relPath safely inside baseDir, blocking path traversal
// across both Unix and Windows path separators.
func resolveSamplePath(baseDir, relPath string) (string, bool) {
	if relPath == "" || strings.ContainsRune(relPath, '\x00') {
		return "", false
	}
	normalized := strings.ReplaceAll(relPath, "\\", "/")
	if strings.HasPrefix(normalized, "/") || filepath.IsAbs(relPath) {
		return "", false
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", false
	}
	absTarget, err := filepath.Abs(filepath.Join(absBase, filepath.FromSlash(normalized)))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return absTarget, true
}

// WithCORS wraps an http.Handler with universal Cross-Origin Resource Sharing headers.
func WithCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS, HEAD")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key, X-Requested-With, Range, Accept, Origin")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Content-Type, X-Total-Count")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		next.ServeHTTP(w, r)
	})
}
