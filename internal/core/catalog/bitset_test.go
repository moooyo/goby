package catalog

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
		// Pure watched item without LastPlayedUnix -> stored outside u.meta.
		10: {Watched: true, PlayCount: 1},
		// Pure watched item WITH LastPlayedUnix > 0 and PositionMS == 0 && !Favorite -> STILL outside u.meta!
		11: {Watched: true, PlayCount: 1, LastPlayedUnix: 1700000000000},
		// Watched + Favorite -> stored in u.meta to retain Favorite and PlayCount.
		12: {Watched: true, Favorite: true, PlayCount: 1},
		// Pure watched item with PlayCount > 1 and PositionMS == 0 && !Favorite -> outside u.meta.
		13: {Watched: true, PlayCount: 4, LastPlayedUnix: 1700000001000},
		// In-progress resume + Favorite item -> stored in u.meta and resumeIDs.
		15: {Watched: false, PositionMS: 90_000, Favorite: true, LastPlayedUnix: 1700000005000},
	})

	u.mu.RLock()
	_, inMeta10 := u.meta[10]
	_, inMeta11 := u.meta[11]
	_, inMeta12 := u.meta[12]
	_, inMeta13 := u.meta[13]
	_, inMeta15 := u.meta[15]
	metaLen := len(u.meta)
	resumeCount := len(u.resumeIDs)
	watchedCount := u.watchedCountLocked()
	u.mu.RUnlock()

	if inMeta10 || inMeta11 || inMeta13 {
		t.Fatalf("pure-watched items (PositionMS==0 && !Favorite) must NOT live in u.meta: 10=%v 11=%v 13=%v", inMeta10, inMeta11, inMeta13)
	}
	if !inMeta12 || !inMeta15 || metaLen != 2 {
		t.Fatalf("expected only Favorite/in-progress items (12, 15) in u.meta, got len=%d (12=%v, 15=%v)", metaLen, inMeta12, inMeta15)
	}
	if resumeCount != 1 || watchedCount != 4 {
		t.Fatalf("secondary set counts mismatch: resume=%d watched=%d", resumeCount, watchedCount)
	}

	checks := []struct {
		id   int64
		want UserItemSummary
	}{
		{10, UserItemSummary{Watched: true, PlayCount: 1}},
		{11, UserItemSummary{Watched: true, PlayCount: 1}},
		{12, UserItemSummary{Watched: true, Favorite: true, PlayCount: 1}},
		{13, UserItemSummary{Watched: true, PlayCount: 1}},
		{15, UserItemSummary{Watched: false, PositionMS: 90_000, Favorite: true, LastPlayedUnix: 1700000005000}},
	}
	for _, tc := range checks {
		got, ok := u.getState(tc.id)
		if !ok || got != tc.want {
			t.Fatalf("item %d mismatch: got (%+v, %v) want (%+v, true)", tc.id, got, ok, tc.want)
		}
	}

	// Progress delta on pure watched-only item 10 must promote to meta while preserving Watched & PlayCount.
	u.applyProgressDelta(10, 45_000, 9999, itemLocation{basePos: -1, leafPos: -1})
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

