package catalog

import (
	"context"
	"sort"
	"strings"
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

// ItemSummaryLoader is an optional extension of Repository that loads a small targeted
// set of compact ItemSummary projections for incremental Copy-on-Write shard patching.
type ItemSummaryLoader interface {
	LoadItemSummaries(ctx context.Context, libraryID int64, itemIDs []int64) ([]ItemSummary, error)
}

// Service combines the sharded Copy-on-Write CQRS Index with Repository fallbacks
// to serve protocol-neutral catalog queries.
type Service struct {
	index       *Index
	repo        Repository
	detailCache *detailCache
}

// NewService creates a catalog Service backed by idx and repo.
func NewService(idx *Index, repo Repository) *Service {
	if idx == nil {
		idx = NewIndex(DefaultIndexConfig())
	}
	return &Service{
		index:       idx,
		repo:        repo,
		detailCache: newDetailCache(defaultDetailCacheCap),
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

// Stats returns live operational metrics from the underlying sharded CQRS Index.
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

// RefreshItems incrementally patches a small set of changed/added items (<= 32)
// into an already-loaded non-degraded library shard without reloading the full
// library. Whenever the patch is ineligible (degraded/unloaded shard, > 32 items,
// missing/deleted items, hierarchical tree changes, or memory budget pressure),
// it transparently falls back to RefreshLibrary.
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
		if err == nil && len(loaded) == len(uniqueIDs) {
			if s.index.PatchItems(libraryID, loaded) {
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
			activeShards = append(activeShards, sh)
		}
	}

	// 2 & 3. Resume and NextUp over active shards using zero-clone read-locked access
	// to the user's secondary resumeIDs and watchedIDs sets.
	if u != nil && len(activeShards) > 0 {
		type seriesRef struct {
			shard    *libraryShard
			seriesID int64
		}

		findInActive := func(itemID int64) (*libraryShard, int32, bool) {
			for _, cand := range activeShards {
				if idxPos, ok := cand.byID[itemID]; ok {
					return cand, idxPos, true
				}
			}
			return nil, 0, false
		}

		u.withReadLock(func(userStates map[int64]UserItemSummary, resumeIDs, watchedIDs map[int64]struct{}) {
			// 2. Resume: iterate only active in-progress items (PositionMS > 0 && !Watched).
			for itemID := range resumeIDs {
				sh, pos, found := findInActive(itemID)
				if !found {
					continue
				}
				it := sh.items[pos]
				if !it.Kind.IsPlayable() || !access.AllowsItem(&it) {
					continue
				}
				st := userStates[itemID]
				if st.PositionMS > 0 && !st.Watched {
					it.UserState = st
					res.Resume = append(res.Resume, it)
				}
			}

			// 3. NextUp: collect series with at least one watched episode from watchedIDs.
			watchedSeries := make(map[int64]seriesRef)
			for itemID := range watchedIDs {
				sh, pos, found := findInActive(itemID)
				if !found {
					continue
				}
				it := &sh.items[pos]
				if it.Kind != KindEpisode || it.SeriesID == 0 || !access.AllowsItem(it) {
					continue
				}
				watchedSeries[it.SeriesID] = seriesRef{shard: sh, seriesID: it.SeriesID}
			}

			for _, ref := range watchedSeries {
				sh := ref.shard
				seriesPos, ok := sh.byID[ref.seriesID]
				if !ok {
					continue
				}
				if !access.AllowsItem(&sh.items[seriesPos]) {
					continue
				}
				eps := sh.episodesBySeries[ref.seriesID]
				if len(eps) == 0 {
					continue
				}

				lastWatchedIdx := -1
				var seriesLastPlayed int64
				for i, epPos := range eps {
					epID := sh.items[epPos].ID
					st, ok := userStates[epID]
					if !ok || !st.Watched {
						continue
					}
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
					ep := sh.items[eps[i]]
					if !access.AllowsItem(&ep) {
						continue
					}
					epSt := userStates[ep.ID]
					if epSt.Watched {
						continue
					}
					// If the next episode is already in progress, it belongs in Resume rather than duplicating in NextUp.
					if epSt.PositionMS > 0 {
						break
					}
					epSt.LastPlayedUnix = seriesLastPlayed
					ep.UserState = epSt
					res.NextUp = append(res.NextUp, ep)
					break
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
			it := &sh.items[pos]
			if it.Kind == KindSeason {
				continue
			}
			if !access.AllowsItem(it) {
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
		if a.AddedAtUnix != b.AddedAtUnix {
			return a.AddedAtUnix > b.AddedAtUnix
		}
		return a.ID > b.ID
	})
	if len(latestPool) > limit {
		latestPool = latestPool[:limit]
	}
	res.Latest = make([]ItemSummary, len(latestPool))
	for i, c := range latestPool {
		it := c.shard.items[c.idx]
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
						if st, ok := u.getState(fbLatest[i].ID); ok {
							fbLatest[i].UserState = st
						}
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
// Uses the pre-sorted CQRS shard when loaded and non-degraded; seamlessly falls
// back to Repository.QueryLibraryFallback when the library is degraded or unloaded.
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
				if st, ok := u.getState(items[i].ID); ok {
					items[i].UserState = st
				}
			}
		}
		return items, total, nil
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, 0, err
	}

	var result []ItemSummary
	if limit > 0 {
		result = make([]ItemSummary, 0, min(limit, len(sh.items)))
	}
	total := 0

	visit := func(pos int32) {
		it := &sh.items[pos]
		if kind != "" && it.Kind != kind {
			return
		}
		if !access.AllowsItem(it) {
			return
		}
		if total >= offset && len(result) < limit {
			cp := *it
			cp.UserState = hydrateItemUserState(sh, it, u, access)
			result = append(result, cp)
		}
		total++
	}

	switch sortBy {
	case SortByAddedAt:
		if desc {
			for _, pos := range sh.byAddedDesc {
				visit(pos)
			}
		} else {
			for i := len(sh.byAddedDesc) - 1; i >= 0; i-- {
				visit(sh.byAddedDesc[i])
			}
		}
	case SortByPremiereDate:
		if desc {
			for _, pos := range sh.byPremiereDesc {
				visit(pos)
			}
		} else {
			// Ascending with NULLS LAST to match PostgreSQL index semantics.
			for i := sh.premiereNonEmpty - 1; i >= 0; i-- {
				visit(sh.byPremiereDesc[i])
			}
			for i := sh.premiereNonEmpty; i < len(sh.byPremiereDesc); i++ {
				visit(sh.byPremiereDesc[i])
			}
		}
	case SortByCommunityRating:
		if desc {
			for _, pos := range sh.byRatingDesc {
				visit(pos)
			}
		} else {
			// Ascending with NULLS LAST to match PostgreSQL index semantics.
			for i := sh.ratingNonZero - 1; i >= 0; i-- {
				visit(sh.byRatingDesc[i])
			}
			for i := sh.ratingNonZero; i < len(sh.byRatingDesc); i++ {
				visit(sh.byRatingDesc[i])
			}
		}
	default: // SortBySortTitle
		if !desc {
			for _, pos := range sh.bySortTitle {
				visit(pos)
			}
		} else {
			for i := len(sh.bySortTitle) - 1; i >= 0; i-- {
				visit(sh.bySortTitle[i])
			}
		}
	}

	return result, total, nil
}

// SeriesDrillDown returns the seasons of seriesID (when seasonID == 0) or the episodes
// of seasonID (when seasonID != 0), each hydrated with exact UserState and Euler-Tour
// UnplayedCount / PlayedPercent.
func (s *Service) SeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	sh, pos, ok := s.index.findItem(seriesID)
	if !ok {
		return nil, ErrNotFound
	}
	series := &sh.items[pos]
	if series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(series) {
		return nil, ErrForbidden
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	if seasonID == 0 {
		indices := sh.seasonsBySeries[seriesID]
		if len(indices) == 0 {
			indices = sh.episodesBySeries[seriesID]
		}
		out := make([]ItemSummary, 0, len(indices))
		for _, idxPos := range indices {
			it := sh.items[idxPos]
			if !access.AllowsItem(&it) {
				continue
			}
			it.UserState = hydrateItemUserState(sh, &it, u, access)
			out = append(out, it)
		}
		return out, nil
	}

	seaPos, ok := sh.byID[seasonID]
	if !ok {
		return nil, ErrNotFound
	}
	season := &sh.items[seaPos]
	if season.Kind != KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(season) {
		return nil, ErrForbidden
	}

	epIndices := sh.episodesByParent[seasonID]
	out := make([]ItemSummary, 0, len(epIndices))
	for _, epPos := range epIndices {
		ep := sh.items[epPos]
		if !access.AllowsItem(&ep) {
			continue
		}
		ep.UserState = hydrateItemUserState(sh, &ep, u, access)
		out = append(out, ep)
	}
	return out, nil
}

// GetItemSummary returns a single item's compact CQRS summary with live UserState
// (including Euler-Tour UnplayedCount and PlayedPercent for containers).
func (s *Service) GetItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	sh, pos, ok := s.index.findItem(itemID)
	if !ok {
		return ItemSummary{}, ErrNotFound
	}
	it := sh.items[pos]
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return ItemSummary{}, err
	}
	it.UserState = hydrateItemUserState(sh, &it, u, access)
	return it, nil
}

// Search executes EN + CJK bigram/trigram search across all authorized non-degraded shards.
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
	var candidates []searchCandidate
	for _, sh := range shards {
		if sh.degraded || !access.AllowsLibrary(sh.library.ID) {
			continue
		}
		hits := sh.search(qNorm, qTokens, qGrams, access, kindSet)
		candidates = append(candidates, hits...)
	}

	if len(candidates) == 0 {
		return nil, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		a := &candidates[i].shard.items[candidates[i].idx]
		b := &candidates[j].shard.items[candidates[j].idx]
		la, lb := strings.ToLower(a.SortTitle), strings.ToLower(b.SortTitle)
		if la != lb {
			return la < lb
		}
		return a.ID < b.ID
	})

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	u, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	out := make([]ItemSummary, len(candidates))
	for i, c := range candidates {
		it := c.shard.items[c.idx]
		it.UserState = hydrateItemUserState(c.shard, &it, u, access)
		out[i] = it
	}
	return out, nil
}

// GetDetail performs on-demand ItemDetail hydration backed by a bounded sharded
// LRU cache invalidated on catalog deltas, while always enforcing UserAccess
// policies and overlaying live UserState from the active-user LRU.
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
		loaded, err := s.repo.GetItemDetail(ctx, itemID)
		if err != nil {
			return nil, err
		}
		if loaded == nil {
			return nil, ErrNotFound
		}
		if len(loaded.Tags) == 0 && len(loaded.ItemSummary.Tags) > 0 {
			loaded.Tags = loaded.ItemSummary.Tags
		} else if len(loaded.ItemSummary.Tags) == 0 && len(loaded.Tags) > 0 {
			loaded.ItemSummary.Tags = loaded.Tags
		}
		if s.detailCache != nil {
			s.detailCache.Set(loaded)
		}
		cp := *loaded
		detail = &cp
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
			} else if st, ok := u.getState(items[i].ID); ok {
				items[i].UserState = st
			}
		}
	}
	return items, total, nil
}
