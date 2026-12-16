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

const (
	revocationShardCount = 64

	// Dense chunked atomic table geometry: 4096 chunks x 4096 slots = 16,777,216 user IDs.
	userChunkShift = 12
	userChunkSize  = 1 << userChunkShift
	userChunkMask  = userChunkSize - 1
	maxUserChunks  = 4096
	maxDenseUserID = maxUserChunks * userChunkSize

	// Packed 64-bit UserAuthState layout (0 = uncached, ^uint64(0) = overflow):
	//   bit  0:      present (always 1 when populated)
	//   bit  1:      disabled (1 = disabled, 0 = active)
	//   bits 2..25:  policyVersion (24 bits, 0 .. 16,777,215)
	//   bits 26..63: authGen (38 bits, 1 .. (1<<38)-2)
	packedPresentBit       uint64 = 1 << 0
	packedDisabledBit      uint64 = 1 << 1
	packedPolicyShift             = 2
	maxPackedPolicyVersion int32  = (1 << 24) - 1
	packedAuthGenShift            = 26
	maxPackedAuthGen       int64  = (1 << 38) - 2
	overflowSentinel       uint64 = ^uint64(0)
)

type policyRevocation struct {
	minEpoch    int32
	expiresNano int64
}

type userAuthChunk struct {
	slots [userChunkSize]atomic.Uint64
}

type ttlChunk struct {
	slots [userChunkSize]atomic.Int64
}

type policyChunk struct {
	slots [userChunkSize]atomic.Pointer[policyRevocation]
}

type sessionShard struct {
	writeMu sync.Mutex
	entries sync.Map // map[int64]*atomic.Int64 (expiresNano)
	_pad    [16]byte
}

func packUserAuthState(st UserAuthState) (uint64, bool) {
	if st.AuthGen <= 0 || st.AuthGen > maxPackedAuthGen {
		return 0, false
	}
	if st.PolicyVersion < 0 || st.PolicyVersion > maxPackedPolicyVersion {
		return 0, false
	}
	v := packedPresentBit
	if st.Disabled {
		v |= packedDisabledBit
	}
	v |= uint64(st.PolicyVersion) << packedPolicyShift
	v |= uint64(st.AuthGen) << packedAuthGenShift
	return v, true
}

func unpackUserAuthState(userID int64, packed uint64) UserAuthState {
	return UserAuthState{
		UserID:        userID,
		Disabled:      (packed & packedDisabledBit) != 0,
		PolicyVersion: int32((packed >> packedPolicyShift) & uint64(maxPackedPolicyVersion)),
		AuthGen:       int64(packed >> packedAuthGenShift),
	}
}

func mergeUserAuthState(cur, incoming UserAuthState) (UserAuthState, bool) {
	if incoming.AuthGen > cur.AuthGen {
		return incoming, true
	}
	if incoming.AuthGen < cur.AuthGen {
		return cur, false
	}
	changed := false
	if incoming.Disabled && !cur.Disabled {
		cur.Disabled = true
		changed = true
	}
	if incoming.PolicyVersion > cur.PolicyVersion {
		cur.PolicyVersion = incoming.PolicyVersion
		changed = true
	}
	return cur, changed
}

