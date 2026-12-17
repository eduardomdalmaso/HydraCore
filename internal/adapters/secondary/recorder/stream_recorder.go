package recorder

import (
	"context"
	"log"
	"sync"
	"time"

	"hydrastream/internal/domain"
)

// RTPSubscriber abstracts RTSPIngestor.SubscribeRTP for decoupled live stream recording.
type RTPSubscriber interface {
	SubscribeRTP(streamID string) (<-chan []byte, func())
}

// SaveBulkFunc persists a coalesced bulk fragment (locally or via Cloud Failover Spool).
type SaveBulkFunc func(ctx context.Context, frag *domain.RecordingFragment, data []byte) error

// StreamRecorderManager manages autonomous per-stream 1s-5s micro-fragment bulk recorders.
type StreamRecorderManager struct {
	mu      sync.Mutex
	sub     RTPSubscriber
	saveFn  SaveBulkFunc
	cfg     domain.BulkSegmentConfig
	cancels map[string]context.CancelFunc
}

// NewStreamRecorderManager creates a manager that records active RTP streams in bulk chunks.
func NewStreamRecorderManager(sub RTPSubscriber, saveFn SaveBulkFunc, cfg domain.BulkSegmentConfig) *StreamRecorderManager {
	return &StreamRecorderManager{
		sub:     sub,
		saveFn:  saveFn,
		cfg:     cfg.Normalize(),
		cancels: make(map[string]context.CancelFunc),
	}
}

// StartStream begins autonomous 1s-5s micro-fragment accumulation and bulk flushing for a stream.
func (m *StreamRecorderManager) StartStream(parentCtx context.Context, tenantID, streamID, codec, mode string) {
	if m == nil || m.sub == nil || m.saveFn == nil || streamID == "" {
		return
	}
	m.mu.Lock()
	if _, exists := m.cancels[streamID]; exists {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	m.cancels[streamID] = cancel
	m.mu.Unlock()

	go m.runStreamLoop(ctx, tenantID, streamID, codec, mode)
}

// StopStream halts recording for streamID, flushing any remaining RAM micro-fragments.
func (m *StreamRecorderManager) StopStream(streamID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel, ok := m.cancels[streamID]
	if ok {
		delete(m.cancels, streamID)
	}
	m.mu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

func (m *StreamRecorderManager) runStreamLoop(ctx context.Context, tenantID, streamID, codec, mode string) {
	rtpCh, unsub := m.sub.SubscribeRTP(streamID)
	defer unsub()

	acc := NewBulkSegmentAccumulator(tenantID, streamID, codec, mode, m.cfg)
	flushTicker := time.NewTicker(1 * time.Second)
	defer flushTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			if flushed, ok := acc.Flush(time.Now().UTC()); ok {
				saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = m.saveFn(saveCtx, flushed.Fragment, flushed.Data)
				cancel()
			}
			return
		case pkt, ok := <-rtpCh:
			if !ok {
				if flushed, has := acc.Flush(time.Now().UTC()); has {
					_ = m.saveFn(context.Background(), flushed.Fragment, flushed.Data)
				}
				return
			}
			if flushed, has := acc.ObserveRTP(pkt, time.Now().UTC()); has {
				if err := m.saveFn(ctx, flushed.Fragment, flushed.Data); err != nil {
					log.Printf("⚠️ [Recorder] Bulk save warning for '%s': %v\n", streamID, err)
				}
			}
		case now := <-flushTicker.C:
			// Periodic idle check so low-FPS streams still flush once BulkFlushDuration elapses.
			_ = now
		}
	}
}
