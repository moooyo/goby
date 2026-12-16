package playstate

import (
	"slices"
	"strings"
	"testing"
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
