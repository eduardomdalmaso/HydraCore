package vault

import (
	"encoding/base64"
	"fmt"
	"os"
	"runtime"
	"strings"

	"hydrastream/internal/domain"
)

const keySizeBytes = 32

// KeyRing holds the active AES-256 key ID and optional previous key versions for seamless rotation.
type KeyRing struct {
	ActiveKeyID string
	Keys        map[string][]byte
}

// NewKeyRing builds a validated KeyRing ensuring every key is exactly 32 bytes.
func NewKeyRing(activeID string, keys map[string][]byte) (*KeyRing, error) {
	activeID = strings.TrimSpace(activeID)
	if activeID == "" {
		activeID = "v1"
	}
	if len(keys) == 0 {
		return nil, domain.ErrInvalidMasterKey
	}
	copied := make(map[string][]byte, len(keys))
	for id, k := range keys {
		id = strings.TrimSpace(id)
		if id == "" || len(k) != keySizeBytes {
			return nil, fmt.Errorf("%w: key %q must be %d bytes", domain.ErrInvalidMasterKey, id, keySizeBytes)
		}
		buf := make([]byte, keySizeBytes)
		copy(buf, k)
		copied[id] = buf
	}
	if _, ok := copied[activeID]; !ok {
		return nil, fmt.Errorf("%w: active key %q not present", domain.ErrInvalidMasterKey, activeID)
	}
	return &KeyRing{ActiveKeyID: activeID, Keys: copied}, nil
}

// LoadKeyRingFromEnv loads the master key from HYDRA_MASTER_KEY_FILE (must have 0600 permissions)
// or falls back to HYDRA_MASTER_KEY (base64, 32 bytes). Previous keys may be supplied via
// HYDRA_PREVIOUS_KEYS ("v1:<base64>,v2:<base64>").
func LoadKeyRingFromEnv() (*KeyRing, error) {
	activeID := strings.TrimSpace(os.Getenv("HYDRA_ACTIVE_KEY_ID"))
	if activeID == "" {
		activeID = "v1"
	}
	keys := make(map[string][]byte)

	if keyFile := strings.TrimSpace(os.Getenv("HYDRA_MASTER_KEY_FILE")); keyFile != "" {
		key, err := readMasterKeyFile(keyFile)
		if err != nil {
			return nil, err
		}
		keys[activeID] = key
	} else if rawB64 := strings.TrimSpace(os.Getenv("HYDRA_MASTER_KEY")); rawB64 != "" {
		key, err := decodeKeyMaterial(rawB64)
		if err != nil {
			return nil, err
		}
		keys[activeID] = key
	} else {
		return nil, domain.ErrInvalidMasterKey
	}

	if prev := strings.TrimSpace(os.Getenv("HYDRA_PREVIOUS_KEYS")); prev != "" {
		for _, pair := range strings.Split(prev, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			parts := strings.SplitN(pair, ":", 2)
			if len(parts) != 2 {
				return nil, fmt.Errorf("%w: malformed HYDRA_PREVIOUS_KEYS entry", domain.ErrInvalidMasterKey)
			}
			id := strings.TrimSpace(parts[0])
			k, err := decodeKeyMaterial(strings.TrimSpace(parts[1]))
			if err != nil {
				return nil, err
			}
			keys[id] = k
		}
	}

	return NewKeyRing(activeID, keys)
}

func readMasterKeyFile(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot stat key file", domain.ErrInvalidMasterKey)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return nil, domain.ErrInsecureKeyFilePermissions
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read key file", domain.ErrInvalidMasterKey)
	}
	if len(data) == keySizeBytes {
		return data, nil
	}
	return decodeKeyMaterial(strings.TrimSpace(string(data)))
}

func decodeKeyMaterial(b64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) != keySizeBytes {
		return nil, domain.ErrInvalidMasterKey
	}
	return raw, nil
}
