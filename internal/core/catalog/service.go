package catalog

import (
	"context"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/platform/bus"
)

// Repository defines the persistence and fallback boundary for core/catalog.
// Hot reads are served from the sharded CQRS Index; long-tail multi-facet queries,
// on-demand ItemDetail hydration, user playstate hydration, and degraded-library
// fallbacks delegate to Repository (implemented by PGRepository for PostgreSQL 17).
type Repository interface {
	ListLibraries(ctx context.Context) ([]LibraryView, error)
	LoadLibraryShard(ctx context.Context, libraryID int64) (LibraryShardData, error)
	LoadUserState(ctx context.Context, userID int64) (map[int64]UserItemSummary, error)
	GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error)
	QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error)
	QueryLibraryFallback(ctx context.Context, access UserAccess, libraryID int64, kind ItemKind, sortBy SortField, desc bool, offset, limit int) ([]ItemSummary, int, error)
}

// HomeFallbackRepository is an optional extension of Repository that serves Home
// sections (Resume, NextUp, Latest) directly from persistence for degraded shards.
type HomeFallbackRepository interface {
	QueryHomeFallback(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error)
}

// SearchFallbackRepository is an optional extension of Repository that executes
// full-text / trigram search directly against persistence for degraded or unloaded shards.
type SearchFallbackRepository interface {
	QuerySearchFallback(ctx context.Context, access UserAccess, libraryIDs []int64, query string, kinds []ItemKind, limit int) ([]ItemSummary, error)
}

// DrillDownFallbackRepository is an optional extension of Repository that serves
// SeriesDrillDown and GetItemSummary directly from persistence when an item lives
// in a degraded or unloaded shard.
type DrillDownFallbackRepository interface {
	QuerySeriesDrillDownFallback(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error)
	QueryItemSummaryFallback(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error)
}

// ItemSummaryLoader is an optional extension of Repository that loads a small targeted
// set of compact ItemSummary projections for incremental Copy-on-Write shard patching.
type ItemSummaryLoader interface {
	LoadItemSummaries(ctx context.Context, libraryID int64, itemIDs []int64) ([]ItemSummary, error)
}

// BatchDetailRepository is an optional extension of Repository that hydrates
// multiple ItemDetail records in a single pipelined database round-trip.
type BatchDetailRepository interface {
	GetItemDetails(ctx context.Context, itemIDs []int64) (map[int64]ItemDetail, error)
}

// LongTailCapableRepository is an optional extension of Repository indicating
// that QueryLongTail executes full multi-facet filtering against persistence.
type LongTailCapableRepository interface {
	SupportsLongTail() bool
}

type detailLoadCall struct {
	done   chan struct{}
	detail *ItemDetail // immutable canonical detail (UserState cleared)
	err    error
}

// Service combines the sharded Copy-on-Write CQRS Index with Repository fallbacks
// to serve protocol-neutral catalog queries.
type Service struct {
	index       *Index
	repo        Repository
	detailCache *detailCache
	eventBus    bus.Bus

	detailFlightMu sync.Mutex
	detailInflight map[int64]*detailLoadCall
}

// SetEventBus attaches a cluster event bus so transactional mutations (such as
// identity merge/split) publish compact TopicCatalogDelta notifications.
func (s *Service) SetEventBus(b bus.Bus) {
	if s != nil {
		s.eventBus = b
	}
}

// NewService creates a catalog Service backed by idx and repo, sharing idx's
// unified detailCache so MaxMemoryBytes governs all four CQRS pools together.
func NewService(idx *Index, repo Repository) *Service {
	if idx == nil {
		idx = NewIndex(DefaultIndexConfig())
	}
	return &Service{
		index:          idx,
		repo:           repo,
		detailCache:    idx.detailCache,
		detailInflight: make(map[int64]*detailLoadCall),
	}
}

// InvalidateDetail evicts a single item's cached ItemDetail on catalog delta events.
func (s *Service) InvalidateDetail(itemID int64) {
	if s != nil && s.detailCache != nil {
		s.detailCache.InvalidateItem(itemID)
	}
}

// InvalidateLibraryDetails evicts all cached ItemDetails belonging to libraryID.
func (s *Service) InvalidateLibraryDetails(libraryID int64) {
	if s != nil && s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
}

// Index returns the underlying sharded CQRS Index.
func (s *Service) Index() *Index {
	return s.index
}

// Stats returns live operational metrics from the underlying sharded CQRS Index,
// including Core, Search, UserState, and DetailCache memory estimates.
func (s *Service) Stats() IndexStats {
	if s == nil || s.index == nil {
		return IndexStats{}
	}
	return s.index.Stats()
}

// RefreshAll loads every library from the Repository and replaces its shard in Index.
func (s *Service) RefreshAll(ctx context.Context) error {
	if s.repo == nil {
		return nil
	}
	libs, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return err
	}
	for _, lib := range libs {
		data, err := s.repo.LoadLibraryShard(ctx, lib.ID)
		if err != nil {
			return err
		}
		s.index.ReplaceLibrary(data)
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateAll()
	}
	return nil
}

// RefreshLibrary reloads a single library from the Repository and atomically swaps its shard.
func (s *Service) RefreshLibrary(ctx context.Context, libraryID int64) error {
	if s.repo == nil {
		return ErrNotFound
	}
	data, err := s.repo.LoadLibraryShard(ctx, libraryID)
	if err != nil {
		return err
	}
	s.index.ReplaceLibrary(data)
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	return nil
}

