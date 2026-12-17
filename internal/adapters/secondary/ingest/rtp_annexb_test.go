package ingest

import (
	"bytes"
	"testing"
)

func wrapRTP(marker bool, payload []byte) []byte {
	hdr := make([]byte, 12+len(payload))
	hdr[0] = 0x80
	hdr[1] = 96
	if marker {
		hdr[1] |= 0x80
	}
	copy(hdr[12:], payload)
	return hdr
}

func TestRTPAnnexBAssemblerH264FUAAndParameterSets(t *testing.T) {
	asm := NewRTPAnnexBAssembler("h264")

	// 1. Send SPS (type 7) & PPS (type 8)
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC}
	pps := []byte{0x68, 0xEE, 0x3C, 0x80}
	asm.PushRTP(wrapRTP(false, sps))
	asm.PushRTP(wrapRTP(false, pps))

	// 2. Send fragmented IDR (NAL type 5) over 2 FU-A RTP packets (type 28 = 0x7C)
	fuStart := []byte{0x7C, 0x80 | 5, 0xAA, 0xBB}       // Start=1, End=0, Type=5
	fuEnd := []byte{0x7C, 0x40 | 5, 0xCC, 0xDD, 0xEE}   // Start=0, End=1, Type=5 + Marker=true
	if _, _, complete := asm.PushRTP(wrapRTP(false, fuStart)); complete {
		t.Fatal("expected incomplete access unit before marker bit")
	}
	au, isKey, complete := asm.PushRTP(wrapRTP(true, fuEnd))
	if !complete || !isKey {
		t.Fatalf("expected complete keyframe access unit, got complete=%v isKey=%v", complete, isKey)
	}

	// Must contain Annex-B SPS + Annex-B PPS + Annex-B reconstructed IDR (0x65 AA BB CC DD EE)
	wantIDR := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0xAA, 0xBB, 0xCC, 0xDD, 0xEE}
	if !bytes.Contains(au, append([]byte{0, 0, 0, 1}, sps...)) || !bytes.Contains(au, wantIDR) {
		t.Fatalf("assembled Annex-B missing SPS or reconstructed IDR: %x", au)
	}
}

func TestRTPAnnexBAssemblerHEVCFUKeyframe(t *testing.T) {
	asm := NewRTPAnnexBAssembler("H.265 (HEVC)")

	vps := []byte{32 << 1, 0x01, 0x11, 0x22}
	asm.PushRTP(wrapRTP(false, vps))

	// HEVC FU (type 49 => 98 = 0x62) carrying IDR_W_RADL (type 19)
	fu1 := []byte{49 << 1, 0x01, 0x80 | 19, 0xDE, 0xAD}
	fu2 := []byte{49 << 1, 0x01, 0x40 | 19, 0xBE, 0xEF}
	_, _, _ = asm.PushRTP(wrapRTP(false, fu1))
	au, isKey, complete := asm.PushRTP(wrapRTP(true, fu2))
	if !complete || !isKey {
		t.Fatalf("expected complete HEVC keyframe AU, got complete=%v isKey=%v", complete, isKey)
	}
	wantHEVCIDR := []byte{0x00, 0x00, 0x00, 0x01, 19 << 1, 0x01, 0xDE, 0xAD, 0xBE, 0xEF}
	if !bytes.Contains(au, wantHEVCIDR) {
		t.Fatalf("reconstructed HEVC Annex-B mismatch: %x", au)
	}
}
