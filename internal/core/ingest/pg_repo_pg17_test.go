package ingest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestPG17UnifiedBulkUpsertBatchAllShapes(t *testing.T) {
	pools := pgtest.OpenPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	direct := pools.Background

	var movieLibID, tvLibID, musicLibID int64
	if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', '/media/movies') RETURNING id`).Scan(&movieLibID); err != nil {
		t.Fatalf("insert movie lib: %v", err)
	}
	if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('TV', 'tv', '/media/tv') RETURNING id`).Scan(&tvLibID); err != nil {
		t.Fatalf("insert tv lib: %v", err)
	}
	if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Music', 'music', '/media/music') RETURNING id`).Scan(&musicLibID); err != nil {
		t.Fatalf("insert music lib: %v", err)
	}

	repo := NewPGRepository(direct)

	// 1. Movies: flat movie + multi-version + multi-part + streams + chapters + external IDs.
	movieBatch := IngestBatch{
		Assets: []ScannedAsset{
			{
				RelPath:     "Dune (2021)/Dune (2021) - 1080p.mkv",
				FileSize:    4_000_000,
				MtimeNS:     1000,
				Fingerprint: "fp-dune-1080p",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:dune:2021",
					Title:        "Dune",
					SortTitle:    "dune",
					ReleaseYear:  2021,
					VersionLabel: "1080p",
					ExternalIDs:  map[string]string{"tmdb": "438631"},
				},
				Facts: probe.AssetFacts{
					Container:  "mkv",
					DurationMS: 9_300_000,
					BitrateBPS: 12_000_000,
					Streams: []probe.StreamFacts{
						{Index: 0, Kind: "video", Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10},
						{Index: 1, Kind: "audio", Codec: "aac", Channels: 6, Language: "eng", IsDefault: true},
					},
					Chapters: []probe.ChapterFacts{
						{StartMS: 0, EndMS: 600_000, Title: "Opening"},
					},
				},
			},
			{
				RelPath:     "Dune (2021)/Dune (2021) - 4K.mkv",
				FileSize:    8_000_000,
				MtimeNS:     1001,
				Fingerprint: "fp-dune-4k",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:dune:2021",
					Title:        "Dune",
					SortTitle:    "dune",
					ReleaseYear:  2021,
					VersionLabel: "4K",
				},
				Facts: probe.AssetFacts{Container: "mkv", DurationMS: 9_300_000},
			},
			{
				RelPath:     "LOTR (2001)/LOTR cd1.mp4",
				FileSize:    2_000_000,
				MtimeNS:     1002,
				Fingerprint: "fp-lotr-1",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:lotr:2001",
					Title:        "LOTR",
					SortTitle:    "lotr",
					ReleaseYear:  2001,
					PartIndex:    0,
				},
				Facts: probe.AssetFacts{Container: "mp4", DurationMS: 5_000_000},
			},
			{
				RelPath:     "LOTR (2001)/LOTR cd2.mp4",
				FileSize:    2_100_000,
				MtimeNS:     1003,
				Fingerprint: "fp-lotr-2",
				Parsed: ParsedMedia{
					Kind:         ItemKindMovie,
					CanonicalKey: "movie:lotr:2001",
					Title:        "LOTR",
					SortTitle:    "lotr",
					ReleaseYear:  2001,
					PartIndex:    1,
				},
				Facts: probe.AssetFacts{Container: "mp4", DurationMS: 5_400_000},
			},
		},
	}

	movieRecs, err := repo.UpsertBatch(ctx, movieLibID, movieBatch)
	if err != nil {
		t.Fatalf("UpsertBatch(movies): %v", err)
	}
	if len(movieRecs) != 4 {
		t.Fatalf("len(movieRecs) = %d, want 4", len(movieRecs))
	}

	var movieItems, movieVersions, movieAssets, movieSegs, movieStreams, movieMarkers, movieExtIDs int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM catalog_items WHERE library_id = $1`, movieLibID).Scan(&movieItems)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_versions mv JOIN catalog_items ci ON ci.id = mv.item_id WHERE ci.library_id = $1`, movieLibID).Scan(&movieVersions)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE library_id = $1`, movieLibID).Scan(&movieAssets)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM playable_segments ps JOIN media_assets ma ON ma.id = ps.asset_id WHERE ma.library_id = $1`, movieLibID).Scan(&movieSegs)
	_ = direct.QueryRow(ctx, `SELECT COALESCE(SUM(jsonb_array_length(streams)), 0) FROM media_assets WHERE library_id = $1`, movieLibID).Scan(&movieStreams)
	_ = direct.QueryRow(ctx, `SELECT COALESCE(SUM(jsonb_array_length(markers)), 0) FROM media_assets WHERE library_id = $1`, movieLibID).Scan(&movieMarkers)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM catalog_item_external_ids e JOIN catalog_items ci ON ci.id = e.item_id WHERE ci.library_id = $1`, movieLibID).Scan(&movieExtIDs)
	if movieItems != 2 || movieVersions != 3 || movieAssets != 4 || movieSegs != 4 || movieStreams != 2 || movieMarkers != 1 || movieExtIDs != 1 {
		t.Fatalf("unexpected movie counts: items=%d versions=%d assets=%d segs=%d streams=%d markers=%d ext=%d",
			movieItems, movieVersions, movieAssets, movieSegs, movieStreams, movieMarkers, movieExtIDs)
	}

	// 2. TV: single episode + multi-episode S01E02-E03 with chapter-aligned slices.
	tvBatch := IngestBatch{
		Assets: []ScannedAsset{
			{
				RelPath:     "Andor/Season 01/Andor - S01E01.mkv",
				FileSize:    1_000_000,
				MtimeNS:     2000,
				Fingerprint: "fp-andor-e1",
				Parsed: ParsedMedia{
					Kind:               ItemKindEpisode,
					CanonicalKey:       "tv:andor:s01e01",
					Title:              "Kassa",
					SortTitle:          "kassa",
					SeriesCanonicalKey: "tv:andor",
					SeriesTitle:        "Andor",
					SeriesSortTitle:    "andor",
					SeasonCanonicalKey: "tv:andor:s01",
					SeasonTitle:        "Season 1",
					SeasonNumber:       1,
					EpisodeNumber:      1,
					ExternalIDs:        map[string]string{"tmdb": "83867"},
				},
				Facts: probe.AssetFacts{Container: "mkv", DurationMS: 2_400_000},
			},
			{
				RelPath:     "Andor/Season 01/Andor - S01E02-E03.mkv",
				FileSize:    2_000_000,
				MtimeNS:     2001,
				Fingerprint: "fp-andor-e23",
				Parsed: ParsedMedia{
					Kind:               ItemKindEpisode,
					CanonicalKey:       "tv:andor:s01e02",
					Title:              "Double Episode",
					SortTitle:          "double episode",
					SeriesCanonicalKey: "tv:andor",
					SeriesTitle:        "Andor",
					SeriesSortTitle:    "andor",
					SeasonCanonicalKey: "tv:andor:s01",
					SeasonTitle:        "Season 1",
					SeasonNumber:       1,
					EpisodeNumber:      2,
					EndEpisodeNumber:   3,
				},
				Facts: probe.AssetFacts{
					Container:  "mkv",
					DurationMS: 4_800_000,
					Chapters: []probe.ChapterFacts{
						{StartMS: 0, EndMS: 2_300_000, Title: "Ep 2"},
						{StartMS: 2_300_000, EndMS: 4_800_000, Title: "Ep 3"},
					},
				},
			},
		},
	}

	tvRecs, err := repo.UpsertBatch(ctx, tvLibID, tvBatch)
	if err != nil {
		t.Fatalf("UpsertBatch(tv): %v", err)
	}
	if len(tvRecs) != 3 {
		t.Fatalf("len(tvRecs) = %d, want 3 (1 single + 2 expanded multi-episode)", len(tvRecs))
	}

	var tvAssetCount, tvSegCount int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE library_id = $1`, tvLibID).Scan(&tvAssetCount)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM playable_segments ps JOIN media_assets ma ON ma.id = ps.asset_id WHERE ma.library_id = $1`, tvLibID).Scan(&tvSegCount)
	if tvAssetCount != 2 || tvSegCount != 3 {
		t.Fatalf("unexpected tv asset/seg counts: assets=%d segs=%d, want (2, 3)", tvAssetCount, tvSegCount)
	}

	// Verify multi-episode segments are contiguous and non-overlapping [0, 2300000) and [2300000, 4800000).
	rows, err := direct.Query(ctx, `
		SELECT ps.start_ms, ps.end_ms
		FROM playable_segments ps
		JOIN media_assets ma ON ma.id = ps.asset_id
		WHERE ma.rel_path = 'Andor/Season 01/Andor - S01E02-E03.mkv'
		ORDER BY ps.start_ms ASC`)
	if err != nil {
		t.Fatalf("query multi-ep segments: %v", err)
	}
	var gotSlices [][2]int64
	for rows.Next() {
		var s, e int64
		if err := rows.Scan(&s, &e); err != nil {
			rows.Close()
			t.Fatalf("scan multi-ep slice: %v", err)
		}
		gotSlices = append(gotSlices, [2]int64{s, e})
	}
	rows.Close()
	if len(gotSlices) != 2 || gotSlices[0] != [2]int64{0, 2_300_000} || gotSlices[1] != [2]int64{2_300_000, 4_800_000} {
		t.Fatalf("multi-episode slices = %v, want [[0 2300000] [2300000 4800000]]", gotSlices)
	}

	// Verify live indexed ordering counts for both series and season (3 active episodes each).
	var seriesTotal, seasonTotal int
	if err := direct.QueryRow(ctx, `
		SELECT COUNT(DISTINCT co.item_id)::int
		FROM catalog_items c
		JOIN catalog_orderings co ON co.series_id = c.id AND co.scheme = 'aired'
		JOIN catalog_items child ON child.id = co.item_id AND child.deleted_at IS NULL AND child.kind = 'episode'
		WHERE c.library_id = $1 AND c.kind = 'series'`, tvLibID).Scan(&seriesTotal); err != nil {
		t.Fatalf("count series episodes: %v", err)
	}
	if err := direct.QueryRow(ctx, `
		SELECT COUNT(DISTINCT co.item_id)::int
		FROM catalog_items c
		JOIN catalog_orderings co ON co.parent_id = c.id AND co.scheme = 'aired'
		JOIN catalog_items child ON child.id = co.item_id AND child.deleted_at IS NULL AND child.kind = 'episode'
		WHERE c.library_id = $1 AND c.kind = 'season'`, tvLibID).Scan(&seasonTotal); err != nil {
		t.Fatalf("count season episodes: %v", err)
	}
	if seriesTotal != 3 || seasonTotal != 3 {
		t.Fatalf("live ordering counts series=%d season=%d, want (3, 3)", seriesTotal, seasonTotal)
	}

	// 3. Music album + tracks + idempotent re-upsert.
	musicBatch := IngestBatch{
		Assets: []ScannedAsset{
			{
				RelPath:     "Daft Punk/Discovery/01 One More Time.flac",
				FileSize:    30_000_000,
				MtimeNS:     3000,
				Fingerprint: "fp-dp-1",
				Parsed: ParsedMedia{
					Kind:              ItemKindTrack,
					CanonicalKey:      "music:discovery:d1t01",
					Title:             "One More Time",
					SortTitle:         "one more time",
					AlbumCanonicalKey: "music:discovery",
					AlbumTitle:        "Discovery",
					AlbumSortTitle:    "discovery",
					DiscNumber:        1,
					TrackNumber:       1,
				},
				Facts: probe.AssetFacts{Container: "flac", DurationMS: 320_000},
			},
			{
				RelPath:     "Daft Punk/Discovery/02 Aerodynamic.flac",
				FileSize:    25_000_000,
				MtimeNS:     3001,
				Fingerprint: "fp-dp-2",
				Parsed: ParsedMedia{
					Kind:              ItemKindTrack,
					CanonicalKey:      "music:discovery:d1t02",
					Title:             "Aerodynamic",
					SortTitle:         "aerodynamic",
					AlbumCanonicalKey: "music:discovery",
					AlbumTitle:        "Discovery",
					AlbumSortTitle:    "discovery",
					DiscNumber:        1,
					TrackNumber:       2,
				},
				Facts: probe.AssetFacts{Container: "flac", DurationMS: 212_000},
			},
		},
	}
	if _, err := repo.UpsertBatch(ctx, musicLibID, musicBatch); err != nil {
		t.Fatalf("UpsertBatch(music): %v", err)
	}
	// Re-running the exact same batch must be idempotent and preserve counts.
	if _, err := repo.UpsertBatch(ctx, musicLibID, musicBatch); err != nil {
		t.Fatalf("UpsertBatch(music repeat): %v", err)
	}
	var albumTotal int
	if err := direct.QueryRow(ctx, `
		SELECT COUNT(DISTINCT co.item_id)::int
		FROM catalog_items c
		JOIN catalog_orderings co ON co.parent_id = c.id AND co.scheme = 'aired'
		JOIN catalog_items child ON child.id = co.item_id AND child.deleted_at IS NULL AND child.kind = 'track'
		WHERE c.library_id = $1 AND c.kind = 'album'`, musicLibID).Scan(&albumTotal); err != nil {
		t.Fatalf("count music album tracks: %v", err)
	}
	if albumTotal != 2 {
		t.Fatalf("live music album track count = %d, want 2", albumTotal)
	}

	// Verify all upserted catalog items received search_updated_at timestamps.
	var stamped int
	if err := direct.QueryRow(ctx, `SELECT count(*) FROM catalog_items WHERE search_updated_at IS NOT NULL`).Scan(&stamped); err != nil {
		t.Fatalf("count search_updated_at: %v", err)
	}
	if stamped == 0 {
		t.Fatalf("expected upserted catalog_items to stamp search_updated_at")
	}
}

type failingPGTxQueue struct {
	*jobs.PGQueue
	fail bool
}

func (f *failingPGTxQueue) EnqueueBatchTx(ctx context.Context, tx pgx.Tx, reqs []jobs.EnqueueRequest) (int, error) {
	if f.fail {
		return 0, errors.New("injected pg tx enqueue failure")
	}
	return f.PGQueue.EnqueueBatchTx(ctx, tx, reqs)
}

func TestPG17Wave1AScopedPrefixETagDurableJobsAndCuration(t *testing.T) {
	pools := pgtest.OpenPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	direct := pools.Background

	var libID int64
	if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', '/media/movies') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}

	repo := NewPGRepository(direct)
	pgQueue := jobs.NewPGQueue(direct)
	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC).UnixNano()

	// 1. Atomic transactional rollback on EnqueueBatchTx failure, then healthy commit.
	_ = mem.Put("Dune/Dune (2021) - 1080p.mkv", []byte("dune-1080p-bytes"), t0, `"etag-1080-v1"`)
	_ = mem.Put("Dune/Dune (2021) - 4K.mkv", []byte("dune-4k-bytes"), t0, `"etag-4k-v1"`)
	_ = mem.Put("Dune Extended/Extra (2021).mkv", []byte("dune-ext-bytes"), t0, `"etag-ext-v1"`)
	_ = mem.Put("Dune0/Zero (2021).mkv", []byte("dune-zero-bytes"), t0, `"etag-zero-v1"`)
	_ = mem.Put("Dune_2/Under (2021).mkv", []byte("dune-under-bytes"), t0, `"etag-under-v1"`)
	_ = mem.Put("Incoming/CrossDir (2024).mkv", []byte("cross-dir-move-bytes"), t0, `"etag-cross-v1"`)

	failTxQ := &failingPGTxQueue{PGQueue: pgQueue, fail: true}
	txScanner := NewScanner(repo, failTxQ, nil, ScannerConfig{Workers: 2, BatchSize: 16})
	if _, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Backend: mem}); err == nil {
		t.Fatal("expected atomic scan to fail on EnqueueBatchTx error")
	}
	var assetCnt, jobCnt int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE library_id = $1`, libID).Scan(&assetCnt)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM jobs`).Scan(&jobCnt)
	if assetCnt != 0 || jobCnt != 0 {
		t.Fatalf("after failed atomic tx: assets=%d jobs=%d, want (0, 0)", assetCnt, jobCnt)
	}

	failTxQ.fail = false
	stCold, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Backend: mem})
	if err != nil || stCold.Upserted != 6 || stCold.JobsEnqueued == 0 {
		t.Fatalf("healthy atomic scan: stats=%+v err=%v", stCold, err)
	}

	// 2. Prefix query boundary accuracy (Dune vs Dune Extended / Dune0 / Dune_2) + DB ETag persistence.
	page, err := repo.LoadExistingAssetsPage(ctx, libID, "Dune", "", 3)
	scoped := make(map[string]ExistingAsset)
	for _, row := range page.Assets {
		scoped[row.RelPath] = row
	}
	if err != nil {
		t.Fatalf("LoadExistingAssetsPage(Dune): %v", err)
	}
	if len(scoped) != 2 {
		t.Fatalf("LoadExistingAssetsPage(Dune) returned %d rows (%+v), want exactly 2", len(scoped), scoped)
	}
	if scoped["Dune/Dune (2021) - 4K.mkv"].ETag != `"etag-4k-v1"` {
		t.Fatalf("loaded ETag = %q, want %q", scoped["Dune/Dune (2021) - 4K.mkv"].ETag, `"etag-4k-v1"`)
	}

	// Change ONLY ETag (same size, same mtime) -> prefix scan must detect change & persist new ETag.
	_ = mem.Put("Dune/Dune (2021) - 4K.mkv", []byte("dune-4k-bytes"), t0, `"etag-4k-v2"`)
	stETag, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Dune", Backend: mem})
	if err != nil || stETag.Upserted != 1 || stETag.UnchangedSkipped != 1 {
		t.Fatalf("ETag-only change prefix scan: stats=%+v err=%v", stETag, err)
	}
	scopedAfter, err := repo.LoadExistingAssetsPage(ctx, libID, "Dune/Dune (2021) - 4K.mkv", "", 2)
	if err != nil || len(scopedAfter.Assets) != 1 || scopedAfter.Assets[0].ETag != `"etag-4k-v2"` {
		t.Fatalf("single-file prefix reload after ETag change = (%+v, %v)", scopedAfter, err)
	}

	// 3. Cross-directory rename fallback during prefix scan.
	var origCrossAssetID int64
	_ = direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'Incoming/CrossDir (2024).mkv'`, libID).Scan(&origCrossAssetID)
	_ = mem.Delete("Incoming/CrossDir (2024).mkv")
	_ = mem.Put("Dune/CrossDir (2024).mkv", []byte("cross-dir-move-bytes"), t0+5000, `"etag-cross-v2"`)
	stMove, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Dune", Backend: mem})
	if err != nil || stMove.Relocated != 1 || stMove.Upserted != 0 {
		t.Fatalf("cross-dir prefix rename scan: stats=%+v err=%v", stMove, err)
	}
	var movedID int64
	var movedETag string
	if err := direct.QueryRow(ctx, `SELECT id, etag FROM media_assets WHERE library_id = $1 AND rel_path = 'Dune/CrossDir (2024).mkv'`, libID).Scan(&movedID, &movedETag); err != nil {
		t.Fatalf("query relocated asset: %v", err)
	}
	if movedID != origCrossAssetID || movedETag != `"etag-cross-v2"` {
		t.Fatalf("relocated asset = (id=%d, etag=%q), want (id=%d, etag=%q)", movedID, movedETag, origCrossAssetID, `"etag-cross-v2"`)
	}

	// 4. Atomic transactional rollback on queue failure leaves zero partial assets or jobs,
	//    and the subsequent healthy scan commits assets + coalesced jobs cleanly.
	if _, err := direct.Exec(ctx, `DELETE FROM jobs`); err != nil {
		t.Fatalf("clear jobs: %v", err)
	}
	_ = mem.Put("Recover/JobRecover (2024).mkv", []byte("recover-job-bytes"), t0, `"etag-rec-1"`)
	failTxQ.fail = true
	if _, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Recover", Backend: mem}); err == nil {
		t.Fatal("expected atomic scan to fail on EnqueueBatchTx error")
	}
	var recCnt int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE library_id = $1 AND rel_path = 'Recover/JobRecover (2024).mkv'`, libID).Scan(&recCnt)
	if recCnt != 0 {
		t.Fatalf("rolled-back asset count = %d, want 0", recCnt)
	}
	failTxQ.fail = false
	stRec, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Recover", Backend: mem})
	if err != nil || stRec.JobsEnqueued < 1 || stRec.PendingProbe != 1 {
		t.Fatalf("healthy recovery rescan: stats=%+v err=%v", stRec, err)
	}
	stRecWarm, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Recover", Backend: mem})
	if err != nil || stRecWarm.UnchangedSkipped != 1 || stRecWarm.JobsEnqueued != 0 {
		t.Fatalf("warm rescan after recovery: stats=%+v err=%v", stRecWarm, err)
	}

	// 5. Manual split preservation + anti-hijack in PostgreSQL.
	var duneItemID, ver4KID, asset4KID int64
	if err := direct.QueryRow(ctx, `
		SELECT mv.item_id, ps.version_id, ma.id
		FROM media_assets ma
		JOIN playable_segments ps ON ps.asset_id = ma.id
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE ma.library_id = $1 AND ma.rel_path = 'Dune/Dune (2021) - 4K.mkv'
		ORDER BY ps.version_id ASC, ps.part_index ASC
		LIMIT 1`, libID).Scan(&duneItemID, &ver4KID, &asset4KID); err != nil {
		t.Fatalf("query dune 4k binding: %v", err)
	}
	var splitItemID int64
	if err := direct.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		VALUES ($1, 'movie', $2, 'Dune 4K Special', 'dune 4k special', 2021)
		RETURNING id`, libID, "split:1:2").Scan(&splitItemID); err != nil {
		t.Fatalf("insert split item: %v", err)
	}
	if _, err := direct.Exec(ctx, `UPDATE media_versions SET item_id = $1, is_default = TRUE WHERE id = $2`, splitItemID, ver4KID); err != nil {
		t.Fatalf("move version to split item: %v", err)
	}
	if _, err := direct.Exec(ctx, `INSERT INTO catalog_item_external_ids (item_id, provider, ext_id) VALUES ($1, 'tmdb', '438631')`, splitItemID); err != nil {
		t.Fatalf("insert split external id: %v", err)
	}

	// Replace split file and rescan twice -> split must remain intact.
	_ = mem.Put("Dune/Dune (2021) - 4K.mkv", []byte("dune-4k-repaired-v3-bytes"), t0+9000, `"etag-4k-v3"`)
	if st, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Dune/Dune (2021) - 4K.mkv", Backend: mem}); err != nil || st.Upserted != 1 {
		t.Fatalf("split replace rescan #1: stats=%+v err=%v", st, err)
	}
	if st, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Dune/Dune (2021) - 4K.mkv", Backend: mem}); err != nil || st.UnchangedSkipped != 1 || st.Upserted != 0 {
		t.Fatalf("split replace rescan #2: stats=%+v err=%v", st, err)
	}
	var gotItemAfter, gotVerAfter int64
	_ = direct.QueryRow(ctx, `SELECT mv.item_id, ps.version_id FROM playable_segments ps JOIN media_versions mv ON mv.id = ps.version_id WHERE ps.asset_id = $1 ORDER BY ps.version_id ASC, ps.part_index ASC LIMIT 1`, asset4KID).Scan(&gotItemAfter, &gotVerAfter)
	if gotItemAfter != splitItemID || gotVerAfter != ver4KID {
		t.Fatalf("split binding lost in PG: got (item=%d, ver=%d), want (item=%d, ver=%d)", gotItemAfter, gotVerAfter, splitItemID, ver4KID)
	}
	var origDuneVerCount int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_versions WHERE item_id = $1`, duneItemID).Scan(&origDuneVerCount)
	if origDuneVerCount != 1 {
		t.Fatalf("source Dune item gained duplicate version: count=%d, want 1", origDuneVerCount)
	}

	// Anti-hijack: upsert a different work (conflicting TMDB ID + different CanonicalKey) at the same path.
	hijackRecs, err := repo.UpsertBatch(ctx, libID, IngestBatch{
		Assets: []ScannedAsset{{
			RelPath:     "Dune/Dune (2021) - 4K.mkv",
			FileSize:    9999,
			MtimeNS:     t0 + 20000,
			ETag:        `"etag-interstellar"`,
			Fingerprint: "fp-interstellar-pg",
			Parsed: ParsedMedia{
				Kind:         ItemKindMovie,
				CanonicalKey: "movie:interstellar:2014",
				Title:        "Interstellar",
				SortTitle:    "interstellar",
				ReleaseYear:  2014,
				ExternalIDs:  map[string]string{"tmdb": "157336"},
			},
			Facts: probe.AssetFacts{Container: "mkv", DurationMS: 10_000_000},
		}},
	})
	if err != nil || len(hijackRecs) != 1 {
		t.Fatalf("anti-hijack UpsertBatch: recs=%+v err=%v", hijackRecs, err)
	}
	if hijackRecs[0].ItemID == splitItemID || hijackRecs[0].VersionID == ver4KID {
		t.Fatalf("different work hijacked split item in PG: %+v", hijackRecs[0])
	}
	var staleSegCount int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM playable_segments WHERE version_id = $1 AND asset_id = $2`, ver4KID, asset4KID).Scan(&staleSegCount)
	if staleSegCount != 0 {
		t.Fatalf("stale playable_segments row remained on old split version %d: count=%d", ver4KID, staleSegCount)
	}

	// 6. Manual merge preservation in PostgreSQL.
	var extItemID, zeroItemID, zeroVerID, zeroAssetID int64
	_ = direct.QueryRow(ctx, `SELECT mv.item_id FROM media_assets ma JOIN playable_segments ps ON ps.asset_id = ma.id JOIN media_versions mv ON mv.id = ps.version_id WHERE ma.library_id = $1 AND ma.rel_path = 'Dune Extended/Extra (2021).mkv' LIMIT 1`, libID).Scan(&extItemID)
	_ = direct.QueryRow(ctx, `SELECT mv.item_id, ps.version_id, ma.id FROM media_assets ma JOIN playable_segments ps ON ps.asset_id = ma.id JOIN media_versions mv ON mv.id = ps.version_id WHERE ma.library_id = $1 AND ma.rel_path = 'Dune0/Zero (2021).mkv' LIMIT 1`, libID).Scan(&zeroItemID, &zeroVerID, &zeroAssetID)
	if _, err := direct.Exec(ctx, `UPDATE media_versions SET item_id = $1, label = 'default (2)', is_default = FALSE WHERE id = $2`, extItemID, zeroVerID); err != nil {
		t.Fatalf("move version for merge: %v", err)
	}
	if _, err := direct.Exec(ctx, `DELETE FROM catalog_items WHERE id = $1`, zeroItemID); err != nil {
		t.Fatalf("delete merged source item: %v", err)
	}

	_ = mem.Put("Dune0/Zero (2021).mkv", []byte("dune-zero-repaired-v2"), t0+30000, `"etag-zero-v2"`)
	if st, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Dune0", Backend: mem}); err != nil || st.Upserted != 1 {
		t.Fatalf("merge replace rescan #1: stats=%+v err=%v", st, err)
	}
	if st, err := txScanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMovie, Prefix: "Dune0", Backend: mem}); err != nil || st.UnchangedSkipped != 1 || st.Upserted != 0 {
		t.Fatalf("merge replace rescan #2: stats=%+v err=%v", st, err)
	}
	var mergedItemAfter, mergedVerAfter int64
	_ = direct.QueryRow(ctx, `SELECT mv.item_id, ps.version_id FROM playable_segments ps JOIN media_versions mv ON mv.id = ps.version_id WHERE ps.asset_id = $1 ORDER BY ps.version_id ASC, ps.part_index ASC LIMIT 1`, zeroAssetID).Scan(&mergedItemAfter, &mergedVerAfter)
	if mergedItemAfter != extItemID || mergedVerAfter != zeroVerID {
		t.Fatalf("merge binding lost in PG: got (item=%d, ver=%d), want (item=%d, ver=%d)", mergedItemAfter, mergedVerAfter, extItemID, zeroVerID)
	}
	var zombieCount int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM catalog_items WHERE library_id = $1 AND canonical_key = 'movie:zero:2021' AND deleted_at IS NULL`, libID).Scan(&zombieCount)
	if zombieCount != 0 {
		t.Fatalf("deleted merged source item was recreated as zombie: count=%d", zombieCount)
	}
}

func TestPG17PartitionedIncrementalScanResumeAndDelta(t *testing.T) {
	pools := pgtest.OpenPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	direct := pools.Background

	var libID int64
	if err := direct.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('PagedMixed', 'mixed', '/media/paged') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert lib: %v", err)
	}

	repo := NewPGRepository(direct)
	pgQueue := jobs.NewPGQueue(direct)
	scanner := NewScanner(repo, pgQueue, nil, ScannerConfig{
		Workers:       4,
		BatchSize:     2,
		PartitionSize: 3,
		DBPageSize:    3,
	})

	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC).UnixNano()
	mem := storage.NewMemoryBackend()
	for i := 1; i <= 6; i++ {
		dir := fmt.Sprintf("Movies/Film %02d (2022)", i)
		_ = mem.Put(fmt.Sprintf("%s/Film %02d (2022).mkv", dir, i), []byte(fmt.Sprintf("pg-film-%02d-unique", i)), t0, fmt.Sprintf(`"f-%02d"`, i))
		_ = mem.Put(dir+"/movie.nfo", []byte("<movie><title>Film</title></movie>"), t0, "")
	}
	_ = mem.Put("Movies/MultiPart (2021)/MultiPart (2021) - CD1.mkv", []byte("pg-mp-cd1"), t0, `"mp1"`)
	_ = mem.Put("Movies/MultiPart (2021)/MultiPart (2021) - CD2.mkv", []byte("pg-mp-cd2"), t0, `"mp2"`)
	_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E01.mkv", []byte("pg-andor-e1"), t0, `"tv1"`)
	_ = mem.Put("TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv", []byte("pg-andor-e23-unique"), t0, `"tv2"`)
	_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor</title></tvshow>"), t0, "")
	_ = mem.Put("Z_Archive/Late (2020)/Late (2020).mkv", []byte("pg-late-unique"), t0, `"z1"`)

	const totalFiles = 11

	// 1. Interrupt cold scan mid-way -> Partition 1 commits safely with 0 false missing.
	intBackend := &interruptingBackend{Backend: mem, failAfter: 8, failErr: context.Canceled}
	stInt, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMixed, Backend: intBackend})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled on interrupted PG17 scan, got %v", err)
	}
	if stInt.Upserted < 3 || stInt.MarkedMissing != 0 || stInt.CompleteEnumeration {
		t.Fatalf("unexpected interrupted PG17 stats: %+v", stInt)
	}

	// Move Film 01 to Z_Moved/ across the interruption crash.
	var film01AssetID int64
	if err := direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'Movies/Film 01 (2022)/Film 01 (2022).mkv'`, libID).Scan(&film01AssetID); err != nil {
		t.Fatalf("query Film 01 asset id: %v", err)
	}
	_ = mem.Delete("Movies/Film 01 (2022)/Film 01 (2022).mkv")
	_ = mem.Put("Z_Moved/Film 01 (2022)/Film 01 (2022).mkv", []byte("pg-film-01-unique"), t0+1000, `"f-01-moved"`)

	// 2. Subsequent full scan skips unchanged rows, relocates Film 01 preserving id, and marks 0 missing.
	stResume, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMixed, Backend: mem})
	if err != nil {
		t.Fatalf("recovery PG17 scan: %v", err)
	}
	if !stResume.CompleteEnumeration || stResume.MarkedMissing != 0 || stResume.Relocated != 1 {
		t.Fatalf("unexpected PG17 recovery stats: %+v", stResume)
	}
	var movedFilm01ID int64
	if err := direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'Z_Moved/Film 01 (2022)/Film 01 (2022).mkv'`, libID).Scan(&movedFilm01ID); err != nil || movedFilm01ID != film01AssetID {
		t.Fatalf("Film 01 asset_id not preserved across PG17 resume: got %d want %d err=%v", movedFilm01ID, film01AssetID, err)
	}

	// 3. Verify keyset pagination directly against PostgreSQL 17 COLLATE "C" index.
	var pagedPaths []string
	after := ""
	pageCount := 0
	for {
		p, err := repo.LoadExistingAssetsPage(ctx, libID, "", after, 3)
		if err != nil {
			t.Fatalf("LoadExistingAssetsPage(after=%q): %v", after, err)
		}
		pageCount++
		if len(p.Assets) > 3 {
			t.Fatalf("page exceeded limit 3: got %d", len(p.Assets))
		}
		for _, a := range p.Assets {
			if len(pagedPaths) > 0 && a.RelPath <= pagedPaths[len(pagedPaths)-1] {
				t.Fatalf("out-of-order keyset page row %q after %q", a.RelPath, pagedPaths[len(pagedPaths)-1])
			}
			pagedPaths = append(pagedPaths, a.RelPath)
		}
		if p.Done {
			break
		}
		after = p.NextCursor
	}
	if len(pagedPaths) != totalFiles || pageCount < 4 {
		t.Fatalf("keyset pagination returned %d rows across %d pages, want %d rows >=4 pages", len(pagedPaths), pageCount, totalFiles)
	}

	// Verify batch path lookup and active-asset keyset streaming directly against PG17.
	byPaths, err := repo.LoadExistingAssetsByPaths(ctx, libID, []string{
		"Z_Moved/Film 01 (2022)/Film 01 (2022).mkv",
		"TV/Andor (2022)/Season 01/Andor - S01E01.mkv",
		"DoesNotExist/Missing.mkv",
	})
	if err != nil {
		t.Fatalf("LoadExistingAssetsByPaths: %v", err)
	}
	if len(byPaths) != 2 || byPaths["Z_Moved/Film 01 (2022)/Film 01 (2022).mkv"].AssetID != film01AssetID {
		t.Fatalf("LoadExistingAssetsByPaths unexpected result: %+v", byPaths)
	}

	var activeRefs []ActiveAssetRef
	activeAfter := ""
	for {
		ap, err := repo.LoadActiveAssetsPage(ctx, libID, activeAfter, 3)
		if err != nil {
			t.Fatalf("LoadActiveAssetsPage(after=%q): %v", activeAfter, err)
		}
		activeRefs = append(activeRefs, ap.Assets...)
		if ap.Done {
			break
		}
		activeAfter = ap.NextCursor
	}
	if len(activeRefs) != totalFiles {
		t.Fatalf("LoadActiveAssetsPage returned %d active refs, want %d", len(activeRefs), totalFiles)
	}

	// 4. Complete warm scan -> 0 upserted, 0 jobs, CompleteEnumeration=true.
	stWarm, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMixed, Backend: mem})
	if err != nil {
		t.Fatalf("warm PG17 scan: %v", err)
	}
	if !stWarm.CompleteEnumeration || stWarm.UnchangedSkipped != totalFiles || stWarm.JobsEnqueued != 0 || stWarm.MarkedMissing != 0 {
		t.Fatalf("unexpected warm PG17 stats: %+v", stWarm)
	}

	// 5. Backward cross-partition move (Z_Archive/Late -> A_Early/Late) + genuine deletion of Film 02.
	var lateID int64
	_ = direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'Z_Archive/Late (2020)/Late (2020).mkv'`, libID).Scan(&lateID)
	_ = mem.Delete("Z_Archive/Late (2020)/Late (2020).mkv")
	_ = mem.Put("A_Early/Late (2020)/Late (2020).mkv", []byte("pg-late-unique"), t0+2000, `"z2"`)
	_ = mem.Delete("Movies/Film 02 (2022)/Film 02 (2022).mkv")

	stFullDelta, err := scanner.ScanLibrary(ctx, LibraryTarget{LibraryID: libID, Kind: LibraryKindMixed, Backend: mem})
	if err != nil {
		t.Fatalf("cross-partition move + delete PG17 scan: %v", err)
	}
	if !stFullDelta.CompleteEnumeration || stFullDelta.Relocated != 1 || stFullDelta.MarkedMissing != 1 {
		t.Fatalf("unexpected cross-partition PG17 stats: %+v", stFullDelta)
	}
	var relocatedLateID int64
	if err := direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'A_Early/Late (2020)/Late (2020).mkv'`, libID).Scan(&relocatedLateID); err != nil || relocatedLateID != lateID {
		t.Fatalf("backward move lost asset_id in PG17: got %d want %d err=%v", relocatedLateID, lateID, err)
	}

	// 6. ScanDelta trusted incremental input against real PG17:
	//    - cross-dir move of multi-episode Andor S01E02-E03
	//    - sidecar edit on TV/Andor/tvshow.nfo
	//    - stale delete of existing Film 03 ignored
	//    - deleted directory Movies/MultiPart (2021) marks both CD1 + CD2 missing
	var andor23ID int64
	_ = direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv'`, libID).Scan(&andor23ID)
	_ = mem.Delete("TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv")
	_ = mem.Put("TV/Andor (2022)/Season 02/Andor - S01E02-E03.mkv", []byte("pg-andor-e23-unique"), t0+3000, `"tv2-moved"`)
	_ = mem.Put("TV/Andor (2022)/tvshow.nfo", []byte("<tvshow><title>Andor Updated</title></tvshow>"), t0+3000, "")
	_ = mem.Delete("Movies/MultiPart (2021)/MultiPart (2021) - CD1.mkv")
	_ = mem.Delete("Movies/MultiPart (2021)/MultiPart (2021) - CD2.mkv")

	stDelta, err := scanner.ScanDelta(ctx, DeltaTarget{
		LibraryID: libID,
		Kind:      LibraryKindMixed,
		Backend:   mem,
		ChangedPaths: []string{
			"TV/Andor (2022)/Season 02/Andor - S01E02-E03.mkv",
			"TV/Andor (2022)/tvshow.nfo",
		},
		DeletedPaths: []string{
			"TV/Andor (2022)/Season 01/Andor - S01E02-E03.mkv",
			"Movies/Film 03 (2022)/Film 03 (2022).mkv", // still exists -> must NOT be marked missing
			"Movies/MultiPart (2021)",                  // deleted dir -> 2 parts marked missing
		},
	})
	if err != nil {
		t.Fatalf("ScanDelta PG17: %v", err)
	}
	if stDelta.Relocated != 2 || stDelta.MarkedMissing != 2 || stDelta.JobsEnqueued < 1 {
		// Note: multi-episode RelocateAssets returns 2 UpsertedRecord rows (one per covered episode).
		t.Fatalf("unexpected ScanDelta PG17 stats (want Relocated=2 MarkedMissing=2 Jobs>=1): %+v", stDelta)
	}
	var movedAndorID int64
	if err := direct.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = 'TV/Andor (2022)/Season 02/Andor - S01E02-E03.mkv'`, libID).Scan(&movedAndorID); err != nil || movedAndorID != andor23ID {
		t.Fatalf("ScanDelta multi-ep move lost asset_id in PG17: got %d want %d err=%v", movedAndorID, andor23ID, err)
	}
	var film03Status string
	_ = direct.QueryRow(ctx, `SELECT status FROM media_assets WHERE library_id = $1 AND rel_path = 'Movies/Film 03 (2022)/Film 03 (2022).mkv'`, libID).Scan(&film03Status)
	if film03Status != "active" {
		t.Fatalf("stale delete marked existing Film 03 as %q", film03Status)
	}
	var mpMissing int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_assets WHERE library_id = $1 AND rel_path LIKE 'Movies/MultiPart (2021)/%' AND status = 'missing'`, libID).Scan(&mpMissing)
	if mpMissing != 2 {
		t.Fatalf("deleted multi-part directory missing count = %d, want 2", mpMissing)
	}
}