// RemoveLibrary removes a deleted library's shard from the in-memory CQRS index
// and evicts any cached item details belonging to that library.
func (s *Service) RemoveLibrary(libraryID int64) {
	if s == nil {
		return
	}
	if s.index != nil {
		s.index.RemoveLibrary(libraryID)
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
}

// RefreshItems incrementally patches a small set of changed, added, or removed
// items (<= maxPatchItems, including hierarchical series/season/episode/album/track
// changes) into an already-loaded non-degraded library shard without reloading the
// full library. Whenever the delta is ineligible (degraded/unloaded shard, > maxPatchItems,
// or single-shard memory budget exceeded), it transparently falls back to RefreshLibrary.
func (s *Service) RefreshItems(ctx context.Context, libraryID int64, itemIDs []int64) error {
	if s.detailCache != nil {
		for _, id := range itemIDs {
			if id > 0 {
				s.detailCache.InvalidateItem(id)
			}
		}
	}

	if s.repo == nil {
		return s.RefreshLibrary(ctx, libraryID)
	}

	uniqueIDs := make([]int64, 0, len(itemIDs))
	seen := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}

	if len(uniqueIDs) == 0 || len(uniqueIDs) > maxPatchItems {
		return s.RefreshLibrary(ctx, libraryID)
	}

	sh := s.index.getShard(libraryID)
	if sh == nil || sh.degraded {
		return s.RefreshLibrary(ctx, libraryID)
	}

	if loader, ok := s.repo.(ItemSummaryLoader); ok {
		loaded, err := loader.LoadItemSummaries(ctx, libraryID, uniqueIDs)
		if err == nil {
			var missingIDs []int64
			if len(loaded) < len(uniqueIDs) {
				present := make(map[int64]struct{}, len(loaded))
				for i := range loaded {
					present[loaded[i].ID] = struct{}{}
				}
				for _, id := range uniqueIDs {
					if _, ok := present[id]; !ok {
						missingIDs = append(missingIDs, id)
					}
				}
			}
			if s.index.ApplyDelta(libraryID, loaded, missingIDs) {
				return nil
			}
		}
	}

	return s.RefreshLibrary(ctx, libraryID)
}

// ApplyPlaystate synchronously writes a playstate transition into the active-user LRU
// for instant Read-Your-Writes across Home, BrowseLibrary, SeriesDrillDown, and GetDetail.
func (s *Service) ApplyPlaystate(userID, itemID int64, state UserItemSummary) {
	s.index.ApplyUserStateDelta(userID, itemID, state)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// into the active-user LRU without overwriting watched, favorite, or play_count.
func (s *Service) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	s.index.ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix)
}

func (s *Service) hydrateUser(ctx context.Context, userID int64) (*userEntry, error) {
	if userID == 0 {
		return nil, nil
	}
	var loader func(context.Context, int64) (map[int64]UserItemSummary, error)
	if s.repo != nil {
		loader = s.repo.LoadUserState
	}
	return s.index.getOrLoadUser(ctx, userID, loader)
}

func overlayFallbackItemState(it *ItemSummary, u *userEntry) {
	if u == nil {
		return
	}
	st, ok := u.getState(it.ID)
	if !ok {
		return
	}
	if it.Kind.IsContainer() {
		// Preserve SQL-computed container progress unless userEntry holds explicit values.
		st.UnplayedCount = it.UserState.UnplayedCount
		st.PlayedPercent = it.UserState.PlayedPercent
		if it.UserState.Watched {
			st.Watched = true
		}
	}
	it.UserState = st
}

