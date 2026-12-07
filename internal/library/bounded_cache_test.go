package library

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestBoundedCacheNoCliffEvictionAndSecondChance(t *testing.T) {
	var c boundedCache[string, int]
	const limit = 8

	for i := range limit {
		c.put(limit, fmt.Sprintf("k%d", i), i)
	}
	if got := c.len(); got != limit {
		t.Fatalf("len after fill = %d, want %d", got, limit)
	}

	// Touch k0 and k1 so they get a Clock second chance.
	if v, ok := c.get("k0"); !ok || v != 0 {
		t.Fatalf("get(k0) = (%d, %v), want (0, true)", v, ok)
	}
	if v, ok := c.get("k1"); !ok || v != 1 {
		t.Fatalf("get(k1) = (%d, %v), want (1, true)", v, ok)
	}

	// Insert 2 new keys; k2 and k3 (unvisited) should be evicted while k0 and k1 survive.
	c.put(limit, "k8", 8)
	c.put(limit, "k9", 9)

	if got := c.len(); got != limit {
		t.Fatalf("len after eviction = %d, want exact cap %d (no cliff clear)", got, limit)
	}
	if _, ok := c.get("k0"); !ok {
		t.Fatal("hot key k0 should survive single-step Clock eviction")
	}
	if _, ok := c.get("k1"); !ok {
		t.Fatal("hot key k1 should survive single-step Clock eviction")
	}
	if _, ok := c.get("k2"); ok {
		t.Fatal("cold key k2 should have been evicted")
	}
	if _, ok := c.get("k3"); ok {
		t.Fatal("cold key k3 should have been evicted")
	}
}

func TestBoundedCacheDeleteReinsertUpdateAndDeleteFunc(t *testing.T) {
	var c boundedCache[string, int]
	const limit = 4

	c.put(limit, "a", 1)
	c.put(limit, "b", 2)
	c.delete("a")
	if _, ok := c.get("a"); ok {
		t.Fatal("deleted key a still present")
	}
	// Reinsert a and fill past capacity; reinserted a must not be evicted prematurely
	// by any stale slot reference.
	c.put(limit, "a", 10)
	c.put(limit, "c", 3)
	c.put(limit, "d", 4)
	if got := c.len(); got != limit {
		t.Fatalf("len = %d, want %d", got, limit)
	}
	// Update existing key in place.
	c.put(limit, "a", 100)
	if v, ok := c.get("a"); !ok || v != 100 {
		t.Fatalf("updated get(a) = (%d, %v), want (100, true)", v, ok)
	}
	if got := c.len(); got != limit {
		t.Fatalf("len after update = %d, want %d", got, limit)
	}

	c.deleteFunc(func(_ string, v int) bool { return v%2 == 0 })
	if _, ok := c.get("a"); ok {
		t.Fatal("deleteFunc did not remove even key a")
	}
	if _, ok := c.get("b"); ok {
		t.Fatal("deleteFunc did not remove even key b")
	}
	if v, ok := c.get("c"); !ok || v != 3 {
		t.Fatalf("deleteFunc removed odd key c: (%d, %v)", v, ok)
	}

	c.clear()
	if got := c.len(); got != 0 {
		t.Fatalf("len after clear = %d, want 0", got)
	}
}

func TestBoundedCacheConcurrentSafety(t *testing.T) {
	var c boundedCache[int, int]
	const limit = 64

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 500 {
				k := (id*131 + i) % 128
				c.put(limit, k, i)
				_, _ = c.get(k)
				if i%17 == 0 {
					c.delete(k)
				}
			}
		}(g)
	}
	wg.Wait()
	if got := c.len(); got > limit {
		t.Fatalf("concurrent cache len = %d > limit %d", got, limit)
	}
}

