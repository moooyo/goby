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

func TestItemsSingleQueryFastPathAndLinearizableInvalidation(t *testing.T) {
	fixture := mediaSourceTestCatalog(t, nil)
	principal, _ := playbackMediaTestPrincipal(t, fixture, false)

	tvLibID := "44444444444444444444444444444411"
	seriesID := "44444444444444444444444444444412"
	seasonID := "44444444444444444444444444444413"
	ep1ID := "44444444444444444444444444444414"
	movie2ID := "44444444444444444444444444444415"
	now := time.Now().UTC()

	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO libraries (id, name, collection_type) VALUES ($1, 'TV Fast', 'tvshows')`, tvLibID); err != nil {
		t.Fatalf("seed tv lib: %v", err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `
		INSERT INTO items (id, library_id, parent_id, name, sort_name, type, path, overview, is_folder, index_number, parent_index_number, created_at)
		VALUES
			($1, $1, NULL, 'TV Fast', 'tv fast', 'CollectionFolder', '/tvfast', '', true, 0, 0, $5),
			($2, $1, $1, 'Fast Show', 'fast show', 'Series', '/tvfast/Fast Show', '', true, 0, 0, $5),
			($3, $1, $2, 'Season 1', 'season 1', 'Season', '/tvfast/Fast Show/Season 1', '', true, 1, 0, $5),
			($4, $1, $3, 'Ep 1', 'ep 1', 'Episode', '/tvfast/Fast Show/Season 1/S01E01.mp4', '', false, 1, 1, $5)
	`, tvLibID, seriesID, seasonID, ep1ID, now); err != nil {
		t.Fatalf("seed tv items: %v", err)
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

	proj := QueryProjection{
		Browse:                   true,
		EntitiesDisabled:         true,
		MarkersDisabled:          true,
		SubtitlesDisabled:        true,
		MediaSummaryOnly:         true,
		CollectionSharesDisabled: true,
	}

	// 1. Movies grid warms browseCache (flags + count) in 2 calls; 3rd call runs 1 SQL query with no count(*) OVER () and no BEGIN/COMMIT.
	movieQ := Query{
		UserID:           principal.User.ID,
		ParentID:         fixture.library.ID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		SortBy:           "DateCreated",
		SortOrder:        "Descending",
		Limit:            50,
		Projection:       proj,
	}
	for attempt := range 2 {
		res, err := store.QueryItems(fixture.ctx, movieQ)
		if err != nil || res.TotalRecordCount != 1 || len(res.Items) != 1 || res.Items[0].ID != fixture.item.ID {
			t.Fatalf("warmup %d movie grid failed: res=%+v err=%v", attempt, res, err)
		}
	}
	tracer.reset()
	tracer.enabled.Store(true)
	warmMovies, err := store.QueryItems(fixture.ctx, movieQ)
	tracer.enabled.Store(false)
	if err != nil || warmMovies.TotalRecordCount != 1 || len(warmMovies.Items) != 1 {
		t.Fatalf("warm movie grid failed: res=%+v err=%v", warmMovies, err)
	}
	queries := tracer.snapshot()
	if len(queries) != 1 {
		t.Fatalf("expected 1 SQL query on warm Movies grid, got %d: %v", len(queries), queries)
	}
	if strings.Contains(queries[0], "count(*) OVER") || strings.Contains(queries[0], "item_theme_resources") {
		t.Fatalf("warm Movies grid unexpectedly computed live count or probed themes: %s", queries[0])
	}

	// 2. TV Shows grid warms folderLeafCache + browseCache, then runs in 1 single SQL query!
	tvQ := Query{
		UserID:           principal.User.ID,
		ParentID:         tvLibID,
		Recursive:        true,
		IncludeItemTypes: []string{"Series"},
		SortBy:           "SortName",
		SortOrder:        "Ascending",
		Limit:            50,
		Projection:       proj,
	}
	for range 3 {
		res, err := store.QueryItems(fixture.ctx, tvQ)
		if err != nil || res.TotalRecordCount != 1 || len(res.Items) != 1 || res.Items[0].UserData == nil || *res.Items[0].UserData.UnplayedItemCount != 1 {
			t.Fatalf("warmup TV grid failed: res=%+v err=%v", res, err)
		}
	}
	tracer.reset()
	tracer.enabled.Store(true)
	warmTV, err := store.QueryItems(fixture.ctx, tvQ)
	tracer.enabled.Store(false)
	if err != nil || warmTV.TotalRecordCount != 1 || len(warmTV.Items) != 1 || warmTV.Items[0].UserData == nil || *warmTV.Items[0].UserData.UnplayedItemCount != 1 {
		t.Fatalf("warm TV grid failed: res=%+v err=%v", warmTV, err)
	}
	tvQueries := tracer.snapshot()
	if len(tvQueries) != 1 {
		t.Fatalf("expected 1 SQL query on warm TV Shows grid, got %d: %v", len(tvQueries), tvQueries)
	}
	if strings.Contains(tvQueries[0], "folder_descendants") || strings.Contains(tvQueries[0], "count(*) OVER") {
		t.Fatalf("warm TV grid unexpectedly traversed folders or recounted: %s", tvQueries[0])
	}

	// 3. Marking movie played reflects immediately in warm single-query Movies grid.
	if _, err := store.SetPlayed(fixture.ctx, principal.User.ID, fixture.item.ID, true, nil); err != nil {
		t.Fatalf("SetPlayed: %v", err)
	}
	afterPlayed, err := store.QueryItems(fixture.ctx, movieQ)
	if err != nil || len(afterPlayed.Items) != 1 || afterPlayed.Items[0].UserData == nil || !afterPlayed.Items[0].UserData.Played {
		t.Fatalf("expected Played=true immediately on warm Movies grid, got %+v err=%v", afterPlayed, err)
	}

	// 4. Inserting a new movie bumps catalog_epoch and immediately updates TotalRecordCount to 2.
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO items (id, library_id, parent_id, name, sort_name, type, path, overview, is_folder, index_number, parent_index_number, created_at)
		VALUES ($1, $2, $2, 'Movie 2', 'movie 2', 'Movie', '/movies/Movie2.mp4', '', false, 0, 0, $3)`,
		movie2ID, fixture.library.ID, now.Add(time.Minute)); err != nil {
		t.Fatalf("insert movie 2: %v", err)
	}
	afterInsert, err := store.QueryItems(fixture.ctx, movieQ)
	if err != nil || afterInsert.TotalRecordCount != 2 || len(afterInsert.Items) != 2 {
		t.Fatalf("expected TotalRecordCount=2 immediately after movie insert, got total=%d len=%d err=%v", afterInsert.TotalRecordCount, len(afterInsert.Items), err)
	}

	// 5. Folder restriction returns ErrNotFound immediately.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{"EnableAllFolders":false,"EnabledFolders":[]}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("restrict folders: %v", err)
	}
	if _, err := store.QueryItems(fixture.ctx, movieQ); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for restricted library, got %v", err)
	}
}

