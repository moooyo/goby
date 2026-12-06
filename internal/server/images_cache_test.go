package server

import (
	"fmt"
	"sync"
	"testing"

	"github.com/moooyo/goby/internal/artwork"
)

func newImageCache() *imageCache {
	return newImageCacheWithDisk(nil)
}

func imageETag(tag string, options artwork.Options) string {
	etag, _ := imageETagForKey(tag, imageVariantKey(tag, options), options)
	return etag
}

func TestImageCacheBoundsCapacityAndRetainsRecentlyUsedEntries(t *testing.T) {
	cache := newImageCache()
	for index := range imageCacheEntries {
		cache.put(cachedImage{key: fmt.Sprint(index), data: []byte{byte(index)}})
	}
	if _, found := cache.get("0"); !found {
		t.Fatal("initial cache entry is missing")
	}
	cache.put(cachedImage{key: "new", data: []byte{1}})
	if _, found := cache.get("0"); !found {
		t.Error("recently accessed entry was evicted")
	}
	if _, found := cache.get("1"); found {
		t.Error("least recently used entry survived the entry limit")
	}
	cache.put(cachedImage{key: "too-large", data: make([]byte, 1, (8<<20)+1)})
	if _, found := cache.get("too-large"); found {
		t.Error("large backing allocation bypassed the per-entry limit")
	}
	cache = newImageCache()
	maxLarge := imageCacheBytes / imageCacheMaxEntryBytes
	for index := range maxLarge + 1 {
		cache.put(cachedImage{key: fmt.Sprint(index), data: make([]byte, 1, imageCacheMaxEntryBytes)})
	}
	if cache.bytes != imageCacheBytes || len(cache.entries) != maxLarge {
		t.Fatalf("backing allocations are not bounded: bytes=%d, entries=%d", cache.bytes, len(cache.entries))
	}
	if _, found := cache.get("0"); found {
		t.Error("oldest backing allocation was not evicted")
	}
	cache.put(cachedImage{key: fmt.Sprint(maxLarge), data: []byte{3}})
	if cache.bytes != (maxLarge-1)*imageCacheMaxEntryBytes+1 {
		t.Error("replacement did not release the prior entry's accounted capacity")
	}
}

func TestImageDiskCachePersistsAndReloadsVariants(t *testing.T) {
	dir := t.TempDir()
	disk := newImageDiskCache(dir)
	if disk == nil {
		t.Fatal("newImageDiskCache returned nil for writable temp directory")
	}
	cache := newImageCacheWithDisk(disk)
	entry := cachedImage{
		key:         "tag-abc/w440",
		contentType: "image/jpeg",
		etag:        `"etag-123"`,
		data:        []byte{0xff, 0xd8, 0xff, 0xe0, 1, 2, 3, 4},
	}
	cache.put(entry)
	// A fresh memory cache backed by the same disk directory must serve the persisted variant.
	reopened := newImageCacheWithDisk(newImageDiskCache(dir))
	got, found := reopened.get(entry.key)
	if !found {
		t.Fatal("persisted image variant was not reloaded from disk cache")
	}
	if got.contentType != entry.contentType || got.etag != entry.etag || string(got.data) != string(entry.data) {
		t.Fatalf("reloaded variant mismatch: got=%+v want=%+v", got, entry)
	}
}

func TestImageCacheSupportsConcurrentReadersAndWriters(t *testing.T) {
	cache := newImageCache()
	var tasks sync.WaitGroup
	for worker := range 8 {
		tasks.Go(func() {
			for iteration := range 400 {
				key := fmt.Sprint((iteration + worker) % 300)
				cache.put(cachedImage{key: key, data: []byte{1, 2, 3}})
				if value, found := cache.get(key); found && (value.key != key || len(value.data) != 3) {
					t.Error("concurrent lookup returned a different entry")
				}
			}
		})
	}
	tasks.Wait()
	if cache.bytes > imageCacheBytes || len(cache.entries) > imageCacheEntries {
		t.Error("concurrent insertion exceeded the cache budget")
	}
}

func TestImageValidatorsDistinguishRequestVariants(t *testing.T) {
	const tag = "source-content-tag"
	plain := imageETag(tag, artwork.Options{})
	width := imageETag(tag, artwork.Options{Width: 64})
	maximum := imageETag(tag, artwork.Options{MaxWidth: 64})
	if plain != `"source-content-tag"` || plain == width || width == maximum {
		t.Fatal("image validators do not distinguish request variants")
	}
	for _, header := range []string{plain, "W/" + plain, `"other", W/` + plain, "*"} {
		if !matchesImageETag(header, plain) {
			t.Errorf("valid conditional header did not match: %s", header)
		}
	}
	for _, header := range []string{"", tag, width, `"other"`, "w/" + plain} {
		if matchesImageETag(header, plain) {
			t.Errorf("unrelated or invalid validator matched: %s", header)
		}
	}
}
