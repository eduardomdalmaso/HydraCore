package domain

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestSecretMasksFormattingAndJSON(t *testing.T) {
	s := Secret("ultra-secret-password")
	if got := fmt.Sprintf("%v", s); got != "***" {
		t.Fatalf("%%v leaked secret: %q", got)
	}
	if got := fmt.Sprintf("%#v", s); got != "***" {
		t.Fatalf("%%#v leaked secret: %q", got)
	}
	raw, err := json.Marshal(struct {
		S Secret `json:"secret"`
	}{S: s})
	if err != nil || string(raw) != `{"secret":"***"}` {
		t.Fatalf("JSON leaked secret: %s (err=%v)", string(raw), err)
	}
	if s.Reveal() != "ultra-secret-password" {
		t.Fatalf("Reveal() failed")
	}
}

func TestRedactURLCredentialsAndHasEmbeddedCredentials(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"rtsp://admin:supersecret@192.168.1.10:554/stream1", "rtsp://***@192.168.1.10:554/stream1"},
		{"rtsp://192.168.1.10:554/stream1?user=admin&password=pw", "rtsp://192.168.1.10:554/stream1?password=***&user=***"},
		{"rtsp://192.168.1.10:554/user=admin_password=pw/live", "rtsp://192.168.1.10:554/user=***_password=***/live"},
		{"rtmp://ingest.local/live/secret-stream-key", "rtmp://ingest.local/live/***"},
		{"http://[::1", "[redacted]"},
		{"rtsp://192.168.1.10:554/stream1", "rtsp://192.168.1.10:554/stream1"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := RedactURLCredentials(tc.in); got != tc.want {
			t.Errorf("RedactURLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{
		"rtsp://admin:pw@192.168.1.10/s",
		"rtsp://192.168.1.10/s?password=123",
		"rtsp://192.168.1.10/s?token=abc",
		"rtsp://192.168.1.10/user=admin_password=123/s",
	} {
		if !HasEmbeddedCredentials(bad) {
			t.Errorf("expected HasEmbeddedCredentials(%q) = true", bad)
		}
	}
}

func TestMediaSourceValidationRules(t *testing.T) {
	// Managed 1:N device profile source (no Endpoint required)
	src := &MediaSource{
		SourceID:     "cam01-main",
		TenantID:     "t1",
		Kind:         SourceKindRTSP,
		DeviceID:     "cam01",
		ProfileToken: "profile_main",
	}
	if err := src.Validate(); err != nil {
		t.Fatalf("expected valid managed source, got %v", err)
	}

	// Reject query password in Endpoint
	if err := (&MediaSource{
		SourceID: "cam02",
		TenantID: "t1",
		Kind:     SourceKindRTSP,
		Endpoint: "rtsp://192.168.1.20:554/s?password=secret",
	}).Validate(); err != ErrEndpointHasCredentials {
		t.Fatalf("expected ErrEndpointHasCredentials for query password, got %v", err)
	}

	// Reject half-specified device ref
	if err := (&MediaSource{
		SourceID: "cam03",
		TenantID: "t1",
		Kind:     SourceKindRTSP,
		DeviceID: "cam01",
	}).Validate(); err != ErrInvalidSource {
		t.Fatalf("expected ErrInvalidSource for missing profile_token, got %v", err)
	}

	// Reject CredentialRef on device-backed source
	if err := (&MediaSource{
		SourceID:      "cam04",
		TenantID:      "t1",
		Kind:          SourceKindRTSP,
		DeviceID:      "cam01",
		ProfileToken:  "main",
		CredentialRef: &CredentialRef{CredentialID: "cred_1"},
	}).Validate(); err != ErrInvalidSource {
		t.Fatalf("expected ErrInvalidSource when credential_ref set on device-backed source, got %v", err)
	}

	// Reject path traversal on file source
	if err := (&MediaSource{
		SourceID: "cam05",
		TenantID: "t1",
		Kind:     SourceKindFile,
		Endpoint: "file://../secret.mp4",
	}).Validate(); err != ErrInvalidSource {
		t.Fatalf("expected ErrInvalidSource for traversal file path, got %v", err)
	}
}

func TestDeviceFromONVIFOmitsProfileStreamURIs(t *testing.T) {
	legacy := &ONVIFDevice{
		DeviceID:     "onvif_01",
		Manufacturer: "Hikvision",
		Model:        "DS-2CD",
		IPAddress:    "192.168.1.50",
		Port:         80,
		XAddr:        "http://192.168.1.50/onvif/device_service",
		SnapshotURL:  "http://admin:secret@192.168.1.50/snap.jpg",
		Profiles: []ONVIFProfile{
			{Token: "main", Name: "Main", Encoding: "H264", Width: 1920, Height: 1080, FPS: 30, RTSPStream: "rtsp://admin:secret@192.168.1.50/main"},
			{Token: "sub", Name: "Sub", Encoding: "H264", Width: 640, Height: 360, FPS: 15, RTSPStream: "rtsp://admin:secret@192.168.1.50/sub"},
		},
	}
	dev := DeviceFromONVIF(legacy, "tenant-a")
	if dev.SnapshotURI != "http://***@192.168.1.50/snap.jpg" {
		t.Fatalf("snapshot uri was not redacted: %q", dev.SnapshotURI)
	}
	if len(dev.Profiles) != 2 || dev.Profiles[0].IsSubstream || !dev.Profiles[1].IsSubstream {
		t.Fatalf("unexpected profile mapping: %+v", dev.Profiles)
	}
}
