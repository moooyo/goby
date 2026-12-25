package playstate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestPG17WatchedWritesRollBackWhenContainerRollupFails(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := t.Context()
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 41, 1, "series", "Series")
	pgtest.SeedItem(t, pool, 42, 1, "episode", "Episode")
	if _, err := pool.Exec(ctx, `INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
		VALUES (42, 'aired', 41, 41, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	store := NewPGStore(pool)
	store.StartAsyncRollups(ctx)
	defer store.StopAsyncRollups(ctx)

	// Force the rollup write to fail without blocking the episode state write.
	if _, err := pool.Exec(ctx, `ALTER TABLE user_container_state ADD CONSTRAINT test_reject_watched CHECK (watched_count = 0)`); err != nil {
		t.Fatal(err)
	}
	req := StopPlaybackRequest{UserID: 7, ItemID: 42, PlaybackID: 99, Reason: StopReasonNormal, Now: time.Now().UTC()}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"manual toggle", func() error {
			_, err := store.SetWatchedState(ctx, req.UserID, req.ItemID, true, req.Now)
			return err
		}},
		{"completed stop", func() error {
			_, _, err := store.CommitPlaybackStop(ctx, req, true, true)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pgErr *pgconn.PgError
			if err := tc.run(); !errors.As(err, &pgErr) || pgErr.ConstraintName != "test_reject_watched" {
				t.Fatalf("expected the rollup constraint failure, got %v", err)
			}
			if st, found, err := store.Get(ctx, req.UserID, req.ItemID); err != nil || found {
				t.Fatalf("failed rollup left an episode state: %+v, found=%v err=%v", st, found, err)
			}
		})
	}

	if _, err := pool.Exec(ctx, `ALTER TABLE user_container_state DROP CONSTRAINT test_reject_watched`); err != nil {
		t.Fatal(err)
	}
	st, dup, err := store.CommitPlaybackStop(ctx, req, true, true)
	if err != nil || dup || !st.Watched || st.PlayCount != 1 {
		t.Fatalf("retry after rollback = %+v, duplicate=%v err=%v", st, dup, err)
	}
	var watchedCount int
	var anchor int64
	if err := pool.QueryRow(ctx, `SELECT watched_count, last_watched_item_id FROM user_container_state
		WHERE user_id = $1 AND container_id = 41 AND scheme = 'aired'`, req.UserID).Scan(&watchedCount, &anchor); err != nil || watchedCount != 1 || anchor != req.ItemID {
		t.Fatalf("rollup after retry = count %d anchor %d, err=%v", watchedCount, anchor, err)
	}
}

func TestPGUpsertProgressBatchSQLPreservesHOTInvariants(t *testing.T) {
	// Steady-state heartbeat updates must only touch last_played_at when:
	//   - last_played_at is NULL,
	//   - in_progress transitions false -> true,
	//   - active_playback_id switches, or
	//   - the 5-minute quantization boundary elapses.
	for _, mustContain := range []string{
		"NOT user_item_state.in_progress AND EXCLUDED.position_ms > 0 AND NOT user_item_state.watched",
		"EXCLUDED.active_playback_id > 0 AND user_item_state.active_playback_id IS DISTINCT FROM EXCLUDED.active_playback_id",
		"EXCLUDED.last_played_at - user_item_state.last_played_at >= interval '5 minutes'",
	} {
		if !strings.Contains(pgUpsertProgressBatchSQL, mustContain) {
			t.Fatalf("pgUpsertProgressBatchSQL missing expected HOT guard %q", mustContain)
		}
	}
}

func TestCompareProgressByUserItemCanonicalOrder(t *testing.T) {
	deltas := []ProgressDelta{
		{UserID: 2, ItemID: 1, LastPlayedUnix: 100, EventSeq: 2},
		{UserID: 1, ItemID: 5, LastPlayedUnix: 200, EventSeq: 1},
		{UserID: 1, ItemID: 5, LastPlayedUnix: 100, EventSeq: 3},
		{UserID: 1, ItemID: 2, LastPlayedUnix: 300, EventSeq: 1},
	}
	if isOrderedProgressByUserItem(deltas) {
		t.Fatal("expected unsorted slice to report unordered")
	}
	slices.SortFunc(deltas, compareProgressByUserItem)
	if !isOrderedProgressByUserItem(deltas) {
		t.Fatal("expected sorted slice to report ordered")
	}
	if deltas[0].UserID != 1 || deltas[0].ItemID != 2 ||
		deltas[1].ItemID != 5 || deltas[1].LastPlayedUnix != 100 ||
		deltas[2].ItemID != 5 || deltas[2].LastPlayedUnix != 200 ||
		deltas[3].UserID != 2 {
		t.Fatalf("unexpected canonical order: %+v", deltas)
	}
}

func TestPGApplyWatchedCountDeltaSQLContract(t *testing.T) {
	// Verify O(1) delta SQL bounds-clamps watched_count, updates last_played_at,
	// checks warm-row / race / NextUp guards, and returns fallback_container_ids.
	for _, mustContain := range []string{
		"WHERE co.item_id = $2::bigint",
		"LEFT JOIN user_container_state ucs",
		"LEFT JOIN catalog_container_counts ccc",
		"ucs.container_id IS NOT NULL",
		"ucs.updated_at < a.uis_updated_at",
		"ucs.watched_count + $3::integer > 0",
		"ucs.last_watched_item_id IS DISTINCT FROM $2::bigint",
		"a.last_played_at > ucs.last_watched_at",
		"AS replaces_last_watched",
		"UPDATE user_container_state ucs",
		"watched_count = LEAST(cs.leaf_count, GREATEST(0, ucs.watched_count + $3::integer))",
		"GREATEST(COALESCE(ucs.last_played_at, '-infinity'::timestamptz), cs.last_played_at)",
		"AS fallback_container_ids",
	} {
		if !strings.Contains(pgApplyWatchedCountDeltaSQL, mustContain) {
			t.Fatalf("pgApplyWatchedCountDeltaSQL missing expected contract clause %q:\n%s", mustContain, pgApplyWatchedCountDeltaSQL)
		}
	}

	// Ensure the O(1) delta SQL never performs an O(series_size) sibling scan.
	for _, forbidden := range []string{
		"container_children",
		"child_co",
		"COUNT(*) FILTER",
	} {
		if strings.Contains(pgApplyWatchedCountDeltaSQL, forbidden) {
			t.Fatalf("pgApplyWatchedCountDeltaSQL must stay O(1) without sibling scan token %q", forbidden)
		}
	}

	// Ensure watched write statements return prev_watched and monotonic clock_timestamp().
	for name, stmt := range map[string]string{
		"pgSetWatchedTrueSQL":         pgSetWatchedTrueSQL,
		"pgSetWatchedFalseSQL":        pgSetWatchedFalseSQL,
		"pgRecordStoppedCompletedSQL": pgRecordStoppedCompletedSQL,
	} {
		if !strings.Contains(stmt, "prev_watched") || !strings.Contains(stmt, "clock_timestamp()") {
			t.Errorf("%s must return prev_watched and stamp clock_timestamp()", name)
		}
	}
}

func TestWatchedFlipDeltaAndBoundsClamping(t *testing.T) {
	if got := watchedFlipDelta(false, true); got != 1 {
		t.Fatalf("watchedFlipDelta(false, true) = %d, want 1", got)
	}
	if got := watchedFlipDelta(true, false); got != -1 {
		t.Fatalf("watchedFlipDelta(true, false) = %d, want -1", got)
	}
	if got := watchedFlipDelta(true, true); got != 0 {
		t.Fatalf("watchedFlipDelta(true, true) = %d, want 0", got)
	}
	if got := watchedFlipDelta(false, false); got != 0 {
		t.Fatalf("watchedFlipDelta(false, false) = %d, want 0", got)
	}

	clampCases := []struct {
		cur, leaf, delta, want int32
	}{
		{0, 10, -1, 0},  // lower bound clamp at 0
		{1, 10, -1, 0},  // exact zero
		{5, 10, -1, 4},  // normal decrement
		{5, 10, 1, 6},   // normal increment
		{10, 10, 1, 10}, // upper bound clamp at leaf_count
		{12, 10, 1, 10}, // stale over-count clamped down to leaf_count
		{0, 0, 1, 0},    // zero-leaf container clamped to 0
	}
	for _, tc := range clampCases {
		if got := clampWatchedCountDelta(tc.cur, tc.leaf, tc.delta); got != tc.want {
			t.Errorf("clampWatchedCountDelta(%d, %d, %d) = %d, want %d", tc.cur, tc.leaf, tc.delta, got, tc.want)
		}
	}
}

func TestContainerDeltaSafeNextUpFallbackConditions(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	warmSeries := containerDeltaState{
		HasRow:              true,
		ContainerKind:       "series",
		WatchedCount:        5,
		LeafCount:           12,
		LastWatchedItemID:   105,
		LastWatchedGroupNum: 1,
		LastWatchedItemNum:  5,
		LastWatchedAt:       t1,
		HasLastWatchedAt:    true,
		ContainerUpdatedAt:  t1,
	}
	warmSeason := warmSeries
	warmSeason.ContainerKind = "season"

	tests := []struct {
		name        string
		cs          containerDeltaState
		ev          itemDeltaEvent
		want        bool
		wantReplace bool
	}{
		{
			name: "series_mark_older_episode_watched_delta_safe_keeps_anchor",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 102, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 2,
				LastPlayedAt: t0, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: false,
		},
		{
			name: "series_same_timestamp_lower_episode_delta_safe_keeps_anchor",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 103, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 3,
				LastPlayedAt: t1, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: false,
		},
		{
			name: "series_finish_next_up_episode_delta_safe_and_advances_anchor",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 6,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: true,
		},
		{
			name: "series_same_timestamp_higher_episode_delta_safe_and_advances_anchor",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 6,
				LastPlayedAt: t1, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: true,
		},
		{
			name: "series_warm_row_null_last_watched_delta_safe_and_sets_anchor",
			cs: containerDeltaState{
				HasRow:             true,
				ContainerKind:      "series",
				WatchedCount:       0,
				LeafCount:          12,
				LastWatchedItemID:  0,
				ContainerUpdatedAt: t1,
			},
			ev: itemDeltaEvent{
				ItemID: 101, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 1,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: true,
		},
		{
			name: "series_same_item_as_existing_anchor_falls_back",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 105, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 5,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        false,
			wantReplace: true,
		},
		{
			name: "season_finish_next_episode_delta_safe",
			cs:   warmSeason,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 6,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: true,
		},
		{
			name: "series_unwatch_non_anchor_episode_delta_safe",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 102, Delta: -1, ItemWatchedNow: false,
				GroupNum: 1, ItemNum: 2,
				ItemUpdatedAt: t2,
			},
			want:        true,
			wantReplace: false,
		},
		{
			name: "series_unwatch_current_last_watched_anchor_falls_back",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 105, Delta: -1, ItemWatchedNow: false,
				GroupNum: 1, ItemNum: 5,
				ItemUpdatedAt: t2,
			},
			want:        false,
			wantReplace: false,
		},
		{
			name: "unwatch_last_remaining_episode_falls_back_for_prune",
			cs: containerDeltaState{
				HasRow: true, ContainerKind: "series", WatchedCount: 1, LeafCount: 12,
				LastWatchedItemID: 105, ContainerUpdatedAt: t1,
			},
			ev: itemDeltaEvent{
				ItemID: 102, Delta: -1, ItemWatchedNow: false,
				ItemUpdatedAt: t2,
			},
			want:        false,
			wantReplace: false,
		},
		{
			name: "cold_missing_container_row_falls_back",
			cs:   containerDeltaState{HasRow: false, ContainerKind: "series", LeafCount: 12},
			ev: itemDeltaEvent{
				ItemID: 101, Delta: 1, ItemWatchedNow: true,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want:        false,
			wantReplace: true,
		},
		{
			name: "concurrent_rollup_race_guard_falls_back",
			cs:   warmSeason, // ContainerUpdatedAt == t1
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				LastPlayedAt: t1, HasLastPlayedAt: true,
				ItemUpdatedAt: t1, // NOT strictly newer than ContainerUpdatedAt
			},
			want:        false,
			wantReplace: true,
		},
		{
			name: "stale_out_of_order_async_delta_falls_back",
			cs:   warmSeason,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: false, // item was unwatched again
				ItemUpdatedAt: t2,
			},
			want:        false,
			wantReplace: false,
		},
		{
			name: "zero_delta_falls_back",
			cs:   warmSeason,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 0, ItemWatchedNow: true,
				ItemUpdatedAt: t2,
			},
			want:        false,
			wantReplace: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContainerDeltaSafe(tc.cs, tc.ev); got != tc.want {
				t.Fatalf("isContainerDeltaSafe(%s) = %v, want %v", tc.name, got, tc.want)
			}
			if tc.want {
				if gotRep := containerDeltaReplacesLastWatched(tc.cs, tc.ev); gotRep != tc.wantReplace {
					t.Fatalf("containerDeltaReplacesLastWatched(%s) = %v, want %v", tc.name, gotRep, tc.wantReplace)
				}
			}
		})
	}
}

type fakeWatchedRow struct {
	scanFn func(dest ...any) error
}

func (r fakeWatchedRow) Scan(dest ...any) error {
	return r.scanFn(dest...)
}

type fakeSerializedWatchedDB struct {
	advisoryMu sync.Mutex
	stateMu    sync.Mutex
	watched    bool
}

type fakeWatchedTx struct {
	db             *fakeSerializedWatchedDB
	locked         bool
	lockCalls      int
	queryCalls     int
	committed      bool
	execErr        error
	rollupErr      error
	duplicate      bool
	lockUserID     int64
	lockItemID     int64
	executedSQLs   []string
	pendingWatched *bool
	releaseOnEnd   bool
}

func (tx *fakeWatchedTx) Exec(_ context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	tx.executedSQLs = append(tx.executedSQLs, sql)
	if tx.execErr != nil {
		return pgconn.CommandTag{}, tx.execErr
	}
	if sql == pgLockUserItemStateSQL {
		tx.lockCalls++
		if len(arguments) == 2 {
			tx.lockUserID, _ = arguments[0].(int64)
			tx.lockItemID, _ = arguments[1].(int64)
		}
		if tx.db != nil && !tx.locked {
			tx.db.advisoryMu.Lock()
			tx.locked = true
			tx.releaseOnEnd = true
		}
	}
	return pgconn.CommandTag{}, nil
}

func (tx *fakeWatchedTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	tx.executedSQLs = append(tx.executedSQLs, sql)
	tx.queryCalls++
	if sql == pgApplyWatchedCountDeltaSQL {
		return fakeWatchedRow{scanFn: func(...any) error {
			return tx.rollupErr
		}}
	}
	userID, _ := args[0].(int64)
	itemID, _ := args[1].(int64)
	now := time.Now().UTC()

	var prevWatched, newWatched bool
	if tx.db != nil {
		tx.db.stateMu.Lock()
		prevWatched = tx.db.watched
		tx.db.stateMu.Unlock()
	}
	switch sql {
	case pgSetWatchedTrueSQL, pgRecordStoppedCompletedSQL:
		newWatched = true
	case pgSetWatchedFalseSQL:
		newWatched = false
	}
	if tx.duplicate {
		newWatched = prevWatched
	} else {
		tx.pendingWatched = &newWatched
	}

	return fakeWatchedRow{scanFn: func(dest ...any) error {
		*(dest[0].(*int64)) = userID
		*(dest[1].(*int64)) = itemID
		*(dest[2].(*bool)) = newWatched
		*(dest[3].(*int64)) = 0
		*(dest[4].(*int32)) = 1
		*(dest[5].(*bool)) = false
		*(dest[6].(**time.Time)) = &now
		*(dest[7].(*int64)) = 0
		*(dest[8].(*int64)) = 0
		*(dest[9].(*string)) = ""
		if sql == pgRecordStoppedCompletedSQL {
			*(dest[10].(*bool)) = tx.duplicate
			*(dest[11].(*bool)) = prevWatched
		} else if sql == pgRecordStoppedProgressSQL {
			*(dest[10].(*bool)) = tx.duplicate
		} else {
			*(dest[10].(*bool)) = prevWatched
		}
		return nil
	}}
}

func (tx *fakeWatchedTx) Commit(_ context.Context) error {
	tx.committed = true
	if tx.db != nil && tx.pendingWatched != nil {
		tx.db.stateMu.Lock()
		tx.db.watched = *tx.pendingWatched
		tx.db.stateMu.Unlock()
	}
	if tx.releaseOnEnd && tx.locked {
		tx.locked = false
		tx.db.advisoryMu.Unlock()
	}
	return nil
}

func (tx *fakeWatchedTx) Rollback(_ context.Context) error {
	if tx.releaseOnEnd && tx.locked {
		tx.locked = false
		tx.db.advisoryMu.Unlock()
	}
	return nil
}

func TestPGStoreWatchedMutationsSerializeWithAdvisoryLock(t *testing.T) {
	// 1. Contract assertions on pgLockUserItemStateSQL: must serialize per (user_id, item_id)
	//    via 64-bit hashtextextended in a namespace disjoint from goby_ucs container locks.
	for _, must := range []string{
		"pg_advisory_xact_lock(",
		"hashtextextended(",
		"'goby_uis:'",
		"$1::bigint::text",
		"$2::bigint::text",
	} {
		if !strings.Contains(pgLockUserItemStateSQL, must) {
			t.Fatalf("pgLockUserItemStateSQL missing %q:\n%s", must, pgLockUserItemStateSQL)
		}
	}
	if strings.Contains(pgLockUserItemStateSQL, "'goby_ucs:'") {
		t.Fatal("pgLockUserItemStateSQL must not reuse container rollup lock namespace 'goby_ucs:'")
	}

	ctx := context.Background()
	now := time.Now().UTC()

	// The item advisory lock precedes the state upsert; its rollup precedes commit.
	for _, tc := range []struct {
		name       string
		wasWatched bool
		duplicate  bool
		wantQuery  string
		wantRollup bool
		run        func(tx *fakeWatchedTx) (ItemState, error)
	}{
		{
			name:      "set_watched_true",
			wantQuery: pgSetWatchedTrueSQL, wantRollup: true,
			run: func(tx *fakeWatchedTx) (ItemState, error) {
				return execSetWatchedStateTx(ctx, tx, 7, 42, true, now)
			},
		},
		{
			name: "set_watched_false", wasWatched: true,
			wantQuery: pgSetWatchedFalseSQL, wantRollup: true,
			run: func(tx *fakeWatchedTx) (ItemState, error) {
				return execSetWatchedStateTx(ctx, tx, 7, 42, false, now)
			},
		},
		{
			name:      "record_stopped_completed",
			wantQuery: pgRecordStoppedCompletedSQL, wantRollup: true,
			run: func(tx *fakeWatchedTx) (ItemState, error) {
				st, _, err := execRecordStoppedCompletedTx(ctx, tx, 7, 42, &now, 99, "ended")
				return st, err
			},
		},
		{
			name: "duplicate_stop", wasWatched: true, duplicate: true,
			wantQuery: pgRecordStoppedCompletedSQL,
			run: func(tx *fakeWatchedTx) (ItemState, error) {
				st, dup, err := execRecordStoppedCompletedTx(ctx, tx, 7, 42, &now, 99, "ended")
				if !dup {
					t.Error("expected a duplicate stop")
				}
				return st, err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &fakeWatchedTx{db: &fakeSerializedWatchedDB{watched: tc.wasWatched}, duplicate: tc.duplicate}
			defer func() { _ = tx.Rollback(ctx) }()
			st, err := tc.run(tx)
			if err != nil {
				t.Fatal(err)
			}
			if st.UserID != 7 || st.ItemID != 42 || tx.lockUserID != 7 || tx.lockItemID != 42 {
				t.Fatalf("wrong item state or lock: %+v, lock=(%d, %d)", st, tx.lockUserID, tx.lockItemID)
			}
			want := []string{pgLockUserItemStateSQL, tc.wantQuery}
			if tc.wantRollup {
				want = append(want, pgLockContainerRollupsSQL, pgApplyWatchedCountDeltaSQL)
			}
			if !tx.committed || !slices.Equal(tx.executedSQLs, want) {
				t.Fatalf("unexpected commit or SQL order: committed=%v statements=%d, want %d", tx.committed, len(tx.executedSQLs), len(want))
			}
		})
	}

	lockFailTx := &fakeWatchedTx{execErr: errors.New("lock failed")}
	if _, err := execSetWatchedStateTx(ctx, lockFailTx, 7, 42, true, now); err == nil {
		t.Fatal("expected error when advisory lock fails")
	}
	if lockFailTx.queryCalls != 0 || lockFailTx.committed {
		t.Fatal("lock failure must skip upsert and commit")
	}

	rollupErr := errors.New("rollup failed")
	rollupFailTx := &fakeWatchedTx{db: &fakeSerializedWatchedDB{}, rollupErr: rollupErr}
	defer func() { _ = rollupFailTx.Rollback(ctx) }()
	if _, _, err := execRecordStoppedCompletedTx(ctx, rollupFailTx, 7, 42, &now, 99, "ended"); !errors.Is(err, rollupErr) {
		t.Fatalf("expected rollup error, got %v", err)
	}
	if rollupFailTx.committed || rollupFailTx.db.watched {
		t.Fatal("rollup failure must not commit the watched write")
	}

	// Two concurrent SetWatched(true) calls must apply exactly one +1 delta.
	db := &fakeSerializedWatchedDB{}
	start := make(chan struct{})
	var totalDelta atomic.Int32
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tx := &fakeWatchedTx{db: db}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := execSetWatchedStateTx(ctx, tx, 7, 42, true, now); err != nil {
				t.Error(err)
				return
			}
			if slices.Contains(tx.executedSQLs, pgApplyWatchedCountDeltaSQL) {
				totalDelta.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := totalDelta.Load(); got != 1 {
		t.Fatalf("incremental watched updates = %d, want 1", got)
	}

	// Non-completed terminal stop must also serialize with pgLockUserItemStateSQL
	// before pgRecordStoppedProgressSQL so concurrent idempotent retries never hit ErrNoRows.
	for _, dupCase := range []bool{false, true} {
		tx := &fakeWatchedTx{db: &fakeSerializedWatchedDB{}, duplicate: dupCase}
		st, dup, err := execRecordStoppedProgressTx(ctx, tx, 7, 42, 30_000, &now, 101, "normal")
		if err != nil || dup != dupCase || st.UserID != 7 || st.ItemID != 42 {
			t.Fatalf("execRecordStoppedProgressTx(dup=%v) = (%+v, %v, %v)", dupCase, st, dup, err)
		}
		want := []string{pgLockUserItemStateSQL, pgRecordStoppedProgressSQL}
		if !tx.committed || !slices.Equal(tx.executedSQLs, want) {
			t.Fatalf("execRecordStoppedProgressTx(dup=%v): committed=%v sqls=%d want 2", dupCase, tx.committed, len(tx.executedSQLs))
		}
	}
}

func TestPGProgressCanSwitchActiveRequiresNewerTimestamp(t *testing.T) {
	if strings.Contains(pgProgressCanSwitchActiveSQL, "user_item_state.active_playback_id = 0") {
		t.Fatalf("pgProgressCanSwitchActiveSQL must not bypass timestamp check when active_playback_id = 0: %s", pgProgressCanSwitchActiveSQL)
	}
	want := "COALESCE(user_item_state.position_updated_at, user_item_state.last_played_at, '-infinity'::timestamptz) <= COALESCE(EXCLUDED.position_updated_at, now())"
	if !strings.Contains(pgProgressCanSwitchActiveSQL, want) {
		t.Fatalf("pgProgressCanSwitchActiveSQL missing timestamp guard %q: %s", want, pgProgressCanSwitchActiveSQL)
	}
}

func TestPG17DelayedHeartbeatFenceAndConcurrentNonCompletedStop(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := t.Context()
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "Movie 42")
	pgtest.SeedItem(t, pool, 43, 1, "movie", "Movie 43")
	store := NewPGStore(pool)

	t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(5 * time.Second)

	// 1. SetWatched(true) at t1 sets active_playback_id=0, position_ms=0, watched=true.
	if _, err := store.SetWatchedState(ctx, 7, 42, true, t1); err != nil {
		t.Fatalf("SetWatchedState: %v", err)
	}
	// Delayed heartbeat from t0 (older than t1) MUST NOT overwrite position_ms or reclaim active_playback_id.
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID:         7,
		ItemID:         42,
		PlaybackID:     501,
		PositionMS:     60_000,
		LastPlayedUnix: t0.UnixMilli(),
	}}); err != nil {
		t.Fatalf("UpsertProgressBatch delayed: %v", err)
	}
	st, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok {
		t.Fatalf("Get(7,42): ok=%v err=%v", ok, err)
	}
	if !st.Watched || st.PositionMS != 0 || st.ActivePlaybackID != 0 {
		t.Fatalf("delayed heartbeat clobbered SetWatched(true): %+v", st)
	}

	// 2. Concurrent idempotent CommitPlaybackStop(completed=false) on a fresh item must never hit ErrNoRows.
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	var nonDup atomic.Int32
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			got, dup, serr := store.CommitPlaybackStop(ctx, StopPlaybackRequest{
				PlaybackID:        777,
				UserID:            7,
				ItemID:            43,
				PositionMS:        25_000,
				LogicalDurationMS: 300_000,
				Reason:            StopReasonNormal,
				Now:               t1,
			}, true, false)
			if serr != nil {
				errs <- serr
				return
			}
			if got.PositionMS != 25_000 || got.LastPlaybackID != 777 {
				errs <- errors.New("unexpected stop state")
				return
			}
			if !dup {
				nonDup.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for serr := range errs {
		t.Fatalf("concurrent CommitPlaybackStop(completed=false): %v", serr)
	}
	if got := nonDup.Load(); got != 1 {
		t.Fatalf("non-duplicate stop count = %d, want 1", got)
	}
}

func TestPGProgressAndBatchSQLGuardsAndOrdering(t *testing.T) {
	// F-P0-1: pgUpsertProgressBatchSQL must join users so deleted users never cause FK 23503 poison-pill loops.
	if !strings.Contains(pgUpsertProgressBatchSQL, "JOIN users usr ON usr.id = u.user_id") {
		t.Fatalf("pgUpsertProgressBatchSQL missing users INNER JOIN guard:\n%s", pgUpsertProgressBatchSQL)
	}
	// F-P2-3: explicit canonical lock order inside both batch SQL statements.
	if !strings.Contains(pgUpsertProgressBatchSQL, "ORDER BY u.user_id ASC, u.item_id ASC") {
		t.Fatalf("pgUpsertProgressBatchSQL missing explicit ORDER BY u.user_id ASC, u.item_id ASC:\n%s", pgUpsertProgressBatchSQL)
	}
	if !strings.Contains(pgUpsertBatchSQL, "ORDER BY u.user_id ASC, u.item_id ASC") {
		t.Fatalf("pgUpsertBatchSQL missing explicit ORDER BY u.user_id ASC, u.item_id ASC:\n%s", pgUpsertBatchSQL)
	}

	// Verify ItemState canonical comparator orders by (UserID, ItemID, LastPlayedUnix).
	states := []ItemState{
		{UserID: 9, ItemID: 1, LastPlayedUnix: 200},
		{UserID: 3, ItemID: 5, LastPlayedUnix: 300},
		{UserID: 3, ItemID: 2, LastPlayedUnix: 100},
		{UserID: 3, ItemID: 5, LastPlayedUnix: 100},
	}
	if isOrderedItemStatesByUserItem(states) {
		t.Fatal("expected unsorted ItemState slice to report unordered")
	}
	slices.SortFunc(states, compareItemStateByUserItem)
	if !isOrderedItemStatesByUserItem(states) {
		t.Fatal("expected sorted ItemState slice to report ordered")
	}
	if states[0].UserID != 3 || states[0].ItemID != 2 ||
		states[1].ItemID != 5 || states[1].LastPlayedUnix != 100 ||
		states[2].ItemID != 5 || states[2].LastPlayedUnix != 300 ||
		states[3].UserID != 9 {
		t.Fatalf("unexpected ItemState canonical order: %+v", states)
	}
}

func TestPG17DeletedUserProgressFlushSkipsWithoutPoisonPill(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := t.Context()
	pgtest.SeedUser(t, pool, 7, "alive", "user")
	pgtest.SeedUser(t, pool, 8, "doomed", "user")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "Movie 42")

	store := NewPGStore(pool)
	svc := NewService(store, Config{NodeID: "node-poison", FlushInterval: time.Hour})
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

	admAlive, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 1, UserID: 7, ItemID: 42, Now: t0})
	if err != nil {
		t.Fatalf("AdmitPlayback alive: %v", err)
	}
	admDoomed, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{AuthSessionID: 2, UserID: 8, ItemID: 42, Now: t0})
	if err != nil {
		t.Fatalf("AdmitPlayback doomed: %v", err)
	}
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admAlive.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42, PositionMS: 120_000, EventSeq: 1, Presented: true, Now: t0,
	})
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admDoomed.PlaybackID, AuthSessionID: 2, UserID: 8, ItemID: 42, PositionMS: 90_000, EventSeq: 1, Presented: true, Now: t0,
	})

	// Delete user 8 before the background progress batch flushes.
	if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = 8`); err != nil {
		t.Fatalf("delete user 8: %v", err)
	}

	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush with deleted user must succeed without FK 23503 error, got: %v", err)
	}
	if pending := svc.pendingProgressCount(); pending != 0 {
		t.Fatalf("pendingProgressCount = %d after flush, want 0 (must not requeue poison pill)", pending)
	}

	stAlive, ok, err := store.Get(ctx, 7, 42)
	if err != nil || !ok || stAlive.PositionMS != 120_000 {
		t.Fatalf("surviving user progress = (%+v, ok=%v, err=%v), want PositionMS=120000", stAlive, ok, err)
	}
	if _, okDoomed, err := store.Get(ctx, 8, 42); err != nil || okDoomed {
		t.Fatalf("deleted user should have no playstate row: ok=%v err=%v", okDoomed, err)
	}
}

