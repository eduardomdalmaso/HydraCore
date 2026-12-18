package ingest

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"regexp"
	"strings"
)

var (
	annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}
	spropH264Re     = regexp.MustCompile(`(?i)sprop-parameter-sets=([A-Za-z0-9+/=,]+)`)
	spropVPSRe      = regexp.MustCompile(`(?i)sprop-vps=([A-Za-z0-9+/=]+)`)
	spropSPSRe      = regexp.MustCompile(`(?i)sprop-sps=([A-Za-z0-9+/=]+)`)
	spropPPSRe      = regexp.MustCompile(`(?i)sprop-pps=([A-Za-z0-9+/=]+)`)
)

// RTPAnnexBAssembler reassembles RFC 6184 (H.264) and RFC 7798 (H.265/HEVC) RTP packets
// into complete Annex-B access units with monotonic 90kHz RTP timestamps in microseconds.
type RTPAnnexBAssembler struct {
	isHEVC      bool
	auBuf       bytes.Buffer
	fuBuf       bytes.Buffer
	fuActive    bool
	isKey       bool
	lastSPS     []byte
	lastPPS     []byte
	lastVPS     []byte
	hasSeq      bool
	expectedSeq uint16
	hasCurTS    bool
	curFrameTS  uint32
	hasClock    bool
	lastClockTS uint32
	accum90k    uint64
}

// NewRTPAnnexBAssembler creates a stateful RTP -> Annex-B access-unit assembler for H.264 or H.265.
func NewRTPAnnexBAssembler(codec string) *RTPAnnexBAssembler {
	c := strings.ToLower(codec)
	return &RTPAnnexBAssembler{
		isHEVC: strings.Contains(c, "265") || strings.Contains(c, "hevc"),
	}
}

// SeedFromSDP pre-populates SPS/PPS/VPS from RTSP DESCRIBE SDP fmtp attributes so the very first IDR decodes cleanly.
func (a *RTPAnnexBAssembler) SeedFromSDP(sdp string) {
	if sdp == "" {
		return
	}
	if !a.isHEVC {
		if m := spropH264Re.FindStringSubmatch(sdp); len(m) > 1 {
			parts := strings.Split(m[1], ",")
			if len(parts) >= 1 {
				if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parts[0])); err == nil && len(raw) > 0 {
					a.lastSPS = raw
				}
			}
			if len(parts) >= 2 {
				if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parts[1])); err == nil && len(raw) > 0 {
					a.lastPPS = raw
				}
			}
		}
		return
	}
	if m := spropVPSRe.FindStringSubmatch(sdp); len(m) > 1 {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1])); err == nil && len(raw) > 0 {
			a.lastVPS = raw
		}
	}
	if m := spropSPSRe.FindStringSubmatch(sdp); len(m) > 1 {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1])); err == nil && len(raw) > 0 {
			a.lastSPS = raw
		}
	}
	if m := spropPPSRe.FindStringSubmatch(sdp); len(m) > 1 {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1])); err == nil && len(raw) > 0 {
			a.lastPPS = raw
		}
	}
}

// PushRTP ingests one raw RTP packet and returns (annexBAccessUnit, isKeyframe, frameComplete).
func (a *RTPAnnexBAssembler) PushRTP(rtp []byte) ([]byte, bool, bool) {
	au, isKey, _, ok := a.PushRTPWithTS(rtp)
	return au, isKey, ok
}

// PushRTPWithTS ingests one raw RTP packet and returns (annexB, isKeyframe, monotonicMediaTSUs, frameComplete).
func (a *RTPAnnexBAssembler) PushRTPWithTS(rtp []byte) ([]byte, bool, uint64, bool) {
	if len(rtp) < 12 {
		return nil, false, 0, false
	}
	seq := binary.BigEndian.Uint16(rtp[2:4])
	rtpTS := binary.BigEndian.Uint32(rtp[4:8])

	if a.hasSeq && seq != a.expectedSeq {
		// Abort any half-assembled FU slice so corrupted data is never fed into VideoDecoder
		a.fuBuf.Reset()
		a.fuActive = false
	}
	a.expectedSeq = seq + 1
	a.hasSeq = true

	// If a previous frame missed its marker packet due to network drop, discard the incomplete leftover AU
	if a.hasCurTS && rtpTS != a.curFrameTS && a.auBuf.Len() > 0 {
		a.auBuf.Reset()
		a.fuBuf.Reset()
		a.fuActive = false
		a.isKey = false
	}
	a.curFrameTS = rtpTS
	a.hasCurTS = true

	payload, ok := stripRTPHeader(rtp)
	if !ok || len(payload) == 0 {
		return nil, false, 0, false
	}
	marker := (rtp[1] & 0x80) != 0

	if a.isHEVC {
		a.pushHEVCPayload(payload)
	} else {
		a.pushH264Payload(payload)
	}

	if a.auBuf.Len() > 2*1024*1024 {
		a.auBuf.Reset()
		a.isKey = false
		return nil, false, 0, false
	}
	if !marker || a.auBuf.Len() == 0 {
		return nil, false, 0, false
	}

	mediaTSUs := a.advanceMediaClockUs(rtpTS)

	var final bytes.Buffer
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
	return out, key, mediaTSUs, true
}

func (a *RTPAnnexBAssembler) advanceMediaClockUs(rtpTS uint32) uint64 {
	if !a.hasClock {
		a.hasClock = true
		a.lastClockTS = rtpTS
		return 0
	}
	delta := int32(rtpTS - a.lastClockTS)
	if delta > 0 && delta < 900_000 { // Up to 10s monotonic jump @ 90kHz
		a.accum90k += uint64(delta)
		a.lastClockTS = rtpTS
	} else if delta < -900_000 || delta >= 900_000 {
		// Camera encoder clock reset: advance smoothly by ~33.3ms (3000 ticks @ 90kHz)
		a.accum90k += 3000
		a.lastClockTS = rtpTS
	}
	return (a.accum90k * 1_000_000) / 90_000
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
		fuInd, fuHdr := payload[0], payload[1]
		startBit, endBit := (fuHdr&0x80) != 0, (fuHdr&0x40) != 0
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
	case 7:
		a.lastSPS = append(a.lastSPS[:0], nalu...)
		return
	case 8:
		a.lastPPS = append(a.lastPPS[:0], nalu...)
		return
	case 5:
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
	case 48: // AP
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
	case 49: // FU
		if len(payload) < 3 {
			return
		}
		fuHdr := payload[2]
		startBit, endBit := (fuHdr&0x80) != 0, (fuHdr&0x40) != 0
		origType := fuHdr & 0x3F
		if startBit {
			a.fuBuf.Reset()
			a.fuBuf.WriteByte((payload[0] & 0x81) | (origType << 1))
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
	case 32:
		a.lastVPS = append(a.lastVPS[:0], nalu...)
		return
	case 33:
		a.lastSPS = append(a.lastSPS[:0], nalu...)
		return
	case 34:
		a.lastPPS = append(a.lastPPS[:0], nalu...)
		return
	case 19, 20, 21:
		a.isKey = true
	}
	a.auBuf.Write(annexBStartCode)
	a.auBuf.Write(nalu)
}

func stripRTPHeader(rtp []byte) ([]byte, bool) {
	cc := int(rtp[0] & 0x0F)
	hasExt, hasPad := (rtp[0]&0x10) != 0, (rtp[0]&0x20) != 0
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
