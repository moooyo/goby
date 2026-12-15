package media

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/storage"
)

func TestPGAssetResolverEpochFenceTTLAndTrueLRU(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	r := NewPGAssetResolver(nil, nil)
	r.SetTTL(5 * time.Minute)
	r.SetClock(func() time.Time { return now })

	// 1. Epoch fence: concurrent invalidation prevents stale writeback.
	_, startEpoch, ok := r.getCached(42)
	if ok {
		t.Fatal("expected cold miss for asset 42")
	}
	r.InvalidateAsset(42)
	r.putCachedIfEpoch(42, startEpoch, AssetMeta{AssetID: 42, LibraryID: 1, RelPath: "stale.mkv"})
	if _, _, hit := r.getCached(42); hit {
		t.Fatal("epoch fence failed: stale asset written after InvalidateAsset")
	}

	// Matching epoch writes cleanly.
	_, freshEpoch, _ := r.getCached(42)
	r.putCachedIfEpoch(42, freshEpoch, AssetMeta{AssetID: 42, LibraryID: 1, RelPath: "fresh.mkv"})
	got, _, hit := r.getCached(42)
	if !hit || got.RelPath != "fresh.mkv" {
		t.Fatalf("getCached(42) = (%+v, hit=%v), want fresh.mkv", got, hit)
	}
	if st := r.Stats(); st.CachedItems != 1 || st.Shards != assetCacheShards {
		t.Fatalf("Stats() = %+v, want CachedItems=1 Shards=%d", st, assetCacheShards)
	}

	// 2. TTL expiration evicts aged entries.
	now = now.Add(6 * time.Minute)
	if _, _, hit := r.getCached(42); hit {
		t.Fatal("expected TTL expiration after 6m > 5m")
	}

	// 3. True LRU: touching hot asset moves it to front so cold insertions evict oldest untouched entry.
	sh0 := r.shard(100)
	var sameShardIDs []int64
	for id := int64(1); len(sameShardIDs) < assetCachePerShard+2; id++ {
		if r.shard(id) == sh0 {
			sameShardIDs = append(sameShardIDs, id)
		}
	}
	hotID := sameShardIDs[0]
	coldID := sameShardIDs[1]
	for i := 0; i < assetCachePerShard; i++ {
		id := sameShardIDs[i]
		r.putCached(id, AssetMeta{AssetID: id, LibraryID: 1})
	}
	// Touch hotID (oldest inserted) -> moves to front.
	if _, _, hit := r.getCached(hotID); !hit {
		t.Fatalf("expected hit on hotID=%d before eviction", hotID)
	}
	// Insert one more entry into the full shard -> must evict coldID, NOT hotID.
	extraID := sameShardIDs[assetCachePerShard]
	r.putCached(extraID, AssetMeta{AssetID: extraID, LibraryID: 1})
	if _, _, hit := r.getCached(hotID); !hit {
		t.Fatalf("true LRU failed: touched hotID=%d was evicted", hotID)
	}
	if _, _, hit := r.getCached(coldID); hit {
		t.Fatalf("true LRU failed: untouched coldID=%d should have been evicted", coldID)
	}
}

func TestDirectMetaCannotPoisonFullAssetOrRefreshItsTTL(t *testing.T) {
	r := NewPGAssetResolver(nil, nil)
	now := time.Now()
	r.SetClock(func() time.Time { return now })
	r.SetTTL(time.Minute)
	address := AssetMeta{AssetID: 17, LibraryID: 2, RelPath: "movie.mp4", MediaRevision: 1}
	putDirect := func() {
		sh := r.shard(17)
		sh.mu.Lock()
		r.putCachedLocked(sh, 17, address, now, true)
		sh.mu.Unlock()
	}
	putDirect()
	if _, _, ok := r.getCached(17); ok {
		t.Fatal("direct-only snapshot exposed as full technical metadata")
	}
	if meta, _, ok := r.lookup(17, true); !ok || meta.RelPath != address.RelPath {
		t.Fatal("direct snapshot not reusable")
	}
	full := address
	full.Video = &VideoTrackMeta{Codec: "h264"}
	r.putCached(17, full)
	now = now.Add(45 * time.Second)
	putDirect()
	if m, _, ok := r.getCached(17); !ok || m.Video == nil || r.Stats().CachedItems != 1 {
		t.Fatal("late direct load displaced full metadata")
	}
	now = now.Add(20 * time.Second)
	if _, _, ok := r.lookup(17, true); ok {
		t.Fatal("late direct load extended full metadata TTL")
	}
	putDirect()
	r.InvalidateAll()
	if _, _, ok := r.lookup(17, true); ok {
		t.Fatal("direct snapshot survived reset")
	}
}

