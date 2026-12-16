package playstate

import (
	"context"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestProgressDeltaTransitionOnlyOnStartNotSteadyHeartbeats(t *testing.T) {
	ctx := context.Background()
	svc := NewService(nil, Config{NodeID: "node-a", FlushInterval: time.Hour})

	var transitions []bool
	svc.OnProgressDelta(func(d ProgressDelta) {
		transitions = append(transitions, d.Transition)
	})

	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 11, UserID: 7, ItemID: 42, Now: t0,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	for i := int64(1); i <= 5; i++ {
		res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID:    adm.PlaybackID,
			AuthSessionID: 11,
			UserID:        7,
			ItemID:        42,
			PositionMS:    i * 15_000,
			EventSeq:      i,
			Presented:     true,
			Now:           t0.Add(time.Duration(i*15) * time.Second),
		})
		if !res.Accepted {
			t.Fatalf("heartbeat %d rejected: %+v", i, res)
		}
	}
	if len(transitions) != 5 {
		t.Fatalf("got %d progress deltas, want 5", len(transitions))
	}
	if !transitions[0] {
		t.Fatalf("expected first heartbeat Transition=true, got false")
	}
	for i := 1; i < len(transitions); i++ {
		if transitions[i] {
			t.Fatalf("expected steady-state heartbeat #%d Transition=false, got true", i+1)
		}
	}
}

func TestPG17HeartbeatProgressUsesPureHOTUpdatesAndQuantizesLastPlayedAt(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := NewPGStore(pool)

	const pid int64 = 9001
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	// 1. First heartbeat inserts row with exact t0.
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: 7, ItemID: 42, PlaybackID: pid, PositionMS: 15_000, LastPlayedUnix: t0.UnixMilli(),
	}}); err != nil {
		t.Fatalf("initial UpsertProgressBatch: %v", err)
	}

	// Capture pg_stat_user_tables baseline after forcing stats flush.
	if _, err := pool.Exec(ctx, `SELECT pg_stat_clear_snapshot()`); err != nil {
		t.Fatalf("pg_stat_clear_snapshot: %v", err)
	}
	var updBefore, hotBefore int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(n_tup_upd, 0), COALESCE(n_tup_hot_upd, 0)
		FROM pg_stat_user_tables
		WHERE relname = 'user_item_state'`).Scan(&updBefore, &hotBefore); err != nil {
		t.Fatalf("read initial pg_stat_user_tables: %v", err)
	}

	// 2. Send 19 steady-state 15s heartbeats (< 5 minutes total elapsed).
	//    Every heartbeat MUST update position_ms & position_updated_at while
	//    keeping indexed last_played_at unchanged -> 100% PG HOT updates!
	const steadyBeats = 19
	for i := 1; i <= steadyBeats; i++ {
		ts := t0.Add(time.Duration(i*15) * time.Second)
		pos := int64((i + 1) * 15_000)
		if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
			UserID: 7, ItemID: 42, PlaybackID: pid, PositionMS: pos, LastPlayedUnix: ts.UnixMilli(),
		}}); err != nil {
			t.Fatalf("steady heartbeat #%d: %v", i, err)
		}
	}

	got, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok {
		t.Fatalf("store.Get after steady heartbeats: ok=%v err=%v", ok, err)
	}
	wantPos := int64((steadyBeats + 1) * 15_000)
	if got.PositionMS != wantPos {
		t.Fatalf("PositionMS = %d, want %d", got.PositionMS, wantPos)
	}
	if got.LastPlayedUnix != t0.UnixMilli() {
		t.Fatalf("LastPlayedUnix = %d, want quantized %d (unchanged within 5m)", got.LastPlayedUnix, t0.UnixMilli())
	}
	var posUpdatedAt time.Time
	var inProgress bool
	if err := pool.QueryRow(ctx, `SELECT position_updated_at, in_progress FROM user_item_state WHERE user_id = 7 AND item_id = 42`).Scan(&posUpdatedAt, &inProgress); err != nil {
		t.Fatalf("query position_updated_at: %v", err)
	}
	wantPosUpdated := t0.Add(time.Duration(steadyBeats*15) * time.Second)
	if !posUpdatedAt.UTC().Equal(wantPosUpdated) || !inProgress {
		t.Fatalf("position_updated_at=%v (want %v) in_progress=%v (want true)", posUpdatedAt.UTC(), wantPosUpdated, inProgress)
	}

	// Verify PG17 HOT update ratio (poll briefly for stats collector flush if needed).
	var updDelta, hotDelta int64
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _ = pool.Exec(ctx, `SELECT pg_stat_clear_snapshot()`)
		var updAfter, hotAfter int64
		if err := pool.QueryRow(ctx, `
			SELECT COALESCE(n_tup_upd, 0), COALESCE(n_tup_hot_upd, 0)
			FROM pg_stat_user_tables
			WHERE relname = 'user_item_state'`).Scan(&updAfter, &hotAfter); err != nil {
			t.Fatalf("read final pg_stat_user_tables: %v", err)
		}
		updDelta = updAfter - updBefore
		hotDelta = hotAfter - hotBefore
		if updDelta >= steadyBeats || time.Now().After(deadline) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if updDelta < steadyBeats {
		t.Fatalf("expected at least %d updates recorded in pg_stat_user_tables, got %d", steadyBeats, updDelta)
	}
	if hotDelta < steadyBeats {
		t.Fatalf("expected 100%% HOT updates on steady heartbeats: hotDelta=%d updDelta=%d", hotDelta, updDelta)
	}

	// 3. Heartbeat at +5m00s MUST advance indexed last_played_at cleanly.
	t5m := t0.Add(5 * time.Minute)
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: 7, ItemID: 42, PlaybackID: pid, PositionMS: wantPos + 15_000, LastPlayedUnix: t5m.UnixMilli(),
	}}); err != nil {
		t.Fatalf("5-minute bucket heartbeat: %v", err)
	}
	got5m, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok {
		t.Fatalf("store.Get after 5m: ok=%v err=%v", ok, err)
	}
	if got5m.LastPlayedUnix != t5m.UnixMilli() {
		t.Fatalf("LastPlayedUnix after 5m = %d, want %d", got5m.LastPlayedUnix, t5m.UnixMilli())
	}
}
