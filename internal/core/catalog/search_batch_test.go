package catalog

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/moooyo/goby/internal/platform/search"
)

type orderedBatchEngine struct {
	*stubSearchEngine
	ops []string
}

func (e *orderedBatchEngine) UpsertBatch(_ context.Context, docs []search.Document, _ bool) error {
	ids := make([]int64, len(docs))
	for i, d := range docs {
		ids[i] = d.ItemID
	}
	e.ops = append(e.ops, fmt.Sprint("upsert", ids))
	return nil
}

func (e *orderedBatchEngine) DeleteLibrary(_ context.Context, id int64, _ bool) error {
	e.ops = append(e.ops, fmt.Sprintf("library%d", id))
	return nil
}

func (e *orderedBatchEngine) DeleteItems(_ context.Context, ids []int64, _ bool) error {
	e.ops = append(e.ops, fmt.Sprint("delete", ids))
	return nil
}

func TestSearchSyncerCapsDocumentsAcrossPagesAndRespectsBarriers(t *testing.T) {
	eng := &orderedBatchEngine{stubSearchEngine: &stubSearchEngine{indexDir: t.TempDir(), docCount: 1}}
	store := &stubSearchStore{activeLibs: []int64{1}, docsByID: make(map[int64]search.Document)}
	for id := int64(1); id <= 8; id++ {
		store.docsByID[id] = search.Document{ItemID: id, LibraryID: 1}
	}
	add := func(op int16, ids ...int64) {
		store.outbox = append(store.outbox, SearchOutboxEntry{TxID: 11, Seq: int64(len(store.outbox) + 1), LibraryID: 1, Op: op, ItemIDs: ids})
	}
	add(SearchOutboxOpUpsertItem, 1, 2, 3)
	add(SearchOutboxOpUpsertItem, 2, 3)
	add(SearchOutboxOpUpsertItem, 1)
	// Even at capacity, duplicate keys on the next outbox page must not
	// force an intermediate write. A library mutation must force one.
	add(SearchOutboxOpDeleteItem, 1)
	add(SearchOutboxOpDeleteLibrary)
	add(SearchOutboxOpUpsertItem, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	add(SearchOutboxOpDeleteItem, 7, 8, 9, 10, 11)
	add(SearchOutboxOpUpsertItem, 12)
	sy := NewSearchSyncer(store, eng, nil, SearchSyncerConfig{BatchSize: 3})
	sy.initialized = true
	sy.lastCursor = SearchOutboxCursor{TxID: 10, Seq: 1}
	applied, err := sy.CatchUp(t.Context())
	if err != nil || applied != len(store.outbox) || sy.LastSeq() != 8 || eng.commitCalls != 1 {
		t.Fatalf("applied=%d cursor=%v commits=%d err=%v", applied, sy.LastCursor(), eng.commitCalls, err)
	}
	want := []string{"upsert[2 3]", "delete[1]", "library1", "upsert[1 2 3]", "upsert[4 5 6]", "delete[7 8 9]", "delete[10 11 12]"}
	if !slices.Equal(eng.ops, want) {
		t.Fatalf("got %v, want %v", eng.ops, want)
	}
}
