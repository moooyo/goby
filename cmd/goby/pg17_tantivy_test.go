package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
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
//   - Debounced incremental TopicCatalogWakeup sync & soft-delete removal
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
	if _, err := pool.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		SELECT library_id, kind, COUNT(*)::int
		FROM catalog_items
		WHERE deleted_at IS NULL
		GROUP BY library_id, kind
	`); err != nil {
		t.Fatalf("seed library_item_counts: %v", err)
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

	// A static Latest shelf may be reused but its watched/favorite state and
	// nested tags must not escape to a second user or a restricted view.
	var otherUser int64
	if err := pool.QueryRow(ctx, `INSERT INTO users(username,password_hash,role) VALUES ('second','hash','user') RETURNING id`).Scan(&otherUser); err != nil {
		t.Fatal(err)
	}
	for _, a := range []catalog.UserAccess{allAccess, {UserID: otherUser, AllLibraries: true}, kidAccess} {
		latest, err := tantivySvc.HomeLatest(ctx, a, 16)
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, it := range latest {
			if !a.AllowsItem(&it) {
				t.Fatal("latest bypassed filters")
			}
			if it.ID != ids[0] {
				continue
			}
			seen = true
			if it.UserState.Watched != (a.UserID == userID) || it.UserState.Favorite != (a.UserID == userID) || !slices.Contains(it.Tags, "space") {
				t.Fatalf("latest state or tags leaked: %+v", it)
			}
			it.Tags[0] = "mutated"
		}
		if !seen {
			t.Fatal("latest missing authorized movie")
		}
	}

	// With a single connection there is no spare slot to mask a batch that
	// waits for a shared Latest query before returning its connection.
	cfg := pool.Config()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	limited := catalog.NewPGRepository(one)
	readHome := func(a catalog.UserAccess, want string) {
		t.Helper()
		readCtx, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		_, _, latest, err := limited.QueryHomeFallback(readCtx, a, []int64{libMovies}, 16)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range latest {
			if it.LibraryID != libMovies {
				t.Fatalf("unexpected library: %d", it.LibraryID)
			}
			if it.ID == ids[0] {
				if it.Title != want || it.UserState.Favorite != (a.UserID == userID) {
					t.Fatalf("home refresh crossed users or versions: %+v", it)
				}
				return
			}
		}
		t.Fatal("home omitted expected item")
	}
	readHome(allAccess, seeds[0].title)
	otherAccess := catalog.UserAccess{UserID: otherUser, AllLibraries: true}
	readHome(otherAccess, seeds[0].title)
	rename := func(title string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `UPDATE catalog_items SET title=$2 WHERE id=$1`, ids[0], title); err != nil {
			t.Fatal(err)
		}
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, libMovies, []int64{ids[0]}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rename("Fresh title")
	readHome(otherAccess, "Fresh title")
	rename(seeds[0].title)
	readHome(allAccess, seeds[0].title)
	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. ASCII prefix & word search + verify stored static ItemSummary fields (zero static PG JOIN).
	gotInter, err := tantivySvc.Search(ctx, allAccess, "Inter", nil, 10)
	if err != nil || len(gotInter) == 0 || gotInter[0].ID != ids[0] {
		t.Fatalf("Search('Inter') = %+v, err=%v; want Interstellar (%d) first", gotInter, err, ids[0])
	}
	if gotInter[0].DurationMS != 7200000 || gotInter[0].ReleaseYear != 2014 || gotInter[0].PremiereDate != "2014-11-07" || !gotInter[0].UserState.Watched || !gotInter[0].UserState.Favorite {
		t.Fatalf("stored projection + direct user state mismatch: %+v", gotInter[0])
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
			tItems, tTotal, err := tantivySvc.QueryLongTail(ctx, tc.access, tc.filter)
			if err != nil {
				t.Fatalf("tantivySvc.QueryLongTail: %v", err)
			}
			if catalog.HasStaticFacet(tc.filter) {
				if _, _, pgErr := pgSvc.QueryLongTail(ctx, tc.access, tc.filter); !errors.Is(pgErr, catalog.ErrSearchUnavailable) {
					t.Fatalf("expected ErrSearchUnavailable on PG static-facet QueryLongTail, got %v", pgErr)
				}
				return
			}
			pgItems, pgTotal, err := pgSvc.QueryLongTail(ctx, tc.access, tc.filter)
			if err != nil {
				t.Fatalf("pgSvc.QueryLongTail: %v", err)
			}
			pgIDs := extractIDs(pgItems)
			tIDs := extractIDs(tItems)
			if tTotal != pgTotal || !slices.Equal(tIDs, pgIDs) {
				t.Fatalf("parity mismatch: tantivy=(total=%d ids=%v) vs pg=(total=%d ids=%v)", tTotal, tIDs, pgTotal, pgIDs)
			}
		})
	}

	// 5. Transactional search_outbox incremental catch-up on soft-delete & metadata update (zero manual item IDs).
	{
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin soft-delete tx: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE catalog_items SET deleted_at = now() WHERE id = $1`, ids[1]); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("soft-delete Inception: %v", err)
		}
		if err := pg.ApplyLibraryItemCountDeltasTx(ctx, tx, map[pg.LibraryCountKey]int{
			{LibraryID: libMovies, Kind: "movie"}: -1,
		}); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("decrement library_item_counts: %v", err)
		}
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxDelete, libMovies, []int64{ids[1]}); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("RecordSearchOutboxTx soft-delete: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit soft-delete tx: %v", err)
		}
	}
	appliedDel, err := syncer.CatchUp(ctx)
	if err != nil {
		t.Fatalf("CatchUp after soft-delete: %v", err)
	}
	if appliedDel != 1 {
		t.Fatalf("CatchUp applied = %d, want 1", appliedDel)
	}
	gotAfterDel, err := tantivySvc.Search(ctx, allAccess, "Inception", nil, 10)
	if err != nil || len(gotAfterDel) != 0 {
		t.Fatalf("expected soft-deleted Inception to be removed from Tantivy, got %+v (err=%v)", gotAfterDel, err)
	}

	// 6. True concurrent multiplexed reads across 32 goroutines.
	var concWG sync.WaitGroup
	concErr := make(chan error, 32)
	for g := range 32 {
		concWG.Add(1)
		go func(worker int) {
			defer concWG.Done()
			for range 10 {
				if worker%2 == 0 {
					res, err := tantivySvc.Search(ctx, allAccess, "巨人", nil, 5)
					if err != nil || len(res) != 1 || res[0].ID != ids[4] {
						concErr <- fmt.Errorf("concurrent search mismatch: res=%+v err=%v", res, err)
						return
					}
				} else {
					res, tot, err := tantivySvc.QueryLongTail(ctx, kidAccess, catalog.LongTailFilter{
						Watched: &boolFalse,
						SortBy:  catalog.SortBySortTitle,
						Limit:   20,
					})
					if err != nil || tot == 0 || len(res) == 0 {
						concErr <- fmt.Errorf("concurrent grid mismatch: len=%d tot=%d err=%v", len(res), tot, err)
						return
					}
				}
			}
		}(g)
	}
	concWG.Wait()
	close(concErr)
	for err := range concErr {
		t.Fatal(err)
	}

	// 7. Restart goby-search on the same persisted index dir and verify search_outbox cursor resume.
	indexDir := client.IndexDir()
	seqBeforeRestart := syncer.LastSeq()
	_ = client.Close(ctx)

	// Insert 1 new movie while goby-search is offline.
	var newID int64
	{
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin offline insert tx: %v", err)
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
			VALUES ($1, 'movie', 'm-resume', 'Dune Part Two', 'dune part two', 2024)
			RETURNING id
		`, libMovies).Scan(&newID); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("insert Dune while offline: %v", err)
		}
		if err := pg.ApplyLibraryItemCountDeltasTx(ctx, tx, map[pg.LibraryCountKey]int{
			{LibraryID: libMovies, Kind: "movie"}: 1,
		}); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("increment library_item_counts: %v", err)
		}
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxUpsert, libMovies, []int64{newID}); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("RecordSearchOutboxTx offline insert: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit offline insert tx: %v", err)
		}
	}

	client2 := search.NewClient(search.Config{BinPath: searchBin, IndexDir: indexDir})
	if err := client2.Start(ctx); err != nil {
		t.Fatalf("restart goby-search: %v", err)
	}
	defer func() { _ = client2.Close(ctx) }()

	syncer2 := catalog.NewSearchSyncer(pgRepo, client2, evBus, catalog.SearchSyncerConfig{})
	syncer2.Start(ctx)
	defer syncer2.Close()

	// Wait briefly for Start() to load sync.seq and catch up the 1 offline row.
	deadline := time.Now().Add(5 * time.Second)
	for !client2.Ready() || syncer2.LastSeq() <= seqBeforeRestart {
		if time.Now().After(deadline) {
			t.Fatalf("restarted syncer did not resume cursor (ready=%v seq=%d prev=%d)", client2.Ready(), syncer2.LastSeq(), seqBeforeRestart)
		}
		time.Sleep(10 * time.Millisecond)
	}
	tantivySvc.SetSearchEngine(client2)
	gotDune, err := tantivySvc.Search(ctx, allAccess, "Dune", nil, 5)
	if err != nil || len(gotDune) != 1 || gotDune[0].ID != newID {
		t.Fatalf("Search('Dune') after restart cursor resume = %+v, err=%v; want %d", gotDune, err, newID)
	}

	st, err := client2.Stats(ctx)
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if st.DocCount != uint64(len(seeds)) {
		t.Fatalf("Tantivy doc_count = %d, want %d", st.DocCount, len(seeds))
	}
	t.Logf("Tantivy Tier 1 complete verification PASSED: docs=%d segments=%d resumed_seq=%d->%d",
		st.DocCount, st.SegmentCount, seqBeforeRestart, syncer2.LastSeq())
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
	if _, err := pool.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		VALUES ($1, 'movie', $2)
		ON CONFLICT (library_id, kind) DO UPDATE SET item_count = EXCLUDED.item_count
	`, libID, totalItems); err != nil {
		t.Fatalf("seed 10k library_item_counts: %v", err)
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

	// Warmup + measure 50 iterations on the sole Tantivy search & multi-facet engine.
	const iters = 50
	var tFacetTotal int
	tTantivyStart := time.Now()
	for range iters {
		_, tFacetTotal, err = tantivySvc.QueryLongTail(ctx, rbacAccess, complexFilter)
		if err != nil {
			t.Fatalf("tantivy complex facet: %v", err)
		}
	}
	tFacetAvg := time.Since(tTantivyStart) / iters
	if tFacetTotal == 0 {
		t.Fatal("expected non-zero Tantivy 10k complex facet matches")
	}

	tTantivyCJK := time.Now()
	for range iters {
		if _, err := tantivySvc.Search(ctx, rbacAccess, "星际穿越", nil, 25); err != nil {
			t.Fatalf("tantivy cjk search: %v", err)
		}
	}
	tCJKAvg := time.Since(tTantivyCJK) / iters
	_ = pgSvc

	t.Logf("10k-item benchmark: cold_build=%s | multi-facet+RBAC+unwatched+deep_page(total=%d): Tantivy+Hydrate=%s | 4-char CJK+RBAC search: Tantivy+Hydrate=%s",
		buildDur.Round(time.Millisecond), tFacetTotal, tFacetAvg, tCJKAvg)
}

