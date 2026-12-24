package catalog_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/testutil"
)

// TestPG17GoMaintainedNextUpRollups verifies against real PostgreSQL 17 that:
//  1. Migration v21 removes all PL/pgSQL triggers from user_item_state (0 triggers).
//  2. Go core/playstate transactionally maintains user_container_state across
//     SetWatchedState(true/false) and CommitPlaybackStop(>=90% completion),
//     driving HomeNextUp and container UnplayedCount accurately.
//  3. Unwatching all episodes prunes the sparse user_container_state row cleanly.
func TestPG17GoMaintainedNextUpRollups(t *testing.T) {
	dbURL := testutil.RequirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testutil.ResetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	// 1. Assert user_item_state has zero user triggers after v21.
	var trgCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		WHERE c.relname = 'user_item_state' AND NOT t.tgisinternal
	`).Scan(&trgCount); err != nil {
		t.Fatalf("count user_item_state triggers: %v", err)
	}
	if trgCount != 0 {
		t.Fatalf("expected 0 triggers on user_item_state after v21, got %d", trgCount)
	}

	// 2. Seed a TV library with 1 series -> 1 season -> 3 episodes.
	var libID, userID, seriesID, seasonID, ep1, ep2, ep3 int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('TV', 'tv', 'file:///tmp/tv') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('nextup_user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	insertItem := func(kind, key, title string) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
			VALUES ($1, $2, $3, $4, lower($4)) RETURNING id
		`, libID, kind, key, title).Scan(&id); err != nil {
			t.Fatalf("insert %s %s: %v", kind, key, err)
		}
		return id
	}
	seriesID = insertItem("series", "series:andor", "Andor")
	seasonID = insertItem("season", "season:andor:1", "Season 1")
	ep1 = insertItem("episode", "ep:andor:1:1", "Episode 1")
	ep2 = insertItem("episode", "ep:andor:1:2", "Episode 2")
	ep3 = insertItem("episode", "ep:andor:1:3", "Episode 3")

	for _, ord := range []struct {
		itemID   int64
		parentID int64
		seriesID int64
		g, n     int
	}{
		{seasonID, seriesID, seriesID, 1, 0},
		{ep1, seasonID, seriesID, 1, 1},
		{ep2, seasonID, seriesID, 1, 2},
		{ep3, seasonID, seriesID, 1, 3},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			VALUES ($1, 'aired', $2, $3, $4, $5)
		`, ord.itemID, ord.parentID, ord.seriesID, ord.g, ord.n); err != nil {
			t.Fatalf("insert ordering: %v", err)
		}
	}

	if err := pg.RefreshAllMaterializedSummaries(ctx, pool); err != nil {
		t.Fatalf("refresh materialized summaries: %v", err)
	}

	psStore := playstate.NewPGStore(pool)
	catRepo := catalog.NewPGRepository(pool)
	catSvc := catalog.NewService(catRepo)
	access := catalog.UserAccess{UserID: userID, AllLibraries: true}

	t1 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)

	// 3. Watch ep1 -> NextUp proposes ep2; series has UnplayedCount = 2.
	// Direct psStore writes bypass playstate.Service hooks that bump catSvc's
	// playstate generation, so invalidate the user's Home cache explicitly.
	if _, err := psStore.SetWatchedState(ctx, userID, ep1, true, t1); err != nil {
		t.Fatalf("SetWatchedState(ep1, true): %v", err)
	}
	catSvc.InvalidateUser(userID)
	nextUp, err := catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 1 || nextUp[0].ID != ep2 {
		t.Fatalf("HomeNextUp after ep1 watched = %+v (err=%v), want ep2 (%d)", nextUp, err, ep2)
	}
	seriesSum, err := catSvc.GetItemSummary(ctx, access, seriesID)
	if err != nil || seriesSum.UserState.UnplayedCount != 2 {
		t.Fatalf("series UnplayedCount after ep1 = %d (err=%v), want 2", seriesSum.UserState.UnplayedCount, err)
	}

	// 4. Complete ep2 via CommitPlaybackStop (95%) -> NextUp advances to ep3; UnplayedCount = 1.
	if _, _, err := psStore.CommitPlaybackStop(ctx, playstate.StopPlaybackRequest{
		UserID:            userID,
		ItemID:            ep2,
		PositionMS:        950_000,
		LogicalDurationMS: 1_000_000,
		Reason:            playstate.StopReasonNormal,
		Now:               t2,
	}, true, true); err != nil {
		t.Fatalf("CommitPlaybackStop(ep2, 95%%): %v", err)
	}
	catSvc.InvalidateUser(userID)
	nextUp, err = catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 1 || nextUp[0].ID != ep3 {
		t.Fatalf("HomeNextUp after ep2 completed = %+v (err=%v), want ep3 (%d)", nextUp, err, ep3)
	}

	// 5. Unwatch ep2 -> NextUp rolls back cleanly to ep2.
	if _, err := psStore.SetWatchedState(ctx, userID, ep2, false, t3); err != nil {
		t.Fatalf("SetWatchedState(ep2, false): %v", err)
	}
	catSvc.InvalidateUser(userID)
	nextUp, err = catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 1 || nextUp[0].ID != ep2 {
		t.Fatalf("HomeNextUp after ep2 unwatched = %+v (err=%v), want ep2 (%d)", nextUp, err, ep2)
	}

	// 6. Unwatch ep1 too -> NextUp becomes empty and sparse rows have watched_count = 0.
	if _, err := psStore.SetWatchedState(ctx, userID, ep1, false, t3.Add(time.Minute)); err != nil {
		t.Fatalf("SetWatchedState(ep1, false): %v", err)
	}
	catSvc.InvalidateUser(userID)
	nextUp, err = catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 0 {
		t.Fatalf("HomeNextUp after all unwatched = %+v (err=%v), want empty", nextUp, err)
	}
	seriesSum, err = catSvc.GetItemSummary(ctx, access, seriesID)
	if err != nil || seriesSum.UserState.UnplayedCount != 3 || seriesSum.UserState.Watched {
		t.Fatalf("series state after all unwatched = %+v (err=%v), want unplayed=3 watched=false", seriesSum.UserState, err)
	}
}

// TestPG17ConcurrentSetWatchedRollupsNoLostUpdates verifies that concurrent
// SetWatchedState calls for the same user and series under READ COMMITTED
// serialize cleanly via pg_advisory_xact_lock with zero lost updates and zero deadlocks.
func TestPG17ConcurrentSetWatchedRollupsNoLostUpdates(t *testing.T) {
	dbURL := testutil.RequirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testutil.ResetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libID, userID, seriesID, seasonID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('ConcTV', 'tv', 'file:///tmp/conctv') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('conc_user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title) VALUES ($1, 'series', 'series:conc', 'Conc Show', 'conc show') RETURNING id`, libID).Scan(&seriesID); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title) VALUES ($1, 'season', 'season:conc:1', 'Season 1', 'season 0001') RETURNING id`, libID).Scan(&seasonID); err != nil {
		t.Fatalf("insert season: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num) VALUES ($1, 'aired', $2, $2, 1, 0)`, seasonID, seriesID); err != nil {
		t.Fatalf("insert season ordering: %v", err)
	}

	const numEpisodes = 16
	epIDs := make([]int64, numEpisodes)
	for i := range numEpisodes {
		var epID int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
			VALUES ($1, 'episode', $2, $3, lower($3)) RETURNING id
		`, libID, fmt.Sprintf("ep:conc:1:%d", i+1), fmt.Sprintf("Episode %02d", i+1)).Scan(&epID); err != nil {
			t.Fatalf("insert ep %d: %v", i+1, err)
		}
		epIDs[i] = epID
		if _, err := pool.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			VALUES ($1, 'aired', $2, $3, 1, $4)
		`, epID, seasonID, seriesID, i+1); err != nil {
			t.Fatalf("insert ep ordering %d: %v", i+1, err)
		}
	}

	if err := pg.RefreshAllMaterializedSummaries(ctx, pool); err != nil {
		t.Fatalf("refresh materialized summaries: %v", err)
	}

	psStore := playstate.NewPGStore(pool)
	var wg sync.WaitGroup
	errCh := make(chan error, numEpisodes)
	startGate := make(chan struct{})
	for i := range numEpisodes {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			if _, err := psStore.SetWatchedState(ctx, userID, epIDs[idx], true, time.Time{}); err != nil {
				errCh <- fmt.Errorf("ep %d: %w", idx+1, err)
			}
		}(i)
	}
	close(startGate)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent SetWatchedState error: %v", err)
	}

	for _, cid := range []int64{seriesID, seasonID} {
		var watchedCount int
		if err := pool.QueryRow(ctx, `
			SELECT watched_count
			FROM user_container_state
			WHERE user_id = $1 AND container_id = $2 AND scheme = 'aired'
		`, userID, cid).Scan(&watchedCount); err != nil {
			t.Fatalf("query user_container_state(%d): %v", cid, err)
		}
		if watchedCount != numEpisodes {
			t.Fatalf("container %d watched_count = %d, want %d (READ COMMITTED lost update!)", cid, watchedCount, numEpisodes)
		}
	}
}

