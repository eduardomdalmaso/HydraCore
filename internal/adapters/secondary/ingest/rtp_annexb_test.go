package ingest

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"testing"
)

var testRTPSeq uint16

func wrapRTPSeqTS(seq uint16, rtpTS uint32, marker bool, payload []byte) []byte {
	hdr := make([]byte, 12+len(payload))
	hdr[0] = 0x80
	hdr[1] = 96
	if marker {
		hdr[1] |= 0x80
	}
	binary.BigEndian.PutUint16(hdr[2:4], seq)
	binary.BigEndian.PutUint32(hdr[4:8], rtpTS)
	copy(hdr[12:], payload)
	return hdr
}

func wrapRTP(marker bool, payload []byte) []byte {
	testRTPSeq++
	return wrapRTPSeqTS(testRTPSeq, 90000, marker, payload)
}

func TestRTPAnnexBAssemblerH264FUAAndParameterSets(t *testing.T) {
	asm := NewRTPAnnexBAssembler("h264")

	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC}
	pps := []byte{0x68, 0xEE, 0x3C, 0x80}
	asm.PushRTP(wrapRTP(false, sps))
	asm.PushRTP(wrapRTP(false, pps))

	fuStart := []byte{0x7C, 0x80 | 5, 0xAA, 0xBB}
	fuEnd := []byte{0x7C, 0x40 | 5, 0xCC, 0xDD, 0xEE}
	if _, _, complete := asm.PushRTP(wrapRTP(false, fuStart)); complete {
		t.Fatal("expected incomplete access unit before marker bit")
	}
	au, isKey, complete := asm.PushRTP(wrapRTP(true, fuEnd))
	if !complete || !isKey {
		t.Fatalf("expected complete keyframe access unit, got complete=%v isKey=%v", complete, isKey)
	}

	wantIDR := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0xAA, 0xBB, 0xCC, 0xDD, 0xEE}
	if !bytes.Contains(au, append([]byte{0, 0, 0, 1}, sps...)) || !bytes.Contains(au, wantIDR) {
		t.Fatalf("assembled Annex-B missing SPS or reconstructed IDR: %x", au)
	}
}

func TestRTPAnnexBAssemblerHEVCFUKeyframe(t *testing.T) {
	asm := NewRTPAnnexBAssembler("H.265 (HEVC)")

	vps := []byte{32 << 1, 0x01, 0x11, 0x22}
	asm.PushRTP(wrapRTP(false, vps))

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

func TestRTPAnnexB90kHzClockSDPSeedAndCorruptFUDrop(t *testing.T) {
	asm := NewRTPAnnexBAssembler("h264")
	sps := []byte{0x67, 0x42, 0xE0, 0x1F}
	pps := []byte{0x68, 0xCE, 0x3C, 0x80}
	sdp := "a=fmtp:96 packetization-mode=1;sprop-parameter-sets=" +
		base64.StdEncoding.EncodeToString(sps) + "," +
		base64.StdEncoding.EncodeToString(pps)
	asm.SeedFromSDP(sdp)

	// Frame 1 (IDR @ RTP TS 180000 -> mediaTS = 0us)
	au1, key1, ts1, ok1 := asm.PushRTPWithTS(wrapRTPSeqTS(10, 180000, true, []byte{0x65, 0x11, 0x22}))
	if !ok1 || !key1 || ts1 != 0 || !bytes.Contains(au1, sps) {
		t.Fatalf("frame 1 mismatch: ok=%v key=%v ts=%d", ok1, key1, ts1)
	}

	// Simulate dropped middle FU-A packet on Frame 2 (seq 11 start, seq 13 end -> seq 12 missing!)
	_, _, _, _ = asm.PushRTPWithTS(wrapRTPSeqTS(11, 183000, false, []byte{0x7C, 0x80 | 1, 0xAA}))
	_, _, _, okDrop := asm.PushRTPWithTS(wrapRTPSeqTS(13, 183000, true, []byte{0x7C, 0x40 | 1, 0xBB}))
	if okDrop {
		t.Fatal("expected corrupted FU-A with missing sequence 12 to be discarded")
	}

	// Frame 3 (valid P-frame @ RTP TS 186000 -> +6000 ticks @ 90kHz = 66666us)
	_, _, ts3, ok3 := asm.PushRTPWithTS(wrapRTPSeqTS(14, 186000, true, []byte{0x41, 0x99}))
	if !ok3 || ts3 != 66666 {
		t.Fatalf("expected 66666us media clock at +6000 90kHz ticks, got ok=%v ts=%d", ok3, ts3)
	}
}
