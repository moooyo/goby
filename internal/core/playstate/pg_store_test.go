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
)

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
		"a.effective_played_at > ucs.last_watched_at",
		"AS replaces_last_watched",
		"UPDATE user_container_state ucs",
		"watched_count = LEAST(cs.leaf_count, GREATEST(0, ucs.watched_count + $3::integer))",
		"GREATEST(COALESCE(ucs.last_played_at, '-infinity'::timestamptz), cs.effective_played_at)",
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

	// Verify nil-pool and invalid-delta guards never panic or error.
	ctx := context.Background()
	store := NewPGStore(nil)
	if applied, fb, err := store.ApplyWatchedCountDelta(ctx, 1, 10, 1, time.Now()); err != nil || applied || len(fb) != 0 {
		t.Fatalf("ApplyWatchedCountDelta(nil pool) = (%v, %v, %v), want (false, nil, nil)", applied, fb, err)
	}
	if applied, fb, err := store.ApplyWatchedCountDelta(ctx, 1, 10, 0, time.Now()); err != nil || applied || len(fb) != 0 {
		t.Fatalf("ApplyWatchedCountDelta(delta=0) = (%v, %v, %v), want (false, nil, nil)", applied, fb, err)
	}
	if err := store.applyWatchedCountDeltaOrRefresh(ctx, 1, 10, 1, time.Now()); err != nil {
		t.Fatalf("applyWatchedCountDeltaOrRefresh(nil pool) = %v, want nil", err)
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
		{0, 10, -1, 0},   // lower bound clamp at 0
		{1, 10, -1, 0},   // exact zero
		{5, 10, -1, 4},   // normal decrement
		{5, 10, 1, 6},    // normal increment
		{10, 10, 1, 10},  // upper bound clamp at leaf_count
		{12, 10, 1, 10},  // stale over-count clamped down to leaf_count
		{0, 0, 1, 0},     // zero-leaf container clamped to 0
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
	rolledBack     bool
	execErr        error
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
	tx.pendingWatched = &newWatched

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
			*(dest[10].(*bool)) = false
			*(dest[11].(*bool)) = prevWatched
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
	tx.rolledBack = true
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

	// 2. Verify execSetWatchedStateTx (true/false) and execRecordStoppedCompletedTx
	//    always execute pgLockUserItemStateSQL as a separate statement BEFORE the upsert.
	for _, tc := range []struct {
		name      string
		wantQuery string
		run       func(tx *fakeWatchedTx) (ItemState, bool, error)
	}{
		{
			name:      "set_watched_true",
			wantQuery: pgSetWatchedTrueSQL,
			run: func(tx *fakeWatchedTx) (ItemState, bool, error) {
				st, prev, _, err := execSetWatchedStateTx(ctx, tx, 7, 42, true, now)
				return st, prev, err
			},
		},
		{
			name:      "set_watched_false",
			wantQuery: pgSetWatchedFalseSQL,
			run: func(tx *fakeWatchedTx) (ItemState, bool, error) {
				st, prev, _, err := execSetWatchedStateTx(ctx, tx, 7, 42, false, now)
				return st, prev, err
			},
		},
		{
			name:      "record_stopped_completed",
			wantQuery: pgRecordStoppedCompletedSQL,
			run: func(tx *fakeWatchedTx) (ItemState, bool, error) {
				st, _, prev, _, err := execRecordStoppedCompletedTx(ctx, tx, 7, 42, &now, 99, "ended")
				return st, prev, err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &fakeWatchedTx{db: &fakeSerializedWatchedDB{}}
			st, _, err := tc.run(tx)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if st.UserID != 7 || st.ItemID != 42 {
				t.Fatalf("unexpected ItemState: %+v", st)
			}
			if !tx.committed || tx.lockCalls != 1 || tx.queryCalls != 1 {
				t.Fatalf("unexpected tx state: committed=%v lockCalls=%d queryCalls=%d", tx.committed, tx.lockCalls, tx.queryCalls)
			}
			if tx.lockUserID != 7 || tx.lockItemID != 42 {
				t.Fatalf("advisory lock args = (%d, %d), want (7, 42)", tx.lockUserID, tx.lockItemID)
			}
			if len(tx.executedSQLs) != 2 || tx.executedSQLs[0] != pgLockUserItemStateSQL || tx.executedSQLs[1] != tc.wantQuery {
				t.Fatalf("unexpected SQL statement order: len=%d, firstIsLock=%v, secondIsExpected=%v",
					len(tx.executedSQLs),
					len(tx.executedSQLs) > 0 && tx.executedSQLs[0] == pgLockUserItemStateSQL,
					len(tx.executedSQLs) > 1 && tx.executedSQLs[1] == tc.wantQuery,
				)
			}
		})
	}

	// 3. Lock acquisition error aborts before upsert or commit.
	lockFailTx := &fakeWatchedTx{execErr: errors.New("lock failed")}
	if _, _, _, err := execSetWatchedStateTx(ctx, lockFailTx, 7, 42, true, now); err == nil {
		t.Fatal("expected error when advisory lock fails")
	}
	if lockFailTx.queryCalls != 0 || lockFailTx.committed {
		t.Fatalf("lock failure must skip upsert and commit: queryCalls=%d committed=%v", lockFailTx.queryCalls, lockFailTx.committed)
	}

	// 4. Two concurrent SetWatched(true) calls serialized by pgLockUserItemStateSQL
	//    must yield a combined watchedFlipDelta of exactly +1 (never +2).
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
			st, prevWatched, _, err := execSetWatchedStateTx(ctx, tx, 7, 42, true, now)
			if err != nil {
				t.Errorf("concurrent execSetWatchedStateTx: %v", err)
				return
			}
			totalDelta.Add(watchedFlipDelta(prevWatched, st.Watched))
		}()
	}
	close(start)
	wg.Wait()
	if got := totalDelta.Load(); got != 1 {
		t.Fatalf("concurrent SetWatched(true) total watchedFlipDelta = %d, want 1", got)
	}
}