// Home aggregates Views, Resume, NextUp, and Latest for the authenticated user.
// Both Resume and NextUp populate UserState.LastPlayedUnix so protocol adapters
// (e.g., compat/plex) can O(k)-merge them into a unified Continue Watching hub.
func (s *Service) Home(ctx context.Context, access UserAccess, limit int) (HomeResult, error) {
	if limit <= 0 {
		limit = 20
	}
	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return HomeResult{}, err
	}

	shards := s.index.snapshotShards()
	var res HomeResult
	var degradedLibIDs []int64

	// 1. Authorized library views.
	if len(shards) > 0 {
		for _, sh := range shards {
			if access.AllowsLibrary(sh.library.ID) {
				res.Views = append(res.Views, sh.library)
			}
		}
	} else if s.repo != nil {
		libs, err := s.repo.ListLibraries(ctx)
		if err != nil {
			return HomeResult{}, err
		}
		for _, lib := range libs {
			if access.AllowsLibrary(lib.ID) {
				res.Views = append(res.Views, lib)
				degradedLibIDs = append(degradedLibIDs, lib.ID)
			}
		}
	}

	activeShards := make([]*libraryShard, 0, len(shards))
	for _, sh := range shards {
		if !access.AllowsLibrary(sh.library.ID) {
			continue
		}
		if sh.degraded {
			degradedLibIDs = append(degradedLibIDs, sh.library.ID)
		} else {
			s.index.touchShard(sh)
			activeShards = append(activeShards, sh)
		}
	}

	// 2 & 3. Resume and NextUp over active shards using zero-clone read-locked access
	// and per-library cached watched series sets.
	if u != nil && len(activeShards) > 0 {
		watchedSeriesByShard := make([][]int64, len(activeShards))
		for i, sh := range activeShards {
			watchedSeriesByShard[i] = u.watchedSeriesForShard(sh)
		}

		findInActive := func(itemID int64) (*libraryShard, itemRef, bool) {
			for _, cand := range activeShards {
				if ref, ok := cand.lookupItem(itemID); ok {
					return cand, ref, true
				}
			}
			return nil, itemRef{basePos: -1}, false
		}

		hasFilters := access.HasItemFilters()

		u.withReadLock(func(u *userEntry) {
			// 2. Resume: iterate only active in-progress items (PositionMS > 0 && !Watched).
			for itemID := range u.resumeIDs {
				sh, ref, found := findInActive(itemID)
				if !found {
					continue
				}
				if !sh.refKind(ref).IsPlayable() || !sh.allowsRef(access, ref) {
					continue
				}
				st, _ := u.getStateInShardLocked(sh, ref)
				if st.PositionMS > 0 && !st.Watched {
					it := sh.materializeRef(ref)
					it.UserState = st
					res.Resume = append(res.Resume, it)
				}
			}

			// 3. NextUp: iterate only the user's cached watched series per active shard.
			for shardIdx, sh := range activeShards {
				for _, seriesID := range watchedSeriesByShard[shardIdx] {
					seriesRef, ok := sh.lookupItem(seriesID)
					if !ok || !sh.allowsRef(access, seriesRef) {
						continue
					}
					eps := sh.episodesForSeries(seriesID)
					if len(eps) == 0 {
						continue
					}

					lastWatchedIdx := -1
					var seriesLastPlayed int64
					for i, epRef := range eps {
						if hasFilters && !sh.allowsRef(access, epRef) {
							continue
						}
						if !u.isWatchedInShardLocked(sh, epRef) {
							continue
						}
						st, _ := u.getStateInShardLocked(sh, epRef)
						if lastWatchedIdx == -1 ||
							st.LastPlayedUnix > seriesLastPlayed ||
							(st.LastPlayedUnix == seriesLastPlayed && i > lastWatchedIdx) {
							lastWatchedIdx = i
							seriesLastPlayed = st.LastPlayedUnix
						}
					}
					if lastWatchedIdx < 0 {
						continue
					}
					if tip := u.seriesLastPlayed[seriesID]; tip > seriesLastPlayed {
						seriesLastPlayed = tip
					}

					for i := lastWatchedIdx + 1; i < len(eps); i++ {
						epRef := eps[i]
						if !sh.allowsRef(access, epRef) {
							continue
						}
						epSt, _ := u.getStateInShardLocked(sh, epRef)
						if epSt.Watched {
							continue
						}
						// If the next episode is already in progress, it belongs in Resume rather than duplicating in NextUp.
						if epSt.PositionMS > 0 {
							break
						}
						ep := sh.materializeRef(epRef)
						epSt.LastPlayedUnix = seriesLastPlayed
						ep.UserState = epSt
						res.NextUp = append(res.NextUp, ep)
						break
					}
				}
			}
		})
	}

	sortResume(res.Resume)
	if len(res.Resume) > limit {
		res.Resume = res.Resume[:limit]
	}

	sortNextUp(res.NextUp)
	if len(res.NextUp) > limit {
		res.NextUp = res.NextUp[:limit]
	}

	// 4. Latest: top recently added items across authorized non-degraded shards
	// (2-way merging base.byAddedDesc and delta.byAddedDesc when delta != nil).
	type latestCandidate struct {
		shard *libraryShard
		ref   itemRef
	}
	var latestPool []latestCandidate
	for _, sh := range activeShards {
		collected := 0
		if sh.delta == nil {
			for _, pos := range sh.base.byAddedDesc {
				if sh.base.items[pos].kindCode == kindCodeSeason {
					continue
				}
				if !allowsCompactItem(access, sh, pos) {
					continue
				}
				latestPool = append(latestPool, latestCandidate{shard: sh, ref: baseRef(pos)})
				collected++
				if collected >= limit {
					break
				}
			}
		} else {
			baseList := sh.base.byAddedDesc
			deltaList := sh.delta.byAddedDesc
			hidden := sh.delta.hiddenBasePos
			bi, di := 0, 0
			for collected < limit && (bi < len(baseList) || di < len(deltaList)) {
				for bi < len(baseList) {
					if _, skip := hidden[baseList[bi]]; skip {
						bi++
						continue
					}
					break
				}
				var ref itemRef
				if bi < len(baseList) && di < len(deltaList) {
					bRef := baseRef(baseList[bi])
					dRef := deltaRef(deltaList[di])
					if sh.compareRefs(SortByAddedAt, true, dRef, bRef) {
						ref = dRef
						di++
					} else {
						ref = bRef
						bi++
					}
				} else if bi < len(baseList) {
					ref = baseRef(baseList[bi])
					bi++
				} else {
					ref = deltaRef(deltaList[di])
					di++
				}
				if sh.refKindCode(ref) == kindCodeSeason {
					continue
				}
				if !sh.allowsRef(access, ref) {
					continue
				}
				latestPool = append(latestPool, latestCandidate{shard: sh, ref: ref})
				collected++
			}
		}
	}

	sort.Slice(latestPool, func(i, j int) bool {
		aa := latestPool[i].shard.refAddedAt(latestPool[i].ref)
		ba := latestPool[j].shard.refAddedAt(latestPool[j].ref)
		if aa != ba {
			return aa > ba
		}
		return latestPool[i].shard.refID(latestPool[i].ref) > latestPool[j].shard.refID(latestPool[j].ref)
	})
	if len(latestPool) > limit {
		latestPool = latestPool[:limit]
	}
	res.Latest = make([]ItemSummary, len(latestPool))
	for i, c := range latestPool {
		it := c.shard.materializeRef(c.ref)
		it.UserState = hydrateItemUserState(c.shard, c.ref, &it, u, access)
		res.Latest[i] = it
	}
	if u != nil {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}

	// 5. Degraded-shard fallback: query Repository for authorized degraded/unloaded
	// libraries and merge into Resume, NextUp, and Latest.
	if len(degradedLibIDs) > 0 && s.repo != nil {
		if fallbackRepo, ok := s.repo.(HomeFallbackRepository); ok {
			fbResume, fbNextUp, fbLatest, err := fallbackRepo.QueryHomeFallback(ctx, access, degradedLibIDs, limit)
			if err != nil {
				return HomeResult{}, err
			}
			if len(fbResume) > 0 {
				if u != nil {
					filtered := fbResume[:0]
					for _, it := range fbResume {
						if st, ok := u.getState(it.ID); ok {
							if st.Watched || st.PositionMS == 0 {
								continue
							}
							if st.LastPlayedUnix >= it.UserState.LastPlayedUnix {
								it.UserState = st
							}
						}
						filtered = append(filtered, it)
					}
					fbResume = filtered
				}
				res.Resume = append(res.Resume, fbResume...)
				sortResume(res.Resume)
				if len(res.Resume) > limit {
					res.Resume = res.Resume[:limit]
				}
			}
			if len(fbNextUp) > 0 {
				res.NextUp = append(res.NextUp, fbNextUp...)
				sortNextUp(res.NextUp)
				if len(res.NextUp) > limit {
					res.NextUp = res.NextUp[:limit]
				}
			}
			if len(fbLatest) > 0 {
				if u != nil {
					for i := range fbLatest {
						overlayFallbackItemState(&fbLatest[i], u)
					}
				}
				res.Latest = append(res.Latest, fbLatest...)
				sortLatest(res.Latest)
				if len(res.Latest) > limit {
					res.Latest = res.Latest[:limit]
				}
			}
		}
	}

	return res, nil
}

