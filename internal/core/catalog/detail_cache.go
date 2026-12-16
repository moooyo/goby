package catalog

import (
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/moooyo/goby/internal/kernel/cache"
)

const (
	detailCacheShards     = 64
	defaultDetailCacheCap = 32768
	defaultDetailCacheTTL = 0 // push-invalidated; callers may still specify a positive TTL
)

type detailCacheEntry struct {
	itemID    int64
	libraryID int64
	detail    *ItemDetail // immutable once stored
	estBytes  int64
}

func hashDetailItemID(itemID int64) uint64 {
	h := uint64(itemID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

func detailShardIndex(itemID int64) uint64 {
	return hashDetailItemID(itemID) & (detailCacheShards - 1)
}

// detailCache is a flat, push-invalidated 64-shard read-lock-free SIEVE cache
// for structurally immutable ItemDetail records with shallow-copy read isolation
// and synchronous invalidation on write.
type detailCache struct {
	inner    *cache.ShardedSIEVE[int64, *detailCacheEntry]
	ttl      time.Duration
	now      func() time.Time
	estBytes atomic.Int64
}

func newDetailCache(totalCap int) *detailCache {
	return newDetailCacheWithOptions(totalCap, defaultDetailCacheTTL, time.Now)
}

func newDetailCacheWithOptions(totalCap int, ttl time.Duration, now func() time.Time) *detailCache {
	if totalCap <= 0 {
		totalCap = defaultDetailCacheCap
	}
	if ttl < 0 {
		ttl = 0
	}
	if now == nil {
		now = time.Now
	}
	shards := detailCacheShards
	if totalCap < shards {
		shards = 1
	}
	return &detailCache{
		inner: cache.NewShardedSIEVE[int64, *detailCacheEntry](shards, totalCap, hashDetailItemID),
		ttl:   ttl,
		now:   now,
	}
}

func (c *detailCache) EstimatedBytes() int64 {
	if c == nil {
		return 0
	}
	return max(c.estBytes.Load(), 0)
}

func (c *detailCache) Len() int {
	if c == nil || c.inner == nil {
		return 0
	}
	return c.inner.Len()
}

// Get returns a shallow top-level copy of the cached ItemDetail so callers can
// overlay per-user UserState or response-scoped top-level fields without
// touching the cached entry. Nested slices, maps, and media structures are
// shared immutable snapshots and must not be mutated.
func (c *detailCache) Get(itemID int64) (*ItemDetail, bool) {
	detail, ok := c.snapshot(itemID)
	if !ok {
		return nil, false
	}
	return shallowCopyItemDetail(detail), true
}

// snapshot returns the shared immutable ItemDetail pointer (callers must never mutate it).
func (c *detailCache) snapshot(itemID int64) (*ItemDetail, bool) {
	if c == nil || c.inner == nil || itemID <= 0 {
		return nil, false
	}
	var nowNano int64
	if c.ttl > 0 {
		nowNano = c.now().UnixNano()
	}
	ent, ok := c.inner.Get(itemID, nowNano)
	if !ok || ent == nil {
		return nil, false
	}
	return ent.detail, true
}

// Set stores detail as a structurally immutable cached snapshot with UserState
// cleared. Callers must not mutate detail's nested slices or maps after Set.
func (c *detailCache) Set(detail *ItemDetail) {
	if c == nil || detail == nil || detail.ID <= 0 {
		return
	}
	cp := *detail
	cp.UserState = UserItemSummary{}
	c.SetImmutable(&cp)
}

func (c *detailCache) SetImmutable(detail *ItemDetail) {
	if c == nil || c.inner == nil || detail == nil || detail.ID <= 0 {
		return
	}
	est := estimateItemDetailBytes(detail)
	var exp int64
	if c.ttl > 0 {
		exp = c.now().Add(c.ttl).UnixNano()
	}
	ent := &detailCacheEntry{
		itemID:    detail.ID,
		libraryID: detail.LibraryID,
		detail:    detail,
		estBytes:  est,
	}
	stored := c.inner.PutConditional(detail.ID, false, 0, func(_ *detailCacheEntry, _ bool) (*detailCacheEntry, int64, bool) {
		return ent, exp, true
	}, func(old *detailCacheEntry) {
		if old != nil {
			c.estBytes.Add(-old.estBytes)
		}
	})
	if stored {
		c.estBytes.Add(est)
	}
}

// InvalidateItem removes itemID from the cache and returns its cached libraryID
// (if present) so callers can scope cache invalidation to that single library.
func (c *detailCache) InvalidateItem(itemID int64) (int64, bool) {
	if c == nil || c.inner == nil || itemID <= 0 {
		return 0, false
	}
	old, ok := c.inner.DeleteAndBumpEpoch(itemID)
	if ok && old != nil {
		c.estBytes.Add(-old.estBytes)
		return old.libraryID, true
	}
	return 0, false
}

func (c *detailCache) InvalidateLibrary(libraryID int64) {
	if c == nil || c.inner == nil || libraryID <= 0 {
		return
	}
	c.inner.DeleteIfAndBumpEpoch(func(_ int64, ent *detailCacheEntry) bool {
		return ent != nil && ent.libraryID == libraryID
	}, func(old *detailCacheEntry) {
		if old != nil {
			c.estBytes.Add(-old.estBytes)
		}
	})
}

func (c *detailCache) InvalidateAll() {
	c.Clear()
}

func (c *detailCache) invalidateItems(itemIDs []int64) {
	for _, id := range itemIDs {
		c.InvalidateItem(id)
	}
}

func (c *detailCache) GetSummary(itemID int64) (ItemSummary, bool) {
	detail, ok := c.snapshot(itemID)
	if !ok || detail == nil {
		return ItemSummary{}, false
	}
	return copyStaticSummary(detail), true
}

func (c *detailCache) Clear() {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.ClearAndBumpEpoch()
	c.estBytes.Store(0)
}

func copyStaticSummary(d *ItemDetail) ItemSummary {
	s := d.ItemSummary
	s.UserState = UserItemSummary{}
	s.Tags = slices.Clone(d.ItemSummary.Tags)
	return s
}

func shallowCopyItemDetail(src *ItemDetail) *ItemDetail {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

func estimateItemDetailBytes(d *ItemDetail) int64 {
	if d == nil {
		return 0
	}
	n := int64(unsafe.Sizeof(*d))
	n += int64(len(d.Title) + len(d.SortTitle) + len(d.OriginalTitle) + len(d.PremiereDate) + len(d.PosterBlobKey) + len(d.BackdropBlobKey))
	n += int64(len(d.Overview) + len(d.Tagline))
	for _, s := range d.Genres {
		n += int64(len(s)) + 16
	}
	for _, s := range d.Tags {
		n += int64(len(s)) + 16
	}
	for _, s := range d.Studios {
		n += int64(len(s)) + 16
	}
	for _, v := range d.Versions {
		n += int64(unsafe.Sizeof(v)) + int64(len(v.Label)) + int64(len(v.Segments))*int64(unsafe.Sizeof(PlayableSegment{}))
		for _, a := range v.Assets {
			n += int64(unsafe.Sizeof(a)) + int64(len(a.RelPath)+len(a.Container))
			n += int64(len(a.Streams)) * int64(unsafe.Sizeof(MediaStream{}))
			n += int64(len(a.Attachments)) * int64(unsafe.Sizeof(MediaAttachment{}))
		}
	}
	n += int64(len(d.Markers)) * int64(unsafe.Sizeof(MediaMarker{}))
	n += int64(len(d.Entities)) * int64(unsafe.Sizeof(EntityCredit{}))
	return n
}