func TestPerLibraryBitsetIsolationAndCompactMeta(t *testing.T) {
	idx := NewIndex(DefaultIndexConfig())

	lib1Items := []ItemSummary{
		{ID: 1000, LibraryID: 1, Kind: KindSeries, Title: "Show One", SortTitle: "Show One"},
		{ID: 1001, LibraryID: 1, Kind: KindSeason, Title: "S1", SortTitle: "S1", SeriesID: 1000, ParentID: 1000, GroupNum: 1},
		{ID: 1002, LibraryID: 1, Kind: KindEpisode, Title: "E1", SortTitle: "S01E01", SeriesID: 1000, ParentID: 1001, GroupNum: 1, ItemNum: 1},
		{ID: 1003, LibraryID: 1, Kind: KindEpisode, Title: "E2", SortTitle: "S01E02", SeriesID: 1000, ParentID: 1001, GroupNum: 1, ItemNum: 2},
	}
	for i := 0; i < 1000; i++ {
		lib1Items = append(lib1Items, ItemSummary{
			ID:        10000 + int64(i),
			LibraryID: 1,
			Kind:      KindMovie,
			Title:     "Lib1 Movie",
			SortTitle: "Lib1 Movie",
		})
	}
	lib2Items := []ItemSummary{
		{ID: 2000, LibraryID: 2, Kind: KindSeries, Title: "Show Two", SortTitle: "Show Two"},
		{ID: 2001, LibraryID: 2, Kind: KindSeason, Title: "S1", SortTitle: "S1", SeriesID: 2000, ParentID: 2000, GroupNum: 1},
		{ID: 2002, LibraryID: 2, Kind: KindEpisode, Title: "E1", SortTitle: "S01E01", SeriesID: 2000, ParentID: 2001, GroupNum: 1, ItemNum: 1},
		{ID: 2003, LibraryID: 2, Kind: KindEpisode, Title: "E2", SortTitle: "S01E02", SeriesID: 2000, ParentID: 2001, GroupNum: 1, ItemNum: 2},
	}

	idx.ReplaceLibrary(LibraryShardData{Library: LibraryView{ID: 1, Name: "Lib1", Kind: LibraryKindMixed}, Items: lib1Items})
	idx.ReplaceLibrary(LibraryShardData{Library: LibraryView{ID: 2, Name: "Lib2", Kind: LibraryKindTV}, Items: lib2Items})

	// Hydrate user 1 with 1,000 watched movies + 2 watched episodes across both libraries,
	// ALL carrying LastPlayedUnix > 0 and PositionMS == 0 && !Favorite.
	initial := make(map[int64]UserItemSummary, 1005)
	for i := 0; i < 1000; i++ {
		initial[10000+int64(i)] = UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: int64(1700000000000 + i)}
	}
	initial[1002] = UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 1700000010000}
	initial[2002] = UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 1700000020000}

	u, err := idx.getOrLoadUser(context.Background(), 1, func(context.Context, int64) (map[int64]UserItemSummary, error) {
		return initial, nil
	})
	if err != nil {
		t.Fatalf("getOrLoadUser: %v", err)
	}

	sh1 := idx.getShard(1)
	sh2 := idx.getShard(2)
	ws1 := u.watchedSeriesForShard(sh1)
	ws2 := u.watchedSeriesForShard(sh2)
	if len(ws1) != 1 || ws1[0] != 1000 || len(ws2) != 1 || ws2[0] != 2000 {
		t.Fatalf("unexpected initial watchedSeries: lib1=%v lib2=%v", ws1, ws2)
	}

	u.mu.RLock()
	if len(u.meta) != 0 {
		t.Fatalf("expected u.meta to stay empty for pure-watched items even with LastPlayedUnix > 0, got len=%d", len(u.meta))
	}
	if len(u.unmappedWatched) != 0 {
		t.Fatalf("expected 0 unmappedWatched for loaded libraries, got %d", len(u.unmappedWatched))
	}
	lib1VerBefore := u.libBitsets[1].watchedVer
	lib2VerBefore := u.libBitsets[2].watchedVer
	lib2CacheBefore, ok2Before := u.watchedSeriesCache[2]
	u.mu.RUnlock()
	if !ok2Before {
		t.Fatalf("expected lib2 watchedSeriesCache to be populated")
	}

	// Flip Watched on episode 1003 in Library 1.
	idx.ApplyUserStateDelta(1, 1003, UserItemSummary{Watched: true, PlayCount: 1, LastPlayedUnix: 1700000099999})

	u.mu.RLock()
	lib1VerAfter := u.libBitsets[1].watchedVer
	lib2VerAfter := u.libBitsets[2].watchedVer
	_, ok1After := u.watchedSeriesCache[1]
	lib2CacheAfter, ok2After := u.watchedSeriesCache[2]
	metaLenAfter := len(u.meta)
	u.mu.RUnlock()

	if metaLenAfter != 0 {
		t.Fatalf("expected u.meta len=0 after pure-watched delta with LastPlayedUnix>0, got %d", metaLenAfter)
	}
	if lib1VerAfter != lib1VerBefore+1 {
		t.Fatalf("expected lib1 watchedVer to increment (%d -> %d)", lib1VerBefore, lib1VerAfter)
	}
	if ok1After {
		t.Fatalf("expected lib1 watchedSeriesCache to be invalidated on lib1 Watched flip")
	}
	if lib2VerAfter != lib2VerBefore {
		t.Fatalf("flipping Watched in lib1 must NOT bump lib2 watchedVer: before=%d after=%d", lib2VerBefore, lib2VerAfter)
	}
	if !ok2After || lib2CacheAfter.libWatchedVer != lib2CacheBefore.libWatchedVer || len(lib2CacheAfter.seriesIDs) != 1 {
		t.Fatalf("flipping Watched in lib1 must NOT invalidate lib2 watchedSeriesCache: before=%+v after=%+v ok=%v", lib2CacheBefore, lib2CacheAfter, ok2After)
	}
}

