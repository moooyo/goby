//go:build linux

package library

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestQueryLatestPureTVFastPathAndLinearizableInvalidation(t *testing.T) {
	fixture := mediaSourceTestCatalog(t, nil)
	principal, _ := playbackMediaTestPrincipal(t, fixture, false)

	// Create a dedicated pure TV library with 2 Series:
	// - Series A: 2-hop (Series -> Season 1 -> Ep1 older, Ep2 newest)
	// - Series B: 1-hop (Series -> Ep3 middle)
	tvLibID := "11111111111111111111111111111111"
	seriesAID := "11111111111111111111111111111121"
	seasonA1ID := "11111111111111111111111111111122"
	epA1ID := "11111111111111111111111111111123"
	epA2ID := "11111111111111111111111111111124"
	seriesBID := "11111111111111111111111111111131"
	epB1ID := "11111111111111111111111111111132"
	epB2ID := "11111111111111111111111111111133"

	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO libraries (id, name, collection_type) VALUES ($1, 'TV Shows', 'tvshows')`, tvLibID); err != nil {
		t.Fatalf("seed pure TV library row: %v", err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `
		INSERT INTO items (id, library_id, parent_id, name, sort_name, type, path, overview, is_folder, index_number, parent_index_number, created_at)
		VALUES
			($1, $1, NULL, 'TV Shows', 'tv shows', 'CollectionFolder', '/tv', '', true, 0, 0, $8),
			($2, $1, $1, 'Series A', 'series a', 'Series', '/tv/Series A', '', true, 0, 0, $8),
			($3, $1, $2, 'Season 1', 'season 1', 'Season', '/tv/Series A/Season 1', '', true, 1, 0, $8),
			($4, $1, $3, 'Ep A1', 'ep a1', 'Episode', '/tv/Series A/Season 1/S01E01.mp4', '', false, 1, 1, $9),
			($5, $1, $3, 'Ep A2', 'ep a2', 'Episode', '/tv/Series A/Season 1/S01E02.mp4', '', false, 2, 1, $11),
			($6, $1, $1, 'Series B', 'series b', 'Series', '/tv/Series B', '', true, 0, 0, $8),
			($7, $1, $6, 'Ep B1', 'ep b1', 'Episode', '/tv/Series B/S01E01.mp4', '', false, 1, 1, $10)
	`, tvLibID, seriesAID, seasonA1ID, epA1ID, epA2ID, seriesBID, epB1ID,
		baseTime, baseTime.Add(1*time.Minute), baseTime.Add(2*time.Minute), baseTime.Add(3*time.Minute)); err != nil {
		t.Fatalf("seed pure TV library items: %v", err)
	}

	tracer := &verifyHotQueryTracer{}
	cfg := fixture.pool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(fixture.ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	if err := fixture.store.Close(fixture.ctx); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}
	store, err := New(tracedPool, fixture.store.prober, []string{fixture.allowedRoot})
	if err != nil {
		t.Fatalf("create traced store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	unplayed := false
	q := Query{
		UserID:           principal.User.ID,
		ParentID:         tvLibID,
		Limit:            16,
		IsPlayed:         &unplayed,
		IncludeItemTypes: []string{"Movie", "Episode", "Audio", "Video"},
		Projection: QueryProjection{
			Browse:            true,
			EntitiesDisabled:  true,
			MarkersDisabled:   true,
			SubtitlesDisabled: true,
			MediaSummaryOnly:  true,
		},
	}

	// First two calls establish the watermark and promote latestShapeTV.
	for attempt := range 2 {
		res, err := store.QueryLatest(fixture.ctx, q, true)
		if err != nil || len(res) != 2 || res[0].Item.ID != seriesAID || res[0].ChildCount != 2 || res[1].Item.ID != seriesBID || res[1].ChildCount != 1 {
			t.Fatalf("warmup %d TV QueryLatest failed: res=%+v err=%v", attempt, res, err)
		}
	}

	// Third call must execute 1 single warm SQL query without touching items.
	tracer.reset()
	tracer.enabled.Store(true)
	warmRes, err := store.QueryLatest(fixture.ctx, q, true)
	tracer.enabled.Store(false)
	if err != nil || len(warmRes) != 2 {
		t.Fatalf("warm TV QueryLatest failed: res=%+v err=%v", warmRes, err)
	}
	if warmRes[0].Item.ID != seriesAID || warmRes[0].ChildCount != 2 ||
		warmRes[0].Item.UserData == nil || warmRes[0].Item.UserData.Played ||
		warmRes[0].Item.UserData.UnplayedItemCount == nil || *warmRes[0].Item.UserData.UnplayedItemCount != 2 ||
		warmRes[0].Item.Metadata == nil || warmRes[0].Item.Metadata.DisplayOrder != "Aired" {
		t.Fatalf("unexpected warm Series A result: %+v ud=%+v meta=%+v", warmRes[0], warmRes[0].Item.UserData, warmRes[0].Item.Metadata)
	}
	queries := tracer.snapshot()
	if len(queries) != 1 {
		t.Fatalf("expected 1 SQL statement on warm TV QueryLatest, got %d: %v", len(queries), queries)
	}
	if strings.Contains(queries[0], "FROM items") || strings.Contains(queries[0], "item_theme_resources") {
		t.Fatalf("warm TV QueryLatest unexpectedly scanned items or aux tables: %s", queries[0])
	}

	// Marking Series A's newest episode (Ep A2, +3m) played must immediately reorder Series B (+2m) ahead of Series A (+1m)
	// and decrement Series A's ChildCount and UnplayedItemCount from 2 to 1.
	if _, err := store.SetPlayed(fixture.ctx, principal.User.ID, epA2ID, true, nil); err != nil {
		t.Fatalf("SetPlayed epA2: %v", err)
	}
	reordered, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(reordered) != 2 || reordered[0].Item.ID != seriesBID || reordered[1].Item.ID != seriesAID ||
		reordered[1].ChildCount != 1 || reordered[1].Item.UserData == nil || *reordered[1].Item.UserData.UnplayedItemCount != 1 {
		t.Fatalf("expected Series B ahead of Series A with ChildCount=1 after playing Ep A2, got res=%+v err=%v", reordered, err)
	}

	// Marking Series A's remaining episode (Ep A1) played hides Series A when IsPlayed=false,
	// while IsPlayed=nil still shows Series A first (+3m) with Played=true, UnplayedItemCount=0, ChildCount=2.
	if _, err := store.SetPlayed(fixture.ctx, principal.User.ID, epA1ID, true, nil); err != nil {
		t.Fatalf("SetPlayed epA1: %v", err)
	}
	unplayedOnly, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(unplayedOnly) != 1 || unplayedOnly[0].Item.ID != seriesBID {
		t.Fatalf("expected only Series B unplayed, got res=%+v err=%v", unplayedOnly, err)
	}
	qAll := q
	qAll.IsPlayed = nil
	allRes, err := store.QueryLatest(fixture.ctx, qAll, true)
	if err != nil || len(allRes) != 2 || allRes[0].Item.ID != seriesAID || allRes[0].ChildCount != 2 ||
		allRes[0].Item.UserData == nil || !allRes[0].Item.UserData.Played || *allRes[0].Item.UserData.UnplayedItemCount != 0 {
		t.Fatalf("expected Series A played=true unplayed=0 childCount=2 in IsPlayed=nil, got res=%+v err=%v", allRes, err)
	}

	// Updating item_metadata_state and series_display_orders (neither bumps catalog_epoch)
	// must be detected immediately via meta_clean.
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO item_metadata_state (item_id, automatic, source_key, overrides, locked_values, effective, revision)
		VALUES ($1, '{}'::jsonb, '{}'::jsonb, '{"Overview":"TV Override"}'::jsonb, '{}'::jsonb, '{"Overview":"TV Override"}'::jsonb, 1)
		ON CONFLICT (item_id) DO UPDATE SET overrides = EXCLUDED.overrides, effective = EXCLUDED.effective, revision = item_metadata_state.revision + 1`, seriesBID); err != nil {
		t.Fatalf("upsert Series B metadata_state: %v", err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO series_display_orders (series_id, revision, display_order, provider_series_id, provider_group_id, group_name, mapping_sha256, entry_count, last_edited_by, fetched_at)
		VALUES ($1, 1, 'Dvd', '12345', 'grp-1', 'DVD Order', repeat('a', 64), 1, 'admin', now())
		ON CONFLICT (series_id) DO UPDATE SET display_order = EXCLUDED.display_order, revision = series_display_orders.revision + 1`, seriesBID); err != nil {
		t.Fatalf("upsert Series B display_order: %v", err)
	}
	metaUpdated, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(metaUpdated) != 1 || metaUpdated[0].Item.Metadata == nil ||
		metaUpdated[0].Item.Metadata.Overview != "TV Override" || metaUpdated[0].Item.Metadata.DisplayOrder != "Dvd" {
		t.Fatalf("expected immediate metadata/display_order invalidation, got res=%+v err=%v", metaUpdated, err)
	}

	// Adding a new episode bumps catalog_epoch and immediately increments Series B ChildCount to 2.
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO items (id, library_id, parent_id, name, sort_name, type, path, overview, is_folder, index_number, parent_index_number, created_at)
		VALUES ($1, $2, $3, 'Ep B2', 'ep b2', 'Episode', '/tv/Series B/S01E02.mp4', '', false, 2, 1, $4)`,
		epB2ID, tvLibID, seriesBID, baseTime.Add(4*time.Minute)); err != nil {
		t.Fatalf("insert new episode: %v", err)
	}
	afterNewEp, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(afterNewEp) != 1 || afterNewEp[0].Item.ID != seriesBID || afterNewEp[0].ChildCount != 2 {
		t.Fatalf("expected Series B ChildCount=2 after new episode, got res=%+v err=%v", afterNewEp, err)
	}

	// Folder restriction must immediately return ErrNotFound.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{"EnableAllFolders":false,"EnabledFolders":[]}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("restrict user folders: %v", err)
	}
	if _, err := store.QueryLatest(fixture.ctx, q, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unauthorized TV library, got %v", err)
	}
}

