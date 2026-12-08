package library

import (
	"github.com/moooyo/goby/internal/library/catalogmodel"
	"github.com/moooyo/goby/internal/media"
)

const (
	mediaInfoDecodeCacheLimit    = catalogmodel.DefaultMediaInfoCacheLimit
	mediaInfoDecodeCacheMaxBytes = catalogmodel.DefaultMediaInfoCacheMaxBytes
)

type mediaInfoDecodeCache struct {
	catalogmodel.MediaInfoDecodeCache
}

// decode memoizes the pure JSON decode of items.media keyed by exact raw JSON
// bytes returned by PostgreSQL. Callers always receive an isolated deep clone.
// A nil receiver falls back cleanly to an uncached decode.
func (c *mediaInfoDecodeCache) decode(raw []byte) (*media.Info, error) {
	if c == nil {
		return (*catalogmodel.MediaInfoDecodeCache)(nil).Decode(raw)
	}
	return c.Decode(raw)
}

func (c *mediaInfoDecodeCache) clear() {
	if c == nil {
		return
	}
	c.Clear()
}

func (c *mediaInfoDecodeCache) len() int {
	if c == nil {
		return 0
	}
	return c.Len()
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
	return catalogmodel.CloneMediaInfo(src)
}
