package catalog

import (
	"container/list"
	"slices"
	"sync"
	"time"
)

const (
	userSetCacheShards     = 16
	defaultUserSetCacheCap = 2048
	defaultUserSetCacheTTL = 15 * time.Second
)

type userSetKind uint8

const (
	userSetWatched  userSetKind = 1
	userSetFavorite userSetKind = 2
)

type userSetCacheKey struct {
	userID   int64
	kind     userSetKind
	libsHash uint64
}

type userSetFlightKey struct {
	cacheKey userSetCacheKey
	catGen   uint64
	psGen    uint64
}

type userSetCacheEntry struct {
	key      userSetCacheKey
	libIDs   []int64
	catGen   uint64
	psGen    uint64
	storedAt time.Time
	ids      []int64 // immutable sorted, deduplicated item IDs
	elem     *list.Element
}

type userSetCacheShard struct {
	mu    sync.Mutex
	cap   int
	items map[userSetCacheKey]*userSetCacheEntry
	lru   *list.List
}

// userStateSetCache is a 16-shard bounded LRU cache for sparse per-user
// watched/favorite item ID sets injected into Tantivy GridQuery requests.
// Entries are fenced by (catGen, psGen) + safety TTL so repeated pagination
// of Watched/Unwatched/Favorite grids avoids hitting PostgreSQL while staying
// immediately consistent on any local playstate or catalog mutation.
type userStateSetCache struct {
	shards [userSetCacheShards]userSetCacheShard
	ttl    time.Duration
	now    func() time.Time
}

func newUserStateSetCache(totalCap int) *userStateSetCache {
	return newUserStateSetCacheWithOptions(totalCap, defaultUserSetCacheTTL, time.Now)
}

func newUserStateSetCacheWithOptions(totalCap int, ttl time.Duration, now func() time.Time) *userStateSetCache {
	if totalCap <= 0 {
		totalCap = defaultUserSetCacheCap
	}
	if ttl <= 0 {
		ttl = defaultUserSetCacheTTL
	}
	if now == nil {
		now = time.Now
	}
	perShard := (totalCap + userSetCacheShards - 1) / userSetCacheShards
	if perShard < 1 {
		perShard = 1
	}
	c := &userStateSetCache{
		ttl: ttl,
		now: now,
	}
	for i := range c.shards {
		c.shards[i] = userSetCacheShard{
			cap:   perShard,
			items: make(map[userSetCacheKey]*userSetCacheEntry, min(perShard, 32)),
			lru:   list.New(),
		}
	}
	return c
}

func (c *userStateSetCache) shard(key userSetCacheKey) *userSetCacheShard {
	h := uint64(key.userID) ^ (uint64(key.kind) * 0x9e3779b97f4a7c15) ^ key.libsHash
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &c.shards[h&(userSetCacheShards-1)]
}

func (c *userStateSetCache) Get(key userSetCacheKey, sortedLibs []int64, catGen, psGen uint64) ([]int64, bool) {
	if c == nil || key.userID <= 0 {
		return nil, false
	}
	sh := c.shard(key)
	now := c.now()
	sh.mu.Lock()
	defer sh.mu.Unlock()

	e, ok := sh.items[key]
	if !ok {
		return nil, false
	}
	if e.catGen != catGen || e.psGen != psGen || now.Sub(e.storedAt) >= c.ttl || !slices.Equal(e.libIDs, sortedLibs) {
		sh.lru.Remove(e.elem)
		delete(sh.items, key)
		return nil, false
	}
	sh.lru.MoveToFront(e.elem)
	return e.ids, true
}

func (c *userStateSetCache) Set(key userSetCacheKey, sortedLibs []int64, catGen, psGen uint64, ids []int64) {
	if c == nil || key.userID <= 0 {
		return
	}
	sh := c.shard(key)
	now := c.now()
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if e, ok := sh.items[key]; ok {
		e.libIDs = slices.Clone(sortedLibs)
		e.catGen = catGen
		e.psGen = psGen
		e.storedAt = now
		e.ids = ids
		sh.lru.MoveToFront(e.elem)
		return
	}
	e := &userSetCacheEntry{
		key:      key,
		libIDs:   slices.Clone(sortedLibs),
		catGen:   catGen,
		psGen:    psGen,
		storedAt: now,
		ids:      ids,
	}
	e.elem = sh.lru.PushFront(e)
	sh.items[key] = e
	for len(sh.items) > sh.cap {
		back := sh.lru.Back()
		if back == nil {
			break
		}
		old := back.Value.(*userSetCacheEntry)
		sh.lru.Remove(back)
		delete(sh.items, old.key)
	}
}

func normalizeSortedUniqueIDs(ids []int64) []int64 {
	if len(ids) <= 1 {
		return ids
	}
	if !slices.IsSorted(ids) {
		slices.Sort(ids)
	}
	return slices.Compact(ids)
}