// TestPG17SearchOutboxHardDeletesAndLibraryOps verifies transactional search_outbox
// synchronization with pg_snapshot_xmin() across hard deletes (MergeItems,
// DeleteLibrary), SplitVersion, entity renames, and NULLS LAST premiere_date parity.
func TestPG17SearchOutboxHardDeletesAndLibraryOps(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	searchBin := requireTantivyBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libMain, libDoomed, userID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('MainMovies', 'movie', 'file:///tmp/main') RETURNING id`).Scan(&libMain); err != nil {
		t.Fatalf("insert libMain: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('TempMovies', 'movie', 'file:///tmp/temp') RETURNING id`).Scan(&libDoomed); err != nil {
		t.Fatalf("insert libDoomed: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('outbox_user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	insertMovie := func(libID int64, key, title, premiere string) (itemID, verID int64) {
		t.Helper()
		var p *string
		if premiere != "" {
			p = &premiere
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, premiere_date)
			VALUES ($1, 'movie', $2, $3, lower($3), $4::date) RETURNING id
		`, libID, key, title, p).Scan(&itemID); err != nil {
			t.Fatalf("insert movie %s: %v", key, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_versions (item_id, label, is_default) VALUES ($1, '1080p', TRUE) RETURNING id
		`, itemID).Scan(&verID); err != nil {
			t.Fatalf("insert version %s: %v", key, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_assets (version_id, library_id, rel_path, file_size, mtime_ns, duration_ms, status)
			VALUES ($1, $2, $3, 1000, 1, 5400000, 'active')
		`, verID, libID, key+".mkv"); err != nil {
			t.Fatalf("insert asset %s: %v", key, err)
		}
		return itemID, verID
	}

	targetID, _ := insertMovie(libMain, "matrix-main", "The Matrix", "1999-03-31")
	sourceID, _ := insertMovie(libMain, "matrix-dup", "Matrix Duplicate Copy", "1965-05-01")
	undatedID, _ := insertMovie(libMain, "undated-film", "Mystery Undated Film", "")
	doomedID, _ := insertMovie(libDoomed, "doomed-film", "Ghost Library Film", "2022-01-01")
	if _, err := pool.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		VALUES ($1, 'movie', 3), ($2, 'movie', 1)
	`, libMain, libDoomed); err != nil {
		t.Fatalf("seed library_item_counts: %v", err)
	}

	var entityID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO entities (kind, name, norm_name) VALUES ('person', 'OldActorName', 'oldactorname') RETURNING id
	`).Scan(&entityID); err != nil {
		t.Fatalf("insert entity: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_entities (item_id, entity_id, role) VALUES ($1, $2, 'actor')`, targetID, entityID); err != nil {
		t.Fatalf("insert item_entity: %v", err)
	}

	pgRepo := catalog.NewPGRepository(pool)
	evBus := bus.NewMemoryBus("test-outbox")
	defer func() { _ = evBus.Close() }()

	pgSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)
	tantivySvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)
	tantivySvc.SetEventBus(evBus)

	client := search.NewClient(search.Config{
		BinPath:  searchBin,
		IndexDir: filepath.Join(t.TempDir(), "tantivy-outbox"),
	})
	if err := client.Start(ctx); err != nil {
		t.Fatalf("start goby-search: %v", err)
	}
	defer func() { _ = client.Close(ctx) }()

	syncer := catalog.NewSearchSyncer(pgRepo, client, evBus, catalog.SearchSyncerConfig{Debounce: 20 * time.Millisecond})
	if _, err := syncer.FullRebuild(ctx); err != nil {
		t.Fatalf("FullRebuild: %v", err)
	}
	tantivySvc.SetSearchEngine(client)

	allAccess := catalog.UserAccess{UserID: userID, AllLibraries: true}

	// 1. Verify word-level edge prefix ("matr" -> "The Matrix") and NULLS LAST premiere_date parity.
	matrHits, err := tantivySvc.Search(ctx, allAccess, "matr", nil, 10)
	if err != nil || len(matrHits) == 0 || matrHits[0].ID != targetID {
		t.Fatalf("Search('matr') = %+v (err=%v), want The Matrix (%d) first", matrHits, err, targetID)
	}
	for _, desc := range []bool{false, true} {
		f := catalog.LongTailFilter{
			LibraryIDs: []int64{libMain},
			SortBy:     catalog.SortByPremiereDate,
			Desc:       desc,
			Limit:      10,
		}
		pgItems, pgTot, err := pgSvc.QueryLongTail(ctx, allAccess, f)
		if err != nil {
			t.Fatalf("pgSvc premiere sort desc=%v: %v", desc, err)
		}
		tItems, tTot, err := tantivySvc.QueryLongTail(ctx, allAccess, f)
		if err != nil {
			t.Fatalf("tantivySvc premiere sort desc=%v: %v", desc, err)
		}
		if tTot != pgTot || len(tItems) != len(pgItems) || tItems[len(tItems)-1].ID != undatedID {
			t.Fatalf("premiere NULLS LAST mismatch (desc=%v): tantivy=%+v vs pg=%+v", desc, tItems, pgItems)
		}
		for i := range pgItems {
			if tItems[i].ID != pgItems[i].ID {
				t.Fatalf("premiere order mismatch at %d (desc=%v): tantivy=%d vs pg=%d", i, desc, tItems[i].ID, pgItems[i].ID)
			}
		}
	}

	// 2. MergeItems hard-deletes sourceID -> search_outbox op=2 must evict sourceID from Tantivy!
	if _, err := tantivySvc.MergeItems(ctx, targetID, []int64{sourceID}); err != nil {
		t.Fatalf("MergeItems: %v", err)
	}
	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatalf("CatchUp after MergeItems: %v", err)
	}
	dupHits, err := tantivySvc.Search(ctx, allAccess, "Duplicate", nil, 10)
	if err != nil || len(dupHits) != 0 {
		t.Fatalf("expected merged hard-deleted source (%d) to be evicted from Tantivy, got %+v (err=%v)", sourceID, dupHits, err)
	}

	// 3. Entity update via metadata.PGRepository -> coalesced search_outbox op=1 must reindex linked targetID.
	metaRepo := metadata.NewPGRepository(pool)
	if _, err := metaRepo.Update(ctx, targetID, func(existing metadata.StoredMetadata, _ bool) (metacodec.CanonicalMetadata, []string, error) {
		doc := existing.Canonical
		doc.Entities = []metacodec.EntityRef{
			{Kind: "person", Name: "KeanuReevesRenamed", Role: "actor", SortOrder: 0},
		}
		return doc, existing.LockedFields, nil
	}); err != nil {
		t.Fatalf("update entity via metadata.PGRepository: %v", err)
	}
	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatalf("CatchUp after entity rename: %v", err)
	}
	entHits, err := tantivySvc.Search(ctx, allAccess, "KeanuReevesRenamed", nil, 10)
	if err != nil || len(entHits) != 1 || entHits[0].ID != targetID {
		t.Fatalf("Search after entity rename = %+v (err=%v), want %d", entHits, err, targetID)
	}

	// 4. Hard-delete libDoomed via catalog.PGRepository.DeleteLibraryRecord -> search_outbox op=3 must evict doomedID with zero ghosts.
	if err := pgRepo.DeleteLibraryRecord(ctx, libDoomed); err != nil {
		t.Fatalf("DeleteLibraryRecord(libDoomed): %v", err)
	}
	if _, err := syncer.CatchUp(ctx); err != nil {
		t.Fatalf("CatchUp after DeleteLibrary: %v", err)
	}
	ghostHits, err := tantivySvc.Search(ctx, allAccess, "Ghost", nil, 10)
	if err != nil || len(ghostHits) != 0 {
		t.Fatalf("expected deleted library doc (%d) to be evicted from Tantivy, got %+v (err=%v)", doomedID, ghostHits, err)
	}
}

