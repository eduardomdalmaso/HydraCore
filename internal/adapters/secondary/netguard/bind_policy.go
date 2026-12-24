package netguard

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ErrInsecureExternalBind is returned when a service attempts to bind a non-loopback address without auth.
var ErrInsecureExternalBind = errors.New("refusing to bind non-loopback address without authentication configured")

// ValidateServiceBind applies the shared HydraCore bind policy:
//   - Empty bindHost defaults to 127.0.0.1.
//   - Strict IP parsing (supports IPv4, IPv6 ::1, wildcards 0.0.0.0/::, IPv4-mapped IPv6 via Unmap).
//   - Any non-loopback bind requires hasAuth == true; otherwise returns ErrInsecureExternalBind.
func ValidateServiceBind(bindHost string, port int, hasAuth bool) (listenAddr string, isLoopback bool, err error) {
	if port < 0 || port > 65535 {
		return "", false, fmt.Errorf("invalid port %d", port)
	}
	host := strings.TrimSpace(bindHost)
	if host == "" || strings.EqualFold(host, "localhost") {
		host = "127.0.0.1"
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "", false, fmt.Errorf("invalid bind address %q: %w", bindHost, err)
	}
	addr = addr.Unmap()
	loopback := addr.IsLoopback()
	if !loopback && !hasAuth {
		return "", false, fmt.Errorf("%w: %s:%d", ErrInsecureExternalBind, addr.String(), port)
	}
	return net.JoinHostPort(addr.String(), strconv.Itoa(port)), loopback, nil
}
