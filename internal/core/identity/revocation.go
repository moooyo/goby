package identity

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/bus"
)

var (
	// ErrRevoked indicates that a ticket or session has been revoked or carries a
	// stale/missing monotonic authorization generation.
	ErrRevoked = errors.New("identity: ticket revoked")
)

type policyRevocation struct {
	minEpoch    int32
	expiresNano int64
}

// RevocationCache is a compact, low-contention in-memory authorization and
// revocation table checked on the hot media ticket verification path with zero
// database round trips. User/policy state converges monotonically via UserAuthState
// (users.auth_gen), while single-session logouts use TTL-bounded session entries.
type RevocationCache struct {
	// activeCount enables an atomic lock-free fast path when no states or revocations exist.
	activeCount atomic.Int64
	// ttlCount tracks TTL-bounded revocation entries (sessions + explicit Record entries).
	ttlCount atomic.Int64

	// requireAuthGen enforces non-zero Claims.AuthGen on user-scoped tickets.
	requireAuthGen atomic.Bool

	mu         sync.RWMutex
	userStates map[int64]UserAuthState
	users      map[int64]int64
	sessions   map[int64]int64
	policies   map[int64]policyRevocation
}

// NewRevocationCache allocates an empty RevocationCache.
func NewRevocationCache() *RevocationCache {
	return &RevocationCache{
		userStates: make(map[int64]UserAuthState),
		users:      make(map[int64]int64),
		sessions:   make(map[int64]int64),
		policies:   make(map[int64]policyRevocation),
	}
}

// SetRequireAuthGen toggles strict rejection of user-scoped tickets carrying
// AuthGen == 0.
func (c *RevocationCache) SetRequireAuthGen(require bool) {
	if c == nil {
		return
	}
	c.requireAuthGen.Store(require)
}

// Subscribe attaches the cache to bus.TopicRevocation so cross-node auth state
// updates and session revocations are applied within milliseconds. It returns
// an idempotent unsubscribe function.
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
		if entry.RefreshTokenOnly {
			return
		}
		if entry.AuthState != nil {
			c.ApplyUserAuthState(*entry.AuthState)
			if !entry.AuthState.Disabled {
				c.ClearUser(entry.AuthState.UserID)
			}
			return
		}
		if entry.Scope == "" {
			var st UserAuthState
			if err := json.Unmarshal(ev.Payload, &st); err == nil && st.UserID > 0 && st.AuthGen > 0 {
				c.ApplyUserAuthState(st)
				return
			}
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

func (c *RevocationCache) updateCountsLocked() {
	ttl := int64(len(c.users) + len(c.sessions) + len(c.policies))
	c.ttlCount.Store(ttl)
	c.activeCount.Store(int64(len(c.userStates)) + ttl)
}

// ApplyUserAuthState monotonically updates the cached authorization state for
// st.UserID whenever st.AuthGen >= cur.AuthGen. A strictly higher AuthGen
// overwrites Disabled, PolicyVersion, and AuthGen (allowing immediate cross-node
// unban on EnableUser with zero TTL blind spots while still rejecting older
// tickets minted under prior AuthGen values).
func (c *RevocationCache) ApplyUserAuthState(st UserAuthState) {
	if c == nil || st.UserID <= 0 || st.AuthGen <= 0 {
		return
	}
	c.mu.Lock()
	c.applyUserAuthStateLocked(st)
	c.updateCountsLocked()
	c.mu.Unlock()
}

// ReconcileExplicitUsers clears any stale explicit user-scoped revocation
// entries whose user ID is not currently disabled in the authoritative snapshot.
func (c *RevocationCache) ReconcileExplicitUsers(disabledIDs map[int64]struct{}) {
	if c == nil {
		return
	}
	c.mu.Lock()
	for id := range c.users {
		if _, stillDisabled := disabledIDs[id]; !stillDisabled {
			delete(c.users, id)
		}
	}
	c.updateCountsLocked()
	c.mu.Unlock()
}

// LoadUserAuthStates merges a batch of authoritative UserAuthState snapshots
// (for example on node startup or TopicEpochReset) using the same monotonic rules.
// When a user's merged authoritative state is enabled (!Disabled), any stale
// explicit user-scoped revocation entry is cleared cleanly.
func (c *RevocationCache) LoadUserAuthStates(states []UserAuthState) {
	if c == nil || len(states) == 0 {
		return
	}
	c.mu.Lock()
	for _, st := range states {
		c.applyUserAuthStateLocked(st)
		if st.UserID > 0 && st.AuthGen > 0 {
			if cur, ok := c.userStates[st.UserID]; ok && !cur.Disabled {
				delete(c.users, st.UserID)
			}
		}
	}
	c.updateCountsLocked()
	c.mu.Unlock()
}

func (c *RevocationCache) applyUserAuthStateLocked(st UserAuthState) {
	if st.UserID <= 0 || st.AuthGen <= 0 {
		return
	}
	cur, ok := c.userStates[st.UserID]
	if !ok || st.AuthGen > cur.AuthGen {
		c.userStates[st.UserID] = st
		return
	}
	if st.AuthGen == cur.AuthGen {
		if st.Disabled {
			cur.Disabled = true
		}
		if st.PolicyVersion > cur.PolicyVersion {
			cur.PolicyVersion = st.PolicyVersion
		}
		c.userStates[st.UserID] = cur
	}
}

// Record inserts or monotonically extends a TTL-bounded revocation entry.
func (c *RevocationCache) Record(entry RevocationEntry) {
	if c == nil || entry.RefreshTokenOnly || entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
		return
	}
	expNano := entry.ExpiresAt.UTC().UnixNano()

	c.mu.Lock()
	c.recordLocked(entry.Scope, entry.TargetID, entry.MinEpoch, expNano)
	c.updateCountsLocked()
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
	c.updateCountsLocked()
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

// ClearUser removes any active explicit user-scoped revocation entry for userID.
func (c *RevocationCache) ClearUser(userID int64) {
	if c == nil || userID <= 0 {
		return
	}
	c.mu.Lock()
	if _, ok := c.users[userID]; ok {
		delete(c.users, userID)
		c.updateCountsLocked()
	}
	c.mu.Unlock()
}

// PruneExpired removes all TTL-bounded revocation entries whose expiry is at or
// before now and returns the number of removed entries. Monotonic UserAuthState
// entries are never TTL-expired.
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
	c.updateCountsLocked()
	c.mu.Unlock()
	return pruned
}

