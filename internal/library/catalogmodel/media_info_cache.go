// Package catalogmodel holds pure, deterministic catalog helpers with zero
// database, filesystem, or HTTP dependencies.
package catalogmodel

import (
	"encoding/json"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/media"
)

const (
	// DefaultMediaInfoCacheLimit is the default maximum number of decoded
	// media.Info payloads retained by a zero-value MediaInfoDecodeCache.
	DefaultMediaInfoCacheLimit = 512

	// DefaultMediaInfoCacheMaxBytes is the default maximum raw JSON payload size
	// eligible for caching in a zero-value MediaInfoDecodeCache.
	DefaultMediaInfoCacheMaxBytes = 64 * 1024
)

// MediaInfoCacheStats captures point-in-time occupancy and counters for a
// MediaInfoDecodeCache.
type MediaInfoCacheStats struct {
	Entries       int
	Hits          uint64
	Misses        uint64
	Invalidations uint64
}

type mediaInfoCacheSlot struct {
	key  string
	info *media.Info
}

// MediaInfoDecodeCache memoizes pure JSON decodes of items.media keyed by the
// exact raw JSON bytes returned by PostgreSQL. Because the key is the exact
// serialized payload, any catalog or raw-SQL update produces a cache miss and
// never returns stale facts. Callers always receive an isolated deep clone.
//
// The zero value is ready to use with DefaultMediaInfoCacheLimit and
// DefaultMediaInfoCacheMaxBytes. A nil receiver falls back cleanly to an
// uncached decode.
type MediaInfoDecodeCache struct {
	limit    int
	maxBytes int

	mu            sync.RWMutex
	index         map[string]int
	slots         []mediaInfoCacheSlot
	visited       []uint32
	hand          int
	hits          atomic.Uint64
	misses        atomic.Uint64
	invalidations atomic.Uint64
}

// NewMediaInfoDecodeCache constructs a MediaInfoDecodeCache with custom entry
// and payload-size bounds. Non-positive arguments fall back to the defaults.
func NewMediaInfoDecodeCache(limit, maxBytes int) *MediaInfoDecodeCache {
	return &MediaInfoDecodeCache{
		limit:    limit,
		maxBytes: maxBytes,
	}
}

func (c *MediaInfoDecodeCache) maxEntries() int {
	if c != nil && c.limit > 0 {
		return c.limit
	}
	return DefaultMediaInfoCacheLimit
}

func (c *MediaInfoDecodeCache) maxPayloadBytes() int {
	if c != nil && c.maxBytes > 0 {
		return c.maxBytes
	}
	return DefaultMediaInfoCacheMaxBytes
}

// Decode returns an isolated deep clone of the *media.Info encoded in raw.
// Empty and literal "null" payloads return (nil, nil). Payloads larger than
// the configured max-bytes limit bypass storage while still recording a miss.
func (c *MediaInfoDecodeCache) Decode(raw []byte) (*media.Info, error) {
	if len(raw) == 0 || (len(raw) == 4 && string(raw) == "null") {
		return nil, nil
	}
	if c == nil {
		info := &media.Info{}
		if err := json.Unmarshal(raw, info); err != nil {
			return nil, err
		}
		return info, nil
	}
	if len(raw) > c.maxPayloadBytes() {
		c.misses.Add(1)
		info := &media.Info{}
		if err := json.Unmarshal(raw, info); err != nil {
			return nil, err
		}
		return info, nil
	}

	c.mu.RLock()
	if idx, ok := c.index[string(raw)]; ok {
		cached := c.slots[idx].info
		if atomic.LoadUint32(&c.visited[idx]) == 0 {
			atomic.StoreUint32(&c.visited[idx], 1)
		}
		c.mu.RUnlock()
		c.hits.Add(1)
		return CloneMediaInfo(cached), nil
	}
	c.mu.RUnlock()

	parsed := &media.Info{}
	if err := json.Unmarshal(raw, parsed); err != nil {
		c.misses.Add(1)
		return nil, err
	}

	key := string(raw)
	limit := c.maxEntries()

	c.mu.Lock()
	if c.index == nil {
		initCap := min(limit, 64)
		c.index = make(map[string]int, initCap)
		c.slots = make([]mediaInfoCacheSlot, 0, initCap)
		c.visited = make([]uint32, 0, initCap)
	}
	if idx, found := c.index[key]; found {
		existing := c.slots[idx].info
		c.visited[idx] = 1
		c.mu.Unlock()
		c.misses.Add(1)
		return CloneMediaInfo(existing), nil
	}
	var idx int
	if len(c.slots) < limit {
		idx = len(c.slots)
		c.slots = append(c.slots, mediaInfoCacheSlot{key: key, info: parsed})
		c.visited = append(c.visited, 0)
	} else {
		if c.hand >= len(c.slots) {
			c.hand = 0
		}
		for {
			if c.visited[c.hand] == 0 {
				idx = c.hand
				c.hand++
				if c.hand >= len(c.slots) {
					c.hand = 0
				}
				delete(c.index, c.slots[idx].key)
				c.slots[idx] = mediaInfoCacheSlot{key: key, info: parsed}
				c.visited[idx] = 0
				break
			}
			c.visited[c.hand] = 0
			c.hand++
			if c.hand >= len(c.slots) {
				c.hand = 0
			}
		}
	}
	c.index[key] = idx
	c.mu.Unlock()
	c.misses.Add(1)
	return CloneMediaInfo(parsed), nil
}

