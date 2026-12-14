package blob

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSweepPinBudgetAndTruncation(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	keys := make(map[string]struct{}, maxSweepPinKeys)
	for i := range maxSweepPinKeys {
		keys[fmt.Sprintf("%064x", i)] = struct{}{}
	}
	manifest := func(id int, suffix string) *strings.Reader {
		return strings.NewReader(fmt.Sprintf(`{"expires_at":"2026-12-15T13:00:00Z","keys":["%064x"%s`, id, suffix))
	}
	if expired, err := readSweepPin(manifest(0, "]}"), now, keys); err != nil || expired {
		t.Fatalf("duplicate: %t %v", expired, err)
	}
	if _, err := readSweepPin(manifest(1, ""), now, keys); !errors.Is(err, errInvalidPin) {
		t.Fatalf("truncation: %v", err)
	}
	if _, err := readSweepPin(manifest(maxSweepPinKeys, "]}"), now, keys); !errors.Is(err, errPinBudget) {
		t.Fatalf("budget: %v", err)
	}
	if expired, err := readSweepPin(manifest(maxSweepPinKeys, "]}"), now.Add(2*time.Hour), keys); err != nil || !expired {
		t.Fatalf("expiry: %t %v", expired, err)
	}
}
