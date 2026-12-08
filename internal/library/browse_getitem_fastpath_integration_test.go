//go:build linux

package library

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
)

func TestGetItemDetailAndHomeBrowseFastPaths(t *testing.T) {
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

	subject := Subject{UserID: principal.User.ID}

	// 1. GetItemDetailFor returns Item + ItemCapabilities in one SQL statement.
	tracer.reset()
	tracer.enabled.Store(true)
	item, caps, err := store.GetItemDetailFor(fixture.ctx, principal, subject, fixture.item.ID, QueryProjection{})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("GetItemDetailFor failed: %v", err)
	}
	if item.ID != fixture.item.ID || caps == nil {
		t.Fatalf("expected item + inline capabilities, got id=%q caps=%+v", item.ID, caps)
	}
	expectedCaps, err := store.ItemCapabilitiesFor(fixture.ctx, principal, []string{fixture.item.ID})
	if err != nil {
		t.Fatalf("ItemCapabilitiesFor comparison failed: %v", err)
	}
	if *caps != expectedCaps[fixture.item.ID] {
		t.Fatalf("inline capabilities mismatch: got %+v want %+v", *caps, expectedCaps[fixture.item.ID])
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for GetItemDetailFor, got %d: %v", got, tracer.snapshot())
	}

	// Content-deletion-enabled policy must fall back (caps == nil) so full binding checks apply.
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{"EnableContentDeletion":true}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("enable deletion policy: %v", err)
	}
	_, delCaps, err := store.GetItemDetailFor(fixture.ctx, principal, subject, fixture.item.ID, QueryProjection{})
	if err != nil {
		t.Fatalf("GetItemDetailFor with deletion policy failed: %v", err)
	}
	if delCaps != nil {
		t.Fatalf("expected nil inline capabilities when deletion enabled, got %+v", delCaps)
	}
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET policy = '{}'::jsonb WHERE id = $1`, principal.User.ID); err != nil {
		t.Fatalf("restore user policy: %v", err)
	}

	// 2. ListUserLibrariesFor uses single-query fast path (1 SQL statement).
	tracer.reset()
	tracer.enabled.Store(true)
	libs, err := store.ListUserLibrariesFor(fixture.ctx, subject)
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("ListUserLibrariesFor failed: %v", err)
	}
	if len(libs) != 1 || libs[0].ID != fixture.library.ID {
		t.Fatalf("unexpected libraries: %+v", libs)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for ListUserLibrariesFor, got %d: %v", got, tracer.snapshot())
	}

	// 3. ImagesForCollectionFoldersFor caches collection folder images linearizably.
	if _, err := store.ImagesForCollectionFoldersFor(fixture.ctx, subject, []string{fixture.library.ID}); err != nil {
		t.Fatalf("warm ImagesForCollectionFoldersFor: %v", err)
	}
	tracer.reset()
	tracer.enabled.Store(true)
	if _, err := store.ImagesForCollectionFoldersFor(fixture.ctx, subject, []string{fixture.library.ID}); err != nil {
		t.Fatalf("cached ImagesForCollectionFoldersFor: %v", err)
	}
	tracer.enabled.Store(false)
	imgQueries := tracer.snapshot()
	if len(imgQueries) != 1 || !strings.Contains(imgQueries[0], "runtime_invalidation_epochs_auth_epoch_seq") {
		t.Fatalf("expected 1 epoch query on cached ImagesForCollectionFoldersFor, got %d: %v", len(imgQueries), imgQueries)
	}

	// 4. QueryResume and global NextUp return empty in 1 SQL query when user has no history.
	tracer.reset()
	tracer.enabled.Store(true)
	res, err := store.QueryResume(fixture.ctx, Query{UserID: principal.User.ID, Limit: 12})
	tracer.enabled.Store(false)
	if err != nil || len(res.Items) != 0 || res.TotalRecordCount != 0 {
		t.Fatalf("empty QueryResume failed: res=%+v err=%v", res, err)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for empty QueryResume, got %d: %v", got, tracer.snapshot())
	}

	tracer.reset()
	tracer.enabled.Store(true)
	nextRes, err := store.NextUp(fixture.ctx, NextUpQuery{UserID: principal.User.ID, Limit: 12})
	tracer.enabled.Store(false)
	if err != nil || len(nextRes.Items) != 0 || nextRes.TotalRecordCount != 0 {
		t.Fatalf("empty NextUp failed: res=%+v err=%v", nextRes, err)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement for empty NextUp, got %d: %v", got, tracer.snapshot())
	}

	// 5. QueryLatest with parent scope folds parent authorization + leaf-type probe.
	latest, err := store.QueryLatest(fixture.ctx, Query{UserID: principal.User.ID, ParentID: fixture.library.ID, Limit: 16}, true)
	if err != nil || len(latest) != 1 || latest[0].Item.ID != fixture.item.ID {
		t.Fatalf("QueryLatest failed: latest=%+v err=%v", latest, err)
	}

	// Mismatched actor user ID must not inline capabilities.
	otherActor := principal
	otherActor.User = identity.User{ID: "different-user-id"}
	_, otherCaps, err := store.GetItemDetailFor(fixture.ctx, otherActor, subject, fixture.item.ID, QueryProjection{})
	if err != nil {
		t.Fatalf("GetItemDetailFor mismatched actor failed: %v", err)
	}
	if otherCaps != nil {
		t.Fatalf("expected nil inline capabilities for mismatched actor, got %+v", otherCaps)
	}
}
