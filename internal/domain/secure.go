package domain

import (
	"errors"
	"net/url"
	"strings"
)

// Domain errors for HydraSecure contracts, HydraDevice policies, and MediaSource lifecycle.
var (
	ErrSecretNotFound            = errors.New("credential secret not found")
	ErrSecretVaultUnavailable    = errors.New("persistent secret vault required in production mode")
	ErrProbeTargetBlocked        = errors.New("probe target blocked by SSRF policy")
	ErrDeviceHasDependentSources = errors.New("device has dependent media sources")
	ErrDeviceNotFound            = errors.New("device not found")
	ErrMediaSourceNotFound       = errors.New("media source not found")
)

// CredentialRef is an opaque reference to a secret stored in SecretVault.
// It never carries plaintext passwords or tokens.
type CredentialRef struct {
	CredentialID string `json:"credential_id"`
	Username     string `json:"username,omitempty"`
}

// RedactURLCredentials masks embedded userinfo (user:pass@) in URLs before logging or returning over APIs.
func RedactURLCredentials(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.User == nil {
		return trimmed
	}
	u.User = url.User("***")
	return strings.ReplaceAll(u.String(), "%2A%2A%2A", "***")
}

// HasEmbeddedCredentials reports whether rawURL includes userinfo credentials (user@ or user:pass@).
func HasEmbeddedCredentials(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	return u.User != nil
}