func sortResume(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserState.LastPlayedUnix != items[j].UserState.LastPlayedUnix {
			return items[i].UserState.LastPlayedUnix > items[j].UserState.LastPlayedUnix
		}
		return items[i].ID > items[j].ID
	})
}

func sortNextUp(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserState.LastPlayedUnix != items[j].UserState.LastPlayedUnix {
			return items[i].UserState.LastPlayedUnix > items[j].UserState.LastPlayedUnix
		}
		if items[i].SeriesID != items[j].SeriesID {
			return items[i].SeriesID < items[j].SeriesID
		}
		return items[i].ID < items[j].ID
	})
}

func sortLatest(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].AddedAtUnix != items[j].AddedAtUnix {
			return items[i].AddedAtUnix > items[j].AddedAtUnix
		}
		return items[i].ID > items[j].ID
	})
}

// BrowseLibrary returns a sorted, paginated slice of items in libraryID.
// Uses the pre-sorted CQRS shard (merging baseShard + deltaOverlay when present)
// when loaded and non-degraded; seamlessly falls back to Repository.QueryLibraryFallback
// when the library is degraded or unloaded.
func (s *Service) BrowseLibrary(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) ([]ItemSummary, int, error) {
	if !access.AllowsLibrary(libraryID) {
		return nil, 0, ErrForbidden
	}
	if sortBy == "" {
		sortBy = SortBySortTitle
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}

	sh := s.index.getShard(libraryID)
	if sh == nil || sh.degraded {
		if s.repo == nil {
			return nil, 0, ErrNotFound
		}
		items, total, err := s.repo.QueryLibraryFallback(ctx, access, libraryID, kind, sortBy, desc, offset, limit)
		if err != nil {
			return nil, 0, err
		}
		if access.UserID != 0 && len(items) > 0 {
			u, err := s.hydrateUser(ctx, access.UserID)
			if err != nil {
				return nil, 0, err
			}
			for i := range items {
				overlayFallbackItemState(&items[i], u)
			}
		}
		return items, total, nil
	}

	s.index.touchShard(sh)

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, 0, err
	}

	n := sh.totalItems()

	// Fast path when sh.delta == nil (clean or freshly compacted shard).
	if sh.delta == nil {
		if !access.HasItemFilters() {
			unfiltered := kind == ""
			knownKindTotal := n
			knownKind := unfiltered
			if !unfiltered {
				if kc, ok := sh.kindCount(kind); ok {
					knownKindTotal = kc
					knownKind = true
					if kc == 0 {
						return nil, 0, nil
					}
					if kc == n {
						unfiltered = true
					}
				}
			}

			// O(1) total + O(limit) direct slice path.
			if unfiltered {
				if offset >= n || limit == 0 {
					return nil, n, nil
				}
				end := min(offset+limit, n)
				result := make([]ItemSummary, 0, end-offset)
				for k := offset; k < end; k++ {
					pos := sh.baseSortedIndexAt(sortBy, desc, k)
					ref := baseRef(pos)
					cp := sh.materializeBaseItem(pos)
					cp.UserState = hydrateItemUserState(sh, ref, &cp, u, access)
					result = append(result, cp)
				}
				if u != nil {
					s.index.enforceBudgetAfterUserWrite(access.UserID)
				}
				return result, n, nil
			}

			// Mixed-kind shard with O(1) known total: stop scanning as soon as the page is filled.
			if knownKind {
				if offset >= knownKindTotal || limit == 0 {
					return nil, knownKindTotal, nil
				}
				result := make([]ItemSummary, 0, min(limit, knownKindTotal-offset))
				matched := 0
				for k := 0; k < n && len(result) < limit; k++ {
					pos := sh.baseSortedIndexAt(sortBy, desc, k)
					if sh.baseItemKind(pos) != kind {
						continue
					}
					if matched >= offset {
						ref := baseRef(pos)
						cp := sh.materializeBaseItem(pos)
						cp.UserState = hydrateItemUserState(sh, ref, &cp, u, access)
						result = append(result, cp)
					}
					matched++
				}
				if u != nil {
					s.index.enforceBudgetAfterUserWrite(access.UserID)
				}
				return result, knownKindTotal, nil
			}
		}

		// Filtered scan path (parental rating / blocked tags or custom item kind active).
		var result []ItemSummary
		if limit > 0 {
			result = make([]ItemSummary, 0, min(limit, n))
		}
		total := 0
		for k := 0; k < n; k++ {
			pos := sh.baseSortedIndexAt(sortBy, desc, k)
			if kind != "" && sh.baseItemKind(pos) != kind {
				continue
			}
			if !allowsCompactItem(access, sh, pos) {
				continue
			}
			if total >= offset && len(result) < limit {
				ref := baseRef(pos)
				cp := sh.materializeBaseItem(pos)
				cp.UserState = hydrateItemUserState(sh, ref, &cp, u, access)
				result = append(result, cp)
			}
			total++
		}
		if u != nil {
			s.index.enforceBudgetAfterUserWrite(access.UserID)
		}
		return result, total, nil
	}

	// Overlay 2-way merge path (sh.delta != nil): merge sorted baseShard stream
	// (skipping hiddenBasePos) with sorted shardDeltaOverlay stream.
	baseN := len(sh.base.items)
	deltaN := len(sh.delta.bySortTitle)
	hidden := sh.delta.hiddenBasePos
	hasFilters := access.HasItemFilters()

	knownTotal := -1
	if !hasFilters {
		if kind == "" {
			knownTotal = n
		} else if kc, ok := sh.kindCount(kind); ok {
			knownTotal = kc
		}
		if knownTotal >= 0 && (knownTotal == 0 || offset >= knownTotal || limit == 0) {
			return nil, knownTotal, nil
		}
	}

	var result []ItemSummary
	if limit > 0 {
		capHint := limit
		if knownTotal > 0 && knownTotal-offset < capHint {
			capHint = knownTotal - offset
		}
		result = make([]ItemSummary, 0, capHint)
	}

	bi, di := 0, 0
	hiddenLeft := len(hidden)
	matched := 0
	unfiltered := !hasFilters && (kind == "" || knownTotal == n)

	for bi < baseN || di < deltaN {
		if knownTotal >= 0 && len(result) >= limit {
			break
		}

		// Fast jump when unfiltered, all delta items are consumed, and all hidden base positions were passed.
		if unfiltered && di >= deltaN && hiddenLeft == 0 {
			if matched < offset {
				skip := offset - matched
				bi += skip
				matched = offset
				if bi >= baseN {
					break
				}
			}
			pos := sh.baseSortedIndexAt(sortBy, desc, bi)
			bi++
			ref := baseRef(pos)
			cp := sh.materializeBaseItem(pos)
			cp.UserState = hydrateItemUserState(sh, ref, &cp, u, access)
			result = append(result, cp)
			matched++
			continue
		}

		var bPos int32
		hasBase := false
		for bi < baseN {
			p := sh.baseSortedIndexAt(sortBy, desc, bi)
			if hiddenLeft > 0 {
				if _, skip := hidden[p]; skip {
					bi++
					hiddenLeft--
					continue
				}
			}
			bPos = p
			hasBase = true
			break
		}

		var ref itemRef
		if hasBase && di < deltaN {
			bRef := baseRef(bPos)
			dRef := deltaRef(sh.deltaSortedAt(sortBy, desc, di))
			if sh.compareRefs(sortBy, desc, dRef, bRef) {
				ref = dRef
				di++
			} else {
				ref = bRef
				bi++
			}
		} else if hasBase {
			ref = baseRef(bPos)
			bi++
		} else if di < deltaN {
			ref = deltaRef(sh.deltaSortedAt(sortBy, desc, di))
			di++
		} else {
			break
		}

		if kind != "" && sh.refKind(ref) != kind {
			continue
		}
		if hasFilters && !sh.allowsRef(access, ref) {
			continue
		}
		if matched >= offset && len(result) < limit {
			cp := sh.materializeRef(ref)
			cp.UserState = hydrateItemUserState(sh, ref, &cp, u, access)
			result = append(result, cp)
		}
		matched++
	}

	if u != nil {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}
	if knownTotal >= 0 {
		return result, knownTotal, nil
	}
	return result, matched, nil
}

