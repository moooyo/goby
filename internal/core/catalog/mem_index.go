package catalog

import (
	"container/list"
	"context"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/kernel/textfold"
)

const (
	// DefaultMaxMemoryBytes is the default memory budget for the lightweight
	// in-memory test-stub index and DetailCache (256 MiB).
	DefaultMaxMemoryBytes int64 = 256 << 20
	// DefaultMaxCachedUsers is the default active-user LRU capacity.
	DefaultMaxCachedUsers int = 16384
	// maxPatchItems bounds a single incremental ApplyDelta call.
	maxPatchItems int = 64
	// singleflightLoadTimeout bounds singleflight DB loads so first-caller
	// cancellation cannot cascade to coalesced waiters.
	singleflightLoadTimeout = 30 * time.Second
	// defaultUserDeltaTTL bounds write-through Read-Your-Writes deltas so stale
	// entries expire automatically and never mask cross-node DB updates forever.
	defaultUserDeltaTTL = 15 * time.Second
)

// IndexConfig configures memory and user-cache budgets for Index.
type IndexConfig struct {
	MaxMemoryBytes int64
	MaxCachedUsers int
}

// IndexStats reports live operational metrics for Index and DetailCache.
type IndexStats struct {
	LoadedShards      int
	CoreOnlyShards    int
	DegradedShards    int
	TotalItems        int
	MemoryBytes       int64
	SearchMemoryBytes int64
	UserStateBytes    int64
	DetailCacheBytes  int64
	TotalMemoryBytes  int64
	MaxMemoryBytes    int64
	CachedUsers       int
	PatchCount        int64
	RebuildCount      int64
}

// DefaultIndexConfig returns default settings for Index.
func DefaultIndexConfig() IndexConfig {
	return IndexConfig{
		MaxMemoryBytes: DefaultMaxMemoryBytes,
		MaxCachedUsers: DefaultMaxCachedUsers,
	}
}

type memLibraryShard struct {
	library        LibraryView
	items          map[int64]ItemSummary
	degraded       bool
	searchDegraded bool
	coreBytes      int64
	searchBytes    int64
	gen            uint64
	lastTouch      atomic.Int64
}

type writeThroughDelta struct {
	state        UserItemSummary
	progressOnly bool
	expiresAt    time.Time
}

type userEntry struct {
	userID int64
	loaded bool
	states map[int64]UserItemSummary
	deltas map[int64]writeThroughDelta
	elem   *list.Element
}

type userLoadCall struct {
	done   chan struct{}
	states map[int64]UserItemSummary
	err    error
}