// RevocationCache is a lock-free-read authorization and revocation table checked
// on the hot media ticket verification path with zero locks, zero database round
// trips, and zero map cloning on user mutations. Monotonic UserAuthState records
// live in a lazily allocated chunked dense atomic array indexed by user ID, while
// sparse TTL-bounded session/user/policy revocations use independent lock-free
// tables skipped entirely when ttlCount == 0.
type RevocationCache struct {
	// activeCount enables a single-load fast path when no states or revocations exist.
	activeCount atomic.Int64
	// ttlCount tracks TTL-bounded revocation entries (sessions + explicit user/policy entries).
	ttlCount atomic.Int64
	// userStateCount tracks cached UserAuthState entries across dense chunks and overflow.
	userStateCount atomic.Int64

	// requireAuthGen enforces non-zero Claims.AuthGen on user-scoped tickets.
	requireAuthGen atomic.Bool

	// Dense chunked atomic array for UserAuthState (userID in [1, maxDenseUserID)).
	userChunks   [maxUserChunks]atomic.Pointer[userAuthChunk]
	chunkAllocMu sync.Mutex

	// Rare overflow fallback for userID >= maxDenseUserID or extreme AuthGen/PolicyVersion.
	overflowMu    sync.Mutex
	overflowCount atomic.Int64
	overflowMap   map[int64]UserAuthState
	overflowSnap  atomic.Pointer[map[int64]UserAuthState]

	// Sparse TTL-bounded explicit user revocations (RevocationUser).
	explicitUserMu     sync.Mutex
	explicitUserCount  atomic.Int64
	explicitUserChunks [maxUserChunks]atomic.Pointer[ttlChunk]
	explicitUserActive []int
	explicitUserHigh   sync.Map // map[int64]*atomic.Int64 for userID >= maxDenseUserID

	// Sparse TTL-bounded policy revocations (RevocationPolicy).
	policyMu     sync.Mutex
	policyCount  atomic.Int64
	policyChunks [maxUserChunks]atomic.Pointer[policyChunk]
	policyActive []int
	policyHigh   sync.Map // map[int64]*atomic.Pointer[policyRevocation] for userID >= maxDenseUserID

	// 64-sharded lock-free session revocations (RevocationSession).
	sessionCount  atomic.Int64
	sessionShards [revocationShardCount]sessionShard
}