func TestBulkMediaVersionsSQLContract(t *testing.T) {
	for _, must := range []string{
		"pg_advisory_xact_lock(",
		"'goby_mv_def:'",
		"WHERE mv.item_id = u.iid AND mv.is_default",
		"ORDER BY u.iid ASC",
	} {
		if !strings.Contains(bulkLockMediaVersionDefaultsSQL, must) {
			t.Fatalf("bulkLockMediaVersionDefaultsSQL missing %q:\n%s", must, bulkLockMediaVersionDefaultsSQL)
		}
	}
	if strings.Contains(bulkUpsertMediaVersionsSQL, "is_preexisting") {
		t.Fatalf("bulkUpsertMediaVersionsSQL must query existing versions for all items regardless of is_preexisting:\n%s", bulkUpsertMediaVersionsSQL)
	}
	for _, must := range []string{
		"mv.is_default",
		"AND e.is_default",
		"ON CONFLICT (item_id, label) DO NOTHING",
		"UNION ALL",
	} {
		if !strings.Contains(bulkUpsertMediaVersionsSQL, must) {
			t.Fatalf("bulkUpsertMediaVersionsSQL missing %q:\n%s", must, bulkUpsertMediaVersionsSQL)
		}
	}
}

func TestPG17ConcurrentBulkUpsertMediaVersionsNo23505(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	var libID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('ConcurrentMovies', 'movie', '/movies') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}

	repo := NewPGRepository(pool)
	labels := []string{"1080p", "4K", "720p", "Remux"}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, len(labels)*2)

	// Concurrently upsert distinct and duplicate versions for the exact same brand-new movie item.
	for i := 0; i < len(labels)*2; i++ {
		lbl := labels[i%len(labels)]
		relPath := fmt.Sprintf("Movies/Dune (2021)/Dune (2021) - %s-%d.mkv", lbl, i)
		wg.Add(1)
		go func(versionLabel, path string) {
			defer wg.Done()
			<-start
			recs, err := repo.UpsertBatch(ctx, libID, IngestBatch{
				Assets: []ScannedAsset{{
					RelPath:     path,
					FileSize:    1024,
					MtimeNS:     1000,
					Fingerprint: "fp-" + path,
					Parsed: ParsedMedia{
						Kind:         ItemKindMovie,
						Title:        "Dune",
						SortTitle:    "dune",
						ReleaseYear:  2021,
						CanonicalKey: "movie:dune:2021",
						VersionLabel: versionLabel,
					},
					Facts: probe.AssetFacts{Container: "mkv", DurationMS: 600_000},
				}},
			})
			if err != nil {
				errs <- err
				return
			}
			if len(recs) != 1 || recs[0].VersionID <= 0 || recs[0].ItemID <= 0 {
				errs <- fmt.Errorf("missing version/item ID in BulkUpsert result: %+v", recs)
			}
		}(lbl, relPath)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent BulkUpsert failed: %v", err)
	}

	var totalVers, defaultVers int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COUNT(*) FILTER (WHERE is_default)
		FROM media_versions mv
		JOIN catalog_items ci ON ci.id = mv.item_id
		WHERE ci.library_id = $1 AND ci.canonical_key = 'movie:dune:2021'
	`, libID).Scan(&totalVers, &defaultVers); err != nil {
		t.Fatalf("query media_versions: %v", err)
	}
	if totalVers != len(labels) || defaultVers != 1 {
		t.Fatalf("media_versions counts: total=%d want=%d, default=%d want=1", totalVers, len(labels), defaultVers)
	}
}
