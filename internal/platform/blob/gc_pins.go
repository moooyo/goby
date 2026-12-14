package blob

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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

// The pin writer emits the expiry first, so even a very large expired backup
// can be retired without decoding its keys. Never discard a protection record
// on a failed read or an oversized live set. Retry GC after backup finishes.
const maxSweepPinKeys = 65536

var errPinBudget = errors.New("blob: GC pin budget exceeded; retry after active backups finish")
var errInvalidPin = errors.New("blob: malformed GC pin manifest")

func readSweepPin(r io.Reader, now time.Time, pinned map[string]struct{}) (expired bool, err error) {
	d := json.NewDecoder(r)
	expect := func(want any) bool { v, err := d.Token(); return err == nil && v == want }
	var expiry time.Time
	if !expect(json.Delim('{')) || !expect("expires_at") || d.Decode(&expiry) != nil || expiry.IsZero() {
		return false, errInvalidPin
	}
	if !expiry.After(now) {
		return true, nil
	}
	if !expect("keys") || !expect(json.Delim('[')) {
		return false, errInvalidPin
	}
	for d.More() {
		var key string
		if err := d.Decode(&key); err != nil || !IsValidKey(key) {
			return false, errInvalidPin
		}
		if _, ok := pinned[key]; !ok && len(pinned) >= maxSweepPinKeys {
			return false, errPinBudget
		}
		pinned[key] = struct{}{}
	}
	if !expect(json.Delim(']')) || !expect(json.Delim('}')) {
		return false, errInvalidPin
	}
	if _, err := d.Token(); err != io.EOF {
		return false, errInvalidPin
	}
	return false, nil
}