func TestUserCacheShardGetOrLoadConcurrentInvalidateNeverCommitsStale(t *testing.T) {
	cache := newUserStateCache(64)
	ctx := context.Background()

	inFirstLoad := make(chan struct{})
	releaseFirstLoad := make(chan struct{})
	var callNum atomic.Int32

	loader := func(_ context.Context, _ int64) (map[int64]UserItemSummary, error) {
		n := callNum.Add(1)
		if n == 1 {
			close(inFirstLoad)
			<-releaseFirstLoad
			return map[int64]UserItemSummary{
				100: {Watched: true, PositionMS: 1111, PlayCount: 1},
			}, nil
		}
		return map[int64]UserItemSummary{
			200: {Watched: true, PositionMS: 2222, PlayCount: 1},
		}, nil
	}

	var gotEntry *userEntry
	var gotErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		gotEntry, gotErr = cache.GetOrLoad(ctx, 42, loader)
	}()

	// Wait until loader #1 is executing outside s.mu, then invalidate user 42.
	<-inFirstLoad
	cache.Invalidate(42)
	close(releaseFirstLoad)
	<-done

	if gotErr != nil || gotEntry == nil {
		t.Fatalf("GetOrLoad after concurrent Invalidate failed: entry=%v err=%v", gotEntry, gotErr)
	}
	if callNum.Load() < 2 {
		t.Fatalf("expected invalidated first load to retry and fetch fresh V2 state, got calls=%d", callNum.Load())
	}
	if _, stale := gotEntry.getState(100); stale {
		t.Fatalf("stale pre-invalidation item 100 leaked into returned entry")
	}
	if st, ok := gotEntry.getState(200); !ok || st.PositionMS != 2222 {
		t.Fatalf("expected fresh post-invalidation item 200, got (%+v, %v)", st, ok)
	}

	// Verify cache itself holds V2 and never committed stale V1.
	cached, err := cache.GetOrLoad(ctx, 42, loader)
	if err != nil {
		t.Fatalf("second GetOrLoad: %v", err)
	}
	if _, stale := cached.getState(100); stale {
		t.Fatalf("stale pre-invalidation item 100 was committed to cache")
	}
	if st, ok := cached.getState(200); !ok || st.PositionMS != 2222 {
		t.Fatalf("cached entry missing fresh item 200: (%+v, %v)", st, ok)
	}
}

