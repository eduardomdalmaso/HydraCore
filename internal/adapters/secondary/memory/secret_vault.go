package memory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"sync"

	"hydrastream/internal/domain"
)

type secretEntry struct {
	tenantID string
	username string
	secret   domain.Secret
}

// MemorySecretVault is a Phase-1 DEVELOPMENT-ONLY in-memory implementation of ports.SecretVault.
// It provides NO encryption at rest and MUST NOT be used in production deployments.
// When HYDRA_ENV, APP_ENV, or GO_ENV is "production", Store returns domain.ErrSecretVaultUnavailable.
type MemorySecretVault struct {
	mu      sync.RWMutex
	entries map[string]secretEntry
	devMode bool
}

// NewMemorySecretVault constructs a MemorySecretVault honoring the current environment mode.
func NewMemorySecretVault() *MemorySecretVault {
	return &MemorySecretVault{
		entries: make(map[string]secretEntry),
		devMode: !isProductionEnv(),
	}
}

// NewMemorySecretVaultForEnv constructs a MemorySecretVault with an explicit devMode flag (useful for tests).
func NewMemorySecretVaultForEnv(devMode bool) *MemorySecretVault {
	return &MemorySecretVault{
		entries: make(map[string]secretEntry),
		devMode: devMode,
	}
}

func isProductionEnv() bool {
	for _, k := range []string{"HYDRA_ENV", "APP_ENV", "GO_ENV"} {
		if strings.EqualFold(strings.TrimSpace(os.Getenv(k)), "production") {
			return true
		}
	}
	return false
}

// Store saves credentials in memory (dev mode only) and returns an opaque CredentialRef.
func (v *MemorySecretVault) Store(_ context.Context, tenantID, username string, secret domain.Secret) (domain.CredentialRef, error) {
	if !v.devMode {
		return domain.CredentialRef{}, domain.ErrSecretVaultUnavailable
	}
	if strings.TrimSpace(tenantID) == "" {
		return domain.CredentialRef{}, errors.New("tenant_id is required")
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return domain.CredentialRef{}, errors.New("failed to generate credential identifier")
	}
	id := "cred_" + hex.EncodeToString(raw[:])

	v.mu.Lock()
	v.entries[id] = secretEntry{
		tenantID: tenantID,
		username: username,
		secret:   secret,
	}
	v.mu.Unlock()

	return domain.CredentialRef{
		CredentialID: id,
		Username:     username,
	}, nil
}

// Resolve retrieves username and secret for a given tenant and opaque CredentialRef.
// Never logs resolved values or echoes secrets in error messages.
func (v *MemorySecretVault) Resolve(_ context.Context, tenantID string, ref domain.CredentialRef) (string, domain.Secret, error) {
	if strings.TrimSpace(ref.CredentialID) == "" {
		return "", "", domain.ErrSecretNotFound
	}
	v.mu.RLock()
	entry, ok := v.entries[ref.CredentialID]
	v.mu.RUnlock()
	if !ok || entry.tenantID != tenantID {
		return "", "", domain.ErrSecretNotFound
	}
	return entry.username, entry.secret, nil
}

// Delete removes a stored credential scoped to tenantID.
func (v *MemorySecretVault) Delete(_ context.Context, tenantID, credentialID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	entry, ok := v.entries[credentialID]
	if !ok || entry.tenantID != tenantID {
		return domain.ErrSecretNotFound
	}
	delete(v.entries, credentialID)
	return nil
}
