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

const maxJSONBodyBytes = 1 << 20 // 1 MiB

type createDeviceRequest struct {
	domain.Device
	Credentials *struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"credentials,omitempty"`
}

type setCredentialsRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type resolveURIRequest struct {
	ProfileToken string `json:"profile_token"`
}

func canMutate(role string) bool {
	return strings.EqualFold(role, "admin") ||
		strings.EqualFold(role, "operator") ||
		strings.EqualFold(role, "superadmin") ||
		strings.EqualFold(role, "system")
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
			writeJSONError(w, http.StatusInternalServerError, "failed to list devices")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": devices, "total": len(devices)})
	case http.MethodPost:
		if !canMutate(middleware.GetUserRole(r.Context())) {
			writeJSONError(w, http.StatusForbidden, "forbidden: insufficient role permissions")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		var req createDeviceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		dev := req.Device
		dev.TenantID = tenantID
		var user string
		var secret domain.Secret
		if req.Credentials != nil {
			user = req.Credentials.Username
			secret = domain.Secret(req.Credentials.Password)
		}
		if err := h.deviceUC.CreateDevice(r.Context(), &dev, user, secret); err != nil {
			status := http.StatusBadRequest
			switch {
			case errors.Is(err, domain.ErrAlreadyExists):
				status = http.StatusConflict
			case errors.Is(err, domain.ErrProbeTargetBlocked):
				status = http.StatusForbidden
			case errors.Is(err, domain.ErrSecretVaultUnavailable):
				status = http.StatusServiceUnavailable
			}
			writeJSONError(w, status, err.Error())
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
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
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
		writeJSONError(w, http.StatusBadGateway, "device discovery failed")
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
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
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
		writeJSONError(w, http.StatusBadGateway, "device probe failed")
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

	if len(parts) == 2 && parts[1] == "credentials" && r.Method == http.MethodPut {
		if !canMutate(middleware.GetUserRole(r.Context())) {
			writeJSONError(w, http.StatusForbidden, "forbidden: insufficient role permissions")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		var req setCredentialsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		if err := h.deviceUC.SetCredentials(r.Context(), tenantID, deviceID, req.Username, domain.Secret(req.Password)); err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, domain.ErrDeviceNotFound):
				status = http.StatusNotFound
			case errors.Is(err, domain.ErrSecretVaultUnavailable):
				status = http.StatusServiceUnavailable
			}
			writeJSONError(w, status, err.Error())
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if len(parts) == 2 && parts[1] == "resolve" && r.Method == http.MethodPost {
		if !canMutate(middleware.GetUserRole(r.Context())) {
			writeJSONError(w, http.StatusForbidden, "forbidden: insufficient role permissions")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		var req resolveURIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		uri, err := h.deviceUC.ResolveStreamURI(r.Context(), tenantID, deviceID, req.ProfileToken)
		if err != nil {
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, domain.ErrDeviceNotFound), errors.Is(err, domain.ErrSecretNotFound):
				status = http.StatusNotFound
			case errors.Is(err, domain.ErrUnsupportedForDeviceKind):
				status = http.StatusUnprocessableEntity
			case errors.Is(err, domain.ErrProbeTargetBlocked):
				status = http.StatusForbidden
			case errors.Is(err, domain.ErrSecretVaultUnavailable):
				status = http.StatusServiceUnavailable
			case errors.Is(err, domain.ErrDeviceAuthFailed):
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "device authentication failed", "code": "device_auth_failed"})
				return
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
		if !canMutate(middleware.GetUserRole(r.Context())) {
			writeJSONError(w, http.StatusForbidden, "forbidden: insufficient role permissions")
			return
		}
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
