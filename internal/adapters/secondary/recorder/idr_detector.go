package recorder

import (
	"encoding/binary"
	"strings"
)

// ExtractRTPPayload strips the fixed and variable RTP header (RFC 3550) and returns the video payload.
func ExtractRTPPayload(rtp []byte) ([]byte, bool) {
	if len(rtp) < 12 {
		return nil, false
	}
	cc := int(rtp[0] & 0x0F)
	hasExt := (rtp[0] & 0x10) != 0
	hasPad := (rtp[0] & 0x20) != 0

	offset := 12 + cc*4
	if len(rtp) < offset {
		return nil, false
	}
	if hasExt {
		if len(rtp) < offset+4 {
			return nil, false
		}
		extWords := int(binary.BigEndian.Uint16(rtp[offset+2 : offset+4]))
		offset += 4 + extWords*4
		if len(rtp) < offset {
			return nil, false
		}
	}

	end := len(rtp)
	if hasPad && end > offset {
		padLen := int(rtp[end-1])
		if padLen > 0 && end-padLen >= offset {
			end -= padLen
		}
	}
	if offset >= end {
		return nil, false
	}
	return rtp[offset:end], true
}

// IsRTPKeyframe inspects an RTP packet (H.264 RFC 6184 or H.265 RFC 7798) and returns true if it starts an IDR/RAP keyframe.
func IsRTPKeyframe(rtp []byte, codec string) bool {
	payload, ok := ExtractRTPPayload(rtp)
	if !ok || len(payload) == 0 {
		return false
	}
	c := strings.ToLower(codec)
	if strings.Contains(c, "265") || strings.Contains(c, "hevc") {
		return isH265PayloadKeyframe(payload)
	}
	return isH264PayloadKeyframe(payload)
}

func isH264PayloadKeyframe(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	nalType := payload[0] & 0x1F
	switch nalType {
	case 5, 7: // IDR slice or SPS
		return true
	case 24: // STAP-A
		pos := 1
		for pos+2 <= len(payload) {
			sz := int(binary.BigEndian.Uint16(payload[pos : pos+2]))
			pos += 2
			if sz <= 0 || pos+sz > len(payload) {
				break
			}
			innerType := payload[pos] & 0x1F
			if innerType == 5 || innerType == 7 {
				return true
			}
			pos += sz
		}
	case 28, 29: // FU-A / FU-B
		if len(payload) >= 2 {
			startBit := (payload[1] & 0x80) != 0
			innerType := payload[1] & 0x1F
			return startBit && (innerType == 5 || innerType == 7)
		}
	}
	return false
}

func isH265PayloadKeyframe(payload []byte) bool {
	if len(payload) < 2 {
		return false
	}
	nalType := (payload[0] >> 1) & 0x3F
	if isHEVCRAPType(nalType) {
		return true
	}
	switch nalType {
	case 48: // Aggregation Packet (AP)
		pos := 2
		for pos+2 <= len(payload) {
			sz := int(binary.BigEndian.Uint16(payload[pos : pos+2]))
			pos += 2
			if sz < 2 || pos+sz > len(payload) {
				break
			}
			innerType := (payload[pos] >> 1) & 0x3F
			if isHEVCRAPType(innerType) {
				return true
			}
			pos += sz
		}
	case 49: // Fragmentation Unit (FU)
		if len(payload) >= 3 {
			startBit := (payload[2] & 0x80) != 0
			innerType := payload[2] & 0x3F
			return startBit && isHEVCRAPType(innerType)
		}
	}
	return false
}

func isHEVCRAPType(nalType byte) bool {
	// 19 = IDR_W_RADL, 20 = IDR_N_LP, 21 = CRA_NUT, 32 = VPS
	return nalType == 19 || nalType == 20 || nalType == 21 || nalType == 32
}