type blockingStopStore struct {
	mu          sync.Mutex
	inStop      chan struct{}
	releaseStop chan struct{}
	failNext    atomic.Bool
	states      map[userItemKey]ItemState
}

func (b *blockingStopStore) UpsertBatch(_ context.Context, states []ItemState) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.states == nil {
		b.states = make(map[userItemKey]ItemState)
	}
	for _, s := range states {
		b.states[userItemKey{userID: s.UserID, itemID: s.ItemID}] = s
	}
	return nil
}

func (b *blockingStopStore) Get(_ context.Context, userID, itemID int64) (ItemState, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.states[userItemKey{userID: userID, itemID: itemID}]
	return st, ok, nil
}

func (b *blockingStopStore) CommitPlaybackStop(_ context.Context, req StopPlaybackRequest, wasPresented, completed bool) (ItemState, bool, error) {
	if b.inStop != nil {
		select {
		case b.inStop <- struct{}{}:
		default:
		}
	}
	if b.releaseStop != nil {
		<-b.releaseStop
	}
	if b.failNext.Swap(false) {
		return ItemState{}, false, errors.New("transient pg error")
	}
	st := ItemState{
		UserID:             req.UserID,
		ItemID:             req.ItemID,
		Watched:            completed,
		PositionMS:         req.PositionMS,
		LastPlayedUnix:     req.Now.UTC().UnixMilli(),
		EventUnixMS:        req.Now.UTC().UnixMilli(),
		LastPlaybackID:     req.PlaybackID,
		LastStopReason:     string(req.Reason),
		TerminalPlaybackID: req.PlaybackID,
	}
	if completed {
		st.PositionMS = 0
		st.PlayCount = 1
	}
	if wasPresented {
		b.mu.Lock()
		if b.states == nil {
			b.states = make(map[userItemKey]ItemState)
		}
		b.states[userItemKey{userID: req.UserID, itemID: req.ItemID}] = st
		b.mu.Unlock()
	}
	return st, false, nil
}

