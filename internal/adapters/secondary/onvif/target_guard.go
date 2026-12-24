package onvif

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"hydrastream/internal/domain"
)

var (
	defaultRFC1918Prefixes = mustParsePrefixes(
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
	)
	ipv6ULAPrefix      = netip.MustParsePrefix("fc00::/7")
	cloudMetadataAddr  = netip.MustParseAddr("169.254.169.254")
	ipv6LinkLocalPref  = netip.MustParsePrefix("fe80::/10")
	ipv4LinkLocalPref  = netip.MustParsePrefix("169.254.0.0/16")
)

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// TargetPolicy validates outbound ONVIF probe/SOAP addresses against SSRF rules.
// By default it allows only RFC 1918 IPv4 LAN ranges; loopback, metadata, link-local,
// IPv6 ULA, and public IPs are blocked unless explicitly permitted via ONVIF_ALLOW_CIDRS.
type TargetPolicy struct {
	AllowedPrefixes []netip.Prefix
	AllowIPv6ULA    bool
	Resolver        *net.Resolver
}

// DefaultTargetPolicy loads ONVIF_ALLOW_CIDRS (comma-separated CIDRs) or falls back to RFC 1918.
func DefaultTargetPolicy() TargetPolicy {
	raw := strings.TrimSpace(os.Getenv("ONVIF_ALLOW_CIDRS"))
	if raw == "" {
		return TargetPolicy{
			AllowedPrefixes: defaultRFC1918Prefixes,
			AllowIPv6ULA:    false,
			Resolver:        net.DefaultResolver,
		}
	}
	var prefixes []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err == nil {
			prefixes = append(prefixes, p)
		}
	}
	if len(prefixes) == 0 {
		prefixes = defaultRFC1918Prefixes
	}
	return TargetPolicy{
		AllowedPrefixes: prefixes,
		AllowIPv6ULA:    false,
		Resolver:        net.DefaultResolver,
	}
}

// ValidateIP checks a single netip.Addr (unmapping IPv4-mapped IPv6 first).
func (p TargetPolicy) ValidateIP(addr netip.Addr) error {
	if !addr.IsValid() {
		return domain.ErrProbeTargetBlocked
	}
	addr = addr.Unmap()

	// Always block special/dangerous targets regardless of CIDR configuration.
	if addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() || addr == cloudMetadataAddr {
		return domain.ErrProbeTargetBlocked
	}
	if ipv4LinkLocalPref.Contains(addr) || ipv6LinkLocalPref.Contains(addr) {
		return domain.ErrProbeTargetBlocked
	}
	if addr.Is6() && ipv6ULAPrefix.Contains(addr) {
		if p.AllowIPv6ULA {
			return nil
		}
		for _, pref := range p.AllowedPrefixes {
			if pref.Contains(addr) {
				return nil
			}
		}
		return domain.ErrProbeTargetBlocked
	}

	for _, pref := range p.AllowedPrefixes {
		if pref.Contains(addr) {
			return nil
		}
	}
	return domain.ErrProbeTargetBlocked
}

// ResolveAndValidate resolves host via DNS once, validates EVERY resolved IP against the policy,
// and returns the validated addresses so the caller can pin the dial without a second DNS lookup.
func (p TargetPolicy) ResolveAndValidate(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, domain.ErrProbeTargetBlocked
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		if err := p.ValidateIP(literal); err != nil {
			return nil, fmt.Errorf("%w: %s", err, literal)
		}
		return []netip.Addr{literal.Unmap()}, nil
	}

	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addrs, err := resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("%w: host resolution failed", domain.ErrProbeTargetBlocked)
	}
	validated := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if err := p.ValidateIP(a); err != nil {
			return nil, fmt.Errorf("%w: resolved address denied", err)
		}
		validated = append(validated, a.Unmap())
	}
	return validated, nil
}

// NewSafeHTTPClient builds an HTTP client that:
// 1) resolves DNS once and validates every returned IP before dialing,
// 2) dials the pinned IP directly (preventing DNS rebinding / double resolution),
// 3) rejects redirects to unauthorized destinations.
func (p TargetPolicy) NewSafeHTTPClient(timeout time.Duration) *http.Client {
	baseDialer := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid address", domain.ErrProbeTargetBlocked)
			}
			addrs, err := p.ResolveAndValidate(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, a := range addrs {
				pinned := net.JoinHostPort(a.String(), port)
				conn, dialErr := baseDialer.DialContext(ctx, network, pinned)
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return domain.ErrProbeTargetBlocked
			}
			if req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
				return domain.ErrProbeTargetBlocked
			}
			if _, err := p.ResolveAndValidate(req.Context(), req.URL.Hostname()); err != nil {
				return err
			}
			return nil
		},
	}
}