// NewRevocationCache allocates an empty RevocationCache.
func NewRevocationCache() *RevocationCache {
	return &RevocationCache{}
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

func (c *RevocationCache) ensureUserChunk(chunkIdx int) *userAuthChunk {
	if ch := c.userChunks[chunkIdx].Load(); ch != nil {
		return ch
	}
	c.chunkAllocMu.Lock()
	defer c.chunkAllocMu.Unlock()
	if ch := c.userChunks[chunkIdx].Load(); ch != nil {
		return ch
	}
	ch := &userAuthChunk{}
	c.userChunks[chunkIdx].Store(ch)
	return ch
}

func (c *RevocationCache) ensureExplicitUserChunkLocked(chunkIdx int) *ttlChunk {
	if ch := c.explicitUserChunks[chunkIdx].Load(); ch != nil {
		return ch
	}
	ch := &ttlChunk{}
	c.explicitUserChunks[chunkIdx].Store(ch)
	c.explicitUserActive = append(c.explicitUserActive, chunkIdx)
	return ch
}

func (c *RevocationCache) ensurePolicyChunkLocked(chunkIdx int) *policyChunk {
	if ch := c.policyChunks[chunkIdx].Load(); ch != nil {
		return ch
	}
	ch := &policyChunk{}
	c.policyChunks[chunkIdx].Store(ch)
	c.policyActive = append(c.policyActive, chunkIdx)
	return ch
}

func (c *RevocationCache) applyUserAuthStateOverflow(st UserAuthState) bool {
	c.overflowMu.Lock()
	if c.overflowMap == nil {
		c.overflowMap = make(map[int64]UserAuthState)
	}
	var slot *atomic.Uint64
	if st.UserID > 0 && st.UserID < maxDenseUserID {
		ch := c.ensureUserChunk(int(uint64(st.UserID) >> userChunkShift))
		slot = &ch.slots[uint64(st.UserID)&userChunkMask]
	}

	_, existedBefore := c.overflowMap[st.UserID]
	if slot != nil {
		for {
			cur := slot.Load()
			if cur == overflowSentinel {
				break
			}
			base, hasBase := c.overflowMap[st.UserID]
			if cur != 0 {
				// Migrate existing dense state before installing overflow sentinel.
				existing := unpackUserAuthState(st.UserID, cur)
				if hasBase {
					base, _ = mergeUserAuthState(base, existing)
				} else {
					base = existing
					hasBase = true
				}
			}
			var next UserAuthState
			if hasBase {
				next, _ = mergeUserAuthState(base, st)
			} else {
				next = st
			}
			// Publish overflowSnap and overflowCount BEFORE installing overflowSentinel
			// into the dense slot so concurrent lock-free readers never observe the
			// sentinel before the migrated state is visible in overflowSnap.
			c.overflowMap[st.UserID] = next
			cloned := maps.Clone(c.overflowMap)
			c.overflowSnap.Store(&cloned)
			if !existedBefore {
				c.overflowCount.Add(1)
				existedBefore = true
			}
			if slot.CompareAndSwap(cur, overflowSentinel) {
				if cur == 0 {
					c.adjustCounts(1, 0)
				}
				c.overflowMu.Unlock()
				return next.Disabled
			}
		}
	}

	cur, existed := c.overflowMap[st.UserID]
	var (
		next    UserAuthState
		changed bool
	)
	if !existed {
		next = st
		changed = true
		c.overflowMap[st.UserID] = next
	} else {
		next, changed = mergeUserAuthState(cur, st)
		if changed {
			c.overflowMap[st.UserID] = next
		}
	}
	if changed {
		cloned := maps.Clone(c.overflowMap)
		c.overflowSnap.Store(&cloned)
	}
	if !existed {
		c.overflowCount.Add(1)
		if slot == nil {
			c.adjustCounts(1, 0)
		}
	}
	c.overflowMu.Unlock()
	return next.Disabled
}

func (c *RevocationCache) applyUserAuthStateInternal(st UserAuthState) (disabled bool) {
	if st.UserID <= 0 || st.AuthGen <= 0 {
		return false
	}
	if st.UserID >= maxDenseUserID {
		return c.applyUserAuthStateOverflow(st)
	}
	packed, ok := packUserAuthState(st)
	if !ok {
		return c.applyUserAuthStateOverflow(st)
	}

	ch := c.ensureUserChunk(int(uint64(st.UserID) >> userChunkShift))
	slot := &ch.slots[uint64(st.UserID)&userChunkMask]
	for {
		cur := slot.Load()
		if cur == overflowSentinel {
			return c.applyUserAuthStateOverflow(st)
		}
		if cur == 0 {
			if slot.CompareAndSwap(0, packed) {
				c.adjustCounts(1, 0)
				return st.Disabled
			}
			continue
		}
		curSt := unpackUserAuthState(st.UserID, cur)
		nextSt, changed := mergeUserAuthState(curSt, st)
		if !changed {
			return curSt.Disabled
		}
		nextPacked, ok := packUserAuthState(nextSt)
		if !ok {
			return c.applyUserAuthStateOverflow(st)
		}
		if slot.CompareAndSwap(cur, nextPacked) {
			return nextSt.Disabled
		}
	}
}

// ApplyUserAuthState monotonically updates the cached authorization state for
// st.UserID whenever st.AuthGen >= cur.AuthGen.
func (c *RevocationCache) ApplyUserAuthState(st UserAuthState) {
	if c == nil || st.UserID <= 0 || st.AuthGen <= 0 {
		return
	}
	c.applyUserAuthStateInternal(st)
}

// LoadUserAuthStates merges a batch of authoritative UserAuthState snapshots
// using the same monotonic rules and clears stale explicit user revocations for
// active (!Disabled) users.
func (c *RevocationCache) LoadUserAuthStates(states []UserAuthState) {
	if c == nil || len(states) == 0 {
		return
	}
	hasExplicit := c.explicitUserCount.Load() > 0
	for _, st := range states {
		if st.UserID <= 0 || st.AuthGen <= 0 {
			continue
		}
		disabled := c.applyUserAuthStateInternal(st)
		if hasExplicit && !disabled {
			c.ClearUser(st.UserID)
		}
	}
}

func (c *RevocationCache) recordExplicitUser(userID int64, expNano int64) {
	if expNano <= 0 {
		expNano = 1
	}
	c.explicitUserMu.Lock()
	var added int64
	if userID < maxDenseUserID {
		ch := c.ensureExplicitUserChunkLocked(int(uint64(userID) >> userChunkShift))
		slot := &ch.slots[uint64(userID)&userChunkMask]
		cur := slot.Load()
		if cur == 0 {
			slot.Store(expNano)
			added = 1
		} else if expNano > cur {
			slot.Store(expNano)
		}
	} else {
		if v, ok := c.explicitUserHigh.Load(userID); ok {
			p := v.(*atomic.Int64)
			if expNano > p.Load() {
				p.Store(expNano)
			}
		} else {
			p := &atomic.Int64{}
			p.Store(expNano)
			c.explicitUserHigh.Store(userID, p)
			added = 1
		}
	}
	if added > 0 {
		c.explicitUserCount.Add(added)
	}
	c.explicitUserMu.Unlock()
	if added > 0 {
		c.adjustCounts(0, added)
	}
}

func (c *RevocationCache) recordPolicy(userID int64, minEpoch int32, expNano int64) {
	c.policyMu.Lock()
	var added int64
	if userID < maxDenseUserID {
		ch := c.ensurePolicyChunkLocked(int(uint64(userID) >> userChunkShift))
		slot := &ch.slots[uint64(userID)&userChunkMask]
		cur := slot.Load()
		if cur == nil {
			slot.Store(&policyRevocation{minEpoch: minEpoch, expiresNano: expNano})
			added = 1
		} else {
			next := *cur
			changed := false
			if minEpoch > next.minEpoch {
				next.minEpoch = minEpoch
				changed = true
			}
			if expNano > next.expiresNano {
				next.expiresNano = expNano
				changed = true
			}
			if changed {
				slot.Store(&next)
			}
		}
	} else {
		if v, ok := c.policyHigh.Load(userID); ok {
			holder := v.(*atomic.Pointer[policyRevocation])
			cur := holder.Load()
			if cur == nil {
				holder.Store(&policyRevocation{minEpoch: minEpoch, expiresNano: expNano})
			} else {
				next := *cur
				changed := false
				if minEpoch > next.minEpoch {
					next.minEpoch = minEpoch
					changed = true
				}
				if expNano > next.expiresNano {
					next.expiresNano = expNano
					changed = true
				}
				if changed {
					holder.Store(&next)
				}
			}
		} else {
			holder := &atomic.Pointer[policyRevocation]{}
			holder.Store(&policyRevocation{minEpoch: minEpoch, expiresNano: expNano})
			c.policyHigh.Store(userID, holder)
			added = 1
		}
	}
	if added > 0 {
		c.policyCount.Add(added)
	}
	c.policyMu.Unlock()
	if added > 0 {
		c.adjustCounts(0, added)
	}
}

func (c *RevocationCache) recordSession(sessionID int64, expNano int64) {
	sh := &c.sessionShards[revocationShardIndex(sessionID)]
	sh.writeMu.Lock()
	var added int64
	if v, ok := sh.entries.Load(sessionID); ok {
		p := v.(*atomic.Int64)
		if expNano > p.Load() {
			p.Store(expNano)
		}
	} else {
		p := &atomic.Int64{}
		p.Store(expNano)
		sh.entries.Store(sessionID, p)
		added = 1
	}
	sh.writeMu.Unlock()
	if added > 0 {
		c.sessionCount.Add(added)
		c.adjustCounts(0, added)
	}
}

// Record inserts or monotonically extends a TTL-bounded revocation entry.
func (c *RevocationCache) Record(entry RevocationEntry) {
	if c == nil || entry.RefreshTokenOnly || entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
		return
	}
	expNano := entry.ExpiresAt.UTC().UnixNano()
	switch entry.Scope {
	case RevocationSession:
		c.recordSession(entry.TargetID, expNano)
	case RevocationUser:
		c.recordExplicitUser(entry.TargetID, expNano)
	case RevocationPolicy:
		c.recordPolicy(entry.TargetID, entry.MinEpoch, expNano)
	}
}