// CheckTicket evaluates claims against strict AuthGen policy, active session
// revocations, monotonic UserAuthState, and TTL-bounded user/policy revocations.
func (c *RevocationCache) CheckTicket(claims ticket.Claims, now time.Time) error {
	if c == nil {
		return nil
	}
	requireAG := c.requireAuthGen.Load()
	if requireAG && claims.UserID > 0 && claims.AuthGen <= 0 {
		return ErrRevoked
	}
	if c.activeCount.Load() == 0 {
		return nil
	}
	nowNano := now.UTC().UnixNano()

	c.mu.RLock()
	defer c.mu.RUnlock()

	if claims.SessionID > 0 {
		if exp, ok := c.sessions[claims.SessionID]; ok && exp > nowNano {
			return ErrRevoked
		}
	}
	if st, ok := c.userStates[claims.UserID]; ok {
		if st.Disabled {
			return ErrRevoked
		}
		if claims.UserID > 0 && claims.AuthGen <= 0 && requireAG && st.AuthGen > 0 {
			return ErrRevoked
		}
		if claims.AuthGen > 0 && claims.AuthGen < st.AuthGen {
			return ErrRevoked
		}
		if claims.PolicyVersion > 0 && claims.PolicyVersion < st.PolicyVersion {
			return ErrRevoked
		}
	}
	if exp, ok := c.users[claims.UserID]; ok && exp > nowNano {
		return ErrRevoked
	}
	if pol, ok := c.policies[claims.UserID]; ok && pol.expiresNano > nowNano && claims.PolicyVersion < pol.minEpoch {
		return ErrRevoked
	}
	return nil
}

// IsTicketRevoked reports whether claims have been invalidated by the freshness
// fuse, an active session revocation, monotonic UserAuthState (disabled, stale
// or missing auth_gen, or stale policy_version), or explicit TTL revocation
// entry at time now.
func (c *RevocationCache) IsTicketRevoked(claims ticket.Claims, now time.Time) bool {
	return c.CheckTicket(claims, now) != nil
}

// Len returns the number of active TTL-bounded revocation entries tracked in the cache.
func (c *RevocationCache) Len() int {
	if c == nil {
		return 0
	}
	return int(c.ttlCount.Load())
}

// UserStateLen returns the number of monotonic UserAuthState entries cached.
func (c *RevocationCache) UserStateLen() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.userStates)
	c.mu.RUnlock()
	return n
}
