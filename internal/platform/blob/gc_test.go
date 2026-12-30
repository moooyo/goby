package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestRunGCMarkAndSweepSafetyAndSidecars(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	cas, err := NewLocalCAS(t.TempDir(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	putWithAge := func(payload string, age time.Duration) (string, int64) {
		t.Helper()
		key, sz, err := cas.PutBytes(ctx, []byte(payload))
		if err != nil {
			t.Fatalf("PutBytes(%q): %v", payload, err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(cas.blobPath(key), ts, ts); err != nil {
			t.Fatalf("Chtimes(%q): %v", payload, err)
		}
		return key, sz
	}

	liveOldKey, _ := putWithAge("live-old-blob", 72*time.Hour)
	recentOrphanKey, _ := putWithAge("recent-inflight-upload", 2*time.Hour)
	oldOrphanKey, oldOrphanSize := putWithAge("stale-orphan-subtitle", 48*time.Hour)
	if err := cas.PutSidecar(ctx, oldOrphanKey, SidecarPGSManifest, []byte(`{"windows":[]}`)); err != nil {
		t.Fatalf("PutSidecar PGS: %v", err)
	}
	if err := cas.PutSidecar(ctx, oldOrphanKey, SidecarASSFonts, []byte(`{"fonts":[]}`)); err != nil {
		t.Fatalf("PutSidecar ASS: %v", err)
	}

	stats, err := RunGC(ctx, GCConfig{
		LiveKeys: func(context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{liveOldKey: {}}, nil
		},
		Targets: []GCTarget{{Name: "derived", Store: cas}},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}

	if stats.LiveKeyCount != 1 || stats.Deleted != 1 || stats.ReclaimedBytes != oldOrphanSize {
		t.Fatalf("GCStats = %+v, want LiveKeyCount=1 Deleted=1 ReclaimedBytes=%d", stats, oldOrphanSize)
	}
	if len(stats.Stores) != 1 {
		t.Fatalf("len(stats.Stores) = %d, want 1", len(stats.Stores))
	}
	st := stats.Stores[0]
	if st.Scanned != 3 || st.Live != 1 || st.SkippedRecent != 1 || st.Deleted != 1 || st.Errors != 0 {
		t.Fatalf("store stats = %+v, want Scanned=3 Live=1 SkippedRecent=1 Deleted=1 Errors=0", st)
	}

	if _, err := cas.Stat(ctx, liveOldKey); err != nil {
		t.Fatalf("live blob deleted: %v", err)
	}
	if _, err := cas.Stat(ctx, recentOrphanKey); err != nil {
		t.Fatalf("recent orphan within MinAge deleted: %v", err)
	}
	if _, err := cas.Stat(ctx, oldOrphanKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old orphan Stat = %v, want ErrNotFound", err)
	}
	for _, suffix := range []string{SidecarPGSManifest, SidecarASSFonts} {
		if _, err := cas.GetSidecar(ctx, oldOrphanKey, suffix); !errors.Is(err, ErrNotFound) {
			t.Fatalf("old orphan sidecar %s = %v, want ErrNotFound", suffix, err)
		}
	}
}

func TestRunGCDryRunDedupAndLiveKeysAbort(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	cas, err := NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	orphanKey, orphanSize, err := cas.PutBytes(ctx, []byte("orphan-to-keep-on-dry-run"))
	if err != nil {
		t.Fatalf("PutBytes: %v", err)
	}
	oldTS := now.Add(-48 * time.Hour)
	if err := os.Chtimes(cas.blobPath(orphanKey), oldTS, oldTS); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	// 1. LiveKeys failure must abort with zero deletions.
	boom := errors.New("pg unavailable")
	if _, err := RunGC(ctx, GCConfig{
		LiveKeys: func(context.Context) (map[string]struct{}, error) { return nil, boom },
		Targets:  []GCTarget{{Name: "derived", Store: cas}},
		Now:      func() time.Time { return now },
	}); !errors.Is(err, boom) {
		t.Fatalf("RunGC(LiveKeys err) = %v, want %v", err, boom)
	}
	if _, err := cas.Stat(ctx, orphanKey); err != nil {
		t.Fatalf("orphan deleted despite LiveKeys failure: %v", err)
	}

	// 2. DryRun reports reclaimable bytes without deleting and deduplicates aliased stores.
	var typedNil *LocalCAS
	stats, err := RunGC(ctx, GCConfig{
		LiveKeys: func(context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{}, nil
		},
		Targets: []GCTarget{
			{Name: "nil-iface", Store: nil},
			{Name: "typed-nil", Store: typedNil},
			{Name: "custom", Store: cas},
			{Name: "artwork-alias", Store: cas},
		},
		DryRun: true,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC(DryRun): %v", err)
	}
	if len(stats.Stores) != 1 || stats.Stores[0].Name != "custom" {
		t.Fatalf("expected aliased store deduplicated to 1 entry, got %+v", stats.Stores)
	}
	if stats.Deleted != 1 || stats.ReclaimedBytes != orphanSize {
		t.Fatalf("DryRun stats = %+v, want Deleted=1 ReclaimedBytes=%d", stats, orphanSize)
	}
	if _, err := cas.Stat(ctx, orphanKey); err != nil {
		t.Fatalf("DryRun deleted orphan blob: %v", err)
	}
}

func TestRunGCDiskReadThroughCacheDeletesOriginAndLocal(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	originNow := now.Add(-48 * time.Hour)
	origin := NewMemoryStore(WithClock(func() time.Time { return originNow }))
	rtc, err := NewDiskReadThroughCache(origin, t.TempDir(), 1<<20)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = rtc.Close() })

	liveKey, _, err := rtc.Put(ctx, bytes.NewReader([]byte("live-custom-poster")))
	if err != nil {
		t.Fatalf("Put live: %v", err)
	}
	orphanKey, orphanSize, err := rtc.Put(ctx, bytes.NewReader([]byte("orphan-custom-poster")))
	if err != nil {
		t.Fatalf("Put orphan: %v", err)
	}
	// Confirm both blobs are present in both origin and local NVMe cache before GC.
	if _, err := rtc.cache.Stat(ctx, orphanKey); err != nil {
		t.Fatalf("expected orphan cached locally: %v", err)
	}

	stats, err := RunGC(ctx, GCConfig{
		LiveKeys: func(context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{liveKey: {}}, nil
		},
		Targets: []GCTarget{{Name: "custom", Store: rtc}},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if stats.Deleted != 1 || stats.ReclaimedBytes != orphanSize {
		t.Fatalf("stats = %+v, want Deleted=1 ReclaimedBytes=%d", stats, orphanSize)
	}
	if _, err := origin.Stat(ctx, orphanKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("origin still holds deleted orphan: %v", err)
	}
	if _, err := rtc.cache.Stat(ctx, orphanKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("local read-through cache still holds deleted orphan: %v", err)
	}
	if _, err := origin.Stat(ctx, liveKey); err != nil {
		t.Fatalf("live key removed from origin: %v", err)
	}
	if _, err := rtc.cache.Stat(ctx, liveKey); err != nil {
		t.Fatalf("live key removed from local cache: %v", err)
	}
}

func TestRunGCPauseCheckYieldsAndRespectsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store := NewMemoryStore(WithClock(func() time.Time { return now.Add(-48 * time.Hour) }))
	if _, _, err := store.Put(ctx, bytes.NewReader([]byte("pause-blob"))); err != nil {
		t.Fatalf("Put: %v", err)
	}

	var checks atomic.Int32
	_, err := RunGC(ctx, GCConfig{
		LiveKeys: func(context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{}, nil
		},
		Targets: []GCTarget{{Name: "mem", Store: store}},
		Now:     func() time.Time { return now },
		PauseCheck: func() bool {
			if checks.Add(1) == 1 {
				cancel()
			}
			return true
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunGC canceled during pause = %v, want context.Canceled", err)
	}
	if checks.Load() < 1 {
		t.Fatal("expected PauseCheck to be consulted")
	}
}

func TestPG17CollectPGLiveBlobKeysAndGC(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)

	derivedCAS, err := NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	pgCustom := NewPGCustomBlobStore(pool)
	customRTC, err := NewDiskReadThroughCache(pgCustom, t.TempDir(), 4<<20)
	if err != nil {
		t.Fatalf("NewDiskReadThroughCache: %v", err)
	}
	t.Cleanup(func() { _ = customRTC.Close() })

	now := time.Now().UTC()
	oldTS := now.Add(-72 * time.Hour)

	putDerived := func(data string, age time.Duration) string {
		t.Helper()
		k, _, err := derivedCAS.PutBytes(ctx, []byte(data))
		if err != nil {
			t.Fatalf("derivedCAS.PutBytes: %v", err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(derivedCAS.blobPath(k), ts, ts); err != nil {
			t.Fatalf("Chtimes derived: %v", err)
		}
		return k
	}
	putCustom := func(data string, age time.Duration) string {
		t.Helper()
		k, _, err := customRTC.Put(ctx, bytes.NewReader([]byte(data)))
		if err != nil {
			t.Fatalf("customRTC.Put: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE custom_blobs SET updated_at = $2 WHERE key = $1`, k, now.Add(-age)); err != nil {
			t.Fatalf("backdate custom_blobs: %v", err)
		}
		return k
	}

	// Authoritative live keys across all 7 PG sources.
	liveArtworkKey := putCustom("active-movie-poster", 72*time.Hour)
	livePreviewKey := putDerived("active-stage-preview", 72*time.Hour)
	liveCollectionKey := putCustom("collection-poster", 72*time.Hour)
	liveEntityKey := putCustom("person-portrait", 72*time.Hour)
	liveStreamKey := putDerived("extracted-subtitle-ass", 72*time.Hour)
	liveAttachmentKey := putDerived("embedded-font-ttf", 72*time.Hour)
	liveTimelineKey := putDerived("timeline-analysis-json", 72*time.Hour)

	// Soft-deleted item artwork & preview must NOT be kept alive.
	deletedArtworkKey := putCustom("soft-deleted-movie-poster", 72*time.Hour)
	deletedPreviewKey := putDerived("soft-deleted-stage-preview", 72*time.Hour)

	// Unreferenced orphans (one old -> delete, one recent -> keep).
	oldDerivedOrphan := putDerived("old-derived-orphan", 72*time.Hour)
	recentDerivedOrphan := putDerived("recent-derived-orphan", 1*time.Hour)
	oldCustomOrphan := putCustom("old-custom-orphan", 72*time.Hour)
	recentCustomOrphan := putCustom("recent-custom-orphan", 1*time.Hour)
	orphanEntityKey := putCustom("orphan-entity-portrait", 72*time.Hour)
	staleMissingBIFKey := putDerived("stale-missing-bif", 72*time.Hour)
	recentMissingBIFKey := putDerived("recent-missing-bif", 72*time.Hour)

	// Place one stale (>1h) and one fresh (.tmp) staging file in derivedCAS and customRTC.
	staleTmpDerived := filepath.Join(derivedCAS.tmpDir, "put-stale-crash")
	freshTmpDerived := filepath.Join(derivedCAS.tmpDir, "put-inflight")
	staleTmpCustom := filepath.Join(customRTC.cache.tmpDir, "put-sidecar-stale")
	for p, age := range map[string]time.Duration{
		staleTmpDerived: 3 * time.Hour,
		freshTmpDerived: 5 * time.Minute,
		staleTmpCustom:  3 * time.Hour,
	} {
		if err := os.WriteFile(p, []byte("tmp-payload"), 0o640); err != nil {
			t.Fatalf("write tmp %s: %v", p, err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("chtimes tmp %s: %v", p, err)
		}
	}

	// Seed PG rows covering all 7 live sources + soft-deleted item + orphaned entity + missing assets.
	var libID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('gc-test-lib', 'movie', 'file:///tmp/gc-test-lib')
		RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	var activeItemID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, artwork, stage_previews)
		VALUES (
			$1, 'movie', 'active-movie', 'Active Movie', 'active movie',
			jsonb_build_object('poster', $2::text, 'invalid', 'not-a-sha256'),
			jsonb_build_array(jsonb_build_object('slug', 'p1', 'blob_key', $3::text), jsonb_build_object('slug', 'bad', 'blob_key', 'short'))
		) RETURNING id`, libID, liveArtworkKey, livePreviewKey).Scan(&activeItemID); err != nil {
		t.Fatalf("insert active catalog_item: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, artwork, stage_previews, deleted_at)
		VALUES (
			$1, 'movie', 'deleted-movie', 'Deleted Movie', 'deleted movie',
			jsonb_build_object('poster', $2::text),
			jsonb_build_array(jsonb_build_object('slug', 'p2', 'blob_key', $3::text)),
			$4
		)`, libID, deletedArtworkKey, deletedPreviewKey, oldTS); err != nil {
		t.Fatalf("insert soft-deleted catalog_item: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO collections (kind, visibility, title, sort_title, poster_blob_key)
		VALUES ('boxset', 'public', 'Trilogy', 'trilogy', $1)`, liveCollectionKey); err != nil {
		t.Fatalf("insert collection: %v", err)
	}
	var liveEntityID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO entities (kind, name, norm_name, image_blob_key)
		VALUES ('person', 'Ada Lovelace', 'ada lovelace', $1)
		RETURNING id`, liveEntityKey).Scan(&liveEntityID); err != nil {
		t.Fatalf("insert live entity: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO item_entities (item_id, entity_id, role)
		VALUES ($1, $2, 'director')`, activeItemID, liveEntityID); err != nil {
		t.Fatalf("link live entity: %v", err)
	}
	var orphanEntityID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO entities (kind, name, norm_name, image_blob_key)
		VALUES ('person', 'Orphan Actor', 'orphan actor', $1)
		RETURNING id`, orphanEntityKey).Scan(&orphanEntityID); err != nil {
		t.Fatalf("insert orphan entity: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_assets (
			library_id, rel_path, file_size, mtime_ns, streams, attachments, timeline_analysis_blob_key
		) VALUES (
			$1, 'active.mkv', 1024, 1,
			jsonb_build_array(jsonb_build_object('stream_index', 2, 'kind', 'subtitle', 'blob_key', $2::text)),
			jsonb_build_array(jsonb_build_object('filename', 'f.ttf', 'blob_key', $3::text)),
			$4
		)`, libID, liveStreamKey, liveAttachmentKey, liveTimelineKey); err != nil {
		t.Fatalf("insert active media_asset: %v", err)
	}
	// Expired (45-day-old) missing asset with an attached version + segment, plus a recent (5-day-old) missing asset.
	var staleMissingAssetID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (
			library_id, rel_path, file_size, mtime_ns, status, attachments, updated_at
		) VALUES (
			$1, 'gone-old.mkv', 1024, 1, 'missing',
			jsonb_build_array(jsonb_build_object('filename', 'trickplay.bif', 'blob_key', $2::text)),
			$3
		) RETURNING id`, libID, staleMissingBIFKey, now.Add(-45*24*time.Hour)).Scan(&staleMissingAssetID); err != nil {
		t.Fatalf("insert stale missing asset: %v", err)
	}
	var staleVerID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_versions (item_id, label, is_default, primary_asset_id)
		VALUES ($1, 'old-missing', FALSE, $2)
		RETURNING id`, activeItemID, staleMissingAssetID).Scan(&staleVerID); err != nil {
		t.Fatalf("insert stale version: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
		VALUES ($1, 0, $2, 0, 1000)`, staleVerID, staleMissingAssetID); err != nil {
		t.Fatalf("insert stale segment: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_assets (
			library_id, rel_path, file_size, mtime_ns, status, attachments, updated_at
		) VALUES (
			$1, 'gone-recent.mkv', 1024, 1, 'missing',
			jsonb_build_array(jsonb_build_object('filename', 'trickplay.bif', 'blob_key', $2::text)),
			$3
		)`, libID, recentMissingBIFKey, now.Add(-5*24*time.Hour)); err != nil {
		t.Fatalf("insert recent missing asset: %v", err)
	}

	// Prune stale PG state first (>30d missing assets, empty media_versions, orphan entities).
	pruneStats, err := PruneStalePGState(ctx, pool, now, DefaultMissingAssetRetention)
	if err != nil {
		t.Fatalf("PruneStalePGState: %v", err)
	}
	if pruneStats.MissingAssetsDeleted != 1 || pruneStats.OrphanVersionsDeleted != 1 || pruneStats.OrphanEntitiesDeleted != 1 {
		t.Fatalf("PruneStalePGState = %+v, want {1, 1, 1}", pruneStats)
	}

	// Verify CollectPGLiveBlobKeys returns the 7 active keys + recentMissingBIFKey (retained for relocation).
	live, err := CollectPGLiveBlobKeys(ctx, pool)
	if err != nil {
		t.Fatalf("CollectPGLiveBlobKeys: %v", err)
	}
	wantLive := []string{
		liveArtworkKey, livePreviewKey, liveCollectionKey, liveEntityKey,
		liveStreamKey, liveAttachmentKey, liveTimelineKey, recentMissingBIFKey,
	}
	if len(live) != len(wantLive) {
		t.Fatalf("CollectPGLiveBlobKeys count = %d, want %d (keys=%v)", len(live), len(wantLive), live)
	}
	for _, k := range wantLive {
		if _, ok := live[k]; !ok {
			t.Fatalf("CollectPGLiveBlobKeys missing expected live key %s", k)
		}
	}
	for _, k := range []string{deletedArtworkKey, deletedPreviewKey, oldDerivedOrphan, oldCustomOrphan, orphanEntityKey, staleMissingBIFKey, "not-a-sha256", strings.Repeat("Z", 64)} {
		if _, ok := live[k]; ok {
			t.Fatalf("CollectPGLiveBlobKeys unexpectedly included %s", k)
		}
	}

	// Run full GC across both derived LocalCAS and custom DiskReadThroughCache(PGCustomBlobStore).
	stats, err := RunGC(ctx, GCConfig{
		LiveKeys: func(ctx context.Context) (map[string]struct{}, error) {
			return CollectPGLiveBlobKeys(ctx, pool)
		},
		Targets: []GCTarget{
			{Name: "derived", Store: derivedCAS},
			{Name: "custom", Store: customRTC},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	// Expected deletions: derived(deletedPreviewKey, oldDerivedOrphan, staleMissingBIFKey)=3
	// + custom(deletedArtworkKey, oldCustomOrphan, orphanEntityKey)=3 -> 6 blobs, plus 2 stale .tmp files.
	if stats.Deleted != 6 || stats.TmpDeleted != 2 {
		t.Fatalf("RunGC stats = %+v, want Deleted=6 TmpDeleted=2", stats)
	}
	if _, err := os.Stat(staleTmpDerived); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale derived .tmp removed, err=%v", err)
	}
	if _, err := os.Stat(staleTmpCustom); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale custom-cache .tmp removed, err=%v", err)
	}
	if _, err := os.Stat(freshTmpDerived); err != nil {
		t.Fatalf("expected fresh in-flight .tmp preserved, err=%v", err)
	}

	for _, k := range []string{livePreviewKey, liveStreamKey, liveAttachmentKey, liveTimelineKey, recentMissingBIFKey, recentDerivedOrphan} {
		if _, err := derivedCAS.Stat(ctx, k); err != nil {
			t.Fatalf("expected derived key %s to survive GC: %v", k, err)
		}
	}
	for _, k := range []string{deletedPreviewKey, oldDerivedOrphan, staleMissingBIFKey} {
		if _, err := derivedCAS.Stat(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected derived orphan %s deleted, got %v", k, err)
		}
	}
	for _, k := range []string{liveArtworkKey, liveCollectionKey, liveEntityKey, recentCustomOrphan} {
		if _, err := pgCustom.Stat(ctx, k); err != nil {
			t.Fatalf("expected custom key %s to survive GC in PG: %v", k, err)
		}
	}
	for _, k := range []string{deletedArtworkKey, oldCustomOrphan, orphanEntityKey} {
		if _, err := pgCustom.Stat(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected custom orphan %s deleted from PG, got %v", k, err)
		}
	if _, err := customRTC.cache.Stat(ctx, k); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected custom orphan %s invalidated from local cache, got %v", k, err)
	}
}
}

func TestRunGCSweepsStaleTmpFiles(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	cas, err := NewLocalCAS(t.TempDir(), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	stale1 := filepath.Join(cas.tmpDir, "put-abandoned-1")
	stale2 := filepath.Join(cas.tmpDir, "put-sidecar-abandoned-2")
	fresh := filepath.Join(cas.tmpDir, "put-inflight")
	for p, age := range map[string]time.Duration{
		stale1: 2 * time.Hour,
		stale2: 2 * time.Hour,
		fresh:  10 * time.Minute,
	} {
		if err := os.WriteFile(p, []byte("0123456789"), 0o640); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatalf("chtimes %s: %v", p, err)
		}
	}

	stats, err := RunGC(ctx, GCConfig{
		LiveKeys: func(context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		Targets:  []GCTarget{{Name: "cas", Store: cas}},
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if stats.TmpDeleted != 2 || stats.ReclaimedBytes != 20 {
		t.Fatalf("RunGC tmp stats = %+v, want TmpDeleted=2 ReclaimedBytes=20", stats)
	}
	if _, err := os.Stat(stale1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s removed, err=%v", stale1, err)
	}
	if _, err := os.Stat(stale2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s removed, err=%v", stale2, err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("expected fresh %s preserved, err=%v", fresh, err)
	}
}