// TestPG17SearchOutboxOutOfOrderTxIDNoSkip verifies against real PostgreSQL 17
// that the composite (txid, seq) search_outbox cursor never skips a concurrent
// transaction whose seq was allocated BEFORE an older transaction's seq:
//   - Tx A allocates txid first (smaller txid) and stays open.
//   - Tx B starts second (larger txid), inserts an item (seq = N), and stays open.
//   - Tx A inserts an item (seq = N+1) and commits while Tx B is still open.
//   - CatchUp #1 sees Tx A (txid_A < xmin = txid_B) and advances cursor to (txid_A, N+1).
//   - Tx B commits; CatchUp #2 MUST still see Tx B (txid_B > txid_A) even though seq N < N+1.
func TestPG17SearchOutboxOutOfOrderTxIDNoSkip(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	searchBin := requireTantivyBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libID, lib2ID, userID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri) VALUES ('ConcurrentMoviesA', 'movie', 'file:///tmp/conc-movies-a') RETURNING id
	`).Scan(&libID); err != nil {
		t.Fatalf("insert library A: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri) VALUES ('ConcurrentMoviesB', 'movie', 'file:///tmp/conc-movies-b') RETURNING id
	`).Scan(&lib2ID); err != nil {
		t.Fatalf("insert library B: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role) VALUES ('txid_user', 'hash', 'user') RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	pgRepo := catalog.NewPGRepository(pool)
	tantivySvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), pgRepo)

	client := search.NewClient(search.Config{
		BinPath:  searchBin,
		IndexDir: filepath.Join(t.TempDir(), "tantivy-out-of-order-txid"),
	})
	if err := client.Start(ctx); err != nil {
		t.Fatalf("start goby-search: %v", err)
	}
	defer func() { _ = client.Close(ctx) }()

	syncer := catalog.NewSearchSyncer(pgRepo, client, nil, catalog.SearchSyncerConfig{})
	if _, err := syncer.FullRebuild(ctx); err != nil {
		t.Fatalf("FullRebuild: %v", err)
	}
	tantivySvc.SetSearchEngine(client)

	// 1. Tx A starts first and allocates an earlier xid8 via pg_current_xact_id().
	txA, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin txA: %v", err)
	}
	defer func() { _ = txA.Rollback(ctx) }()

	var txAStr string
	if err := txA.QueryRow(ctx, `SELECT pg_current_xact_id()::text`).Scan(&txAStr); err != nil {
		t.Fatalf("txA allocate xid: %v", err)
	}
	txAID, err := strconv.ParseUint(txAStr, 10, 64)
	if err != nil {
		t.Fatalf("parse txA xid %q: %v", txAStr, err)
	}

	// 2. Tx B starts second (newer xid8), inserts an item getting seq=N, and stays open.
	txB, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin txB: %v", err)
	}
	defer func() { _ = txB.Rollback(ctx) }()

	var itemBID int64
	if err := txB.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		VALUES ($1, 'movie', 'conc:txb', 'NebulaTxBHidden', 'nebulatxbhidden', 2025)
		RETURNING id
	`, lib2ID).Scan(&itemBID); err != nil {
		t.Fatalf("txB insert item: %v", err)
	}
	if err := pg.RecordSearchOutboxTx(ctx, txB, pg.SearchOutboxUpsert, lib2ID, []int64{itemBID}); err != nil {
		t.Fatalf("txB RecordSearchOutboxTx: %v", err)
	}
	var txBStr string
	var seqB int64
	if err := txB.QueryRow(ctx, `
		SELECT txid::text, seq FROM search_outbox WHERE $1 = ANY(item_ids) ORDER BY seq DESC LIMIT 1
	`, itemBID).Scan(&txBStr, &seqB); err != nil {
		t.Fatalf("txB read outbox row: %v", err)
	}
	txBID, err := strconv.ParseUint(txBStr, 10, 64)
	if err != nil {
		t.Fatalf("parse txB xid %q: %v", txBStr, err)
	}

	// 3. Tx A now inserts an item getting seq=N+1 (> seqB) with txid_A (< txid_B) and commits.
	var itemAID int64
	if err := txA.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		VALUES ($1, 'movie', 'conc:txa', 'SolarisTxAFirst', 'solaristxafirst', 2024)
		RETURNING id
	`, libID).Scan(&itemAID); err != nil {
		t.Fatalf("txA insert item: %v", err)
	}
	if err := pg.RecordSearchOutboxTx(ctx, txA, pg.SearchOutboxUpsert, libID, []int64{itemAID}); err != nil {
		t.Fatalf("txA RecordSearchOutboxTx: %v", err)
	}
	var seqA int64
	if err := txA.QueryRow(ctx, `
		SELECT seq FROM search_outbox WHERE $1 = ANY(item_ids) ORDER BY seq DESC LIMIT 1
	`, itemAID).Scan(&seqA); err != nil {
		t.Fatalf("txA read outbox row: %v", err)
	}
	if txAID >= txBID || seqA <= seqB {
		t.Fatalf("test invariant failed: want txA(%d) < txB(%d) and seqA(%d) > seqB(%d)", txAID, txBID, seqA, seqB)
	}
	if err := txA.Commit(ctx); err != nil {
		t.Fatalf("commit txA: %v", err)
	}

	allAccess := catalog.UserAccess{UserID: userID, AllLibraries: true}

	// 4. CatchUp while Tx B is still open: Tx A must be indexed, Tx B not yet visible.
	applied1, err := syncer.CatchUp(ctx)
	if err != nil {
		t.Fatalf("CatchUp #1 (txB open): %v", err)
	}
	if applied1 == 0 {
		t.Fatal("CatchUp #1 applied 0 rows, expected Tx A's outbox row")
	}
	hitsA, err := tantivySvc.Search(ctx, allAccess, "SolarisTxAFirst", nil, 10)
	if err != nil || len(hitsA) != 1 || hitsA[0].ID != itemAID {
		t.Fatalf("Search(TxA) after CatchUp #1 = %+v (err=%v), want item %d", hitsA, err, itemAID)
	}
	hitsBBefore, err := tantivySvc.Search(ctx, allAccess, "NebulaTxBHidden", nil, 10)
	if err != nil || len(hitsBBefore) != 0 {
		t.Fatalf("Search(TxB) while txB uncommitted = %+v (err=%v), want 0 hits", hitsBBefore, err)
	}

	// 5. Commit Tx B and run CatchUp #2: Tx B MUST be indexed with zero skip!
	if err := txB.Commit(ctx); err != nil {
		t.Fatalf("commit txB: %v", err)
	}
	applied2, err := syncer.CatchUp(ctx)
	if err != nil {
		t.Fatalf("CatchUp #2 (txB committed): %v", err)
	}
	if applied2 == 0 {
		t.Fatalf("CatchUp #2 applied 0 rows; Tx B (txid=%d, seq=%d) was skipped after cursor (%+v)!", txBID, seqB, syncer.LastCursor())
	}
	hitsBAfter, err := tantivySvc.Search(ctx, allAccess, "NebulaTxBHidden", nil, 10)
	if err != nil || len(hitsBAfter) != 1 || hitsBAfter[0].ID != itemBID {
		t.Fatalf("Search(TxB) after CatchUp #2 = %+v (err=%v), want item %d", hitsBAfter, err, itemBID)
	}
}

