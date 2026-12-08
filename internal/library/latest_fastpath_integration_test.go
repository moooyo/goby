//go:build linux

package library

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestQueryLatestSingleQueryFastPathAndLinearizableInvalidation(t *testing.T) {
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

	unplayed := false
	q := Query{
		UserID:           principal.User.ID,
		ParentID:         fixture.library.ID,
		Limit:            16,
		IsPlayed:         &unplayed,
		IncludeItemTypes: []string{"Movie", "Episode", "Audio", "Video"},
		Projection: QueryProjection{
			Browse:            true,
			EntitiesDisabled:  true,
			MarkersDisabled:   true,
			SubtitlesDisabled: true,
		},
	}

	// First two calls establish the linearizable catalog_epoch watermark and warm latestShapeCache.
	for attempt := range 2 {
		res, err := store.QueryLatest(fixture.ctx, q, true)
		if err != nil || len(res) != 1 || res[0].Item.ID != fixture.item.ID {
			t.Fatalf("warmup %d QueryLatest failed: res=%+v err=%v", attempt, res, err)
		}
	}

	// Third call must execute 1 single warm SQL query (no BEGIN/COMMIT, no EXISTS leaf probes, no attachUserData).
	tracer.reset()
	tracer.enabled.Store(true)
	warmRes, err := store.QueryLatest(fixture.ctx, q, true)
	tracer.enabled.Store(false)
	if err != nil || len(warmRes) != 1 || warmRes[0].Item.ID != fixture.item.ID || warmRes[0].Item.UserData == nil || warmRes[0].Item.UserData.Played {
		t.Fatalf("warm QueryLatest failed: res=%+v err=%v", warmRes, err)
	}
	queries := tracer.snapshot()
	if len(queries) != 1 {
		t.Fatalf("expected 1 SQL statement on warm QueryLatest, got %d: %v", len(queries), queries)
	}
	if strings.Contains(queries[0], "item_theme_resources") || strings.Contains(queries[0], "item_extra_resources") || strings.Contains(queries[0], "FROM items") {
		t.Fatalf("warm QueryLatest unexpectedly scanned items or auxiliary tables: %s", queries[0])
	}

	// Inserting or updating an item_metadata_state override (without bumping catalog_epoch)
	// must be detected immediately by meta_clean and reflect the overridden metadata.
	if _, err := fixture.pool.Exec(fixture.ctx, `INSERT INTO item_metadata_state (item_id, automatic, source_key, overrides, locked_values, effective, revision)
		VALUES ($1, '{}'::jsonb, '{}'::jsonb, '{"Overview":"Overridden Overview"}'::jsonb, '{}'::jsonb, '{"Overview":"Overridden Overview"}'::jsonb, 1)
		ON CONFLICT (item_id) DO UPDATE SET overrides = EXCLUDED.overrides, effective = EXCLUDED.effective, revision = item_metadata_state.revision + 1`, fixture.item.ID); err != nil {
		t.Fatalf("upsert item_metadata_state: %v", err)
	}
	overridden, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(overridden) != 1 || overridden[0].Item.Metadata == nil || overridden[0].Item.Metadata.Overview != "Overridden Overview" {
		t.Fatalf("expected item_metadata_state override immediately, got res=%+v err=%v", overridden, err)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `DELETE FROM item_metadata_state WHERE item_id = $1`, fixture.item.ID); err != nil {
		t.Fatalf("delete item_metadata_state: %v", err)
	}
	afterDelete, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(afterDelete) != 1 || (afterDelete[0].Item.Metadata != nil && afterDelete[0].Item.Metadata.Overview == "Overridden Overview") {
		t.Fatalf("expected item_metadata_state delete immediately reflected, got res=%+v err=%v", afterDelete, err)
	}

	// Marking the movie played must immediately hide it when IsPlayed=false.
	if _, err := store.SetPlayed(fixture.ctx, principal.User.ID, fixture.item.ID, true, nil); err != nil {
		t.Fatalf("SetPlayed failed: %v", err)
	}
	afterPlayed, err := store.QueryLatest(fixture.ctx, q, true)
	if err != nil || len(afterPlayed) != 0 {
		t.Fatalf("expected 0 unplayed latest items after MarkPlayed, got %+v err=%v", afterPlayed, err)
	}

	// Querying with IsPlayed=nil must still return the played movie with Played=true.
	qAll := q
	qAll.IsPlayed = nil
	allRes, err := store.QueryLatest(fixture.ctx, qAll, true)
	if err != nil || len(allRes) != 1 || allRes[0].Item.UserData == nil || !allRes[0].Item.UserData.Played {
		t.Fatalf("expected played movie in IsPlayed=nil latest, got %+v err=%v", allRes, err)
	}

	// Updating item type to 'Video' bumps catalog_epoch, immediately invalidating latestShapeCache
	// and falling back cleanly so the Video item is still returned.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE items SET type = 'Video' WHERE id = $1`, fixture.item.ID); err != nil {
		t.Fatalf("update item type: %v", err)
	}
	videoRes, err := store.QueryLatest(fixture.ctx, qAll, true)
	if err != nil || len(videoRes) != 1 || videoRes[0].Item.Type != "Video" {
		t.Fatalf("expected fallback to return updated Video item after catalog_epoch bump, got %+v err=%v", videoRes, err)
	}

	// Folder restriction must immediately return ErrNotFound.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{"EnableAllFolders":false,"EnabledFolders":[]}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("restrict user folders: %v", err)
	}
	if _, err := store.QueryLatest(fixture.ctx, qAll, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unauthorized library, got %v", err)
	}
}

