package catalog

import (
	"maps"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultMaxMemoryBytes is the default memory budget reported by IndexStats (256 MiB).
	DefaultMaxMemoryBytes int64 = 256 << 20
	// DefaultMaxCachedUsers is the default active-user LRU capacity budget for
	// live playstate overlays.
	DefaultMaxCachedUsers int = 16384
	// singleflightLoadTimeout bounds singleflight DB loads so first-caller
	// cancellation cannot cascade to coalesced waiters.
	singleflightLoadTimeout = 30 * time.Second
)

// IndexConfig configures memory and user-cache budgets for Index.
type IndexConfig struct {
	MaxMemoryBytes int64
	MaxCachedUsers int
}

// IndexStats reports live operational metrics for the attached live playstate
// overlay and DetailCache.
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

// PlaystateOverlayEntry represents one live, potentially uncommitted user
// playstate mutation served by an attached LivePlaystateOverlay.
type PlaystateOverlayEntry struct {
	State        UserItemSummary
	ProgressOnly bool
}

// LivePlaystateOverlay exposes zero-allocation Read-Your-Writes playstate
// lookups owned by internal/core/playstate without importing playstate into
// internal/core/catalog.
type LivePlaystateOverlay interface {
	OverlayItem(userID, itemID int64, dst *UserItemSummary) bool
	OverlayItems(userID int64, items []ItemSummary)
	RecentUserDeltas(userID int64) map[int64]PlaystateOverlayEntry
	InvalidateUser(userID int64)
	InvalidateAllUsers()
	Stats() (cachedUsers int, approxBytes int64)
}

// ApplyOverlayEntry merges a live playstate overlay entry into it, preserving
// SQL-computed container rollups and ignoring stale progress-only deltas.
func ApplyOverlayEntry(it *ItemSummary, d PlaystateOverlayEntry) {
	if it == nil {
		return
	}
	if d.ProgressOnly {
		if d.State.LastPlayedUnix >= it.UserState.LastPlayedUnix || it.UserState.LastPlayedUnix == 0 {
			it.UserState.PositionMS = d.State.PositionMS
			it.UserState.LastPlayedUnix = d.State.LastPlayedUnix
		}
		return
	}
	st := d.State
	if it.Kind.IsContainer() {
		st.UnplayedCount = it.UserState.UnplayedCount
		st.PlayedPercent = it.UserState.PlayedPercent
		if it.UserState.Watched {
			st.Watched = true
		}
	}
	it.UserState = st
}

type overlayHolder struct {
	ov LivePlaystateOverlay
}

// Index owns the shared DetailCache, per-user playstate invalidation generation
// counters for HomeCache/UserStateSetCache fencing, and a reference to the
// authoritative LivePlaystateOverlay (owned by playstate.Service in production).
type Index struct {
	cfg         IndexConfig
	detailCache *detailCache

	overlay           atomic.Pointer[overlayHolder]
	fallbackMu        sync.Mutex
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
	return &Index{
		cfg:         cfg,
		detailCache: newDetailCache(defaultDetailCacheCap),
	}
}

// SetPlaystateOverlay attaches the authoritative LivePlaystateOverlay used for
// all catalog Read-Your-Writes reads, invalidations, and Stats reporting.
func (idx *Index) SetPlaystateOverlay(overlay LivePlaystateOverlay) {
	if idx == nil {
		return
	}
	if overlay == nil {
		idx.overlay.Store(nil)
		return
	}
	idx.overlay.Store(&overlayHolder{ov: overlay})
}

func (idx *Index) playstateOverlay() LivePlaystateOverlay {
	if idx == nil {
		return nil
	}
	if h := idx.overlay.Load(); h != nil {
		return h.ov
	}
	return nil
}

// Stats returns live operational metrics for the attached playstate overlay and DetailCache.
func (idx *Index) Stats() IndexStats {
	var st IndexStats
	if idx == nil {
		return st
	}
	if ov := idx.playstateOverlay(); ov != nil {
		st.CachedUsers, st.UserStateBytes = ov.Stats()
	}
	if idx.detailCache != nil {
		st.DetailCacheBytes = idx.detailCache.EstimatedBytes()
	}
	st.TotalMemoryBytes = st.UserStateBytes + st.DetailCacheBytes
	return st
}

// ApplyUserStateDelta writes a full UserItemSummary into the standalone fallback
// overlay when no external LivePlaystateOverlay is attached (for isolated unit
// tests) and advances userID's invalidation generation.
func (idx *Index) ApplyUserStateDelta(userID, itemID int64, state UserItemSummary) {
	if idx == nil || userID == 0 || itemID <= 0 {
		return
	}
	if so := idx.ensureStandaloneOverlay(); so != nil {
		so.applyState(userID, itemID, state)
	}
	idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
}

// ApplyProgressDelta merges an incremental playback position update into the
// standalone fallback overlay when no external LivePlaystateOverlay is attached
// (for isolated unit tests) and advances userID's invalidation generation.
func (idx *Index) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if idx == nil || userID == 0 || itemID <= 0 {
		return
	}
	if so := idx.ensureStandaloneOverlay(); so != nil {
		so.applyProgress(userID, itemID, positionMS, lastPlayedUnix)
	}
	idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
}

// InvalidateUser evicts live playstate overlay entries for userID and advances
// userID's cache-fencing generation.
func (idx *Index) InvalidateUser(userID int64) {
	if idx == nil {
		return
	}
	if ov := idx.playstateOverlay(); ov != nil {
		ov.InvalidateUser(userID)
	}
	if userID == 0 {
		idx.userInvalidAllGen.Add(1)
	} else {
		idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
	}
}

