package media

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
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

	// 3. SIEVE hot-key retention: touching hot asset marks it visited so cold insertions evict oldest untouched entry.
	targetShardIdx := hashAssetID(100) & (assetCacheShards - 1)
	var sameShardIDs []int64
	for id := int64(1); len(sameShardIDs) < assetCachePerShard+2; id++ {
		if hashAssetID(id)&(assetCacheShards-1) == targetShardIdx {
			sameShardIDs = append(sameShardIDs, id)
		}
	}
	hotID := sameShardIDs[0]
	coldID := sameShardIDs[1]
	for i := 0; i < assetCachePerShard; i++ {
		id := sameShardIDs[i]
		r.putCached(id, AssetMeta{AssetID: id, LibraryID: 1})
	}
	// Touch hotID (oldest inserted) -> marks visited.
	if _, _, hit := r.getCached(hotID); !hit {
		t.Fatalf("expected hit on hotID=%d before eviction", hotID)
	}
	// Insert one more entry into the full shard -> must evict coldID, NOT hotID.
	extraID := sameShardIDs[assetCachePerShard]
	r.putCached(extraID, AssetMeta{AssetID: extraID, LibraryID: 1})
	if _, _, hit := r.getCached(hotID); !hit {
		t.Fatalf("SIEVE failed: touched hotID=%d was evicted", hotID)
	}
	if _, _, hit := r.getCached(coldID); hit {
		t.Fatalf("SIEVE failed: untouched coldID=%d should have been evicted", coldID)
	}
}

