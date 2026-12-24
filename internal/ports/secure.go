package ports

import (
	"context"

	"hydrastream/internal/domain"
)

// SecretVault is the sole component authorized to store and resolve device/source credentials.
// Callers pass only opaque domain.CredentialRef handles across domain, application, and HTTP boundaries.
type SecretVault interface {
	Store(ctx context.Context, tenantID, username string, secret domain.Secret) (domain.CredentialRef, error)
	Resolve(ctx context.Context, tenantID string, ref domain.CredentialRef) (username string, secret domain.Secret, err error)
	Delete(ctx context.Context, tenantID, credentialID string) error
}

// KeyRotator allows re-encrypting stored envelopes under the active master key version.
type KeyRotator interface {
	RotateKeys(ctx context.Context) (rotatedCount int, err error)
	ActiveKeyID() string
}
