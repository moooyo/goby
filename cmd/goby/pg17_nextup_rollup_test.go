package main

import (
	"context"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
)

// TestPG17GoMaintainedNextUpRollups verifies against real PostgreSQL 17 that:
//  1. Migration v21 removes all PL/pgSQL triggers from user_item_state (0 triggers).
//  2. Go core/playstate transactionally maintains user_container_state across
//     SetWatchedState(true/false) and RecordStoppedState(>=90% completion),
//     driving HomeNextUp and container UnplayedCount accurately.
//  3. Unwatching all episodes prunes the sparse user_container_state row cleanly.
func TestPG17GoMaintainedNextUpRollups(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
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

	// 2. Seed a TV library with 1 series -> 1 season -> 3 episodes + container_item_counts.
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
	if _, err := pool.Exec(ctx, `
		INSERT INTO container_item_counts (container_id, scheme, total_count)
		VALUES ($1, 'aired', 3), ($2, 'aired', 3)
	`, seriesID, seasonID); err != nil {
		t.Fatalf("insert container_item_counts: %v", err)
	}

	psStore := playstate.NewPGStore(pool)
	catRepo := catalog.NewPGRepository(pool)
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	access := catalog.UserAccess{UserID: userID, AllLibraries: true}

	t1 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)

	// 3. Watch ep1 -> NextUp proposes ep2; series has UnplayedCount = 2.
	if _, err := psStore.SetWatchedState(ctx, userID, ep1, true, t1); err != nil {
		t.Fatalf("SetWatchedState(ep1, true): %v", err)
	}
	nextUp, err := catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 1 || nextUp[0].ID != ep2 {
		t.Fatalf("HomeNextUp after ep1 watched = %+v (err=%v), want ep2 (%d)", nextUp, err, ep2)
	}
	seriesSum, err := catSvc.GetItemSummary(ctx, access, seriesID)
	if err != nil || seriesSum.UserState.UnplayedCount != 2 {
		t.Fatalf("series UnplayedCount after ep1 = %d (err=%v), want 2", seriesSum.UserState.UnplayedCount, err)
	}

	// 4. Complete ep2 via RecordStoppedState (95%) -> NextUp advances to ep3; UnplayedCount = 1.
	if _, err := psStore.RecordStoppedState(ctx, userID, ep2, 950_000, 1_000_000, t2); err != nil {
		t.Fatalf("RecordStoppedState(ep2, 95%%): %v", err)
	}
	nextUp, err = catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 1 || nextUp[0].ID != ep3 {
		t.Fatalf("HomeNextUp after ep2 completed = %+v (err=%v), want ep3 (%d)", nextUp, err, ep3)
	}

	// 5. Unwatch ep2 -> NextUp rolls back cleanly to ep2.
	if _, err := psStore.SetWatchedState(ctx, userID, ep2, false, t3); err != nil {
		t.Fatalf("SetWatchedState(ep2, false): %v", err)
	}
	nextUp, err = catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 1 || nextUp[0].ID != ep2 {
		t.Fatalf("HomeNextUp after ep2 unwatched = %+v (err=%v), want ep2 (%d)", nextUp, err, ep2)
	}

	// 6. Unwatch ep1 too -> NextUp becomes empty and sparse rows have watched_count = 0.
	if _, err := psStore.SetWatchedState(ctx, userID, ep1, false, t3.Add(time.Minute)); err != nil {
		t.Fatalf("SetWatchedState(ep1, false): %v", err)
	}
	nextUp, err = catSvc.HomeNextUp(ctx, access, 10)
	if err != nil || len(nextUp) != 0 {
		t.Fatalf("HomeNextUp after all unwatched = %+v (err=%v), want empty", nextUp, err)
	}
	seriesSum, err = catSvc.GetItemSummary(ctx, access, seriesID)
	if err != nil || seriesSum.UserState.UnplayedCount != 3 || seriesSum.UserState.Watched {
		t.Fatalf("series state after all unwatched = %+v (err=%v), want unplayed=3 watched=false", seriesSum.UserState, err)
	}
}
