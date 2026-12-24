package domain

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Domain errors for HydraSecure contracts, HydraDevice policies, netguard, and MediaSource lifecycle.
var (
	ErrSecretNotFound            = errors.New("credential secret not found")
	ErrSecretVaultUnavailable    = errors.New("persistent secret vault required in production mode")
	ErrProbeTargetBlocked        = errors.New("probe target blocked by SSRF policy")
	ErrDeviceHasDependentSources = errors.New("device has dependent media sources")
	ErrDeviceNotFound            = errors.New("device not found")
	ErrMediaSourceNotFound       = errors.New("media source not found")
	ErrAlreadyExists             = errors.New("resource already exists")
	ErrProfileNotFound           = errors.New("profile not found")
	ErrInvalidDevice             = errors.New("invalid device")
	ErrInvalidSource             = errors.New("invalid media source")
	ErrEndpointHasCredentials    = errors.New("endpoint must not contain embedded credentials")
	ErrLegacySourceReadOnly      = errors.New("legacy stream source is read-only; delete via /api/v1/streams")
	ErrUnsupportedForDeviceKind   = errors.New("operation not supported for this device kind")
	ErrDeviceAuthFailed           = errors.New("device authentication failed")
	ErrResponseTooLarge           = errors.New("remote response exceeds maximum allowed size")
	ErrInvalidMasterKey           = errors.New("invalid or missing master key")
	ErrKeyVersionNotFound         = errors.New("encryption key version not found")
	ErrInsecureKeyFilePermissions = errors.New("master key file permissions must be 0600")
	ErrSecretDecryptFailed        = errors.New("failed to decrypt credential secret")
)

// EncryptedSecretEnvelope is the persisted representation of a secret encrypted with AES-256-GCM.
// Plaintext secrets are never written to disk; AAD binds tenantID, credentialID, and keyID with length prefixes.
type EncryptedSecretEnvelope struct {
	KeyID        string `json:"key_id"`
	TenantID     string `json:"tenant_id"`
	CredentialID string `json:"credential_id"`
	Username     string `json:"username,omitempty"`
	Nonce        []byte `json:"nonce"`
	Ciphertext   []byte `json:"ciphertext"`
}

// CredentialRef is an opaque reference to a secret stored in SecretVault.
// It never carries plaintext passwords or tokens.
type CredentialRef struct {
	CredentialID string `json:"credential_id"`
	Username     string `json:"-"`
}

// Secret wraps a sensitive credential value so accidental formatting or JSON marshaling masks it.
// Only trusted vault/adapter boundaries should call Reveal().
type Secret string

func (Secret) String() string               { return "***" }
func (Secret) GoString() string             { return "***" }
func (Secret) MarshalJSON() ([]byte, error) { return []byte(`"***"`), nil }
func (s Secret) Reveal() string             { return string(s) }

var (
	sensitiveQueryKeys = map[string]struct{}{
		"user": {}, "username": {}, "usr": {},
		"password": {}, "passwd": {}, "pwd": {}, "pass": {},
		"token": {}, "auth": {}, "key": {},
	}
	pathCredsRegex = regexp.MustCompile(`(?i)/(user|username|usr)=([^/_]+)[_&](password|passwd|pwd|pass)=([^/_]+)`)
)

// RedactURLCredentials masks userinfo, sensitive query params, path-embedded credentials,
// and RTMP stream keys for logs and API responses. Malformed URLs return "[redacted]".
func RedactURLCredentials(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "[redacted]"
	}
	if u.User != nil {
		u.User = url.User("***")
	}
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			if _, sensitive := sensitiveQueryKeys[strings.ToLower(k)]; sensitive {
				q.Set(k, "***")
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	if pathCredsRegex.MatchString(u.Path) {
		u.Path = pathCredsRegex.ReplaceAllString(u.Path, "/$1=***_$3=***")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "rtmp" || scheme == "rtmps" {
		parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		if len(parts) >= 2 && parts[len(parts)-1] != "" {
			parts[len(parts)-1] = "***"
			u.Path = "/" + strings.Join(parts, "/")
		}
	}
	out := u.String()
	out = strings.ReplaceAll(out, "%2A%2A%2A", "***")
	return out
}

// HasEmbeddedCredentials reports whether rawURL includes userinfo, sensitive query params,
// or path-embedded credentials (/user=..._password=...).
func HasEmbeddedCredentials(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return true
	}
	if u.User != nil {
		return true
	}
	if u.RawQuery != "" {
		for k := range u.Query() {
			if _, sensitive := sensitiveQueryKeys[strings.ToLower(k)]; sensitive {
				return true
			}
		}
	}
	return pathCredsRegex.MatchString(u.Path)
}

// StripUserInfo removes userinfo credentials from a camera-returned URI.
func StripUserInfo(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", err
	}
	u.User = nil
	return u.String(), nil
}
