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

// NewService creates a catalog Service backed by idx and repo.
func NewService(idx *Index, repo Repository) *Service {
	if idx == nil {
		idx = NewIndex(DefaultIndexConfig())
	}
	return &Service{
		index:          idx,
		repo:           repo,
		detailCache:    newDetailCache(defaultDetailCacheCap),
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
// including user-state and detail-cache memory estimates.
func (s *Service) Stats() IndexStats {
	if s == nil || s.index == nil {
		return IndexStats{}
	}
	stats := s.index.Stats()
	if s.detailCache != nil {
		stats.DetailCacheBytes = s.detailCache.EstimatedBytes()
		stats.TotalMemoryBytes += stats.DetailCacheBytes
	}
	return stats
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
	// and per-(shard.generation, watchedVer) cached watched series sets.
	if u != nil && len(activeShards) > 0 {
		watchedSeriesByShard := make([][]int64, len(activeShards))
		for i, sh := range activeShards {
			watchedSeriesByShard[i] = u.watchedSeriesForShard(sh)
		}

		findInActive := func(itemID int64) (*libraryShard, int32, bool) {
			for _, cand := range activeShards {
				if idxPos, ok := cand.byID.Get(itemID); ok {
					return cand, idxPos, true
				}
			}
			return nil, 0, false
		}

		hasFilters := access.HasItemFilters()

		u.withReadLock(func(u *userEntry) {
			// 2. Resume: iterate only active in-progress items (PositionMS > 0 && !Watched).
			for itemID := range u.resumeIDs {
				sh, pos, found := findInActive(itemID)
				if !found {
					continue
				}
				if !sh.itemKind(pos).IsPlayable() || !allowsCompactItem(access, sh, pos) {
					continue
				}
				st, _ := u.getStateLocked(itemID)
				if st.PositionMS > 0 && !st.Watched {
					it := sh.materializeItem(pos)
					it.UserState = st
					res.Resume = append(res.Resume, it)
				}
			}

			// 3. NextUp: iterate only the user's cached watched series per active shard.
			for shardIdx, sh := range activeShards {
				for _, seriesID := range watchedSeriesByShard[shardIdx] {
					seriesPos, ok := sh.byID.Get(seriesID)
					if !ok || !allowsCompactItem(access, sh, seriesPos) {
						continue
					}
					eps := sh.episodesBySeries.Get(seriesID)
					if len(eps) == 0 {
						continue
					}

					lastWatchedIdx := -1
					var seriesLastPlayed int64
					for i, epPos := range eps {
						if hasFilters && !allowsCompactItem(access, sh, epPos) {
							continue
						}
						epID := sh.items[epPos].id
						if !u.isWatchedLocked(epID) {
							continue
						}
						st, _ := u.getStateLocked(epID)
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

					for i := lastWatchedIdx + 1; i < len(eps); i++ {
						epPos := eps[i]
						if !allowsCompactItem(access, sh, epPos) {
							continue
						}
						epID := sh.items[epPos].id
						epSt, _ := u.getStateLocked(epID)
						if epSt.Watched {
							continue
						}
						// If the next episode is already in progress, it belongs in Resume rather than duplicating in NextUp.
						if epSt.PositionMS > 0 {
							break
						}
						ep := sh.materializeItem(epPos)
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

	// 4. Latest: top recently added items across authorized non-degraded shards.
	type latestCandidate struct {
		shard *libraryShard
		idx   int32
	}
	var latestPool []latestCandidate
	for _, sh := range activeShards {
		collected := 0
		for _, pos := range sh.byAddedDesc {
			if sh.items[pos].kindCode == kindCodeSeason {
				continue
			}
			if !allowsCompactItem(access, sh, pos) {
				continue
			}
			latestPool = append(latestPool, latestCandidate{shard: sh, idx: pos})
			collected++
			if collected >= limit {
				break
			}
		}
	}

	sort.Slice(latestPool, func(i, j int) bool {
		a := &latestPool[i].shard.items[latestPool[i].idx]
		b := &latestPool[j].shard.items[latestPool[j].idx]
		if a.addedAtUnix != b.addedAtUnix {
			return a.addedAtUnix > b.addedAtUnix
		}
		return a.id > b.id
	})
	if len(latestPool) > limit {
		latestPool = latestPool[:limit]
	}
	res.Latest = make([]ItemSummary, len(latestPool))
	for i, c := range latestPool {
		it := c.shard.materializeItem(c.idx)
		it.UserState = hydrateItemUserState(c.shard, &it, u, access)
		res.Latest[i] = it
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

// sortedIndexAt returns the item index at rank k (0 <= k < len(sh.items)) for the
// requested sort order and direction, matching PostgreSQL NULLS LAST semantics for
// ascending PremiereDate and CommunityRating.
func (sh *libraryShard) sortedIndexAt(sortBy SortField, desc bool, k int) int32 {
	n := len(sh.items)
	switch sortBy {
	case SortByAddedAt:
		if desc {
			return sh.byAddedDesc[k]
		}
		return sh.byAddedDesc[n-1-k]
	case SortByPremiereDate:
		if desc {
			return sh.byPremiereDesc[k]
		}
		if k < sh.premiereNonEmpty {
			return sh.byPremiereDesc[sh.premiereNonEmpty-1-k]
		}
		return sh.byPremiereDesc[k]
	case SortByCommunityRating:
		if desc {
			return sh.byRatingDesc[k]
		}
		if k < sh.ratingNonZero {
			return sh.byRatingDesc[sh.ratingNonZero-1-k]
		}
		return sh.byRatingDesc[k]
	default: // SortBySortTitle
		if !desc {
			return sh.bySortTitle[k]
		}
		return sh.bySortTitle[n-1-k]
	}
}

// BrowseLibrary returns a sorted, paginated slice of items in libraryID.
// Uses the pre-sorted CQRS shard when loaded and non-degraded; seamlessly falls
// back to Repository.QueryLibraryFallback when the library is degraded or unloaded.
// Unfiltered reads (no parental rating / tag restrictions and either kind == ""
// or a homogeneous-kind shard) execute in O(1) total + O(limit) slice time.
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

	n := len(sh.items)

	// Fast path when no parental-rating or blocked-tag filters are active.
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
				pos := sh.sortedIndexAt(sortBy, desc, k)
				cp := sh.materializeItem(pos)
				cp.UserState = hydrateItemUserState(sh, &cp, u, access)
				result = append(result, cp)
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
				pos := sh.sortedIndexAt(sortBy, desc, k)
				if sh.itemKind(pos) != kind {
					continue
				}
				if matched >= offset {
					cp := sh.materializeItem(pos)
					cp.UserState = hydrateItemUserState(sh, &cp, u, access)
					result = append(result, cp)
				}
				matched++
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
		pos := sh.sortedIndexAt(sortBy, desc, k)
		if kind != "" && sh.itemKind(pos) != kind {
			continue
		}
		if !allowsCompactItem(access, sh, pos) {
			continue
		}
		if total >= offset && len(result) < limit {
			cp := sh.materializeItem(pos)
			cp.UserState = hydrateItemUserState(sh, &cp, u, access)
			result = append(result, cp)
		}
		total++
	}

	return result, total, nil
}

// SeriesDrillDown returns the seasons of seriesID (when seasonID == 0) or the episodes
// of seasonID (when seasonID != 0), each hydrated with exact UserState and Euler-Tour
// UnplayedCount / PlayedPercent. Falls back to DrillDownFallbackRepository when the
// series lives in a degraded or unloaded shard.
func (s *Service) SeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	sh, pos, ok := s.index.findItem(seriesID)
	if !ok {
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
	if sh.items[pos].kindCode != kindCodeSeries {
		return nil, ErrNotFound
	}
	if !allowsCompactItem(access, sh, pos) {
		return nil, ErrForbidden
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	if seasonID == 0 {
		indices := sh.seasonsBySeries.Get(seriesID)
		if len(indices) == 0 {
			indices = sh.episodesBySeries.Get(seriesID)
		}
		out := make([]ItemSummary, 0, len(indices))
		for _, idxPos := range indices {
			if !allowsCompactItem(access, sh, idxPos) {
				continue
			}
			it := sh.materializeItem(idxPos)
			it.UserState = hydrateItemUserState(sh, &it, u, access)
			out = append(out, it)
		}
		return out, nil
	}

	seaPos, ok := sh.byID.Get(seasonID)
	if !ok {
		return nil, ErrNotFound
	}
	season := &sh.items[seaPos]
	if season.kindCode != kindCodeSeason || (season.seriesID != seriesID && season.parentID != seriesID) {
		return nil, ErrNotFound
	}
	if !allowsCompactItem(access, sh, seaPos) {
		return nil, ErrForbidden
	}

	epIndices := sh.episodesByParent.Get(seasonID)
	out := make([]ItemSummary, 0, len(epIndices))
	for _, epPos := range epIndices {
		if !allowsCompactItem(access, sh, epPos) {
			continue
		}
		ep := sh.materializeItem(epPos)
		ep.UserState = hydrateItemUserState(sh, &ep, u, access)
		out = append(out, ep)
	}
	return out, nil
}

// GetItemSummary returns a single item's compact CQRS summary with live UserState
// (including Euler-Tour UnplayedCount and PlayedPercent for containers). Falls back
// to DrillDownFallbackRepository when the item lives in a degraded or unloaded shard.
func (s *Service) GetItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	sh, pos, ok := s.index.findItem(itemID)
	if !ok {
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
	if !allowsCompactItem(access, sh, pos) {
		return ItemSummary{}, ErrForbidden
	}
	it := sh.materializeItem(pos)
	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return ItemSummary{}, err
	}
	it.UserState = hydrateItemUserState(sh, &it, u, access)
	return it, nil
}

// Search executes EN + CJK bigram/trigram search (with diacritic/Trad->Simp CJK folding
// and bounded typo-tolerant fallback) across all authorized shards whose Search Tier is
// resident, and merges results from SearchFallbackRepository for any authorized degraded,
// Core-Only (searchDegraded), or unloaded shards.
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
				top.push(c.shard, c.idx, c.score)
			}
		}
	}

	// Fast path: all authorized libraries served from RAM with zero degraded fallback.
	// Items across shards have globally unique IDs, so no dedup map or lowercase copy is needed.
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
			it := m.shard.materializeItem(m.idx)
			it.UserState = hydrateItemUserState(m.shard, &it, u, access)
			out[i] = it
		}
		return out, nil
	}

	type mergedHit struct {
		shard     *libraryShard
		idx       int32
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
			idx:       m.idx,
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
		if cmp := compareLowerASCII(merged[i].sortTitle, merged[j].sortTitle); cmp != 0 {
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
			it := m.shard.materializeItem(m.idx)
			it.UserState = hydrateItemUserState(m.shard, &it, u, access)
			out[i] = it
		} else {
			it := m.fallback
			if sh, _, ok := s.index.findItem(it.ID); ok {
				it.UserState = hydrateItemUserState(sh, &it, u, access)
			} else {
				overlayFallbackItemState(&it, u)
			}
			out[i] = it
		}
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
	sh, _, found := s.index.findItem(itemID)
	if found && sh != nil {
		detail.UserState = hydrateItemUserState(sh, &detail.ItemSummary, u, access)
	} else if u != nil {
		if st, ok := u.getState(itemID); ok {
			detail.UserState = st
		}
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
	if call, ok := s.detailInflight[itemID]; ok {
		s.detailFlightMu.Unlock()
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

	var shardEpoch uint64
	if s.detailCache != nil {
		shardEpoch = s.detailCache.ShardEpoch(itemID)
	}
	call := &detailLoadCall{done: make(chan struct{})}
	s.detailInflight[itemID] = call
	s.detailFlightMu.Unlock()

	loaded, err := s.repo.GetItemDetail(ctx, itemID)
	if err == nil && loaded == nil {
		err = ErrNotFound
	}

	var canonical *ItemDetail
	if err == nil {
		if len(loaded.Tags) == 0 && len(loaded.ItemSummary.Tags) > 0 {
			loaded.Tags = loaded.ItemSummary.Tags
		} else if len(loaded.ItemSummary.Tags) == 0 && len(loaded.Tags) > 0 {
			loaded.ItemSummary.Tags = loaded.Tags
		}
		canonical = cloneItemDetail(loaded)
		canonical.UserState = UserItemSummary{}
		if s.detailCache != nil {
			s.detailCache.SetIfEpoch(canonical, shardEpoch)
		}
	}

	s.detailFlightMu.Lock()
	delete(s.detailInflight, itemID)
	call.detail = canonical
	call.err = err
	close(call.done)
	s.detailFlightMu.Unlock()

	if err != nil {
		return nil, err
	}
	return cloneItemDetail(canonical), nil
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
			if sh, _, ok := s.index.findItem(items[i].ID); ok {
				items[i].UserState = hydrateItemUserState(sh, &items[i], u, access)
			} else {
				overlayFallbackItemState(&items[i], u)
			}
		}
	}
	return items, total, nil
}
