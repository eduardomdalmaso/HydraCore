package application_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/adapters/secondary/onvif"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
)

type fakeONVIFDiscoverer struct {
	mu           sync.Mutex
	probeCalls   int
	probeErr     error
	probeDevice  *domain.ONVIFDevice
	streamURI    string
	streamURIErr error
}

func (f *fakeONVIFDiscoverer) Discover(_ context.Context, _ time.Duration) ([]domain.ONVIFDevice, error) {
	return nil, nil
}

func (f *fakeONVIFDiscoverer) ProbeDevice(_ context.Context, ip string, port int, _, _ string) (*domain.ONVIFDevice, error) {
	f.mu.Lock()
	f.probeCalls++
	f.mu.Unlock()
	if f.probeErr != nil {
		return nil, f.probeErr
	}
	if f.probeDevice != nil {
		return f.probeDevice, nil
	}
	return &domain.ONVIFDevice{
		DeviceID:  "dev_" + ip,
		IPAddress: ip,
		Port:      port,
		XAddr:     "http://" + ip + "/onvif/device_service",
		Profiles: []domain.ONVIFProfile{
			{Token: "main", Name: "Main", Encoding: "H264", Width: 3840, Height: 2160, FPS: 30},
			{Token: "sub", Name: "Sub", Encoding: "H264", Width: 640, Height: 360, FPS: 10},
		},
	}, nil
}

func (f *fakeONVIFDiscoverer) GetStreamURI(_ context.Context, _, _, _, profileToken string) (string, error) {
	if f.streamURIErr != nil {
		return "", f.streamURIErr
	}
	if f.streamURI != "" {
		return f.streamURI, nil
	}
	return "rtsp://admin:secret@192.168.1.10:554/" + profileToken, nil
}

type fakeSessionStopper struct {
	mu      sync.Mutex
	stopped []string
}

func (s *fakeSessionStopper) StopSourceSession(_ context.Context, sourceID string) error {
	s.mu.Lock()
	s.stopped = append(s.stopped, sourceID)
	s.mu.Unlock()
	return nil
}

func TestDeviceLifecycleMultiProfileAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	devRepo := memory.NewDeviceRepository()
	srcRepo := memory.NewMediaSourceRepository()
	vault := memory.NewMemorySecretVaultForEnv(true)
	disc := &fakeONVIFDiscoverer{}
	stopper := &fakeSessionStopper{}

	devSvc := application.NewDeviceService(devRepo, srcRepo, disc, vault)
	devSvc.SetSessionStopper(stopper)
	srcSvc := application.NewMediaSourceService(srcRepo, nil)

	dev, err := devSvc.ProbeDevice(ctx, "tenant-a", domain.ONVIFProbeRequest{
		IPAddress: "192.168.1.10",
		Port:      80,
		Username:  "admin",
		Password:  "topsecret",
	})
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}
	if dev.CredentialRef == nil || dev.CredentialRef.CredentialID == "" {
		t.Fatalf("expected opaque CredentialRef on probed device")
	}

	// Create 2 independent MediaSources (1:N from same Device)
	for _, tok := range []string{"main", "sub"} {
		err := srcSvc.CreateSource(ctx, &domain.MediaSource{
			SourceID:      dev.DeviceID + "-" + tok,
			TenantID:      "tenant-a",
			Kind:          domain.SourceKindRTSP,
			DeviceID:      dev.DeviceID,
			ProfileToken:  tok,
			CredentialRef: dev.CredentialRef,
		})
		if err != nil {
			t.Fatalf("create source %s failed: %v", tok, err)
		}
	}

	// ResolveStreamURI uses opaque CredentialRef and returns redacted URI
	uri, err := devSvc.ResolveStreamURI(ctx, "tenant-a", dev.DeviceID, "main", nil)
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if strings.Contains(uri, "secret") {
		t.Fatalf("resolved URI leaked secret: %q", uri)
	}

	// Delete without cascade must fail with ErrDeviceHasDependentSources
	if err := devSvc.DeleteDevice(ctx, "tenant-a", dev.DeviceID, false); !errors.Is(err, domain.ErrDeviceHasDependentSources) {
		t.Fatalf("expected ErrDeviceHasDependentSources, got %v", err)
	}

	// Delete with cascade stops active sessions and removes dependent sources
	if err := devSvc.DeleteDevice(ctx, "tenant-a", dev.DeviceID, true); err != nil {
		t.Fatalf("cascade delete failed: %v", err)
	}
	if len(stopper.stopped) != 2 {
		t.Fatalf("expected 2 stopped sessions, got %v", stopper.stopped)
	}
	deps, _ := srcSvc.ListSourcesByDevice(ctx, "tenant-a", dev.DeviceID)
	if len(deps) != 0 {
		t.Fatalf("expected 0 dependent sources after cascade delete, got %d", len(deps))
	}
}

func TestSSRFPolicyBlocksDangerousTargets(t *testing.T) {
	policy := onvif.DefaultTargetPolicy()
	blocked := []string{
		"127.0.0.1",
		"169.254.169.254",
		"8.8.8.8",
		"0.0.0.0",
		"::1",
		"::ffff:127.0.0.1",
		"fe80::1",
		"fc00::1",
	}
	for _, ip := range blocked {
		addr := netip.MustParseAddr(ip)
		if err := policy.ValidateIP(addr); !errors.Is(err, domain.ErrProbeTargetBlocked) {
			t.Errorf("expected %s to be blocked, got %v", ip, err)
		}
	}
	for _, ip := range []string{"10.0.0.5", "172.16.5.4", "192.168.1.50"} {
		addr := netip.MustParseAddr(ip)
		if err := policy.ValidateIP(addr); err != nil {
			t.Errorf("expected RFC 1918 %s to be allowed, got %v", ip, err)
		}
	}
}

func TestMemorySecretVaultBlockedInProductionAndErrorsSanitized(t *testing.T) {
	ctx := context.Background()
	prodVault := memory.NewMemorySecretVaultForEnv(false)
	if _, err := prodVault.Store(ctx, "t1", "admin", "pw"); !errors.Is(err, domain.ErrSecretVaultUnavailable) {
		t.Fatalf("expected ErrSecretVaultUnavailable in production mode, got %v", err)
	}

	disc := &fakeONVIFDiscoverer{probeErr: errors.New("auth failed for password=my-raw-password")}
	devSvc := application.NewDeviceService(memory.NewDeviceRepository(), memory.NewMediaSourceRepository(), disc, memory.NewMemorySecretVaultForEnv(true))
	_, err := devSvc.ProbeDevice(ctx, "t1", domain.ONVIFProbeRequest{IPAddress: "192.168.1.99", Password: "my-raw-password"})
	if err == nil || strings.Contains(err.Error(), "my-raw-password") {
		t.Fatalf("expected sanitized error without password, got %v", err)
	}
}

func TestConcurrentIdempotentUpsert(t *testing.T) {
	ctx := context.Background()
	repo := memory.NewMediaSourceRepository()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = repo.Save(ctx, &domain.MediaSource{
				SourceID: "cam-reconnect",
				TenantID: "tenant-a",
				Kind:     domain.SourceKindRTSP,
				Endpoint: "rtsp://192.168.1.10:554/stream1",
			})
		}()
	}
	wg.Wait()
	list, err := repo.ListByTenant(ctx, "tenant-a")
	if err != nil || len(list) != 1 {
		t.Fatalf("expected exactly 1 idempotent source, got len=%d err=%v", len(list), err)
	}
}
