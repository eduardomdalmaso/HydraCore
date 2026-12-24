package onvif

import (
	"context"
	"net/http"
	"net/netip"
	"time"

	"hydrastream/internal/adapters/secondary/netguard"
)

// TargetPolicy aliases the shared netguard.Policy so existing callers remain compatible.
type TargetPolicy struct {
	policy netguard.Policy
}

// DefaultTargetPolicy loads the shared netguard default policy.
func DefaultTargetPolicy() TargetPolicy {
	return TargetPolicy{policy: netguard.MustDefaultPolicy()}
}

// ValidateIP validates a single resolved IP address against the shared netguard policy.
func (p TargetPolicy) ValidateIP(addr netip.Addr) error {
	return p.policy.CheckAddr(addr)
}

// ResolveAndValidate resolves host once and validates every returned address.
func (p TargetPolicy) ResolveAndValidate(ctx context.Context, host string) ([]netip.Addr, error) {
	return p.policy.ResolveAndValidate(ctx, host)
}

// NewSafeHTTPClient builds a DNS-pinned HTTP client with Proxy:nil and redirects disabled.
func (p TargetPolicy) NewSafeHTTPClient(timeout time.Duration) *http.Client {
	return p.policy.NewSafeHTTPClient(timeout)
}
