package catalog

import (
	"container/list"
	"sync"
)

const (
	detailCacheShards    = 16
	defaultDetailCacheCap = 4096
)

type detailCacheEntry struct {
	itemID    int64
	libraryID int64
	detail    ItemDetail
	elem      *list.Element
}

type detailCacheShard struct {
	mu    sync.RWMutex
	cap   int
	items map[int64]*detailCacheEntry
	lru   *list.List
}

// detailCache is a 16-shard bounded LRU cache for ItemDetail records.
// Entries are invalidated strictly on library/item catalog deltas so hot
// PlaybackInfo, item-detail, and Emby stream lookups avoid repeated SQL RTTs.
type detailCache struct {
	shards [detailCacheShards]detailCacheShard
}

func newDetailCache(totalCap int) *detailCache {
	if totalCap <= 0 {
		totalCap = defaultDetailCacheCap
	}
	perShard := (totalCap + detailCacheShards - 1) / detailCacheShards
	if perShard < 1 {
		perShard = 1
	}
	c := &detailCache{}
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
	h := uint64(itemID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &c.shards[h&(detailCacheShards-1)]
}

func (c *detailCache) Get(itemID int64) (*ItemDetail, bool) {
	if c == nil || itemID <= 0 {
		return nil, false
	}
	sh := c.shard(itemID)
	sh.mu.RLock()
	ent, ok := sh.items[itemID]
	if !ok {
		sh.mu.RUnlock()
		return nil, false
	}
	cp := ent.detail
	sh.mu.RUnlock()
	return &cp, true
}

func (c *detailCache) Set(detail *ItemDetail) {
	if c == nil || detail == nil || detail.ID <= 0 {
		return
	}
	stored := *detail
	stored.UserState = UserItemSummary{} // UserState is always overlaid per-user on read.

	sh := c.shard(stored.ID)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if ent, ok := sh.items[stored.ID]; ok {
		ent.libraryID = stored.LibraryID
		ent.detail = stored
		sh.lru.MoveToFront(ent.elem)
		return
	}
	if len(sh.items) >= sh.cap {
		if back := sh.lru.Back(); back != nil {
			old := back.Value.(*detailCacheEntry)
			delete(sh.items, old.itemID)
			sh.lru.Remove(back)
		}
	}
	ent := &detailCacheEntry{
		itemID:    stored.ID,
		libraryID: stored.LibraryID,
		detail:    stored,
	}
	ent.elem = sh.lru.PushFront(ent)
	sh.items[stored.ID] = ent
}

func (c *detailCache) InvalidateItem(itemID int64) {
	if c == nil || itemID <= 0 {
		return
	}
	sh := c.shard(itemID)
	sh.mu.Lock()
	if ent, ok := sh.items[itemID]; ok {
		delete(sh.items, itemID)
		sh.lru.Remove(ent.elem)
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
				delete(sh.items, id)
				sh.lru.Remove(ent.elem)
			}
		}
		sh.mu.Unlock()
	}
}

func (c *detailCache) InvalidateAll() {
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
}
