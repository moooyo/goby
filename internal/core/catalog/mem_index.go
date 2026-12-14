package catalog

import (
	"container/list"
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxMemoryBytes is the default memory budget reported by IndexStats (256 MiB).
	DefaultMaxMemoryBytes int64 = 256 << 20
	// DefaultMaxCachedUsers is the default active-user LRU capacity for the
	// write-through Read-Your-Writes playstate overlay.
	DefaultMaxCachedUsers int = 16384
	// singleflightLoadTimeout bounds singleflight DB loads so first-caller
	// cancellation cannot cascade to coalesced waiters.
	singleflightLoadTimeout = 30 * time.Second
	// defaultUserDeltaTTL bounds write-through Read-Your-Writes deltas so stale
	// entries expire automatically and never mask cross-node DB updates forever.
	defaultUserDeltaTTL = 15 * time.Second
	// userOverlayShards shards per-user playstate/write-through overlay state
	// across 64 independent mutexes to eliminate cross-user lock contention on
	// hot catalog reads and playstate heartbeats.
	userOverlayShards = 64
)

// IndexConfig configures memory and user-cache budgets for Index.
type IndexConfig struct {
	MaxMemoryBytes int64
	MaxCachedUsers int
}

// IndexStats reports live operational metrics for the user playstate overlay
// and DetailCache.
type IndexStats struct {
	CachedUsers      int
	UserStateBytes   int64
	DetailCacheBytes int64
	TotalMemoryBytes int64
}

// DefaultIndexConfig returns default settings for Index.
func DefaultIndexConfig() IndexConfig {
	return IndexConfig{
		MaxMemoryBytes: DefaultMaxMemoryBytes,
		MaxCachedUsers: DefaultMaxCachedUsers,
	}
}

type writeThroughDelta struct {
	state        UserItemSummary
	progressOnly bool
	expiresAt    time.Time
}

type userEntry struct {
	nextExpiry time.Time // lower bound; overwrites may delay but never advance an expiry
	userID     int64
	deltas     map[int64]writeThroughDelta
	elem       *list.Element
}

type userOverlayShard struct {
	mu      sync.Mutex
	cap     int
	users   map[int64]*userEntry
	userLRU *list.List
}

// Index owns the 64-shard write-through Read-Your-Writes playstate overlay and
// shared DetailCache. All catalog queries execute directly against PostgreSQL 17
// (or the configured Repository) via Service.
type Index struct {
	cfg         IndexConfig
	detailCache *detailCache

	userShards        [userOverlayShards]userOverlayShard
	cachedUsers       atomic.Int64
	evictCursor       atomic.Uint64
	deltaTTL          time.Duration
	nowFn             func() time.Time
	userInvalidGen    [playstateGenBuckets]atomic.Uint64
	userInvalidAllGen atomic.Uint64
}

// NewIndex constructs an Index with the given budget configuration.
func NewIndex(cfg IndexConfig) *Index {
	if cfg.MaxMemoryBytes <= 0 {
		cfg.MaxMemoryBytes = DefaultMaxMemoryBytes
	}
	if cfg.MaxCachedUsers <= 0 {
		cfg.MaxCachedUsers = DefaultMaxCachedUsers
	}
	perShardCap := max(1, (cfg.MaxCachedUsers+userOverlayShards-1)/userOverlayShards)
	idx := &Index{
		cfg:         cfg,
		detailCache: newDetailCache(defaultDetailCacheCap),
		deltaTTL:    defaultUserDeltaTTL,
		nowFn:       time.Now,
	}
	for i := range idx.userShards {
		idx.userShards[i] = userOverlayShard{
			cap:     perShardCap,
			users:   make(map[int64]*userEntry),
			userLRU: list.New(),
		}
	}
	return idx
}

