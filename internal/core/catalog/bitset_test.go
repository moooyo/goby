package catalog

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
)

func TestChunkedBitsetSparsePromoteDemote(t *testing.T) {
	var bs chunkedBitset
	if bs.Count() != 0 || bs.Has(0) || bs.CountRange(0, 100) != 0 {
		t.Fatalf("empty bitset should return 0/false")
	}

	// Insert 32 bits into chunk 0 -> must stay sparse.
	for i := int32(0); i < 32; i++ {
		bs.Set(i * 10)
	}
	// Duplicate Set must be idempotent.
	bs.Set(0)
	bs.Set(10)
	if bs.Count() != 32 {
		t.Fatalf("expected Count=32, got %d", bs.Count())
	}
	if bs.chunks[0].dense != nil || len(bs.chunks[0].sparse) != 32 {
		t.Fatalf("expected sparse container at 32 bits, got dense=%v sparseLen=%d", bs.chunks[0].dense != nil, len(bs.chunks[0].sparse))
	}

	// 33rd bit promotes chunk 0 to dense 512-byte bitmap.
	bs.Set(320)
	if bs.Count() != 33 {
		t.Fatalf("expected Count=33, got %d", bs.Count())
	}
	if bs.chunks[0].dense == nil || bs.chunks[0].sparse != nil {
		t.Fatalf("expected promotion to dense at 33 bits")
	}
	for i := int32(0); i <= 32; i++ {
		if !bs.Has(i * 10) {
			t.Fatalf("missing bit %d after promotion", i*10)
		}
	}
	if bs.Has(5) || bs.Has(321) {
		t.Fatalf("unexpected bit set after promotion")
	}

	// Clear bits down to 17 -> must remain dense (hysteresis prevents thrashing).
	for i := int32(32); i >= 17; i-- {
		bs.Clear(i * 10)
	}
	if bs.Count() != 17 || bs.chunks[0].dense == nil {
		t.Fatalf("expected dense container at 17 bits, count=%d dense=%v", bs.Count(), bs.chunks[0].dense != nil)
	}

	// Clear 1 more bit -> count == 16 demotes back to sparse.
	bs.Clear(160)
	if bs.Count() != 16 || bs.chunks[0].dense != nil || len(bs.chunks[0].sparse) != 16 {
		t.Fatalf("expected demotion to sparse at 16 bits, count=%d dense=%v sparseLen=%d", bs.Count(), bs.chunks[0].dense != nil, len(bs.chunks[0].sparse))
	}
	for i := int32(0); i < 16; i++ {
		if !bs.Has(i * 10) {
			t.Fatalf("missing bit %d after demotion", i*10)
		}
	}
	if bs.CountRange(0, 100) != 10 {
		t.Fatalf("expected CountRange(0, 100)=10 after demotion, got %d", bs.CountRange(0, 100))
	}

	// Clear remaining bits down to 0.
	for i := int32(0); i < 16; i++ {
		bs.Clear(i * 10)
	}
	if bs.Count() != 0 || bs.chunks[0].sparse != nil {
		t.Fatalf("expected empty chunk after clearing all bits")
	}
	if bs.MemoryBytes() <= 0 {
		t.Fatalf("expected positive MemoryBytes for allocated chunk slice")
	}
}

func TestChunkedBitsetCountRangeEdges(t *testing.T) {
	var bs chunkedBitset
	// Populate chunk 0 densely across word boundaries, chunk 1 sparsely, chunk 2 completely full.
	for i := int32(0); i < 200; i++ {
		bs.Set(i) // dense in chunk 0 (words 0..3)
	}
	bs.Set(4095) // last bit of chunk 0
	bs.Set(4096) // first bit of chunk 1 (sparse)
	bs.Set(4097)
	bs.Set(8191) // last bit of chunk 1
	for i := int32(8192); i < 12288; i++ {
		bs.Set(i) // full chunk 2 (4096 bits)
	}

	cases := []struct {
		name   string
		lo, hi int32
		want   int32
	}{
		{"empty_equal", 10, 10, 0},
		{"empty_reversed", 50, 10, 0},
		{"negative_hi", -10, -1, 0},
		{"negative_lo_clamped", -5, 10, 10},
		{"single_bit_hit", 63, 64, 1},
		{"single_bit_miss", 200, 201, 0},
		{"single_word_interior", 5, 60, 55},
		{"cross_word_boundary", 63, 65, 2},
		{"exact_word_64", 0, 64, 64},
		{"chunk0_full", 0, 4096, 201},
		{"cross_chunk_0_1", 4095, 4097, 2},
		{"chunk1_sparse_full", 4096, 8192, 3},
		{"chunk2_dense_full", 8192, 12288, 4096},
		{"cross_all_chunks_and_past_end", 0, 20000, 201 + 3 + 4096},
		{"past_end_only", 12288, 20000, 0},
		{"spanning_chunk1_into_chunk2", 8191, 8200, 1 + 8},
	}

	for _, tc := range cases {
		if got := bs.CountRange(tc.lo, tc.hi); got != tc.want {
			t.Fatalf("%s CountRange(%d, %d): got %d want %d", tc.name, tc.lo, tc.hi, got, tc.want)
		}
	}
}

func TestChunkedBitsetRandomizedOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(1337, 7331))
	const universe = 20000
	var bs chunkedBitset
	oracle := make([]bool, universe)

	// Mix sparse chunks and dense chunks.
	for i := 0; i < 6000; i++ {
		var pos int32
		if rng.IntN(4) == 0 {
			// Sparse region in chunks 3..4.
			pos = int32(12288 + rng.IntN(universe-12288))
		} else {
			// Dense region in chunks 0..2.
			pos = int32(rng.IntN(12288))
		}
		if rng.IntN(3) != 0 {
			bs.Set(pos)
			oracle[pos] = true
		} else {
			bs.Clear(pos)
			oracle[pos] = false
		}
	}

	// Verify exact total count and Has().
	var wantTotal int32
	for i, set := range oracle {
		if set {
			wantTotal++
		}
		if bs.Has(int32(i)) != set {
			t.Fatalf("Has(%d): got %v want %v", i, bs.Has(int32(i)), set)
		}
	}
	if bs.Count() != wantTotal {
		t.Fatalf("Count(): got %d want %d", bs.Count(), wantTotal)
	}

	// Verify 500 random CountRange queries against the naive slice oracle.
	for q := 0; q < 500; q++ {
		lo := int32(rng.IntN(universe + 100))
		hi := int32(rng.IntN(universe + 100))
		if lo > hi {
			lo, hi = hi, lo
		}
		var want int32
		for p := lo; p < hi && int(p) < universe; p++ {
			if oracle[p] {
				want++
			}
		}
		if got := bs.CountRange(lo, hi); got != want {
			t.Fatalf("query %d CountRange(%d, %d): got %d want %d", q, lo, hi, got, want)
		}
	}
}

func TestUserEntryPureWatchedAndMetadataLossless(t *testing.T) {
	u := newUserEntry(1, map[int64]UserItemSummary{
		// Canonical pure watched-only item -> stored ONLY in watchedIDs (zero meta entry).
		10: {Watched: true, PlayCount: 1},
		// Watched with LastPlayedUnix -> must retain exact LastPlayedUnix in meta.
		11: {Watched: true, PlayCount: 1, LastPlayedUnix: 1700000000000},
		// Watched + Favorite -> must retain Favorite.
		12: {Watched: true, Favorite: true, PlayCount: 1},
		// Watched with PlayCount > 1 -> must retain PlayCount.
		13: {Watched: true, PlayCount: 4},
		// Watched with PlayCount == 0 -> must retain PlayCount == 0.
		14: {Watched: true, PlayCount: 0},
		// In-progress resume item.
		15: {Watched: false, PositionMS: 90_000, Favorite: true, LastPlayedUnix: 1700000005000},
	})

	u.mu.RLock()
	_, inMeta10 := u.meta[10]
	_, inWatched10 := u.watchedIDs[10]
	resumeCount := len(u.resumeIDs)
	watchedCount := len(u.watchedIDs)
	u.mu.RUnlock()

	if inMeta10 || !inWatched10 {
		t.Fatalf("pure watched-only item 10 should live only in watchedIDs: inMeta=%v inWatched=%v", inMeta10, inWatched10)
	}
	if resumeCount != 1 || watchedCount != 5 {
		t.Fatalf("secondary set counts mismatch: resume=%d watched=%d", resumeCount, watchedCount)
	}

	checks := []struct {
		id   int64
		want UserItemSummary
	}{
		{10, UserItemSummary{Watched: true, PlayCount: 1}},
		{11, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 1700000000000}},
		{12, UserItemSummary{Watched: true, Favorite: true, PlayCount: 1}},
		{13, UserItemSummary{Watched: true, PlayCount: 4}},
		{14, UserItemSummary{Watched: true, PlayCount: 0}},
		{15, UserItemSummary{Watched: false, PositionMS: 90_000, Favorite: true, LastPlayedUnix: 1700000005000}},
	}
	for _, tc := range checks {
		got, ok := u.getState(tc.id)
		if !ok || got != tc.want {
			t.Fatalf("item %d mismatch: got (%+v, %v) want (%+v, true)", tc.id, got, ok, tc.want)
		}
	}

	// Progress delta on pure watched-only item 10 must promote to meta while preserving Watched & PlayCount.
	u.applyProgressDelta(10, 45_000, 9999)
	got10, ok := u.getState(10)
	if !ok || !got10.Watched || got10.PlayCount != 1 || got10.PositionMS != 45_000 || got10.LastPlayedUnix != 9999 {
		t.Fatalf("item 10 after progress delta mismatch: %+v ok=%v", got10, ok)
	}
}

func TestShardedUserStateCacheConcurrency(t *testing.T) {
	cache := newUserStateCache(256)
	ctx := context.Background()

	loader := func(_ context.Context, userID int64) (map[int64]UserItemSummary, error) {
		return map[int64]UserItemSummary{
			100: {Watched: true, PlayCount: 1, LastPlayedUnix: userID * 10},
		}, nil
	}

	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				uid := int64((worker*200+i)%128 + 1)
				if _, err := cache.GetOrLoad(ctx, uid, loader); err != nil {
					t.Errorf("GetOrLoad(%d): %v", uid, err)
					return
				}
				cache.ApplyProgressDelta(uid, 200, int64(i*1000), int64(1000+i))
				if i%10 == 0 {
					cache.ApplyDelta(uid, 201, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: int64(2000 + i)})
				}
				if i%50 == 0 {
					_ = cache.Len()
					_ = cache.EstimatedBytes()
				}
			}
		}(w)
	}
	wg.Wait()

	if got := cache.Len(); got != 128 {
		t.Fatalf("expected 128 cached users across 16 shards, got %d", got)
	}
	if cache.EstimatedBytes() <= 0 {
		t.Fatalf("expected positive EstimatedBytes")
	}
}
