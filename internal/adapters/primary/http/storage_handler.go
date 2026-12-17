package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

// StorageHandler exposes REST endpoints for Recording Server Archive Storage (JBOD, Mirror, Parity, S3, Cleaner)
// and LAN 40400/UDP Auto-Discovery + Live NATS Pairing.
type StorageHandler struct {
	useCase ports.StreamUseCase
}

// NewStorageHandler constructs a StorageHandler.
func NewStorageHandler(uc ports.StreamUseCase) *StorageHandler {
	return &StorageHandler{useCase: uc}
}

// HandleCandidates lists mounted physical host partitions (GET /api/v1/storage/candidates).
func (sh *StorageHandler) HandleCandidates(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	list, err := sh.useCase.ListDiskCandidates(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	if list == nil {
		list = []domain.DiskCandidate{}
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"candidates": list,
		"count":      len(list),
	})
}

// HandleConfig reads or updates ArchiveMode (jbod_spillover, mirror, parity, internal_s3, external_s3).
func (sh *StorageHandler) HandleConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		cfg, st, err := sh.useCase.GetArchiveStorageStatus(r.Context())
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"config": cfg,
			"status": st,
		})

	case http.MethodPut, http.MethodPost:
		var req domain.ArchiveStorageConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		st, err := sh.useCase.UpdateArchiveStorageConfig(r.Context(), req)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(st)

	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// HandleDisks lists or hot-adds physical disks to this Recording Server (GET/POST /api/v1/storage/disks).
func (sh *StorageHandler) HandleDisks(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		_, st, err := sh.useCase.GetArchiveStorageStatus(r.Context())
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(st)

	case http.MethodPost:
		var req domain.StorageDisk
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		disk, err := sh.useCase.AddStorageDisk(r.Context(), req)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(disk)

	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// HandleDiskByID removes a disk from active write rotation (DELETE /api/v1/storage/disks/{id}).
func (sh *StorageHandler) HandleDiskByID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodDelete {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	diskID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/storage/disks/"), "/")
	if diskID == "" {
		http.Error(w, `{"error":"disk_id required"}`, http.StatusBadRequest)
		return
	}
	if err := sh.useCase.RemoveStorageDisk(r.Context(), diskID); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleCleaner reads or updates StorageCleanerConfig (GET/PUT /api/v1/storage/cleaner).
func (sh *StorageHandler) HandleCleaner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		_, st, err := sh.useCase.GetArchiveStorageStatus(r.Context())
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"cleaner":         st.Cleaner,
			"paused_by_quota": st.PausedByQuota,
			"usage_pct":       st.UsagePct,
			"purged_segments": st.PurgedSegments,
			"last_cleaned_at": st.LastCleanedAt,
		})

	case http.MethodPut, http.MethodPost:
		var req domain.StorageCleanerConfig
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"invalid JSON body"}`, http.StatusBadRequest)
			return
		}
		st, err := sh.useCase.UpdateStorageCleaner(r.Context(), req)
		if err != nil {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(st)

	default:
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
	}
}

// HandleRunCleaner triggers immediate retention & quota cleanup (POST /api/v1/storage/cleaner/run).
func (sh *StorageHandler) HandleRunCleaner(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	st, err := sh.useCase.RunStorageCleaner(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(st)
}

// HandleParityRebuild triggers throttled XOR rebuild of missing parity shards (POST /api/v1/storage/rebuild).
func (sh *StorageHandler) HandleParityRebuild(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	healed, err := sh.useCase.TriggerParityRebuild(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"healed_shards": healed,
		"status":        "completed",
	})
}

// HandleDiscoverServers triggers LAN 40400/UDP discovery of Recording Servers (GET /api/v1/cluster/discover).
func (sh *StorageHandler) HandleDiscoverServers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	servers, err := sh.useCase.DiscoverRecordingServers(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		return
	}
	if servers == nil {
		servers = []domain.DiscoveredRecordingServer{}
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"servers": servers,
		"count":   len(servers),
	})
}

// HandlePairCluster attaches a Recording Server to a Master's NATS URL live without restart (POST /api/v1/cluster/pair).
func (sh *StorageHandler) HandlePairCluster(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		NATSURL string `json:"nats_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.NATSURL) == "" {
		http.Error(w, `{"error":"nats_url is required"}`, http.StatusBadRequest)
		return
	}
	if err := sh.useCase.PairClusterNATS(r.Context(), req.NATSURL); err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadGateway)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"paired":   true,
		"nats_url": strings.TrimSpace(req.NATSURL),
	})
}

// serveClipExport streams coalesced clip bytes for [from, to] over :8080.
func serveClipExport(uc ports.StreamUseCase, w http.ResponseWriter, r *http.Request, streamID string) {
	if r.Method != http.MethodGet {
		http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		return
	}
	var from, to time.Time
	if raw := r.URL.Query().Get("from"); raw != "" {
		from, _ = time.Parse(time.RFC3339, raw)
	}
	if raw := r.URL.Query().Get("to"); raw != "" {
		to, _ = time.Parse(time.RFC3339, raw)
	}
	data, ct, err := uc.ExportRecordingClip(r.Context(), streamID, from, to)
	if err != nil {
		if errors.Is(err, domain.ErrFragmentNotFound) {
			http.Error(w, `{"error":"no recorded segments found for requested window"}`, http.StatusNotFound)
		} else {
			http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusInternalServerError)
		}
		return
	}
	if ct == "" {
		ct = "video/mp4"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s_export.mp4"`, streamID))
	http.ServeContent(w, r, streamID+"_export.mp4", time.Now().UTC(), bytes.NewReader(data))
}
