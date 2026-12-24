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

func isProductionMode() bool {
	for _, k := range []string{"HYDRA_ENV", "APP_ENV", "GO_ENV"} {
		if strings.EqualFold(strings.TrimSpace(os.Getenv(k)), "production") {
			return true
		}
	}
	return false
}

// initVaultAndDeviceRepo initializes HydraSecure AES-256-GCM vault and persistent DeviceRepository.
// In production mode it fails closed when no valid master key or vault file is configured.
func initVaultAndDeviceRepo() (ports.SecretVault, ports.DeviceRepository) {
	vaultFile := strings.TrimSpace(os.Getenv("HYDRA_VAULT_FILE"))
	devicesFile := strings.TrimSpace(os.Getenv("HYDRA_DEVICES_FILE"))
	if devicesFile == "" && vaultFile != "" {
		devicesFile = filepath.Join(filepath.Dir(vaultFile), "devices.json")
	}

	ring, ringErr := vault.LoadKeyRingFromEnv()
	if isProductionMode() {
		if ringErr != nil {
			log.Fatalf("❌ [FATAL] HydraSecure production startup blocked: %v", ringErr)
		}
		if vaultFile == "" {
			log.Fatalf("❌ [FATAL] HydraSecure production startup blocked: HYDRA_VAULT_FILE is required")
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

	log.Println("⚠️ [HydraSecure] No master key configured; using MemorySecretVault (DEVELOPMENT ONLY — NO encryption at rest)")
	return memory.NewMemorySecretVault(), memory.NewDeviceRepository()
}