func userOverlayShardIndex(userID int64) int {
	h := uint64(userID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	h *= 0xc4ceb9fe1a85ec53
	h ^= h >> 33
	return int(h & (userOverlayShards - 1))
}

func (idx *Index) userShard(userID int64) *userOverlayShard {
	return &idx.userShards[userOverlayShardIndex(userID)]
}

func (idx *Index) now() time.Time {
	if idx.nowFn != nil {
		return idx.nowFn()
	}
	return time.Now()
}

func (idx *Index) userDeltaTTL() time.Duration {
	if idx.deltaTTL > 0 {
		return idx.deltaTTL
	}
	return defaultUserDeltaTTL
}

func (u *userEntry) noteExpiry(at time.Time) {
	if !at.IsZero() && (u.nextExpiry.IsZero() || at.Before(u.nextExpiry)) {
		u.nextExpiry = at
	}
}

// Avoid scanning all recent updates on every heartbeat. A refresh can leave
// an early deadline, which costs one extra scan but never masks an expiry.
func (idx *Index) pruneExpiredDeltasLocked(u *userEntry, now time.Time) {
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

// Stats returns live operational metrics for Index and DetailCache.
func (idx *Index) Stats() IndexStats {
	var st IndexStats

	var cachedUsers int
	var userBytes int64
	for i := range idx.userShards {
		sh := &idx.userShards[i]
		sh.mu.Lock()
		cachedUsers += len(sh.users)
		for _, u := range sh.users {
			userBytes += 128 + int64(len(u.deltas))*64
		}
		sh.mu.Unlock()
	}

	st.CachedUsers = cachedUsers
	st.UserStateBytes = userBytes
	if idx.detailCache != nil {
		st.DetailCacheBytes = idx.detailCache.EstimatedBytes()
	}
	st.TotalMemoryBytes = st.UserStateBytes + st.DetailCacheBytes
	return st
}

// --- User State & Write-Through Read-Your-Writes Overlay ---

func (idx *Index) ensureUserLocked(sh *userOverlayShard, userID int64) (*userEntry, bool) {
	if u, ok := sh.users[userID]; ok {
		sh.userLRU.MoveToFront(u.elem)
		return u, false
	}
	u := &userEntry{
		userID: userID,
		deltas: make(map[int64]writeThroughDelta),
	}
	u.elem = sh.userLRU.PushFront(u)
	sh.users[userID] = u
	var delta int64 = 1
	for len(sh.users) > sh.cap {
		back := sh.userLRU.Back()
		if back == nil {
			break
		}
		old := back.Value.(*userEntry)
		sh.userLRU.Remove(back)
		delete(sh.users, old.userID)
		delta--
	}
	if delta != 0 {
		newTotal := idx.cachedUsers.Add(delta)
		return u, newTotal > int64(idx.cfg.MaxCachedUsers)
	}
	return u, false
}

// evictGlobalOverflow enforces the global MaxCachedUsers bound when
// cfg.MaxCachedUsers is smaller than or not evenly divisible by userOverlayShards.
// Caller must not hold any shard mutex.
func (idx *Index) evictGlobalOverflow(skipShard int) {
	maxUsers := int64(idx.cfg.MaxCachedUsers)
	for attempts := 0; attempts < userOverlayShards && idx.cachedUsers.Load() > maxUsers; attempts++ {
		evicted := false
		start := int(idx.evictCursor.Add(1)-1) & (userOverlayShards - 1)
		for step := 0; step < userOverlayShards; step++ {
			i := (start + step) & (userOverlayShards - 1)
			if i == skipShard {
				continue
			}
			sh := &idx.userShards[i]
			sh.mu.Lock()
			if idx.cachedUsers.Load() <= maxUsers {
				sh.mu.Unlock()
				return
			}
			if back := sh.userLRU.Back(); back != nil {
				old := back.Value.(*userEntry)
				sh.userLRU.Remove(back)
				delete(sh.users, old.userID)
				idx.cachedUsers.Add(-1)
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

// ApplyUserStateDelta synchronously writes a full UserItemSummary for (userID, itemID),
// preserving exact PlayCount and LastPlayedUnix values.
func (idx *Index) ApplyUserStateDelta(userID, itemID int64, state UserItemSummary) {
	if userID == 0 || itemID <= 0 {
		return
	}
	now := idx.now()
	shardIdx := userOverlayShardIndex(userID)
	sh := &idx.userShards[shardIdx]
	sh.mu.Lock()
	u, overflow := idx.ensureUserLocked(sh, userID)
	idx.pruneExpiredDeltasLocked(u, now)
	expiresAt := now.Add(idx.userDeltaTTL())
	u.noteExpiry(expiresAt)
	u.deltas[itemID] = writeThroughDelta{
		state:        state,
		progressOnly: false,
		expiresAt:    expiresAt,
	}
	sh.mu.Unlock()
	idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
	if overflow {
		idx.evictGlobalOverflow(shardIdx)
	}
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// without overwriting Watched, Favorite, or PlayCount. Stale deltas with an older
// LastPlayedUnix than the current state are ignored.
func (idx *Index) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if userID == 0 || itemID <= 0 {
		return
	}
	now := idx.now()
	shardIdx := userOverlayShardIndex(userID)
	sh := &idx.userShards[shardIdx]
	sh.mu.Lock()
	u, overflow := idx.ensureUserLocked(sh, userID)
	idx.pruneExpiredDeltasLocked(u, now)

	expiresAt := now.Add(idx.userDeltaTTL())
	if existing, ok := u.deltas[itemID]; ok {
		if lastPlayedUnix > 0 && existing.state.LastPlayedUnix > lastPlayedUnix {
			sh.mu.Unlock()
			if overflow {
				idx.evictGlobalOverflow(shardIdx)
			}
			return
		}
		existing.state.PositionMS = positionMS
		if lastPlayedUnix > 0 || existing.state.LastPlayedUnix == 0 {
			existing.state.LastPlayedUnix = lastPlayedUnix
		}
		existing.expiresAt = expiresAt
		u.deltas[itemID] = existing
	} else {
		u.deltas[itemID] = writeThroughDelta{
			state: UserItemSummary{
				PositionMS:     positionMS,
				LastPlayedUnix: lastPlayedUnix,
			},
			progressOnly: true,
			expiresAt:    expiresAt,
		}
	}
	u.noteExpiry(expiresAt)
	sh.mu.Unlock()
	idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
	if overflow {
		idx.evictGlobalOverflow(shardIdx)
	}
}

// InvalidateUser evicts cached write-through deltas for userID.
func (idx *Index) InvalidateUser(userID int64) {
	sh := idx.userShard(userID)
	sh.mu.Lock()
	if u, ok := sh.users[userID]; ok {
		sh.userLRU.Remove(u.elem)
		delete(sh.users, userID)
		idx.cachedUsers.Add(-1)
	}
	sh.mu.Unlock()
	if userID == 0 {
		idx.userInvalidAllGen.Add(1)
	} else {
		idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
	}
}

// InvalidateAllUsers evicts all cached user playstate overlay entries.
func (idx *Index) InvalidateAllUsers() {
	for i := range idx.userShards {
		sh := &idx.userShards[i]
		sh.mu.Lock()
		if n := len(sh.users); n > 0 {
			sh.users = make(map[int64]*userEntry)
			sh.userLRU.Init()
			idx.cachedUsers.Add(-int64(n))
		}
		sh.mu.Unlock()
	}
	idx.userInvalidAllGen.Add(1)
}

func (idx *Index) getWriteThroughDeltas(userID int64) map[int64]writeThroughDelta {
	if userID == 0 {
		return nil
	}
	sh := idx.userShard(userID)
	sh.mu.Lock()
	u := sh.users[userID]
	if u == nil || len(u.deltas) == 0 {
		sh.mu.Unlock()
		return nil
	}
	now := idx.now()
	idx.pruneExpiredDeltasLocked(u, now)
	if len(u.deltas) == 0 {
		sh.mu.Unlock()
		return nil
	}
	cp := maps.Clone(u.deltas)
	sh.mu.Unlock()
	return cp
}

func applyWriteThroughDelta(it *ItemSummary, d writeThroughDelta) {
	if d.progressOnly {
		if d.state.LastPlayedUnix >= it.UserState.LastPlayedUnix || it.UserState.LastPlayedUnix == 0 {
			it.UserState.PositionMS = d.state.PositionMS
			it.UserState.LastPlayedUnix = d.state.LastPlayedUnix
		}
		return
	}
	st := d.state
	if it.Kind.IsContainer() {
		st.UnplayedCount = it.UserState.UnplayedCount
		st.PlayedPercent = it.UserState.PlayedPercent
		if it.UserState.Watched {
			st.Watched = true
		}
	}
	it.UserState = st
}
