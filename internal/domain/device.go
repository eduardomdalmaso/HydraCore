package domain

import (
	"strings"
	"time"
)

// DeviceKind distinguishes managed ONVIF cameras from manually registered devices.
type DeviceKind string

const (
	DeviceKindONVIF  DeviceKind = "onvif"
	DeviceKindManual DeviceKind = "manual"
)

// DeviceCapabilities describes features exposed by a managed device.
type DeviceCapabilities struct {
	HasPTZ     bool `json:"has_ptz"`
	HasEvents  bool `json:"has_events"`
	HasAudio   bool `json:"has_audio"`
	HasImaging bool `json:"has_imaging"`
}

// DeviceProfile describes a media profile exposed by a device.
// StreamURI is intentionally omitted so potentially credentialed URIs are never persisted on the profile;
// adapters resolve the effective URI on demand via ResolveStreamURI using CredentialRef.
type DeviceProfile struct {
	Token            string  `json:"token"`
	Name             string  `json:"name"`
	Encoding         string  `json:"encoding"`
	Width            int     `json:"width"`
	Height           int     `json:"height"`
	FPS              float64 `json:"fps"`
	IsSubstream      bool    `json:"is_substream,omitempty"`
	AudioEncoding    string  `json:"audio_encoding,omitempty"`
	AudioBitrateKbps int     `json:"audio_bitrate_kbps,omitempty"`
	AudioSampleRate  int     `json:"audio_sample_rate,omitempty"`
}

// Device represents a managed camera or encoder controlled by HydraDevice.
// It stores only an opaque CredentialRef — never plaintext credentials.
type Device struct {
	DeviceID        string             `json:"device_id"`
	TenantID        string             `json:"tenant_id"`
	Kind            DeviceKind         `json:"kind"`
	Name            string             `json:"name,omitempty"`
	Manufacturer    string             `json:"manufacturer,omitempty"`
	Model           string             `json:"model,omitempty"`
	FirmwareVersion string             `json:"firmware_version,omitempty"`
	SerialNumber    string             `json:"serial_number,omitempty"`
	HardwareID      string             `json:"hardware_id,omitempty"`
	IPAddress       string             `json:"ip_address,omitempty"`
	Port            int                `json:"port,omitempty"`
	XAddr           string             `json:"xaddr,omitempty"`
	CredentialRef   *CredentialRef     `json:"credential_ref,omitempty"`
	SnapshotURI     string             `json:"snapshot_uri,omitempty"`
	Capabilities    DeviceCapabilities `json:"capabilities"`
	Profiles        []DeviceProfile    `json:"profiles,omitempty"`
	DiscoveredAt    time.Time          `json:"discovered_at,omitempty"`
	UpdatedAt       time.Time          `json:"updated_at,omitempty"`
}

// Validate checks domain invariants for a managed Device.
func (d *Device) Validate() error {
	if strings.TrimSpace(d.DeviceID) == "" {
		return ErrInvalidDevice
	}
	if strings.TrimSpace(d.TenantID) == "" {
		return ErrInvalidDevice
	}
	if d.Kind == "" {
		d.Kind = DeviceKindONVIF
	}
	if d.Kind != DeviceKindONVIF && d.Kind != DeviceKindManual {
		return ErrInvalidDevice
	}
	if d.Kind == DeviceKindONVIF {
		if strings.TrimSpace(d.XAddr) == "" {
			return ErrInvalidDevice
		}
		if HasEmbeddedCredentials(d.XAddr) {
			return ErrEndpointHasCredentials
		}
	}
	seenTokens := make(map[string]struct{}, len(d.Profiles))
	for _, p := range d.Profiles {
		if strings.TrimSpace(p.Token) == "" {
			return ErrInvalidDevice
		}
		if _, dup := seenTokens[p.Token]; dup {
			return ErrInvalidDevice
		}
		seenTokens[p.Token] = struct{}{}
	}
	if d.SnapshotURI != "" {
		d.SnapshotURI = RedactURLCredentials(d.SnapshotURI)
	}
	return nil
}

// DeviceFromONVIF converts a legacy ONVIFDevice discovery record into a managed Device
// without persisting profile StreamURIs or credentials.
func DeviceFromONVIF(dev *ONVIFDevice, tenantID string) *Device {
	if dev == nil {
		return nil
	}
	now := time.Now().UTC()
	profiles := make([]DeviceProfile, 0, len(dev.Profiles))
	for i, p := range dev.Profiles {
		profiles = append(profiles, DeviceProfile{
			Token:       p.Token,
			Name:        p.Name,
			Encoding:    p.Encoding,
			Width:       p.Width,
			Height:      p.Height,
			FPS:         float64(p.FPS),
			IsSubstream: i > 0,
		})
	}
	disc := dev.DiscoveredAt
	if disc.IsZero() {
		disc = now
	}
	return &Device{
		DeviceID:        dev.DeviceID,
		TenantID:        tenantID,
		Kind:            DeviceKindONVIF,
		Name:            dev.Name,
		Manufacturer:    dev.Manufacturer,
		Model:           dev.Model,
		FirmwareVersion: dev.FirmwareVersion,
		SerialNumber:    dev.SerialNumber,
		HardwareID:      dev.HardwareID,
		IPAddress:       dev.IPAddress,
		Port:            dev.Port,
		XAddr:           dev.XAddr,
		SnapshotURI:     RedactURLCredentials(dev.SnapshotURL),
		Profiles:        profiles,
		DiscoveredAt:    disc,
		UpdatedAt:       now,
	}
}
