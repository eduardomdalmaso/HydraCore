package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"

	"hydrastream/internal/adapters/secondary/memory"
	"hydrastream/internal/adapters/secondary/vault"
	"hydrastream/internal/ports"
)

func isExplicitDevelopmentMode() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("HYDRA_ENV")), "development")
}

// initVaultAndDeviceRepo initializes HydraSecure AES-256-GCM vault and persistent DeviceRepository.
// Fail-closed by default: MemorySecretVault is ONLY allowed when HYDRA_ENV=development is explicitly set.
// When HYDRA_ENV is unset or any other value, a valid master key and HYDRA_VAULT_FILE are mandatory.
func initVaultAndDeviceRepo() (ports.SecretVault, ports.DeviceRepository) {
	vaultFile := strings.TrimSpace(os.Getenv("HYDRA_VAULT_FILE"))
	devicesFile := strings.TrimSpace(os.Getenv("HYDRA_DEVICES_FILE"))
	if devicesFile == "" && vaultFile != "" {
		devicesFile = filepath.Join(filepath.Dir(vaultFile), "devices.json")
	}

	ring, ringErr := vault.LoadKeyRingFromEnv()
	if !isExplicitDevelopmentMode() {
		if ringErr != nil {
			log.Fatalf("❌ [FATAL] HydraSecure startup blocked (set HYDRA_ENV=development for dev mode or provide master key): %v", ringErr)
		}
		if vaultFile == "" {
			log.Fatalf("❌ [FATAL] HydraSecure startup blocked: HYDRA_VAULT_FILE is required outside HYDRA_ENV=development")
		}
		v, err := vault.NewAESGCMVault(ring, vaultFile)
		if err != nil {
			log.Fatalf("❌ [FATAL] HydraSecure failed to open vault: %v", err)
		}
		devRepo, err := memory.NewFileDeviceRepository(devicesFile)
		if err != nil {
			log.Fatalf("❌ [FATAL] Failed to open persistent device store: %v", err)
		}
		log.Printf("🔐 [HydraSecure] AES-256-GCM vault active (key_id=%s, vault=%s, devices=%s)", v.ActiveKeyID(), vaultFile, devicesFile)
		return v, devRepo
	}

	if ringErr == nil {
		v, err := vault.NewAESGCMVault(ring, vaultFile)
		if err != nil {
			log.Fatalf("❌ [FATAL] HydraSecure failed to open vault: %v", err)
		}
		if devicesFile != "" {
			devRepo, err := memory.NewFileDeviceRepository(devicesFile)
			if err != nil {
				log.Fatalf("❌ [FATAL] Failed to open persistent device store: %v", err)
			}
			log.Printf("🔐 [HydraSecure] AES-256-GCM vault active (key_id=%s, vault=%s, devices=%s)", v.ActiveKeyID(), vaultFile, devicesFile)
			return v, devRepo
		}
		log.Printf("🔐 [HydraSecure] AES-256-GCM vault active in-memory (key_id=%s)", v.ActiveKeyID())
		return v, memory.NewDeviceRepository()
	}

	log.Println("⚠️ [HydraSecure] HYDRA_ENV=development active with no master key; using MemorySecretVault (NO encryption at rest)")
	return memory.NewMemorySecretVault(), memory.NewDeviceRepository()
}
