package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"

	"hydrastream/internal/domain"
)

// AESGCMVault is an AES-256-GCM SecretVault with length-prefixed AAD, versioned key IDs,
// explicit RotateKeys, and crash-safe atomic JSON persistence (0600).
type AESGCMVault struct {
	mu       sync.RWMutex
	ring     *KeyRing
	filePath string
	entries  map[string]domain.EncryptedSecretEnvelope
}

// NewAESGCMVault opens (or creates) an AES-256-GCM vault backed by filePath (optional; if empty, encrypted in-memory).
func NewAESGCMVault(ring *KeyRing, filePath string) (*AESGCMVault, error) {
	if ring == nil {
		return nil, domain.ErrInvalidMasterKey
	}
	v := &AESGCMVault{
		ring:     ring,
		filePath: strings.TrimSpace(filePath),
		entries:  make(map[string]domain.EncryptedSecretEnvelope),
	}
	if v.filePath != "" {
		if err := v.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return v, nil
}

// ActiveKeyID returns the key version used for new encryptions and rotations.
func (v *AESGCMVault) ActiveKeyID() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.ring.ActiveKeyID
}

// Store encrypts secret explicitly using secret.Reveal() and persists the envelope atomically.
func (v *AESGCMVault) Store(_ context.Context, tenantID, username string, secret domain.Secret) (domain.CredentialRef, error) {
	if strings.TrimSpace(tenantID) == "" {
		return domain.CredentialRef{}, errors.New("tenant_id is required")
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return domain.CredentialRef{}, errors.New("failed to generate credential identifier")
	}
	credID := "cred_" + hex.EncodeToString(idBytes[:])

	v.mu.Lock()
	defer v.mu.Unlock()

	env, err := v.encryptEnvelope(tenantID, credID, username, secret.Reveal(), v.ring.ActiveKeyID)
	if err != nil {
		return domain.CredentialRef{}, err
	}
	prev, hadPrev := v.entries[credID]
	v.entries[credID] = env
	if err := v.persistLocked(); err != nil {
		if hadPrev {
			v.entries[credID] = prev
		} else {
			delete(v.entries, credID)
		}
		return domain.CredentialRef{}, err
	}
	return domain.CredentialRef{CredentialID: credID, Username: username}, nil
}

// Resolve decrypts an envelope scoped to tenantID. Never logs plaintext or echoes secrets in errors.
func (v *AESGCMVault) Resolve(_ context.Context, tenantID string, ref domain.CredentialRef) (string, domain.Secret, error) {
	if strings.TrimSpace(ref.CredentialID) == "" {
		return "", "", domain.ErrSecretNotFound
	}
	v.mu.RLock()
	env, ok := v.entries[ref.CredentialID]
	v.mu.RUnlock()
	if !ok || env.TenantID != tenantID {
		return "", "", domain.ErrSecretNotFound
	}
	plaintext, err := v.decryptEnvelope(env)
	if err != nil {
		return "", "", err
	}
	return env.Username, domain.Secret(plaintext), nil
}

// Delete removes a credential scoped to tenantID and persists atomically.
func (v *AESGCMVault) Delete(_ context.Context, tenantID, credentialID string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	env, ok := v.entries[credentialID]
	if !ok || env.TenantID != tenantID {
		return domain.ErrSecretNotFound
	}
	delete(v.entries, credentialID)
	if err := v.persistLocked(); err != nil {
		v.entries[credentialID] = env
		return err
	}
	return nil
}

// RotateKeys re-encrypts every envelope whose KeyID differs from ActiveKeyID using a fresh nonce.
// It persists atomically before swapping the in-memory map so interrupted rotations cannot corrupt state.
func (v *AESGCMVault) RotateKeys(_ context.Context) (int, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	next := make(map[string]domain.EncryptedSecretEnvelope, len(v.entries))
	rotated := 0
	for id, env := range v.entries {
		if env.KeyID == v.ring.ActiveKeyID {
			next[id] = env
			continue
		}
		pt, err := v.decryptEnvelope(env)
		if err != nil {
			return 0, err
		}
		newEnv, err := v.encryptEnvelope(env.TenantID, env.CredentialID, env.Username, pt, v.ring.ActiveKeyID)
		if err != nil {
			return 0, err
		}
		next[id] = newEnv
		rotated++
	}
	if rotated == 0 {
		return 0, nil
	}
	if err := v.persistMapLocked(next); err != nil {
		return 0, err
	}
	v.entries = next
	return rotated, nil
}

// buildAAD encodes (tenantID, credentialID, keyID) with big-endian uint32 length prefixes to prevent concatenation ambiguity.
func buildAAD(tenantID, credentialID, keyID string) []byte {
	total := 4 + len(tenantID) + 4 + len(credentialID) + 4 + len(keyID)
	buf := make([]byte, 0, total)
	appendField := func(s string) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		buf = append(buf, l[:]...)
		buf = append(buf, s...)
	}
	appendField(tenantID)
	appendField(credentialID)
	appendField(keyID)
	return buf
}

func (v *AESGCMVault) encryptEnvelope(tenantID, credID, username, plaintext, keyID string) (domain.EncryptedSecretEnvelope, error) {
	key, ok := v.ring.Keys[keyID]
	if !ok {
		return domain.EncryptedSecretEnvelope{}, domain.ErrKeyVersionNotFound
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return domain.EncryptedSecretEnvelope{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return domain.EncryptedSecretEnvelope{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return domain.EncryptedSecretEnvelope{}, err
	}
	aad := buildAAD(tenantID, credID, keyID)
	ct := gcm.Seal(nil, nonce, []byte(plaintext), aad)
	return domain.EncryptedSecretEnvelope{
		KeyID:        keyID,
		TenantID:     tenantID,
		CredentialID: credID,
		Username:     username,
		Nonce:        nonce,
		Ciphertext:   ct,
	}, nil
}

func (v *AESGCMVault) decryptEnvelope(env domain.EncryptedSecretEnvelope) (string, error) {
	key, ok := v.ring.Keys[env.KeyID]
	if !ok {
		return "", domain.ErrKeyVersionNotFound
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", domain.ErrSecretDecryptFailed
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", domain.ErrSecretDecryptFailed
	}
	aad := buildAAD(env.TenantID, env.CredentialID, env.KeyID)
	pt, err := gcm.Open(nil, env.Nonce, env.Ciphertext, aad)
	if err != nil {
		return "", domain.ErrSecretDecryptFailed
	}
	return string(pt), nil
}

func (v *AESGCMVault) load() error {
	data, err := os.ReadFile(v.filePath)
	if err != nil {
		return err
	}
	var list []domain.EncryptedSecretEnvelope
	if err := json.Unmarshal(data, &list); err != nil {
		return domain.ErrSecretDecryptFailed
	}
	for _, env := range list {
		v.entries[env.CredentialID] = env
	}
	return nil
}

func (v *AESGCMVault) persistLocked() error {
	return v.persistMapLocked(v.entries)
}

func (v *AESGCMVault) persistMapLocked(entries map[string]domain.EncryptedSecretEnvelope) error {
	if v.filePath == "" {
		return nil
	}
	list := make([]domain.EncryptedSecretEnvelope, 0, len(entries))
	for _, env := range entries {
		list = append(list, env)
	}
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(v.filePath, raw)
}