func TestPlaylistCombinedSummaryImagesAndFastLeafWrites(t *testing.T) {
	fixture := mediaSourceTestCatalog(t, nil)
	principal, _ := playbackMediaTestPrincipal(t, fixture, false)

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

	pl, err := store.CreateCollection(fixture.ctx, Subject{UserID: principal.User.ID}, PlaylistKind, CollectionInput{
		Name:    "Flat List",
		ItemIDs: []string{fixture.item.ID},
	})
	if err != nil {
		t.Fatalf("create playlist: %v", err)
	}

	// 1. Listing playlists uses combined collection info + derived user data in 1 query (not 3).
	tracer.reset()
	tracer.enabled.Store(true)
	res, err := store.QueryItems(fixture.ctx, Query{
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
	if err != nil || len(res.Items) != 1 || res.Items[0].Collection == nil || res.Items[0].Collection.ItemCount != 1 ||
		res.Items[0].UserData == nil || *res.Items[0].UserData.UnplayedItemCount != 1 {
		t.Fatalf("playlist listing failed: res=%+v err=%v", res, err)
	}
	collectionEntryScans := 0
	for _, q := range tracer.snapshot() {
		if strings.Contains(q, "FROM media_collection_entries") {
			collectionEntryScans++
		}
	}
	if collectionEntryScans != 1 {
		t.Fatalf("expected exactly 1 combined media_collection_entries query, got %d", collectionEntryScans)
	}

	// 2. ImagesForItemsFor on playlists without artwork_state executes 1 single SQL query (no fallback tx).
	tracer.reset()
	tracer.enabled.Store(true)
	imgs, err := store.ImagesForItemsFor(fixture.ctx, Subject{UserID: principal.User.ID}, []string{pl.ID})
	tracer.enabled.Store(false)
	if err != nil || len(imgs[pl.ID]) != 0 {
		t.Fatalf("ImagesForItemsFor playlist failed: imgs=%+v err=%v", imgs, err)
	}
	if got := tracer.snapshot(); len(got) != 1 {
		t.Fatalf("expected 1 SQL query for playlist ImagesForItemsFor without artwork_state, got %d: %v", len(got), got)
	}

	// 3. Leaf SetFavoriteFor & SetPlayedFor skip folder_descendants/collection_userdata_descendants and i.media detoasting.
	actorSubject := Subject{UserID: principal.User.ID, Actor: &principal}
	tracer.reset()
	tracer.enabled.Store(true)
	favData, err := store.SetFavoriteFor(fixture.ctx, actorSubject, fixture.item.ID, true)
	tracer.enabled.Store(false)
	if err != nil || !favData.IsFavorite {
		t.Fatalf("SetFavoriteFor leaf failed: data=%+v err=%v", favData, err)
	}
	for _, q := range tracer.snapshot() {
		if strings.Contains(q, "folder_descendants") || strings.Contains(q, "collection_userdata_descendants") || strings.Contains(q, "i.media") {
			t.Fatalf("leaf SetFavoriteFor unexpectedly ran folder derivation or read i.media: %s", q)
		}
	}

	tracer.reset()
	tracer.enabled.Store(true)
	playedData, err := store.SetPlayedFor(fixture.ctx, actorSubject, fixture.item.ID, true, nil)
	tracer.enabled.Store(false)
	if err != nil || !playedData.Played || playedData.PlayCount < 1 {
		t.Fatalf("SetPlayedFor leaf failed: data=%+v err=%v", playedData, err)
	}
	for _, q := range tracer.snapshot() {
		if strings.Contains(q, "folder_descendants") || strings.Contains(q, "collection_userdata_descendants") || strings.Contains(q, "i.media") {
			t.Fatalf("leaf SetPlayedFor unexpectedly ran folder derivation or read i.media: %s", q)
		}
	}

	// Revoking session immediately blocks subsequent leaf writes with ErrForbidden.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE sessions SET revoked_at = now() WHERE id = $1`, principal.SessionID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if _, err := store.SetFavoriteFor(fixture.ctx, actorSubject, fixture.item.ID, false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden after session revocation, got %v", err)
	}
}
