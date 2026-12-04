package library

import (
	"fmt"
	"testing"
	"time"
)

func TestBackgroundPreviewMetadataCacheLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	cache := newBackgroundPreviewMetadataCache(5 * time.Minute)
	if cache == nil {
		t.Fatal("expected non-nil cache for positive TTL")
	}
	key := backgroundPreviewCacheKey{
		itemID:       "movie-1",
		rootPath:     "/media/movie",
		relativePath: "All/Movie.mkv",
		sourceETag:   `"snapshot-v1"`,
	}
	want := BackgroundClipArtifact{Available: true, ETag: `"clip-v1"`, Size: 1024}

	if _, _, hit := cache.get(key, now); hit {
		t.Fatal("expected initial cache miss")
	}

	cache.put(key, want, true, now)
	got, found, hit := cache.get(key, now.Add(4*time.Minute))
	if !hit || !found || got != want {
		t.Fatalf("cache hit mismatch: got=%+v found=%v hit=%v", got, found, hit)
	}

	// Changing source ETag or path must miss automatically.
	changedKey := key
	changedKey.sourceETag = `"snapshot-v2"`
	if _, _, hit := cache.get(changedKey, now.Add(time.Minute)); hit {
		t.Fatal("expected cache miss after source ETag change")
	}

	// Negative entry (absent preview) must also cache cleanly.
	absentKey := backgroundPreviewCacheKey{itemID: "movie-2", rootPath: "/media/movie", relativePath: "All/Absent.mkv", sourceETag: `"s"`}
	cache.put(absentKey, BackgroundClipArtifact{}, false, now)
	if _, found, hit := cache.get(absentKey, now.Add(time.Minute)); !hit || found {
		t.Fatalf("expected negative cache hit: found=%v hit=%v", found, hit)
	}

	// TTL expiry must miss.
	if _, _, hit := cache.get(key, now.Add(5*time.Minute)); hit {
		t.Fatal("expected cache miss at TTL boundary")
	}

	// Explicit invalidation must evict all entries for the item.
	cache.put(key, want, true, now)
	cache.invalidateItem("movie-1")
	if _, _, hit := cache.get(key, now.Add(time.Second)); hit {
		t.Fatal("expected cache miss after invalidateItem")
	}
	if _, _, hit := cache.get(absentKey, now.Add(time.Second)); !hit {
		t.Fatal("invalidateItem must not evict unrelated items")
	}
}

func TestBackgroundPreviewMetadataCacheBoundedEviction(t *testing.T) {
	now := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	cache := newBackgroundPreviewMetadataCache(5 * time.Minute)
	cache.maxEntries = 16
	for i := 0; i < 40; i++ {
		cache.put(backgroundPreviewCacheKey{itemID: fmt.Sprintf("item-%d", i)}, BackgroundClipArtifact{Available: true}, true, now)
	}
	if len(cache.entries) > cache.maxEntries {
		t.Fatalf("cache exceeded maxEntries: len=%d max=%d", len(cache.entries), cache.maxEntries)
	}
}
