package http

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"hydrastream/internal/adapters/secondary/ingest"
	"hydrastream/internal/domain"
)

const (
	wsGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wspFrameKey     = 0x01
	wspFrameDelta   = 0x02
	wspHeaderBytes  = 9
	wsOpcodeText    = 0x81
	wsOpcodeBinary  = 0x82
	wsOpcodeClose   = 0x88
	wsOpcodePing    = 0x89
	wsOpcodePong    = 0x8A
)

var wspClientSeq atomic.Uint64

// handleWSP upgrades HTTP to RFC 6455 WebSocket and streams raw passthrough H.264/H.265 Annex-B
// frames wrapped in the 9-byte WSP binary envelope for client-side W3C WebCodecs VideoDecoder.
func (h *Handler) handleWSP(w http.ResponseWriter, r *http.Request, st *domain.Stream) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, `{"error":"websocket upgrade required"}`, http.StatusUpgradeRequired)
		return
	}
	wsKey := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if wsKey == "" {
		http.Error(w, `{"error":"missing Sec-WebSocket-Key"}`, http.StatusBadRequest)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, `{"error":"hijacking unsupported"}`, http.StatusInternalServerError)
		return
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
	}

	sum := sha1.Sum([]byte(wsKey + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	handshake := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(handshake); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	profile := strings.ToLower(r.URL.Query().Get("profile"))
	targetID := st.StreamID
	if profile == "sub" {
		if subSt, err := h.useCase.GetStream(r.Context(), st.StreamID+"_sub"); err == nil && subSt != nil {
			targetID = subSt.StreamID
		}
	}

	clientID := fmt.Sprintf("wsp_%d", wspClientSeq.Add(1))
	_, _ = h.useCase.AcquireStream(r.Context(), targetID, clientID)
	defer func() {
		_, _ = h.useCase.ReleaseStream(r.Context(), targetID, clientID)
	}()

	// 1. Emit initial JSON stream metadata so client WebCodecs checks H.264/H.265 hardware support immediately.
	meta, _ := json.Marshal(map[string]interface{}{
		"type":       "stream_info",
		"stream_id":  targetID,
		"profile":    profile,
		"codec":      st.Codec,
		"resolution": st.Resolution,
		"fps":        st.IngestFPS,
	})
	if err := writeWSFrame(conn, wsOpcodeText, meta); err != nil {
		return
	}

	done := make(chan struct{})
	go readWSControlLoop(conn, done)

	auCh, unsubAU := h.useCase.SubscribeStreamAnnexB(targetID)
	defer unsubAU()
	rtpCh, unsubRTP := h.useCase.SubscribeStreamRTP(targetID)
	defer func() {
		if unsubRTP != nil {
			unsubRTP()
		}
	}()

	assembler := ingest.NewRTPAnnexBAssembler(st.Codec)
	sentCodecSync := false
	pingTicker := time.NewTicker(15 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-done:
			return
		case <-pingTicker.C:
			if err := writeWSFrame(conn, wsOpcodePing, nil); err != nil {
				return
			}
		case frame, ok := <-auCh:
			if !ok {
				auCh = nil
				continue
			}
			// Live RTSP streams push complete Annex-B frames via auCh; detach raw RTP fallback immediately.
			if unsubRTP != nil {
				unsubRTP()
				unsubRTP = nil
				rtpCh = nil
			}
			if !sentCodecSync && frame.Codec != "" && !strings.EqualFold(frame.Codec, st.Codec) {
				sentCodecSync = true
				syncMeta, _ := json.Marshal(map[string]interface{}{"type": "stream_info", "stream_id": targetID, "codec": frame.Codec})
				_ = writeWSFrame(conn, wsOpcodeText, syncMeta)
			}
			wspFrame := packWSPBinary(frame.IsKeyframe, frame.TimestampUs, frame.Data)
			if err := writeWSFrame(conn, wsOpcodeBinary, wspFrame); err != nil {
				return
			}
		case pkt, ok := <-rtpCh:
			if !ok {
				return
			}
			au, isKey, mediaTSUs, complete := assembler.PushRTPWithTS(pkt)
			if !complete || len(au) == 0 {
				continue
			}
			wspFrame := packWSPBinary(isKey, mediaTSUs, au)
			if err := writeWSFrame(conn, wsOpcodeBinary, wspFrame); err != nil {
				return
			}
		}
	}
}

func packWSPBinary(isKeyframe bool, timestampUs uint64, annexB []byte) []byte {
	out := make([]byte, wspHeaderBytes+len(annexB))
	if isKeyframe {
		out[0] = wspFrameKey
	} else {
		out[0] = wspFrameDelta
	}
	binary.BigEndian.PutUint64(out[1:9], timestampUs)
	copy(out[9:], annexB)
	return out
}

func writeWSFrame(conn net.Conn, firstByte byte, payload []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	n := len(payload)
	var hdr [10]byte
	hdr[0] = firstByte
	hdrLen := 2

	switch {
	case n < 126:
		hdr[1] = byte(n)
	case n <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hdrLen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hdrLen = 10
	}

	buf := make([]byte, hdrLen+n)
	copy(buf, hdr[:hdrLen])
	if n > 0 {
		copy(buf[hdrLen:], payload)
	}
	_, err := conn.Write(buf)
	return err
}

func readWSControlLoop(conn net.Conn, done chan struct{}) {
	defer close(done)
	var hdr [2]byte
	buf := make([]byte, 1024)
	for {
		if _, err := conn.Read(hdr[:]); err != nil {
			return
		}
		opcode := hdr[0] & 0x0F
		if opcode == (wsOpcodeClose & 0x0F) {
			return
		}
		masked := (hdr[1] & 0x80) != 0
		plen := int(hdr[1] & 0x7F)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := conn.Read(ext[:]); err != nil {
				return
			}
			plen = int(binary.BigEndian.Uint16(ext[:]))
		case 127:
			return
		}
		if masked {
			plen += 4
		}
		for plen > 0 {
			chunk := plen
			if chunk > len(buf) {
				chunk = len(buf)
			}
			r, err := conn.Read(buf[:chunk])
			if err != nil {
				return
			}
			plen -= r
		}
		if opcode == (wsOpcodePing & 0x0F) {
			_ = writeWSFrame(conn, wsOpcodePong, nil)
		}
	}
}
