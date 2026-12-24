package netguard

import (
	"errors"
	"testing"
)

func TestValidateServiceBindPolicy(t *testing.T) {
	// Default empty -> 127.0.0.1
	addr, loop, err := ValidateServiceBind("", 8554, false)
	if err != nil || !loop || addr != "127.0.0.1:8554" {
		t.Fatalf("expected default 127.0.0.1:8554 loopback, got %q loop=%v err=%v", addr, loop, err)
	}

	// IPv6 loopback and IPv4-mapped loopback allowed without auth
	for _, h := range []string{"::1", "::ffff:127.0.0.1", "localhost"} {
		if _, loop, err := ValidateServiceBind(h, 8554, false); err != nil || !loop {
			t.Errorf("expected loopback %q allowed without auth, got loop=%v err=%v", h, loop, err)
		}
	}

	// Non-loopback without auth must fail closed
	for _, h := range []string{"0.0.0.0", "::", "192.168.1.10"} {
		if _, _, err := ValidateServiceBind(h, 8554, false); !errors.Is(err, ErrInsecureExternalBind) {
			t.Errorf("expected ErrInsecureExternalBind for %q without auth, got %v", h, err)
		}
	}

	// Non-loopback with auth succeeds
	if addr, loop, err := ValidateServiceBind("0.0.0.0", 8554, true); err != nil || loop || addr != "0.0.0.0:8554" {
		t.Fatalf("expected 0.0.0.0:8554 allowed with auth, got %q loop=%v err=%v", addr, loop, err)
	}

	// Invalid IP rejected (no silent fallback)
	if _, _, err := ValidateServiceBind("not-an-ip", 8554, true); err == nil {
		t.Fatalf("expected invalid bind address error")
	}
}