// Clear removes all cached entries while preserving cumulative hit/miss counters.
func (c *MediaInfoDecodeCache) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(c.index) > 0 {
		c.invalidations.Add(1)
	}
	clear(c.index)
	clear(c.slots)
	c.slots = c.slots[:0]
	c.visited = c.visited[:0]
	c.hand = 0
	c.mu.Unlock()
}

// Len returns the current number of cached entries.
func (c *MediaInfoDecodeCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.index)
	c.mu.RUnlock()
	return n
}

// Hits returns the cumulative number of cache hits.
func (c *MediaInfoDecodeCache) Hits() uint64 {
	if c == nil {
		return 0
	}
	return c.hits.Load()
}

// Misses returns the cumulative number of cache misses (including oversized and
// invalid JSON decode attempts).
func (c *MediaInfoDecodeCache) Misses() uint64 {
	if c == nil {
		return 0
	}
	return c.misses.Load()
}

// Invalidations returns the number of non-empty Clear calls performed.
func (c *MediaInfoDecodeCache) Invalidations() uint64 {
	if c == nil {
		return 0
	}
	return c.invalidations.Load()
}

// Stats returns a point-in-time occupancy and counter snapshot.
func (c *MediaInfoDecodeCache) Stats() MediaInfoCacheStats {
	if c == nil {
		return MediaInfoCacheStats{}
	}
	return MediaInfoCacheStats{
		Entries:       c.Len(),
		Hits:          c.hits.Load(),
		Misses:        c.misses.Load(),
		Invalidations: c.invalidations.Load(),
	}
}

// CloneMediaInfo returns a deep clone of src with all nested slices, pointers,
// and maps detached so callers cannot mutate shared cached media facts.
func CloneMediaInfo(src *media.Info) *media.Info {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Streams != nil {
		dst.Streams = make([]media.Stream, len(src.Streams))
		for i, st := range src.Streams {
			if st.DolbyVision != nil {
				dv := *st.DolbyVision
				st.DolbyVision = &dv
			}
			if st.AudioTiming != nil {
				at := *st.AudioTiming
				st.AudioTiming = &at
			}
			dst.Streams[i] = st
		}
	}
	if src.Chapters != nil {
		dst.Chapters = append([]media.Chapter(nil), src.Chapters...)
	}
	if src.EmbeddedMusic != nil {
		em := *src.EmbeddedMusic
		if em.Artists != nil {
			em.Artists = append([]string(nil), em.Artists...)
		}
		if em.AlbumArtists != nil {
			em.AlbumArtists = append([]string(nil), em.AlbumArtists...)
		}
		if em.Composers != nil {
			em.Composers = append([]string(nil), em.Composers...)
		}
		if em.Genres != nil {
			em.Genres = append([]string(nil), em.Genres...)
		}
		if em.ProviderIDs != nil {
			cloned := make(map[string]string, len(em.ProviderIDs))
			for k, v := range em.ProviderIDs {
				cloned[k] = v
			}
			em.ProviderIDs = cloned
		}
		dst.EmbeddedMusic = &em
	}
	if src.VideoSeekIndexes != nil {
		dst.VideoSeekIndexes = make([]media.VideoSeekIndex, len(src.VideoSeekIndexes))
		for i, idx := range src.VideoSeekIndexes {
			if idx.Entries != nil {
				entries := make([]media.VideoSeekPoint, len(idx.Entries))
				for j, pt := range idx.Entries {
					if pt.Audio != nil {
						pt.Audio = append([]media.VideoCopySeekAudio(nil), pt.Audio...)
					}
					entries[j] = pt
				}
				idx.Entries = entries
			}
			dst.VideoSeekIndexes[i] = idx
		}
	}
	return &dst
}
