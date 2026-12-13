package pg

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/moooyo/goby/internal/platform/bus"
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
	if err := recordSearchOutboxExec(ctx, spy, SearchOutboxUpsert, 10, []int64{0, -5}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := recordSearchOutboxExec(ctx, spy, SearchOutboxDelete, 10, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spy.calls) != 0 {
		t.Fatalf("expected 0 SQL calls for empty/non-positive itemIDs, got %d", len(spy.calls))
	}

	// 2. Item ops deduplicate, filter non-positive, and sort item_ids into ONE row.
	if err := recordSearchOutboxExec(ctx, spy, SearchOutboxUpsert, 7, []int64{30, 10, -1, 20, 10, 0, 30}); err != nil {
		t.Fatalf("recordSearchOutboxExec upsert: %v", err)
	}
	if len(spy.calls) != 1 {
		t.Fatalf("expected 1 SQL call, got %d", len(spy.calls))
	}
	call := spy.calls[0]
	if !strings.Contains(call.sql, "INSERT INTO search_outbox (op, item_ids, library_id)") {
		t.Fatalf("unexpected SQL: %s", call.sql)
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

	// 3. Library ops skip non-positive libraryID and write empty item_ids otherwise.
	spy = &spyTxExecer{}
	if err := recordSearchOutboxExec(ctx, spy, SearchOutboxDeleteLibrary, 0, []int64{1, 2}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(spy.calls) != 0 {
		t.Fatalf("expected 0 calls for libraryID=0, got %d", len(spy.calls))
	}
	if err := recordSearchOutboxExec(ctx, spy, SearchOutboxReindexLibrary, 42, []int64{99}); err != nil {
		t.Fatalf("recordSearchOutboxExec reindex library: %v", err)
	}
	if len(spy.calls) != 1 || spy.calls[0].args[0].(int16) != SearchOutboxReindexLibrary || spy.calls[0].args[1].(int64) != 42 {
		t.Fatalf("unexpected library op call: %+v", spy.calls)
	}

	// 4. Invalid op returns error.
	if err := recordSearchOutboxExec(ctx, spy, 99, 1, []int64{1}); err == nil {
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

type spyTxBus struct {
	bus.Bus
	txTopics []bus.Topic
	txCount  int
}

func (s *spyTxBus) PublishTx(_ context.Context, _ pgx.Tx, topic bus.Topic, _ any) (int64, error) {
	s.txCount++
	s.txTopics = append(s.txTopics, topic)
	return int64(s.txCount), nil
}

type stubPgxTx struct {
	pgx.Tx
}

func TestPublishOrDeferCatalogDeltaTx(t *testing.T) {
	ctx := context.Background()

	// 1. Non-transactional bus (MemoryBus) defers publish to postCommit callback.
	memBus := bus.NewMemoryBus("test-defer")
	defer func() { _ = memBus.Close() }()
	gotEvents := 0
	unsub := memBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, _ bus.Event) {
		gotEvents++
	})
	defer unsub()

	postCommit, err := PublishOrDeferCatalogDeltaTx(ctx, &stubPgxTx{}, memBus, map[string]any{"library_id": 1})
	if err != nil {
		t.Fatalf("PublishOrDeferCatalogDeltaTx(MemoryBus): %v", err)
	}
	if gotEvents != 0 {
		t.Fatalf("MemoryBus should not publish before postCommit, got %d", gotEvents)
	}
	postCommit()
	if gotEvents != 1 {
		t.Fatalf("MemoryBus should publish on postCommit, got %d", gotEvents)
	}

	// 2. Transactional bus (implements TxEventPublisher) publishes inside tx and postCommit is a no-op.
	txSpy := &spyTxBus{Bus: memBus}
	gotEvents = 0
	postCommit2, err := PublishOrDeferCatalogDeltaTx(ctx, &stubPgxTx{}, txSpy, map[string]any{"library_id": 2})
	if err != nil {
		t.Fatalf("PublishOrDeferCatalogDeltaTx(TxEventPublisher): %v", err)
	}
	if txSpy.txCount != 1 || txSpy.txTopics[0] != bus.TopicCatalogDelta {
		t.Fatalf("expected 1 PublishTx on TopicCatalogDelta, got count=%d topics=%v", txSpy.txCount, txSpy.txTopics)
	}
	postCommit2()
	if gotEvents != 0 {
		t.Fatalf("postCommit should be no-op when published in tx, got %d direct publishes", gotEvents)
	}
}
