package pg

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

type spyExecCall struct {
	sql  string
	args []any
}

type spyTxExecer struct {
	calls []spyExecCall
	err   error
}

func (s *spyTxExecer) Exec(_ context.Context, sql string, arguments ...any) (pgconn.CommandTag, error) {
	s.calls = append(s.calls, spyExecCall{sql: sql, args: append([]any(nil), arguments...)})
	return pgconn.CommandTag{}, s.err
}

func TestNormalizeLowerTags(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "nil", in: nil, want: []string{}},
		{name: "empty", in: []string{}, want: []string{}},
		{name: "whitespace_only", in: []string{"", "   ", "\t\n"}, want: []string{}},
		{
			name: "trim_lower_dedup_sort",
			in:   []string{" Sci-Fi ", "NSFW", "nsfw", "Action", "  sci-fi", ""},
			want: []string{"action", "nsfw", "sci-fi"},
		},
		{
			name: "cjk_and_unicode",
			in:   []string{" 科幻 ", "动作", "科幻", "Anime"},
			want: []string{"anime", "动作", "科幻"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeLowerTags(tc.in)
			if got == nil {
				t.Fatalf("NormalizeLowerTags(%v) returned nil, want non-nil empty slice", tc.in)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("NormalizeLowerTags(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestRecordSearchOutboxExec(t *testing.T) {
	ctx := context.Background()

	// 1. Empty or non-positive item IDs skip write for op=1 and op=2.
	spy := &spyTxExecer{}
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{Op: SearchOutboxUpsert, LibraryID: 10, ItemIDs: []int64{0, -5}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{Op: SearchOutboxDelete, LibraryID: 10}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{Op: SearchOutboxInvalidate}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spy.calls) != 0 {
		t.Fatalf("expected 0 SQL calls for empty/non-positive records, got %d", len(spy.calls))
	}

	// 2. Item ops deduplicate, filter non-positive, and sort item_ids/asset_ids/affected_user_ids into ONE row + pg_notify.
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{
		Op:              SearchOutboxUpsert,
		LibraryID:       7,
		ItemIDs:         []int64{30, 10, -1, 20, 10, 0, 30},
		AssetIDs:        []int64{99, 12, 99, 0},
		AffectedUserIDs: []int64{5, 2, 5, -3},
	}); err != nil {
		t.Fatalf("recordCatalogOutboxExec upsert: %v", err)
	}
	if len(spy.calls) != 1 {
		t.Fatalf("expected 1 SQL call, got %d", len(spy.calls))
	}
	call := spy.calls[0]
	if !strings.Contains(call.sql, "INSERT INTO search_outbox (op, item_ids, library_id, asset_ids, affected_user_ids)") {
		t.Fatalf("unexpected SQL: %s", call.sql)
	}
	if !strings.Contains(call.sql, "SELECT pg_notify($6, $7) FROM ins") {
		t.Fatalf("expected transactional pg_notify in SQL: %s", call.sql)
	}
	if call.args[0].(int16) != SearchOutboxUpsert {
		t.Fatalf("op arg = %v, want %d", call.args[0], SearchOutboxUpsert)
	}
	if gotIDs := call.args[1].([]int64); !slices.Equal(gotIDs, []int64{10, 20, 30}) {
		t.Fatalf("item_ids arg = %v, want [10 20 30]", gotIDs)
	}
	if call.args[2].(int64) != 7 {
		t.Fatalf("library_id arg = %v, want 7", call.args[2])
	}
	if gotAssets := call.args[3].([]int64); !slices.Equal(gotAssets, []int64{12, 99}) {
		t.Fatalf("asset_ids arg = %v, want [12 99]", gotAssets)
	}
	if gotUsers := call.args[4].([]int64); !slices.Equal(gotUsers, []int64{2, 5}) {
		t.Fatalf("affected_user_ids arg = %v, want [2 5]", gotUsers)
	}
	if call.args[5].(string) != catalogWakeupChannel || call.args[6].(string) != catalogWakeupPayload {
		t.Fatalf("pg_notify args = (%v, %v), want (%q, %q)", call.args[5], call.args[6], catalogWakeupChannel, catalogWakeupPayload)
	}

	// 3. Library ops skip non-positive libraryID and write empty arrays otherwise.
	spy = &spyTxExecer{}
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{Op: SearchOutboxDeleteLibrary, LibraryID: 0, ItemIDs: []int64{1, 2}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spy.calls) != 0 {
		t.Fatalf("expected 0 calls for libraryID=0, got %d", len(spy.calls))
	}
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{Op: SearchOutboxReindexLibrary, LibraryID: 42, ItemIDs: []int64{99}}); err != nil {
		t.Fatalf("recordCatalogOutboxExec reindex library: %v", err)
	}
	if len(spy.calls) != 1 || spy.calls[0].args[0].(int16) != SearchOutboxReindexLibrary || spy.calls[0].args[2].(int64) != 42 {
		t.Fatalf("unexpected library op call: %+v", spy.calls)
	}
	if len(spy.calls[0].args[1].([]int64)) != 0 {
		t.Fatalf("expected empty item_ids for library op, got %v", spy.calls[0].args[1])
	}

	// 4. Op=5 (SearchOutboxInvalidate) supports asset-only and library-only invalidations.
	spy = &spyTxExecer{}
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{
		Op:        SearchOutboxInvalidate,
		LibraryID: 9,
		AssetIDs:  []int64{777},
	}); err != nil {
		t.Fatalf("recordCatalogOutboxExec invalidate: %v", err)
	}
	if len(spy.calls) != 1 || spy.calls[0].args[0].(int16) != SearchOutboxInvalidate {
		t.Fatalf("unexpected invalidate call: %+v", spy.calls)
	}

	// 5. Invalid op returns error.
	if err := recordCatalogOutboxExec(ctx, spy, CatalogOutboxRecord{Op: 99, LibraryID: 1, ItemIDs: []int64{1}}); err == nil {
		t.Fatal("expected error for invalid op 99")
	}
}

