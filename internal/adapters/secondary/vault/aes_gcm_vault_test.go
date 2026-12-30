package vault

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"hydrastream/internal/domain"
)

func genKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestAESGCMVaultRoundTripPersistenceAndNoPlaintext(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vaultFile := filepath.Join(dir, "vault.json")
	ring, err := NewKeyRing("v1", map[string][]byte{"v1": genKey(t)})
	if err != nil {
		t.Fatal(err)
	}

	v1, err := NewAESGCMVault(ring, vaultFile)
	if err != nil {
		t.Fatal(err)
	}
	secretVal := domain.Secret("super-camera-password-999")
	ref, err := v1.Store(ctx, "tenant-a", "admin", secretVal)
	if err != nil {
		t.Fatalf("Store failed: %v", err)
	}

	// Verify file exists with 0600 and contains zero plaintext secret
	fi, err := os.Stat(vaultFile)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("vault file permissions too open: %o", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(vaultFile)
	if strings.Contains(string(raw), "super-camera-password-999") || strings.Contains(string(raw), "***") {
		t.Fatalf("vault file leaked plaintext or masked placeholder: %s", string(raw))
	}

	// Reopen vault from disk (simulates restart) and Resolve exact secret via Reveal()
	v2, err := NewAESGCMVault(ring, vaultFile)
	if err != nil {
		t.Fatal(err)
	}
	user, got, err := v2.Resolve(ctx, "tenant-a", ref)
	if err != nil || user != "admin" || got.Reveal() != "super-camera-password-999" {
		t.Fatalf("round-trip failed: user=%q got=%q err=%v", user, got.Reveal(), err)
	}

	// Cross-tenant resolve denied
	if _, _, err := v2.Resolve(ctx, "tenant-b", ref); !errors.Is(err, domain.ErrSecretNotFound) {
		t.Fatalf("expected ErrSecretNotFound for wrong tenant, got %v", err)
	}
}

func TestAESGCMVaultTamperAndAADMismatch(t *testing.T) {
	ctx := context.Background()
	vaultFile := filepath.Join(t.TempDir(), "vault.json")
	ring, _ := NewKeyRing("v1", map[string][]byte{"v1": genKey(t)})
	v, _ := NewAESGCMVault(ring, vaultFile)
	ref, err := v.Store(ctx, "tenant-a", "admin", domain.Secret("pw"))
	if err != nil {
		t.Fatal(err)
	}

	// Tamper ciphertext on disk
	raw, _ := os.ReadFile(vaultFile)
	var list []domain.EncryptedSecretEnvelope
	_ = json.Unmarshal(raw, &list)
	list[0].Ciphertext[0] ^= 0xFF
	tampered, _ := json.Marshal(list)
	_ = os.WriteFile(vaultFile, tampered, 0o600)

	vReload, _ := NewAESGCMVault(ring, vaultFile)
	if _, _, err := vReload.Resolve(ctx, "tenant-a", ref); !errors.Is(err, domain.ErrSecretDecryptFailed) {
		t.Fatalf("expected ErrSecretDecryptFailed on tampered ciphertext, got %v", err)
	}

	// Tamper AAD (tenant_id swap)
	v2, _ := NewAESGCMVault(ring, "")
	ref2, _ := v2.Store(ctx, "tenant-a", "admin", domain.Secret("pw2"))
	env := v2.entries[ref2.CredentialID]
	env.TenantID = "tenant-b"
	v2.entries[ref2.CredentialID] = env
	if _, _, err := v2.Resolve(ctx, "tenant-b", ref2); !errors.Is(err, domain.ErrSecretDecryptFailed) {
		t.Fatalf("expected ErrSecretDecryptFailed on AAD tenant mismatch, got %v", err)
	}
}

func TestAESGCMVaultKeyRotationAndMissingKeyVersion(t *testing.T) {
	ctx := context.Background()
	vaultFile := filepath.Join(t.TempDir(), "vault.json")
	k1, k2 := genKey(t), genKey(t)

	ring1, _ := NewKeyRing("v1", map[string][]byte{"v1": k1})
	v1, _ := NewAESGCMVault(ring1, vaultFile)
	ref, _ := v1.Store(ctx, "t1", "admin", domain.Secret("rotate-me"))

	// Without v1 in keyring, v2 cannot decrypt -> ErrKeyVersionNotFound
	ringOnlyV2, _ := NewKeyRing("v2", map[string][]byte{"v2": k2})
	vNoOld, _ := NewAESGCMVault(ringOnlyV2, vaultFile)
	if _, _, err := vNoOld.Resolve(ctx, "t1", ref); !errors.Is(err, domain.ErrKeyVersionNotFound) {
		t.Fatalf("expected ErrKeyVersionNotFound, got %v", err)
	}

	// With both keys, rotate v1 -> v2 atomically
	ringBoth, _ := NewKeyRing("v2", map[string][]byte{"v1": k1, "v2": k2})
	vRot, _ := NewAESGCMVault(ringBoth, vaultFile)
	n, err := vRot.RotateKeys(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 rotated entry, got n=%d err=%v", n, err)
	}

	// After rotation, vault opens with ONLY v2
	vFinal, _ := NewAESGCMVault(ringOnlyV2, vaultFile)
	_, got, err := vFinal.Resolve(ctx, "t1", ref)
	if err != nil || got.Reveal() != "rotate-me" {
		t.Fatalf("expected secret readable with v2 only, got %q err=%v", got.Reveal(), err)
	}
}

func TestLoadKeyRingValidationAndPermissions(t *testing.T) {
	t.Setenv("HYDRA_MASTER_KEY_FILE", "")
	t.Setenv("HYDRA_MASTER_KEY", "")
	t.Setenv("HYDRA_PREVIOUS_KEYS", "")
	if _, err := LoadKeyRingFromEnv(); !errors.Is(err, domain.ErrInvalidMasterKey) {
		t.Fatalf("expected ErrInvalidMasterKey when unset, got %v", err)
	}

	if runtime.GOOS != "windows" {
		badFile := filepath.Join(t.TempDir(), "bad.key")
		_ = os.WriteFile(badFile, []byte(base64.StdEncoding.EncodeToString(genKey(t))), 0o644)
		t.Setenv("HYDRA_MASTER_KEY_FILE", badFile)
		if _, err := LoadKeyRingFromEnv(); !errors.Is(err, domain.ErrInsecureKeyFilePermissions) {
			t.Fatalf("expected ErrInsecureKeyFilePermissions for 0644 key file, got %v", err)
		}
	}

	goodFile := filepath.Join(t.TempDir(), "good.key")
	_ = os.WriteFile(goodFile, []byte(base64.StdEncoding.EncodeToString(genKey(t))), 0o600)
	t.Setenv("HYDRA_MASTER_KEY_FILE", goodFile)
	if _, err := LoadKeyRingFromEnv(); err != nil {
		t.Fatalf("expected valid 0600 key file accepted, got %v", err)
	}
}

func TestAESGCMVaultConcurrency(t *testing.T) {
	ctx := context.Background()
	ring, _ := NewKeyRing("v1", map[string][]byte{"v1": genKey(t)})
	v, _ := NewAESGCMVault(ring, filepath.Join(t.TempDir(), "vault.json"))
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ref, err := v.Store(ctx, "t1", "u", domain.Secret("s"))
			if err != nil {
				t.Errorf("concurrent Store failed: %v", err)
				return
			}
			_, got, err := v.Resolve(ctx, "t1", ref)
			if err != nil || got.Reveal() != "s" {
				t.Errorf("concurrent Resolve failed: %v", err)
			}
			_ = v.Delete(ctx, "t1", ref.CredentialID)
		}()
	}
	wg.Wait()
}
