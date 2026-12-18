package ingest

import (
	"sync"

	"hydrastream/internal/domain"
)

type annexBHub struct {
	mu       sync.RWMutex
	subs     map[string]map[chan domain.AnnexBFrame]struct{}
	gopCache map[string][]domain.AnnexBFrame
}

func newAnnexBHub() *annexBHub {
	return &annexBHub{
		subs:     make(map[string]map[chan domain.AnnexBFrame]struct{}),
		gopCache: make(map[string][]domain.AnnexBFrame),
	}
}

// SubscribeAnnexB subscribes to complete Annex-B access units and immediately replays
// the latest cached IDR GOP so WebCodecs starts instantly without waiting for the next keyframe.
func (r *RTSPIngestor) SubscribeAnnexB(streamID string) (<-chan domain.AnnexBFrame, func()) {
	if r.auHub == nil {
		ch := make(chan domain.AnnexBFrame)
		close(ch)
		return ch, func() {}
	}
	ch := make(chan domain.AnnexBFrame, 96)
	r.auHub.mu.Lock()
	if r.auHub.subs[streamID] == nil {
		r.auHub.subs[streamID] = make(map[chan domain.AnnexBFrame]struct{})
	}
	for _, cached := range r.auHub.gopCache[streamID] {
		select {
		case ch <- cached:
		default:
		}
	}
	r.auHub.subs[streamID][ch] = struct{}{}
	r.auHub.mu.Unlock()

	cancel := func() {
		r.auHub.mu.Lock()
		if set := r.auHub.subs[streamID]; set != nil {
			if _, ok := set[ch]; ok {
				delete(set, ch)
				close(ch)
			}
			if len(set) == 0 {
				delete(r.auHub.subs, streamID)
			}
		}
		r.auHub.mu.Unlock()
	}
	return ch, cancel
}

func (h *annexBHub) publish(streamID string, frame domain.AnnexBFrame) {
	if h == nil || len(frame.Data) == 0 {
		return
	}
	h.mu.Lock()
	if frame.IsKeyframe {
		h.gopCache[streamID] = []domain.AnnexBFrame{frame}
	} else if gop := h.gopCache[streamID]; len(gop) > 0 && len(gop) < 60 {
		h.gopCache[streamID] = append(gop, frame)
	}
	for ch := range h.subs[streamID] {
		select {
		case ch <- frame:
		default:
			// If a slow tab falls > 96 frames behind, flush stale frames when a fresh IDR arrives
			if frame.IsKeyframe {
				for len(ch) > 0 {
					<-ch
				}
				ch <- frame
			}
		}
	}
	h.mu.Unlock()
}

func (h *annexBHub) clear(streamID string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	delete(h.gopCache, streamID)
	h.mu.Unlock()
}