// SeriesDrillDown returns the seasons of seriesID (when seasonID == 0) or the episodes
// of seasonID (when seasonID != 0), each hydrated with exact UserState and Euler-Tour
// UnplayedCount / PlayedPercent. Falls back to DrillDownFallbackRepository when the
// series lives in a degraded or unloaded shard.
func (s *Service) SeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	if seriesID <= 0 {
		return nil, ErrNotFound
	}
	sh, ref, ok := s.index.findItem(seriesID)
	if !ok {
		if s.index.allAccessibleShardsHealthy(access) {
			return nil, ErrNotFound
		}
		if s.repo != nil {
			if fbRepo, ok := s.repo.(DrillDownFallbackRepository); ok {
				items, err := fbRepo.QuerySeriesDrillDownFallback(ctx, access, seriesID, seasonID)
				if err != nil {
					return nil, err
				}
				if access.UserID != 0 && len(items) > 0 {
					u, err := s.hydrateUser(ctx, access.UserID)
					if err != nil {
						return nil, err
					}
					for i := range items {
						overlayFallbackItemState(&items[i], u)
					}
				}
				return items, nil
			}
		}
		return nil, ErrNotFound
	}
	if sh.refKindCode(ref) != kindCodeSeries {
		return nil, ErrNotFound
	}
	if !sh.allowsRef(access, ref) {
		return nil, ErrForbidden
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	if seasonID == 0 {
		children := sh.seasonsForSeries(seriesID)
		if len(children) == 0 {
			children = sh.episodesForSeries(seriesID)
		}
		out := make([]ItemSummary, 0, len(children))
		for _, cRef := range children {
			if !sh.allowsRef(access, cRef) {
				continue
			}
			it := sh.materializeRef(cRef)
			it.UserState = hydrateItemUserState(sh, cRef, &it, u, access)
			out = append(out, it)
		}
		if u != nil {
			s.index.enforceBudgetAfterUserWrite(access.UserID)
		}
		return out, nil
	}

	seaRef, ok := sh.lookupItem(seasonID)
	if !ok {
		return nil, ErrNotFound
	}
	if sh.refKindCode(seaRef) != kindCodeSeason || (sh.refSeriesID(seaRef) != seriesID && sh.refParentID(seaRef) != seriesID) {
		return nil, ErrNotFound
	}
	if !sh.allowsRef(access, seaRef) {
		return nil, ErrForbidden
	}

	epRefs := sh.episodesForSeason(seasonID)
	out := make([]ItemSummary, 0, len(epRefs))
	for _, epRef := range epRefs {
		if !sh.allowsRef(access, epRef) {
			continue
		}
		ep := sh.materializeRef(epRef)
		ep.UserState = hydrateItemUserState(sh, epRef, &ep, u, access)
		out = append(out, ep)
	}
	if u != nil {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}
	return out, nil
}

