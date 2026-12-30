package ports

import (
	"context"

	"hydrastream/internal/domain"
)

// StartSessionRequest describes an ingest session command sent from Go Control Plane to Rust Data Plane.
// Ephemeral credentials travel ONLY in the local UDS JSON body and are never placed in CLI args or logs.
type StartSessionRequest struct {
	SourceID    string            `json:"source_id"`
	TenantID    string            `json:"tenant_id"`
	Kind        domain.SourceKind `json:"kind"`
	Codec       string            `json:"codec,omitempty"`
	HostIP      string            `json:"host_ip"`
	Port        int               `json:"port"`
	Path        string            `json:"path"`
	Username    string            `json:"username,omitempty"`
	Secret      domain.Secret     `json:"-"` // Caller serializes explicitly via Reveal() only on trusted UDS transport.
}

// ConsumerPolicy configures a compressed or decoded consumer attached to an active MediaSession.
type ConsumerPolicy struct {
	ConsumerID     string                     `json:"consumer_id"`
	Representation domain.MediaRepresentation `json:"representation"`
	PixelFormat    string                     `json:"pixel_format,omitempty"`
	TargetFPS      float64                    `json:"target_fps,omitempty"`
	QueueCapacity  int                        `json:"queue_capacity,omitempty"`
}

// ConsumerHandle returns the attachment descriptor for a registered consumer.
type ConsumerHandle struct {
	ConsumerID     string                     `json:"consumer_id"`
	SourceID       string                     `json:"source_id"`
	Representation domain.MediaRepresentation `json:"representation"`
	SHMKey         string                     `json:"shm_key,omitempty"`
}

// SessionMetrics reports live non-sensitive telemetry for an active Rust MediaSession.
type SessionMetrics struct {
	SourceID            string  `json:"source_id"`
	Codec               string  `json:"codec,omitempty"`
	Health              string  `json:"health,omitempty"`
	StreamEpoch         uint64  `json:"stream_epoch"`
	ReconnectCount      uint64  `json:"reconnect_count"`
	PublishedPackets    uint64  `json:"published_packets"`
	DroppedPacketsTotal uint64  `json:"dropped_packets_total"`
	RXBytesTotal        uint64  `json:"rx_bytes_total"`
	TXBytesTotal        uint64  `json:"tx_bytes_total"`
	IngestFPS           float64 `json:"ingest_fps"`
	IngestBitrateKbps   float64 `json:"ingest_bitrate_kbps"`
	EgressBitrateKbps   float64 `json:"egress_bitrate_kbps"`
	LastPacketAgeMs     *uint64 `json:"last_packet_age_ms,omitempty"`
	DecoderActive       bool    `json:"decoder_active"`
	CompressedConsumers int     `json:"compressed_consumers"`
	DecodedConsumers    int     `json:"decoded_consumers"`
}

// MediaEngineClient is the control-plane boundary through which Go orchestrates Rust Data Plane sessions.
// Go manages lifecycle, authorization, and telemetry while Rust owns the media hot path.
type MediaEngineClient interface {
	StartSession(ctx context.Context, req StartSessionRequest) error
	StopSession(ctx context.Context, sourceID string) error
	RegisterConsumer(ctx context.Context, sourceID string, policy ConsumerPolicy) (*ConsumerHandle, error)
	UnregisterConsumer(ctx context.Context, sourceID, consumerID string) error
	GetSessionMetrics(ctx context.Context, sourceID string) (*SessionMetrics, error)
	ListSessions(ctx context.Context) ([]*SessionMetrics, error)
}
