package ingest

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
)

func TestPG17UnifiedBulkUpsertBatchAllShapes(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	if dbURL == "" {
		t.Skip("set GOBY_PG17_TEST_URL to run real PG17 unified ingest tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pools, err := pg.Open(ctx, pg.DefaultConfig(dbURL))
	if err != nil {
		t.Fatalf("pg.Open: %v", err)
	}
	defer pools.Close()

	direct := pools.DirectPool()
	if err := pg.Migrate(ctx, direct); err != nil {
		t.Fatalf("pg.Migrate: %v", err)
	}

	// Reset tables for an isolated test run.
	if _, err := direct.Exec(ctx, `
		TRUNCATE TABLE
			search_outbox,
			library_item_counts,
			container_item_counts,
			media_markers,
			media_streams,
			playable_segments,
			media_assets,
			media_versions,
			catalog_orderings,
			catalog_item_external_ids,
			catalog_metadata,
			catalog_items,
			libraries
		RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}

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
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_streams ms JOIN media_assets ma ON ma.id = ms.asset_id WHERE ma.library_id = $1`, movieLibID).Scan(&movieStreams)
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM media_markers mm JOIN media_assets ma ON ma.id = mm.asset_id WHERE ma.library_id = $1`, movieLibID).Scan(&movieMarkers)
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

	// Verify container_item_counts refreshed for both series and season (3 episodes each).
	var seriesTotal, seasonTotal int
	_ = direct.QueryRow(ctx, `
		SELECT cic.total_count FROM container_item_counts cic
		JOIN catalog_items ci ON ci.id = cic.container_id
		WHERE ci.library_id = $1 AND ci.kind = 'series'`, tvLibID).Scan(&seriesTotal)
	_ = direct.QueryRow(ctx, `
		SELECT cic.total_count FROM container_item_counts cic
		JOIN catalog_items ci ON ci.id = cic.container_id
		WHERE ci.library_id = $1 AND ci.kind = 'season'`, tvLibID).Scan(&seasonTotal)
	if seriesTotal != 3 || seasonTotal != 3 {
		t.Fatalf("container_item_counts series=%d season=%d, want (3, 3)", seriesTotal, seasonTotal)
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
	_ = direct.QueryRow(ctx, `
		SELECT cic.total_count FROM container_item_counts cic
		JOIN catalog_items ci ON ci.id = cic.container_id
		WHERE ci.library_id = $1 AND ci.kind = 'album'`, musicLibID).Scan(&albumTotal)
	if albumTotal != 2 {
		t.Fatalf("music album container_item_counts = %d, want 2", albumTotal)
	}

	// Verify coalesced search_outbox emitted exactly 1 row per UpsertBatch (4 total).
	var outboxRows int
	_ = direct.QueryRow(ctx, `SELECT count(*) FROM search_outbox`).Scan(&outboxRows)
	if outboxRows != 4 {
		t.Fatalf("search_outbox rows = %d, want 4 (1 coalesced row per batch)", outboxRows)
	}
}