func TestApplyLibraryItemCountDeltasExecOrderingAndSemantics(t *testing.T) {
	ctx := context.Background()
	spy := &spyTxExecer{}

	deltas := map[LibraryCountKey]int{
		{LibraryID: 2, Kind: "series"}:  1,
		{LibraryID: 1, Kind: "movie"}:   -3,
		{LibraryID: 1, Kind: "episode"}: 5,
		{LibraryID: 1, Kind: "season"}:  0, // skipped
		{LibraryID: 0, Kind: "movie"}:   4, // invalid lib skipped
		{LibraryID: 3, Kind: ""}:        2, // empty kind skipped
	}
	if err := applyLibraryItemCountDeltasExec(ctx, spy, deltas); err != nil {
		t.Fatalf("applyLibraryItemCountDeltasExec: %v", err)
	}
	if len(spy.calls) != 3 {
		t.Fatalf("expected 3 SQL calls, got %d", len(spy.calls))
	}

	// Deterministic lock order: (1, episode) -> (1, movie) -> (2, series).
	if spy.calls[0].args[0].(int64) != 1 || spy.calls[0].args[1].(string) != "episode" || spy.calls[0].args[2].(int) != 5 {
		t.Fatalf("call[0] args = %v, want [1 episode 5]", spy.calls[0].args)
	}
	if !strings.Contains(spy.calls[0].sql, "ON CONFLICT (library_id, kind) DO UPDATE") {
		t.Fatalf("positive delta must upsert: %s", spy.calls[0].sql)
	}

	if spy.calls[1].args[0].(int64) != 1 || spy.calls[1].args[1].(string) != "movie" || spy.calls[1].args[2].(int) != -3 {
		t.Fatalf("call[1] args = %v, want [1 movie -3]", spy.calls[1].args)
	}
	if !strings.Contains(spy.calls[1].sql, "GREATEST(0, item_count + $3)") {
		t.Fatalf("negative delta must clamp at 0: %s", spy.calls[1].sql)
	}

	if spy.calls[2].args[0].(int64) != 2 || spy.calls[2].args[1].(string) != "series" || spy.calls[2].args[2].(int) != 1 {
		t.Fatalf("call[2] args = %v, want [2 series 1]", spy.calls[2].args)
	}
}
