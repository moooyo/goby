package library

import (
	"encoding/json"
	"maps"
	"sync"

	"github.com/moooyo/goby/internal/media"
)

const (
	mediaInfoDecodeCacheLimit    = 512
	mediaInfoDecodeCacheMaxBytes = 64 * 1024
)

type mediaInfoDecodeCache struct {
	mu      sync.RWMutex
	entries map[string]*media.Info
	ring    []string
	next    int
}

// decode memoizes the pure JSON decode of items.media keyed by exact raw JSON
// bytes returned by PostgreSQL. Because the key is the exact serialized
// payload, any catalog or raw-SQL update produces a cache miss and never
// returns stale facts. Callers always receive an isolated deep clone. A nil
// receiver falls back cleanly to an uncached decode.
func (c *mediaInfoDecodeCache) decode(raw []byte) (*media.Info, error) {
	if len(raw) == 0 || (len(raw) == 4 && string(raw) == "null") {
		return nil, nil
	}
	if c == nil || len(raw) > mediaInfoDecodeCacheMaxBytes {
		info := &media.Info{}
		if err := json.Unmarshal(raw, info); err != nil {
			return nil, err
		}
		return info, nil
	}
	c.mu.RLock()
	cached, ok := c.entries[string(raw)]
	c.mu.RUnlock()
	if ok {
		return cloneMediaInfo(cached), nil
	}

	parsed := &media.Info{}
	if err := json.Unmarshal(raw, parsed); err != nil {
		return nil, err
	}

	key := string(raw)
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]*media.Info, 64)
		c.ring = make([]string, mediaInfoDecodeCacheLimit)
	}
	if existing, found := c.entries[key]; found {
		c.mu.Unlock()
		return cloneMediaInfo(existing), nil
	}
	if evicted := c.ring[c.next]; evicted != "" {
		delete(c.entries, evicted)
	}
	c.entries[key] = parsed
	c.ring[c.next] = key
	c.next = (c.next + 1) % mediaInfoDecodeCacheLimit
	c.mu.Unlock()
	return cloneMediaInfo(parsed), nil
}

func (c *mediaInfoDecodeCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	clear(c.ring)
	c.next = 0
	c.mu.Unlock()
}

func (c *mediaInfoDecodeCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.entries)
	c.mu.RUnlock()
	return n
}

func (s *Store) mediaInfoCachePtr() *mediaInfoDecodeCache {
	if s == nil {
		return nil
	}
	return &s.mediaInfoCache
}

func (s *Store) decodeMediaInfo(raw []byte) (*media.Info, error) {
	return s.mediaInfoCachePtr().decode(raw)
}

func cloneMediaInfo(src *media.Info) *media.Info {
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
			em.ProviderIDs = maps.Clone(em.ProviderIDs)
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