func TestUserCacheShardFirstCallerCancelDoesNotFailWaiters(t *testing.T) {
	cache := newUserStateCache(64)

	inLoader := make(chan struct{})
	releaseLoader := make(chan struct{})
	var loaderCalls atomic.Int32

	loader := func(ctx context.Context, _ int64) (map[int64]UserItemSummary, error) {
		loaderCalls.Add(1)
		close(inLoader)
		select {
		case <-releaseLoader:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return map[int64]UserItemSummary{
			55: {Watched: false, PositionMS: 55_000, Favorite: true},
		}, nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, err := cache.GetOrLoad(ctx1, 77, loader)
		err1Ch <- err
	}()

	<-inLoader

	// Caller 2 joins the same inflight load with an uncanceled context.
	res2Ch := make(chan *userEntry, 1)
	err2Ch := make(chan error, 1)
	go func() {
		u, err := cache.GetOrLoad(context.Background(), 77, loader)
		if err != nil {
			err2Ch <- err
			return
		}
		res2Ch <- u
	}()

	// Give Caller 2 a moment to attach to s.inflight[77], then cancel Caller 1.
	time.Sleep(15 * time.Millisecond)
	cancel1()

	if err1 := <-err1Ch; !errors.Is(err1, context.Canceled) {
		t.Fatalf("expected Caller 1 to get context.Canceled, got %v", err1)
	}

	close(releaseLoader)

	select {
	case err2 := <-err2Ch:
		t.Fatalf("coalesced Caller 2 failed after Caller 1 canceled: %v", err2)
	case u2 := <-res2Ch:
		st, ok := u2.getState(55)
		if !ok || st.PositionMS != 55_000 || !st.Favorite {
			t.Fatalf("unexpected Caller 2 state: (%+v, %v)", st, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for coalesced Caller 2")
	}

	if loaderCalls.Load() != 1 {
		t.Fatalf("expected single coalesced loader call, got %d", loaderCalls.Load())
	}
}

func TestUserCacheShardPendingOrderDoesNotPrematurelyEvictReinsertedUser(t *testing.T) {
	// maxUsers = 2 routes all users through shard 0 with exact pending cap = 2.
	cache := newUserStateCache(2)

	// 1. Insert pending delta for user 1, then invalidate user 1 (removes pending[1]).
	cache.ApplyDelta(1, 10, UserItemSummary{PositionMS: 1000, Favorite: true})
	cache.Invalidate(1)

	// 2. Insert pending delta for user 2, then re-insert pending delta for user 1.
	// Pending order is now [2 (oldest), 1 (newest)].
	cache.ApplyDelta(2, 20, UserItemSummary{PositionMS: 2000, Favorite: true})
	cache.ApplyDelta(1, 11, UserItemSummary{PositionMS: 1100, Favorite: true})

	// 3. Insert pending delta for user 3 -> cap=2 must evict oldest user 2, NOT re-inserted user 1!
	cache.ApplyDelta(3, 30, UserItemSummary{PositionMS: 3000, Favorite: true})

	u1, err := cache.GetOrLoad(context.Background(), 1, func(context.Context, int64) (map[int64]UserItemSummary, error) {
		return map[int64]UserItemSummary{}, nil
	})
	if err != nil {
		t.Fatalf("GetOrLoad(1): %v", err)
	}
	st1, ok1 := u1.getState(11)
	if !ok1 || st1.PositionMS != 1100 {
		t.Fatalf("re-inserted user 1 pending delta was prematurely evicted: (%+v, %v)", st1, ok1)
	}
}

func TestUserStateCacheEvictToBytesGlobalLRU(t *testing.T) {
	var tick atomic.Int64
	tick.Store(1000)

	cache := newUserStateCache(128)
	cache.nowNano = func() int64 { return tick.Add(100) }
	ctx := context.Background()

	for uid := int64(1); uid <= 64; uid++ {
		_, err := cache.GetOrLoad(ctx, uid, func(_ context.Context, id int64) (map[int64]UserItemSummary, error) {
			return map[int64]UserItemSummary{
				id * 10: {PositionMS: 5000, Favorite: true, LastPlayedUnix: id},
			}, nil
		})
		if err != nil {
			t.Fatalf("GetOrLoad(%d): %v", uid, err)
		}
	}

	// Touch user 1 so it becomes MRU even though it was inserted first.
	if _, err := cache.GetOrLoad(ctx, 1, nil); err != nil {
		t.Fatalf("touch user 1: %v", err)
	}

	fullBytes := cache.EstimatedBytes()
	target := fullBytes / 2
	freed := cache.EvictToBytes(target)
	if freed <= 0 || cache.EstimatedBytes() > target {
		t.Fatalf("EvictToBytes(%d) failed: freed=%d remaining=%d (full=%d)", target, freed, cache.EstimatedBytes(), fullBytes)
	}
	if cache.Len() >= 64 {
		t.Fatalf("expected users to be evicted, still have %d", cache.Len())
	}

	// MRU user 1 must still be resident (loader should NOT be called).
	var reloaded atomic.Int32
	if _, err := cache.GetOrLoad(ctx, 1, func(context.Context, int64) (map[int64]UserItemSummary, error) {
		reloaded.Add(1)
		return nil, nil
	}); err != nil {
		t.Fatalf("GetOrLoad(1) after eviction: %v", err)
	}
	if reloaded.Load() != 0 {
		t.Fatalf("expected MRU user 1 to remain cached after EvictToBytes, but it was evicted")
	}

	// EvictToBytes(0) must reclaim everything cleanly with zero byte drift.
	cache.EvictToBytes(0)
	if cache.Len() != 0 || cache.EstimatedBytes() != 0 {
		t.Fatalf("expected empty cache after EvictToBytes(0), got len=%d bytes=%d", cache.Len(), cache.EstimatedBytes())
	}
}
