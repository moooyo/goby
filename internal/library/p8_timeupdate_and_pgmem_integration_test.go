package library

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/media"
)

func TestP8TimeUpdateUnifiedFlushFastPathAndHOTExpiryStability(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 1)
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

	prepared := playSessionPrepare(t, ctx, store, owner, ids[0], "")
	started, _, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Started",
		PositionTicks: playSessionPosition(30 * media.TicksPerSecond),
	})
	if err != nil {
		t.Fatalf("start playback: %v", err)
	}

	// 1. Coalesced TimeUpdate (<15s delta): 1 SQL statement, CoalescedUserData=true,
	//    expires_at stays unchanged (enabling in-page HOT updates on play_sessions).
	tracer.reset()
	tracer.enabled.Store(true)
	coal, coalData, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: started.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(35 * media.TicksPerSecond),
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("coalesced TimeUpdate: %v", err)
	}
	if !coal.CoalescedUserData || coalData.PlaybackPositionTicks != 30*media.TicksPerSecond {
		t.Fatalf("unexpected coalesced state: coalesced=%v pos=%d", coal.CoalescedUserData, coalData.PlaybackPositionTicks)
	}
	if !coal.ExpiresAt.Equal(started.ExpiresAt) {
		t.Fatalf("expected expires_at to stay stable above 25m floor for HOT updates: before=%v after=%v", started.ExpiresAt, coal.ExpiresAt)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement on coalesced TimeUpdate, got %d", got)
	}

	// 2. Steady-state flush TimeUpdate (>=15s delta, no track selection update):
	//    still executes in 1 atomic SQL statement, flushes user_item_data, and sets CoalescedUserData=false.
	tracer.reset()
	tracer.enabled.Store(true)
	flushed, flushData, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: started.ID,
		ItemID:        ids[0],
		MediaSourceID: media.SourceID(ids[0]),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(55 * media.TicksPerSecond),
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("flush TimeUpdate: %v", err)
	}
	if flushed.CoalescedUserData {
		t.Fatalf("expected CoalescedUserData=false on >=15s flush")
	}
	if flushData.PlaybackPositionTicks != 55*media.TicksPerSecond {
		t.Fatalf("expected flushed user_item_data position 55s, got %d", flushData.PlaybackPositionTicks)
	}
	if got := len(tracer.snapshot()); got != 1 {
		t.Fatalf("expected 1 SQL statement on steady-state flush TimeUpdate, got %d: %v", got, tracer.snapshot())
	}
	var storedPos int64
	if err := fixturePool.QueryRow(ctx, `SELECT playback_position_ticks FROM user_item_data WHERE user_id=$1 AND item_id=$2`, owner.UserID, ids[0]).Scan(&storedPos); err != nil {
		t.Fatalf("verify stored user_item_data: %v", err)
	}
	if storedPos != 55*media.TicksPerSecond {
		t.Fatalf("stored user_item_data position = %d, want %d", storedPos, 55*media.TicksPerSecond)
	}
}

func TestP8NonAdminUsersShareIdenticalCatalogSQLWhenNoCollectionsExist(t *testing.T) {
	ctx, fixturePool, store, owner, _ := playSessionFixture(t, 2)
	secondUserID := "p8-non-admin-user-2"
	if _, err := fixturePool.Exec(ctx, `INSERT INTO users (id, name, normalized_name, password_hash, is_administrator) VALUES ($1, $2, lower($2), '', false)`, secondUserID, "second-viewer"); err != nil {
		t.Fatalf("insert second non-admin user: %v", err)
	}
	if _, err := fixturePool.Exec(ctx, `UPDATE users SET is_administrator = false WHERE id = $1`, owner.UserID); err != nil {
		t.Fatalf("demote first user to non-admin: %v", err)
	}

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

	runFor := func(uid string) []string {
		tracer.reset()
		tracer.enabled.Store(true)
		_, err := store.QueryItems(ctx, Query{
			UserID:           uid,
			Recursive:        true,
			IncludeItemTypes: []string{"Movie"},
			Limit:            10,
		})
		tracer.enabled.Store(false)
		if err != nil {
			t.Fatalf("QueryItems for %s failed: %v", uid, err)
		}
		return tracer.snapshot()
	}

	sqlA := runFor(owner.UserID)
	sqlB := runFor(secondUserID)
	if len(sqlA) == 0 || len(sqlA) != len(sqlB) {
		t.Fatalf("expected identical query counts across non-admin users, got %d vs %d", len(sqlA), len(sqlB))
	}
	for i := range sqlA {
		if sqlA[i] != sqlB[i] {
			t.Fatalf("query %d diverged across non-admin users (would leak per-user prepared plans):\nA: %s\nB: %s", i, sqlA[i], sqlB[i])
		}
		if strings.Contains(sqlA[i], owner.UserID) || strings.Contains(sqlA[i], "media_collections") && !strings.Contains(sqlA[i], "FROM users WHERE id = $1") {
			t.Fatalf("query %d unexpectedly retained user literal or media_collections subquery: %s", i, sqlA[i])
		}
	}
}
