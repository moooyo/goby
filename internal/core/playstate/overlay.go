package playstate

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
)

const (
	// DefaultMaxCachedUsers is the default active-user SIEVE capacity for the
	// in-memory live playstate overlay.
	DefaultMaxCachedUsers int = 16384
	// DefaultOverlayTTL bounds retention of live overlay entries in memory for
	// already-persisted transitions and idle sessions.
	DefaultOverlayTTL = 15 * time.Second
	// overlayShards shards per-user live playstate overlay state across 64
	// independent RWMutexes to eliminate cross-user lock contention on hot
	// catalog reads and playback heartbeats.
	overlayShards = 64
	// maxLockedOverlayPage bounds how many items may be overlaid while holding
	// a single shard RLock; larger exports snapshot the user's entries first.
	maxLockedOverlayPage = 128
)

// OverlayState is the compact per-(user, item) live playstate exposed by the
// in-memory overlay for zero-allocation catalog Read-Your-Writes reads.
type OverlayState = playstateoverlay.State

// OverlayEntry is one live in-memory playstate entry for a single item.
type OverlayEntry = playstateoverlay.Entry

var _ playstateoverlay.Reader = (*Service)(nil)

type overlayDelta struct {
	entry     OverlayEntry
	expiresAt time.Time
}

type overlayUserEntry struct {
	nextExpiry time.Time // lower bound; overwrites may delay but never advance an expiry
	userID     int64
	deltas     map[int64]overlayDelta
	visited    atomic.Bool
	prev, next *overlayUserEntry
}

type overlayShard struct {
	mu    sync.RWMutex
	cap   int
	users map[int64]*overlayUserEntry
	head  *overlayUserEntry // newest insertions
	tail  *overlayUserEntry // oldest insertions
	hand  *overlayUserEntry // SIEVE eviction hand (walks tail -> head)
	_pad  [16]byte
}

func (sh *overlayShard) pushHeadLocked(u *overlayUserEntry) {
	u.prev = nil
	u.next = sh.head
	if sh.head != nil {
		sh.head.prev = u
	} else {
		sh.tail = u
	}
	sh.head = u
}

func (sh *overlayShard) removeLocked(u *overlayUserEntry) {
	if sh.hand == u {
		sh.hand = u.prev
	}
	if u.prev != nil {
		u.prev.next = u.next
	} else {
		sh.head = u.next
	}
	if u.next != nil {
		u.next.prev = u.prev
	} else {
		sh.tail = u.prev
	}
	u.prev = nil
	u.next = nil
}

func (sh *overlayShard) evictOneLocked() bool {
	o := sh.hand
	if o == nil {
		o = sh.tail
	}
	if o == nil {
		return false
	}
	for o.visited.Load() {
		o.visited.Store(false)
		o = o.prev
		if o == nil {
			o = sh.tail
		}
	}
	sh.hand = o.prev
	sh.removeLocked(o)
	delete(sh.users, o.userID)
	return true
}

type liveOverlay struct {
	maxCachedUsers int
	ttl            time.Duration
	nowFn          func() time.Time

	shards      [overlayShards]overlayShard
	cachedUsers atomic.Int64
	evictCursor atomic.Uint64
}

