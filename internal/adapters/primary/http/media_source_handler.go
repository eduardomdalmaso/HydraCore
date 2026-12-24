package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"hydrastream/internal/adapters/primary/http/middleware"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

func (h *Handler) handleSources(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.sourceUC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "media source service unavailable")
		return
	}
	tenantID := middleware.GetTenantID(r.Context())

	switch r.Method {
	case http.MethodGet:
		var (
			items []*domain.MediaSource
			err   error
		)
		if devID := strings.TrimSpace(r.URL.Query().Get("device_id")); devID != "" {
			items, err = h.sourceUC.ListSourcesByDevice(r.Context(), tenantID, devID)
		} else {
			items, err = h.sourceUC.ListSources(r.Context(), tenantID)
		}
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "failed to list media sources")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "total": len(items)})
	case http.MethodPost:
		if !canMutate(middleware.GetUserRole(r.Context())) {
			writeJSONError(w, http.StatusForbidden, "forbidden: insufficient role permissions")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		var src domain.MediaSource
		if err := json.NewDecoder(r.Body).Decode(&src); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		src.TenantID = tenantID
		if err := h.sourceUC.CreateSource(r.Context(), &src); err != nil {
			status := http.StatusBadRequest
			switch {
			case errors.Is(err, domain.ErrAlreadyExists):
				status = http.StatusConflict
			case errors.Is(err, domain.ErrProbeTargetBlocked):
				status = http.StatusForbidden
			case errors.Is(err, domain.ErrDeviceNotFound):
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(src.SanitizedCopy())
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) handleSourceByID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if h.sourceUC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "media source service unavailable")
		return
	}
	sourceID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/sources/"), "/")
	if sourceID == "" {
		writeJSONError(w, http.StatusBadRequest, "source_id is required")
		return
	}
	tenantID := middleware.GetTenantID(r.Context())

	switch r.Method {
	case http.MethodGet:
		src, err := h.sourceUC.GetSource(r.Context(), tenantID, sourceID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, domain.ErrMediaSourceNotFound) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(src.SanitizedCopy())
	case http.MethodDelete:
		if !canMutate(middleware.GetUserRole(r.Context())) {
			writeJSONError(w, http.StatusForbidden, "forbidden: insufficient role permissions")
			return
		}
		if err := h.sourceUC.DeleteSource(r.Context(), tenantID, sourceID); err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, domain.ErrMediaSourceNotFound):
				status = http.StatusNotFound
			case errors.Is(err, domain.ErrLegacySourceReadOnly):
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

func (h *Handler) SetMediaSourceUseCase(uc ports.MediaSourceUseCase) {
	h.sourceUC = uc
}
