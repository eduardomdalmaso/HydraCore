package domain

import "testing"

func TestTimebaseAndMediaFrameContracts(t *testing.T) {
	rtpTB := Timebase{Num: 1, Den: 90000}
	if got := rtpTB.ToMicroseconds(90000); got != 1_000_000 {
		t.Fatalf("expected 1_000_000 us for 90000 ticks @ 90kHz, got %d", got)
	}
	rtmpTB := Timebase{Num: 1, Den: 1000}
	if got := rtmpTB.ToMicroseconds(500); got != 500_000 {
		t.Fatalf("expected 500_000 us for 500 ms @ 1kHz, got %d", got)
	}
	if got := (Timebase{Num: 1, Den: 0}).ToMicroseconds(100); got != 0 {
		t.Fatalf("expected 0 for zero denominator, got %d", got)
	}

	pkt := CompressedPacket{
		SourceID:      "cam01",
		TrackKind:     TrackKindVideo,
		Codec:         "h264",
		PayloadFormat: PayloadFormatAnnexB,
		PTS:           96000,
		DTS:           90000,
		Duration:      3000,
		Timebase:      rtpTB,
		StreamEpoch:   2,
		IsKeyframe:    true,
	}
	if pkt.PTS <= pkt.DTS || pkt.StreamEpoch != 2 || pkt.PayloadFormat != PayloadFormatAnnexB {
		t.Fatalf("unexpected CompressedPacket state: %+v", pkt)
	}

	frame := DecodedFrame{
		SourceID:       "cam01",
		PTS:            96000,
		DTS:            90000,
		Timebase:       rtpTB,
		Width:          1920,
		Height:         1080,
		PixelFormat:    "nv12",
		Stride:         1920,
		SHMKey:         "hydra_cam01_nv12",
		SequenceNumber: 42,
		StreamEpoch:    2,
	}
	if frame.Stride != 1920 || frame.SequenceNumber != 42 {
		t.Fatalf("unexpected DecodedFrame state: %+v", frame)
	}
}
