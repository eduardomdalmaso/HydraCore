package domain

import (
	"errors"
	"strings"
	"time"
)

// SourceKind identifies how media is transported into HydraCore (protocol, not origin device).
type SourceKind string

const (
	SourceKindRTSP SourceKind = "rtsp"
	SourceKindRTMP SourceKind = "rtmp"
	SourceKindFile SourceKind = "file"
)

// SourceStatus describes the lifecycle state of a MediaSource.
type SourceStatus string

const (
	SourceStatusOnline      SourceStatus = "online"
	SourceStatusOffline     SourceStatus = "offline"
	SourceStatusReconnecting SourceStatus = "reconnecting"
	SourceStatusStopped     SourceStatus = "stopped"
	SourceStatusDegraded    SourceStatus = "degraded"
	SourceStatusUnavailable SourceStatus = "unavailable"
)

// MediaSource represents a single ingestible media feed (1:N relative to Device).
// A camera with main and sub profiles maps to two independent MediaSource records.
// Credentials are never stored inline; only an opaque CredentialRef is permitted.
type MediaSource struct {
	SourceID      string         `json:"source_id"`
	TenantID      string         `json:"tenant_id"`
	Name          string         `json:"name,omitempty"`
	Kind          SourceKind     `json:"kind"`
	DeviceID      string         `json:"device_id,omitempty"`
	ProfileToken  string         `json:"profile_token,omitempty"`
	Endpoint      string         `json:"endpoint,omitempty"`
	CredentialRef *CredentialRef `json:"credential_ref,omitempty"`
	PinnedNodeID  string         `json:"pinned_node_id,omitempty"`
	Status        SourceStatus   `json:"status"`
	Codec         string         `json:"codec,omitempty"`
	Resolution    string         `json:"resolution,omitempty"`
	IngestFPS     float64        `json:"ingest_fps,omitempty"`
	HasAudio      bool           `json:"has_audio,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

// Validate checks domain invariants for a MediaSource.
func (s *MediaSource) Validate() error {
	if strings.TrimSpace(s.SourceID) == "" {
		return errors.New("source_id is required")
	}
	if strings.TrimSpace(s.TenantID) == "" {
		return errors.New("tenant_id is required")
	}
	switch s.Kind {
	case SourceKindRTSP, SourceKindRTMP, SourceKindFile:
	default:
		return errors.New("kind must be rtsp, rtmp, or file")
	}
	hasDeviceProfile := strings.TrimSpace(s.DeviceID) != "" && strings.TrimSpace(s.ProfileToken) != ""
	hasEndpoint := strings.TrimSpace(s.Endpoint) != ""
	if !hasDeviceProfile && !hasEndpoint {
		return errors.New("either device_id+profile_token or endpoint is required")
	}
	if HasEmbeddedCredentials(s.Endpoint) {
		return errors.New("endpoint must not contain embedded credentials; use credential_ref")
	}
	if s.Status == "" {
		s.Status = SourceStatusOffline
	}
	return nil
}

// SanitizedCopy returns a shallow copy of the MediaSource with any URI credentials masked.
func (s *MediaSource) SanitizedCopy() *MediaSource {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Endpoint = RedactURLCredentials(cp.Endpoint)
	if s.CredentialRef != nil {
		ref := *s.CredentialRef
		cp.CredentialRef = &ref
	}
	return &cp
}

// MediaSourceFromStream projects a legacy Stream into a MediaSource for transition compatibility.
func MediaSourceFromStream(st *Stream) *MediaSource {
	if st == nil {
		return nil
	}
	kind := SourceKindRTSP
	lower := strings.ToLower(st.SourceURL)
	switch {
	case strings.HasPrefix(lower, "rtmp://"), strings.HasPrefix(lower, "rtmps://"):
		kind = SourceKindRTMP
	case strings.HasPrefix(lower, "file://"), strings.HasPrefix(lower, "synthetic://"):
		kind = SourceKindFile
	}
	status := SourceStatus(st.Status)
	if status == "" {
		status = SourceStatusOffline
	}
	return &MediaSource{
		SourceID:     st.StreamID,
		TenantID:     st.TenantID,
		Kind:         kind,
		Endpoint:     RedactURLCredentials(st.SourceURL),
		PinnedNodeID: st.PinnedNodeID,
		Status:       status,
		Codec:        st.Codec,
		Resolution:   st.Resolution,
		IngestFPS:    st.IngestFPS,
		CreatedAt:    st.CreatedAt,
		UpdatedAt:    st.CreatedAt,
	}
}
