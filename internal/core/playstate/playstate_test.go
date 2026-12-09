package playstate

import (
	"context"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
)

func TestWriteThroughCoalescingAndReadYourWrites(t *testing.T) {
	store := NewMemoryStore()
	b := bus.NewMemoryBus("node-1")
	defer b.Close()

	svc := NewService(store, b, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     time.Minute,
	})

	var lastHook ItemState
	svc.OnDelta(func(st ItemState) { lastHook = st })

	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0).UTC()

	// 10 rapid continuous-seek heartbeats must coalesce into 0 immediate DB writes,
	// while synchronously updating the write-through hook for Read-Your-Writes.
	for i := 1; i <= 10; i++ {
		svc.ReportHeartbeat(ctx, ActiveStream{
			SessionID:  100,
			UserID:     7,
			ItemID:     42,
			AssetID:    99,
			Tier:       "cmaf_remux",
			PositionMS: int64(i * 15_000),
		}, now.Add(time.Duration(i)*time.Second))
	}
	if store.BatchCount() != 0 {
		t.Fatalf("expected 0 DB writes before flush, got %d", store.BatchCount())
	}
	if lastHook.PositionMS != 150_000 {
		t.Fatalf("write-through hook pos = %d, want 150000", lastHook.PositionMS)
	}
	if got := svc.ActiveCountForUser(7, now.Add(12*time.Second)); got != 1 {
		t.Fatalf("ActiveCountForUser = %d, want 1", got)
	}

	// Single batch flush writes only the coalesced final state.
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if store.BatchCount() != 1 {
		t.Fatalf("expected 1 batch flush, got %d", store.BatchCount())
	}

	// ReportStopped at >=90% marks watched immediately and removes active stream.
	stopped, err := svc.ReportStopped(ctx, 100, 7, 42, 950_000, 1_000_000, now.Add(20*time.Second))
	if err != nil {
		t.Fatalf("ReportStopped: %v", err)
	}
	if !stopped.Watched || stopped.PositionMS != 0 || stopped.PlayCount != 1 {
		t.Fatalf("unexpected stopped state: %+v", stopped)
	}
	if got := svc.ActiveCountForUser(7, now.Add(21*time.Second)); got != 0 {
		t.Fatalf("expected 0 active streams after stop, got %d", got)
	}
}