// Index is a lightweight, thread-safe in-memory catalog index used for
// unit-test stubs, write-through playstate Read-Your-Writes overlays, and
// shared DetailCache ownership. Production PostgreSQL 17 deployments bypass
// library shard materialization and query PG17 directly via Service.
type Index struct {
	cfg         IndexConfig
	detailCache *detailCache

	mu           sync.RWMutex
	shards       map[int64]*memLibraryShard
	nextGen      uint64
	patchCount   int64
	rebuildCount int64
	touchClock   atomic.Int64

	userMu            sync.Mutex
	users             map[int64]*userEntry
	userLRU           *list.List
	userInflight      map[int64]*userLoadCall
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
	return &Index{
		cfg:          cfg,
		detailCache:  newDetailCache(defaultDetailCacheCap),
		shards:       make(map[int64]*memLibraryShard),
		users:        make(map[int64]*userEntry),
		userLRU:      list.New(),
		userInflight: make(map[int64]*userLoadCall),
		deltaTTL:     defaultUserDeltaTTL,
		nowFn:        time.Now,
	}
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

func (idx *Index) pruneExpiredDeltasLocked(u *userEntry, now time.Time) {
	if u == nil || len(u.deltas) == 0 {
		return
	}
	for id, d := range u.deltas {
		if !d.expiresAt.IsZero() && !now.Before(d.expiresAt) {
			delete(u.deltas, id)
		}
	}
}

func estimateShardMemory(items map[int64]ItemSummary) (coreBytes, searchBytes int64) {
	if len(items) == 0 {
		return 0, 0
	}
	for _, it := range items {
		strLen := int64(len(it.Title) + len(it.SortTitle) + len(it.OriginalTitle) + len(it.PremiereDate) + len(it.PosterBlobKey) + len(it.BackdropBlobKey))
		for _, t := range it.Tags {
			strLen += int64(len(t) + 16)
		}
		coreBytes += 256 + strLen
		searchBytes += 128 + int64(len(it.Title)+len(it.OriginalTitle))*2
	}
	return coreBytes, searchBytes
}

func (idx *Index) nextTouch() int64 {
	return idx.touchClock.Add(1)
}

// ReplaceLibrary atomically replaces a library's in-memory shard, enforcing
// MaxMemoryBytes via progressive Search-tier shedding and Core-tier eviction.
func (idx *Index) ReplaceLibrary(data LibraryShardData) (degraded bool) {
	items := make(map[int64]ItemSummary, len(data.Items))
	for _, it := range data.Items {
		if it.LibraryID == 0 {
			it.LibraryID = data.Library.ID
		}
		cp := it
		if len(it.Tags) > 0 {
			cp.Tags = slices.Clone(it.Tags)
		}
		items[cp.ID] = cp
	}
	lib := data.Library
	if lib.ItemCount == 0 && len(items) > 0 {
		lib.ItemCount = len(items)
	}
	coreB, searchB := estimateShardMemory(items)

	idx.mu.Lock()
	defer idx.mu.Unlock()

	idx.nextGen++
	idx.rebuildCount++
	sh := &memLibraryShard{
		library:     lib,
		items:       items,
		coreBytes:   coreB,
		searchBytes: searchB,
		gen:         idx.nextGen,
	}
	sh.lastTouch.Store(idx.nextTouch())
	if coreB > idx.cfg.MaxMemoryBytes {
		sh.degraded = true
		sh.items = nil
		sh.coreBytes = 0
		sh.searchBytes = 0
	}
	idx.shards[lib.ID] = sh
	idx.enforceBudgetLocked(lib.ID)
	return sh.degraded
}

// RemoveLibrary deletes a library shard from the in-memory index.
func (idx *Index) RemoveLibrary(libraryID int64) {
	idx.mu.Lock()
	delete(idx.shards, libraryID)
	idx.mu.Unlock()
}

// ApplyDelta incrementally patches upserts and deletes into an already-loaded
// non-degraded shard. Returns false if the shard is missing or degraded.
func (idx *Index) ApplyDelta(libraryID int64, upserts []ItemSummary, deletes []int64) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	sh, ok := idx.shards[libraryID]
	if !ok || sh.degraded {
		return false
	}
	if sh.items == nil {
		sh.items = make(map[int64]ItemSummary, len(upserts))
	}
	for _, id := range deletes {
		delete(sh.items, id)
	}
	for _, it := range upserts {
		if it.LibraryID == 0 {
			it.LibraryID = libraryID
		}
		cp := it
		if len(it.Tags) > 0 {
			cp.Tags = slices.Clone(it.Tags)
		}
		sh.items[cp.ID] = cp
	}
	sh.library.ItemCount = len(sh.items)
	coreB, searchB := estimateShardMemory(sh.items)
	sh.coreBytes = coreB
	if sh.searchDegraded {
		sh.searchBytes = 0
	} else {
		sh.searchBytes = searchB
	}
	sh.lastTouch.Store(idx.nextTouch())
	idx.nextGen++
	sh.gen = idx.nextGen

	idx.enforceBudgetLocked(libraryID)
	if sh.degraded {
		return false
	}
	idx.patchCount++
	return true
}

