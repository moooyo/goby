package identity

import (
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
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

type cachedUserAccess struct {
	policyVersion int32
	authGen       int64
	access        catalog.UserAccess
}

// UserAccessCache is a bounded, sharded SIEVE cache mapping user IDs to their
// epoch-tagged catalog.UserAccess snapshots backed by kernel/cache.ShardedSIEVE.
type UserAccessCache struct {
	inner *cache.ShardedSIEVE[int64, cachedUserAccess]
}

// NewUserAccessCache constructs a UserAccessCache backed by ShardedSIEVE.
func NewUserAccessCache(shards, totalCapacity int) *UserAccessCache {
	return &UserAccessCache{
		inner: cache.NewShardedSIEVE[int64, cachedUserAccess](shards, totalCapacity, func(userID int64) uint64 {
			h := uint64(userID) * 0x9e3779b97f4a7c15
			return h ^ (h >> 33)
		}),
	}
}

// Remember returns the cached catalog.UserAccess for u when (PolicyVersion, AuthGen)
// matches, or computes and inserts a fresh snapshot.
func (c *UserAccessCache) Remember(u User) catalog.UserAccess {
	if c == nil || c.inner == nil || u.ID <= 0 || u.Disabled {
		return u.CatalogAccess()
	}
	if cur, ok := c.inner.Get(u.ID, 0); ok && cur.policyVersion == u.PolicyVersion && cur.authGen == u.AuthGen {
		return cur.access
	}
	entry := cachedUserAccess{
		policyVersion: u.PolicyVersion,
		authGen:       u.AuthGen,
		access:        u.CatalogAccess(),
	}
	c.inner.Put(u.ID, entry, 0)
	return entry.access
}

// Lookup returns a cached catalog.UserAccess if userID is present and matches
// the requested policyVersion and authGen.
func (c *UserAccessCache) Lookup(userID int64, policyVersion int32, authGen int64, allowZeroPolicy bool) (catalog.UserAccess, bool) {
	if c == nil || c.inner == nil || userID <= 0 {
		return catalog.UserAccess{}, false
	}
	entry, ok := c.inner.Get(userID, 0)
	if !ok {
		return catalog.UserAccess{}, false
	}
	if authGen > 0 && entry.authGen > 0 && authGen != entry.authGen {
		return catalog.UserAccess{}, false
	}
	if (!allowZeroPolicy || policyVersion > 0) && policyVersion != entry.policyVersion {
		return catalog.UserAccess{}, false
	}
	return entry.access, true
}

// Delete removes userID from the cache.
func (c *UserAccessCache) Delete(userID int64) {
	if c == nil || c.inner == nil || userID <= 0 {
		return
	}
	c.inner.Delete(userID)
}

// Len returns the current number of cached entries across all shards.
func (c *UserAccessCache) Len() int {
	if c == nil || c.inner == nil {
		return 0
	}
	return c.inner.Len()
}