func newLiveOverlay(maxCachedUsers int, ttl time.Duration, nowFn func() time.Time) *liveOverlay {
	if maxCachedUsers <= 0 {
		maxCachedUsers = DefaultMaxCachedUsers
	}
	if ttl <= 0 {
		ttl = DefaultOverlayTTL
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	perShardCap := max(1, (maxCachedUsers+overlayShards-1)/overlayShards)
	o := &liveOverlay{
		maxCachedUsers: maxCachedUsers,
		ttl:            ttl,
		nowFn:          nowFn,
	}
	for i := range o.shards {
		o.shards[i] = overlayShard{
			cap:   perShardCap,
			users: make(map[int64]*overlayUserEntry),
		}
	}
	return o
}

func overlayShardIndex(userID int64) int {
	h := uint64(userID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	h *= 0xc4ceb9fe1a85ec53
	h ^= h >> 33
	return int(h & (overlayShards - 1))
}

func (o *liveOverlay) userShard(userID int64) *overlayShard {
	return &o.shards[overlayShardIndex(userID)]
}

func (o *liveOverlay) now() time.Time {
	if o.nowFn != nil {
		return o.nowFn()
	}
	return time.Now()
}

func (o *liveOverlay) entryTTL() time.Duration {
	if o.ttl > 0 {
		return o.ttl
	}
	return DefaultOverlayTTL
}

func (u *overlayUserEntry) noteExpiry(at time.Time) {
	if !at.IsZero() && (u.nextExpiry.IsZero() || at.Before(u.nextExpiry)) {
		u.nextExpiry = at
	}
}

func (o *liveOverlay) pruneExpiredLocked(u *overlayUserEntry, now time.Time) {
	if u == nil || len(u.deltas) == 0 || now.Before(u.nextExpiry) {
		return
	}
	u.nextExpiry = time.Time{}
	for id, d := range u.deltas {
		if !d.expiresAt.IsZero() && !now.Before(d.expiresAt) {
			delete(u.deltas, id)
		} else {
			u.noteExpiry(d.expiresAt)
		}
	}
}

func (o *liveOverlay) ensureUserLocked(sh *overlayShard, userID int64) (*overlayUserEntry, bool) {
	if u, ok := sh.users[userID]; ok {
		if !u.visited.Load() {
			u.visited.Store(true)
		}
		return u, false
	}
	u := &overlayUserEntry{
		userID: userID,
		deltas: make(map[int64]overlayDelta),
	}
	sh.pushHeadLocked(u)
	sh.users[userID] = u
	var delta int64 = 1
	for len(sh.users) > sh.cap {
		if !sh.evictOneLocked() {
			break
		}
		delta--
	}
	if delta != 0 {
		newTotal := o.cachedUsers.Add(delta)
		return u, newTotal > int64(o.maxCachedUsers)
	}
	return u, false
}

// evictGlobalOverflow enforces the global maxCachedUsers bound when
// maxCachedUsers is smaller than or not evenly divisible by overlayShards.
// Caller must not hold any shard mutex.
func (o *liveOverlay) evictGlobalOverflow(skipShard int) {
	maxUsers := int64(o.maxCachedUsers)
	for attempts := 0; attempts < overlayShards && o.cachedUsers.Load() > maxUsers; attempts++ {
		evicted := false
		start := int(o.evictCursor.Add(1)-1) & (overlayShards - 1)
		for step := 0; step < overlayShards; step++ {
			i := (start + step) & (overlayShards - 1)
			if i == skipShard {
				continue
			}
			sh := &o.shards[i]
			sh.mu.Lock()
			if o.cachedUsers.Load() <= maxUsers {
				sh.mu.Unlock()
				return
			}
			if sh.evictOneLocked() {
				o.cachedUsers.Add(-1)
				evicted = true
				sh.mu.Unlock()
				break
			}
			sh.mu.Unlock()
		}
		if !evicted {
			return
		}
	}
}

func (o *liveOverlay) applyState(userID, itemID int64, state OverlayState) {
	if o == nil || userID == 0 || itemID <= 0 {
		return
	}
	now := o.now()
	shardIdx := overlayShardIndex(userID)
	sh := &o.shards[shardIdx]
	sh.mu.Lock()
	u, overflow := o.ensureUserLocked(sh, userID)
	o.pruneExpiredLocked(u, now)
	if existing, ok := u.deltas[itemID]; ok && existing.entry.State.LastPlayedUnix > state.LastPlayedUnix {
		state.PositionMS = existing.entry.State.PositionMS
		state.LastPlayedUnix = existing.entry.State.LastPlayedUnix
	}
	expiresAt := now.Add(o.entryTTL())
	u.noteExpiry(expiresAt)
	u.deltas[itemID] = overlayDelta{
		entry: OverlayEntry{
			State:        state,
			ProgressOnly: false,
		},
		expiresAt: expiresAt,
	}
	sh.mu.Unlock()
	if overflow {
		o.evictGlobalOverflow(shardIdx)
	}
}

func (o *liveOverlay) applyProgress(userID, itemID, positionMS, lastPlayedUnix int64) bool {
	if o == nil || userID == 0 || itemID <= 0 {
		return false
	}
	now := o.now()
	shardIdx := overlayShardIndex(userID)
	sh := &o.shards[shardIdx]
	sh.mu.Lock()
	u, overflow := o.ensureUserLocked(sh, userID)
	o.pruneExpiredLocked(u, now)

	expiresAt := now.Add(o.entryTTL())
	transition := false
	if existing, ok := u.deltas[itemID]; ok {
		if lastPlayedUnix > 0 &&
			(existing.entry.State.LastPlayedUnix > lastPlayedUnix ||
				(existing.entry.State.LastPlayedUnix == lastPlayedUnix && !existing.entry.ProgressOnly && existing.entry.State.PositionMS == 0)) {
			sh.mu.Unlock()
			if overflow {
				o.evictGlobalOverflow(shardIdx)
			}
			return false
		}
		if (existing.entry.State.PositionMS == 0) != (positionMS == 0) {
			transition = true
		}
		existing.entry.State.PositionMS = positionMS
		if lastPlayedUnix > 0 || existing.entry.State.LastPlayedUnix == 0 {
			existing.entry.State.LastPlayedUnix = lastPlayedUnix
		}
		existing.expiresAt = expiresAt
		u.deltas[itemID] = existing
	} else {
		transition = true
		u.deltas[itemID] = overlayDelta{
			entry: OverlayEntry{
				State: OverlayState{
					PositionMS:     positionMS,
					LastPlayedUnix: lastPlayedUnix,
				},
				ProgressOnly: true,
			},
			expiresAt: expiresAt,
		}
	}
	u.noteExpiry(expiresAt)
	sh.mu.Unlock()
	if overflow {
		o.evictGlobalOverflow(shardIdx)
	}
	return transition
}

func (o *liveOverlay) hasUser(userID int64) bool {
	if o == nil || userID == 0 {
		return false
	}
	sh := o.userShard(userID)
	sh.mu.RLock()
	u := sh.users[userID]
	has := u != nil && len(u.deltas) > 0
	sh.mu.RUnlock()
	return has
}

func (o *liveOverlay) lookup(userID, itemID int64) (OverlayEntry, bool) {
	if o == nil || userID == 0 || itemID <= 0 {
		return OverlayEntry{}, false
	}
	sh := o.userShard(userID)
	sh.mu.RLock()
	u := sh.users[userID]
	if u == nil {
		sh.mu.RUnlock()
		return OverlayEntry{}, false
	}
	d, ok := u.deltas[itemID]
	if !ok {
		sh.mu.RUnlock()
		return OverlayEntry{}, false
	}
	if !d.expiresAt.IsZero() && !o.now().Before(d.expiresAt) {
		sh.mu.RUnlock()
		return OverlayEntry{}, false
	}
	if !u.visited.Load() {
		u.visited.Store(true)
	}
	entry := d.entry
	sh.mu.RUnlock()
	return entry, true
}

func (o *liveOverlay) recentUserDeltas(userID int64) map[int64]OverlayEntry {
	if o == nil || userID == 0 {
		return nil
	}
	sh := o.userShard(userID)
	sh.mu.RLock()
	u := sh.users[userID]
	if u == nil || len(u.deltas) == 0 {
		sh.mu.RUnlock()
		return nil
	}
	now := o.now()
	if !u.visited.Load() {
		u.visited.Store(true)
	}
	var cp map[int64]OverlayEntry
	for id, d := range u.deltas {
		if !d.expiresAt.IsZero() && !now.Before(d.expiresAt) {
			continue
		}
		if cp == nil {
			cp = make(map[int64]OverlayEntry, len(u.deltas))
		}
		cp[id] = d.entry
	}
	sh.mu.RUnlock()
	return cp
}

func (o *liveOverlay) invalidateUser(userID int64) {
	if o == nil || userID == 0 {
		return
	}
	sh := o.userShard(userID)
	sh.mu.Lock()
	if u, ok := sh.users[userID]; ok {
		sh.removeLocked(u)
		delete(sh.users, userID)
		o.cachedUsers.Add(-1)
	}
	sh.mu.Unlock()
}

func (o *liveOverlay) invalidateAllUsers() {
	if o == nil {
		return
	}
	for i := range o.shards {
		sh := &o.shards[i]
		sh.mu.Lock()
		if n := len(sh.users); n > 0 {
			clear(sh.users)
			sh.head = nil
			sh.tail = nil
			sh.hand = nil
			o.cachedUsers.Add(-int64(n))
		}
		sh.mu.Unlock()
	}
}

func (o *liveOverlay) stats() (cachedUsers int, approxBytes int64) {
	if o == nil {
		return 0, 0
	}
	for i := range o.shards {
		sh := &o.shards[i]
		sh.mu.RLock()
		cachedUsers += len(sh.users)
		for _, u := range sh.users {
			approxBytes += 128 + int64(len(u.deltas))*64
		}
		sh.mu.RUnlock()
	}
	return cachedUsers, approxBytes
}

func overlayStateFromItemState(st ItemState) OverlayState {
	return OverlayState{
		Watched:        st.Watched,
		PositionMS:     st.PositionMS,
		PlayCount:      st.PlayCount,
		Favorite:       st.Favorite,
		LastPlayedUnix: st.LastPlayedUnix,
	}
}

// ApplyOverlayState synchronously records a full live playstate entry in the
// 64-shard in-memory overlay.
func (s *Service) ApplyOverlayState(userID, itemID int64, state OverlayState) {
	if s != nil && s.overlay != nil {
		s.overlay.applyState(userID, itemID, state)
	}
}

// ApplyOverlayProgress synchronously merges an incremental playback position
// update into the 64-shard in-memory overlay without overwriting Watched,
// Favorite, or PlayCount.
func (s *Service) ApplyOverlayProgress(userID, itemID, positionMS, lastPlayedUnix int64) {
	if s != nil && s.overlay != nil {
		s.overlay.applyProgress(userID, itemID, positionMS, lastPlayedUnix)
	}
}

// LiveOverlay returns a playstateoverlay.Reader backed directly by this
// Service's 64-shard live overlay, or nil when s is nil.
func (s *Service) LiveOverlay() playstateoverlay.Reader {
	if s == nil {
		return nil
	}
	return s
}

// HasUserOverlay reports whether userID currently has any live overlay entries
// with 0 heap allocations.
func (s *Service) HasUserOverlay(userID int64) bool {
	if s == nil || s.overlay == nil {
		return false
	}
	return s.overlay.hasUser(userID)
}

// LookupOverlay returns the live overlay entry for (userID, itemID) with 0
// heap allocations.
func (s *Service) LookupOverlay(userID, itemID int64) (OverlayEntry, bool) {
	if s == nil || s.overlay == nil {
		return OverlayEntry{}, false
	}
	return s.overlay.lookup(userID, itemID)
}

// OverlaySlice applies live playstate overlay entries onto items in place.
// Pages up to 128 items hold a single shard RLock once with 0 heap allocations;
// larger slices take a snapshot first so unbounded walks cannot pin a shard lock.
func OverlaySlice[T any](s *Service, userID int64, items []T, itemID func(*T) int64, apply func(*T, OverlayEntry)) {
	if s == nil || s.overlay == nil || userID == 0 || len(items) == 0 {
		return
	}
	o := s.overlay
	if len(items) > maxLockedOverlayPage {
		deltas := o.recentUserDeltas(userID)
		if len(deltas) == 0 {
			return
		}
		for i := range items {
			if d, ok := deltas[itemID(&items[i])]; ok {
				apply(&items[i], d)
			}
		}
		return
	}
	sh := o.userShard(userID)
	sh.mu.RLock()
	u := sh.users[userID]
	if u == nil || len(u.deltas) == 0 {
		sh.mu.RUnlock()
		return
	}
	if !u.visited.Load() {
		u.visited.Store(true)
	}
	now := o.now()
	for i := range items {
		id := itemID(&items[i])
		if d, ok := u.deltas[id]; ok {
			if !d.expiresAt.IsZero() && !now.Before(d.expiresAt) {
				continue
			}
			apply(&items[i], d.entry)
		}
	}
	sh.mu.RUnlock()
}

// RecentUserDeltas returns a snapshot of live overlay entries for userID, or
// nil with 0 allocations when no live entries exist.
func (s *Service) RecentUserDeltas(userID int64) map[int64]OverlayEntry {
	if s == nil || s.overlay == nil {
		return nil
	}
	return s.overlay.recentUserDeltas(userID)
}

// InvalidateUserOverlay evicts live overlay entries for userID.
func (s *Service) InvalidateUserOverlay(userID int64) {
	if s != nil && s.overlay != nil {
		s.overlay.invalidateUser(userID)
	}
}

// InvalidateAllUserOverlays evicts all live overlay entries across all shards.
func (s *Service) InvalidateAllUserOverlays() {
	if s != nil && s.overlay != nil {
		s.overlay.invalidateAllUsers()
	}
}

// OverlayStats returns live cached-user count and approximate byte footprint of
// the 64-shard playstate overlay.
func (s *Service) OverlayStats() (cachedUsers int, approxBytes int64) {
	if s == nil || s.overlay == nil {
		return 0, 0
	}
	return s.overlay.stats()
}
