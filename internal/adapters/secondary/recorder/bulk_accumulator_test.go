package recorder

import (
	"encoding/binary"
	"testing"
	"time"

	"hydrastream/internal/domain"
)

func makeH264RTP(seq uint16, isIDR bool, payloadSize int) []byte {
	pkt := make([]byte, 12+payloadSize)
	pkt[0] = 0x80 // RTP v2
	pkt[1] = 96   // PT 96
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	if isIDR {
		pkt[12] = 0x65 // NAL type 5 (IDR)
	} else {
		pkt[12] = 0x41 // NAL type 1 (P-frame)
	}
	return pkt
}

func makeH265FURTP(seq uint16, startIDR bool) []byte {
	pkt := make([]byte, 24)
	pkt[0] = 0x80
	binary.BigEndian.PutUint16(pkt[2:4], seq)
	// HEVC NAL type 49 (FU) => (49 << 1) = 98 (0x62)
	pkt[12] = 49 << 1
	pkt[13] = 0x01
	if startIDR {
		pkt[14] = 0x80 | 19 // Start bit + IDR_W_RADL (19)
	} else {
		pkt[14] = 1 // Continuation non-IDR
	}
	return pkt
}

func TestIDRDetectorH264AndH265(t *testing.T) {
	if !IsRTPKeyframe(makeH264RTP(1, true, 64), "h264") {
		t.Fatal("expected H.264 IDR packet to be detected as keyframe")
	}
	if IsRTPKeyframe(makeH264RTP(2, false, 64), "h264") {
		t.Fatal("expected H.264 P-frame packet not to be keyframe")
	}
	if !IsRTPKeyframe(makeH265FURTP(3, true), "H.265 (HEVC)") {
		t.Fatal("expected H.265 FU start IDR_W_RADL to be detected as keyframe")
	}
	if IsRTPKeyframe(makeH265FURTP(4, false), "hevc") {
		t.Fatal("expected H.265 FU continuation not to be keyframe")
	}
}

func TestBulkAccumulatorCoalesces1To5sMicroFragmentsIntoSingleFlush(t *testing.T) {
	cfg := domain.BulkSegmentConfig{
		MinMicroDuration:  1 * time.Second,
		MaxMicroDuration:  5 * time.Second,
		BulkFlushDuration: 10 * time.Second,
		BulkMaxBytes:      4 * 1024 * 1024,
		PreBufferDuration: 5 * time.Second,
	}
	acc := NewBulkSegmentAccumulator("tenant-1", "cam_01", "h264", "continuous", cfg)

	base := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	var flushes []*FlushedBulkSegment

	// Simulate 11 seconds at 10 packets/sec, with IDR every 2 seconds (t=0s, 2s, 4s, 6s, 8s, 10s).
	var seq uint16
	for ms := 0; ms <= 10500; ms += 100 {
		seq++
		isIDR := (ms%2000 == 0)
		ts := base.Add(time.Duration(ms) * time.Millisecond)
		if flushed, ok := acc.ObserveRTP(makeH264RTP(seq, isIDR, 200), ts); ok {
			flushes = append(flushes, flushed)
		}
	}

	if len(flushes) != 1 {
		t.Fatalf("expected exactly 1 coalesced bulk flush over 10.5s, got %d", len(flushes))
	}

	bulk := flushes[0]
	if len(bulk.Fragment.SubFragments) != 5 {
		t.Fatalf("expected 5 IDR-aligned 2s micro-fragments inside bulk segment, got %d", len(bulk.Fragment.SubFragments))
	}

	var sumBytes int64
	for i, sp := range bulk.Fragment.SubFragments {
		if !sp.StartsWithIDR {
			t.Fatalf("sub-fragment %d expected StartsWithIDR=true", i)
		}
		if sp.OffsetBytes != sumBytes {
			t.Fatalf("sub-fragment %d offset mismatch: got %d, want %d", i, sp.OffsetBytes, sumBytes)
		}
		sumBytes += sp.SizeBytes
	}
	if sumBytes != int64(len(bulk.Data)) {
		t.Fatalf("coalesced payload size (%d) != sum of sub-fragments (%d)", len(bulk.Data), sumBytes)
	}

	// Verify 5s RAM pre-buffer works with zero disk I/O.
	preBytes, preSpans := acc.PreBufferBytes()
	if len(preBytes) == 0 || len(preSpans) == 0 {
		t.Fatal("expected non-empty 5s RAM pre-buffer")
	}
}
