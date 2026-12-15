package identity

import (
	"errors"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

var (
	// ErrRevoked indicates that a ticket or session has been revoked or carries a
	// stale/missing monotonic authorization generation.
	ErrRevoked = errors.New("identity: ticket revoked")
)

const revocationShardCount = 64

type policyRevocation struct {
	minEpoch    int32
	expiresNano int64
}

type userRevSnapshot struct {
	userStates map[int64]UserAuthState
	users      map[int64]int64
	policies   map[int64]policyRevocation
}

type sessRevSnapshot struct {
	sessions map[int64]int64
}

type revocationShard struct {
	userSnap atomic.Pointer[userRevSnapshot]
	sessSnap atomic.Pointer[sessRevSnapshot]

	mu         sync.Mutex
	userStates map[int64]UserAuthState
	users      map[int64]int64
	policies   map[int64]policyRevocation
	sessions   map[int64]int64
	_pad       [16]byte
}

func (sh *revocationShard) publishUsersLocked() {
	sh.userSnap.Store(&userRevSnapshot{
		userStates: maps.Clone(sh.userStates),
		users:      maps.Clone(sh.users),
		policies:   maps.Clone(sh.policies),
	})
}

func (sh *revocationShard) publishSessionsLocked() {
	sh.sessSnap.Store(&sessRevSnapshot{
		sessions: maps.Clone(sh.sessions),
	})
}

// RevocationCache is a lock-free-read, 64-sharded RCU authorization and
// revocation table checked on the hot media ticket verification path with zero
// locks and zero database round trips. User/policy state converges monotonically
// via UserAuthState (users.auth_gen), while single-session logouts use
// TTL-bounded session entries.
type RevocationCache struct {
	// activeCount enables a single-load fast path when no states or revocations exist.
	activeCount atomic.Int64
	// ttlCount tracks TTL-bounded revocation entries (sessions + explicit Record entries).
	ttlCount atomic.Int64
	// userStateCount tracks cached UserAuthState entries across all shards.
	userStateCount atomic.Int64

	// requireAuthGen enforces non-zero Claims.AuthGen on user-scoped tickets.
	requireAuthGen atomic.Bool

	shards [revocationShardCount]revocationShard
}

// NewRevocationCache allocates an empty RevocationCache.
func NewRevocationCache() *RevocationCache {
	c := &RevocationCache{}
	emptyUser := &userRevSnapshot{}
	emptySess := &sessRevSnapshot{}
	for i := range c.shards {
		c.shards[i].userStates = make(map[int64]UserAuthState)
		c.shards[i].users = make(map[int64]int64)
		c.shards[i].policies = make(map[int64]policyRevocation)
		c.shards[i].sessions = make(map[int64]int64)
		c.shards[i].userSnap.Store(emptyUser)
		c.shards[i].sessSnap.Store(emptySess)
	}
	return c
}

func revocationShardIndex(id int64) int {
	h := uint64(id) * 0x9e3779b97f4a7c15
	h ^= h >> 33
	return int(h & (revocationShardCount - 1))
}

// SetRequireAuthGen toggles strict rejection of user-scoped tickets carrying
// AuthGen == 0.
func (c *RevocationCache) SetRequireAuthGen(require bool) {
	if c == nil {
		return
	}
	c.requireAuthGen.Store(require)
}

func (c *RevocationCache) adjustCounts(userStateDelta, ttlDelta int64) {
	if userStateDelta != 0 {
		c.userStateCount.Add(userStateDelta)
	}
	if ttlDelta != 0 {
		c.ttlCount.Add(ttlDelta)
	}
	if userStateDelta+ttlDelta != 0 {
		c.activeCount.Add(userStateDelta + ttlDelta)
	}
}

// ApplyUserAuthState monotonically updates the cached authorization state for
// st.UserID whenever st.AuthGen >= cur.AuthGen.
func (c *RevocationCache) ApplyUserAuthState(st UserAuthState) {
	if c == nil || st.UserID <= 0 || st.AuthGen <= 0 {
		return
	}
	sh := &c.shards[revocationShardIndex(st.UserID)]
	sh.mu.Lock()
	before := len(sh.userStates)
	changed := applyUserAuthStateMap(sh.userStates, st)
	delta := int64(len(sh.userStates) - before)
	if changed {
		sh.publishUsersLocked()
	}
	sh.mu.Unlock()
	c.adjustCounts(delta, 0)
}

// ReconcileExplicitUsers clears any stale explicit user-scoped revocation
// entries whose user ID is not currently disabled in the authoritative snapshot.
func (c *RevocationCache) ReconcileExplicitUsers(disabledIDs map[int64]struct{}) {
	if c == nil {
		return
	}
	var removed int64
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		changed := false
		for id := range sh.users {
			if _, stillDisabled := disabledIDs[id]; !stillDisabled {
				delete(sh.users, id)
				removed++
				changed = true
			}
		}
		if changed {
			sh.publishUsersLocked()
		}
		sh.mu.Unlock()
	}
	if removed > 0 {
		c.adjustCounts(0, -removed)
	}
}