// GetItemSummary returns a single item's compact CQRS summary with live UserState
// (including Euler-Tour UnplayedCount and PlayedPercent for containers). Falls back
// to DrillDownFallbackRepository when the item lives in a degraded or unloaded shard.
func (s *Service) GetItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	sh, ref, ok := s.index.findItem(itemID)
	if !ok {
		if s.index.allAccessibleShardsHealthy(access) {
			return ItemSummary{}, ErrNotFound
		}
		if s.repo != nil {
			if fbRepo, ok := s.repo.(DrillDownFallbackRepository); ok {
				it, err := fbRepo.QueryItemSummaryFallback(ctx, access, itemID)
				if err != nil {
					return ItemSummary{}, err
				}
				if !access.AllowsItem(&it) {
					return ItemSummary{}, ErrForbidden
				}
				if access.UserID != 0 {
					u, err := s.hydrateUser(ctx, access.UserID)
					if err != nil {
						return ItemSummary{}, err
					}
					overlayFallbackItemState(&it, u)
				}
				return it, nil
			}
		}
		return ItemSummary{}, ErrNotFound
	}
	if !sh.allowsRef(access, ref) {
		return ItemSummary{}, ErrForbidden
	}
	it := sh.materializeRef(ref)
	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return ItemSummary{}, err
	}
	it.UserState = hydrateItemUserState(sh, ref, &it, u, access)
	if u != nil {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}
	return it, nil
}

