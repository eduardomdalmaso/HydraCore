package ingest

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"hydrastream/internal/adapters/secondary/shm"
	"hydrastream/internal/domain"
)

func (r *RTSPIngestor) connectAndDemuxRTSP(ctx context.Context, sess *ingestSession) error {
	u, err := url.Parse(sess.sourceURL)
	if err != nil {
		return fmt.Errorf("invalid RTSP URL: %w", err)
	}

	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":554"
	}

	var username, password string
	if u.User != nil {
		username = u.User.Username()
		password, _ = u.User.Password()
	}

	rawURI := fmt.Sprintf("rtsp://%s%s", u.Host, u.Path)
	if u.RawQuery != "" {
		rawURI += "?" + u.RawQuery
	}
	if rawURI == "" || rawURI == "rtsp://" {
		rawURI = sess.sourceURL
	}

	// Acquire dial/handshake semaphore (24 concurrent RTSP handshakes max)
	if r.dialSem != nil {
		select {
		case r.dialSem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	handshakeHeld := r.dialSem != nil
	releaseHandshake := func() {
		if handshakeHeld {
			<-r.dialSem
			handshakeHeld = false
		}
	}
	defer releaseHandshake()

	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return fmt.Errorf("dial TCP %s failed: %w", host, err)
	}
	defer conn.Close()
	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetNoDelay(true)
		_ = tcpConn.SetReadBuffer(1024 * 1024)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	sess.mu.Lock()
	sess.conn = conn
	sess.mu.Unlock()

	br := bufio.NewReaderSize(conn, 256*1024)
	cseq := 1
	var wwwAuthChallenge string

	if err := sendRTSPRequest(conn, "OPTIONS", rawURI, cseq, ""); err != nil {
		return fmt.Errorf("OPTIONS send failed: %w", err)
	}
	optHeaders, _, err := readRTSPMessage(br)
	if err != nil {
		return fmt.Errorf("OPTIONS read failed: %w", err)
	}
	if strings.Contains(optHeaders, "401 Unauthorized") {
		wwwAuthChallenge = extractHeader(optHeaders, "WWW-Authenticate")
	}
	cseq++

	authHeader := buildAuthHeader(wwwAuthChallenge, "DESCRIBE", rawURI, username, password)
	describeExtra := "Accept: application/sdp\r\n"
	if authHeader != "" {
		describeExtra += authHeader + "\r\n"
	}
	if err := sendRTSPRequest(conn, "DESCRIBE", rawURI, cseq, describeExtra); err != nil {
		return fmt.Errorf("DESCRIBE send failed: %w", err)
	}
	descHeaders, descBody, err := readRTSPMessage(br)
	if err != nil {
		return fmt.Errorf("DESCRIBE read failed: %w", err)
	}

	if strings.Contains(descHeaders, "401 Unauthorized") {
		if username == "" {
			return fmt.Errorf("camera requires authentication (401 Unauthorized)")
		}
		wwwAuthChallenge = extractHeader(descHeaders, "WWW-Authenticate")
		authHeader = buildAuthHeader(wwwAuthChallenge, "DESCRIBE", rawURI, username, password)
		cseq++

		describeExtra = "Accept: application/sdp\r\n"
		if authHeader != "" {
			describeExtra += authHeader + "\r\n"
		}
		if err := sendRTSPRequest(conn, "DESCRIBE", rawURI, cseq, describeExtra); err != nil {
			return fmt.Errorf("DESCRIBE auth send failed: %w", err)
		}
		descHeaders, descBody, err = readRTSPMessage(br)
		if err != nil {
			return fmt.Errorf("DESCRIBE auth read failed: %w", err)
		}
		if strings.Contains(descHeaders, "401 Unauthorized") {
			return fmt.Errorf("RTSP authentication failed (401)")
		}
	}
	if !strings.Contains(descHeaders, "200 OK") {
		return fmt.Errorf("DESCRIBE error: %s", firstStatusLine(descHeaders))
	}
	sess.mu.Lock()
	sess.sdpBody = string(descBody)
	sess.mu.Unlock()
	cseq++

	contentBase := extractHeaderRaw(descHeaders, "Content-Base")
	setupURL := extractVideoTrackURL(rawURI, contentBase, string(descBody))
	setupAuth := buildAuthHeader(wwwAuthChallenge, "SETUP", setupURL, username, password)
	setupExtra := "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n"
	if setupAuth != "" {
		setupExtra += setupAuth + "\r\n"
	}
	if err := sendRTSPRequest(conn, "SETUP", setupURL, cseq, setupExtra); err != nil {
		return fmt.Errorf("SETUP send failed: %w", err)
	}
	setupHeaders, _, err := readRTSPMessage(br)
	if err != nil {
		return fmt.Errorf("SETUP read failed: %w", err)
	}
	if strings.Contains(setupHeaders, "401 Unauthorized") {
		wwwAuthChallenge = extractHeader(setupHeaders, "WWW-Authenticate")
		setupAuth = buildAuthHeader(wwwAuthChallenge, "SETUP", setupURL, username, password)
		cseq++
		setupExtra = "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n"
		if setupAuth != "" {
			setupExtra += setupAuth + "\r\n"
		}
		if err := sendRTSPRequest(conn, "SETUP", setupURL, cseq, setupExtra); err != nil {
			return fmt.Errorf("SETUP auth send failed: %w", err)
		}
		setupHeaders, _, err = readRTSPMessage(br)
		if err != nil {
			return fmt.Errorf("SETUP auth read failed: %w", err)
		}
	}
	if !strings.Contains(setupHeaders, "200 OK") {
		return fmt.Errorf("SETUP error: %s", firstStatusLine(setupHeaders))
	}
	sessionHdrRaw := extractHeaderRaw(setupHeaders, "Session")
	sessionHdr := extractHeader(setupHeaders, "Session")
	keepaliveInterval := parseSessionTimeout(sessionHdrRaw)
	cseq++

	playURI := rawURI
	if contentBase != "" {
		playURI = strings.TrimSuffix(contentBase, "/")
		if u.RawQuery != "" && !strings.Contains(playURI, "?") {
			playURI = rawURI
		}
	}
	playAuth := buildAuthHeader(wwwAuthChallenge, "PLAY", playURI, username, password)
	playExtra := ""
	if sessionHdr != "" {
		playExtra += fmt.Sprintf("Session: %s\r\n", sessionHdr)
	}
	if playAuth != "" {
		playExtra += playAuth + "\r\n"
	}
	if err := sendRTSPRequest(conn, "PLAY", playURI, cseq, playExtra); err != nil {
		return fmt.Errorf("PLAY send failed: %w", err)
	}
	playHeaders, _, err := readRTSPMessage(br)
	if err != nil {
		return fmt.Errorf("PLAY read failed: %w", err)
	}
	if strings.Contains(playHeaders, "401 Unauthorized") {
		wwwAuthChallenge = extractHeader(playHeaders, "WWW-Authenticate")
		playAuth = buildAuthHeader(wwwAuthChallenge, "PLAY", playURI, username, password)
		cseq++
		playExtra = ""
		if sessionHdr != "" {
			playExtra += fmt.Sprintf("Session: %s\r\n", sessionHdr)
		}
		if playAuth != "" {
			playExtra += playAuth + "\r\n"
		}
		if err := sendRTSPRequest(conn, "PLAY", playURI, cseq, playExtra); err != nil {
			return fmt.Errorf("PLAY auth send failed: %w", err)
		}
		playHeaders, _, err = readRTSPMessage(br)
		if err != nil {
			return fmt.Errorf("PLAY auth read failed: %w", err)
		}
	}
	if !strings.Contains(playHeaders, "200 OK") {
		return fmt.Errorf("PLAY error: %s", firstStatusLine(playHeaders))
	}
	cseq++
	_ = conn.SetDeadline(time.Time{})
	releaseHandshake()

	log.Printf("[HydraStream RTSP] Stream '%s' established active TCP session with %s.", sess.streamID, host)

	r.mu.RLock()
	pub := r.publisher
	r.mu.RUnlock()
	if pub != nil {
		_ = pub.PublishCameraOnline(ctx, "", sess.streamID)
	}

	shmWriter, shmErr := shm.NewManager().OpenWriter(sess.streamID, 16, 512*1024)
	if shmErr == nil {
		defer shmWriter.Close()
	}

	buf := make([]byte, 65536)
	sdpCodec := "h264"
	if upperSDP := strings.ToUpper(string(descBody)); strings.Contains(upperSDP, "H265") || strings.Contains(upperSDP, "HEVC") {
		sdpCodec = "h265"
	}
	assembler := NewRTPAnnexBAssembler(sdpCodec)
	assembler.SeedFromSDP(string(descBody))
	if r.auHub != nil {
		defer r.auHub.clear(sess.streamID)
	}
	var lastSeq uint16
	hasSeq := false
	lastKeepalive := time.Now()

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			if keepaliveInterval > 0 && time.Since(lastKeepalive) >= keepaliveInterval {
				keepExtra := ""
				if sessionHdr != "" {
					keepExtra = fmt.Sprintf("Session: %s\r\n", sessionHdr)
				}
				_ = sendRTSPRequest(conn, "OPTIONS", rawURI, cseq, keepExtra)
				cseq++
				lastKeepalive = time.Now()
			}
			_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
			prefix, err := br.ReadByte()
			if err != nil {
				return fmt.Errorf("RTP read failed: %w", err)
			}

			switch prefix {
			case '$':
				ch, err := br.ReadByte()
				if err != nil {
					return fmt.Errorf("RTP channel read failed: %w", err)
				}

				var payloadLen uint16
				if err := binary.Read(br, binary.BigEndian, &payloadLen); err != nil {
					return fmt.Errorf("RTP length read failed: %w", err)
				}

				if int(payloadLen) > len(buf) {
					buf = make([]byte, payloadLen)
				}

				if _, err := io.ReadFull(br, buf[:payloadLen]); err != nil {
					return fmt.Errorf("RTP payload read failed: %w", err)
				}

				// Process RTP video packets on interleaved channel 0 (skip RTCP on odd channels)
				if ch == 0 && payloadLen >= 12 {
					atomic.AddUint64(&sess.rtpPacketsTotal, 1)
					atomic.AddUint64(&sess.bytesTotal, uint64(payloadLen))
					if r.hub != nil {
						r.hub.publish(sess.streamID, buf[:payloadLen])
					}

					seq := binary.BigEndian.Uint16(buf[2:4])
					if hasSeq {
						diff := uint16(seq - lastSeq)
						if diff > 1 && diff < 1000 {
							atomic.AddUint64(&sess.rtpLossTotal, uint64(diff-1))
						}
					}
					lastSeq = seq
					hasSeq = true

					if au, isKey, mediaTSUs, complete := assembler.PushRTPWithTS(buf[:payloadLen]); complete {
						atomic.AddUint64(&sess.framesTotal, 1)
						if r.auHub != nil && len(au) > 0 {
							r.auHub.publish(sess.streamID, domain.AnnexBFrame{
								Data:        au,
								TimestampUs: mediaTSUs,
								IsKeyframe:  isKey,
								Codec:       sdpCodec,
							})
						}
						if shmWriter != nil && len(au) > 0 {
							_ = shmWriter.WriteFrame(mediaTSUs, isKey, au)
						}
					} else if (buf[1] & 0x80) != 0 {
						atomic.AddUint64(&sess.framesTotal, 1)
					}

					now := time.Now()
					sess.mu.Lock()
					if sess.firstFrameAt.IsZero() {
						sess.firstFrameAt = now
						sess.ttffMs = float64(now.Sub(sess.startedAt).Microseconds()) / 1000.0
					}
					sess.status = "streaming"
					sess.err = nil
					sess.lastFrameTime = now
					sess.mu.Unlock()
				}
			case 'R':
				// Consume interleaved RTSP response text (e.g., keepalive 200 OK) cleanly
				_ = br.UnreadByte()
				if _, _, err := readRTSPMessage(br); err != nil {
					return fmt.Errorf("interleaved RTSP read failed: %w", err)
				}
			}
		}
	}
}

