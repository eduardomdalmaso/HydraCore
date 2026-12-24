package netguard

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"testing"

	"hydrastream/internal/domain"
)

func TestCheckAddrBlocksDangerousTargetsEvenWithZeroZeroCIDR(t *testing.T) {
	p := Policy{
		ExtraPrefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
	}
	alwaysDenied := []string{
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"0.0.0.0",
		"255.255.255.255",
		"169.254.169.254",
		"169.254.10.20",
		"fe80::1",
		"224.0.0.1",
	}
	for _, ip := range alwaysDenied {
		if err := p.CheckAddr(netip.MustParseAddr(ip)); !errors.Is(err, domain.ErrProbeTargetBlocked) {
			t.Errorf("expected %s to remain blocked even with 0.0.0.0/0, got %v", ip, err)
		}
	}
}

func TestDefaultPolicyAllowsRFC1918AndDeniesPublicAndULA(t *testing.T) {
	p := MustDefaultPolicy()
	for _, ip := range []string{"10.0.0.1", "172.16.0.1", "192.168.1.10"} {
		if err := p.CheckAddr(netip.MustParseAddr(ip)); err != nil {
			t.Errorf("expected RFC 1918 %s allowed, got %v", ip, err)
		}
	}
	for _, ip := range []string{"8.8.8.8", "fc00::1"} {
		if err := p.CheckAddr(netip.MustParseAddr(ip)); !errors.Is(err, domain.ErrProbeTargetBlocked) {
			t.Errorf("expected %s blocked, got %v", ip, err)
		}
	}
	t.Setenv("ONVIF_ALLOW_CIDRS", "bad-cidr")
	if _, err := DefaultPolicy(); err == nil {
		t.Fatalf("expected error on malformed ONVIF_ALLOW_CIDRS")
	}
	// Resolve empty host denied
	if _, err := p.ResolveAndValidate(context.Background(), ""); !errors.Is(err, domain.ErrProbeTargetBlocked) {
		t.Fatalf("expected empty host blocked, got %v", err)
	}
}

func TestReadLimitedRejectsOversizedPayload(t *testing.T) {
	data, err := ReadLimited(bytes.NewReader([]byte("hello")), 5)
	if err != nil || string(data) != "hello" {
		t.Fatalf("expected exact fit read, got %q err=%v", string(data), err)
	}
	if _, err := ReadLimited(bytes.NewReader([]byte("hello!")), 5); !errors.Is(err, domain.ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}
}