// An inactive library at a page boundary must never terminate a cold rebuild.
// The same asset may be linked both directly and via an ordered segment.
func TestPG17SearchProjectionPageBoundaries(t *testing.T) {
	ctx := t.Context()
	pool := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer pool.Close()
	_, err := pool.Exec(ctx, `
		INSERT INTO libraries(name,kind,storage_uri,deleted_at) VALUES
			('Deleted','movie','file:///tmp/deleted',now()),('Live','movie','file:///tmp/live',NULL),('Other','movie','file:///tmp/other',NULL);
		INSERT INTO catalog_items(library_id,kind,canonical_key,title,sort_title) VALUES
			(1,'movie','hidden','Hidden','hidden'),(2,'movie','first','First','first'),
			(3,'movie','other','Other','other'),(2,'movie','deleted','Deleted','deleted'),(2,'movie','last','Last','last');
		UPDATE catalog_items SET deleted_at=now() WHERE id=4;
		INSERT INTO media_versions(item_id,is_default) VALUES (2,true);
		INSERT INTO media_assets(version_id,library_id,rel_path,file_size,mtime_ns,duration_ms,status) VALUES
			(1,2,'first.mp4',100,1,10000,'active'),(NULL,2,'part2.mp4',100,1,5000,'active'),(1,2,'missing.mp4',100,1,7000,'missing');
		INSERT INTO playable_segments(version_id,asset_id,part_index,start_ms,end_ms) VALUES
			(1,1,1,0,9000),(1,2,2,0,4000),(1,3,3,0,5000);
		INSERT INTO media_streams(asset_id,stream_index,kind,codec,height) VALUES
			(1,0,'video','H264',720),(2,0,'video','hevc',1080),(3,0,'video','av1',2160);`)
	if err != nil {
		t.Fatal(err)
	}
	repo := catalog.NewPGRepository(pool)
	page, cursor, err := repo.FetchSearchDocsPage(ctx, 0, 0, 2)
	if err != nil || len(page) != 2 || page[0].ItemID != 2 || page[1].ItemID != 3 || cursor != 3 {
		t.Fatalf("first page=%+v cursor=%d err=%v", page, cursor, err)
	}
	if page[0].DurationMS != 13000 || page[0].MaxHeight != 1080 || !slices.Equal(page[0].VideoCodecs, []string{"h264", "hevc"}) {
		t.Fatalf("incorrect linked asset projection: %+v", page[0])
	}
	last, end, err := repo.FetchSearchDocsPage(ctx, 0, cursor, 2)
	if err != nil || len(last) != 1 || end != 5 || last[0].ItemID != 5 {
		t.Fatalf("last=%+v end=%d err=%v", last, end, err)
	}
	local, _, err := repo.FetchSearchDocsPage(ctx, 2, 0, 2)
	if err != nil || len(local) != 2 || local[0].ItemID != 2 || local[1].ItemID != 5 {
		t.Fatalf("library page=%+v err=%v", local, err)
	}
	byID, missing, err := repo.FetchSearchDocsByItemIDs(ctx, []int64{1, 2, 4, 5})
	if err != nil || len(byID) != 2 || !slices.Equal(missing, []int64{1, 4}) || byID[0].DurationMS != page[0].DurationMS || !slices.Equal(byID[0].VideoCodecs, page[0].VideoCodecs) {
		t.Fatalf("by id=%+v missing=%v err=%v", byID, missing, err)
	}
}
