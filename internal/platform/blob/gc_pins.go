package blob

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"time"
)

type gcPinPayload struct {
	ExpiresAt time.Time `json:"expires_at"`
	Keys      []string  `json:"keys"`
}

func normalizePinKeys(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if !IsValidKey(k) {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func resolvePinTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return DefaultGCPinTTL
	}
	return ttl
}

func newGCPinID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}
