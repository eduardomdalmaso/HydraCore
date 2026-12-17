package ingest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestRTSPRetransmitterStreamsInMemoryRTPWithoutTouchingCamera(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ing := NewRTSPIngestor()
	relay := NewRTSPRetransmitter(ing, "127.0.0.1:0")
	if err := relay.Start(ctx); err != nil {
		t.Fatalf("relay.Start failed: %v", err)
	}
	defer relay.Stop()

	conn, err := net.DialTimeout("tcp", relay.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial relay failed: %v", err)
	}
	defer conn.Close()

	br := bufio.NewReader(conn)
	uri := fmt.Sprintf("rtsp://%s/cam_ai_01", relay.Addr())

	for i, method := range []string{"OPTIONS", "DESCRIBE", "SETUP", "PLAY"} {
		extra := ""
		if method == "SETUP" {
			extra = "Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n"
		}
		req := fmt.Sprintf("%s %s RTSP/1.0\r\nCSeq: %d\r\n%s\r\n", method, uri, i+1, extra)
		if _, err := conn.Write([]byte(req)); err != nil {
			t.Fatalf("%s write failed: %v", method, err)
		}
		hdr, body, err := readRTSPMessage(br)
		if err != nil || !strings.Contains(hdr, "200 OK") {
			t.Fatalf("%s failed: err=%v hdr=%q", method, err, hdr)
		}
		if method == "DESCRIBE" && !strings.Contains(string(body), "m=video") {
			t.Fatalf("expected SDP video media description, got %q", string(body))
		}
	}

	// Give PLAY subscription goroutine a brief moment to register, then inject a live RTP packet!
	time.Sleep(25 * time.Millisecond)
	expectedRTP := []byte{0x80, 0x60, 0x00, 0x01, 0, 0, 0, 1, 0, 0, 0, 2, 0x65, 0xAA, 0xBB, 0xCC}
	ing.PublishTestRTP("cam_ai_01", expectedRTP)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var interleavedHdr [4]byte
	if _, err := io.ReadFull(br, interleavedHdr[:]); err != nil {
		t.Fatalf("failed reading interleaved RTP header: %v", err)
	}
	if interleavedHdr[0] != '$' || interleavedHdr[1] != 0 {
		t.Fatalf("unexpected interleaved framing: %v", interleavedHdr)
	}
	pktLen := binary.BigEndian.Uint16(interleavedHdr[2:4])
	gotRTP := make([]byte, pktLen)
	if _, err := io.ReadFull(br, gotRTP); err != nil {
		t.Fatalf("failed reading interleaved RTP payload: %v", err)
	}
	if !bytes.Equal(gotRTP, expectedRTP) {
		t.Fatalf("retransmitted RTP mismatch: got %x, want %x", gotRTP, expectedRTP)
	}
}
