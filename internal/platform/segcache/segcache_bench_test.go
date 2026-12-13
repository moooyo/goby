package segcache

import (
	"context"
	"testing"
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
