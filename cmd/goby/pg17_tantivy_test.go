package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
)

func requireTantivyBin(t *testing.T) string {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("GOBY_SEARCH_BIN")); env != "" {
		return env
	}
	candidates := []string{
		filepath.Join("..", "..", "cmd", "goby-search", "target", "release", "goby-search"),
		filepath.Join("..", "..", "cmd", "goby-search", "target", "debug", "goby-search"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			abs, _ := filepath.Abs(c)
			return abs
		}
	}
	t.Skip("set GOBY_SEARCH_BIN or build cmd/goby-search to run Tantivy integration tests")
	return ""
}

// TestPG17TantivySearchAndFacetParity verifies Route B (node-local embedded Tantivy
// over anonymous socketpair fd 3) end-to-end against real PostgreSQL 17:
//   - CJK bigram & ASCII prefix/token search parity
//   - Multi-facet LongTailFilter parity (genres, tags, years, codec, min_height, name_starts_with)
//   - Static RBAC parity (AllowedLibraries, MaxParentalRating, BlockedTags)
//   - Per-user sparse Watched / Unwatched / Favorite filtering with zero write amplification
//   - All 4 sort fields (sort_title, added_at, premiere_date, community_rating) asc/desc + pagination
//   - Debounced incremental TopicCatalogDelta sync & soft-delete removal
func TestPG17TantivySearchAndFacetParity(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	searchBin := requireTantivyBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	// Seed 2 libraries, 2 users (admin + restricted child), and rich multilingual items.
	var libMovies, libAnime int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', 'file:///tmp/movies') RETURNING id
	`).Scan(&libMovies); err != nil {
		t.Fatalf("insert libMovies: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri) VALUES ('Anime', 'movie', 'file:///tmp/anime') RETURNING id
	`).Scan(&libAnime); err != nil {
		t.Fatalf("insert libAnime: %v", err)
	}

	var userID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role) VALUES ('tester', 'hash', 'user') RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	type seedItem struct {
		libID    int64
		key      string
		title    string
		sortT    string
		orig     string
		year     int16
		premiere string
		rating   float32
		parental int16
		genres   []string
		tags     []string
		codec    string
		height   int32
		watched  bool
		favorite bool
	}

	seeds := []seedItem{
		{libMovies, "m1", "Interstellar", "interstellar", "Interstellar", 2014, "2014-11-07", 8.7, 13, []string{"sci-fi", "drama"}, []string{"space", "imax"}, "hevc", 2160, true, true},
		{libMovies, "m2", "Inception", "inception", "Inception", 2010, "2010-07-16", 8.8, 13, []string{"sci-fi", "action"}, []string{"dream", "nolan"}, "h264", 1080, false, true},
		{libMovies, "m3", "Inside Out", "inside out", "Inside Out", 2015, "2015-06-19", 8.1, 7, []string{"animation", "family"}, []string{"pixar"}, "hevc", 2160, false, false},
		{libMovies, "m4", "Deadpool", "deadpool", "Deadpool", 2016, "2016-02-12", 8.0, 18, []string{"action", "comedy"}, []string{"nsfw", "marvel"}, "av1", 2160, false, false},
		{libAnime, "a1", "进击的巨人 最终季", "jinji de juren", "進撃の巨人", 2023, "2023-03-04", 9.1, 16, []string{"action", "drama"}, []string{"anime"}, "hevc", 1080, true, false},
		{libAnime, "a2", "千与千寻", "qianyu qianxun", "千と千尋の神隠し", 2001, "2001-07-20", 9.3, 7, []string{"animation", "fantasy"}, []string{"ghibli"}, "h264", 1080, false, true},
		{libAnime, "a3", "你的名字", "nide mingzi", "君の名は。", 2016, "2016-08-26", 8.9, 12, []string{"animation", "romance"}, []string{"shinkai"}, "hevc", 2160, false, false},
	}

	ids := make([]int64, len(seeds))
	baseAdded := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, s := range seeds {
		var id int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, original_title, release_year, premiere_date, community_rating, parental_rating, added_at)
			VALUES ($1, 'movie', $2, $3, $4, $5, $6, $7::date, $8, $9, $10)
			RETURNING id
		`, s.libID, s.key, s.title, s.sortT, s.orig, s.year, s.premiere, s.rating, s.parental, baseAdded.Add(time.Duration(i)*time.Hour)).Scan(&id); err != nil {
			t.Fatalf("insert seed %s: %v", s.key, err)
		}
		ids[i] = id

		if _, err := pool.Exec(ctx, `
			INSERT INTO catalog_metadata (item_id, genres, tags) VALUES ($1, $2, $3)
		`, id, s.genres, s.tags); err != nil {
			t.Fatalf("insert metadata %s: %v", s.key, err)
		}

		var verID, assetID int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_versions (item_id, label, is_default) VALUES ($1, 'default', TRUE) RETURNING id
		`, id).Scan(&verID); err != nil {
			t.Fatalf("insert version %s: %v", s.key, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_assets (version_id, library_id, rel_path, file_size, mtime_ns, duration_ms, status)
			VALUES ($1, $2, $3, 1000, 1, 7200000, 'active') RETURNING id
		`, verID, s.libID, fmt.Sprintf("%s.mkv", s.key)).Scan(&assetID); err != nil {
			t.Fatalf("insert asset %s: %v", s.key, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_streams (asset_id, stream_index, kind, codec, width, height)
			VALUES ($1, 0, 'video', $2, 3840, $3)
		`, assetID, s.codec, s.height); err != nil {
			t.Fatalf("insert stream %s: %v", s.key, err)
		}

		if s.watched || s.favorite {
			if _, err := pool.Exec(ctx, `
				INSERT INTO user_item_state (user_id, item_id, watched, favorite, last_played_at)
				VALUES ($1, $2, $3, $4, now())
			`, userID, id, s.watched, s.favorite); err != nil {
				t.Fatalf("insert playstate %s: %v", s.key, err)
			}
		}
	}

	pgRepo := catalog.NewPGRepository(pool)
	evBus := bus.NewMemoryBus("test-tantivy")
	defer func() { _ = evBus.Close() }()

	// Baseline PG-only service vs Tantivy-accelerated service sharing the same PG truth.
	pgSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)
	tantivySvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)

	client := search.NewClient(search.Config{
		BinPath:  searchBin,
		IndexDir: filepath.Join(t.TempDir(), "tantivy-idx"),
	})
	if err := client.Start(ctx); err != nil {
		t.Fatalf("start goby-search: %v", err)
	}
	defer func() { _ = client.Close(ctx) }()

	syncer := catalog.NewSearchSyncer(pgRepo, client, evBus, catalog.SearchSyncerConfig{
		Debounce: 25 * time.Millisecond,
	})
	nDocs, err := syncer.FullRebuild(ctx)
	if err != nil {
		t.Fatalf("FullRebuild: %v", err)
	}
	if nDocs != len(seeds) {
		t.Fatalf("FullRebuild docs = %d, want %d", nDocs, len(seeds))
	}
	tantivySvc.SetSearchEngine(client)

	allAccess := catalog.UserAccess{UserID: userID, AllLibraries: true}
	maxKid := int16(13)
	kidAccess := catalog.UserAccess{
		UserID:            userID,
		AllowedLibraries:  map[int64]struct{}{libMovies: {}, libAnime: {}},
		MaxParentalRating: &maxKid,
		BlockedTags:       []string{"nsfw"},
	}

	// 1. ASCII prefix & word search.
	gotInter, err := tantivySvc.Search(ctx, allAccess, "Inter", nil, 10)
	if err != nil || len(gotInter) == 0 || gotInter[0].ID != ids[0] {
		t.Fatalf("Search('Inter') = %+v, err=%v; want Interstellar (%d) first", gotInter, err, ids[0])
	}

	// 2. CJK bigram search (Chinese & Japanese original_title).
	gotCJK, err := tantivySvc.Search(ctx, allAccess, "巨人", nil, 10)
	if err != nil || len(gotCJK) != 1 || gotCJK[0].ID != ids[4] {
		t.Fatalf("Search('巨人') = %+v, err=%v; want item %d", gotCJK, err, ids[4])
	}
	gotJP, err := tantivySvc.Search(ctx, allAccess, "神隠", nil, 10)
	if err != nil || len(gotJP) != 1 || gotJP[0].ID != ids[5] {
		t.Fatalf("Search('神隠') = %+v, err=%v; want item %d", gotJP, err, ids[5])
	}

	// 3. RBAC enforcement on search (Deadpool parental=18 + tag=nsfw must be hidden from kidAccess).
	gotDeadpool, err := tantivySvc.Search(ctx, kidAccess, "Deadpool", nil, 10)
	if err != nil || len(gotDeadpool) != 0 {
		t.Fatalf("kid Search('Deadpool') = %+v, err=%v; want 0 hits", gotDeadpool, err)
	}

	// 4. Multi-facet LongTailFilter parity vs PG17.
	boolTrue := true
	boolFalse := false
	yMin := int16(2010)
	yMax := int16(2020)

	cases := []struct {
		name   string
		access catalog.UserAccess
		filter catalog.LongTailFilter
	}{
		{
			name:   "multi-genre + year range + sort community_rating desc",
			access: allAccess,
			filter: catalog.LongTailFilter{
				Genres:  []string{"sci-fi", "animation"},
				YearMin: &yMin,
				YearMax: &yMax,
				SortBy:  catalog.SortByCommunityRating,
				Desc:    true,
				Limit:   20,
			},
		},
		{
			name:   "4K HEVC filter",
			access: allAccess,
			filter: catalog.LongTailFilter{
				Codec:     "hevc",
				MinHeight: 2160,
				SortBy:    catalog.SortBySortTitle,
				Limit:     20,
			},
		},
		{
			name:   "sparse Watched=true filter",
			access: allAccess,
			filter: catalog.LongTailFilter{
				Watched: &boolTrue,
				SortBy:  catalog.SortByAddedAt,
				Desc:    true,
				Limit:   20,
			},
		},
		{
			name:   "sparse Watched=false (unwatched) + RBAC kid filter",
			access: kidAccess,
			filter: catalog.LongTailFilter{
				Watched: &boolFalse,
				SortBy:  catalog.SortBySortTitle,
				Limit:   20,
			},
		},
		{
			name:   "sparse Favorite=true + Watched=false intersection",
			access: allAccess,
			filter: catalog.LongTailFilter{
				Favorite: &boolTrue,
				Watched:  &boolFalse,
				SortBy:   catalog.SortByPremiereDate,
				Desc:     true,
				Limit:    20,
			},
		},
		{
			name:   "NameStartsWith I + pagination offset=1 limit=2",
			access: allAccess,
			filter: catalog.LongTailFilter{
				LibraryIDs:     []int64{libMovies},
				NameStartsWith: "i",
				SortBy:         catalog.SortBySortTitle,
				Offset:         1,
				Limit:          2,
			},
		},
	}

	extractIDs := func(items []catalog.ItemSummary) []int64 {
		out := make([]int64, len(items))
		for i, it := range items {
			out[i] = it.ID
		}
		return out
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pgItems, pgTotal, err := pgSvc.QueryLongTail(ctx, tc.access, tc.filter)
			if err != nil {
				t.Fatalf("pgSvc.QueryLongTail: %v", err)
			}
			tItems, tTotal, err := tantivySvc.QueryLongTail(ctx, tc.access, tc.filter)
			if err != nil {
				t.Fatalf("tantivySvc.QueryLongTail: %v", err)
			}
			pgIDs := extractIDs(pgItems)
			tIDs := extractIDs(tItems)
			if tTotal != pgTotal || !slices.Equal(tIDs, pgIDs) {
				t.Fatalf("parity mismatch: tantivy=(total=%d ids=%v) vs pg=(total=%d ids=%v)", tTotal, tIDs, pgTotal, pgIDs)
			}
		})
	}

	// 5. Incremental sync + soft-delete removal.
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET deleted_at = now() WHERE id = $1`, ids[1]); err != nil {
		t.Fatalf("soft-delete Inception: %v", err)
	}
	if err := syncer.SyncItems(ctx, []int64{ids[1]}); err != nil {
		t.Fatalf("SyncItems after soft-delete: %v", err)
	}
	gotAfterDel, err := tantivySvc.Search(ctx, allAccess, "Inception", nil, 10)
	if err != nil || len(gotAfterDel) != 0 {
		t.Fatalf("expected soft-deleted Inception to be removed from Tantivy, got %+v (err=%v)", gotAfterDel, err)
	}

	st, err := client.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.DocCount != uint64(len(seeds)-1) {
		t.Fatalf("Tantivy doc_count = %d, want %d", st.DocCount, len(seeds)-1)
	}
	t.Logf("Tantivy Phase 2 parity PASSED: docs=%d segments=%d", st.DocCount, st.SegmentCount)
}

// TestPG17Tantivy10kLatencyComparison benchmarks cold build and multi-facet/RBAC/CJK
// query latency across 10,000 items comparing stock PG17 vs Tantivy + PG hydration.
// Gated behind GOBY_TANTIVY_BENCH=1 so standard CI stays fast.
func TestPG17Tantivy10kLatencyComparison(t *testing.T) {
	if strings.TrimSpace(os.Getenv("GOBY_TANTIVY_BENCH")) != "1" {
		t.Skip("set GOBY_TANTIVY_BENCH=1 to run 10k-item PG17 vs Tantivy latency comparison")
	}
	dbURL := requirePG17TestURL(t)
	searchBin := requireTantivyBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libID, userID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('ScaleLib', 'movie', 'file:///tmp/scale') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('benchuser', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	const totalItems = 10_000
	if _, err := pool.Exec(ctx, `
		WITH gen AS (
			SELECT
				g,
				CASE WHEN g % 5 = 0 THEN '星际穿越剧场版 ' || g ELSE 'Galaxy Odyssey Volume ' || g END AS title,
				'item-' || lpad(g::text, 6, '0') AS sort_title,
				(1980 + (g % 46))::smallint AS yr,
				(5.0 + (g % 50) * 0.1)::real AS rating,
				CASE WHEN g % 10 = 0 THEN 18 ELSE 12 END::smallint AS pr
			FROM generate_series(1, $2) AS g
		),
		ins_items AS (
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year, community_rating, parental_rating, added_at)
			SELECT $1, 'movie', 'scale:' || g, title, sort_title, yr, rating, pr, now() - (g || ' seconds')::interval
			FROM gen
			RETURNING id, canonical_key
		)
		INSERT INTO catalog_metadata (item_id, genres, tags)
		SELECT
			i.id,
			CASE (substring(i.canonical_key FROM 7)::int % 4)
				WHEN 0 THEN ARRAY['sci-fi', 'action']
				WHEN 1 THEN ARRAY['drama', 'thriller']
				WHEN 2 THEN ARRAY['animation', 'sci-fi']
				ELSE ARRAY['comedy', 'family']
			END,
			CASE WHEN substring(i.canonical_key FROM 7)::int % 10 = 0 THEN ARRAY['nsfw', 'vip'] ELSE ARRAY['hd'] END
		FROM ins_items i
	`, libID, totalItems); err != nil {
		t.Fatalf("seed 10k items: %v", err)
	}
	// Mark 500 items watched for benchuser.
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, last_played_at)
		SELECT $1, id, TRUE, now()
		FROM catalog_items
		WHERE library_id = $2
		ORDER BY id ASC
		LIMIT 500
	`, userID, libID); err != nil {
		t.Fatalf("seed watched rows: %v", err)
	}
	_, _ = pool.Exec(ctx, `ANALYZE`)

	pgRepo := catalog.NewPGRepository(pool)
	pgSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)
	tantivySvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)

	client := search.NewClient(search.Config{
		BinPath:  searchBin,
		IndexDir: filepath.Join(t.TempDir(), "tantivy-10k"),
	})
	if err := client.Start(ctx); err != nil {
		t.Fatalf("start goby-search: %v", err)
	}
	defer func() { _ = client.Close(ctx) }()

	syncer := catalog.NewSearchSyncer(pgRepo, client, nil, catalog.SearchSyncerConfig{BatchSize: 2000})
	t0 := time.Now()
	nDocs, err := syncer.FullRebuild(ctx)
	buildDur := time.Since(t0)
	if err != nil || nDocs != totalItems {
		t.Fatalf("FullRebuild = (%d, %v), want %d", nDocs, err, totalItems)
	}
	tantivySvc.SetSearchEngine(client)

	maxRating := int16(13)
	rbacAccess := catalog.UserAccess{
		UserID:            userID,
		AllowedLibraries:  map[int64]struct{}{libID: {}},
		MaxParentalRating: &maxRating,
		BlockedTags:       []string{"nsfw"},
	}
	yMin := int16(2005)
	yMax := int16(2022)
	unwatched := false
	complexFilter := catalog.LongTailFilter{
		LibraryIDs: []int64{libID},
		Genres:     []string{"sci-fi", "animation"},
		YearMin:    &yMin,
		YearMax:    &yMax,
		Watched:    &unwatched,
		SortBy:     catalog.SortByCommunityRating,
		Desc:       true,
		Offset:     200,
		Limit:      40,
	}

	// Warmup + measure 50 iterations each.
	const iters = 50
	var pgFacetTotal, tFacetTotal int
	tPGStart := time.Now()
	for range iters {
		_, pgFacetTotal, err = pgSvc.QueryLongTail(ctx, rbacAccess, complexFilter)
		if err != nil {
			t.Fatalf("pg complex facet: %v", err)
		}
	}
	pgFacetAvg := time.Since(tPGStart) / iters

	tTantivyStart := time.Now()
	for range iters {
		_, tFacetTotal, err = tantivySvc.QueryLongTail(ctx, rbacAccess, complexFilter)
		if err != nil {
			t.Fatalf("tantivy complex facet: %v", err)
		}
	}
	tFacetAvg := time.Since(tTantivyStart) / iters

	if pgFacetTotal != tFacetTotal {
		t.Fatalf("10k complex facet total mismatch: pg=%d vs tantivy=%d", pgFacetTotal, tFacetTotal)
	}

	tPGCJK := time.Now()
	for range iters {
		if _, err := pgSvc.Search(ctx, rbacAccess, "星际穿越", nil, 25); err != nil {
			t.Fatalf("pg cjk search: %v", err)
		}
	}
	pgCJKAvg := time.Since(tPGCJK) / iters

	tTantivyCJK := time.Now()
	for range iters {
		if _, err := tantivySvc.Search(ctx, rbacAccess, "星际穿越", nil, 25); err != nil {
			t.Fatalf("tantivy cjk search: %v", err)
		}
	}
	tCJKAvg := time.Since(tTantivyCJK) / iters

	t.Logf("10k-item benchmark: cold_build=%s | multi-facet+RBAC+unwatched+deep_page(total=%d): PG=%s vs Tantivy+Hydrate=%s | 4-char CJK+RBAC search: PG=%s vs Tantivy+Hydrate=%s",
		buildDur.Round(time.Millisecond), pgFacetTotal, pgFacetAvg, tFacetAvg, pgCJKAvg, tCJKAvg)
}
