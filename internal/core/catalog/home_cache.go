package catalog

import (
	"container/list"
	"slices"
	"sync"
	"time"
)

const (
	homeCacheShards     = 16
	defaultHomeCacheCap = 2048 // 128 entries per shard
	defaultHomeCacheTTL = 15 * time.Second
	playstateGenBuckets = 4096
	libraryGenBuckets   = 256
)

type homeCacheKind uint8

const (
	homeKindFull   homeCacheKind = 1
	homeKindResume homeCacheKind = 2
	homeKindNextUp homeCacheKind = 3
	homeKindLatest homeCacheKind = 4
)

type homeCacheKey struct {
	userID   int64
	kind     homeCacheKind
	allLibs  bool
	limit    int
	libsHash uint64
}

type homeFlightKey struct {
	cacheKey homeCacheKey
	catGen   uint64
	psGen    uint64
}

type homeCacheEntry struct {
	key      homeCacheKey
	libIDs   []int64
	catGen   uint64
	psGen    uint64
	storedAt time.Time
	full     HomeResult
	items    []ItemSummary
	elem     *list.Element
}

type homeCacheShard struct {
	mu    sync.Mutex
	cap   int
	items map[homeCacheKey]*homeCacheEntry
	lru   *list.List
}

// userHomeCache is a 16-shard bounded per-user LRU cache for PostgreSQL-direct
// Home queries with short TTL and generation-fenced invalidation.
type userHomeCache struct {
	shards [homeCacheShards]homeCacheShard
	ttl    time.Duration
	now    func() time.Time
}

func newUserHomeCache(totalCap int) *userHomeCache {
	return newUserHomeCacheWithOptions(totalCap, defaultHomeCacheTTL, time.Now)
}

func newUserHomeCacheWithOptions(totalCap int, ttl time.Duration, now func() time.Time) *userHomeCache {
	if totalCap <= 0 {
		totalCap = defaultHomeCacheCap
	}
	if ttl <= 0 {
		ttl = defaultHomeCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	perShard := (totalCap + homeCacheShards - 1) / homeCacheShards
	if perShard < 1 {
		perShard = 1
	}
	c := &userHomeCache{
		ttl: ttl,
		now: now,
	}
	for i := range c.shards {
		c.shards[i] = homeCacheShard{
			cap:   perShard,
			items: make(map[homeCacheKey]*homeCacheEntry, min(perShard, 32)),
			lru:   list.New(),
		}
	}
	return c
}

func (c *userHomeCache) shard(key homeCacheKey) *homeCacheShard {
	h := uint64(key.userID) ^ (uint64(key.kind) * 0x9e3779b97f4a7c15)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &c.shards[h&(homeCacheShards-1)]
}

func hashLibraryIDs(sortedLibs []int64) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	h ^= uint64(len(sortedLibs))
	h *= prime64
	for _, id := range sortedLibs {
		v := uint64(id)
		h ^= v
		h *= prime64
		h ^= v >> 32
		h *= prime64
	}
	return h
}

func cloneItemSummaries(src []ItemSummary) []ItemSummary {
	if len(src) == 0 {
		return nil
	}
	out := slices.Clone(src)
	for i := range out {
		out[i].Tags = slices.Clone(out[i].Tags)
	}
	return out
}

func cloneLibraryViews(src []LibraryView) []LibraryView {
	if len(src) == 0 {
		return nil
	}
	return append([]LibraryView(nil), src...)
}

func cloneHomeResult(src HomeResult) HomeResult {
	return HomeResult{
		Views:  cloneLibraryViews(src.Views),
		Resume: cloneItemSummaries(src.Resume),
		NextUp: cloneItemSummaries(src.NextUp),
		Latest: cloneItemSummaries(src.Latest),
	}
}

