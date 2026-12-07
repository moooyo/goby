package hlsruntime

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/media"
)

const (
	keyframeCacheMaxEntries = 256
	keyframeCacheMaxBytes   = 16 << 20
	keyframeCacheTTL        = 30 * time.Minute
)

// KeyframeCacheKey identifies a probed video keyframe index for one media
// source stamp and witnessed ffprobe binary.
type KeyframeCacheKey struct {
	ItemID           string
	SourceID         string
	SourceStamp      string
	VideoStreamIndex int
	DurationTicks    int64
	ToolPath         string
	ToolSize         int64
	ToolModUnixNano  int64
	ToolChangeTimeNs int64
}

type keyframeCacheEntry struct {
	key      KeyframeCacheKey
	ready    chan struct{}
	finished bool
	retired  bool
	keys     []int64
	err      error
	bytes    int
	used     time.Time
	expires  time.Time
	waiters  int
	cancel   context.CancelFunc
}

// KeyframeCache deduplicates and caches probed video keyframe timestamps across
// concurrent and repeat HLS timeline builds.
type KeyframeCache struct {
	mu      sync.Mutex
	entries map[KeyframeCacheKey]*keyframeCacheEntry
	bytes   int
}

// NewKeyframeCache creates an empty bounded KeyframeCache.
func NewKeyframeCache() *KeyframeCache {
	return &KeyframeCache{entries: make(map[KeyframeCacheKey]*keyframeCacheEntry)}
}

// KeyframeCacheKeyFor constructs a cache key if sourceStamp and ffprobe can be
// resolved to a regular executable.
func KeyframeCacheKeyFor(itemID, sourceID, sourceStamp string, videoStreamIndex int, durationTicks int64, ffprobe string) (KeyframeCacheKey, bool) {
	if sourceStamp == "" || ffprobe == "" {
		return KeyframeCacheKey{}, false
	}
	resolved, err := exec.LookPath(ffprobe)
	if err != nil || !filepath.IsAbs(resolved) {
		return KeyframeCacheKey{}, false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return KeyframeCacheKey{}, false
	}
	return KeyframeCacheKey{
		ItemID:           itemID,
		SourceID:         sourceID,
		SourceStamp:      sourceStamp,
		VideoStreamIndex: videoStreamIndex,
		DurationTicks:    durationTicks,
		ToolPath:         resolved,
		ToolSize:         info.Size(),
		ToolModUnixNano:  info.ModTime().UnixNano(),
		ToolChangeTimeNs: media.FileChangeTime(info),
	}, true
}

// GetOrProbe returns cached keyframe ticks for key, joins an active probe, or
// runs probe once under runtimeCtx.
func (c *KeyframeCache) GetOrProbe(ctx, runtimeCtx context.Context, key KeyframeCacheKey, probe func(context.Context) ([]int64, error)) ([]int64, error) {
	for {
		now := time.Now()
		c.mu.Lock()
		if entry := c.entries[key]; entry != nil {
			if entry.retired {
				if entry.finished {
					c.removeLocked(entry)
				}
				// Wait for or bypass a retired entry rather than joining it.
				c.mu.Unlock()
				return probe(ctx)
			}
			if !entry.finished {
				entry.waiters++
				c.mu.Unlock()
				return c.waitForEntry(ctx, entry)
			}
			if now.Before(entry.expires) {
				entry.used = now
				copied := append([]int64(nil), entry.keys...)
				c.mu.Unlock()
				return copied, nil
			}
			c.removeLocked(entry)
		}
		c.pruneExpiredLocked(now)
		for len(c.entries) >= keyframeCacheMaxEntries {
			if !c.evictOldestFinishedLocked() {
				break
			}
		}
		if len(c.entries) >= keyframeCacheMaxEntries {
			c.mu.Unlock()
			return probe(ctx)
		}
		baseCtx := runtimeCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		workCtx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		entry := &keyframeCacheEntry{
			key:     key,
			ready:   make(chan struct{}),
			used:    now,
			waiters: 1,
			cancel:  cancel,
		}
		c.entries[key] = entry
		c.mu.Unlock()

		go func() {
			keys, err := probe(workCtx)
			cancel()
			c.finishEntry(entry, keys, err)
		}()

		return c.waitForEntry(ctx, entry)
	}
}

func (c *KeyframeCache) waitForEntry(ctx context.Context, entry *keyframeCacheEntry) ([]int64, error) {
	select {
	case <-entry.ready:
		c.mu.Lock()
		entry.waiters--
		err := entry.err
		var copied []int64
		if err == nil && !entry.retired {
			entry.used = time.Now()
			copied = append([]int64(nil), entry.keys...)
		} else if err == nil {
			err = context.Canceled
		}
		c.mu.Unlock()
		return copied, err
	case <-ctx.Done():
		c.mu.Lock()
		entry.waiters--
		if entry.waiters <= 0 && !entry.finished && entry.cancel != nil {
			entry.cancel()
		}
		c.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *KeyframeCache) finishEntry(entry *keyframeCacheEntry, keys []int64, err error) {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.cancel = nil
	if err != nil || len(keys) == 0 || entry.retired {
		entry.finished = true
		entry.err = err
		if c.entries[entry.key] == entry {
			delete(c.entries, entry.key)
		}
		close(entry.ready)
		return
	}
	charge := len(keys)*8 + 128
	if charge > keyframeCacheMaxBytes {
		entry.finished = true
		entry.keys = append([]int64(nil), keys...)
		if c.entries[entry.key] == entry {
			delete(c.entries, entry.key)
		}
		close(entry.ready)
		return
	}
	c.pruneExpiredLocked(now)
	for c.bytes+charge > keyframeCacheMaxBytes {
		if !c.evictOldestFinishedExceptLocked(entry) {
			break
		}
	}
	entry.keys = append([]int64(nil), keys...)
	entry.finished = true
	if c.bytes+charge <= keyframeCacheMaxBytes && c.entries[entry.key] == entry {
		entry.bytes = charge
		entry.used = now
		entry.expires = now.Add(keyframeCacheTTL)
		c.bytes += charge
	} else if c.entries[entry.key] == entry {
		delete(c.entries, entry.key)
	}
	close(entry.ready)
}

// RetireSource invalidates cached keyframe entries and cancels in-flight probes
// matching itemID (and sourceID when non-empty).
func (c *KeyframeCache) RetireSource(itemID, sourceID string) {
	if c == nil || itemID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries {
		if entry.key.ItemID != itemID || (sourceID != "" && entry.key.SourceID != sourceID) {
			continue
		}
		entry.retired = true
		if entry.finished {
			c.removeLocked(entry)
		} else if entry.cancel != nil {
			entry.cancel()
		}
	}
}

func (c *KeyframeCache) removeLocked(entry *keyframeCacheEntry) {
	if cur, ok := c.entries[entry.key]; ok && cur == entry {
		delete(c.entries, entry.key)
		c.bytes -= entry.bytes
		entry.bytes = 0
	}
}

func (c *KeyframeCache) pruneExpiredLocked(now time.Time) {
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.removeLocked(entry)
		}
	}
}

func (c *KeyframeCache) evictOldestFinishedLocked() bool {
	return c.evictOldestFinishedExceptLocked(nil)
}

func (c *KeyframeCache) evictOldestFinishedExceptLocked(except *keyframeCacheEntry) bool {
	var victim *keyframeCacheEntry
	for _, entry := range c.entries {
		if !entry.finished || entry == except {
			continue
		}
		if victim == nil || entry.used.Before(victim.used) {
			victim = entry
		}
	}
	if victim == nil {
		return false
	}
	c.removeLocked(victim)
	return true
}