// TestPG17MusicAlbumContainerItemCounts verifies that ingesting music tracks
// wires catalog_orderings for the parent album so live album progress and
// UnplayedCount hydrate accurately.
func TestPG17MusicAlbumContainerItemCounts(t *testing.T) {
	dbURL := testutil.RequirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testutil.ResetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libID, userID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Music', 'music', 'file:///tmp/music') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert music library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('music_user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	ingRepo := ingest.NewPGRepository(pool)
	batch := ingest.IngestBatch{
		Assets: []ingest.ScannedAsset{
			{
				RelPath:  "Artist/Discovery/01 - One More Time.flac",
				FileSize: 30_000_000,
				MtimeNS:  1000,
				Facts:    probe.AssetFacts{Container: "flac", DurationMS: 320_000},
				Parsed: ingest.ParsedMedia{
					Kind:              ingest.ItemKindTrack,
					CanonicalKey:      "track:daft:discovery:1:1",
					Title:             "One More Time",
					SortTitle:         "one more time",
					AlbumCanonicalKey: "album:daft:discovery",
					AlbumTitle:        "Discovery",
					AlbumSortTitle:    "discovery",
					DiscNumber:        1,
					TrackNumber:       1,
					ReleaseYear:       2001,
				},
			},
			{
				RelPath:  "Artist/Discovery/02 - Aerodynamic.flac",
				FileSize: 25_000_000,
				MtimeNS:  1001,
				Facts:    probe.AssetFacts{Container: "flac", DurationMS: 212_000},
				Parsed: ingest.ParsedMedia{
					Kind:              ingest.ItemKindTrack,
					CanonicalKey:      "track:daft:discovery:1:2",
					Title:             "Aerodynamic",
					SortTitle:         "aerodynamic",
					AlbumCanonicalKey: "album:daft:discovery",
					AlbumTitle:        "Discovery",
					AlbumSortTitle:    "discovery",
					DiscNumber:        1,
					TrackNumber:       2,
					ReleaseYear:       2001,
				},
			},
		},
	}

	recs, err := ingRepo.UpsertBatch(ctx, libID, batch)
	if err != nil {
		t.Fatalf("ingest music UpsertBatch: %v", err)
	}
	if len(recs) != 2 || recs[0].SeriesID <= 0 {
		t.Fatalf("expected album container ID in UpsertedRecord.SeriesID, got %+v", recs)
	}
	albumID := recs[0].SeriesID

	catSvc := catalog.NewService(catalog.NewPGRepository(pool))
	access := catalog.UserAccess{UserID: userID, AllLibraries: true}

	albumSum, err := catSvc.GetItemSummary(ctx, access, albumID)
	if err != nil {
		t.Fatalf("GetItemSummary(album before watch): %v", err)
	}
	if albumSum.UserState.UnplayedCount != 2 || albumSum.UserState.PlayedPercent != 0 {
		t.Fatalf("album UserState before watch = %+v, want UnplayedCount=2 PlayedPercent=0", albumSum.UserState)
	}

	// Mark track 1 watched and verify album UnplayedCount = 1 and PlayedPercent = 50%.
	psStore := playstate.NewPGStore(pool)
	if _, err := psStore.SetWatchedState(ctx, userID, recs[0].ItemID, true, time.Time{}); err != nil {
		t.Fatalf("SetWatchedState(track1): %v", err)
	}
	albumSum, err = catSvc.GetItemSummary(ctx, access, albumID)
	if err != nil {
		t.Fatalf("GetItemSummary(album): %v", err)
	}
	if albumSum.UserState.UnplayedCount != 1 || albumSum.UserState.PlayedPercent != 50 {
		t.Fatalf("album UserState = %+v, want UnplayedCount=1 PlayedPercent=50", albumSum.UserState)
	}
}