// Len returns the total number of cached entries across all shards.
func (c *userHomeCache) Len() int {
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

func (c *userHomeCache) GetFull(key homeCacheKey, sortedLibs []int64, catGen, psGen uint64) (HomeResult, bool) {
	if c == nil {
		return HomeResult{}, false
	}
	now := c.now()
	sh := c.shard(key)
	sh.mu.Lock()
	ent, ok := sh.items[key]
	if !ok {
		sh.mu.Unlock()
		return HomeResult{}, false
	}
	if (c.ttl > 0 && now.Sub(ent.storedAt) >= c.ttl) || ent.catGen != catGen || ent.psGen != psGen {
		delete(sh.items, key)
		sh.lru.Remove(ent.elem)
		sh.mu.Unlock()
		return HomeResult{}, false
	}
	if !slices.Equal(ent.libIDs, sortedLibs) {
		sh.mu.Unlock()
		return HomeResult{}, false
	}
	sh.lru.MoveToFront(ent.elem)
	snapshot := ent.full
	sh.mu.Unlock()
	return cloneHomeResult(snapshot), true
}

func (c *userHomeCache) SetFull(key homeCacheKey, sortedLibs []int64, catGen, psGen uint64, res HomeResult) {
	if c == nil {
		return
	}
	cloned := cloneHomeResult(res)
	libsCopy := slices.Clone(sortedLibs)
	now := c.now()

	sh := c.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if existing, ok := sh.items[key]; ok {
		if slices.Equal(existing.libIDs, libsCopy) && (existing.catGen > catGen || existing.psGen > psGen) {
			return
		}
		existing.libIDs = libsCopy
		existing.catGen = catGen
		existing.psGen = psGen
		existing.storedAt = now
		existing.full = cloned
		existing.items = nil
		sh.lru.MoveToFront(existing.elem)
		return
	}

	if len(sh.items) >= sh.cap {
		if tail := sh.lru.Back(); tail != nil {
			evicted := tail.Value.(*homeCacheEntry)
			delete(sh.items, evicted.key)
			sh.lru.Remove(tail)
		}
	}

	ent := &homeCacheEntry{
		key:      key,
		libIDs:   libsCopy,
		catGen:   catGen,
		psGen:    psGen,
		storedAt: now,
		full:     cloned,
	}
	ent.elem = sh.lru.PushFront(ent)
	sh.items[key] = ent
}

func (c *userHomeCache) GetSection(key homeCacheKey, sortedLibs []int64, catGen, psGen uint64) ([]ItemSummary, bool) {
	if c == nil {
		return nil, false
	}
	now := c.now()
	sh := c.shard(key)
	sh.mu.Lock()
	ent, ok := sh.items[key]
	if !ok {
		sh.mu.Unlock()
		return nil, false
	}
	if (c.ttl > 0 && now.Sub(ent.storedAt) >= c.ttl) || ent.catGen != catGen || ent.psGen != psGen {
		delete(sh.items, key)
		sh.lru.Remove(ent.elem)
		sh.mu.Unlock()
		return nil, false
	}
	if !slices.Equal(ent.libIDs, sortedLibs) {
		sh.mu.Unlock()
		return nil, false
	}
	sh.lru.MoveToFront(ent.elem)
	snapshot := ent.items
	sh.mu.Unlock()
	return cloneItemSummaries(snapshot), true
}

func (c *userHomeCache) SetSection(key homeCacheKey, sortedLibs []int64, catGen, psGen uint64, items []ItemSummary) {
	if c == nil {
		return
	}
	cloned := cloneItemSummaries(items)
	libsCopy := slices.Clone(sortedLibs)
	now := c.now()

	sh := c.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if existing, ok := sh.items[key]; ok {
		if slices.Equal(existing.libIDs, libsCopy) && (existing.catGen > catGen || existing.psGen > psGen) {
			return
		}
		existing.libIDs = libsCopy
		existing.catGen = catGen
		existing.psGen = psGen
		existing.storedAt = now
		existing.full = HomeResult{}
		existing.items = cloned
		sh.lru.MoveToFront(existing.elem)
		return
	}

	if len(sh.items) >= sh.cap {
		if tail := sh.lru.Back(); tail != nil {
			evicted := tail.Value.(*homeCacheEntry)
			delete(sh.items, evicted.key)
			sh.lru.Remove(tail)
		}
	}

	ent := &homeCacheEntry{
		key:      key,
		libIDs:   libsCopy,
		catGen:   catGen,
		psGen:    psGen,
		storedAt: now,
		items:    cloned,
	}
	ent.elem = sh.lru.PushFront(ent)
	sh.items[key] = ent
}
