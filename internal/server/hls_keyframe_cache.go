package server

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
	hlsKeyframeCacheMaxEntries = 256
	hlsKeyframeCacheMaxBytes   = 16 << 20
	hlsKeyframeCacheTTL        = 30 * time.Minute
)

type hlsKeyframeCacheKey struct {
	itemID           string
	sourceID         string
	sourceStamp      string
	videoStreamIndex int
	durationTicks    int64
	toolPath         string
	toolSize         int64
	toolModUnixNano  int64
	toolChangeTimeNs int64
}

type hlsKeyframeCacheEntry struct {
	key      hlsKeyframeCacheKey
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

type hlsKeyframeCache struct {
	mu      sync.Mutex
	entries map[hlsKeyframeCacheKey]*hlsKeyframeCacheEntry
	bytes   int
}

func newHLSKeyframeCache() *hlsKeyframeCache {
	return &hlsKeyframeCache{entries: make(map[hlsKeyframeCacheKey]*hlsKeyframeCacheEntry)}
}

func hlsKeyframeCacheKeyFor(session *hlsSession, ffprobe string) (hlsKeyframeCacheKey, bool) {
	if session == nil || session.key.stamp == "" || ffprobe == "" {
		return hlsKeyframeCacheKey{}, false
	}
	resolved, err := exec.LookPath(ffprobe)
	if err != nil || !filepath.IsAbs(resolved) {
		return hlsKeyframeCacheKey{}, false
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() {
		return hlsKeyframeCacheKey{}, false
	}
	return hlsKeyframeCacheKey{
		itemID:           session.key.scope.ItemID,
		sourceID:         session.key.scope.SourceID,
		sourceStamp:      session.key.stamp,
		videoStreamIndex: session.key.plan.VideoStreamIndex,
		durationTicks:    session.key.plan.DurationTicks,
		toolPath:         resolved,
		toolSize:         info.Size(),
		toolModUnixNano:  info.ModTime().UnixNano(),
		toolChangeTimeNs: media.FileChangeTime(info),
	}, true
}

func (c *hlsKeyframeCache) getOrProbe(ctx, runtimeCtx context.Context, key hlsKeyframeCacheKey, probe func(context.Context) ([]int64, error)) ([]int64, error) {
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
		for len(c.entries) >= hlsKeyframeCacheMaxEntries {
			if !c.evictOldestFinishedLocked() {
				break
			}
		}
		if len(c.entries) >= hlsKeyframeCacheMaxEntries {
			c.mu.Unlock()
			return probe(ctx)
		}
		baseCtx := runtimeCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		workCtx, cancel := context.WithTimeout(baseCtx, 2*time.Minute)
		entry := &hlsKeyframeCacheEntry{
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

func (c *hlsKeyframeCache) waitForEntry(ctx context.Context, entry *hlsKeyframeCacheEntry) ([]int64, error) {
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

func (c *hlsKeyframeCache) finishEntry(entry *hlsKeyframeCacheEntry, keys []int64, err error) {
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
	if charge > hlsKeyframeCacheMaxBytes {
		entry.finished = true
		entry.keys = append([]int64(nil), keys...)
		if c.entries[entry.key] == entry {
			delete(c.entries, entry.key)
		}
		close(entry.ready)
		return
	}
	c.pruneExpiredLocked(now)
	for c.bytes+charge > hlsKeyframeCacheMaxBytes {
		if !c.evictOldestFinishedExceptLocked(entry) {
			break
		}
	}
	entry.keys = append([]int64(nil), keys...)
	entry.finished = true
	if c.bytes+charge <= hlsKeyframeCacheMaxBytes && c.entries[entry.key] == entry {
		entry.bytes = charge
		entry.used = now
		entry.expires = now.Add(hlsKeyframeCacheTTL)
		c.bytes += charge
	} else if c.entries[entry.key] == entry {
		delete(c.entries, entry.key)
	}
	close(entry.ready)
}

func (c *hlsKeyframeCache) retireSource(itemID, sourceID string) {
	if c == nil || itemID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.entries {
		if entry.key.itemID != itemID || (sourceID != "" && entry.key.sourceID != sourceID) {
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

func (c *hlsKeyframeCache) removeLocked(entry *hlsKeyframeCacheEntry) {
	if cur, ok := c.entries[entry.key]; ok && cur == entry {
		delete(c.entries, entry.key)
		c.bytes -= entry.bytes
		entry.bytes = 0
	}
}

func (c *hlsKeyframeCache) pruneExpiredLocked(now time.Time) {
	for _, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			c.removeLocked(entry)
		}
	}
}

func (c *hlsKeyframeCache) evictOldestFinishedLocked() bool {
	return c.evictOldestFinishedExceptLocked(nil)
}

func (c *hlsKeyframeCache) evictOldestFinishedExceptLocked(except *hlsKeyframeCacheEntry) bool {
	var victim *hlsKeyframeCacheEntry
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
