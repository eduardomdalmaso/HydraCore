package ingest

import (
	"bytes"
	"encoding/binary"
	"strings"
)

var annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}

// RTPAnnexBAssembler reassembles RFC 6184 (H.264) and RFC 7798 (H.265/HEVC) RTP packets
// into complete Annex-B access units ready for W3C WebCodecs VideoDecoder over WSP.
type RTPAnnexBAssembler struct {
	isHEVC   bool
	auBuf    bytes.Buffer
	fuBuf    bytes.Buffer
	fuActive bool
	isKey    bool
	lastSPS  []byte
	lastPPS  []byte
	lastVPS  []byte
}

// NewRTPAnnexBAssembler creates a stateful RTP -> Annex-B access-unit assembler for H.264 or H.265.
func NewRTPAnnexBAssembler(codec string) *RTPAnnexBAssembler {
	c := strings.ToLower(codec)
	return &RTPAnnexBAssembler{
		isHEVC: strings.Contains(c, "265") || strings.Contains(c, "hevc"),
	}
}

// PushRTP ingests one raw RTP packet and returns (annexBAccessUnit, isKeyframe, frameComplete).
func (a *RTPAnnexBAssembler) PushRTP(rtp []byte) ([]byte, bool, bool) {
	if len(rtp) < 12 {
		return nil, false, false
	}
	payload, ok := stripRTPHeader(rtp)
	if !ok || len(payload) == 0 {
		return nil, false, false
	}
	marker := (rtp[1] & 0x80) != 0

	if a.isHEVC {
		a.pushHEVCPayload(payload)
	} else {
		a.pushH264Payload(payload)
	}

	// Guard against unbounded memory if a camera omits RTP marker bits.
	if a.auBuf.Len() > 1024*1024 {
		a.auBuf.Reset()
		a.isKey = false
		return nil, false, false
	}

	if !marker || a.auBuf.Len() == 0 {
		return nil, false, false
	}

	var final bytes.Buffer
	// Prepend cached parameter sets on IDR keyframes so WebCodecs VideoDecoder can configure mid-stream!
	if a.isKey {
		if a.isHEVC && len(a.lastVPS) > 0 {
			final.Write(annexBStartCode)
			final.Write(a.lastVPS)
		}
		if len(a.lastSPS) > 0 {
			final.Write(annexBStartCode)
			final.Write(a.lastSPS)
		}
		if len(a.lastPPS) > 0 {
			final.Write(annexBStartCode)
			final.Write(a.lastPPS)
		}
	}
	final.Write(a.auBuf.Bytes())

	out := make([]byte, final.Len())
	copy(out, final.Bytes())
	key := a.isKey

	a.auBuf.Reset()
	a.isKey = false
	return out, key, true
}

func (a *RTPAnnexBAssembler) pushH264Payload(payload []byte) {
	nalType := payload[0] & 0x1F
	switch {
	case nalType >= 1 && nalType <= 23:
		a.appendH264NALU(payload)

	case nalType == 24: // STAP-A
		pos := 1
		for pos+2 <= len(payload) {
			sz := int(binary.BigEndian.Uint16(payload[pos : pos+2]))
			pos += 2
			if sz <= 0 || pos+sz > len(payload) {
				break
			}
			a.appendH264NALU(payload[pos : pos+sz])
			pos += sz
		}

	case nalType == 28 || nalType == 29: // FU-A / FU-B
		if len(payload) < 2 {
			return
		}
		fuInd := payload[0]
		fuHdr := payload[1]
		startBit := (fuHdr & 0x80) != 0
		endBit := (fuHdr & 0x40) != 0
		origType := fuHdr & 0x1F
		hdrLen := 2
		if nalType == 29 {
			hdrLen = 4
		}
		if len(payload) <= hdrLen {
			return
		}
		if startBit {
			a.fuBuf.Reset()
			a.fuBuf.WriteByte((fuInd & 0xE0) | origType)
			a.fuBuf.Write(payload[hdrLen:])
			a.fuActive = true
		} else if a.fuActive {
			a.fuBuf.Write(payload[hdrLen:])
			if endBit {
				cp := make([]byte, a.fuBuf.Len())
				copy(cp, a.fuBuf.Bytes())
				a.appendH264NALU(cp)
				a.fuBuf.Reset()
				a.fuActive = false
			}
		}
	}
}

