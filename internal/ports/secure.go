package ports

import (
	"context"

	"hydrastream/internal/domain"
)

// SecretVault is the sole component authorized to store and resolve device/source credentials.
// Callers pass only opaque domain.CredentialRef handles across domain, application, and HTTP boundaries.
type SecretVault interface {
	Store(ctx context.Context, tenantID, username, secret string) (domain.CredentialRef, error)
	Resolve(ctx context.Context, tenantID string, ref domain.CredentialRef) (username, secret string, err error)
	Delete(ctx context.Context, tenantID, credentialID string) error
}
