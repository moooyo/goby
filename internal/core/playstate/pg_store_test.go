package playstate

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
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
		"a.container_kind <> 'series'",
		"ucs.last_watched_at > $4::timestamptz",
		"UPDATE user_container_state ucs",
		"watched_count = LEAST(cs.leaf_count, GREATEST(0, ucs.watched_count + $3::integer))",
		"GREATEST(COALESCE(ucs.last_played_at, '-infinity'::timestamptz), $4::timestamptz)",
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
		name string
		cs   containerDeltaState
		ev   itemDeltaEvent
		want bool
	}{
		{
			name: "series_mark_older_episode_watched_delta_safe",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 102, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 2,
				LastPlayedAt: t0, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want: true,
		},
		{
			name: "series_same_timestamp_lower_episode_delta_safe",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 103, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 3,
				LastPlayedAt: t1, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want: true,
		},
		{
			name: "series_finish_next_up_episode_falls_back",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 6,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want: false,
		},
		{
			name: "series_same_timestamp_higher_episode_falls_back",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				GroupNum: 1, ItemNum: 6,
				LastPlayedAt: t1, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want: false,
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
			want: true,
		},
		{
			name: "series_unwatch_non_anchor_episode_delta_safe",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 102, Delta: -1, ItemWatchedNow: false,
				GroupNum: 1, ItemNum: 2,
				ItemUpdatedAt: t2,
			},
			want: true,
		},
		{
			name: "series_unwatch_current_last_watched_anchor_falls_back",
			cs:   warmSeries,
			ev: itemDeltaEvent{
				ItemID: 105, Delta: -1, ItemWatchedNow: false,
				GroupNum: 1, ItemNum: 5,
				ItemUpdatedAt: t2,
			},
			want: false,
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
			want: false,
		},
		{
			name: "cold_missing_container_row_falls_back",
			cs:   containerDeltaState{HasRow: false, ContainerKind: "series", LeafCount: 12},
			ev: itemDeltaEvent{
				ItemID: 101, Delta: 1, ItemWatchedNow: true,
				LastPlayedAt: t2, HasLastPlayedAt: true,
				ItemUpdatedAt: t2,
			},
			want: false,
		},
		{
			name: "concurrent_rollup_race_guard_falls_back",
			cs:   warmSeason, // ContainerUpdatedAt == t1
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: true,
				LastPlayedAt: t1, HasLastPlayedAt: true,
				ItemUpdatedAt: t1, // NOT strictly newer than ContainerUpdatedAt
			},
			want: false,
		},
		{
			name: "stale_out_of_order_async_delta_falls_back",
			cs:   warmSeason,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 1, ItemWatchedNow: false, // item was unwatched again
				ItemUpdatedAt: t2,
			},
			want: false,
		},
		{
			name: "zero_delta_falls_back",
			cs:   warmSeason,
			ev: itemDeltaEvent{
				ItemID: 106, Delta: 0, ItemWatchedNow: true,
				ItemUpdatedAt: t2,
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isContainerDeltaSafe(tc.cs, tc.ev); got != tc.want {
				t.Fatalf("isContainerDeltaSafe(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

