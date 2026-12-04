package library

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/media"
)

func TestP6PlaybackRefreshFastPathAndFieldProjectionPruning(t *testing.T) {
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

	itemID := ids[0]
	sourceID := media.SourceID(itemID)

	// First PreparePlayback creates the session via full transactional path.
	first, err := store.PreparePlayback(ctx, owner, itemID, sourceID, "")
	if err != nil {
		t.Fatalf("first PreparePlayback failed: %v", err)
	}

	// Second PreparePlayback refreshes the live session in 1 single cached SQL query!
	tracer.reset()
	tracer.enabled.Store(true)
	second, err := store.PreparePlayback(ctx, owner, itemID, sourceID, "")
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("second PreparePlayback failed: %v", err)
	}
	if second.ID != first.ID || second.State != "Prepared" {
		t.Fatalf("unexpected refreshed session: first=%+v second=%+v", first, second)
	}
	if got := tracer.snapshot(); len(got) != 1 {
		t.Fatalf("repeat PreparePlayback expected 1 SQL query on refresh fast path, got %d: %v", len(got), got)
	}

	// QueryItems with EntitiesDisabled + MarkersDisabled + SubtitlesDisabled skips
	// item_entities, item_intro_state/item_credits_state, and all subtitle queries.
	tracer.reset()
	tracer.enabled.Store(true)
	page, err := store.QueryItems(ctx, Query{
		UserID:           owner.UserID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		Limit:            10,
		Projection: QueryProjection{
			Browse:            true,
			EntitiesDisabled:  true,
			MarkersDisabled:   true,
			SubtitlesDisabled: true,
		},
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("QueryItems with pruned projection failed: %v", err)
	}
	if len(page.Items) == 0 {
		t.Fatalf("expected movies from pruned QueryItems")
	}
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "item_entities") {
			t.Fatalf("EntitiesDisabled Movie query still referenced item_entities: %s", sql)
		}
		if strings.Contains(sql, "item_intro_state") || strings.Contains(sql, "item_credits_state") {
			t.Fatalf("MarkersDisabled query still referenced intro/credits state: %s", sql)
		}
		if strings.Contains(sql, "item_subtitles") || strings.Contains(sql, "item_owned_subtitles") || strings.Contains(sql, "item_bitmap_subtitles") {
			t.Fatalf("SubtitlesDisabled query still queried subtitle tables: %s", sql)
		}
	}

	// QueryItems with PeopleDisabled filters out Person rows in item_entities.
	tracer.reset()
	tracer.enabled.Store(true)
	_, err = store.QueryItems(ctx, Query{
		UserID:           owner.UserID,
		Recursive:        true,
		IncludeItemTypes: []string{"Movie"},
		Limit:            10,
		Projection: QueryProjection{
			Browse:         true,
			PeopleDisabled: true,
		},
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("QueryItems with PeopleDisabled failed: %v", err)
	}
	sawNoPeopleFilter := false
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "entity.kind IN ('Genre', 'Tag', 'Studio')") {
			sawNoPeopleFilter = true
			break
		}
	}
	if !sawNoPeopleFilter {
		t.Fatalf("PeopleDisabled query did not apply Genre/Tag/Studio-only filter: %v", tracer.snapshot())
	}
}
