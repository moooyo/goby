package identity

import (
	"sync"
	"time"
)

const (
	tokenCacheShards   = 16
	tokenShardCapacity = 1024 // 16,384 active sessions total
)

type cachedSession struct {
	principal  Principal
	expiresAt  time.Time
	lastSeenAt time.Time
}

type tokenCacheShard struct {
	mu      sync.RWMutex
	entries map[[32]byte]cachedSession
	order   [][32]byte
}

// tokenCache is a bounded, sharded in-memory session cache invalidated precisely
// via RevocationCache (user/session/policy scopes) with zero global auth_epoch.
type tokenCache struct {
	shards [tokenCacheShards]tokenCacheShard
}

func newTokenCache() *tokenCache {
	c := &tokenCache{}
	for i := range c.shards {
		c.shards[i].entries = make(map[[32]byte]cachedSession, 64)
	}
	return c
}

func (c *tokenCache) shard(sum [32]byte) *tokenCacheShard {
	return &c.shards[sum[0]&(tokenCacheShards-1)]
}

func (c *tokenCache) get(sum [32]byte) (cachedSession, bool) {
	sh := c.shard(sum)
	sh.mu.RLock()
	entry, ok := sh.entries[sum]
	sh.mu.RUnlock()
	return entry, ok
}

func (c *tokenCache) put(sum [32]byte, entry cachedSession) {
	sh := c.shard(sum)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if _, exists := sh.entries[sum]; exists {
		sh.entries[sum] = entry
		return
	}
	if len(sh.order) >= tokenShardCapacity {
		evict := sh.order[0]
		delete(sh.entries, evict)
		copy(sh.order, sh.order[1:])
		sh.order[len(sh.order)-1] = sum
	} else {
		sh.order = append(sh.order, sum)
	}
	sh.entries[sum] = entry
}

func (c *tokenCache) delete(sum [32]byte) {
	sh := c.shard(sum)
	sh.mu.Lock()
	delete(sh.entries, sum)
	sh.mu.Unlock()
}
