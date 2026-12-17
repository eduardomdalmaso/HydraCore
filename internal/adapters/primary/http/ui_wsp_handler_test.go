package http_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	httpAdapter "hydrastream/internal/adapters/primary/http"
	"hydrastream/internal/adapters/secondary/ingest"
	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
)

func TestEmbeddedBenchUIAndWSPWebCodecsBinaryStream(t *testing.T) {
	ing := ingest.NewRTSPIngestor()
	svc := application.NewStreamService(memory.NewStreamRepository(), ing, nil)
	_ = svc.RegisterStream(context.Background(), &domain.Stream{
		StreamID:   "cam_wsp_01",
		TenantID:   "00000000-0000-0000-0000-000000000001",
		SourceURL:  "synthetic://wsp",
		Codec:      "h264",
		Resolution: "1280x720",
		IngestFPS:  30,
	})

	mux := http.NewServeMux()
	httpAdapter.NewHandler(svc).RegisterRoutes(mux)

	// 1. Verify /ui/ HTML, CSS, and WebCodecs JS module serve cleanly while / remains JSON.
	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/", "application/json"},
		{"/favicon.ico", "image/svg+xml"},
		{"/ui/", "text/html"},
		{"/ui/hydra.svg", "image/svg+xml"},
		{"/ui/css/tokens.css", "text/css"},
		{"/ui/js/wsp_decoder.js", "application/javascript"},
		{"/ui/js/locales/dict.js", "application/javascript"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), tc.ct) {
			t.Fatalf("GET %s failed: status=%d ct=%q", tc.path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	// 2. Verify RFC 6455 WebSocket upgrade & 9-byte WSP Annex-B binary frame streaming!
	srv := httptest.NewServer(mux)
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatalf("dial test server failed: %v", err)
	}
	defer conn.Close()

	token := generateTestToken("00000000-0000-0000-0000-000000000001", "admin")
	upgradeReq := fmt.Sprintf(
		"GET /api/v1/streams/cam_wsp_01/wsp?profile=sub&token=%s HTTP/1.1\r\n"+
			"Host: %s\r\n"+
			"Upgrade: websocket\r\n"+
			"Connection: Upgrade\r\n"+
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"+
			"Sec-WebSocket-Version: 13\r\n\r\n",
		token, u.Host,
	)
	if _, err := conn.Write([]byte(upgradeReq)); err != nil {
		t.Fatalf("write upgrade failed: %v", err)
	}

	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101 Switching Protocols") {
		t.Fatalf("expected 101 Switching Protocols, got %q (err=%v)", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil || strings.TrimSpace(line) == "" {
			break
		}
	}

	// Read Frame 1: JSON stream_info text frame (0x81)
	op1, payload1, err := readServerWSFrame(br)
	if err != nil || op1 != 0x81 || !strings.Contains(string(payload1), `"stream_info"`) {
		t.Fatalf("expected initial stream_info text frame, got op=0x%x payload=%q err=%v", op1, string(payload1), err)
	}

	// Inject RTP SPS + IDR keyframe with Marker=1!
	time.Sleep(20 * time.Millisecond)
	rtpSPS := append([]byte{0x80, 96, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}, []byte{0x67, 0x42, 0xE0, 0x1F}...)
	rtpIDR := append([]byte{0x80, 0x80 | 96, 0, 2, 0, 0, 0, 1, 0, 0, 0, 1}, []byte{0x65, 0x11, 0x22, 0x33}...)
	ing.PublishTestRTP("cam_wsp_01", rtpSPS)
	ing.PublishTestRTP("cam_wsp_01", rtpIDR)

	// Read Frame 2: 9-byte WSP Binary Frame (0x82) => [0x01 Keyframe][8B Timestamp][00 00 00 01 SPS ... 00 00 00 01 IDR]
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	op2, wspBytes, err := readServerWSFrame(br)
	if err != nil || op2 != 0x82 {
		t.Fatalf("expected WSP binary frame (0x82), got op=0x%x err=%v", op2, err)
	}
	if len(wspBytes) <= 9 || wspBytes[0] != 0x01 {
		t.Fatalf("expected WSP keyframe flag 0x01 and >9 bytes, got len=%d first=0x%x", len(wspBytes), wspBytes[0])
	}
	if !bytes.Contains(wspBytes[9:], []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x11, 0x22, 0x33}) {
		t.Fatalf("WSP Annex-B payload missing IDR start code: %x", wspBytes[9:])
	}
}

func readServerWSFrame(br *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return 0, nil, err
	}
	plen := int(hdr[1] & 0x7F)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		plen = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			return 0, nil, err
		}
		plen = int(binary.BigEndian.Uint64(ext[:]))
	}
	buf := make([]byte, plen)
	if _, err := io.ReadFull(br, buf); err != nil {
		return 0, nil, err
	}
	return hdr[0], buf, nil
}