func (idx *Index) shardMemoryBytesLocked() (coreBytes, searchBytes int64) {
	for _, sh := range idx.shards {
		if !sh.degraded {
			coreBytes += sh.coreBytes
			searchBytes += sh.searchBytes
		}
	}
	return coreBytes, searchBytes
}

func (idx *Index) pickColdestShardLocked(preferKeepID int64, match func(*memLibraryShard) bool) *memLibraryShard {
	var victim *memLibraryShard
	for _, sh := range idx.shards {
		if sh.library.ID == preferKeepID || !match(sh) {
			continue
		}
		if victim == nil || sh.lastTouch.Load() < victim.lastTouch.Load() {
			victim = sh
		}
	}
	if victim == nil {
		if keep, ok := idx.shards[preferKeepID]; ok && match(keep) {
			return keep
		}
	}
	return victim
}

func (idx *Index) enforceBudgetLocked(preferKeepID int64) {
	maxMem := idx.cfg.MaxMemoryBytes
	if maxMem <= 0 {
		return
	}
	totalMem := func() int64 {
		c, s := idx.shardMemoryBytesLocked()
		return c + s
	}
	if totalMem() <= maxMem {
		return
	}

	// Phase 1: shed search tiers from coldest non-degraded shards first.
	for totalMem() > maxMem {
		victim := idx.pickColdestShardLocked(preferKeepID, func(sh *memLibraryShard) bool {
			return !sh.degraded && !sh.searchDegraded && sh.searchBytes > 0
		})
		if victim == nil {
			break
		}
		victim.searchDegraded = true
		victim.searchBytes = 0
	}

	// Phase 2: degrade coldest shards until within MaxMemoryBytes.
	for totalMem() > maxMem {
		victim := idx.pickColdestShardLocked(preferKeepID, func(sh *memLibraryShard) bool {
			return !sh.degraded
		})
		if victim == nil {
			break
		}
		victim.degraded = true
		victim.searchDegraded = false
		victim.items = nil
		victim.coreBytes = 0
		victim.searchBytes = 0
	}
}

// IsDegraded reports whether libraryID is currently marked degraded.
func (idx *Index) IsDegraded(libraryID int64) bool {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	sh, ok := idx.shards[libraryID]
	return ok && sh.degraded
}

// ShardGeneration returns the monotonic generation of libraryID's shard (0 if absent).
func (idx *Index) ShardGeneration(libraryID int64) uint64 {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if sh, ok := idx.shards[libraryID]; ok {
		return sh.gen
	}
	return 0
}

// Stats returns live operational metrics for Index and DetailCache.
func (idx *Index) Stats() IndexStats {
	idx.mu.RLock()
	st := IndexStats{
		MaxMemoryBytes: idx.cfg.MaxMemoryBytes,
		PatchCount:     idx.patchCount,
		RebuildCount:   idx.rebuildCount,
	}
	for _, sh := range idx.shards {
		if sh.degraded {
			st.DegradedShards++
			continue
		}
		st.LoadedShards++
		if sh.searchDegraded {
			st.CoreOnlyShards++
		}
		st.TotalItems += len(sh.items)
		st.MemoryBytes += sh.coreBytes + sh.searchBytes
		st.SearchMemoryBytes += sh.searchBytes
	}
	idx.mu.RUnlock()

	idx.userMu.Lock()
	st.CachedUsers = len(idx.users)
	var userBytes int64
	for _, u := range idx.users {
		userBytes += 128 + int64(len(u.states)+len(u.deltas))*64
	}
	idx.userMu.Unlock()

	st.UserStateBytes = userBytes
	if idx.detailCache != nil {
		st.DetailCacheBytes = idx.detailCache.EstimatedBytes()
	}
	st.TotalMemoryBytes = st.MemoryBytes + st.UserStateBytes + st.DetailCacheBytes
	return st
}

// --- User State & Write-Through Read-Your-Writes Overlay ---