func TestStopPlaybackFencesInFlightProgressOverlayAndRollsBackOnTransientError(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)

	store := &blockingStopStore{
		inStop:      make(chan struct{}, 2),
		releaseStop: make(chan struct{}),
	}
	svc := NewService(store, Config{
		NodeID:        "node-fence",
		FlushInterval: time.Hour,
		Now:           func() time.Time { return t0 },
	})

	adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID:     1,
		UserID:            7,
		ItemID:            42,
		LogicalDurationMS: 100_000,
		Now:               t0,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}
	// Present and report initial progress.
	res1 := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
		PositionMS: 50_000, EventSeq: 1, Presented: true, Now: t0.Add(time.Second),
	})
	if !res1.Accepted {
		t.Fatalf("initial heartbeat rejected: %+v", res1)
	}

	// 1. Transient StopPlayback error must fence heartbeats while in-flight,
	//    then roll back the fence cleanly on failure so retries still work.
	store.failNext.Store(true)
	errCh := make(chan error, 1)
	go func() {
		_, sErr := svc.StopPlayback(ctx, StopPlaybackRequest{
			PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
			PositionMS: 95_000, LogicalDurationMS: 100_000, EventSeq: 2,
			Reason: StopReasonCompleted, Now: t0.Add(2 * time.Second),
		})
		errCh <- sErr
	}()
	<-store.inStop

	// Heartbeat arriving during in-flight StopPlayback MUST be fenced immediately.
	midRes := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
		PositionMS: 55_000, EventSeq: 3, Presented: true, Now: t0.Add(3 * time.Second),
	})
	if midRes.Accepted || midRes.RejectReason != RejectPostTerminal {
		t.Fatalf("in-flight heartbeat during StopPlayback = %+v, want RejectPostTerminal", midRes)
	}

	// Release failing stop and verify rollback allows subsequent heartbeat + retry stop.
	store.releaseStop <- struct{}{}
	if sErr := <-errCh; sErr == nil {
		t.Fatal("expected transient StopPlayback error")
	}

	afterRollback := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
		PositionMS: 60_000, EventSeq: 4, Presented: true, Now: t0.Add(4 * time.Second),
	})
	if !afterRollback.Accepted {
		t.Fatalf("heartbeat after transient stop rollback rejected: %+v", afterRollback)
	}

	// 2. Successful StopPlayback fences concurrent delayed heartbeats so overlay
	//    retains the completed terminal state (Watched=true, PositionMS=0).
	stopDone := make(chan StopPlaybackResult, 1)
	go func() {
		res, sErr := svc.StopPlayback(ctx, StopPlaybackRequest{
			PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
			PositionMS: 96_000, LogicalDurationMS: 100_000, EventSeq: 5,
			Reason: StopReasonCompleted, Now: t0.Add(5 * time.Second),
		})
		if sErr != nil {
			t.Errorf("retry StopPlayback failed: %v", sErr)
		}
		stopDone <- res
	}()
	<-store.inStop

	// Burst of delayed heartbeats while CommitPlaybackStop is blocked on PG RTT.
	var hbWG sync.WaitGroup
	for seq := int64(6); seq <= 15; seq++ {
		hbWG.Add(1)
		go func(s int64) {
			defer hbWG.Done()
			r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
				PlaybackID: adm.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
				PositionMS: 60_000 + s*1000, EventSeq: s, Presented: true, Now: t0.Add(time.Duration(s) * time.Second),
			})
			if r.Accepted {
				t.Errorf("heartbeat seq=%d accepted during stopping fence: %+v", s, r)
			}
		}(seq)
	}
	hbWG.Wait()

	close(store.releaseStop)
	stopRes := <-stopDone
	if !stopRes.State.Watched || stopRes.State.PositionMS != 0 {
		t.Fatalf("stop result state = %+v, want Watched=true PositionMS=0", stopRes.State)
	}

	// Live overlay MUST reflect the terminal completed state, never stale progress.
	ov, ok := svc.LookupOverlay(7, 42)
	if !ok || !ov.State.Watched || ov.State.PositionMS != 0 || ov.ProgressOnly {
		t.Fatalf("overlay after StopPlayback = (%+v, ok=%v), want full Watched=true PositionMS=0", ov, ok)
	}
	if pending := svc.pendingProgressCount(); pending != 0 {
		t.Fatalf("pendingProgressCount = %d after StopPlayback, want 0", pending)
	}
}

