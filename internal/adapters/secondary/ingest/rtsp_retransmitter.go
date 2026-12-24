package ingest

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const defaultSyntheticSDP = "v=0\r\no=- 0 0 IN IP4 0.0.0.0\r\ns=HydraStream Retransmitter\r\nt=0 0\r\nm=video 0 RTP/AVP 96\r\na=rtpmap:96 H264/90000\r\na=control:track1\r\n"

// GetStreamSDP returns the captured camera SDP (or a standard H.264 RTP/AVP 96 SDP if synthetic/pending).
func (r *RTSPIngestor) GetStreamSDP(streamID string) (string, bool) {
	if r == nil {
		return "", false
	}
	r.mu.RLock()
	sess, exists := r.sessions[streamID]
	r.mu.RUnlock()
	if !exists {
		if r.hub != nil {
			r.hub.mu.RLock()
			_, hasSub := r.hub.trackers[streamID]
			r.hub.mu.RUnlock()
			if hasSub {
				return defaultSyntheticSDP, true
			}
		}
		return "", false
	}
	sess.mu.RLock()
	sdp := sess.sdpBody
	sess.mu.RUnlock()
	if strings.TrimSpace(sdp) == "" {
		sdp = defaultSyntheticSDP
	}
	return sdp, true
}

// PublishTestRTP injects an RTP packet directly into the hub for deterministic retransmitter tests.
func (r *RTSPIngestor) PublishTestRTP(streamID string, rtpPacket []byte) {
	if r != nil && r.hub != nil {
		r.hub.publish(streamID, rtpPacket)
	}
}

// RTSPRetransmitter serves zero-camera-load RFC 2326 TCP RTSP retransmission (for VEZHA/HydraForge AI & players).
type RTSPRetransmitter struct {
	ingestor *RTSPIngestor
	addr     string
	authUser string
	authPass string

	mu       sync.Mutex
	listener net.Listener
	seqID    atomic.Uint64
}

// NewRTSPRetransmitter creates a TCP RTSP relay server backed by RTSPIngestor's in-memory RTP hub.
func NewRTSPRetransmitter(ingestor *RTSPIngestor, listenAddr string) *RTSPRetransmitter {
	if strings.TrimSpace(listenAddr) == "" {
		listenAddr = "127.0.0.1:8554"
	}
	return &RTSPRetransmitter{
		ingestor: ingestor,
		addr:     listenAddr,
	}
}

// SetBasicAuth enables constant-time RTSP Basic authentication on all media/session methods.
func (rt *RTSPRetransmitter) SetBasicAuth(username, password string) {
	rt.mu.Lock()
	rt.authUser = username
	rt.authPass = password
	rt.mu.Unlock()
}

func (rt *RTSPRetransmitter) checkBasicAuth(authHeader string) bool {
	rt.mu.Lock()
	u, p := rt.authUser, rt.authPass
	rt.mu.Unlock()
	if u == "" && p == "" {
		return true
	}
	if !strings.HasPrefix(strings.ToLower(authHeader), "basic ") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(authHeader[len("basic "):]))
	if err != nil {
		return false
	}
	expected := u + ":" + p
	return subtle.ConstantTimeCompare(raw, []byte(expected)) == 1
}

// Addr returns the bound TCP address (useful when bound to :0 in unit tests).
func (rt *RTSPRetransmitter) Addr() string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.listener != nil {
		return rt.listener.Addr().String()
	}
	return rt.addr
}

// Start begins accepting RTSP TCP clients (AI workers, VLC, VMS bridges).
func (rt *RTSPRetransmitter) Start(ctx context.Context) error {
	ln, err := net.Listen("tcp", rt.addr)
	if err != nil {
		return err
	}
	rt.mu.Lock()
	rt.listener = ln
	rt.mu.Unlock()

	go func() {
		<-ctx.Done()
		rt.Stop()
	}()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go rt.handleClient(ctx, conn)
		}
	}()
	return nil
}

// Stop closes the RTSP TCP listener.
func (rt *RTSPRetransmitter) Stop() {
	rt.mu.Lock()
	ln := rt.listener
	rt.listener = nil
	rt.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
}

