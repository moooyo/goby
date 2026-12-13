package identity

import (
	"container/list"
	"sync"
	"time"
)

const (
	tokenCacheShards   = 16
	tokenShardCapacity = 1024 // 16,384 active sessions total
)

type cachedSession struct {
	principal   Principal
	expiresAt   time.Time
	cachedUntil time.Time
	lastSeenAt  time.Time
}

type tokenCacheItem struct {
	key   [32]byte
	value cachedSession
}

type tokenCacheShard struct {
	mu      sync.Mutex
	entries map[[32]byte]*list.Element
	lru     *list.List // front = most recently used, back = least recently used
}

// tokenCache is a bounded, sharded LRU in-memory session cache gated by both
// RevocationCache (user/session/policy scopes) and a short per-entry cachedUntil
// revalidation deadline.
type tokenCache struct {
	shardCap int
	shards   [tokenCacheShards]tokenCacheShard
}

func newTokenCache() *tokenCache {
	return newTokenCacheWithCapacity(tokenShardCapacity)
}

func newTokenCacheWithCapacity(shardCap int) *tokenCache {
	if shardCap <= 0 {
		shardCap = tokenShardCapacity
	}
	c := &tokenCache{shardCap: shardCap}
	for i := range c.shards {
		c.shards[i].entries = make(map[[32]byte]*list.Element, min(shardCap, 64))
		c.shards[i].lru = list.New()
	}
	return c
}

func (c *tokenCache) shard(sum [32]byte) *tokenCacheShard {
	return &c.shards[sum[0]&(tokenCacheShards-1)]
}

func (c *tokenCache) get(sum [32]byte) (cachedSession, bool) {
	sh := c.shard(sum)
	sh.mu.Lock()
	elem, ok := sh.entries[sum]
	if !ok {
		sh.mu.Unlock()
		return cachedSession{}, false
	}
	sh.lru.MoveToFront(elem)
	entry := elem.Value.(*tokenCacheItem).value
	sh.mu.Unlock()
	return entry, true
}

func (c *tokenCache) put(sum [32]byte, entry cachedSession) {
	sh := c.shard(sum)
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if elem, exists := sh.entries[sum]; exists {
		elem.Value.(*tokenCacheItem).value = entry
		sh.lru.MoveToFront(elem)
		return
	}
	if sh.lru.Len() >= c.shardCap {
		if back := sh.lru.Back(); back != nil {
			evicted := back.Value.(*tokenCacheItem)
			delete(sh.entries, evicted.key)
			sh.lru.Remove(back)
		}
	}
	elem := sh.lru.PushFront(&tokenCacheItem{key: sum, value: entry})
	sh.entries[sum] = elem
}

func (c *tokenCache) delete(sum [32]byte) {
	sh := c.shard(sum)
	sh.mu.Lock()
	if elem, ok := sh.entries[sum]; ok {
		sh.lru.Remove(elem)
		delete(sh.entries, sum)
	}
	sh.mu.Unlock()
}

// DeleteUser evicts all cached session entries belonging to userID across all shards.
func (c *tokenCache) DeleteUser(userID int64) {
	if c == nil || userID <= 0 {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for k, elem := range sh.entries {
			if elem.Value.(*tokenCacheItem).value.principal.User.ID == userID {
				sh.lru.Remove(elem)
				delete(sh.entries, k)
			}
		}
		sh.mu.Unlock()
	}
}

func (c *tokenCache) stats() (mapLen, listLen int) {
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		mapLen += len(sh.entries)
		listLen += sh.lru.Len()
		sh.mu.Unlock()
	}
	return mapLen, listLen
}
