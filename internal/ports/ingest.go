package ports

import (
	"context"

	"hydrastream/internal/domain"
)

// StreamIngestor defines the secondary port for managing live video stream ingestion sessions.
type StreamIngestor interface {
	StartIngest(ctx context.Context, stream *domain.Stream) error
	StopIngest(ctx context.Context, streamID string) error
	GetIngestStats(ctx context.Context, streamID string) (*domain.IngestStats, error)
	ListActiveIngests(ctx context.Context) ([]*domain.IngestStats, error)
}

// RTPStreamSource provides non-blocking 1-to-N raw RTP packet subscriptions for WebRTC egress.
type RTPStreamSource interface {
	SubscribeRTP(streamID string) (<-chan []byte, func())
}

// AnnexBStreamSource provides complete reassembled Annex-B access units with 90kHz monotonic RTP timestamps and instant GOP replay.
type AnnexBStreamSource interface {
	SubscribeAnnexB(streamID string) (<-chan domain.AnnexBFrame, func())
}