func (idx *Index) ensureUserLocked(userID int64) *userEntry {
	if u, ok := idx.users[userID]; ok {
		idx.userLRU.MoveToFront(u.elem)
		return u
	}
	u := &userEntry{
		userID: userID,
		states: make(map[int64]UserItemSummary),
		deltas: make(map[int64]writeThroughDelta),
	}
	u.elem = idx.userLRU.PushFront(u)
	idx.users[userID] = u
	for len(idx.users) > idx.cfg.MaxCachedUsers {
		back := idx.userLRU.Back()
		if back == nil {
			break
		}
		old := back.Value.(*userEntry)
		idx.userLRU.Remove(back)
		delete(idx.users, old.userID)
	}
	return u
}

// ApplyUserStateDelta synchronously writes a full UserItemSummary for (userID, itemID),
// preserving exact PlayCount and LastPlayedUnix values.
func (idx *Index) ApplyUserStateDelta(userID, itemID int64, state UserItemSummary) {
	if userID == 0 || itemID <= 0 {
		return
	}
	now := idx.now()
	idx.userMu.Lock()
	u := idx.ensureUserLocked(userID)
	idx.pruneExpiredDeltasLocked(u, now)
	u.states[itemID] = state
	u.deltas[itemID] = writeThroughDelta{
		state:        state,
		progressOnly: false,
		expiresAt:    now.Add(idx.userDeltaTTL()),
	}
	idx.userMu.Unlock()
	idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// without overwriting Watched, Favorite, or PlayCount. Stale deltas with an older
// LastPlayedUnix than the current state are ignored.
func (idx *Index) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if userID == 0 || itemID <= 0 {
		return
	}
	now := idx.now()
	idx.userMu.Lock()
	u := idx.ensureUserLocked(userID)
	idx.pruneExpiredDeltasLocked(u, now)
	st := u.states[itemID]
	if lastPlayedUnix > 0 && st.LastPlayedUnix > lastPlayedUnix {
		idx.userMu.Unlock()
		return
	}
	st.PositionMS = positionMS
	if lastPlayedUnix > 0 || st.LastPlayedUnix == 0 {
		st.LastPlayedUnix = lastPlayedUnix
	}
	u.states[itemID] = st

	expiresAt := now.Add(idx.userDeltaTTL())
	if existing, ok := u.deltas[itemID]; ok {
		if lastPlayedUnix > 0 && existing.state.LastPlayedUnix > lastPlayedUnix {
			idx.userMu.Unlock()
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
	idx.userMu.Unlock()
	idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
}

// InvalidateUser evicts cached playstate and write-through deltas for userID.
func (idx *Index) InvalidateUser(userID int64) {
	idx.userMu.Lock()
	if u, ok := idx.users[userID]; ok {
		idx.userLRU.Remove(u.elem)
		delete(idx.users, userID)
	}
	idx.userMu.Unlock()
	if userID == 0 {
		idx.userInvalidAllGen.Add(1)
	} else {
		idx.userInvalidGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
	}
}

// InvalidateAllUsers evicts all cached user playstate entries.
func (idx *Index) InvalidateAllUsers() {
	idx.userMu.Lock()
	idx.users = make(map[int64]*userEntry)
	idx.userLRU.Init()
	idx.userMu.Unlock()
	idx.userInvalidAllGen.Add(1)
}

func (idx *Index) getOrLoadUserStates(ctx context.Context, userID int64, loader func(context.Context, int64) (map[int64]UserItemSummary, error)) (map[int64]UserItemSummary, error) {
	if userID == 0 {
		return nil, nil
	}
	idx.userMu.Lock()
	if u, ok := idx.users[userID]; ok && u.loaded {
		idx.userLRU.MoveToFront(u.elem)
		cp := maps.Clone(u.states)
		idx.userMu.Unlock()
		return cp, nil
	}
	call, joining := idx.userInflight[userID]
	if !joining {
		call = &userLoadCall{done: make(chan struct{})}
		idx.userInflight[userID] = call
		idx.userMu.Unlock()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		go func(c *userLoadCall) {
			defer cancel()
			var loaded map[int64]UserItemSummary
			var loadErr error
			defer func() {
				idx.userMu.Lock()
				if idx.userInflight[userID] == c {
					delete(idx.userInflight, userID)
				}
				if loadErr == nil {
					u := idx.ensureUserLocked(userID)
					idx.pruneExpiredDeltasLocked(u, idx.now())
					if !u.loaded {
						merged := make(map[int64]UserItemSummary, len(loaded)+len(u.deltas))
						for id, st := range loaded {
							merged[id] = st
						}
						for id, d := range u.deltas {
							if d.progressOnly {
								st := merged[id]
								st.PositionMS = d.state.PositionMS
								if d.state.LastPlayedUnix >= st.LastPlayedUnix || st.LastPlayedUnix == 0 {
									st.LastPlayedUnix = d.state.LastPlayedUnix
								}
								merged[id] = st
							} else {
								merged[id] = d.state
							}
						}
						u.states = merged
						u.loaded = true
					}
					c.states = maps.Clone(u.states)
				}
				c.err = loadErr
				close(c.done)
				idx.userMu.Unlock()
			}()
			if loader != nil {
				loaded, loadErr = loader(loadCtx, userID)
			}
		}(call)
	} else {
		idx.userMu.Unlock()
	}

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return maps.Clone(call.states), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (idx *Index) getWriteThroughDeltas(userID int64) map[int64]writeThroughDelta {
	if userID == 0 {
		return nil
	}
	now := idx.now()
	idx.userMu.Lock()
	u, ok := idx.users[userID]
	if !ok || len(u.deltas) == 0 {
		idx.userMu.Unlock()
		return nil
	}
	idx.pruneExpiredDeltasLocked(u, now)
	if len(u.deltas) == 0 {
		idx.userMu.Unlock()
		return nil
	}
	cp := maps.Clone(u.deltas)
	idx.userMu.Unlock()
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

// --- In-Memory Test-Stub Query Helpers ---

func (idx *Index) snapshotShards() []*memLibraryShard {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make([]*memLibraryShard, 0, len(idx.shards))
	for _, sh := range idx.shards {
		cp := &memLibraryShard{
			library:        sh.library,
			degraded:       sh.degraded,
			searchDegraded: sh.searchDegraded,
			gen:            sh.gen,
		}
		if !sh.degraded {
			cp.items = maps.Clone(sh.items)
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].library.ID < out[j].library.ID })
	return out
}

func (idx *Index) getShardSnapshot(libraryID int64) (*memLibraryShard, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	sh, ok := idx.shards[libraryID]
	if !ok {
		return nil, false
	}
	sh.lastTouch.Store(idx.nextTouch())
	cp := &memLibraryShard{
		library:        sh.library,
		degraded:       sh.degraded,
		searchDegraded: sh.searchDegraded,
		gen:            sh.gen,
	}
	if !sh.degraded {
		cp.items = maps.Clone(sh.items)
	}
	return cp, true
}

func (idx *Index) findItemSnapshot(itemID int64) (*memLibraryShard, ItemSummary, bool) {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	for _, sh := range idx.shards {
		if sh.degraded {
			continue
		}
		if it, ok := sh.items[itemID]; ok {
			sh.lastTouch.Store(idx.nextTouch())
			return &memLibraryShard{
				library: sh.library,
				items:   maps.Clone(sh.items),
			}, it, true
		}
	}
	return nil, ItemSummary{}, false
}

func (idx *Index) allAccessibleShardsHealthy(access UserAccess) bool {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	if len(idx.shards) == 0 {
		return false
	}
	if !access.AllLibraries {
		for libID := range access.AllowedLibraries {
			sh, ok := idx.shards[libID]
			if !ok || sh.degraded {
				return false
			}
		}
		return true
	}
	for _, sh := range idx.shards {
		if sh.degraded {
			return false
		}
	}
	return true
}

func (sh *memLibraryShard) seasonsForSeries(seriesID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range sh.items {
		if it.Kind == KindSeason && (it.SeriesID == seriesID || it.ParentID == seriesID) {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func (sh *memLibraryShard) episodesForSeries(seriesID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range sh.items {
		if it.Kind == KindEpisode && (it.SeriesID == seriesID || it.ParentID == seriesID) {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func (sh *memLibraryShard) episodesForSeason(seasonID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range sh.items {
		if it.Kind == KindEpisode && it.ParentID == seasonID {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func (sh *memLibraryShard) tracksForAlbum(albumID int64) []ItemSummary {
	var out []ItemSummary
	for _, it := range sh.items {
		if it.Kind == KindTrack && (it.ParentID == albumID || it.SeriesID == albumID) {
			out = append(out, it)
		}
	}
	sortOrderedChildren(out)
	return out
}

func sortOrderedChildren(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].GroupNum != items[j].GroupNum {
			return items[i].GroupNum < items[j].GroupNum
		}
		if items[i].ItemNum != items[j].ItemNum {
			return items[i].ItemNum < items[j].ItemNum
		}
		return items[i].ID < items[j].ID
	})
}

func hydrateMemItemState(sh *memLibraryShard, it *ItemSummary, states map[int64]UserItemSummary, access UserAccess) UserItemSummary {
	st := states[it.ID]
	if !it.Kind.IsContainer() || sh == nil {
		return st
	}
	var leaves []ItemSummary
	switch it.Kind {
	case KindSeries:
		leaves = sh.episodesForSeries(it.ID)
	case KindSeason:
		leaves = sh.episodesForSeason(it.ID)
	case KindAlbum:
		leaves = sh.tracksForAlbum(it.ID)
	}
	var total, watched int32
	for i := range leaves {
		if !access.AllowsItem(&leaves[i]) {
			continue
		}
		total++
		if states[leaves[i].ID].Watched {
			watched++
		}
	}
	if total > 0 {
		st.UnplayedCount = total - watched
		st.PlayedPercent = float32(watched) * 100 / float32(total)
		st.Watched = (watched == total)
	}
	return st
}

func sortMemItems(items []ItemSummary, sortBy SortField, desc bool) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var cmp int
		switch sortBy {
		case SortByAddedAt:
			if a.AddedAtUnix < b.AddedAtUnix {
				cmp = -1
			} else if a.AddedAtUnix > b.AddedAtUnix {
				cmp = 1
			}
		case SortByPremiereDate:
			pa, pb := a.PremiereDate, b.PremiereDate
			if pa == "" && a.ReleaseYear > 0 {
				pa = strconv.Itoa(int(a.ReleaseYear)) + "-01-01"
			}
			if pb == "" && b.ReleaseYear > 0 {
				pb = strconv.Itoa(int(b.ReleaseYear)) + "-01-01"
			}
			// NULLS LAST regardless of ASC/DESC.
			if pa == "" && pb != "" {
				return false
			}
			if pa != "" && pb == "" {
				return true
			}
			if pa < pb {
				cmp = -1
			} else if pa > pb {
				cmp = 1
			}
		case SortByCommunityRating:
			if a.CommunityRating < b.CommunityRating {
				cmp = -1
			} else if a.CommunityRating > b.CommunityRating {
				cmp = 1
			}
		default:
			sa, sb := a.SortTitle, b.SortTitle
			if sa == "" {
				sa = a.Title
			}
			if sb == "" {
				sb = b.Title
			}
			cmp = compareLower(sa, sb)
		}
		if cmp != 0 {
			if desc {
				return cmp > 0
			}
			return cmp < 0
		}
		if desc {
			return a.ID > b.ID
		}
		return a.ID < b.ID
	})
}

func scoreMemSearchItem(it *ItemSummary, qNorm string, qTokens []string, qYear int16) int {
	tNorm := textfold.NormalizeSearchText(it.Title)
	oNorm := textfold.NormalizeSearchText(it.OriginalTitle)
	score := 0
	if tNorm == qNorm || (oNorm != "" && oNorm == qNorm) {
		score = 100
	} else if strings.HasPrefix(tNorm, qNorm) || (oNorm != "" && strings.HasPrefix(oNorm, qNorm)) {
		score = 80
	} else if strings.Contains(tNorm, qNorm) || (oNorm != "" && strings.Contains(oNorm, qNorm)) {
		score = 60
	} else if len(qTokens) > 0 {
		combined := tNorm
		if oNorm != "" {
			combined += " " + oNorm
		}
		for _, tag := range it.Tags {
			if nt := textfold.NormalizeSearchText(tag); nt != "" {
				combined += " " + nt
			}
		}
		if it.ReleaseYear > 0 {
			combined += " " + strconv.Itoa(int(it.ReleaseYear))
		}
		allMatch := true
		for _, tok := range qTokens {
			if !strings.Contains(combined, tok) {
				allMatch = false
				break
			}
		}
		if allMatch {
			score = 40
		}
	}
	if score == 0 && qYear > 0 && it.ReleaseYear == qYear {
		score = 20
	}
	return score
}

func scoreMemFuzzyItem(it *ItemSummary, qRunes []rune, maxDist int) int {
	tNorm := textfold.NormalizeSearchText(it.Title)
	if tNorm == "" {
		return 0
	}
	if d := textfold.LevenshteinWithin([]rune(tNorm), qRunes, maxDist); d <= maxDist {
		return 20 - d*5
	}
	tWords := strings.Fields(tNorm)
	for _, word := range tWords {
		if d := textfold.LevenshteinWithin([]rune(word), qRunes, maxDist); d <= maxDist {
			return 15 - d*5
		}
	}
	qTokens := strings.Fields(string(qRunes))
	if len(qTokens) > 1 && len(tWords) > 0 {
		totalDist := 0
		for _, qt := range qTokens {
			qtr := []rune(qt)
			tokMax := 1
			if len(qtr) < 4 {
				tokMax = 0
			}
			best := tokMax + 1
			for _, w := range tWords {
				if d := textfold.LevenshteinWithin([]rune(w), qtr, tokMax); d < best {
					best = d
				}
			}
			if best > tokMax {
				return 0
			}
			totalDist += best
		}
		if totalDist <= maxDist {
			return 15 - totalDist*4
		}
	}
	return 0
}

func parseQueryYear(qNorm string) int16 {
	if len(qNorm) != 4 {
		return 0
	}
	for i := 0; i < 4; i++ {
		if qNorm[i] < '0' || qNorm[i] > '9' {
			return 0
		}
	}
	y, err := strconv.Atoi(qNorm)
	if err != nil || y < 1880 || y > 2100 {
		return 0
	}
	return int16(y)
}

// compareLower compares strings a and b in Unicode lowercase order without allocating.
func compareLower(a, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		ca, cb := a[i], b[i]
		if ca >= utf8.RuneSelf || cb >= utf8.RuneSelf {
			return compareLowerUTF8(a[i:], b[i:])
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}

func compareLowerUTF8(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		ra, sa := utf8.DecodeRuneInString(a)
		rb, sb := utf8.DecodeRuneInString(b)
		la, lb := unicode.ToLower(ra), unicode.ToLower(rb)
		if la != lb {
			if la < lb {
				return -1
			}
			return 1
		}
		a = a[sa:]
		b = b[sb:]
	}
	if len(a) < len(b) {
		return -1
	}
	if len(a) > len(b) {
		return 1
	}
	return 0
}