func TestDirectAndTimeUpdateCachesNoCliffEviction(t *testing.T) {
	var snapCache directMediaSnapshotCache
	for i := range directMediaSnapshotCacheLimit + 25 {
		snapCache.put(fmt.Sprintf("item-%d", i), directMediaSnapshotEntry{fileIdentity: fmt.Sprintf("fid-%d", i)})
	}
	if got := snapCache.cache.len(); got != directMediaSnapshotCacheLimit {
		t.Fatalf("directMediaSnapshotCache len = %d, want %d", got, directMediaSnapshotCacheLimit)
	}
	snapCache.clear()
	if got := snapCache.cache.len(); got != 0 {
		t.Fatalf("cleared directMediaSnapshotCache len = %d, want 0", got)
	}

	var playHot directPlayHotCache
	for i := range directPlayHotCacheLimit + 25 {
		playHot.put(directPlayHotKey{itemID: fmt.Sprintf("item-%d", i)}, &directPlayHotEntry{authEpoch: int64(i)})
	}
	if got := playHot.cache.len(); got != directPlayHotCacheLimit {
		t.Fatalf("directPlayHotCache len = %d, want %d", got, directPlayHotCacheLimit)
	}
	playHot.clear()
	if got := playHot.cache.len(); got != 0 {
		t.Fatalf("cleared directPlayHotCache len = %d, want 0", got)
	}

	var timeHot timeUpdateHotCache
	for i := range timeUpdateHotCacheLimit + 25 {
		timeHot.put(timeUpdateHotKey{playSessionID: fmt.Sprintf("play-%d", i)}, &timeUpdateHotEntry{authEpoch: int64(i)})
	}
	if got := timeHot.cache.len(); got != timeUpdateHotCacheLimit {
		t.Fatalf("timeUpdateHotCache len = %d, want %d", got, timeUpdateHotCacheLimit)
	}
	timeHot.clear()
	if got := timeHot.cache.len(); got != 0 {
		t.Fatalf("cleared timeUpdateHotCache len = %d, want 0", got)
	}
}

func TestCollagePixelCacheStoreScopedAndClear(t *testing.T) {
	ctx := context.Background()
	var cache collagePixelCache

	res1, err := cache.render(ctx, "tag-empty-1", nil)
	if err != nil || len(res1.Bytes) == 0 {
		t.Fatalf("render(tag-empty-1) = (%d bytes, %v)", len(res1.Bytes), err)
	}
	cache.mu.Lock()
	count := len(cache.entries)
	cache.mu.Unlock()
	if count != 1 {
		t.Fatalf("collage cache entries = %d, want 1", count)
	}

	cache.clear()
	cache.mu.Lock()
	count = len(cache.entries)
	bytesUsed := cache.bytes
	cache.mu.Unlock()
	if count != 0 || bytesUsed != 0 {
		t.Fatalf("cleared collage cache = (%d entries, %d bytes), want (0, 0)", count, bytesUsed)
	}

	// Nil receiver must work without panicking or global state.
	var nilCache *collagePixelCache
	res2, err := nilCache.render(ctx, "tag-nil", nil)
	if err != nil || len(res2.Bytes) == 0 {
		t.Fatalf("nil collagePixelCache.render = (%d bytes, %v)", len(res2.Bytes), err)
	}
}

func TestMusicCatalogCacheBoundsAndClose(t *testing.T) {
	var cache musicCatalogCache

	validSnap := &musicCatalogSnapshot{
		catalogEpoch: 10,
		musicItems: map[string]musicCatalogItem{
			"a1": {id: "a1", itemType: "Audio", lowerSortName: "song"},
		},
	}
	cache.put(validSnap)
	if got := cache.get(10); got != validSnap {
		t.Fatalf("get(10) = %v, want stored snapshot", got)
	}
	if got := cache.get(11); got != nil {
		t.Fatalf("get(11) = %v, want nil on epoch mismatch", got)
	}

	// Oversized snapshot by byte bound must be rejected cleanly.
	oversized := &musicCatalogSnapshot{
		catalogEpoch: 12,
		approxBytes:  musicCatalogSnapshotMaxBytes + 1,
		musicItems: map[string]musicCatalogItem{
			"big": {id: "big", lowerSortName: strings.Repeat("x", 1024)},
		},
	}
	cache.put(oversized)
	if got := cache.get(12); got != nil {
		t.Fatal("oversized musicCatalogSnapshot must not be cached")
	}

	// invalidateBefore clears stale epochs.
	cache.invalidateBefore(11)
	if got := cache.get(10); got != nil {
		t.Fatal("invalidateBefore(11) did not clear epoch 10 snapshot")
	}

	cache.put(validSnap)
	cache.Close()
	if got := cache.get(10); got != nil {
		t.Fatal("Close() did not clear cached musicCatalogSnapshot")
	}
	// Post-Close puts must be ignored.
	cache.put(&musicCatalogSnapshot{
		catalogEpoch: 20,
		musicItems:   map[string]musicCatalogItem{"a2": {id: "a2"}},
	})
	if got := cache.get(20); got != nil {
		t.Fatal("put() after Close() must not repopulate musicCatalogCache")
	}
}
