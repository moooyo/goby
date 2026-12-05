package library

import (
	"sync"
	"time"
)

const backgroundPreviewMetadataCacheMaxEntries = 4096

type backgroundPreviewCacheKey struct {
	itemID       string
	rootPath     string
	relativePath string
	sourceETag   string
}

type backgroundPreviewCacheEntry struct {
	artifact  BackgroundClipArtifact
	found     bool
	expiresAt time.Time
}

// backgroundPreviewMetadataCache holds short-lived sidecar descriptor lookups
// keyed by the item's indexed source snapshot so repeated BackgroundPreview
// metadata requests avoid cold network-storage directory and manifest reads.
// Every caller still authorizes against PostgreSQL before reading the cache.
type backgroundPreviewMetadataCache struct {
	mu         sync.RWMutex
	ttl        time.Duration
	maxEntries int
	entries    map[backgroundPreviewCacheKey]backgroundPreviewCacheEntry
}

func newBackgroundPreviewMetadataCache(ttl time.Duration) *backgroundPreviewMetadataCache {
	if ttl <= 0 {
		return nil
	}
	return &backgroundPreviewMetadataCache{
		ttl:        ttl,
		maxEntries: backgroundPreviewMetadataCacheMaxEntries,
		entries:    make(map[backgroundPreviewCacheKey]backgroundPreviewCacheEntry),
	}
}

func (c *backgroundPreviewMetadataCache) get(key backgroundPreviewCacheKey, now time.Time) (BackgroundClipArtifact, bool, bool) {
	if c == nil {
		return BackgroundClipArtifact{}, false, false
	}
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || !now.Before(entry.expiresAt) {
		return BackgroundClipArtifact{}, false, false
	}
	return entry.artifact, entry.found, true
}

func (c *backgroundPreviewMetadataCache) put(key backgroundPreviewCacheKey, artifact BackgroundClipArtifact, found bool, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.maxEntries {
		for existingKey, existing := range c.entries {
			if !now.Before(existing.expiresAt) {
				delete(c.entries, existingKey)
			}
		}
		if len(c.entries) >= c.maxEntries {
			// Drop half of the map to keep memory strictly bounded without O(N) sorting.
			removed := 0
			target := c.maxEntries / 2
			for existingKey := range c.entries {
				delete(c.entries, existingKey)
				removed++
				if removed >= target {
					break
				}
			}
		}
	}
	c.entries[key] = backgroundPreviewCacheEntry{
		artifact:  artifact,
		found:     found,
		expiresAt: now.Add(c.ttl),
	}
}

func (c *backgroundPreviewMetadataCache) invalidateItem(itemID string) {
	if c == nil || itemID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.entries {
		if key.itemID == itemID {
			delete(c.entries, key)
		}
	}
}

func (c *backgroundPreviewMetadataCache) invalidateRootPath(rootPath string) {
	if c == nil || rootPath == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.entries {
		if key.rootPath == rootPath {
			delete(c.entries, key)
		}
	}
}

func (c *backgroundPreviewMetadataCache) invalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.entries)
}

// WithBackgroundPreviewMetadataCache enables bounded in-memory caching of
// background preview descriptors keyed by indexed source snapshot.
func WithBackgroundPreviewMetadataCache(ttl time.Duration) Option {
	return func(options *storeOptions) error {
		if ttl < 0 {
			return ErrInvalidInput
		}
		options.backgroundPreviewCacheTTL = ttl
		return nil
	}
}
