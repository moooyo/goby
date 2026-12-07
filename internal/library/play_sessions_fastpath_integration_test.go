package library

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/media"
)

type queryCountTracer struct {
	enabled atomic.Bool
	queries atomic.Int64
}

func (tr *queryCountTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if tr.enabled.Load() {
		tr.queries.Add(1)
	}
	return ctx
}

func (tr *queryCountTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestCoalescedTimeUpdateFastPathUsesSingleQueryAndEnforcesInvariants(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 1)
	tracer := &queryCountTracer{}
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
	prepared := playSessionPrepare(t, ctx, store, owner, itemID, "")
	audio0 := 0
	audio1 := 1
	// Start at 30s (past the 2% resume threshold of 12s for 600s movie).
	started, _ := playSessionReport(t, ctx, store, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Started",
		PositionTicks: playSessionPosition(30 * media.TicksPerSecond),
		PlayerState:   &PlayerStateUpdate{AudioStreamIndex: &audio0},
	})
	if started.State != "Playing" || started.PositionTicks != 30*media.TicksPerSecond {
		t.Fatalf("unexpected started session: %+v", started)
	}

	// 1. Coalesced TimeUpdate (+5s, same resume bucket, same audio track) must use 1 single SQL query.
	tracer.queries.Store(0)
	tracer.enabled.Store(true)
	session, data, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(35 * media.TicksPerSecond),
		PlayerState:   &PlayerStateUpdate{AudioStreamIndex: &audio0},
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("coalesced fast-path progress failed: %v", err)
	}
	if got := tracer.queries.Load(); got != 1 {
		t.Fatalf("expected 1 SQL query for coalesced TimeUpdate fast path, got %d", got)
	}
	if !session.CoalescedUserData {
		t.Fatalf("expected CoalescedUserData=true on fast path")
	}
	if session.PositionTicks != 35*media.TicksPerSecond || session.PlaybackRevision != started.PlaybackRevision+1 {
		t.Fatalf("unexpected fast-path session state: %+v", session)
	}
	if data.PlaybackPositionTicks != 30*media.TicksPerSecond {
		t.Fatalf("expected coalesced user_item_data to remain at 30s, got %d", data.PlaybackPositionTicks)
	}

	// 2. Track change must fall back and persist user_item_data.
	session, data, err = store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(38 * media.TicksPerSecond),
		PlayerState:   &PlayerStateUpdate{AudioStreamIndex: &audio1},
	})
	if err != nil {
		t.Fatalf("track change progress failed: %v", err)
	}
	if session.CoalescedUserData || data.PlaybackPositionTicks != 38*media.TicksPerSecond {
		t.Fatalf("expected track change to flush user_item_data, got coalesced=%v pos=%d", session.CoalescedUserData, data.PlaybackPositionTicks)
	}

	// 3. >=15s delta must fall back and persist user_item_data.
	session, data, err = store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(55 * media.TicksPerSecond),
		PlayerState:   &PlayerStateUpdate{AudioStreamIndex: &audio1},
	})
	if err != nil {
		t.Fatalf("15s delta progress failed: %v", err)
	}
	if session.CoalescedUserData || data.PlaybackPositionTicks != 55*media.TicksPerSecond {
		t.Fatalf("expected >=15s delta to flush user_item_data, got coalesced=%v pos=%d", session.CoalescedUserData, data.PlaybackPositionTicks)
	}

	// 4. Raw-SQL policy revocation must be rejected immediately without mutating play_sessions.
	if _, err := fixturePool.Exec(ctx, `UPDATE users SET policy = jsonb_set(policy, '{EnableMediaPlayback}', 'false'::jsonb) WHERE id = $1`, owner.UserID); err != nil {
		t.Fatalf("disable playback policy: %v", err)
	}
	if _, _, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(58 * media.TicksPerSecond),
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden after EnableMediaPlayback=false, got %v", err)
	}
	var persistedPos int64
	if err := fixturePool.QueryRow(ctx, `SELECT position_ticks FROM play_sessions WHERE id = $1`, prepared.ID).Scan(&persistedPos); err != nil {
		t.Fatalf("read persisted play_sessions position: %v", err)
	}
	if persistedPos != 55*media.TicksPerSecond {
		t.Fatalf("unauthorized TimeUpdate mutated play_sessions position to %d", persistedPos)
	}

	// Restore policy and verify raw-SQL session revocation is rejected immediately.
	if _, err := fixturePool.Exec(ctx, `UPDATE users SET policy = jsonb_set(policy, '{EnableMediaPlayback}', 'true'::jsonb) WHERE id = $1`, owner.UserID); err != nil {
		t.Fatalf("restore playback policy: %v", err)
	}
	if _, err := fixturePool.Exec(ctx, `UPDATE sessions SET revoked_at = now() WHERE id = $1`, owner.SessionID); err != nil {
		t.Fatalf("revoke session: %v", err)
	}
	if _, _, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Progress",
		EventName:     "TimeUpdate",
		PositionTicks: playSessionPosition(59 * media.TicksPerSecond),
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden after session revocation, got %v", err)
	}
}

func TestPlaybackStartedAndStoppedFastPathWithCacheDescribePool(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 1)
	cfg := fixturePool.Config()
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
	cfg.ConnConfig.StatementCacheCapacity = 32
	prodPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create CacheDescribe pool: %v", err)
	}
	libraryIntegrationPoolCleanup(t, prodPool)
	store.pool = prodPool
	t.Cleanup(func() { store.pool = fixturePool })

	itemID := ids[0]
	// Seed user_item_data so tryStartedFastPath and tryStoppedFastPath hit their
	// single-statement SendBatch paths directly.
	if _, err := prodPool.Exec(ctx, `INSERT INTO user_item_data (user_id, item_id, playback_position_ticks, play_count, is_favorite, played, updated_at)
		VALUES ($1, $2, 0, 0, false, false, now())`, owner.UserID, itemID); err != nil {
		t.Fatalf("seed user_item_data: %v", err)
	}
	prepared := playSessionPrepare(t, ctx, store, owner, itemID, "")
	started, data, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Started",
		PositionTicks: playSessionPosition(20 * media.TicksPerSecond),
	})
	if err != nil {
		t.Fatalf("Started fast path failed under CacheDescribe: %v", err)
	}
	if started.State != "Playing" || data.PlayCount != 1 {
		t.Fatalf("unexpected Started fast path state: session=%+v data=%+v", started, data)
	}
	stopped, data, err := store.ReportPlayback(ctx, owner, PlaybackReport{
		PlaySessionID: prepared.ID,
		ItemID:        itemID,
		MediaSourceID: media.SourceID(itemID),
		Event:         "Stopped",
		PositionTicks: playSessionPosition(40 * media.TicksPerSecond),
	})
	if err != nil {
		t.Fatalf("Stopped fast path failed under CacheDescribe: %v", err)
	}
	if stopped.State != "Stopped" || data.PlaybackPositionTicks != 40*media.TicksPerSecond {
		t.Fatalf("unexpected Stopped fast path state: session=%+v data=%+v", stopped, data)
	}
}
