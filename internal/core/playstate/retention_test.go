package playstate

import (
	"context"
	"testing"
	"time"
)

type fakeRetentionStore struct {
	*MemoryStore
	prunedCutoffs []time.Time
}

func (f *fakeRetentionStore) PruneRetention(_ context.Context, cutoff time.Time) (int64, error) {
	f.prunedCutoffs = append(f.prunedCutoffs, cutoff)
	return 0, nil
}

func TestRetentionWindowDefaultAndCustom(t *testing.T) {
	svcDefault := NewService(NewMemoryStore(), nil, Config{})
	if got := svcDefault.retentionWindow(); got != 90*24*time.Hour {
		t.Fatalf("default retentionWindow = %v, want 90d", got)
	}

	svcCustom := NewService(NewMemoryStore(), nil, Config{RetentionDays: 30})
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
