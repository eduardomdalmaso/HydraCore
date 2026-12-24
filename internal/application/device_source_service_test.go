package application_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"hydrastream/internal/adapters/secondary/memory"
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

func TestDeviceLifecycleCredentialsRollbackAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	devRepo := memory.NewDeviceRepository()
	srcRepo := memory.NewMediaSourceRepository()
	vault := memory.NewMemorySecretVaultForEnv(true)
	disc := &fakeONVIFDiscoverer{}
	stopper := &fakeSessionStopper{}

	devSvc := application.NewDeviceService(devRepo, srcRepo, disc, vault)
	devSvc.SetSessionStopper(stopper)
	srcSvc := application.NewMediaSourceService(srcRepo, nil)
	srcSvc.AttachDeviceCoordination(devRepo, devSvc.SharedLocker())

	dev := &domain.Device{
		DeviceID: "cam01",
		TenantID: "tenant-a",
		Kind:     domain.DeviceKindONVIF,
		XAddr:    "http://192.168.1.10/onvif/device_service",
		Profiles: []domain.DeviceProfile{{Token: "main"}, {Token: "sub"}},
	}
	if err := devSvc.CreateDevice(ctx, dev, "admin", domain.Secret("topsecret")); err != nil {
		t.Fatalf("CreateDevice failed: %v", err)
	}
	oldRef := *dev.CredentialRef

	// Duplicate Create must return ErrAlreadyExists and leave no extra secret
	dup := &domain.Device{DeviceID: "cam01", TenantID: "tenant-a", Kind: domain.DeviceKindONVIF, XAddr: "http://192.168.1.10/onvif/device_service"}
	if err := devSvc.CreateDevice(ctx, dup, "admin", domain.Secret("other")); !errors.Is(err, domain.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}

	// SetCredentials replaces credential and deletes old secret
	if err := devSvc.SetCredentials(ctx, "tenant-a", "cam01", "admin2", domain.Secret("newsecret")); err != nil {
		t.Fatalf("SetCredentials failed: %v", err)
	}
	if _, _, err := vault.Resolve(ctx, "tenant-a", oldRef); !errors.Is(err, domain.ErrSecretNotFound) {
		t.Fatalf("expected old secret deleted after SetCredentials, got %v", err)
	}

	// Create 2 independent MediaSources (1:N from same Device)
	for _, tok := range []string{"main", "sub"} {
		err := srcSvc.CreateSource(ctx, &domain.MediaSource{
			SourceID:     dev.DeviceID + "-" + tok,
			TenantID:     "tenant-a",
			Kind:         domain.SourceKindRTSP,
			DeviceID:     dev.DeviceID,
			ProfileToken: tok,
		})
		if err != nil {
			t.Fatalf("create source %s failed: %v", tok, err)
		}
	}

	// ResolveStreamURI uses device's own CredentialRef and returns redacted URI
	uri, err := devSvc.ResolveStreamURI(ctx, "tenant-a", dev.DeviceID, "main")
	if err != nil || strings.Contains(uri, "secret") {
		t.Fatalf("expected clean resolved URI, got %q err=%v", uri, err)
	}

	// Delete without cascade fails with ErrDeviceHasDependentSources
	if err := devSvc.DeleteDevice(ctx, "tenant-a", dev.DeviceID, false); !errors.Is(err, domain.ErrDeviceHasDependentSources) {
		t.Fatalf("expected ErrDeviceHasDependentSources, got %v", err)
	}

	// Cascade delete stops sessions and removes sources + device
	if err := devSvc.DeleteDevice(ctx, "tenant-a", dev.DeviceID, true); err != nil {
		t.Fatalf("cascade delete failed: %v", err)
	}
	if len(stopper.stopped) != 2 {
		t.Fatalf("expected 2 stopped sessions, got %v", stopper.stopped)
	}
}

func TestFileSourceConfinement(t *testing.T) {
	ctx := context.Background()
	srcSvc := application.NewMediaSourceService(memory.NewMediaSourceRepository(), nil)

	// Without HYDRA_MEDIA_ROOT, Kind=file must fail
	t.Setenv("HYDRA_MEDIA_ROOT", "")
	err := srcSvc.CreateSource(ctx, &domain.MediaSource{
		SourceID: "f1", TenantID: "t1", Kind: domain.SourceKindFile, Endpoint: "clip.mp4",
	})
	if err == nil {
		t.Fatalf("expected error when HYDRA_MEDIA_ROOT is unset")
	}

	tmpDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(tmpDir, "ok.mp4"), []byte("data"), 0644)
	t.Setenv("HYDRA_MEDIA_ROOT", tmpDir)
	if err := srcSvc.CreateSource(ctx, &domain.MediaSource{
		SourceID: "f2", TenantID: "t1", Kind: domain.SourceKindFile, Endpoint: "ok.mp4",
	}); err != nil {
		t.Fatalf("expected confined file source allowed, got %v", err)
	}
}

func TestMemorySecretVaultBlockedInProductionAndErrorsSanitized(t *testing.T) {
	ctx := context.Background()
	prodVault := memory.NewMemorySecretVaultForEnv(false)
	if _, err := prodVault.Store(ctx, "t1", "admin", domain.Secret("pw")); !errors.Is(err, domain.ErrSecretVaultUnavailable) {
		t.Fatalf("expected ErrSecretVaultUnavailable in production mode, got %v", err)
	}

	disc := &fakeONVIFDiscoverer{probeErr: errors.New("auth failed for password=my-raw-password")}
	devSvc := application.NewDeviceService(memory.NewDeviceRepository(), memory.NewMediaSourceRepository(), disc, memory.NewMemorySecretVaultForEnv(true))
	_, err := devSvc.ProbeDevice(ctx, "t1", domain.ONVIFProbeRequest{IPAddress: "192.168.1.99", Password: "my-raw-password"})
	if err == nil || strings.Contains(err.Error(), "my-raw-password") {
		t.Fatalf("expected sanitized error without password, got %v", err)
	}
}