// LoadUserAuthStates merges a batch of authoritative UserAuthState snapshots
// using the same monotonic rules.
func (c *RevocationCache) LoadUserAuthStates(states []UserAuthState) {
	if c == nil || len(states) == 0 {
		return
	}
	// Group by shard so each shard publishes at most one RCU snapshot.
	var grouped [revocationShardCount][]UserAuthState
	for _, st := range states {
		if st.UserID <= 0 || st.AuthGen <= 0 {
			continue
		}
		idx := revocationShardIndex(st.UserID)
		grouped[idx] = append(grouped[idx], st)
	}
	var usDelta, ttlDelta int64
	for i := range grouped {
		if len(grouped[i]) == 0 {
			continue
		}
		sh := &c.shards[i]
		sh.mu.Lock()
		beforeUS := len(sh.userStates)
		beforeU := len(sh.users)
		changed := false
		for _, st := range grouped[i] {
			if applyUserAuthStateMap(sh.userStates, st) {
				changed = true
			}
			if cur, ok := sh.userStates[st.UserID]; ok && !cur.Disabled {
				if _, had := sh.users[st.UserID]; had {
					delete(sh.users, st.UserID)
					changed = true
				}
			}
		}
		usDelta += int64(len(sh.userStates) - beforeUS)
		ttlDelta += int64(len(sh.users) - beforeU)
		if changed {
			sh.publishUsersLocked()
		}
		sh.mu.Unlock()
	}
	c.adjustCounts(usDelta, ttlDelta)
}

func applyUserAuthStateMap(m map[int64]UserAuthState, st UserAuthState) bool {
	if st.UserID <= 0 || st.AuthGen <= 0 {
		return false
	}
	cur, ok := m[st.UserID]
	if !ok || st.AuthGen > cur.AuthGen {
		m[st.UserID] = st
		return true
	}
	if st.AuthGen == cur.AuthGen {
		changed := false
		if st.Disabled && !cur.Disabled {
			cur.Disabled = true
			changed = true
		}
		if st.PolicyVersion > cur.PolicyVersion {
			cur.PolicyVersion = st.PolicyVersion
			changed = true
		}
		if changed {
			m[st.UserID] = cur
		}
		return changed
	}
	return false
}

// Record inserts or monotonically extends a TTL-bounded revocation entry.
func (c *RevocationCache) Record(entry RevocationEntry) {
	if c == nil || entry.RefreshTokenOnly || entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
		return
	}
	expNano := entry.ExpiresAt.UTC().UnixNano()
	sh := &c.shards[revocationShardIndex(entry.TargetID)]
	sh.mu.Lock()
	var ttlDelta int64
	switch entry.Scope {
	case RevocationSession:
		before := len(sh.sessions)
		if cur, ok := sh.sessions[entry.TargetID]; !ok || expNano > cur {
			sh.sessions[entry.TargetID] = expNano
			ttlDelta = int64(len(sh.sessions) - before)
			sh.publishSessionsLocked()
		}
	case RevocationUser:
		before := len(sh.users)
		if cur, ok := sh.users[entry.TargetID]; !ok || expNano > cur {
			sh.users[entry.TargetID] = expNano
			ttlDelta = int64(len(sh.users) - before)
			sh.publishUsersLocked()
		}
	case RevocationPolicy:
		before := len(sh.policies)
		if recordPolicyMap(sh.policies, entry.TargetID, entry.MinEpoch, expNano) {
			ttlDelta = int64(len(sh.policies) - before)
			sh.publishUsersLocked()
		}
	}
	sh.mu.Unlock()
	c.adjustCounts(0, ttlDelta)
}