func TestV13StopPlaybackSupersededByNewerPlaybackPreservesNewerState(t *testing.T) {
	ctx := context.Background()
	store := &blockingStopStore{
		inStop:      make(chan struct{}, 2),
		releaseStop: make(chan struct{}),
	}
	t0 := time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC)
	svc := NewService(store, Config{
		NodeID:        "node-p2-9",
		ActiveTTL:     5 * time.Minute,
		FlushInterval: time.Hour,
		Now:           func() time.Time { return t0 },
	})

	p1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 1, UserID: 7, ItemID: 42, LogicalDurationMS: 600_000, Now: t0,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback P1: %v", err)
	}
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: p1.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
		PositionMS: 12_000, EventSeq: 1, Presented: true, Now: t0.Add(time.Second),
	}); !res.Accepted {
		t.Fatalf("P1 progress: %+v", res)
	}

	stopDone := make(chan error, 1)
	go func() {
		_, sErr := svc.StopPlayback(ctx, StopPlaybackRequest{
			PlaybackID: p1.PlaybackID, AuthSessionID: 1, UserID: 7, ItemID: 42,
			PositionMS: 15_000, LogicalDurationMS: 600_000, EventSeq: 2,
			Reason: StopReasonNormal, Now: t0.Add(2 * time.Second),
		})
		stopDone <- sErr
	}()
	<-store.inStop

	// While P1 is committing in PG, a strictly newer PlaybackID P2 claims (7, 42) and progresses.
	p2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 2, UserID: 7, ItemID: 42, LogicalDurationMS: 600_000, Now: t0.Add(3 * time.Second),
	})
	if err != nil {
		t.Fatalf("AdmitPlayback P2: %v", err)
	}
	if res := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: p2.PlaybackID, AuthSessionID: 2, UserID: 7, ItemID: 42,
		PositionMS: 90_000, EventSeq: 1, Presented: true, Now: t0.Add(4 * time.Second),
	}); !res.Accepted {
		t.Fatalf("P2 progress: %+v", res)
	}

	// Unblock P1's StopPlayback.
	close(store.releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatalf("P1 StopPlayback: %v", err)
	}

	// P2's pending progress and live overlay MUST NOT be deleted or overwritten by P1's stop!
	if got := svc.pendingProgressCount(); got != 1 {
		t.Fatalf("pendingProgressCount after superseded P1 stop = %d, want 1 (P2 preserved)", got)
	}
	ov, ok := svc.LookupOverlay(7, 42)
	if !ok || ov.State.PositionMS != 90_000 || ov.State.LastPlayedUnix != t0.Add(4*time.Second).UnixMilli() {
		t.Fatalf("overlay clobbered by superseded P1 stop: (%+v, ok=%v), want PositionMS=90000", ov, ok)
	}
}

