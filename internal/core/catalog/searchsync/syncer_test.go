package searchsync

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

type stubStore struct {
	docs []search.Document
	now  time.Time
}

func (s *stubStore) SearchServerNow(context.Context) (time.Time, error) { return s.now, nil }
func (s *stubStore) FetchSearchItemIDsUpdatedSince(context.Context, time.Time, int) ([]int64, []int64, time.Time, error) {
	return nil, nil, s.now, nil
}
func (s *stubStore) FetchSearchDocsByItemIDs(_ context.Context, ids []int64) ([]search.Document, []int64, error) {
	var docs []search.Document
	var missing []int64
	for _, id := range ids {
		found := false
		for _, d := range s.docs {
			if d.ItemID == id {
				docs = append(docs, d)
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, id)
		}
	}
	return docs, missing, nil
}
func (s *stubStore) FetchSearchDocsPage(_ context.Context, _ int64, afterID int64, limit int) ([]search.Document, int64, error) {
	var out []search.Document
	maxID := afterID
	for _, d := range s.docs {
		if d.ItemID > afterID {
			out = append(out, d)
			if d.ItemID > maxID {
				maxID = d.ItemID
			}
			if len(out) >= limit {
				break
			}
		}
	}
	return out, maxID, nil
}
func (s *stubStore) ListActiveSearchLibraryIDs(context.Context) ([]int64, error) {
	return []int64{1}, nil
}

func TestSyncerRebuildAndDeltaEviction(t *testing.T) {
	ctx := context.Background()
	eng := search.NewClient(search.Config{})
	if err := eng.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close(ctx) }()

	store := &stubStore{
		now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		docs: []search.Document{
			{ItemID: 1, LibraryID: 1, Kind: "movie", Title: "Arrival"},
			{ItemID: 2, LibraryID: 1, Kind: "movie", Title: "Blade Runner"},
		},
	}
	sy := NewSyncer(store, eng, Config{BatchSize: 16})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("initial Sync: %v", err)
	}
	if !sy.Status().SearchReady || sy.LastSeq() != 1 {
		t.Fatalf("unexpected syncer status after rebuild: %+v seq=%d", sy.Status(), sy.LastSeq())
	}

	sy.EnqueueDelta(Delta{LibraryID: 1, DeletedItemIDs: []int64{2}})
	if err := sy.Sync(ctx); err != nil {
		t.Fatalf("delta delete Sync: %v", err)
	}
	ids, err := eng.Search(ctx, search.SearchQuery{Q: "Arrival", Access: search.AccessFilter{AllLibraries: true}, Limit: 10})
	if err != nil || !slices.Equal(ids, []int64{1}) {
		t.Fatalf("Search(Arrival) = (%v, %v), want [1]", ids, err)
	}
	ids, err = eng.Search(ctx, search.SearchQuery{Q: "Blade", Access: search.AccessFilter{AllLibraries: true}, Limit: 10})
	if err != nil || len(ids) != 0 {
		t.Fatalf("Search(Blade) after delete = (%v, %v), want []", ids, err)
	}
}