// TestPG17MergeItemsCrossSeasonClearsSourceUserContainerState verifies against
// real PostgreSQL 17 that merging a watched episode from Season B into an
// unwatched episode in Season A prunes Season B's stale user_container_state
// row (even when Season B has zero remaining catalog_orderings children) and
// accurately updates Season A and Series rollups.
func TestPG17MergeItemsCrossSeasonClearsSourceUserContainerState(t *testing.T) {
	dbURL := testutil.RequirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testutil.ResetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libID, userID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('CrossSeasonTV', 'tv', 'file:///tmp/cross-tv') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('merge_rollup_user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	insertItem := func(kind, key, title string) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
			VALUES ($1, $2, $3, $4, lower($4)) RETURNING id
		`, libID, kind, key, title).Scan(&id); err != nil {
			t.Fatalf("insert %s %s: %v", kind, key, err)
		}
		return id
	}
	insertOrdering := func(itemID, parentID, seriesID int64, groupNum, itemNum int) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			VALUES ($1, 'aired', $2, $3, $4, $5)
		`, itemID, parentID, seriesID, groupNum, itemNum); err != nil {
			t.Fatalf("insert ordering for item %d: %v", itemID, err)
		}
	}

	seriesID := insertItem("series", "series:cross", "Cross Show")
	seasonA := insertItem("season", "season:cross:1", "Season 1")
	seasonB := insertItem("season", "season:cross:2", "Season 2")
	epA := insertItem("episode", "ep:cross:1:1", "S01E01")
	epB := insertItem("episode", "ep:cross:2:1", "S02E01 Duplicate")

	insertOrdering(seasonA, seriesID, seriesID, 1, 0)
	insertOrdering(seasonB, seriesID, seriesID, 2, 0)
	insertOrdering(epA, seasonA, seriesID, 1, 1)
	insertOrdering(epB, seasonB, seriesID, 2, 1)
	if err := pg.RefreshAllMaterializedSummaries(ctx, pool); err != nil {
		t.Fatalf("refresh materialized summaries: %v", err)
	}

	// Attach one media_version to each episode so MergeItems moves a version cleanly.
	for _, epID := range []int64{epA, epB} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_versions (item_id, label, is_default) VALUES ($1, '1080p', TRUE)
		`, epID); err != nil {
			t.Fatalf("insert version for ep %d: %v", epID, err)
		}
	}

	psStore := playstate.NewPGStore(pool)
	catSvc := catalog.NewService(catalog.NewPGRepository(pool))
	access := catalog.UserAccess{UserID: userID, AllLibraries: true}

	// Mark epB (in Season B) watched; epA (in Season A) remains unwatched.
	t1 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if _, err := psStore.SetWatchedState(ctx, userID, epB, true, t1); err != nil {
		t.Fatalf("SetWatchedState(epB, true): %v", err)
	}

	// Confirm Season B has watched_count = 1 before merge.
	var preSeasonBWatched int
	if err := pool.QueryRow(ctx, `
		SELECT watched_count FROM user_container_state
		WHERE user_id = $1 AND container_id = $2 AND scheme = 'aired'
	`, userID, seasonB).Scan(&preSeasonBWatched); err != nil || preSeasonBWatched != 1 {
		t.Fatalf("pre-merge Season B watched_count = %d (err=%v), want 1", preSeasonBWatched, err)
	}

	// Merge watched epB (Season B) into unwatched epA (Season A).
	// Season B now has ZERO remaining catalog_orderings children.
	if _, err := catSvc.MergeItems(ctx, epA, []int64{epB}); err != nil {
		t.Fatalf("MergeItems(epA, [epB]): %v", err)
	}

	// 1. Season B's stale user_container_state row MUST be pruned (0 rows).
	var seasonBRows int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM user_container_state
		WHERE user_id = $1 AND container_id = $2
	`, userID, seasonB).Scan(&seasonBRows); err != nil {
		t.Fatalf("count Season B user_container_state: %v", err)
	}
	if seasonBRows != 0 {
		t.Fatalf("Season B still has %d stale user_container_state row(s) after cross-season merge; want 0", seasonBRows)
	}

	// 2. Season A's user_container_state MUST now reflect watched_count = 1 and last_watched_item_id = epA.
	var seasonAWatched int
	var seasonALastItem int64
	if err := pool.QueryRow(ctx, `
		SELECT watched_count, COALESCE(last_watched_item_id, 0)
		FROM user_container_state
		WHERE user_id = $1 AND container_id = $2 AND scheme = 'aired'
	`, userID, seasonA).Scan(&seasonAWatched, &seasonALastItem); err != nil {
		t.Fatalf("query Season A user_container_state: %v", err)
	}
	if seasonAWatched != 1 || seasonALastItem != epA {
		t.Fatalf("Season A user_container_state = (watched=%d, last_item=%d), want (1, %d)", seasonAWatched, seasonALastItem, epA)
	}

	// 3. Series rollup MUST also point to epA with watched_count = 1.
	var seriesWatched int
	var seriesLastItem int64
	if err := pool.QueryRow(ctx, `
		SELECT watched_count, COALESCE(last_watched_item_id, 0)
		FROM user_container_state
		WHERE user_id = $1 AND container_id = $2 AND scheme = 'aired'
	`, userID, seriesID).Scan(&seriesWatched, &seriesLastItem); err != nil {
		t.Fatalf("query Series user_container_state: %v", err)
	}
	if seriesWatched != 1 || seriesLastItem != epA {
		t.Fatalf("Series user_container_state = (watched=%d, last_item=%d), want (1, %d)", seriesWatched, seriesLastItem, epA)
	}

	// 4. Hydrated summaries agree with rollups.
	sumA, err := catSvc.GetItemSummary(ctx, access, seasonA)
	if err != nil || !sumA.UserState.Watched || sumA.UserState.UnplayedCount != 0 || sumA.UserState.PlayedPercent != 100 {
		t.Fatalf("Season A summary UserState = %+v (err=%v), want watched=true unplayed=0 pct=100", sumA.UserState, err)
	}
	sumB, err := catSvc.GetItemSummary(ctx, access, seasonB)
	if err != nil || sumB.UserState.Watched || sumB.UserState.UnplayedCount != 0 || sumB.UserState.PlayedPercent != 0 {
		t.Fatalf("Season B summary UserState = %+v (err=%v), want watched=false unplayed=0 pct=0", sumB.UserState, err)
	}
}