// InvalidateAllUsers evicts all live playstate overlay entries and advances the
// global cache-fencing generation.
func (idx *Index) InvalidateAllUsers() {
	if idx == nil {
		return
	}
	if ov := idx.playstateOverlay(); ov != nil {
		ov.InvalidateAllUsers()
	}
	idx.userInvalidAllGen.Add(1)
}

func (idx *Index) getWriteThroughDeltas(userID int64) map[int64]PlaystateOverlayEntry {
	if idx == nil || userID == 0 {
		return nil
	}
	if ov := idx.playstateOverlay(); ov != nil {
		return ov.RecentUserDeltas(userID)
	}
	return nil
}

func (idx *Index) ensureStandaloneOverlay() *standaloneOverlay {
	if h := idx.overlay.Load(); h != nil {
		if so, ok := h.ov.(*standaloneOverlay); ok {
			return so
		}
		return nil
	}
	idx.fallbackMu.Lock()
	defer idx.fallbackMu.Unlock()
	if h := idx.overlay.Load(); h != nil {
		if so, ok := h.ov.(*standaloneOverlay); ok {
			return so
		}
		return nil
	}
	so := &standaloneOverlay{
		users: make(map[int64]map[int64]PlaystateOverlayEntry),
	}
	idx.overlay.Store(&overlayHolder{ov: so})
	return so
}

// standaloneOverlay is a minimal single-mutex LivePlaystateOverlay lazily
// allocated only when isolated tests invoke ApplyPlaystate/ApplyProgressDelta
// without wiring playstate.Service via SetPlaystateOverlay.
type standaloneOverlay struct {
	mu    sync.Mutex
	users map[int64]map[int64]PlaystateOverlayEntry
}

func (o *standaloneOverlay) applyState(userID, itemID int64, state UserItemSummary) {
	o.mu.Lock()
	u := o.users[userID]
	if u == nil {
		u = make(map[int64]PlaystateOverlayEntry)
		o.users[userID] = u
	}
	u[itemID] = PlaystateOverlayEntry{State: state, ProgressOnly: false}
	o.mu.Unlock()
}

func (o *standaloneOverlay) applyProgress(userID, itemID, positionMS, lastPlayedUnix int64) {
	o.mu.Lock()
	u := o.users[userID]
	if u == nil {
		u = make(map[int64]PlaystateOverlayEntry)
		o.users[userID] = u
	}
	if existing, ok := u[itemID]; ok {
		if lastPlayedUnix > 0 && existing.State.LastPlayedUnix > lastPlayedUnix {
			o.mu.Unlock()
			return
		}
		existing.State.PositionMS = positionMS
		if lastPlayedUnix > 0 || existing.State.LastPlayedUnix == 0 {
			existing.State.LastPlayedUnix = lastPlayedUnix
		}
		u[itemID] = existing
	} else {
		u[itemID] = PlaystateOverlayEntry{
			State:        UserItemSummary{PositionMS: positionMS, LastPlayedUnix: lastPlayedUnix},
			ProgressOnly: true,
		}
	}
	o.mu.Unlock()
}

func (o *standaloneOverlay) OverlayItem(userID, itemID int64, dst *UserItemSummary) bool {
	if dst == nil || userID == 0 || itemID <= 0 {
		return false
	}
	o.mu.Lock()
	d, ok := o.users[userID][itemID]
	o.mu.Unlock()
	if !ok {
		return false
	}
	if d.ProgressOnly {
		if d.State.LastPlayedUnix >= dst.LastPlayedUnix || dst.LastPlayedUnix == 0 {
			dst.PositionMS = d.State.PositionMS
			dst.LastPlayedUnix = d.State.LastPlayedUnix
			return true
		}
		return false
	}
	*dst = d.State
	return true
}

func (o *standaloneOverlay) OverlayItems(userID int64, items []ItemSummary) {
	if userID == 0 || len(items) == 0 {
		return
	}
	o.mu.Lock()
	deltas := o.users[userID]
	if len(deltas) == 0 {
		o.mu.Unlock()
		return
	}
	for i := range items {
		if d, ok := deltas[items[i].ID]; ok {
			ApplyOverlayEntry(&items[i], d)
		}
	}
	o.mu.Unlock()
}

func (o *standaloneOverlay) RecentUserDeltas(userID int64) map[int64]PlaystateOverlayEntry {
	if userID == 0 {
		return nil
	}
	o.mu.Lock()
	deltas := o.users[userID]
	if len(deltas) == 0 {
		o.mu.Unlock()
		return nil
	}
	cp := maps.Clone(deltas)
	o.mu.Unlock()
	return cp
}

func (o *standaloneOverlay) InvalidateUser(userID int64) {
	o.mu.Lock()
	delete(o.users, userID)
	o.mu.Unlock()
}

func (o *standaloneOverlay) InvalidateAllUsers() {
	o.mu.Lock()
	clear(o.users)
	o.mu.Unlock()
}

func (o *standaloneOverlay) Stats() (cachedUsers int, approxBytes int64) {
	o.mu.Lock()
	cachedUsers = len(o.users)
	for _, deltas := range o.users {
		approxBytes += 128 + int64(len(deltas))*64
	}
	o.mu.Unlock()
	return cachedUsers, approxBytes
}
