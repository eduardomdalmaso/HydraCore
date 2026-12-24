package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"hydrastream/internal/adapters/primary/http/middleware"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

type resolveURIRequest struct {
	ProfileToken  string                `json:"profile_token"`
	CredentialRef *domain.CredentialRef `json:"credential_ref,omitempty"`
}

func (h *Handler) handleDevices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.deviceUC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device service unavailable")
		return
	}
	tenantID := middleware.GetTenantID(r.Context())

	switch r.Method {
	case http.MethodGet:
		devices, err := h.deviceUC.ListDevices(r.Context(), tenantID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": devices, "total": len(devices)})
	case http.MethodPost:
		var dev domain.Device
		if err := json.NewDecoder(r.Body).Decode(&dev); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		dev.TenantID = tenantID
		if err := h.deviceUC.RegisterDevice(r.Context(), &dev); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(&dev)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) handleDeviceDiscover(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.deviceUC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device service unavailable")
		return
	}
	var req struct {
		TimeoutSeconds int `json:"timeout_seconds"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	timeout := 3 * time.Second
	if req.TimeoutSeconds > 0 && req.TimeoutSeconds <= 15 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	devices, err := h.deviceUC.DiscoverDevices(r.Context(), middleware.GetTenantID(r.Context()), timeout)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": devices, "total": len(devices)})
}

func (h *Handler) handleDeviceProbe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if h.deviceUC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device service unavailable")
		return
	}
	var req domain.ONVIFProbeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	dev, err := h.deviceUC.ProbeDevice(r.Context(), middleware.GetTenantID(r.Context()), req)
	if err != nil {
		if errors.Is(err, domain.ErrProbeTargetBlocked) {
			writeJSONError(w, http.StatusForbidden, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(dev)
}

func (h *Handler) handleDeviceByID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.deviceUC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device service unavailable")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/devices/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSONError(w, http.StatusBadRequest, "device_id is required")
		return
	}
	deviceID := parts[0]
	tenantID := middleware.GetTenantID(r.Context())

	if len(parts) == 2 && parts[1] == "profiles" && r.Method == http.MethodGet {
		profiles, err := h.deviceUC.GetDeviceProfiles(r.Context(), tenantID, deviceID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, domain.ErrDeviceNotFound) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"device_id": deviceID, "profiles": profiles})
		return
	}

	if len(parts) == 2 && parts[1] == "resolve" && r.Method == http.MethodPost {
		var req resolveURIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		uri, err := h.deviceUC.ResolveStreamURI(r.Context(), tenantID, deviceID, req.ProfileToken, req.CredentialRef)
		if err != nil {
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, domain.ErrDeviceNotFound), errors.Is(err, domain.ErrSecretNotFound):
				status = http.StatusNotFound
			case errors.Is(err, domain.ErrSecretVaultUnavailable):
				status = http.StatusServiceUnavailable
			}
			writeJSONError(w, status, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"device_id": deviceID, "profile_token": req.ProfileToken, "stream_uri": uri})
		return
	}

	switch r.Method {
	case http.MethodGet:
		dev, err := h.deviceUC.GetDevice(r.Context(), tenantID, deviceID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, domain.ErrDeviceNotFound) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(dev)
	case http.MethodDelete:
		cascade := strings.EqualFold(r.URL.Query().Get("cascade"), "true")
		if err := h.deviceUC.DeleteDevice(r.Context(), tenantID, deviceID, cascade); err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, domain.ErrDeviceNotFound):
				status = http.StatusNotFound
			case errors.Is(err, domain.ErrDeviceHasDependentSources):
				status = http.StatusConflict
			}
			writeJSONError(w, status, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) SetDeviceUseCase(uc ports.DeviceUseCase) {
	h.deviceUC = uc
}
