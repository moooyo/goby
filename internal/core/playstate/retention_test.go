package playstate

import (
	"context"
	"testing"
	"time"
)

func TestRetentionWindowDefaultAndCustom(t *testing.T) {
	svcDefault := NewService(nil, Config{})
	if got := svcDefault.retentionWindow(); got != 90*24*time.Hour {
		t.Fatalf("default retentionWindow = %v, want 90d", got)
	}

	svcCustom := NewService(nil, Config{RetentionDays: 30})
	if got := svcCustom.retentionWindow(); got != 30*24*time.Hour {
		t.Fatalf("custom retentionWindow = %v, want 30d", got)
	}
}

func TestPGStoreNilPoolRetentionNoOp(t *testing.T) {
	store := NewPGStore(nil)
	n, err := store.PruneRetention(context.Background(), time.Now().UTC().Add(-90*24*time.Hour))
	if err != nil || n != 0 {
		t.Fatalf("nil-pool PruneRetention = (%d, %v), want (0, nil)", n, err)
	}
}