func (rt *RTSPRetransmitter) handleClient(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReaderSize(conn, 8192)
	sessionID := fmt.Sprintf("%08x", rt.seqID.Add(1))
	var streamID string

	for {
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		reqLine, err := br.ReadString('\n')
		if err != nil {
			return
		}
		reqLine = strings.TrimSpace(reqLine)
		if reqLine == "" {
			continue
		}
		parts := strings.Fields(reqLine)
		if len(parts) < 2 {
			return
		}
		method, rawURI := strings.ToUpper(parts[0]), parts[1]
		if parsedID := parseStreamIDFromRTSPURI(rawURI); parsedID != "" {
			streamID = parsedID
		}

		cseq := "1"
		authHdr := ""
		for {
			hdr, err := br.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimSpace(hdr)
			if trimmed == "" {
				break
			}
			low := strings.ToLower(trimmed)
			if strings.HasPrefix(low, "cseq:") {
				cseq = strings.TrimSpace(trimmed[len("cseq:"):])
			} else if strings.HasPrefix(low, "authorization:") {
				authHdr = strings.TrimSpace(trimmed[len("authorization:"):])
			}
		}

		// Enforce authentication on ALL methods that inspect or access media/sessions.
		if method != "OPTIONS" && !rt.checkBasicAuth(authHdr) {
			resp := fmt.Sprintf("RTSP/1.0 401 Unauthorized\r\nCSeq: %s\r\nWWW-Authenticate: Basic realm=\"HydraStream\"\r\n\r\n", cseq)
			_, _ = conn.Write([]byte(resp))
			continue
		}

		switch method {
		case "OPTIONS":
			resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nPublic: OPTIONS, DESCRIBE, SETUP, PLAY, TEARDOWN\r\n\r\n", cseq)
			_, _ = conn.Write([]byte(resp))

		case "DESCRIBE":
			sdp, ok := rt.ingestor.GetStreamSDP(streamID)
			if !ok {
				sdp = defaultSyntheticSDP
			}
			resp := fmt.Sprintf(
				"RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Type: application/sdp\r\nContent-Base: %s/\r\nContent-Length: %d\r\n\r\n%s",
				cseq, strings.TrimRight(rawURI, "/"), len(sdp), sdp,
			)
			_, _ = conn.Write([]byte(resp))

		case "SETUP":
			resp := fmt.Sprintf(
				"RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: %s\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n\r\n",
				cseq, sessionID,
			)
			_, _ = conn.Write([]byte(resp))

		case "PLAY":
			resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: %s\r\nRange: npt=0.000-\r\n\r\n", cseq, sessionID)
			if _, err := conn.Write([]byte(resp)); err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Time{})
			rt.streamInterleavedRTP(ctx, conn, streamID)
			return

		case "TEARDOWN":
			resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nSession: %s\r\n\r\n", cseq, sessionID)
			_, _ = conn.Write([]byte(resp))
			return
		}
	}
}

func (rt *RTSPRetransmitter) streamInterleavedRTP(ctx context.Context, conn net.Conn, streamID string) {
	if rt.ingestor == nil || streamID == "" {
		return
	}
	rtpCh, cancel := rt.ingestor.SubscribeRTP(streamID)
	defer cancel()

	var frameHdr [4]byte
	frameHdr[0] = '$'
	frameHdr[1] = 0 // channel 0 (RTP video)

	for {
		select {
		case <-ctx.Done():
			return
		case pkt, ok := <-rtpCh:
			if !ok {
				return
			}
			if len(pkt) == 0 || len(pkt) > 65535 {
				continue
			}
			binary.BigEndian.PutUint16(frameHdr[2:4], uint16(len(pkt)))
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := conn.Write(frameHdr[:]); err != nil {
				return
			}
			if _, err := conn.Write(pkt); err != nil {
				return
			}
		}
	}
}

func parseStreamIDFromRTSPURI(rawURI string) string {
	u, err := url.Parse(rawURI)
	path := rawURI
	if err == nil && u.Path != "" {
		path = u.Path
	}
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return ""
	}
	segs := strings.Split(trimmed, "/")
	// Strip trailing "/track1" or "/trackID=video" on SETUP requests.
	if len(segs) >= 2 && strings.HasPrefix(strings.ToLower(segs[len(segs)-1]), "track") {
		segs = segs[:len(segs)-1]
	}
	last := segs[len(segs)-1]
	if last == "live" && len(segs) >= 2 {
		return segs[len(segs)-1]
	}
	return last
}
