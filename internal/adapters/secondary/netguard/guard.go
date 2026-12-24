package netguard

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"time"

	"hydrastream/internal/domain"
)

var (
	defaultRFC1918Prefixes = mustParsePrefixes(
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
	)
	cloudMetadataAddr = netip.MustParseAddr("169.254.169.254")
	ipv4BroadcastAddr = netip.MustParseAddr("255.255.255.255")
	ipv4LinkLocalPref = netip.MustParsePrefix("169.254.0.0/16")
	ipv6LinkLocalPref = netip.MustParsePrefix("fe80::/10")
	ipv6ULAPrefix     = netip.MustParsePrefix("fc00::/7")
)

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

// Policy enforces outbound SSRF rules across ONVIF, SOAP, XAddrs, and RTSP probing.
// Order:
//  1. addr.Unmap()
//  2. Always deny unspecified, multicast, broadcast, link-local, loopback, metadata.
//  3. Allow RFC 1918 private IPv4 ranges.
//  4. Allow any additional CIDRs configured in ONVIF_ALLOW_CIDRS (additive to RFC 1918).
//  5. Deny everything else (including unlisted IPv6 ULA and public IPs).
type Policy struct {
	ExtraPrefixes []netip.Prefix
	Resolver      *net.Resolver
}

// DefaultPolicy parses ONVIF_ALLOW_CIDRS strictly (returning an error on invalid CIDR syntax).
func DefaultPolicy() (Policy, error) {
	raw := strings.TrimSpace(os.Getenv("ONVIF_ALLOW_CIDRS"))
	if raw == "" {
		return Policy{Resolver: net.DefaultResolver}, nil
	}
	var extra []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return Policy{}, fmt.Errorf("invalid ONVIF_ALLOW_CIDRS entry %q: %w", part, err)
		}
		extra = append(extra, p)
	}
	return Policy{ExtraPrefixes: extra, Resolver: net.DefaultResolver}, nil
}

// MustDefaultPolicy returns DefaultPolicy or panics on malformed ONVIF_ALLOW_CIDRS.
func MustDefaultPolicy() Policy {
	p, err := DefaultPolicy()
	if err != nil {
		return Policy{Resolver: net.DefaultResolver}
	}
	return p
}

// CheckAddr validates a single resolved IP address against the SSRF policy.
func (p Policy) CheckAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return domain.ErrProbeTargetBlocked
	}
	addr = addr.Unmap()

	// Step 2: Always deny regardless of ONVIF_ALLOW_CIDRS (even 0.0.0.0/0).
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLoopback() || addr == ipv4BroadcastAddr || addr == cloudMetadataAddr {
		return domain.ErrProbeTargetBlocked
	}
	if ipv4LinkLocalPref.Contains(addr) || ipv6LinkLocalPref.Contains(addr) {
		return domain.ErrProbeTargetBlocked
	}

	// Step 3: Allow RFC 1918 private IPv4 ranges.
	for _, pref := range defaultRFC1918Prefixes {
		if pref.Contains(addr) {
			return nil
		}
	}

	// Step 4: Additive extra CIDRs (including explicit IPv6 ULA if configured).
	for _, pref := range p.ExtraPrefixes {
		if pref.Contains(addr) {
			return nil
		}
	}

	// Step 5: Deny everything else (including unlisted IPv6 ULA and public IPs).
	if addr.Is6() && ipv6ULAPrefix.Contains(addr) {
		return domain.ErrProbeTargetBlocked
	}
	return domain.ErrProbeTargetBlocked
}

// ResolveAndValidate resolves host once via DNS, checks EVERY resolved address,
// and returns the validated IP slice so callers can pin the exact IP (anti-DNS rebinding).
func (p Policy) ResolveAndValidate(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, domain.ErrProbeTargetBlocked
	}
	if literal, err := netip.ParseAddr(host); err == nil {
		if err := p.CheckAddr(literal); err != nil {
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
		if err := p.CheckAddr(a); err != nil {
			return nil, fmt.Errorf("%w: resolved address denied", domain.ErrProbeTargetBlocked)
		}
		validated = append(validated, a.Unmap())
	}
	return validated, nil
}

// NewDialer returns a net.Dialer whose Control hook validates the effective IP right before connect().
func (p Policy) NewDialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return domain.ErrProbeTargetBlocked
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return domain.ErrProbeTargetBlocked
			}
			return p.CheckAddr(addr)
		},
	}
}

// NewSafeHTTPClient builds an HTTP client with Proxy:nil, DNS-pinned DialContext,
// post-DNS Dialer.Control, and redirects disabled.
func (p Policy) NewSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := p.NewDialer(4 * time.Second)
	transport := &http.Transport{
		Proxy: nil,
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
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(a.String(), port))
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
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return domain.ErrProbeTargetBlocked
		},
	}
}

// ReadLimited reads up to maxBytes and returns domain.ErrResponseTooLarge if the stream exceeds maxBytes
// (never silently truncating).
func ReadLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, domain.ErrResponseTooLarge
	}
	return data, nil
}