func TestPG17HomeNextUpAndSeriesEpisodesEnforceSeasonRBAC(t *testing.T) {
	dbURL := testutil.RequirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := testutil.ResetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	var libID, userID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('TV', 'tv', 'file:///tmp/tv') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('season_rbac_user', 'hash', 'user') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	insertItem := func(kind, key, title string, rating *int16, tags []string) int64 {
		t.Helper()
		if tags == nil {
			tags = []string{}
		}
		var id int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, parental_rating, tags)
			VALUES ($1, $2, $3, $4, lower($4), $5, $6) RETURNING id
		`, libID, kind, key, title, rating, tags).Scan(&id); err != nil {
			t.Fatalf("insert %s %s: %v", kind, key, err)
		}
		return id
	}

	r18 := int16(18)
	seriesID := insertItem("series", "series:rbac", "RBAC Show", nil, nil)
	s1 := insertItem("season", "season:rbac:1", "Season 1", nil, nil)
	s2 := insertItem("season", "season:rbac:2", "Season 2 Mature", &r18, []string{"nsfw"})
	s3 := insertItem("season", "season:rbac:3", "Season 3 Clean", nil, nil)
	ep1 := insertItem("episode", "ep:rbac:1:1", "S1E1", nil, nil)
	ep2 := insertItem("episode", "ep:rbac:2:1", "S2E1", nil, nil) // episode itself has no rating/tags; parent season is restricted!
	ep3 := insertItem("episode", "ep:rbac:3:1", "S3E1", nil, nil)

	for _, ord := range []struct{ itemID, parentID, seriesID int64; g, n int }{
		{s1, seriesID, seriesID, 1, 0},
		{s2, seriesID, seriesID, 2, 0},
		{s3, seriesID, seriesID, 3, 0},
		{ep1, s1, seriesID, 1, 1},
		{ep2, s2, seriesID, 2, 1},
		{ep3, s3, seriesID, 3, 1},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
			VALUES ($1, 'aired', $2, $3, $4, $5)
		`, ord.itemID, ord.parentID, ord.seriesID, ord.g, ord.n); err != nil {
			t.Fatalf("insert ordering: %v", err)
		}
	}
	if err := pg.RefreshAllMaterializedSummaries(ctx, pool); err != nil {
		t.Fatalf("refresh summaries: %v", err)
	}

	psStore := playstate.NewPGStore(pool)
	catSvc := catalog.NewService(catalog.NewPGRepository(pool))
	if _, err := psStore.SetWatchedState(ctx, userID, ep1, true, time.Now().UTC()); err != nil {
		t.Fatalf("SetWatchedState(ep1): %v", err)
	}
	catSvc.InvalidateUser(userID)

	// 1. Restricted parental rating skips Season 2's ep2 and recommends Season 3's ep3.
	max13 := int16(13)
	kidAccess := catalog.UserAccess{UserID: userID, AllLibraries: true, MaxParentalRating: &max13}
	nextUpKid, err := catSvc.HomeNextUp(ctx, kidAccess, 10)
	if err != nil || len(nextUpKid) != 1 || nextUpKid[0].ID != ep3 {
		t.Fatalf("kid HomeNextUp = %+v (err=%v), want ep3 (%d)", nextUpKid, err, ep3)
	}

	// 2. Blocked tag on Season 2 skips ep2 and recommends ep3.
	tagAccess := catalog.UserAccess{UserID: userID, AllLibraries: true, BlockedTags: []string{"nsfw"}}
	nextUpTag, err := catSvc.HomeNextUp(ctx, tagAccess, 10)
	if err != nil || len(nextUpTag) != 1 || nextUpTag[0].ID != ep3 {
		t.Fatalf("blocked-tag HomeNextUp = %+v (err=%v), want ep3 (%d)", nextUpTag, err, ep3)
	}

	// 3. Soft-deleted Season 2 skips ep2 even for unfiltered admin access (in both NextUp and SeriesEpisodes).
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET deleted_at = now() WHERE id = $1`, s2); err != nil {
		t.Fatalf("soft-delete s2: %v", err)
	}
	catSvc.InvalidateLibraryDetails(libID)
	unfiltered := catalog.UserAccess{UserID: userID, AllLibraries: true}
	nextUpAdmin, err := catSvc.HomeNextUp(ctx, unfiltered, 10)
	if err != nil || len(nextUpAdmin) != 1 || nextUpAdmin[0].ID != ep3 {
		t.Fatalf("admin HomeNextUp after season soft-delete = %+v (err=%v), want ep3 (%d)", nextUpAdmin, err, ep3)
	}
	eps, err := catSvc.SeriesEpisodes(ctx, unfiltered, seriesID, 0)
	if err != nil || len(eps) != 2 || eps[0].ID != ep1 || eps[1].ID != ep3 {
		t.Fatalf("admin SeriesEpisodes after season soft-delete = %+v (err=%v), want [ep1, ep3]", eps, err)
	}
}
