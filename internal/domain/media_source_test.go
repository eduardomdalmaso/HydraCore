package domain

import "testing"

func TestRedactURLCredentials(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"rtsp://admin:supersecret@192.168.1.10:554/stream1", "rtsp://***@192.168.1.10:554/stream1"},
		{"rtsp://192.168.1.10:554/stream1", "rtsp://192.168.1.10:554/stream1"},
		{"rtmp://ingest.local/live/cam01", "rtmp://ingest.local/live/cam01"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := RedactURLCredentials(tc.in); got != tc.want {
			t.Errorf("RedactURLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMediaSourceValidationAndSanitization(t *testing.T) {
	// Managed 1:N device profile source (no Endpoint required)
	src := &MediaSource{
		SourceID:     "cam01-main",
		TenantID:     "t1",
		Kind:         SourceKindRTSP,
		DeviceID:     "cam01",
		ProfileToken: "profile_main",
		CredentialRef: &CredentialRef{
			CredentialID: "cred_abc",
			Username:     "admin",
		},
	}
	if err := src.Validate(); err != nil {
		t.Fatalf("expected valid managed source, got %v", err)
	}

	// Reject embedded credentials in Endpoint
	bad := &MediaSource{
		SourceID: "cam02",
		TenantID: "t1",
		Kind:     SourceKindRTSP,
		Endpoint: "rtsp://admin:secret@192.168.1.20:554/stream1",
	}
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected validation error for embedded credentials in endpoint")
	}

	// Reject missing both device+profile and endpoint
	empty := &MediaSource{
		SourceID: "cam03",
		TenantID: "t1",
		Kind:     SourceKindRTMP,
	}
	if err := empty.Validate(); err == nil {
		t.Fatalf("expected validation error when both device_id+profile_token and endpoint are empty")
	}

	// New lifecycle states allowed
	for _, st := range []SourceStatus{SourceStatusDegraded, SourceStatusUnavailable} {
		s := &MediaSource{
			SourceID: "cam04",
			TenantID: "t1",
			Kind:     SourceKindFile,
			Endpoint: "file:///tmp/test.mp4",
			Status:   st,
		}
		if err := s.Validate(); err != nil {
			t.Fatalf("expected status %q to be valid, got %v", st, err)
		}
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