func TestV13PGSQLContracts(t *testing.T) {
	// P2-10: pgInsertPlaybackEventBatchSQL must join users and catalog_items to drop deleted FKs cleanly.
	if !strings.Contains(pgInsertPlaybackEventBatchSQL, "JOIN users usr ON usr.id = u.user_id") ||
		!strings.Contains(pgInsertPlaybackEventBatchSQL, "JOIN catalog_items ci ON ci.id = u.item_id") {
		t.Fatalf("pgInsertPlaybackEventBatchSQL missing FK safety joins:\n%s", pgInsertPlaybackEventBatchSQL)
	}
	// OPT-3: pgUpsertProgressBatchSQL must NOT trigger updates solely on advancing position_updated_at.
	if strings.Contains(pgUpsertProgressBatchSQL, "EXCLUDED.position_updated_at > user_item_state.position_updated_at") {
		t.Fatalf("pgUpsertProgressBatchSQL must not re-write unchanged paused rows on position_updated_at:\n%s", pgUpsertProgressBatchSQL)
	}
}

func TestV13PlaybackEventBatchFiltersDeletedUserItemAndUnchangedProgressZeroWrites(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 7, "", "")
	pgtest.SeedItem(t, pool, 42, 1, "movie", "")
	store := NewPGStore(pool)

	// 1. P2-10: pgInsertPlaybackEventBatchSQL joins users and catalog_items so deleted rows never poison-pill the batch.
	if !strings.Contains(pgInsertPlaybackEventBatchSQL, "JOIN users usr ON usr.id = u.user_id") ||
		!strings.Contains(pgInsertPlaybackEventBatchSQL, "JOIN catalog_items ci ON ci.id = u.item_id") {
		t.Fatalf("pgInsertPlaybackEventBatchSQL missing FK safety joins:\n%s", pgInsertPlaybackEventBatchSQL)
	}
	err := store.flushPlaybackEvents(ctx, []PlaybackEvent{
		{UserID: 7, ItemID: 42, EventKind: "start", PositionMS: 1000, DurationMS: 60_000},
		{UserID: 999999, ItemID: 42, EventKind: "start", PositionMS: 1000, DurationMS: 60_000},
		{UserID: 7, ItemID: 888888, EventKind: "stop", PositionMS: 2000, DurationMS: 60_000},
	})
	if err != nil {
		t.Fatalf("flushPlaybackEvents with deleted user/item failed: %v", err)
	}
	var evCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM playback_events WHERE user_id = 7 AND item_id = 42`).Scan(&evCount); err != nil || evCount != 1 {
		t.Fatalf("playback_events count = (%d, %v), want 1", evCount, err)
	}

	// 2. OPT-3: UpsertProgressBatch with unchanged position_ms and active_playback_id within <5m performs zero PG updates.
	t0 := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	const pid int64 = MinPlaybackID + 4242
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: 7, ItemID: 42, PlaybackID: pid, PositionMS: 30_000, LastPlayedUnix: t0.UnixMilli(),
	}}); err != nil {
		t.Fatalf("initial UpsertProgressBatch: %v", err)
	}
	var updatedBefore time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM user_item_state WHERE user_id = 7 AND item_id = 42`).Scan(&updatedBefore); err != nil {
		t.Fatalf("query updated_at before: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := store.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID: 7, ItemID: 42, PlaybackID: pid, PositionMS: 30_000, LastPlayedUnix: t0.Add(30 * time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatalf("unchanged UpsertProgressBatch: %v", err)
	}
	var updatedAfter time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at FROM user_item_state WHERE user_id = 7 AND item_id = 42`).Scan(&updatedAfter); err != nil {
		t.Fatalf("query updated_at after: %v", err)
	}
	if !updatedAfter.Equal(updatedBefore) {
		t.Fatalf("unchanged progress wrote heap tuple: updated_at %v -> %v", updatedBefore, updatedAfter)
	}
}