// Search executes EN + CJK bigram/trigram search (with diacritic/Trad->Simp CJK folding,
// O(log N + K) 1-char prefix search, and bounded typo-tolerant fallback) across all
// authorized shards whose Search Tier is resident, and merges results from
// SearchFallbackRepository for any authorized degraded, Core-Only, or unloaded shards.
func (s *Service) Search(ctx context.Context, access UserAccess, query string, kinds []ItemKind, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 25
	}
	qNorm := normalizeSearchText(query)
	if qNorm == "" {
		return nil, nil
	}
	qTokens := strings.Fields(qNorm)
	qGrams := extractQueryGrams(qNorm)

	var kindSet map[ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			kindSet[k] = struct{}{}
		}
	}

	shards := s.index.snapshotShards()
	var activeShards []*libraryShard
	var degradedLibIDs []int64

	if len(shards) > 0 {
		for _, sh := range shards {
			if !access.AllowsLibrary(sh.library.ID) {
				continue
			}
			if sh.degraded || sh.searchDegraded {
				degradedLibIDs = append(degradedLibIDs, sh.library.ID)
			} else {
				s.index.touchShard(sh)
				activeShards = append(activeShards, sh)
			}
		}
	} else if s.repo != nil {
		libs, err := s.repo.ListLibraries(ctx)
		if err != nil {
			return nil, err
		}
		for _, lib := range libs {
			if access.AllowsLibrary(lib.ID) {
				degradedLibIDs = append(degradedLibIDs, lib.ID)
			}
		}
	}

	qYear := parseQueryYear(qNorm)
	top := newSearchTopK(limit)
	for _, sh := range activeShards {
		sh.searchInto(qNorm, qTokens, qGrams, qYear, access, kindSet, &top)
	}

	// Typo-tolerant fuzzy fallback when exact AND-intersection returns 0 hits and query >= 4 runes.
	if len(top.hits) == 0 && utf8.RuneCountInString(qNorm) >= 4 {
		for _, sh := range activeShards {
			for _, c := range sh.searchFuzzy(qNorm, qTokens, access, kindSet) {
				top.push(c.shard, c.ref, c.score)
			}
		}
	}

	// Fast path: all authorized libraries served from RAM with zero degraded fallback.
	if len(degradedLibIDs) == 0 || s.repo == nil {
		ranked := top.sortedHits()
		if len(ranked) == 0 {
			return nil, nil
		}
		u, err := s.hydrateUser(ctx, access.UserID)
		if err != nil {
			return nil, err
		}
		out := make([]ItemSummary, len(ranked))
		for i, m := range ranked {
			it := m.shard.materializeRef(m.ref)
			it.UserState = hydrateItemUserState(m.shard, m.ref, &it, u, access)
			out[i] = it
		}
		if u != nil {
			s.index.enforceBudgetAfterUserWrite(access.UserID)
		}
		return out, nil
	}

	type mergedHit struct {
		shard     *libraryShard
		ref       itemRef
		fallback  ItemSummary
		score     int
		sortTitle string
		id        int64
	}

	rankedRAM := top.sortedHits()
	merged := make([]mergedHit, 0, len(rankedRAM)+limit)
	seenIDs := make(map[int64]struct{}, len(rankedRAM)+limit)
	for _, m := range rankedRAM {
		seenIDs[m.id] = struct{}{}
		merged = append(merged, mergedHit{
			shard:     m.shard,
			ref:       m.ref,
			score:     m.score,
			sortTitle: m.sortTitle,
			id:        m.id,
		})
	}

	// Degraded or Core-Only shard search fallback: query Repository and merge/rank with RAM hits.
	if fbRepo, ok := s.repo.(SearchFallbackRepository); ok {
		fbItems, err := fbRepo.QuerySearchFallback(ctx, access, degradedLibIDs, query, kinds, limit)
		if err != nil {
			return nil, err
		}
		for _, it := range fbItems {
			if len(kindSet) > 0 {
				if _, ok := kindSet[it.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&it) {
				continue
			}
			if _, dup := seenIDs[it.ID]; dup {
				continue
			}
			seenIDs[it.ID] = struct{}{}
			score := scoreSearchMatch(&it, normalizeSearchText(it.Title), normalizeSearchText(it.OriginalTitle), qNorm, qTokens)
			if score == 0 {
				score = 10
			}
			sortTitle := it.SortTitle
			if sortTitle == "" {
				sortTitle = it.Title
			}
			merged = append(merged, mergedHit{
				fallback:  it,
				score:     score,
				sortTitle: sortTitle,
				id:        it.ID,
			})
		}
	}

	if len(merged) == 0 {
		return nil, nil
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].score != merged[j].score {
			return merged[i].score > merged[j].score
		}
		if cmp := compareLower(merged[i].sortTitle, merged[j].sortTitle); cmp != 0 {
			return cmp < 0
		}
		return merged[i].id < merged[j].id
	})

	if len(merged) > limit {
		merged = merged[:limit]
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	out := make([]ItemSummary, len(merged))
	for i, m := range merged {
		if m.shard != nil {
			it := m.shard.materializeRef(m.ref)
			it.UserState = hydrateItemUserState(m.shard, m.ref, &it, u, access)
			out[i] = it
		} else {
			it := m.fallback
			if sh, ref, ok := s.index.findItem(it.ID); ok {
				it.UserState = hydrateItemUserState(sh, ref, &it, u, access)
			} else {
				overlayFallbackItemState(&it, u)
			}
			out[i] = it
		}
	}
	if u != nil {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}
	return out, nil
}

// GetDetail performs on-demand ItemDetail hydration backed by a bounded sharded
// LRU cache with safety TTL, deep-copy isolation, and per-item singleflight
// coalescing on cache misses, while always enforcing UserAccess policies and
// overlaying live UserState from the active-user LRU.
func (s *Service) GetDetail(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	if s.repo == nil {
		return nil, ErrNotFound
	}
	var detail *ItemDetail
	if s.detailCache != nil {
		if cached, ok := s.detailCache.Get(itemID); ok {
			detail = cached
		}
	}
	if detail == nil {
		loaded, err := s.loadDetailSingleflight(ctx, itemID)
		if err != nil {
			return nil, err
		}
		detail = loaded
	}

	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return nil, ErrForbidden
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}
	sh, ref, found := s.index.findItem(itemID)
	if found && sh != nil {
		detail.UserState = hydrateItemUserState(sh, ref, &detail.ItemSummary, u, access)
	} else if u != nil {
		if st, ok := u.getState(itemID); ok {
			detail.UserState = st
		}
	}
	if u != nil {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}
	return detail, nil
}

