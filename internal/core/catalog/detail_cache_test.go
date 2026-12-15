package catalog

import (
	"testing"
	"time"
)

func TestFlatDetailCacheTTLDeepCopyAndInvalidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	cache := newDetailCacheWithOptions(64, 60*time.Second, func() time.Time { return now })

	cache.Set(&ItemDetail{
		ItemSummary: ItemSummary{ID: 101, LibraryID: 1, Title: "Dune", Tags: []string{"sci-fi"}},
		Overview:    "Arrakis",
		Tags:        []string{"sci-fi"},
	})
	if cache.Len() != 1 || cache.EstimatedBytes() <= 0 {
		t.Fatalf("cache stats after Set: len=%d bytes=%d", cache.Len(), cache.EstimatedBytes())
	}

	// Mutating returned copy must not corrupt cached entry.
	got, ok := cache.Get(101)
	if !ok || got.Title != "Dune" {
		t.Fatalf("Get(101) = (%+v, %v)", got, ok)
	}
	got.Title = "MUTATED"
	got.Tags[0] = "MUTATED"
	got2, ok := cache.Get(101)
	if !ok || got2.Title != "Dune" || got2.Tags[0] != "sci-fi" {
		t.Fatalf("cache isolation broken: %+v", got2)
	}

	// TTL expiry drops entry cleanly.
	now = now.Add(61 * time.Second)
	if _, ok := cache.Get(101); ok {
		t.Fatal("expected entry to expire after TTL")
	}

	// Synchronous library invalidation clears only target library.
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 1, LibraryID: 10, Title: "A"}})
	cache.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 2, LibraryID: 20, Title: "B"}})
	cache.InvalidateLibrary(10)
	if _, ok := cache.Get(1); ok {
		t.Fatal("expected library 10 item to be invalidated")
	}
	if _, ok := cache.Get(2); !ok {
		t.Fatal("expected library 20 item to remain cached")
	}
}
