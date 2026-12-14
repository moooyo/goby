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
	defaultDetailCacheTTL = 10 * time.Minute
)

// Every level contains all fields required by lower levels. Only fullDetail
// is eligible for generic item detail APIs. All levels share one cache budget.
type detailLevel uint8

const (
	routeDetail        detailLevel = iota
	sourceDetail                   // summary, versions, parts, assets and streams
	presentationDetail             // also chapters and attachments
	fullDetail                     // also display metadata and entity credits
)

type detailCacheEntry struct {
	level     detailLevel
	itemID    int64
	libraryID int64
	detail    *ItemDetail         // immutable once stored
	delivery  *deliveryProjection // only while full detail is cold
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
// safety TTL, deep-copy isolation, and byte accounting.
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
	v := c.estBytes.Load()
	if v < 0 {
		return 0
	}
	return v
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
	detail, ok := c.snapshot(itemID)
	return cloneItemDetail(detail), ok
}

// snapshot never exposes the cached tree outside catalog. The tree stays
// immutable even after eviction; callers may read it after dropping sh.mu.
func (c *detailCache) snapshot(itemID int64) (*ItemDetail, bool) {
	detail, _, _ := c.lookupLevel(itemID, fullDetail)
	return detail, detail != nil
}

// All projections share one LRU entry, TTL and invalidation epoch. A narrow
// hit is never a hit for a caller that needs the complete media tree.
func (c *detailCache) lookup(itemID int64) (*ItemDetail, *deliveryProjection, uint64) {
	return c.lookupLevel(itemID, routeDetail)
}

