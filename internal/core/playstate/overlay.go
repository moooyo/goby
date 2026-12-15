package playstate

import (
	"container/list"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxCachedUsers is the default active-user LRU capacity for the
	// in-memory live playstate overlay.
	DefaultMaxCachedUsers int = 16384
	// DefaultOverlayTTL bounds retention of live overlay entries in memory for
	// already-persisted transitions and idle sessions.
	DefaultOverlayTTL = 15 * time.Second
	// overlayShards shards per-user live playstate overlay state across 64
	// independent mutexes to eliminate cross-user lock contention on hot catalog
	// reads and playback heartbeats.
	overlayShards = 64
	// maxLockedOverlayPage bounds how many items may be overlaid while holding
	// a single shard mutex; larger exports snapshot the user's entries first.
	maxLockedOverlayPage = 128
)

// OverlayState is the compact per-(user, item) live playstate exposed by the
// in-memory overlay for zero-allocation catalog Read-Your-Writes reads.
type OverlayState struct {
	Watched        bool
	PositionMS     int64
	PlayCount      int32
	Favorite       bool
	LastPlayedUnix int64
}

// OverlayEntry is one live in-memory playstate entry for a single item.
type OverlayEntry struct {
	State        OverlayState
	ProgressOnly bool
}

type overlayDelta struct {
	entry     OverlayEntry
	expiresAt time.Time
}

type overlayUserEntry struct {
	nextExpiry time.Time // lower bound; overwrites may delay but never advance an expiry
	userID     int64
	deltas     map[int64]overlayDelta
	elem       *list.Element
}

