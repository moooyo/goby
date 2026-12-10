package identity

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/bus"
)

type policyRevocation struct {
	minEpoch    int32
	expiresNano int64
}

// RevocationCache is a compact, low-contention in-memory revocation table checked
// on the hot media ticket verification path with zero database round trips.
type RevocationCache struct {
	// activeCount enables an atomic lock-free fast path when no revocations are active.
	activeCount atomic.Int64

	mu       sync.RWMutex
	users    map[int64]int64
	sessions map[int64]int64
	policies map[int64]policyRevocation
}

// NewRevocationCache allocates an empty RevocationCache.
func NewRevocationCache() *RevocationCache {
	return &RevocationCache{
		users:    make(map[int64]int64),
		sessions: make(map[int64]int64),
		policies: make(map[int64]policyRevocation),
	}
}

// Subscribe attaches the cache to bus.TopicRevocation so cross-node revocations
// are applied within milliseconds. It returns an idempotent unsubscribe function.
func (c *RevocationCache) Subscribe(eventBus bus.Bus) func() {
	if c == nil || eventBus == nil {
		return func() {}
	}
	return eventBus.Subscribe(bus.TopicRevocation, func(_ context.Context, ev bus.Event) {
		if len(ev.Payload) == 0 {
			return
		}
		var entry RevocationEntry
		if err := json.Unmarshal(ev.Payload, &entry); err != nil {
			return
		}
		if entry.Clear {
			if entry.Scope == RevocationUser {
				c.ClearUser(entry.TargetID)
			}
			return
		}
		c.Record(entry)
	})
}

// Record inserts or monotonically extends a revocation entry.
func (c *RevocationCache) Record(entry RevocationEntry) {
	if c == nil || entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
		return
	}
	expNano := entry.ExpiresAt.UTC().UnixNano()

	c.mu.Lock()
	c.recordLocked(entry.Scope, entry.TargetID, entry.MinEpoch, expNano)
	c.activeCount.Store(int64(len(c.users) + len(c.sessions) + len(c.policies)))
	c.mu.Unlock()
}

// LoadSnapshot merges a batch of active revocation entries (for example during
// node startup or bus reconnect) using the same monotonic update rules as Record.
func (c *RevocationCache) LoadSnapshot(entries []RevocationEntry) {
	if c == nil || len(entries) == 0 {
		return
	}
	c.mu.Lock()
	for _, entry := range entries {
		if entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
			continue
		}
		c.recordLocked(entry.Scope, entry.TargetID, entry.MinEpoch, entry.ExpiresAt.UTC().UnixNano())
	}
	c.activeCount.Store(int64(len(c.users) + len(c.sessions) + len(c.policies)))
	c.mu.Unlock()
}

func (c *RevocationCache) recordLocked(scope RevocationScope, targetID int64, minEpoch int32, expNano int64) {
	switch scope {
	case RevocationUser:
		if cur, ok := c.users[targetID]; !ok || expNano > cur {
			c.users[targetID] = expNano
		}
	case RevocationSession:
		if cur, ok := c.sessions[targetID]; !ok || expNano > cur {
			c.sessions[targetID] = expNano
		}
	case RevocationPolicy:
		cur, ok := c.policies[targetID]
		if !ok {
			c.policies[targetID] = policyRevocation{minEpoch: minEpoch, expiresNano: expNano}
			return
		}
		if minEpoch > cur.minEpoch {
			cur.minEpoch = minEpoch
		}
		if expNano > cur.expiresNano {
			cur.expiresNano = expNano
		}
		c.policies[targetID] = cur
	}
}

// ClearUser removes any active user-scoped revocation for userID (for example
// when a previously disabled account is explicitly re-enabled).
func (c *RevocationCache) ClearUser(userID int64) {
	if c == nil || userID <= 0 {
		return
	}
	c.mu.Lock()
	if _, ok := c.users[userID]; ok {
		delete(c.users, userID)
		c.activeCount.Store(int64(len(c.users) + len(c.sessions) + len(c.policies)))
	}
	c.mu.Unlock()
}

// PruneExpired removes all entries whose expiry is at or before now and returns
// the number of removed entries.
func (c *RevocationCache) PruneExpired(now time.Time) int {
	if c == nil {
		return 0
	}
	nowNano := now.UTC().UnixNano()
	pruned := 0

	c.mu.Lock()
	for id, exp := range c.users {
		if exp <= nowNano {
			delete(c.users, id)
			pruned++
		}
	}
	for id, exp := range c.sessions {
		if exp <= nowNano {
			delete(c.sessions, id)
			pruned++
		}
	}
	for id, pol := range c.policies {
		if pol.expiresNano <= nowNano {
			delete(c.policies, id)
			pruned++
		}
	}
	c.activeCount.Store(int64(len(c.users) + len(c.sessions) + len(c.policies)))
	c.mu.Unlock()
	return pruned
}

// IsTicketRevoked reports whether claims have been invalidated by an active user,
// session, or policy-version revocation at time now.
func (c *RevocationCache) IsTicketRevoked(claims ticket.Claims, now time.Time) bool {
	if c == nil || c.activeCount.Load() == 0 {
		return false
	}
	nowNano := now.UTC().UnixNano()

	c.mu.RLock()
	defer c.mu.RUnlock()

	if exp, ok := c.users[claims.UserID]; ok && exp > nowNano {
		return true
	}
	if claims.SessionID > 0 {
		if exp, ok := c.sessions[claims.SessionID]; ok && exp > nowNano {
			return true
		}
	}
	if pol, ok := c.policies[claims.UserID]; ok && pol.expiresNano > nowNano && claims.PolicyVersion < pol.minEpoch {
		return true
	}
	return false
}

// Len returns the total number of stored entries currently tracked in the cache.
func (c *RevocationCache) Len() int {
	if c == nil {
		return 0
	}
	return int(c.activeCount.Load())
}