func (a *RTPAnnexBAssembler) appendH264NALU(nalu []byte) {
	if len(nalu) == 0 {
		return
	}
	switch nalu[0] & 0x1F {
	case 7: // SPS
		a.lastSPS = append(a.lastSPS[:0], nalu...)
		return
	case 8: // PPS
		a.lastPPS = append(a.lastPPS[:0], nalu...)
		return
	case 5: // IDR Slice
		a.isKey = true
	}
	a.auBuf.Write(annexBStartCode)
	a.auBuf.Write(nalu)
}

func (a *RTPAnnexBAssembler) pushHEVCPayload(payload []byte) {
	if len(payload) < 2 {
		return
	}
	nalType := (payload[0] >> 1) & 0x3F
	switch nalType {
	case 48: // Aggregation Packet (AP)
		pos := 2
		for pos+2 <= len(payload) {
			sz := int(binary.BigEndian.Uint16(payload[pos : pos+2]))
			pos += 2
			if sz < 2 || pos+sz > len(payload) {
				break
			}
			a.appendHEVCNALU(payload[pos : pos+sz])
			pos += sz
		}
	case 49: // Fragmentation Unit (FU)
		if len(payload) < 3 {
			return
		}
		fuHdr := payload[2]
		startBit := (fuHdr & 0x80) != 0
		endBit := (fuHdr & 0x40) != 0
		origType := fuHdr & 0x3F
		if startBit {
			a.fuBuf.Reset()
			h0 := (payload[0] & 0x81) | (origType << 1)
			a.fuBuf.WriteByte(h0)
			a.fuBuf.WriteByte(payload[1])
			a.fuBuf.Write(payload[3:])
			a.fuActive = true
		} else if a.fuActive {
			a.fuBuf.Write(payload[3:])
			if endBit {
				cp := make([]byte, a.fuBuf.Len())
				copy(cp, a.fuBuf.Bytes())
				a.appendHEVCNALU(cp)
				a.fuBuf.Reset()
				a.fuActive = false
			}
		}
	default:
		a.appendHEVCNALU(payload)
	}
}

func (a *RTPAnnexBAssembler) appendHEVCNALU(nalu []byte) {
	if len(nalu) < 2 {
		return
	}
	switch (nalu[0] >> 1) & 0x3F {
	case 32: // VPS
		a.lastVPS = append(a.lastVPS[:0], nalu...)
		return
	case 33: // SPS
		a.lastSPS = append(a.lastSPS[:0], nalu...)
		return
	case 34: // PPS
		a.lastPPS = append(a.lastPPS[:0], nalu...)
		return
	case 19, 20, 21: // IDR_W_RADL, IDR_N_LP, CRA_NUT
		a.isKey = true
	}
	a.auBuf.Write(annexBStartCode)
	a.auBuf.Write(nalu)
}

func stripRTPHeader(rtp []byte) ([]byte, bool) {
	cc := int(rtp[0] & 0x0F)
	hasExt := (rtp[0] & 0x10) != 0
	hasPad := (rtp[0] & 0x20) != 0
	off := 12 + cc*4
	if len(rtp) < off {
		return nil, false
	}
	if hasExt {
		if len(rtp) < off+4 {
			return nil, false
		}
		off += 4 + int(binary.BigEndian.Uint16(rtp[off+2:off+4]))*4
		if len(rtp) < off {
			return nil, false
		}
	}
	end := len(rtp)
	if hasPad && end > off {
		pad := int(rtp[end-1])
		if pad > 0 && end-pad >= off {
			end -= pad
		}
	}
	if off >= end {
		return nil, false
	}
	return rtp[off:end], true
}
