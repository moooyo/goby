package library

import (
	"fmt"
	"testing"
)

func TestMediaSourceRootHintCacheBoundsAndInvalidation(t *testing.T) {
	var cache mediaSourceRootHintCache
	hint := mediaSourceRootHint{
		root:            libraryRoot{id: "root-1", libraryID: "lib-1", path: "/media/movies", allowedPath: "/media", relativePath: "movies"},
		bindingRevision: 3,
	}
	cache.put("item-1", hint)
	got, ok := cache.get("item-1")
	if !ok || got != hint {
		t.Fatalf("cache.get(item-1) = (%+v, %t), want (%+v, true)", got, ok, hint)
	}
	cache.delete("item-1")
	if _, ok := cache.get("item-1"); ok {
		t.Fatal("deleted item still present in root hint cache")
	}
	for index := range maxCachedMediaSourceRootHints + 10 {
		cache.put(fmt.Sprintf("item-%d", index), hint)
	}
	if got := cache.len(); got != maxCachedMediaSourceRootHints {
		t.Fatalf("root hint cache size = %d, want exact cap %d (no cliff eviction)", got, maxCachedMediaSourceRootHints)
	}
	cache.clear()
	if got := cache.len(); got != 0 {
		t.Fatalf("cleared cache still has %d entries", got)
	}
}
