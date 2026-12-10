package catalog

import (
	"container/list"
	"maps"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	detailCacheShards     = 16
	defaultDetailCacheCap = 4096
	defaultDetailCacheTTL = 10 * time.Minute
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
	epoch uint64
	items map[int64]*detailCacheEntry
	lru   *list.List
}

// detailCache is a 16-shard bounded LRU cache for ItemDetail records with a
// safety TTL and deep-copy isolation. Entries are invalidated on library/item
// catalog deltas and expire automatically after ttl so dropped events cannot
// serve stale metadata indefinitely.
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
	h := uint64(itemID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &c.shards[h&(detailCacheShards-1)]
}

func (c *detailCache) EstimatedBytes() int64 {
	if c == nil {
		return 0
	}
	v := c.estBytes.Load()
	if v < 0 {
		return 0
	}
	return v
}

func (c *detailCache) ShardEpoch(itemID int64) uint64 {
	if c == nil || itemID <= 0 {
		return 0
	}
	sh := c.shard(itemID)
	sh.mu.Lock()
	ep := sh.epoch
	sh.mu.Unlock()
	return ep
}

func (c *detailCache) Get(itemID int64) (*ItemDetail, bool) {
	if c == nil || itemID <= 0 {
		return nil, false
	}
	now := c.now()
	sh := c.shard(itemID)
	sh.mu.Lock()
	ent, ok := sh.items[itemID]
	if !ok {
		sh.mu.Unlock()
		return nil, false
	}
	if c.ttl > 0 && now.Sub(ent.storedAt) >= c.ttl {
		delete(sh.items, itemID)
		sh.lru.Remove(ent.elem)
		c.estBytes.Add(-ent.estBytes)
		sh.mu.Unlock()
		return nil, false
	}
	sh.lru.MoveToFront(ent.elem)
	immutable := ent.detail
	sh.mu.Unlock()
	return cloneItemDetail(immutable), true
}

func (c *detailCache) Set(detail *ItemDetail) {
	c.setInternal(detail, 0, false)
}

func (c *detailCache) SetIfEpoch(detail *ItemDetail, expectedEpoch uint64) {
	c.setInternal(detail, expectedEpoch, true)
}

func (c *detailCache) setInternal(detail *ItemDetail, expectedEpoch uint64, checkEpoch bool) {
	if c == nil || detail == nil || detail.ID <= 0 {
		return
	}
	stored := cloneItemDetail(detail)
	stored.UserState = UserItemSummary{} // UserState is always overlaid per-user on read.
	est := estimateItemDetailBytes(stored)
	now := c.now()

	sh := c.shard(stored.ID)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if checkEpoch && sh.epoch != expectedEpoch {
		return
	}

	if ent, ok := sh.items[stored.ID]; ok {
		delta := est - ent.estBytes
		ent.libraryID = stored.LibraryID
		ent.detail = stored
		ent.storedAt = now
		ent.estBytes = est
		sh.lru.MoveToFront(ent.elem)
		c.estBytes.Add(delta)
		return
	}
	for len(sh.items) >= sh.cap {
		back := sh.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*detailCacheEntry)
		delete(sh.items, old.itemID)
		sh.lru.Remove(back)
		c.estBytes.Add(-old.estBytes)
	}
	ent := &detailCacheEntry{
		itemID:    stored.ID,
		libraryID: stored.LibraryID,
		detail:    stored,
		storedAt:  now,
		estBytes:  est,
	}
	ent.elem = sh.lru.PushFront(ent)
	sh.items[stored.ID] = ent
	c.estBytes.Add(est)
}

