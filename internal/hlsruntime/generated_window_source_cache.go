package hlsruntime

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	generatedWindowSourceCacheMaxEntries    = 64
	generatedWindowSourceCacheMaxSlotRanges = 256
	generatedWindowSourceCacheTTL           = 30 * time.Minute
)

// GeneratedWindowSourceCacheKey identifies immutable generated-window source
// graph evidence for a witnessed regular media file and ffprobe binary.
type GeneratedWindowSourceCacheKey struct {
	SourceIdentity   string
	VideoStreamIndex int
	SegmentSeconds   int
	FrameRateBits    uint64
	DurationTicks    int64
	FormatStartTicks int64
	SegmentType      string
	ToolPath         string
	ToolSize         int64
	ToolModUnixNano  int64
	ToolChangeTimeNs int64
}

// GeneratedWindowSourceEvidence captures verified immutable source endpoint,
// timeline, and boundary range measurements for a generated-window graph.
type GeneratedWindowSourceEvidence struct {
	Endpoint  transcode.GeneratedSourceEndpointCertificate
	Timeline  transcode.Timeline
	ZeroRange transcode.GeneratedSourceRange
	TailRange transcode.GeneratedSourceRange
}

type generatedWindowSourceCacheEntry struct {
	key        GeneratedWindowSourceCacheKey
	ready      chan struct{}
	finished   bool
	evidence   GeneratedWindowSourceEvidence
	slotRanges map[int]transcode.GeneratedSourceRange
	err        error
	used       time.Time
	expires    time.Time
}

// GeneratedWindowSourceCache deduplicates and caches verified immutable
// generated-window source graph evidence across registrations. Leaders run
// synchronously on their own authorized FD so no playback-owned descriptor
// escapes its owner lifetime. Every cache hit still re-checks the live FD
// against Endpoint.SourceIdentity before serving.
type GeneratedWindowSourceCache struct {
	mu      sync.Mutex
	entries map[GeneratedWindowSourceCacheKey]*generatedWindowSourceCacheEntry
	now     func() time.Time
	ttl     time.Duration
}

// NewGeneratedWindowSourceCache creates an empty bounded GeneratedWindowSourceCache.
func NewGeneratedWindowSourceCache() *GeneratedWindowSourceCache {
	return &GeneratedWindowSourceCache{
		entries: make(map[GeneratedWindowSourceCacheKey]*generatedWindowSourceCacheEntry),
		now:     time.Now,
		ttl:     generatedWindowSourceCacheTTL,
	}
}

// GeneratedWindowSourceCacheKeyFor computes a cache key for input, plan,
// sourceInfo, and ffprobe when both the file and executable can be witnessed.
func GeneratedWindowSourceCacheKeyFor(input *os.File, plan transcode.Plan, sourceInfo media.Info, ffprobe string) (GeneratedWindowSourceCacheKey, bool) {
	if input == nil || !sourceInfo.FormatStartKnown || ffprobe == "" {
		return GeneratedWindowSourceCacheKey{}, false
	}
	stat, err := input.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 {
		return GeneratedWindowSourceCacheKey{}, false
	}
	sourceIdentity, err := media.VideoSeekSourceIdentity(stat)
	if err != nil {
		return GeneratedWindowSourceCacheKey{}, false
	}
	resolved, err := exec.LookPath(ffprobe)
	if err != nil || !filepath.IsAbs(resolved) {
		return GeneratedWindowSourceCacheKey{}, false
	}
	toolInfo, err := os.Stat(resolved)
	if err != nil || !toolInfo.Mode().IsRegular() {
		return GeneratedWindowSourceCacheKey{}, false
	}
	return GeneratedWindowSourceCacheKey{
		SourceIdentity:   sourceIdentity,
		VideoStreamIndex: plan.VideoStreamIndex,
		SegmentSeconds:   plan.SegmentSeconds,
		FrameRateBits:    math.Float64bits(plan.FrameRate),
		DurationTicks:    plan.DurationTicks,
		FormatStartTicks: sourceInfo.FormatStartTicks,
		SegmentType:      plan.HLS.SegmentType,
		ToolPath:         resolved,
		ToolSize:         toolInfo.Size(),
		ToolModUnixNano:  toolInfo.ModTime().UnixNano(),
		ToolChangeTimeNs: media.FileChangeTime(toolInfo),
	}, true
}

func (c *GeneratedWindowSourceCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *GeneratedWindowSourceCache) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return generatedWindowSourceCacheTTL
}

func cloneGeneratedWindowTimeline(src transcode.Timeline) transcode.Timeline {
	cloned := src
	if len(src.Segments) > 0 {
		cloned.Segments = append([]transcode.TimelineSegment(nil), src.Segments...)
	}
	return cloned
}

func cloneGeneratedWindowSourceEvidence(src GeneratedWindowSourceEvidence) GeneratedWindowSourceEvidence {
	src.Timeline = cloneGeneratedWindowTimeline(src.Timeline)
	return src
}