type overlayShard struct {
	mu      sync.Mutex
	cap     int
	users   map[int64]*overlayUserEntry
	userLRU *list.List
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
			cap:     perShardCap,
			users:   make(map[int64]*overlayUserEntry),
			userLRU: list.New(),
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

// Avoid scanning all recent updates on every heartbeat. A refresh can leave
// an early deadline, which costs one extra scan but never masks an expiry.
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
		sh.userLRU.MoveToFront(u.elem)
		return u, false
	}
	u := &overlayUserEntry{
		userID: userID,
		deltas: make(map[int64]overlayDelta),
	}
	u.elem = sh.userLRU.PushFront(u)
	sh.users[userID] = u
	var delta int64 = 1
	for len(sh.users) > sh.cap {
		back := sh.userLRU.Back()
		if back == nil {
			break
		}
		old := back.Value.(*overlayUserEntry)
		sh.userLRU.Remove(back)
		delete(sh.users, old.userID)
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
			if back := sh.userLRU.Back(); back != nil {
				old := back.Value.(*overlayUserEntry)
				sh.userLRU.Remove(back)
				delete(sh.users, old.userID)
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

func (o *liveOverlay) applyProgress(userID, itemID, positionMS, lastPlayedUnix int64) {
	if o == nil || userID == 0 || itemID <= 0 {
		return
	}
	now := o.now()
	shardIdx := overlayShardIndex(userID)
	sh := &o.shards[shardIdx]
	sh.mu.Lock()
	u, overflow := o.ensureUserLocked(sh, userID)
	o.pruneExpiredLocked(u, now)

	expiresAt := now.Add(o.entryTTL())
	if existing, ok := u.deltas[itemID]; ok {
		if lastPlayedUnix > 0 && existing.entry.State.LastPlayedUnix > lastPlayedUnix {
			sh.mu.Unlock()
			if overflow {
				o.evictGlobalOverflow(shardIdx)
			}
			return
		}
		existing.entry.State.PositionMS = positionMS
		if lastPlayedUnix > 0 || existing.entry.State.LastPlayedUnix == 0 {
			existing.entry.State.LastPlayedUnix = lastPlayedUnix
		}
		existing.expiresAt = expiresAt
		u.deltas[itemID] = existing
	} else {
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
}

// evictFlushedProgress reclaims flushed progress-only overlay entries that have
// been persisted to PostgreSQL without disturbing newer heartbeats or full-state
// transitions that arrived while the batch flush was in flight.
func (o *liveOverlay) evictFlushedProgress(deltas []ProgressDelta) {
	if o == nil || len(deltas) == 0 {
		return
	}
	for _, d := range deltas {
		if d.UserID == 0 || d.ItemID <= 0 {
			continue
		}
		sh := o.userShard(d.UserID)
		sh.mu.Lock()
		if u := sh.users[d.UserID]; u != nil {
			if cur, ok := u.deltas[d.ItemID]; ok && cur.entry.ProgressOnly && cur.entry.State.LastPlayedUnix <= d.LastPlayedUnix {
				delete(u.deltas, d.ItemID)
				if len(u.deltas) == 0 {
					sh.userLRU.Remove(u.elem)
					delete(sh.users, d.UserID)
					o.cachedUsers.Add(-1)
				}
			}
		}
		sh.mu.Unlock()
	}
}

func (o *liveOverlay) lookup(userID, itemID int64) (OverlayEntry, bool) {
	if o == nil || userID == 0 || itemID <= 0 {
		return OverlayEntry{}, false
	}
	sh := o.userShard(userID)
	sh.mu.Lock()
	u := sh.users[userID]
	if u == nil {
		sh.mu.Unlock()
		return OverlayEntry{}, false
	}
	d, ok := u.deltas[itemID]
	if !ok {
		sh.mu.Unlock()
		return OverlayEntry{}, false
	}
	if !d.expiresAt.IsZero() && !o.now().Before(d.expiresAt) {
		delete(u.deltas, itemID)
		sh.mu.Unlock()
		return OverlayEntry{}, false
	}
	sh.mu.Unlock()
	return d.entry, true
}

func (o *liveOverlay) recentUserDeltas(userID int64) map[int64]OverlayEntry {
	if o == nil || userID == 0 {
		return nil
	}
	sh := o.userShard(userID)
	sh.mu.Lock()
	u := sh.users[userID]
	if u == nil || len(u.deltas) == 0 {
		sh.mu.Unlock()
		return nil
	}
	now := o.now()
	o.pruneExpiredLocked(u, now)
	if len(u.deltas) == 0 {
		sh.mu.Unlock()
		return nil
	}
	cp := make(map[int64]OverlayEntry, len(u.deltas))
	for id, d := range u.deltas {
		cp[id] = d.entry
	}
	sh.mu.Unlock()
	return cp
}

func (o *liveOverlay) invalidateUser(userID int64) {
	if o == nil || userID == 0 {
		return
	}
	sh := o.userShard(userID)
	sh.mu.Lock()
	if u, ok := sh.users[userID]; ok {
		sh.userLRU.Remove(u.elem)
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
			sh.users = make(map[int64]*overlayUserEntry)
			sh.userLRU.Init()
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
		sh.mu.Lock()
		cachedUsers += len(sh.users)
		for _, u := range sh.users {
			approxBytes += 128 + int64(len(u.deltas))*64
		}
		sh.mu.Unlock()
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

// LookupOverlay returns the live overlay entry for (userID, itemID) with 0
// heap allocations.
func (s *Service) LookupOverlay(userID, itemID int64) (OverlayEntry, bool) {
	if s == nil || s.overlay == nil {
		return OverlayEntry{}, false
	}
	return s.overlay.lookup(userID, itemID)
}

// OverlaySlice applies live playstate overlay entries onto items in place.
// Pages up to 128 items hold a single shard mutex once with 0 heap allocations;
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
	sh.mu.Lock()
	u := sh.users[userID]
	if u == nil || len(u.deltas) == 0 {
		sh.mu.Unlock()
		return
	}
	now := o.now()
	for i := range items {
		id := itemID(&items[i])
		if d, ok := u.deltas[id]; ok {
			if !d.expiresAt.IsZero() && !now.Before(d.expiresAt) {
				delete(u.deltas, id)
				continue
			}
			apply(&items[i], d.entry)
		}
	}
	sh.mu.Unlock()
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
