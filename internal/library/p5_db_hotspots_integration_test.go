package library

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
)

func TestP5DetailCapabilitiesAndCatalogSubtitlesFastPaths(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 2)
	tracer := &sqlRecordTracer{}
	cfg := fixturePool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	libraryIntegrationPoolCleanup(t, tracedPool)
	store.pool = tracedPool
	t.Cleanup(func() { store.pool = fixturePool })

	subject := Subject{UserID: owner.UserID}

	// 1. GetItemFor uses 1 single SQL query for ordinary Movie/Episode items on unrestricted users.
	tracer.reset()
	tracer.enabled.Store(true)
	item, err := store.GetItemFor(ctx, subject, ids[0])
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("GetItemFor failed: %v", err)
	}
	if item.ID != ids[0] || item.UserData == nil || !item.CanPlay {
		t.Fatalf("unexpected GetItemFor result: %+v", item)
	}
	if got := tracer.snapshot(); len(got) != 1 {
		t.Fatalf("GetItemFor expected 1 SQL query on fast path, got %d: %v", len(got), got)
	}

	// 2. ItemCapabilitiesFor uses 1 single SQL query and no recursive ancestor CTE for non-delete viewers.
	actor := identity.Principal{
		Kind:      "emby",
		SessionID: owner.SessionID,
		PeerIP:    "127.0.0.1",
		User:      identity.User{ID: owner.UserID},
	}
	tracer.reset()
	tracer.enabled.Store(true)
	caps, err := store.ItemCapabilitiesFor(ctx, actor, ids)
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("ItemCapabilitiesFor failed: %v", err)
	}
	if len(caps) != len(ids) {
		t.Fatalf("expected %d capabilities, got %d", len(ids), len(caps))
	}
	if got := tracer.snapshot(); len(got) != 1 {
		t.Fatalf("ItemCapabilitiesFor expected 1 SQL query on fast path, got %d: %v", len(got), got)
	} else if strings.Contains(got[0], "WITH RECURSIVE") {
		t.Fatalf("ItemCapabilitiesFor fast path must not run WITH RECURSIVE ancestors: %s", got[0])
	}

	// 3. QueryItems skips 3 separate subtitle table queries when items have no subtitles.
	tracer.reset()
	tracer.enabled.Store(true)
	page, err := store.QueryItems(ctx, Query{
		UserID:           owner.UserID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		Limit:            10,
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("QueryItems failed: %v", err)
	}
	if len(page.Items) == 0 {
		t.Fatalf("expected movies from QueryItems")
	}
	subtitleExistsChecks := 0
	subtitleDetailReads := 0
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "EXISTS(SELECT 1 FROM item_subtitles s") {
			subtitleExistsChecks++
			continue
		}
		if strings.Contains(sql, "FROM item_subtitles s") ||
			strings.Contains(sql, "FROM item_owned_subtitles s") ||
			strings.Contains(sql, "FROM item_bitmap_subtitles s") {
			subtitleDetailReads++
		}
	}
	if subtitleExistsChecks != 1 || subtitleDetailReads != 0 {
		t.Fatalf("QueryItems subtitle reads = (exists=%d, detail=%d), want (1, 0)", subtitleExistsChecks, subtitleDetailReads)
	}
}