func TestFolderLeafCacheAndCollectionFavoritesOptimizations(t *testing.T) {
	fixture := mediaSourceTestCatalog(t, nil)
	principal, _ := playbackMediaTestPrincipal(t, fixture, false)

	// Seed a second user and private/public playlists to verify O(caller) visible_collections isolation.
	otherUserID := "22222222222222222222222222222221"
	if _, err := fixture.pool.Exec(fixture.ctx, `
		INSERT INTO users (id, name, normalized_name, password_hash, is_administrator, is_disabled, policy)
		VALUES ($1, 'other-user', 'other-user', 'x', false, false, '{"EnableAllFolders":true}'::jsonb)
	`, otherUserID); err != nil {
		t.Fatalf("insert second user: %v", err)
	}

	tvLibID := "33333333333333333333333333333311"
	seriesID := "33333333333333333333333333333312"
	seasonID := "33333333333333333333333333333313"
	ep1ID := "33333333333333333333333333333314"
	ep2ID := "33333333333333333333333333333315"
	now := time.Now().UTC()
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO libraries (id, name, collection_type) VALUES ($1, 'Shows', 'tvshows')`, tvLibID); err != nil {
		t.Fatalf("seed shows library: %v", err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `
		INSERT INTO items (id, library_id, parent_id, name, sort_name, type, path, overview, is_folder, index_number, parent_index_number, created_at)
		VALUES
			($1, $1, NULL, 'Shows', 'shows', 'CollectionFolder', '/shows', '', true, 0, 0, $5),
			($2, $1, $1, 'Show One', 'show one', 'Series', '/shows/Show One', '', true, 0, 0, $5),
			($3, $1, $2, 'Season 1', 'season 1', 'Season', '/shows/Show One/Season 1', '', true, 1, 0, $5),
			($4, $1, $3, 'Ep 1', 'ep 1', 'Episode', '/shows/Show One/Season 1/S01E01.mp4', '', false, 1, 1, $5)
	`, tvLibID, seriesID, seasonID, ep1ID, now); err != nil {
		t.Fatalf("seed shows items: %v", err)
	}

	tracer := &verifyHotQueryTracer{}
	cfg := fixture.pool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(fixture.ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	if err := fixture.store.Close(fixture.ctx); err != nil {
		t.Fatalf("close fixture store: %v", err)
	}
	store, err := New(tracedPool, fixture.store.prober, []string{fixture.allowedRoot})
	if err != nil {
		t.Fatalf("create traced store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close(context.Background()) })

	// 1. FolderLeafCache warms across 2 TV Shows grid calls and eliminates folder_descendants on call 3.
	tvQuery := Query{
		UserID:           principal.User.ID,
		ParentID:         tvLibID,
		Recursive:        true,
		IncludeItemTypes: []string{"Series"},
		Limit:            50,
		Projection: QueryProjection{
			Browse:                   true,
			EntitiesDisabled:         true,
			MarkersDisabled:          true,
			SubtitlesDisabled:        true,
			MediaSummaryOnly:         true,
			CollectionSharesDisabled: true,
		},
	}
	for range 2 {
		res, err := store.QueryItems(fixture.ctx, tvQuery)
		if err != nil || len(res.Items) != 1 || res.Items[0].UserData == nil || *res.Items[0].UserData.UnplayedItemCount != 1 {
			t.Fatalf("warmup TV grid failed: res=%+v err=%v", res, err)
		}
	}
	tracer.reset()
	tracer.enabled.Store(true)
	warmTV, err := store.QueryItems(fixture.ctx, tvQuery)
	tracer.enabled.Store(false)
	if err != nil || len(warmTV.Items) != 1 || warmTV.Items[0].UserData == nil || *warmTV.Items[0].UserData.UnplayedItemCount != 1 {
		t.Fatalf("warm TV grid failed: res=%+v err=%v", warmTV, err)
	}
	for _, sqlText := range tracer.snapshot() {
		if strings.Contains(sqlText, "folder_descendants") {
			t.Fatalf("warm TV grid unexpectedly executed folder_descendants traversal: %s", sqlText)
		}
	}

	// Inserting Ep 2 bumps catalog_epoch and immediately updates UnplayedItemCount to 2.
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO items (id, library_id, parent_id, name, sort_name, type, path, overview, is_folder, index_number, parent_index_number, created_at)
		VALUES ($1, $2, $3, 'Ep 2', 'ep 2', 'Episode', '/shows/Show One/Season 1/S01E02.mp4', '', false, 2, 1, $4)`,
		ep2ID, tvLibID, seasonID, now.Add(time.Minute)); err != nil {
		t.Fatalf("insert ep2: %v", err)
	}
	afterEp2, err := store.QueryItems(fixture.ctx, tvQuery)
	if err != nil || len(afterEp2.Items) != 1 || *afterEp2.Items[0].UserData.UnplayedItemCount != 2 {
		t.Fatalf("expected UnplayedItemCount=2 immediately after new episode, got %+v err=%v", afterEp2, err)
	}

	// 2. Playlists visible_collections isolation + CollectionSharesDisabled skipping shares query.
	ownPlaylist, err := store.CreateCollection(fixture.ctx, Subject{UserID: principal.User.ID}, PlaylistKind, CollectionInput{Name: "Mine", ItemIDs: []string{fixture.item.ID}})
	if err != nil {
		t.Fatalf("create own playlist: %v", err)
	}
	_, err = store.CreateCollection(fixture.ctx, Subject{UserID: otherUserID}, PlaylistKind, CollectionInput{Name: "Other Private", ItemIDs: []string{fixture.item.ID}})
	if err != nil {
		t.Fatalf("create other private playlist: %v", err)
	}
	pubPlaylist, err := store.CreateCollection(fixture.ctx, Subject{UserID: otherUserID}, PlaylistKind, CollectionInput{Name: "Other Public", IsPublic: true, ItemIDs: []string{fixture.item.ID}})
	if err != nil {
		t.Fatalf("create public playlist: %v", err)
	}

	tracer.reset()
	tracer.enabled.Store(true)
	plRes, err := store.QueryItems(fixture.ctx, Query{
		UserID:           principal.User.ID,
		Recursive:        true,
		IncludeItemTypes: []string{PlaylistKind},
		Limit:            50,
		Projection: QueryProjection{
			Browse:                   true,
			EntitiesDisabled:         true,
			MarkersDisabled:          true,
			SubtitlesDisabled:        true,
			MediaSummaryOnly:         true,
			CollectionSharesDisabled: true,
		},
	})
	tracer.enabled.Store(false)
	if err != nil || plRes.TotalRecordCount != 2 || len(plRes.Items) != 2 {
		t.Fatalf("expected 2 visible playlists (own + public), got total=%d len=%d err=%v", plRes.TotalRecordCount, len(plRes.Items), err)
	}
	gotIDs := map[string]bool{plRes.Items[0].ID: true, plRes.Items[1].ID: true}
	if !gotIDs[ownPlaylist.ID] || !gotIDs[pubPlaylist.ID] {
		t.Fatalf("unexpected visible playlist IDs: %+v", gotIDs)
	}
	sawVisibleCTE := false
	for _, sqlText := range tracer.snapshot() {
		if strings.Contains(sqlText, "visible_collections AS MATERIALIZED") {
			sawVisibleCTE = true
		}
		if strings.Contains(sqlText, "SELECT collection_id,user_id,can_edit FROM media_collection_shares") {
			t.Fatalf("expected CollectionSharesDisabled to skip shares batch query: %s", sqlText)
		}
	}
	if !sawVisibleCTE {
		t.Fatalf("expected Playlist listing to use visible_collections CTE")
	}

	// 3. Favorites semi-join + single-pass combined count.
	if _, err := store.SetFavorite(fixture.ctx, principal.User.ID, fixture.item.ID, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	fav := true
	favRes, err := store.QueryItems(fixture.ctx, Query{
		UserID:     principal.User.ID,
		Recursive:  true,
		IsFavorite: &fav,
		Limit:      50,
		Projection: QueryProjection{Browse: true, EntitiesDisabled: true, MarkersDisabled: true, SubtitlesDisabled: true, MediaSummaryOnly: true, CollectionSharesDisabled: true},
	})
	if err != nil || favRes.TotalRecordCount != 1 || len(favRes.Items) != 1 || favRes.Items[0].ID != fixture.item.ID {
		t.Fatalf("expected 1 favorite item, got total=%d items=%+v err=%v", favRes.TotalRecordCount, favRes.Items, err)
	}
}
