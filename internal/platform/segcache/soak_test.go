package segcache

import (
	"os"
	"runtime"
	"sync"
	"testing"
)

// Keep one instance alive across epochs. Sample live heap, not allocator RSS;
// only the store's byte and entry limits are deterministic assertions.
func TestRingStoreSustainedChurn(t *testing.T) {
	if os.Getenv("GOBY_RUN_CACHE_SOAK") != "1" {
		t.Skip("opt-in sustained cache churn")
	}
	const budget, block = 8 << 20, 4096
	s, err := NewRingStore(budget, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	for epoch := range 16 {
		var wg sync.WaitGroup
		for w := range 8 {
			wg.Go(func() {
				for i := range 16384 {
					key := SegmentKey{AssetID: int64(w*4096 + i%4096 + 1), MediaRevision: int32(epoch + 1), ProfileHash: "test", Track: "video", Index: i}
					buf := make([]byte, block)
					buf[0] = byte(i)
					if err := PutOwned(ctx, s, key, buf); err != nil {
						t.Error(err)
						return
					}
					if data, err := s.Get(ctx, key); err == nil && (len(data) != block || data[0] != byte(i)) {
						t.Error("unexpected data")
						return
					}
					if i%128 == 0 {
						if err := s.DeletePrefix(ctx, key.AssetID, key.MediaRevision); err != nil {
							t.Error(err)
							return
						}
					}
				}
			})
		}
		wg.Wait()
		st := s.Stats()
		if st.UsedBytes != int64(st.Entries)*block || st.UsedBytes > budget || st.UsedBytes <= 0 {
			t.Fatalf("epoch %d quota or accounting: %+v", epoch, st)
		}
		runtime.GC()
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		t.Logf("epoch=%d heap_bytes=%d resident_bytes=%d entries=%d", epoch+1, mem.HeapAlloc, st.UsedBytes, st.Entries)
	}
}
