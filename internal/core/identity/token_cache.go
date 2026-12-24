package identity

import (
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cache"
)

const (
	tokenCacheShards   = 64
	tokenShardCapacity = 1024 // 65,536 active sessions total
)

// cachedSession stores an immutable resolved Principal plus atomic lastSeenAt
// tracking so hot ResolveToken hits require neither an exclusive write lock nor
// a per-request User.Clone().
type cachedSession struct {
	principal      Principal
	expiresAt      time.Time
	cachedUntil    time.Time
	lastSeenAtNano *atomic.Int64
}

func newCachedSession(principal Principal, expiresAt, cachedUntil, lastSeenAt time.Time) cachedSession {
	if principal.ExpiresAt.IsZero() && !expiresAt.IsZero() {
		principal.ExpiresAt = expiresAt
	}
	ts := &atomic.Int64{}
	ts.Store(lastSeenAt.UnixNano())
	return cachedSession{
		principal:      principal,
		expiresAt:      expiresAt,
		cachedUntil:    cachedUntil,
		lastSeenAtNano: ts,
	}
}

// tokenCache is a bounded, 64-sharded read-lock-free SIEVE session cache gated
// by both RevocationCache (user/session/policy scopes) and a per-entry
// cachedUntil revalidation deadline.
type tokenCache struct {
	inner *cache.ShardedSIEVE[[32]byte, cachedSession]
}

func hashTokenSum(sum [32]byte) uint64 {
	return uint64(sum[0])
}

func newTokenCache() *tokenCache {
	return newTokenCacheWithCapacity(tokenShardCapacity)
}

func newTokenCacheWithCapacity(shardCap int) *tokenCache {
	if shardCap <= 0 {
		shardCap = tokenShardCapacity
	}
	return &tokenCache{
		inner: cache.NewShardedSIEVE[[32]byte, cachedSession](tokenCacheShards, shardCap*tokenCacheShards, hashTokenSum),
	}
}

func (c *tokenCache) get(sum [32]byte) (cachedSession, bool) {
	if c == nil {
		return cachedSession{}, false
	}
	return c.inner.Get(sum, 0)
}

func (c *tokenCache) put(sum [32]byte, entry cachedSession) {
	if c == nil {
		return
	}
	if entry.lastSeenAtNano == nil {
		entry.lastSeenAtNano = &atomic.Int64{}
	}
	c.inner.Put(sum, entry, 0)
}

func (c *tokenCache) delete(sum [32]byte) {
	if c == nil {
		return
	}
	c.inner.Delete(sum)
}

// DeleteUser evicts all cached session entries belonging to userID across all shards.
func (c *tokenCache) DeleteUser(userID int64) {
	if c == nil || userID <= 0 {
		return
	}
	c.inner.DeleteIf(func(_ [32]byte, v cachedSession) bool {
		return v.principal.User.ID == userID
	})
}

func (c *tokenCache) stats() (mapLen, listLen int) {
	if c == nil {
		return 0, 0
	}
	n := c.inner.Len()
	return n, n
}