func TestPGAssetResolverBoundedEvictionUnderRepeatedInvalidateInsert(t *testing.T) {
	r := NewPGAssetResolver(nil, nil)

	// Pick IDs that hash into the same shard to stress one shard past assetCachePerShard.
	targetShard := r.shard(1)
	var sameShardIDs []int64
	for id := int64(1); len(sameShardIDs) < assetCachePerShard*4; id++ {
		if r.shard(id) == targetShard {
			sameShardIDs = append(sameShardIDs, id)
		}
	}

	// Repeatedly insert + invalidate individual assets and whole libraries.
	for round := 0; round < 5; round++ {
		for idx, id := range sameShardIDs {
			r.putCached(id, AssetMeta{
				AssetID:   id,
				LibraryID: int64(1 + (idx % 3)),
			})
			if idx%2 == 0 {
				r.InvalidateAsset(id)
			}
		}
		r.InvalidateLibrary(2)

		targetShard.mu.Lock()
		itemsLen := len(targetShard.items)
		orderLen := targetShard.order.Len()
		targetShard.mu.Unlock()

		if itemsLen != orderLen {
			t.Fatalf("round %d: shard items (%d) != order.Len (%d) — eviction list leaked dead IDs", round, itemsLen, orderLen)
		}
		if itemsLen > assetCachePerShard {
			t.Fatalf("round %d: shard items (%d) exceeded cap %d", round, itemsLen, assetCachePerShard)
		}
	}

	// Fill shard past capacity without invalidating and verify strict cap enforcement.
	for _, id := range sameShardIDs {
		r.putCached(id, AssetMeta{AssetID: id, LibraryID: 9})
	}
	targetShard.mu.Lock()
	itemsLen := len(targetShard.items)
	orderLen := targetShard.order.Len()
	targetShard.mu.Unlock()
	if itemsLen != assetCachePerShard || orderLen != assetCachePerShard {
		t.Fatalf("after saturation: items=%d order=%d, want %d/%d", itemsLen, orderLen, assetCachePerShard, assetCachePerShard)
	}

	r.InvalidateAll()
	targetShard.mu.Lock()
	if len(targetShard.items) != 0 || targetShard.order.Len() != 0 {
		targetShard.mu.Unlock()
		t.Fatalf("InvalidateAll did not clear shard cleanly")
	}
	targetShard.mu.Unlock()
}

type stubBackendOpener struct {
	backends map[string]storage.Backend
	opens    int
}

func (o *stubBackendOpener) BackendForURI(uri string) (storage.Backend, error) {
	o.opens++
	b, ok := o.backends[uri]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return b, nil
}

func TestPGAssetResolverBackendForLibraryCacheAndEpochFence(t *testing.T) {
	b1 := storage.NewMemoryBackend()
	defer b1.Close()
	b2 := storage.NewMemoryBackend()
	defer b2.Close()

	opener := &stubBackendOpener{
		backends: map[string]storage.Backend{
			"file:///media/movies": b1,
			"file:///media/tv":     b2,
		},
	}
	r := NewPGAssetResolver(nil, opener)

	// Cold miss with nil pool returns ErrAssetNotFound without calling opener.
	if _, err := r.BackendForLibrary(context.Background(), 10); !errors.Is(err, ErrAssetNotFound) {
		t.Fatalf("cold BackendForLibrary(10) err = %v, want ErrAssetNotFound", err)
	}

	// Epoch fence: stale putLibraryURIIfEpoch after InvalidateLibrary must not populate cache.
	_, staleEpoch, _ := r.lookupLibraryURI(10)
	r.InvalidateLibrary(10)
	r.putLibraryURIIfEpoch(10, staleEpoch, "file:///media/movies")
	if _, _, ok := r.lookupLibraryURI(10); ok {
		t.Fatal("stale library URI bypassed epoch fence")
	}

	// Fresh epoch populates both libraries and serves O(1) without touching PG.
	_, freshEpoch, _ := r.lookupLibraryURI(10)
	r.putLibraryURIIfEpoch(10, freshEpoch, "file:///media/movies")
	r.putLibraryURIIfEpoch(20, freshEpoch, "file:///media/tv")

	got1, err := r.BackendForLibrary(context.Background(), 10)
	if err != nil || got1 != b1 {
		t.Fatalf("BackendForLibrary(10) = (%v, %v), want b1", got1, err)
	}
	got2, err := r.BackendForLibrary(context.Background(), 20)
	if err != nil || got2 != b2 {
		t.Fatalf("BackendForLibrary(20) = (%v, %v), want b2", got2, err)
	}

	// InvalidateLibrary(10) evicts library 10 while keeping library 20 warm.
	r.InvalidateLibrary(10)
	if _, err := r.BackendForLibrary(context.Background(), 10); !errors.Is(err, ErrAssetNotFound) {
		t.Fatalf("after InvalidateLibrary(10): err = %v, want ErrAssetNotFound", err)
	}
	got2Again, err := r.BackendForLibrary(context.Background(), 20)
	if err != nil || got2Again != b2 {
		t.Fatalf("library 20 should stay cached after InvalidateLibrary(10): (%v, %v)", got2Again, err)
	}

	// InvalidateAll clears all remaining library URIs.
	r.InvalidateAll()
	if _, err := r.BackendForLibrary(context.Background(), 20); !errors.Is(err, ErrAssetNotFound) {
		t.Fatalf("after InvalidateAll: err = %v, want ErrAssetNotFound", err)
	}
}
