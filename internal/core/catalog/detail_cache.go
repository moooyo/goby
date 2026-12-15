package catalog

import (
	"container/list"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	detailCacheShards     = 16
	defaultDetailCacheCap = 4096
	defaultDetailCacheTTL = 60 * time.Second
)

type detailCacheEntry struct {
	itemID    int64
	libraryID int64
	detail    *ItemDetail // immutable once stored
	storedAt  time.Time
	estBytes  int64
	elem      *list.Element
}

type detailCacheShard struct {
	mu    sync.Mutex
	cap   int
	items map[int64]*detailCacheEntry
	lru   *list.List
}

// detailCache is a flat, short-TTL 16-shard bounded LRU cache for ItemDetail
// records with deep-copy isolation and synchronous invalidation on write.
type detailCache struct {
	shards   [detailCacheShards]detailCacheShard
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
	if ttl <= 0 {
		ttl = defaultDetailCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	perShard := (totalCap + detailCacheShards - 1) / detailCacheShards
	if perShard < 1 {
		perShard = 1
	}
	c := &detailCache{
		ttl: ttl,
		now: now,
	}
	for i := range c.shards {
		c.shards[i] = detailCacheShard{
			cap:   perShard,
			items: make(map[int64]*detailCacheEntry, min(perShard, 64)),
			lru:   list.New(),
		}
	}
	return c
}

func (c *detailCache) shard(itemID int64) *detailCacheShard {
	return &c.shards[detailShardIndex(itemID)]
}

func detailShardIndex(itemID int64) uint64 {
	h := uint64(itemID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h & (detailCacheShards - 1)
}

func (c *detailCache) EstimatedBytes() int64 {
	if c == nil {
		return 0
	}
	return max(c.estBytes.Load(), 0)
}

func (c *detailCache) Len() int {
	if c == nil {
		return 0
	}
	total := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		total += len(sh.items)
		sh.mu.Unlock()
	}
	return total
}

// Get returns a defensive deep copy of the cached ItemDetail.
func (c *detailCache) Get(itemID int64) (*ItemDetail, bool) {
	detail, ok := c.snapshot(itemID)
	return cloneItemDetail(detail), ok
}

// snapshot returns the shared immutable ItemDetail pointer (callers must never mutate it).
func (c *detailCache) snapshot(itemID int64) (*ItemDetail, bool) {
	if c == nil || itemID <= 0 {
		return nil, false
	}
	sh := c.shard(itemID)
	sh.mu.Lock()
	ent, ok := sh.items[itemID]
	if !ok {
		sh.mu.Unlock()
		return nil, false
	}
	if c.now().Sub(ent.storedAt) >= c.ttl {
		sh.lru.Remove(ent.elem)
		delete(sh.items, itemID)
		c.estBytes.Add(-ent.estBytes)
		sh.mu.Unlock()
		return nil, false
	}
	sh.lru.MoveToFront(ent.elem)
	detail := ent.detail
	sh.mu.Unlock()
	return detail, true
}

func (c *detailCache) Set(detail *ItemDetail) {
	if c == nil || detail == nil || detail.ID <= 0 {
		return
	}
	cp := cloneItemDetail(detail)
	cp.UserState = UserItemSummary{}
	c.SetImmutable(cp)
}

func (c *detailCache) SetImmutable(detail *ItemDetail) {
	if c == nil || detail == nil || detail.ID <= 0 {
		return
	}
	est := estimateItemDetailBytes(detail)
	now := c.now()
	sh := c.shard(detail.ID)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if old, exists := sh.items[detail.ID]; exists {
		c.estBytes.Add(est - old.estBytes)
		old.libraryID = detail.LibraryID
		old.detail = detail
		old.storedAt = now
		old.estBytes = est
		sh.lru.MoveToFront(old.elem)
		return
	}
	for len(sh.items) >= sh.cap && sh.lru.Len() > 0 {
		tail := sh.lru.Back()
		evicted := tail.Value.(*detailCacheEntry)
		sh.lru.Remove(tail)
		delete(sh.items, evicted.itemID)
		c.estBytes.Add(-evicted.estBytes)
	}
	ent := &detailCacheEntry{
		itemID:    detail.ID,
		libraryID: detail.LibraryID,
		detail:    detail,
		storedAt:  now,
		estBytes:  est,
	}
	ent.elem = sh.lru.PushFront(ent)
	sh.items[detail.ID] = ent
	c.estBytes.Add(est)
}

func (c *detailCache) InvalidateItem(itemID int64) {
	if c == nil || itemID <= 0 {
		return
	}
	sh := c.shard(itemID)
	sh.mu.Lock()
	if ent, ok := sh.items[itemID]; ok {
		sh.lru.Remove(ent.elem)
		delete(sh.items, itemID)
		c.estBytes.Add(-ent.estBytes)
	}
	sh.mu.Unlock()
}

func (c *detailCache) InvalidateLibrary(libraryID int64) {
	if c == nil || libraryID <= 0 {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for id, ent := range sh.items {
			if ent.libraryID == libraryID {
				sh.lru.Remove(ent.elem)
				delete(sh.items, id)
				c.estBytes.Add(-ent.estBytes)
			}
		}
		sh.mu.Unlock()
	}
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
	if c == nil {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		clear(sh.items)
		sh.lru.Init()
		sh.mu.Unlock()
	}
	c.estBytes.Store(0)
}

func copyStaticSummary(d *ItemDetail) ItemSummary {
	s := d.ItemSummary
	s.UserState = UserItemSummary{}
	s.Tags = slices.Clone(d.ItemSummary.Tags)
	return s
}

func cloneItemDetail(src *ItemDetail) *ItemDetail {
	if src == nil {
		return nil
	}
	cp := *src
	cp.ItemSummary.Tags = slices.Clone(src.ItemSummary.Tags)
	cp.Genres = slices.Clone(src.Genres)
	cp.Tags = slices.Clone(src.Tags)
	cp.Studios = slices.Clone(src.Studios)
	if src.ExternalIDs != nil {
		cp.ExternalIDs = maps.Clone(src.ExternalIDs)
	}
	if src.Ratings != nil {
		cp.Ratings = maps.Clone(src.Ratings)
	}
	if len(src.Versions) > 0 {
		cp.Versions = make([]MediaVersion, len(src.Versions))
		for i, v := range src.Versions {
			vc := v
			vc.Segments = slices.Clone(v.Segments)
			if len(v.Assets) > 0 {
				vc.Assets = make([]MediaAsset, len(v.Assets))
				for j, a := range v.Assets {
					ac := a
					ac.Streams = slices.Clone(a.Streams)
					ac.Attachments = slices.Clone(a.Attachments)
					vc.Assets[j] = ac
				}
			}
			cp.Versions[i] = vc
		}
	}
	cp.Markers = slices.Clone(src.Markers)
	cp.Entities = slices.Clone(src.Entities)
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
