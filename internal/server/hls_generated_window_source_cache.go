package server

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
	hlsGeneratedWindowSourceCacheMaxEntries    = 64
	hlsGeneratedWindowSourceCacheMaxSlotRanges = 256
	hlsGeneratedWindowSourceCacheTTL           = 30 * time.Minute
)

type hlsGeneratedWindowSourceCacheKey struct {
	sourceIdentity   string
	videoStreamIndex int
	segmentSeconds   int
	frameRateBits    uint64
	durationTicks    int64
	formatStartTicks int64
	segmentType      string
	toolPath         string
	toolSize         int64
	toolModUnixNano  int64
	toolChangeTimeNs int64
}

type hlsGeneratedWindowSourceEvidence struct {
	endpoint  transcode.GeneratedSourceEndpointCertificate
	timeline  transcode.Timeline
	zeroRange transcode.GeneratedSourceRange
	tailRange transcode.GeneratedSourceRange
}

type hlsGeneratedWindowSourceCacheEntry struct {
	key        hlsGeneratedWindowSourceCacheKey
	ready      chan struct{}
	finished   bool
	evidence   hlsGeneratedWindowSourceEvidence
	slotRanges map[int]transcode.GeneratedSourceRange
	err        error
	used       time.Time
	expires    time.Time
}

// hlsGeneratedWindowSourceCache deduplicates and caches verified immutable
// generated-window source graph evidence across registrations. Leaders run
// synchronously on their own authorized FD so no playback-owned descriptor
// escapes its owner lifetime. Every cache hit still re-checks the live FD
// against endpoint.SourceIdentity before serving.
type hlsGeneratedWindowSourceCache struct {
	mu      sync.Mutex
	entries map[hlsGeneratedWindowSourceCacheKey]*hlsGeneratedWindowSourceCacheEntry
	now     func() time.Time
	ttl     time.Duration
}

func newHLSGeneratedWindowSourceCache() *hlsGeneratedWindowSourceCache {
	return &hlsGeneratedWindowSourceCache{
		entries: make(map[hlsGeneratedWindowSourceCacheKey]*hlsGeneratedWindowSourceCacheEntry),
		now:     time.Now,
		ttl:     hlsGeneratedWindowSourceCacheTTL,
	}
}

func hlsGeneratedWindowSourceCacheKeyFor(input *os.File, plan transcode.Plan, sourceInfo media.Info, ffprobe string) (hlsGeneratedWindowSourceCacheKey, bool) {
	if input == nil || !sourceInfo.FormatStartKnown || ffprobe == "" {
		return hlsGeneratedWindowSourceCacheKey{}, false
	}
	stat, err := input.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 {
		return hlsGeneratedWindowSourceCacheKey{}, false
	}
	sourceIdentity, err := media.VideoSeekSourceIdentity(stat)
	if err != nil {
		return hlsGeneratedWindowSourceCacheKey{}, false
	}
	resolved, err := exec.LookPath(ffprobe)
	if err != nil || !filepath.IsAbs(resolved) {
		return hlsGeneratedWindowSourceCacheKey{}, false
	}
	toolInfo, err := os.Stat(resolved)
	if err != nil || !toolInfo.Mode().IsRegular() {
		return hlsGeneratedWindowSourceCacheKey{}, false
	}
	return hlsGeneratedWindowSourceCacheKey{
		sourceIdentity:   sourceIdentity,
		videoStreamIndex: plan.VideoStreamIndex,
		segmentSeconds:   plan.SegmentSeconds,
		frameRateBits:    math.Float64bits(plan.FrameRate),
		durationTicks:    plan.DurationTicks,
		formatStartTicks: sourceInfo.FormatStartTicks,
		segmentType:      plan.HLS.SegmentType,
		toolPath:         resolved,
		toolSize:         toolInfo.Size(),
		toolModUnixNano:  toolInfo.ModTime().UnixNano(),
		toolChangeTimeNs: media.FileChangeTime(toolInfo),
	}, true
}

func (c *hlsGeneratedWindowSourceCache) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *hlsGeneratedWindowSourceCache) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return hlsGeneratedWindowSourceCacheTTL
}

func cloneGeneratedWindowTimeline(src transcode.Timeline) transcode.Timeline {
	cloned := src
	if len(src.Segments) > 0 {
		cloned.Segments = append([]transcode.TimelineSegment(nil), src.Segments...)
	}
	return cloned
}

func cloneGeneratedWindowSourceEvidence(src hlsGeneratedWindowSourceEvidence) hlsGeneratedWindowSourceEvidence {
	src.timeline = cloneGeneratedWindowTimeline(src.timeline)
	return src
}

func (c *hlsGeneratedWindowSourceCache) getOrProbe(ctx context.Context, key hlsGeneratedWindowSourceCacheKey, probe func(context.Context) (hlsGeneratedWindowSourceEvidence, error)) (hlsGeneratedWindowSourceEvidence, error) {
	var empty hlsGeneratedWindowSourceEvidence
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
				var evidence hlsGeneratedWindowSourceEvidence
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
		for len(c.entries) >= hlsGeneratedWindowSourceCacheMaxEntries {
			if !c.evictOldestFinishedLocked() {
				break
			}
		}
		if len(c.entries) >= hlsGeneratedWindowSourceCacheMaxEntries {
			c.mu.Unlock()
			return probe(ctx)
		}
		entry := &hlsGeneratedWindowSourceCacheEntry{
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

func (c *hlsGeneratedWindowSourceCache) finishEntry(entry *hlsGeneratedWindowSourceCacheEntry, evidence hlsGeneratedWindowSourceEvidence, err error) {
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
		if len(stored.timeline.Segments) > 0 {
			slotRanges[0] = stored.zeroRange
			slotRanges[len(stored.timeline.Segments)-1] = stored.tailRange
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

func (c *hlsGeneratedWindowSourceCache) lookupSlotRange(key hlsGeneratedWindowSourceCacheKey, number int, startTicks, endTicks int64) (transcode.GeneratedSourceRange, bool) {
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

func (c *hlsGeneratedWindowSourceCache) rememberSlotRange(key hlsGeneratedWindowSourceCacheKey, number int, r transcode.GeneratedSourceRange) {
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
	if _, exists := entry.slotRanges[number]; !exists && len(entry.slotRanges) >= hlsGeneratedWindowSourceCacheMaxSlotRanges {
		return
	}
	entry.slotRanges[number] = r
	entry.used = now
}

func (c *hlsGeneratedWindowSourceCache) invalidate(key hlsGeneratedWindowSourceCacheKey) {
	c.mu.Lock()
	if entry := c.entries[key]; entry != nil && entry.finished {
		delete(c.entries, key)
	}
	c.mu.Unlock()
}

func (c *hlsGeneratedWindowSourceCache) pruneExpiredLocked(now time.Time) {
	for key, entry := range c.entries {
		if entry.finished && !now.Before(entry.expires) {
			delete(c.entries, key)
		}
	}
}

func (c *hlsGeneratedWindowSourceCache) evictOldestFinishedLocked() bool {
	var victim *hlsGeneratedWindowSourceCacheEntry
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