func TestDirectMetaCannotPoisonFullAssetOrRefreshItsTTL(t *testing.T) {
	r := NewPGAssetResolver(nil, nil)
	now := time.Now()
	r.SetClock(func() time.Time { return now })
	r.SetTTL(time.Minute)
	address := AssetMeta{AssetID: 17, LibraryID: 2, RelPath: "movie.mp4", MediaRevision: 1}
	putDirect := func() {
		r.putAsset(17, false, 0, address, true)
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
	targetShardIdx := hashAssetID(1) & (assetCacheShards - 1)
	var sameShardIDs []int64
	for id := int64(1); len(sameShardIDs) < assetCachePerShard*4; id++ {
		if hashAssetID(id)&(assetCacheShards-1) == targetShardIdx {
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

		itemsLen := r.Stats().CachedItems
		if itemsLen > assetCachePerShard {
			t.Fatalf("round %d: shard items (%d) exceeded cap %d", round, itemsLen, assetCachePerShard)
		}
	}

	// Fill shard past capacity without invalidating and verify strict cap enforcement.
	for _, id := range sameShardIDs {
		r.putCached(id, AssetMeta{AssetID: id, LibraryID: 9})
	}
	itemsLen := r.Stats().CachedItems
	if itemsLen != assetCachePerShard {
		t.Fatalf("after saturation: items=%d, want %d", itemsLen, assetCachePerShard)
	}

	r.InvalidateAll()
	if r.Stats().CachedItems != 0 {
		t.Fatalf("InvalidateAll did not clear shard cleanly")
	}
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

	// Epoch fence: stale putLibraryTargetIfEpoch after InvalidateLibrary must not populate cache.
	_, staleEpoch, _ := r.lookupLibraryTarget(10)
	r.InvalidateLibrary(10)
	r.putLibraryTargetIfEpoch(10, staleEpoch, cachedLibraryTarget{kind: "movie", storageURI: "file:///media/movies"})
	if _, _, ok := r.lookupLibraryTarget(10); ok {
		t.Fatal("stale library target bypassed epoch fence")
	}

	// Fresh epoch populates both libraries and serves O(1) without touching PG.
	_, freshEpoch, _ := r.lookupLibraryTarget(10)
	r.putLibraryTargetIfEpoch(10, freshEpoch, cachedLibraryTarget{kind: "movie", storageURI: "file:///media/movies"})
	r.putLibraryTargetIfEpoch(20, freshEpoch, cachedLibraryTarget{kind: "tv", storageURI: "file:///media/tv"})

	got1, err := r.BackendForLibrary(context.Background(), 10)
	if err != nil || got1 != b1 {
		t.Fatalf("BackendForLibrary(10) = (%v, %v), want b1", got1, err)
	}
	got2, err := r.BackendForLibrary(context.Background(), 20)
	if err != nil || got2 != b2 {
		t.Fatalf("BackendForLibrary(20) = (%v, %v), want b2", got2, err)
	}
	lt1, ok1 := r.libs[10]
	if !ok1 || lt1.kind != "movie" || lt1.storageURI != "file:///media/movies" {
		t.Fatalf("cached target(10) = (%+v, %v), want movie target", lt1, ok1)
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

func TestPG17ReplaceContainerChaptersUnnestPromotesAndPreservesManual(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)

	var libID, assetID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('ChLib', 'movie', '/media/ch') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, container, duration_ms, media_revision, status, probe_source)
		VALUES ($1, 'ep01.mkv', 1024, 1, 'mkv', 1200000, 1, 'active', 'rust')
		RETURNING id`, libID).Scan(&assetID); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	// Seed a manual intro marker at start_ms=0 that must never be overwritten.
	if _, err := pool.Exec(ctx, `
		UPDATE media_assets
		SET markers = '[{"kind":"intro","start_ms":0,"end_ms":45000,"title":"Curated Intro","source":"manual"}]'::jsonb
		WHERE id = $1`, assetID); err != nil {
		t.Fatalf("seed manual intro: %v", err)
	}

	store := NewPGMediaStore(pool)
	chapters := []probe.ChapterFacts{
		{StartMS: 0, EndMS: 90_000, Title: "Opening"},
		{StartMS: 0, EndMS: 85_000, Title: "Opening"}, // duplicate start_ms must deduplicate cleanly
		{StartMS: 90_000, EndMS: 1_100_000, Title: "Main"},
		{StartMS: 1_100_000, EndMS: 1_200_000, Title: "End Credits"},
	}
	if err := store.ReplaceContainerChapters(ctx, assetID, chapters); err != nil {
		t.Fatalf("ReplaceContainerChapters: %v", err)
	}

	var introEnd int64
	var introTitle, introSource string
	if err := pool.QueryRow(ctx, `
		SELECT (m_t.m->>'end_ms')::bigint, COALESCE(m_t.m->>'title',''), COALESCE(m_t.m->>'source','auto')
		FROM media_assets, jsonb_array_elements(markers) AS m_t(m)
		WHERE id = $1 AND m_t.m->>'kind' = 'intro' AND (m_t.m->>'start_ms')::bigint = 0`, assetID).
		Scan(&introEnd, &introTitle, &introSource); err != nil {
		t.Fatalf("query intro marker: %v", err)
	}
	if introSource != "manual" || introEnd != 45_000 || introTitle != "Curated Intro" {
		t.Fatalf("manual intro overwritten: end=%d title=%q source=%q", introEnd, introTitle, introSource)
	}

	var creditsSource string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(m_t.m->>'source','auto')
		FROM media_assets, jsonb_array_elements(markers) AS m_t(m)
		WHERE id = $1 AND m_t.m->>'kind' = 'credits' AND (m_t.m->>'start_ms')::bigint = 1100000`, assetID).
		Scan(&creditsSource); err != nil || creditsSource != "container" {
		t.Fatalf("promoted credits marker = (%q, %v), want ('container', nil)", creditsSource, err)
	}

	var chapCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM media_assets, jsonb_array_elements(markers) AS m_t(m)
		WHERE id = $1 AND m_t.m->>'kind' = 'chapter'`, assetID).Scan(&chapCount); err != nil || chapCount != 3 {
		t.Fatalf("chapter marker count = (%d, %v), want (3, nil)", chapCount, err)
	}
}

type noopBackendOpener struct{}

func (noopBackendOpener) BackendForURI(string) (storage.Backend, error) {
	return storage.NewMemoryBackend(), nil
}

func TestPG17ResolveLibraryTargetExcludesSoftDeletedLibraries(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	var activeID, deletedID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Active', 'movie', '/active') RETURNING id`).Scan(&activeID); err != nil {
		t.Fatalf("insert active lib: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri, deleted_at) VALUES ('Deleted', 'movie', '/deleted', now()) RETURNING id`).Scan(&deletedID); err != nil {
		t.Fatalf("insert deleted lib: %v", err)
	}

	if _, err := ResolveLibraryTarget(ctx, pool, noopBackendOpener{}, activeID); err != nil {
		t.Fatalf("ResolveLibraryTarget(active): %v", err)
	}
	if _, err := ResolveLibraryTarget(ctx, pool, noopBackendOpener{}, deletedID); err == nil {
		t.Fatal("ResolveLibraryTarget(deleted) succeeded, want not-found error")
	}
}

func TestPG17SetEmbeddedSubtitleBlobAndCodecRevisionFence(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)

	var libID, assetID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('SubLib', 'movie', '/media/sub') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, container, duration_ms, media_revision, status, probe_source, streams)
		VALUES ($1, 'sub.mkv', 1024, 1, 'mkv', 60000, 2, 'active', 'rust',
		        '[{"stream_index":0,"kind":"video","codec":"h264"},{"stream_index":2,"kind":"subtitle","codec":"subrip"}]'::jsonb)
		RETURNING id`, libID).Scan(&assetID); err != nil {
		t.Fatalf("insert asset: %v", err)
	}

	store := NewPGExternalSubtitleStore(pool)

	// Stale revision (1 != 2) must be fenced and leave streams unchanged.
	if err := store.SetEmbeddedSubtitleBlobAndCodec(ctx, assetID, 1, 2, "stale-blob-key", "webvtt"); err != nil {
		t.Fatalf("stale SetEmbeddedSubtitleBlobAndCodec: %v", err)
	}
	var raw []byte
	if err := pool.QueryRow(ctx, `SELECT streams FROM media_assets WHERE id = $1`, assetID).Scan(&raw); err != nil {
		t.Fatalf("select streams after stale write: %v", err)
	}
	streams, err := pg.DecodeAssetStreams(raw)
	if err != nil {
		t.Fatalf("DecodeAssetStreams: %v", err)
	}
	if streams[1].BlobKey != "" || streams[1].Codec != "subrip" {
		t.Fatalf("stale revision bypassed fence: %+v", streams[1])
	}

	// Matching revision (2) updates both blob_key and converted codec atomically.
	if err := store.SetEmbeddedSubtitleBlobAndCodec(ctx, assetID, 2, 2, "fresh-blob-key", "webvtt"); err != nil {
		t.Fatalf("matching SetEmbeddedSubtitleBlobAndCodec: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT streams FROM media_assets WHERE id = $1`, assetID).Scan(&raw); err != nil {
		t.Fatalf("select streams after matching write: %v", err)
	}
	streams, err = pg.DecodeAssetStreams(raw)
	if err != nil {
		t.Fatalf("DecodeAssetStreams: %v", err)
	}
	if streams[1].BlobKey != "fresh-blob-key" || streams[1].Codec != "webvtt" {
		t.Fatalf("matching revision did not update blob_key+codec: %+v", streams[1])
	}
}