func TestItemCapabilitiesWarmCacheAndLinearizableInvalidation(t *testing.T) {
	fixture := mediaSourceTestCatalog(t, nil)
	principal, _ := playbackMediaTestPrincipal(t, fixture, false)

	// Enable content downloading for this user (non-delete) so CanDownload=true on warm hits.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{"EnableAllFolders":true,"EnableContentDownloading":true,"EnableRemoteAccess":true}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("update user policy: %v", err)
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

	ids := []string{fixture.item.ID, "missing-item-id"}
	// Two warmup calls establish watermarks and promote actor + item entries.
	for attempt := range 2 {
		caps, err := store.ItemCapabilitiesFor(fixture.ctx, principal, ids)
		if err != nil || !caps[fixture.item.ID].CanDownload || caps[fixture.item.ID].CanDelete || caps["missing-item-id"].CanDownload {
			t.Fatalf("warmup %d ItemCapabilitiesFor failed: caps=%+v err=%v", attempt, caps, err)
		}
	}

	// Third call must hit itemCapabilitiesWarmSQL (1 query, no FROM items / FROM users / FROM sessions).
	tracer.reset()
	tracer.enabled.Store(true)
	warmCaps, err := store.ItemCapabilitiesFor(fixture.ctx, principal, ids)
	tracer.enabled.Store(false)
	if err != nil || !warmCaps[fixture.item.ID].CanDownload || warmCaps[fixture.item.ID].CanDelete {
		t.Fatalf("warm ItemCapabilitiesFor failed: caps=%+v err=%v", warmCaps, err)
	}
	queries := tracer.snapshot()
	if len(queries) != 1 {
		t.Fatalf("expected 1 SQL statement on warm ItemCapabilitiesFor, got %d: %v", len(queries), queries)
	}
	if strings.Contains(queries[0], "FROM items") || strings.Contains(queries[0], "FROM users") || strings.Contains(queries[0], "FROM sessions") {
		t.Fatalf("warm ItemCapabilitiesFor unexpectedly scanned items/users/sessions: %s", queries[0])
	}

	// Revoking download policy bumps auth_epoch and immediately reflects CanDownload=false.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{"EnableAllFolders":true,"EnableContentDownloading":false,"EnableRemoteAccess":true}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("disable downloading: %v", err)
	}
	afterRevoke, err := store.ItemCapabilitiesFor(fixture.ctx, principal, ids)
	if err != nil || afterRevoke[fixture.item.ID].CanDownload {
		t.Fatalf("expected CanDownload=false immediately after policy change, got caps=%+v err=%v", afterRevoke, err)
	}

	// Revoking session bumps auth_epoch and immediately returns ErrForbidden.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE sessions SET revoked_at = now() WHERE id = $1`, principal.SessionID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if _, err := store.ItemCapabilitiesFor(fixture.ctx, principal, ids); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden immediately after session revocation, got %v", err)
	}
}
