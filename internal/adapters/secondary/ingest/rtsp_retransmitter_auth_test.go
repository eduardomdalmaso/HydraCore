package ingest_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"hydrastream/internal/adapters/secondary/ingest"
)

func TestRTSPRetransmitterEnforcesBasicAuthOnMediaMethods(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ing := ingest.NewRTSPIngestor()
	rt := ingest.NewRTSPRetransmitter(ing, "127.0.0.1:0")
	rt.SetBasicAuth("relayuser", "relaysecret")
	if err := rt.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer rt.Stop()

	conn, err := net.DialTimeout("tcp", rt.Addr(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	br := bufio.NewReader(conn)

	send := func(req string) string {
		_, _ = conn.Write([]byte(req))
		line, _ := br.ReadString('\n')
		for {
			h, err := br.ReadString('\n')
			if err != nil || strings.TrimSpace(h) == "" {
				break
			}
		}
		return line
	}

	// DESCRIBE, SETUP, PLAY without Authorization must all return 401
	for i, method := range []string{"DESCRIBE", "SETUP", "PLAY"} {
		resp := send(fmt.Sprintf("%s rtsp://%s/cam1 RTSP/1.0\r\nCSeq: %d\r\n\r\n", method, rt.Addr(), i+1))
		if !strings.Contains(resp, "401 Unauthorized") {
			t.Fatalf("expected 401 for unauthenticated %s, got %q", method, resp)
		}
	}

	// Valid Basic Auth succeeds on SETUP
	creds := base64.StdEncoding.EncodeToString([]byte("relayuser:relaysecret"))
	resp := send(fmt.Sprintf("SETUP rtsp://%s/cam1/track1 RTSP/1.0\r\nCSeq: 4\r\nAuthorization: Basic %s\r\n\r\n", rt.Addr(), creds))
	if !strings.Contains(resp, "200 OK") {
		t.Fatalf("expected 200 OK with valid Basic Auth, got %q", resp)
	}
}