// LoadSnapshot merges a batch of active revocation entries using the same
// monotonic update rules as Record.
func (c *RevocationCache) LoadSnapshot(entries []RevocationEntry) {
	if c == nil || len(entries) == 0 {
		return
	}
	for _, entry := range entries {
		if entry.TargetID <= 0 || entry.ExpiresAt.IsZero() || !entry.Scope.Valid() {
			continue
		}
		expNano := entry.ExpiresAt.UTC().UnixNano()
		switch entry.Scope {
		case RevocationUser:
			c.recordExplicitUser(entry.TargetID, expNano)
		case RevocationSession:
			c.recordSession(entry.TargetID, expNano)
		case RevocationPolicy:
			c.recordPolicy(entry.TargetID, entry.MinEpoch, expNano)
		}
	}
}

// ClearUser removes any active explicit user-scoped revocation entry for userID.
func (c *RevocationCache) ClearUser(userID int64) {
	if c == nil || userID <= 0 || c.explicitUserCount.Load() == 0 {
		return
	}
	c.explicitUserMu.Lock()
	var removed int64
	if userID < maxDenseUserID {
		if ch := c.explicitUserChunks[int(uint64(userID)>>userChunkShift)].Load(); ch != nil {
			if ch.slots[uint64(userID)&userChunkMask].Swap(0) != 0 {
				removed = 1
			}
		}
	} else {
		if _, ok := c.explicitUserHigh.LoadAndDelete(userID); ok {
			removed = 1
		}
	}
	if removed > 0 {
		c.explicitUserCount.Add(-removed)
	}
	c.explicitUserMu.Unlock()
	if removed > 0 {
		c.adjustCounts(0, -removed)
	}
}

