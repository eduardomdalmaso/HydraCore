package ingest

import (
	"encoding/binary"
	"testing"
	"time"
)

func makeRTPPacket(seq uint16) []byte {
	pkt := make([]byte, 12)
	pkt[0] = 0x80 // RTP v2
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	return pkt
}

func TestRTPQualityTrackerLossAndWrapAround(t *testing.T) {
	tr := &RTPQualityTracker{}
	base := time.Now()

	// Continuous sequence across 16-bit wrap-around: 65534, 65535, 0, 1
	seqs := []uint16{65534, 65535, 0, 1}
	for i, s := range seqs {
		tr.ObservePacket(makeRTPPacket(s), base.Add(time.Duration(i*33)*time.Millisecond))
	}

	snap := tr.Snapshot()
	if snap.RTPPacketsLost != 0 {
		t.Fatalf("expected 0 lost packets across wrap-around, got %d", snap.RTPPacketsLost)
	}

	// Simulate gap: jump from 1 to 5 (packets 2, 3, 4 lost = 3 packets)
	tr.ObservePacket(makeRTPPacket(5), base.Add(200*time.Millisecond))
	snap = tr.Snapshot()
	if snap.RTPPacketsLost != 3 {
		t.Fatalf("expected 3 lost packets, got %d", snap.RTPPacketsLost)
	}
	if snap.RTPLossPct <= 0 {
		t.Fatalf("expected positive loss percentage, got %.2f", snap.RTPLossPct)
	}
}

func TestRTPQualityTrackerJitter(t *testing.T) {
	tr := &RTPQualityTracker{}
	base := time.Now()

	// Irregular intervals to produce measurable jitter
	offsets := []time.Duration{0, 33, 40, 100, 110, 180}
	for i, ms := range offsets {
		tr.ObservePacket(makeRTPPacket(uint16(i+1)), base.Add(ms*time.Millisecond))
	}

	snap := tr.Snapshot()
	if snap.JitterMs <= 0 {
		t.Fatalf("expected positive jitter_ms under irregular intervals, got %.2f", snap.JitterMs)
	}
	if snap.MeasuredFPS <= 0 {
		t.Fatalf("expected positive measured_fps, got %.2f", snap.MeasuredFPS)
	}
}
