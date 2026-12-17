package ingest

import (
	"encoding/binary"
	"math"
	"sync"
	"time"

	"hydrastream/internal/domain"
)

// RTPQualityTracker measures real-time RTP sequence loss and inter-arrival jitter per stream.
type RTPQualityTracker struct {
	mu             sync.Mutex
	initialized    bool
	lastSeq        uint16
	lastArrival    time.Time
	avgDeltaMs     float64
	jitterMs       float64
	fpsOscillation float64
	packetsRecv    uint64
	packetsLost    uint64
}

// ObservePacket inspects an RTP packet header (min 12 bytes) and updates loss and jitter metrics.
func (t *RTPQualityTracker) ObservePacket(rtpPacket []byte, now time.Time) {
	if len(rtpPacket) < 12 {
		return
	}
	seq := binary.BigEndian.Uint16(rtpPacket[2:4])

	t.mu.Lock()
	defer t.mu.Unlock()

	t.packetsRecv++
	if !t.initialized {
		t.initialized = true
		t.lastSeq = seq
		t.lastArrival = now
		return
	}

	// 16-bit sequence wrap-around safe gap calculation.
	diff := seq - t.lastSeq
	if diff > 1 && diff < 0x8000 {
		t.packetsLost += uint64(diff - 1)
	}
	if diff < 0x8000 {
		t.lastSeq = seq
	}

	deltaMs := now.Sub(t.lastArrival).Seconds() * 1000.0
	t.lastArrival = now
	if deltaMs > 0 && deltaMs < 5000.0 {
		if t.avgDeltaMs == 0 {
			t.avgDeltaMs = deltaMs
		} else {
			d := math.Abs(deltaMs - t.avgDeltaMs)
			t.jitterMs += (d - t.jitterMs) / 16.0
			t.avgDeltaMs += (deltaMs - t.avgDeltaMs) / 16.0
			if t.avgDeltaMs > 0 {
				t.fpsOscillation = (t.jitterMs / t.avgDeltaMs) * 100.0
			}
		}
	}
}

// Snapshot returns the current stream quality metrics.
func (t *RTPQualityTracker) Snapshot() domain.StreamQualityMetrics {
	t.mu.Lock()
	defer t.mu.Unlock()

	totalExpected := t.packetsRecv + t.packetsLost
	var lossPct float64
	if totalExpected > 0 {
		lossPct = math.Round((float64(t.packetsLost)/float64(totalExpected))*10000) / 100
	}
	var measuredFPS float64
	if t.avgDeltaMs > 0 {
		measuredFPS = math.Round((1000.0/t.avgDeltaMs)*10) / 10
	}

	return domain.StreamQualityMetrics{
		JitterMs:           math.Round(t.jitterMs*100) / 100,
		MeasuredFPS:        measuredFPS,
		FPSOscillation:     math.Round(t.fpsOscillation*100) / 100,
		RTPPacketsReceived: t.packetsRecv,
		RTPPacketsLost:     t.packetsLost,
		RTPLossPct:         lossPct,
	}
}
