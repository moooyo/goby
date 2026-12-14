package segcache

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func BenchmarkRingStoreGetHit(b *testing.B) {
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	payload := make([]byte, 256<<10)
	keys := make([]SegmentKey, 64)
	for i := range keys {
		keys[i] = SegmentKey{
			AssetID:       1001 + int64(i),
			MediaRevision: 3,
			ProfileHash:   "1080p-h264-aac-b8000-c2-d8-tm0-an-sn",
			Track:         "video",
			Index:         i,
		}
		if err := store.Put(ctx, keys[i], payload); err != nil {
			b.Fatalf("Put: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.Get(ctx, keys[i&63]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingStoreGetHitParallel(b *testing.B) {
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	payload := make([]byte, 256<<10)
	keys := make([]SegmentKey, 256)
	for i := range keys {
		keys[i] = SegmentKey{
			AssetID:       2001 + int64(i),
			MediaRevision: 2,
			ProfileHash:   "1080p-h264-aac-b8000-c2-d8-tm0-an-sn",
			Track:         "video",
			Index:         i,
		}
		if err := store.Put(ctx, keys[i], payload); err != nil {
			b.Fatalf("Put: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if _, err := store.Get(ctx, keys[i&255]); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
}

func BenchmarkRingStoreGetHitParallelSharded(b *testing.B) {
	store, err := NewRingStore(64<<20, "")
	if err != nil {
		b.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	payload := make([]byte, 64<<10)
	keys := make([]SegmentKey, 256)
	for i := range keys {
		keys[i] = SegmentKey{
			AssetID:       3001 + int64(i),
			MediaRevision: 1,
			ProfileHash:   "1080p-h264-aac",
			Track:         "video",
			Index:         i,
		}
		if err := store.Put(ctx, keys[i], payload); err != nil {
			b.Fatalf("Put: %v", err)
		}
	}

	var workerSeq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(workerSeq.Add(17))
		for pb.Next() {
			if _, err := store.Get(ctx, keys[i&255]); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})
}

func BenchmarkRingStorePutEvictHighChurn(b *testing.B) {
	// Tight 512 KiB budget with 4 KiB segments forces eviction on every Put after warm-up.
	store, err := NewRingStore(512<<10, "")
	if err != nil {
		b.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	payload := make([]byte, 4<<10)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		k := SegmentKey{
			AssetID:       int64(i & 1023),
			MediaRevision: 1,
			ProfileHash:   "1080p",
			Track:         "video",
			Index:         i,
		}
		if err := store.Put(ctx, k, payload); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRingStorePutOwnedEvictHighChurnParallel(b *testing.B) {
	store, err := NewRingStore(2<<20, "")
	if err != nil {
		b.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = store.Close() }()

	ctx := context.Background()
	const segSize = 4 << 10
	var seq atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			id := int(seq.Add(1))
			k := SegmentKey{
				AssetID:       int64(id & 1023),
				MediaRevision: 1,
				ProfileHash:   "1080p",
				Track:         "video",
				Index:         id,
			}
			buf := make([]byte, segSize)
			if err := PutOwned(ctx, store, k, buf); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkPrefixDeleteTrackerHighChurn(b *testing.B) {
	tracker := newPrefixDeleteTracker(maxDeletedPrefixEntries, deletedPrefixRetention)
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tracker.record(prefixKey{assetID: int64(i), mediaRevision: 1}, uint64(i+1), now)
	}
}
