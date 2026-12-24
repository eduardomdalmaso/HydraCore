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
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "total": len(items)})
	case http.MethodPost:
		var src domain.MediaSource
		if err := json.NewDecoder(r.Body).Decode(&src); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
			return
		}
		src.TenantID = tenantID
		if err := h.sourceUC.CreateSource(r.Context(), &src); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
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
		if err := h.sourceUC.DeleteSource(r.Context(), tenantID, sourceID); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, domain.ErrMediaSourceNotFound) {
				status = http.StatusNotFound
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