func (c *detailCache) InvalidateItem(itemID int64) {
	if c == nil || itemID <= 0 {
		return
	}
	sh := c.shard(itemID)
	sh.mu.Lock()
	sh.epoch++
	if ent, ok := sh.items[itemID]; ok {
		delete(sh.items, itemID)
		sh.lru.Remove(ent.elem)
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
		sh.epoch++
		var freed int64
		for id, ent := range sh.items {
			if ent.libraryID == libraryID {
				delete(sh.items, id)
				sh.lru.Remove(ent.elem)
				freed += ent.estBytes
			}
		}
		if freed > 0 {
			c.estBytes.Add(-freed)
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
		sh.epoch++
		var freed int64
		for _, ent := range sh.items {
			freed += ent.estBytes
		}
		clear(sh.items)
		sh.lru.Init()
		if freed > 0 {
			c.estBytes.Add(-freed)
		}
		sh.mu.Unlock()
	}
}

// cloneItemDetail returns a full deep copy of src so caller mutations to slices
// or maps can never corrupt cached entries or race with concurrent readers.
func cloneItemDetail(src *ItemDetail) *ItemDetail {
	if src == nil {
		return nil
	}
	cp := *src
	if src.ItemSummary.Tags != nil {
		cp.ItemSummary.Tags = append([]string(nil), src.ItemSummary.Tags...)
	}
	if src.Genres != nil {
		cp.Genres = append([]string(nil), src.Genres...)
	}
	if src.Tags != nil {
		cp.Tags = append([]string(nil), src.Tags...)
	}
	if src.Studios != nil {
		cp.Studios = append([]string(nil), src.Studios...)
	}
	if src.ExternalIDs != nil {
		cp.ExternalIDs = maps.Clone(src.ExternalIDs)
	}
	if src.ArtworkURLs != nil {
		cp.ArtworkURLs = maps.Clone(src.ArtworkURLs)
	}
	if src.Ratings != nil {
		cp.Ratings = maps.Clone(src.Ratings)
	}
	if src.Versions != nil {
		cp.Versions = make([]MediaVersion, len(src.Versions))
		for i, v := range src.Versions {
			vCopy := v
			if v.Assets != nil {
				vCopy.Assets = make([]MediaAsset, len(v.Assets))
				for j, a := range v.Assets {
					aCopy := a
					if a.Streams != nil {
						aCopy.Streams = append([]MediaStream(nil), a.Streams...)
					}
					if a.Attachments != nil {
						aCopy.Attachments = append([]MediaAttachment(nil), a.Attachments...)
					}
					vCopy.Assets[j] = aCopy
				}
			}
			if v.Segments != nil {
				vCopy.Segments = append([]PlayableSegment(nil), v.Segments...)
			}
			cp.Versions[i] = vCopy
		}
	}
	if src.Entities != nil {
		cp.Entities = append([]EntityCredit(nil), src.Entities...)
	}
	if src.Markers != nil {
		cp.Markers = append([]MediaMarker(nil), src.Markers...)
	}
	return &cp
}

func estimateItemDetailBytes(d *ItemDetail) int64 {
	if d == nil {
		return 0
	}
	total := int64(unsafe.Sizeof(detailCacheEntry{})) + int64(unsafe.Sizeof(ItemDetail{})) + 64
	total += int64(len(d.Title) + len(d.SortTitle) + len(d.OriginalTitle) +
		len(d.PremiereDate) + len(d.PosterBlobKey) + len(d.BackdropBlobKey) +
		len(d.Overview) + len(d.Tagline))
	for _, s := range d.ItemSummary.Tags {
		total += 16 + int64(len(s))
	}
	for _, s := range d.Genres {
		total += 16 + int64(len(s))
	}
	for _, s := range d.Tags {
		total += 16 + int64(len(s))
	}
	for _, s := range d.Studios {
		total += 16 + int64(len(s))
	}
	for k, v := range d.ExternalIDs {
		total += 48 + int64(len(k)) + int64(len(v))
	}
	for k := range d.Ratings {
		total += 40 + int64(len(k))
	}
	for _, v := range d.Versions {
		total += int64(unsafe.Sizeof(MediaVersion{})) + int64(len(v.Label))
		for _, a := range v.Assets {
			total += int64(unsafe.Sizeof(MediaAsset{})) +
				int64(len(a.RelPath)+len(a.Fingerprint)+len(a.Container)+len(a.Status)+len(a.ProbeSource))
			for _, st := range a.Streams {
				total += int64(unsafe.Sizeof(MediaStream{})) +
					int64(len(st.Kind)+len(st.Codec)+len(st.Profile)+len(st.Chroma)+
						len(st.ColorSpace)+len(st.ColorTransfer)+len(st.ChannelLayout)+
						len(st.Language)+len(st.Title)+len(st.BlobKey))
			}
			for _, att := range a.Attachments {
				total += int64(unsafe.Sizeof(MediaAttachment{})) +
					int64(len(att.Filename)+len(att.MimeType)+len(att.BlobKey))
			}
		}
		for _, seg := range v.Segments {
			total += int64(unsafe.Sizeof(PlayableSegment{})) + int64(len(seg.PlaylistRef))
		}
	}
	for _, e := range d.Entities {
		total += int64(unsafe.Sizeof(EntityCredit{})) +
			int64(len(e.Kind)+len(e.Name)+len(e.Role)+len(e.CharacterName)+len(e.ImageBlobKey))
	}
	for _, m := range d.Markers {
		total += int64(unsafe.Sizeof(MediaMarker{})) +
			int64(len(m.Kind)+len(m.Title)+len(m.Source))
	}
	return total
}