// ReconcileExplicitUsers clears any stale explicit user-scoped revocation
// entries whose user ID is not currently disabled in the authoritative snapshot.
func (c *RevocationCache) ReconcileExplicitUsers(disabledIDs map[int64]struct{}) {
	if c == nil || c.explicitUserCount.Load() == 0 {
		return
	}
	c.explicitUserMu.Lock()
	var removed int64
	for _, chunkIdx := range c.explicitUserActive {
		ch := c.explicitUserChunks[chunkIdx].Load()
		if ch == nil {
			continue
		}
		base := int64(chunkIdx) << userChunkShift
		for i := range ch.slots {
			if ch.slots[i].Load() == 0 {
				continue
			}
			uid := base + int64(i)
			if _, stillDisabled := disabledIDs[uid]; !stillDisabled {
				if ch.slots[i].Swap(0) != 0 {
					removed++
				}
			}
		}
	}
	c.explicitUserHigh.Range(func(k, _ any) bool {
		uid := k.(int64)
		if _, stillDisabled := disabledIDs[uid]; !stillDisabled {
			c.explicitUserHigh.Delete(uid)
			removed++
		}
		return true
	})
	if removed > 0 {
		c.explicitUserCount.Add(-removed)
	}
	c.explicitUserMu.Unlock()
	if removed > 0 {
		c.adjustCounts(0, -removed)
	}
}

// PruneExpired removes all TTL-bounded revocation entries whose expiry is at or
// before now and returns the number of removed entries. Monotonic UserAuthState
// entries are never TTL-expired.
func (c *RevocationCache) PruneExpired(now time.Time) int {
	if c == nil || c.ttlCount.Load() == 0 {
		return 0
	}
	nowNano := now.UTC().UnixNano()
	var pruned int64

	// 1. Prune explicit user revocations.
	if c.explicitUserCount.Load() > 0 {
		c.explicitUserMu.Lock()
		var removed int64
		for _, chunkIdx := range c.explicitUserActive {
			ch := c.explicitUserChunks[chunkIdx].Load()
			if ch == nil {
				continue
			}
			for i := range ch.slots {
				exp := ch.slots[i].Load()
				if exp != 0 && exp <= nowNano {
					ch.slots[i].Store(0)
					removed++
				}
			}
		}
		c.explicitUserHigh.Range(func(k, v any) bool {
			if v.(*atomic.Int64).Load() <= nowNano {
				c.explicitUserHigh.Delete(k)
				removed++
			}
			return true
		})
		if removed > 0 {
			c.explicitUserCount.Add(-removed)
			pruned += removed
		}
		c.explicitUserMu.Unlock()
	}

	// 2. Prune explicit policy revocations.
	if c.policyCount.Load() > 0 {
		c.policyMu.Lock()
		var removed int64
		for _, chunkIdx := range c.policyActive {
			ch := c.policyChunks[chunkIdx].Load()
			if ch == nil {
				continue
			}
			for i := range ch.slots {
				pol := ch.slots[i].Load()
				if pol != nil && pol.expiresNano <= nowNano {
					ch.slots[i].Store(nil)
					removed++
				}
			}
		}
		c.policyHigh.Range(func(k, v any) bool {
			pol := v.(*atomic.Pointer[policyRevocation]).Load()
			if pol == nil || pol.expiresNano <= nowNano {
				c.policyHigh.Delete(k)
				removed++
			}
			return true
		})
		if removed > 0 {
			c.policyCount.Add(-removed)
			pruned += removed
		}
		c.policyMu.Unlock()
	}

	// 3. Prune session revocations.
	if c.sessionCount.Load() > 0 {
		var removed int64
		for i := range c.sessionShards {
			sh := &c.sessionShards[i]
			sh.writeMu.Lock()
			sh.entries.Range(func(k, v any) bool {
				if v.(*atomic.Int64).Load() <= nowNano {
					sh.entries.Delete(k)
					removed++
				}
				return true
			})
			sh.writeMu.Unlock()
		}
		if removed > 0 {
			c.sessionCount.Add(-removed)
			pruned += removed
		}
	}

	if pruned > 0 {
		c.adjustCounts(0, -pruned)
	}
	return int(pruned)
}

