package segcache

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRingStoreSingleflightAndSpill(t *testing.T) {
	spill := t.TempDir()
	store, err := NewRingStore(1024, spill)
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	key := SegmentKey{AssetID: 1, MediaRevision: 2, ProfileHash: "1080p-8m", Track: "video", Index: 0}
	var calls atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := store.GetOrCompute(context.Background(), key, func(context.Context) ([]byte, error) {
				calls.Add(1)
				time.Sleep(15 * time.Millisecond)
				return bytes.Repeat([]byte{0x42}, 512), nil
			})
			if err != nil || len(got) != 512 {
				t.Errorf("GetOrCompute: len=%d err=%v", len(got), err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected singleflight calls=1, got %d", calls.Load())
	}

	// Push additional segments to trigger NVMe spillover of key 0.
	for i := 1; i <= 3; i++ {
		k := SegmentKey{AssetID: 1, MediaRevision: 2, ProfileHash: "1080p-8m", Track: "video", Index: i}
		if err := store.Put(context.Background(), k, bytes.Repeat([]byte{byte(i)}, 512)); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}
	st := store.Stats()
	if st.SpillFiles == 0 {
		t.Fatalf("expected spillover files > 0, stats=%+v", st)
	}
	// Spilled segment must still be readable.
	got, err := store.Get(context.Background(), key)
	if err != nil || len(got) != 512 || got[0] != 0x42 {
		t.Fatalf("spilled Get failed: len=%d err=%v", len(got), err)
	}
}