func (s *Service) loadDetailSingleflight(ctx context.Context, itemID int64) (*ItemDetail, error) {
	s.detailFlightMu.Lock()
	if s.detailCache != nil {
		if cached, ok := s.detailCache.Get(itemID); ok {
			s.detailFlightMu.Unlock()
			return cached, nil
		}
	}
	call, joining := s.detailInflight[itemID]
	if !joining {
		if err := ctx.Err(); err != nil {
			s.detailFlightMu.Unlock()
			return nil, err
		}
		var shardEpoch uint64
		if s.detailCache != nil {
			shardEpoch = s.detailCache.ShardEpoch(itemID)
		}
		call = &detailLoadCall{done: make(chan struct{})}
		s.detailInflight[itemID] = call
		s.detailFlightMu.Unlock()

		// Run DB load with context.WithoutCancel(ctx) bounded by singleflightLoadTimeout
		// so first-caller cancellation cannot cascade to coalesced waiters.
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		go func(c *detailLoadCall) {
			defer cancel()
			var canonical *ItemDetail
			var loadErr error
			defer func() {
				s.detailFlightMu.Lock()
				if s.detailInflight[itemID] == c {
					delete(s.detailInflight, itemID)
				}
				c.detail = canonical
				c.err = loadErr
				close(c.done)
				s.detailFlightMu.Unlock()
			}()

			loaded, err := s.repo.GetItemDetail(loadCtx, itemID)
			if err == nil && loaded == nil {
				err = ErrNotFound
			}
			loadErr = err
			if err == nil {
				if len(loaded.Tags) == 0 && len(loaded.ItemSummary.Tags) > 0 {
					loaded.Tags = loaded.ItemSummary.Tags
				} else if len(loaded.ItemSummary.Tags) == 0 && len(loaded.Tags) > 0 {
					loaded.ItemSummary.Tags = loaded.Tags
				}
				canonical = cloneItemDetail(loaded)
				canonical.UserState = UserItemSummary{}
				if s.detailCache != nil {
					s.detailCache.SetImmutableIfEpoch(canonical, shardEpoch)
					s.index.enforceBudgetAfterDetailWrite()
				}
			}
		}(call)
	} else {
		s.detailFlightMu.Unlock()
	}

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		if call.detail == nil {
			return nil, ErrNotFound
		}
		return cloneItemDetail(call.detail), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// GetDetails hydrates multiple ItemDetail records, serving hits from detailCache,
// fetching all uncached misses in a single bulk repository round-trip when supported,
// enforcing UserAccess RBAC, and overlaying live UserState.
func (s *Service) GetDetails(ctx context.Context, access UserAccess, itemIDs []int64) (map[int64]ItemDetail, error) {
	out := make(map[int64]ItemDetail)
	if s == nil || s.repo == nil || len(itemIDs) == 0 {
		return out, nil
	}

	seen := make(map[int64]struct{}, len(itemIDs))
	uniqueIDs := make([]int64, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return out, nil
	}

	raw := make(map[int64]*ItemDetail, len(uniqueIDs))
	var misses []int64
	var missEpochs map[int64]uint64
	for _, id := range uniqueIDs {
		if sh, ref, found := s.index.findItem(id); found && !sh.allowsRef(access, ref) {
			continue
		}
		if s.detailCache != nil {
			if cached, ok := s.detailCache.Get(id); ok {
				raw[id] = cached
				continue
			}
			if missEpochs == nil {
				missEpochs = make(map[int64]uint64, len(uniqueIDs))
			}
			missEpochs[id] = s.detailCache.ShardEpoch(id)
		}
		misses = append(misses, id)
	}

	if len(misses) > 0 {
		if batchRepo, ok := s.repo.(BatchDetailRepository); ok {
			fetched, err := batchRepo.GetItemDetails(ctx, misses)
			if err != nil {
				return nil, err
			}
			for id, det := range fetched {
				if len(det.Tags) == 0 && len(det.ItemSummary.Tags) > 0 {
					det.Tags = det.ItemSummary.Tags
				} else if len(det.ItemSummary.Tags) == 0 && len(det.Tags) > 0 {
					det.ItemSummary.Tags = det.Tags
				}
				canonical := cloneItemDetail(&det)
				canonical.UserState = UserItemSummary{}
				if s.detailCache != nil {
					s.detailCache.SetImmutableIfEpoch(canonical, missEpochs[id])
				}
				raw[id] = cloneItemDetail(canonical)
			}
			if s.detailCache != nil && len(fetched) > 0 {
				s.index.enforceBudgetAfterDetailWrite()
			}
		} else {
			for _, id := range misses {
				loaded, err := s.loadDetailSingleflight(ctx, id)
				if err != nil {
					if err == ErrNotFound {
						continue
					}
					return nil, err
				}
				raw[id] = loaded
			}
		}
	}

	var u *userEntry
	if access.UserID != 0 && len(raw) > 0 {
		var err error
		u, err = s.hydrateUser(ctx, access.UserID)
		if err != nil {
			return nil, err
		}
	}
	for id, det := range raw {
		if det == nil || !access.AllowsItem(&det.ItemSummary) || !access.AllowsTags(det.Tags) {
			continue
		}
		if sh, ref, found := s.index.findItem(id); found && sh != nil {
			det.UserState = hydrateItemUserState(sh, ref, &det.ItemSummary, u, access)
		} else if u != nil {
			if st, ok := u.getState(id); ok {
				det.UserState = st
			}
		}
		out[id] = *det
	}
	if u != nil && len(out) > 0 {
		s.index.enforceBudgetAfterUserWrite(access.UserID)
	}
	return out, nil
}

// SupportsLongTail reports whether the backing Repository implements full
// multi-facet QueryLongTail filtering against persistence.
func (s *Service) SupportsLongTail() bool {
	if s == nil || s.repo == nil {
		return false
	}
	if capRepo, ok := s.repo.(LongTailCapableRepository); ok {
		return capRepo.SupportsLongTail()
	}
	return false
}

// QueryLongTail routes multi-facet queries directly to Repository and overlays live UserState.
func (s *Service) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if s.repo == nil {
		return nil, 0, ErrNotFound
	}
	items, total, err := s.repo.QueryLongTail(ctx, access, filter)
	if err != nil {
		return nil, 0, err
	}
	if access.UserID != 0 && len(items) > 0 {
		u, err := s.hydrateUser(ctx, access.UserID)
		if err != nil {
			return nil, 0, err
		}
		for i := range items {
			if sh, ref, ok := s.index.findItem(items[i].ID); ok {
				items[i].UserState = hydrateItemUserState(sh, ref, &items[i], u, access)
			} else {
				overlayFallbackItemState(&items[i], u)
			}
		}
		if u != nil {
			s.index.enforceBudgetAfterUserWrite(access.UserID)
		}
	}
	return items, total, nil
}