func (c *RevocationCache) lookupUserAuthState(userID int64) (UserAuthState, bool) {
	if userID <= 0 {
		return UserAuthState{}, false
	}
	if userID < maxDenseUserID {
		ch := c.userChunks[int(uint64(userID)>>userChunkShift)].Load()
		if ch == nil {
			return UserAuthState{}, false
		}
		packed := ch.slots[uint64(userID)&userChunkMask].Load()
		if packed == 0 {
			return UserAuthState{}, false
		}
		if packed != overflowSentinel {
			return unpackUserAuthState(userID, packed), true
		}
	}
	if c.overflowCount.Load() == 0 {
		return UserAuthState{}, false
	}
	if snap := c.overflowSnap.Load(); snap != nil {
		st, ok := (*snap)[userID]
		return st, ok
	}
	return UserAuthState{}, false
}

func (c *RevocationCache) lookupExplicitUserExpiry(userID int64) int64 {
	if userID <= 0 {
		return 0
	}
	if userID < maxDenseUserID {
		if ch := c.explicitUserChunks[int(uint64(userID)>>userChunkShift)].Load(); ch != nil {
			return ch.slots[uint64(userID)&userChunkMask].Load()
		}
		return 0
	}
	if v, ok := c.explicitUserHigh.Load(userID); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func (c *RevocationCache) lookupPolicy(userID int64) *policyRevocation {
	if userID <= 0 {
		return nil
	}
	if userID < maxDenseUserID {
		if ch := c.policyChunks[int(uint64(userID)>>userChunkShift)].Load(); ch != nil {
			return ch.slots[uint64(userID)&userChunkMask].Load()
		}
		return nil
	}
	if v, ok := c.policyHigh.Load(userID); ok {
		return v.(*atomic.Pointer[policyRevocation]).Load()
	}
	return nil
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

	if st, ok := c.lookupUserAuthState(claims.UserID); ok {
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

	if c.ttlCount.Load() == 0 {
		return nil
	}
	nowNano := now.UTC().UnixNano()

	if claims.SessionID > 0 && c.sessionCount.Load() > 0 {
		if v, ok := c.sessionShards[revocationShardIndex(claims.SessionID)].entries.Load(claims.SessionID); ok {
			if v.(*atomic.Int64).Load() > nowNano {
				return ErrRevoked
			}
		}
	}
	if c.explicitUserCount.Load() > 0 {
		if exp := c.lookupExplicitUserExpiry(claims.UserID); exp > nowNano {
			return ErrRevoked
		}
	}
	if c.policyCount.Load() > 0 {
		if pol := c.lookupPolicy(claims.UserID); pol != nil && pol.expiresNano > nowNano && claims.PolicyVersion < pol.minEpoch {
			return ErrRevoked
		}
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
