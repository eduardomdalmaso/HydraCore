package domain

import (
	"regexp"
	"strings"
	"time"
)

var validSourceIDRegex = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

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
	if !validSourceIDRegex.MatchString(s.SourceID) {
		return ErrInvalidSource
	}
	if strings.TrimSpace(s.TenantID) == "" {
		return ErrInvalidSource
	}
	switch s.Kind {
	case SourceKindRTSP, SourceKindRTMP, SourceKindFile:
	default:
		return ErrInvalidSource
	}
	hasDev := strings.TrimSpace(s.DeviceID) != ""
	hasProf := strings.TrimSpace(s.ProfileToken) != ""
	hasEndpoint := strings.TrimSpace(s.Endpoint) != ""
	// Reject half-specified device reference
	if hasDev != hasProf {
		return ErrInvalidSource
	}
	hasDeviceProfile := hasDev && hasProf
	// Strict XOR between (DeviceID+ProfileToken) and Endpoint
	if hasDeviceProfile == hasEndpoint {
		return ErrInvalidSource
	}
	if hasDeviceProfile {
		if s.Kind != SourceKindRTSP || s.CredentialRef != nil {
			return ErrInvalidSource
		}
	}
	if hasEndpoint && HasEmbeddedCredentials(s.Endpoint) {
		return ErrEndpointHasCredentials
	}
	if s.Kind == SourceKindFile {
		clean := strings.TrimPrefix(s.Endpoint, "file://")
		if strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
			return ErrInvalidSource
		}
	}
	if s.Status == "" {
		s.Status = SourceStatusStopped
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