func (c *detailCache) lookupLevel(itemID int64, level detailLevel) (*ItemDetail, *deliveryProjection, uint64) {
	if c == nil || itemID <= 0 {
		return nil, nil, 0
	}
	now := c.now()
	sh := c.shard(itemID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	ent := sh.items[itemID]
	if ent == nil {
		return nil, nil, sh.epoch
	}
	if c.ttl > 0 && now.Sub(ent.storedAt) >= c.ttl {
		delete(sh.items, itemID)
		sh.lru.Remove(ent.elem)
		c.estBytes.Add(-ent.estBytes)
		return nil, nil, sh.epoch
	}
	if ent.level < level {
		return nil, nil, sh.epoch
	}
	sh.lru.MoveToFront(ent.elem)
	return ent.detail, ent.delivery, sh.epoch
}

// GetSummary returns a lightweight copy of the cached ItemSummary without
// deep-cloning versions, assets, streams, entities, or markers.
func (c *detailCache) GetSummary(itemID int64) (ItemSummary, bool) {
	detail, _, _ := c.lookupLevel(itemID, sourceDetail)
	if detail == nil {
		return ItemSummary{}, false
	}
	return copyStaticSummary(detail), true
}

func copyStaticSummary(detail *ItemDetail) ItemSummary {
	it := detail.ItemSummary
	it.Tags = slices.Clone(it.Tags)
	return it
}

func (c *detailCache) Set(detail *ItemDetail) {
	c.setInternal(detail, 0, false, false)
}

// SetImmutableIfEpoch stores an already-cloned, immutable ItemDetail snapshot
// (with cleared UserState) without paying a second deep-clone.
func (c *detailCache) SetImmutableIfEpoch(detail *ItemDetail, expectedEpoch uint64) {
	c.setInternal(detail, expectedEpoch, true, true)
}

func (c *detailCache) setInternal(detail *ItemDetail, expectedEpoch uint64, checkEpoch bool, alreadyImmutable bool) {
	if c == nil || detail == nil || detail.ID <= 0 {
		return
	}
	var stored *ItemDetail
	if alreadyImmutable {
		stored = detail
	} else {
		stored = cloneItemDetail(detail)
		stored.UserState = UserItemSummary{} // UserState is always overlaid per-user on read.
	}
	c.publishDetail(stored, fullDetail, expectedEpoch, checkEpoch)
}

func (c *detailCache) publishDetail(stored *ItemDetail, level detailLevel, expectedEpoch uint64, checkEpoch bool) {
	c.publish(&detailCacheEntry{level: level, itemID: stored.ID, libraryID: stored.LibraryID, detail: stored,
		estBytes: estimateItemDetailBytes(stored)}, expectedEpoch, checkEpoch)
}

func (c *detailCache) publishDelivery(itemID int64, route *deliveryProjection, epoch uint64) {
	if c == nil || route == nil || itemID <= 0 {
		return
	}
	est := int64(unsafe.Sizeof(detailCacheEntry{}) + unsafe.Sizeof(*route) + 64)
	est += int64(cap(route.assets)) * int64(unsafe.Sizeof(DeliveryAsset{}))
	for _, a := range route.assets {
		est += int64(len(a.RelPath) + len(a.Container))
	}
	for _, tag := range route.policy.Tags {
		est += 16 + int64(len(tag))
	}
	c.publish(&detailCacheEntry{itemID: itemID, libraryID: route.policy.LibraryID, delivery: route, estBytes: est}, epoch, true)
}

func (c *detailCache) publish(ent *detailCacheEntry, expectedEpoch uint64, checkEpoch bool) {
	ent.storedAt = c.now()
	sh := c.shard(ent.itemID)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if checkEpoch && sh.epoch != expectedEpoch {
		return
	}
	if old := sh.items[ent.itemID]; old != nil {
		// A late narrow lookup cannot downgrade a richer entry or extend its TTL.
		if ent.level < old.level || ent.level == routeDetail {
			return
		}
		ent.elem = old.elem
		ent.elem.Value = ent
		sh.items[ent.itemID] = ent
		sh.lru.MoveToFront(ent.elem)
		c.estBytes.Add(ent.estBytes - old.estBytes)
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
	ent.elem = sh.lru.PushFront(ent)
	sh.items[ent.itemID] = ent
	c.estBytes.Add(ent.estBytes)
}

func (c *detailCache) InvalidateItem(itemID int64) {
	if c != nil && itemID > 0 {
		c.invalidateShard(c.shard(itemID), []int64{itemID})
	}
}

// Avoid an unbounded deduplication map and one lock round trip per ID
// during scans. Only hold a shard for a small fixed group of lookups.
func (c *detailCache) invalidateItems(ids []int64) {
	if len(ids) < detailCacheShards {
		for _, id := range ids {
			c.InvalidateItem(id)
		}
		return
	}
	var buckets [detailCacheShards][32]int64
	var counts [detailCacheShards]int
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		i := detailShardIndex(id)
		buckets[i][counts[i]] = id
		counts[i]++
		if counts[i] == len(buckets[i]) {
			c.invalidateShard(&c.shards[i], buckets[i][:])
			counts[i] = 0
		}
	}
	for i, n := range counts {
		if n != 0 {
			c.invalidateShard(&c.shards[i], buckets[i][:n])
		}
	}
}

func (c *detailCache) invalidateShard(sh *detailCacheShard, ids []int64) {
	sh.mu.Lock()
	sh.epoch++
	var freed int64
	for _, id := range ids {
		if ent := sh.items[id]; ent != nil {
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
// It batches all []string slices and nested MediaVersion sub-slices into
// contiguous slab allocations with 3-index cap isolation to minimize heap churn.
func cloneItemDetail(src *ItemDetail) *ItemDetail {
	return cloneDetailLevel(src, fullDetail)
}

func cloneDetailLevel(src *ItemDetail, level detailLevel) *ItemDetail {
	if src == nil {
		return nil
	}
	if level < fullDetail {
		view := ItemDetail{ItemSummary: src.ItemSummary, Tags: src.Tags, Versions: src.Versions}
		if level >= presentationDetail {
			view.Markers = src.Markers
		}
		src = &view
	}
	cp := *src

	// Batch ItemSummary.Tags, Genres, Tags, and Studios into one backing []string slab.
	totalStrs := len(src.ItemSummary.Tags) + len(src.Genres) + len(src.Tags) + len(src.Studios)
	if totalStrs > 0 {
		buf := make([]string, totalStrs)
		off := 0
		if n := len(src.ItemSummary.Tags); n > 0 {
			copy(buf[off:off+n], src.ItemSummary.Tags)
			cp.ItemSummary.Tags = buf[off : off+n : off+n]
			off += n
		} else if src.ItemSummary.Tags != nil {
			cp.ItemSummary.Tags = []string{}
		}
		if n := len(src.Genres); n > 0 {
			copy(buf[off:off+n], src.Genres)
			cp.Genres = buf[off : off+n : off+n]
			off += n
		} else if src.Genres != nil {
			cp.Genres = []string{}
		}
		if n := len(src.Tags); n > 0 {
			copy(buf[off:off+n], src.Tags)
			cp.Tags = buf[off : off+n : off+n]
			off += n
		} else if src.Tags != nil {
			cp.Tags = []string{}
		}
		if n := len(src.Studios); n > 0 {
			copy(buf[off:off+n], src.Studios)
			cp.Studios = buf[off : off+n : off+n]
		} else if src.Studios != nil {
			cp.Studios = []string{}
		}
	} else {
		if src.ItemSummary.Tags != nil {
			cp.ItemSummary.Tags = []string{}
		}
		if src.Genres != nil {
			cp.Genres = []string{}
		}
		if src.Tags != nil {
			cp.Tags = []string{}
		}
		if src.Studios != nil {
			cp.Studios = []string{}
		}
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

	if len(src.Versions) > 0 {
		var totalAssets, totalStreams, totalAttach, totalSegs int
		for i := range src.Versions {
			v := &src.Versions[i]
			totalAssets += len(v.Assets)
			totalSegs += len(v.Segments)
			for j := range v.Assets {
				totalStreams += len(v.Assets[j].Streams)
				if level >= presentationDetail {
					totalAttach += len(v.Assets[j].Attachments)
				}
			}
		}

		cp.Versions = make([]MediaVersion, len(src.Versions))
		var assetBuf []MediaAsset
		if totalAssets > 0 {
			assetBuf = make([]MediaAsset, totalAssets)
		}
		var streamBuf []MediaStream
		if totalStreams > 0 {
			streamBuf = make([]MediaStream, totalStreams)
		}
		var attachBuf []MediaAttachment
		if totalAttach > 0 {
			attachBuf = make([]MediaAttachment, totalAttach)
		}
		var segBuf []PlayableSegment
		if totalSegs > 0 {
			segBuf = make([]PlayableSegment, totalSegs)
		}

		aOff, stOff, attOff, segOff := 0, 0, 0, 0
		for i := range src.Versions {
			v := &src.Versions[i]
			vCopy := *v
			if n := len(v.Assets); n > 0 {
				dstAssets := assetBuf[aOff : aOff+n : aOff+n]
				aOff += n
				for j := range v.Assets {
					a := &v.Assets[j]
					aCopy := *a
					if sn := len(a.Streams); sn > 0 {
						copy(streamBuf[stOff:stOff+sn], a.Streams)
						aCopy.Streams = streamBuf[stOff : stOff+sn : stOff+sn]
						stOff += sn
					} else if a.Streams != nil {
						aCopy.Streams = []MediaStream{}
					}
					if level < presentationDetail {
						aCopy.Attachments = nil
					} else if an := len(a.Attachments); an > 0 {
						copy(attachBuf[attOff:attOff+an], a.Attachments)
						aCopy.Attachments = attachBuf[attOff : attOff+an : attOff+an]
						attOff += an
					} else if a.Attachments != nil {
						aCopy.Attachments = []MediaAttachment{}
					}
					dstAssets[j] = aCopy
				}
				vCopy.Assets = dstAssets
			} else if v.Assets != nil {
				vCopy.Assets = []MediaAsset{}
			}
			if gn := len(v.Segments); gn > 0 {
				copy(segBuf[segOff:segOff+gn], v.Segments)
				vCopy.Segments = segBuf[segOff : segOff+gn : segOff+gn]
				segOff += gn
			} else if v.Segments != nil {
				vCopy.Segments = []PlayableSegment{}
			}
			cp.Versions[i] = vCopy
		}
	} else if src.Versions != nil {
		cp.Versions = []MediaVersion{}
	}

	if len(src.Entities) > 0 {
		cp.Entities = make([]EntityCredit, len(src.Entities))
		copy(cp.Entities, src.Entities)
	} else if src.Entities != nil {
		cp.Entities = []EntityCredit{}
	}
	if len(src.Markers) > 0 {
		cp.Markers = make([]MediaMarker, len(src.Markers))
		copy(cp.Markers, src.Markers)
	} else if src.Markers != nil {
		cp.Markers = []MediaMarker{}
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
		len(d.PosterURL) + len(d.BackdropURL) +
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
	for k, v := range d.ArtworkURLs {
		total += 48 + int64(len(k)) + int64(len(v))
	}
	for k := range d.Ratings {
		total += 40 + int64(len(k))
	}
	for _, v := range d.Versions {
		total += int64(unsafe.Sizeof(MediaVersion{})) + int64(len(v.Label)+len(v.Key))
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
			int64(len(e.Kind)+len(e.Name)+len(e.Role)+len(e.CharacterName)+len(e.ImageBlobKey)+len(e.ImageURL))
	}
	for _, m := range d.Markers {
		total += int64(unsafe.Sizeof(MediaMarker{})) +
			int64(len(m.Kind)+len(m.Title)+len(m.Source))
	}
	return total
}