// GetOrProbe returns cached source evidence for key, coalesces onto an active
// leader, or runs probe synchronously on the caller's own FD.
func (c *GeneratedWindowSourceCache) GetOrProbe(ctx context.Context, key GeneratedWindowSourceCacheKey, probe func(context.Context) (GeneratedWindowSourceEvidence, error)) (GeneratedWindowSourceEvidence, error) {
	var empty GeneratedWindowSourceEvidence
	for {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		now := c.currentTime()
		c.mu.Lock()
		if entry := c.entries[key]; entry != nil {
			if !entry.finished {
				ready := entry.ready
				c.mu.Unlock()
				select {
				case <-ready:
				case <-ctx.Done():
					return empty, ctx.Err()
				}
				c.mu.Lock()
				err := entry.err
				var evidence GeneratedWindowSourceEvidence
				if err == nil {
					entry.used = c.currentTime()
					evidence = cloneGeneratedWindowSourceEvidence(entry.evidence)
				}
				c.mu.Unlock()
				if err == nil {
					return evidence, nil
				}
				// If the leader was cancelled while this peer is still active,
				// retry cleanly so this caller can lead on its own owned FD.
				if (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && ctx.Err() == nil {
					continue
				}
				return empty, err
			}
			if now.Before(entry.expires) {
				entry.used = now
				evidence := cloneGeneratedWindowSourceEvidence(entry.evidence)
				c.mu.Unlock()
				return evidence, nil
			}
			delete(c.entries, key)
		}
		c.pruneExpiredLocked(now)
		for len(c.entries) >= generatedWindowSourceCacheMaxEntries {
			if !c.evictOldestFinishedLocked() {
				break
			}
		}
		if len(c.entries) >= generatedWindowSourceCacheMaxEntries {
			c.mu.Unlock()
			return probe(ctx)
		}
		entry := &generatedWindowSourceCacheEntry{
			key:   key,
			ready: make(chan struct{}),
			used:  now,
		}
		c.entries[key] = entry
		c.mu.Unlock()

		evidence, err := probe(ctx)
		c.finishEntry(entry, evidence, err)
		if err != nil {
			return empty, err
		}
		return cloneGeneratedWindowSourceEvidence(evidence), nil
	}
}

func (c *GeneratedWindowSourceCache) finishEntry(entry *generatedWindowSourceCacheEntry, evidence GeneratedWindowSourceEvidence, err error) {
	now := c.currentTime()
	c.mu.Lock()
	if err != nil {
		entry.err = err
		entry.finished = true
		if c.entries[entry.key] == entry {
			delete(c.entries, entry.key)
		}
	} else {
		stored := cloneGeneratedWindowSourceEvidence(evidence)
		slotRanges := make(map[int]transcode.GeneratedSourceRange, 2)
		if len(stored.Timeline.Segments) > 0 {
			slotRanges[0] = stored.ZeroRange
			slotRanges[len(stored.Timeline.Segments)-1] = stored.TailRange
		}
		entry.evidence = stored
		entry.slotRanges = slotRanges
		entry.used = now
		entry.expires = now.Add(c.entryTTL())
		entry.finished = true
		c.pruneExpiredLocked(now)
	}
	close(entry.ready)
	c.mu.Unlock()
}

// LookupSlotRange returns a cached source range for slot number when its tick
// bounds match startTicks and endTicks.
func (c *GeneratedWindowSourceCache) LookupSlotRange(key GeneratedWindowSourceCacheKey, number int, startTicks, endTicks int64) (transcode.GeneratedSourceRange, bool) {
	now := c.currentTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil || !entry.finished || !now.Before(entry.expires) {
		return transcode.GeneratedSourceRange{}, false
	}
	if r, ok := entry.slotRanges[number]; ok && r.StartTicks == startTicks && r.EndTicks == endTicks {
		entry.used = now
		return r, true
	}
	return transcode.GeneratedSourceRange{}, false
}

// RememberSlotRange stores a measured slot range under key within bounded per-entry limits.
func (c *GeneratedWindowSourceCache) RememberSlotRange(key GeneratedWindowSourceCacheKey, number int, r transcode.GeneratedSourceRange) {
	now := c.currentTime()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil || !entry.finished || !now.Before(entry.expires) {
		return
	}
	if entry.slotRanges == nil {
		entry.slotRanges = make(map[int]transcode.GeneratedSourceRange, 4)
	}
	if _, exists := entry.slotRanges[number]; !exists && len(entry.slotRanges) >= generatedWindowSourceCacheMaxSlotRanges {
		return
	}
	entry.slotRanges[number] = r
	entry.used = now
}

// Invalidate removes a finished entry for key from the cache.
func (c *GeneratedWindowSourceCache) Invalidate(key GeneratedWindowSourceCacheKey) {
	c.mu.Lock()
	if entry := c.entries[key]; entry != nil && entry.finished {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

func (c *GeneratedWindowSourceCache) pruneExpiredLocked(now time.Time) {
	for key, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
}

func (c *GeneratedWindowSourceCache) evictOldestFinishedLocked() bool {
	var victim *generatedWindowSourceCacheEntry
	for _, entry := range c.entries {
		if !entry.finished {
			continue
		}
		if victim == nil || entry.used.Before(victim.used) {
			victim = entry
		}
	}
	if victim == nil {
		return false
	}
	delete(c.entries, victim.key)
	return true
}