// LoadSnapshot merges a batch of active revocation entries using the same
// monotonic update rules as Record.
func (c *RevocationCache) LoadSnapshot(entries []RevocationEntry) {
	if c == nil || len(entries) == 0 {
		return
	}
	var grouped [revocationShardCount][]RevocationEntry
	for _, entry := range entries {
		if entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
			continue
		}
		idx := revocationShardIndex(entry.TargetID)
		grouped[idx] = append(grouped[idx], entry)
	}
	var ttlDelta int64
	for i := range grouped {
		if len(grouped[i]) == 0 {
			continue
		}
		sh := &c.shards[i]
		sh.mu.Lock()
		beforeTTL := len(sh.users) + len(sh.sessions) + len(sh.policies)
		usersChanged := false
		sessChanged := false
		for _, entry := range grouped[i] {
			expNano := entry.ExpiresAt.UTC().UnixNano()
			switch entry.Scope {
			case RevocationUser:
				if cur, ok := sh.users[entry.TargetID]; !ok || expNano > cur {
					sh.users[entry.TargetID] = expNano
					usersChanged = true
				}
			case RevocationSession:
				if cur, ok := sh.sessions[entry.TargetID]; !ok || expNano > cur {
					sh.sessions[entry.TargetID] = expNano
					sessChanged = true
				}
			case RevocationPolicy:
				if recordPolicyMap(sh.policies, entry.TargetID, entry.MinEpoch, expNano) {
					usersChanged = true
				}
			}
		}
		afterTTL := len(sh.users) + len(sh.sessions) + len(sh.policies)
		ttlDelta += int64(afterTTL - beforeTTL)
		if usersChanged {
			sh.publishUsersLocked()
		}
		if sessChanged {
			sh.publishSessionsLocked()
		}
		sh.mu.Unlock()
	}
	c.adjustCounts(0, ttlDelta)
}

func recordPolicyMap(m map[int64]policyRevocation, targetID int64, minEpoch int32, expNano int64) bool {
	cur, ok := m[targetID]
	if !ok {
		m[targetID] = policyRevocation{minEpoch: minEpoch, expiresNano: expNano}
		return true
	}
	changed := false
	if minEpoch > cur.minEpoch {
		cur.minEpoch = minEpoch
		changed = true
	}
	if expNano > cur.expiresNano {
		cur.expiresNano = expNano
		changed = true
	}
	if changed {
		m[targetID] = cur
	}
	return changed
}

// ClearUser removes any active explicit user-scoped revocation entry for userID.
func (c *RevocationCache) ClearUser(userID int64) {
	if c == nil || userID <= 0 {
		return
	}
	sh := &c.shards[revocationShardIndex(userID)]
	sh.mu.Lock()
	var removed int64
	if _, ok := sh.users[userID]; ok {
		delete(sh.users, userID)
		removed = 1
		sh.publishUsersLocked()
	}
	sh.mu.Unlock()
	if removed > 0 {
		c.adjustCounts(0, -removed)
	}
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

	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		usersChanged := false
		sessChanged := false
		for id, exp := range sh.users {
			if exp <= nowNano {
				delete(sh.users, id)
				pruned++
				usersChanged = true
			}
		}
		for id, exp := range sh.sessions {
			if exp <= nowNano {
				delete(sh.sessions, id)
				pruned++
				sessChanged = true
			}
		}
		for id, pol := range sh.policies {
			if pol.expiresNano <= nowNano {
				delete(sh.policies, id)
				pruned++
				usersChanged = true
			}
		}
		if usersChanged {
			sh.publishUsersLocked()
		}
		if sessChanged {
			sh.publishSessionsLocked()
		}
		sh.mu.Unlock()
	}
	if pruned > 0 {
		c.adjustCounts(0, -int64(pruned))
	}
	return pruned
}

// CheckTicket evaluates claims lock-free against strict AuthGen policy, active
// session revocations, monotonic UserAuthState, and TTL-bounded user/policy
// revocations.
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

	if claims.SessionID > 0 {
		sSnap := c.shards[revocationShardIndex(claims.SessionID)].sessSnap.Load()
		if exp, ok := sSnap.sessions[claims.SessionID]; ok && exp > nowNano {
			return ErrRevoked
		}
	}

	uSnap := c.shards[revocationShardIndex(claims.UserID)].userSnap.Load()
	if st, ok := uSnap.userStates[claims.UserID]; ok {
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
	if exp, ok := uSnap.users[claims.UserID]; ok && exp > nowNano {
		return ErrRevoked
	}
	if pol, ok := uSnap.policies[claims.UserID]; ok && pol.expiresNano > nowNano && claims.PolicyVersion < pol.minEpoch {
		return ErrRevoked
	}
	return nil
}

// IsTicketRevoked reports whether claims have been invalidated by the freshness
// fuse, an active session revocation, monotonic UserAuthState, or explicit TTL
// revocation entry at time now.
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
	return int(c.userStateCount.Load())
}
