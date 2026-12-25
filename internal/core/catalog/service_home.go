package catalog

import (
	"context"
	"slices"
	"sort"

	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
)

// HomeResume returns only the user's in-progress Resume shelf.
func (s *Service) HomeResume(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error) {
	return s.homeSection(ctx, access, limit, homeKindResume)
}

// HomeNextUp returns only the user's NextUp episodes shelf.
func (s *Service) HomeNextUp(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error) {
	return s.homeSection(ctx, access, limit, homeKindNextUp)
}

// HomeLatest returns only the Latest added items shelf.
func (s *Service) HomeLatest(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error) {
	return s.homeSection(ctx, access, limit, homeKindLatest)
}

// Latest also carries user state. Give all three sections the same per-user
// invalidation and permission checks without running the other shelf queries.
func (s *Service) homeSection(ctx context.Context, access UserAccess, limit int, kind homeCacheKind) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	if s.repo == nil {
		return nil, nil
	}
	cacheable := s.homeCache != nil && limit <= 100
	var catGen, psGen uint64
	if cacheable {
		catGen = s.effectiveCatalogGen(access)
		psGen = s.currentPlaystateGen(access.UserID)
	}
	var buf [16]int64
	ids, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	if !slices.IsSorted(ids) {
		slices.Sort(ids)
	}
	if !cacheable {
		return s.loadHomeSection(ctx, kind, access, ids, limit, catGen)
	}
	policy, policyHash := normalizeAccessPolicy(access)
	key := homeCacheKey{userID: access.UserID, kind: kind, allLibs: access.AllLibraries, limit: limit, libsHash: hashLibraryIDs(ids), policyHash: policyHash}
	if cached, hit := s.homeCache.GetSection(key, ids, policy, catGen, psGen); hit {
		return s.applySectionOverlay(ctx, kind, access, cached, limit), nil
	}
	flightKey := homeFlightKey{cacheKey: key, catGen: catGen, psGen: psGen}
	items, err, shared := s.sectionFlight.DoShared(ctx, flightKey, func(work context.Context) ([]ItemSummary, error) {
		if cached, hit := s.homeCache.GetSection(key, ids, policy, catGen, psGen); hit {
			return s.applySectionOverlay(work, kind, access, cached, limit), nil
		}
		loaded, err := s.loadHomeSection(work, kind, access, ids, limit, catGen)
		if err != nil {
			return nil, err
		}
		if s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
			s.homeCache.SetSection(key, ids, policy, catGen, psGen, loaded)
		}
		return loaded, nil
	})
	if shared {
		items = cloneItemSummaries(items)
	}
	return items, err
}

func (s *Service) applySectionOverlay(ctx context.Context, kind homeCacheKind, access UserAccess, items []ItemSummary, limit int) []ItemSummary {
	if access.UserID == 0 {
		return items
	}
	ov := s.playstateOverlay()
	if ov == nil || !ov.HasUserOverlay(access.UserID) {
		return items
	}
	switch kind {
	case homeKindResume:
		return s.overlayWriteThroughResume(ctx, access, items, ov.RecentUserDeltas(access.UserID), limit)
	case homeKindNextUp:
		return filterWriteThroughNextUp(items, ov.RecentUserDeltas(access.UserID))
	default:
		s.overlayWriteThroughList(access.UserID, items)
		return items
	}
}

func (s *Service) applyHomeOverlay(ctx context.Context, access UserAccess, res *HomeResult, limit int) {
	if res == nil || access.UserID == 0 {
		return
	}
	ov := s.playstateOverlay()
	if ov == nil || !ov.HasUserOverlay(access.UserID) {
		return
	}
	deltas := ov.RecentUserDeltas(access.UserID)
	if len(deltas) == 0 {
		return
	}
	res.Resume = s.overlayWriteThroughResume(ctx, access, res.Resume, deltas, limit)
	res.NextUp = filterWriteThroughNextUp(res.NextUp, deltas)
	for i := range res.Latest {
		if d, ok := deltas[res.Latest[i].ID]; ok {
			ApplyOverlayEntry(&res.Latest[i], d)
		}
	}
}

type userStateSummaryLoader interface {
	LoadUserStatesForSummaries(ctx context.Context, userID int64, items []ItemSummary) error
}

type homeUserBatchLoader interface {
	QueryHomeUserBatch(ctx context.Context, access UserAccess, libraryIDs []int64, limit int, latest []ItemSummary) (resume []ItemSummary, nextUp []ItemSummary, err error)
}

func (s *Service) loadHomeLatestBase(ctx context.Context, access UserAccess, ids []int64, limit int, catGen uint64) ([]ItemSummary, error) {
	policy, policyHash := normalizeAccessPolicy(access)
	sKey := sharedLatestKey{allLibs: access.AllLibraries, limit: limit, libsHash: hashLibraryIDs(ids), policyHash: policyHash}
	base, hit := s.homeCache.GetSharedLatest(sKey, ids, policy, catGen)
	if hit {
		return base, nil
	}
	anonAccess := UserAccess{
		AllLibraries:      access.AllLibraries,
		AllowedLibraries:  access.AllowedLibraries,
		MaxParentalRating: access.MaxParentalRating,
		BlockedTags:       access.BlockedTags,
	}
	var err error
	if s.sharedLatestFlight != nil {
		fKey := sharedLatestFlightKey{key: sKey, catGen: catGen}
		var shared bool
		base, err, shared = s.sharedLatestFlight.DoShared(ctx, fKey, func(work context.Context) ([]ItemSummary, error) {
			if cached, ok := s.homeCache.GetSharedLatest(sKey, ids, policy, catGen); ok {
				return cached, nil
			}
			loaded, qErr := s.repo.QueryHomeLatest(work, anonAccess, ids, limit)
			if qErr != nil {
				return nil, qErr
			}
			if s.effectiveCatalogGen(access) == catGen {
				s.homeCache.SetSharedLatest(sKey, ids, policy, catGen, loaded)
			}
			return loaded, nil
		})
		if err != nil {
			return nil, err
		}
		if shared {
			base = cloneStaticItemSummaries(base)
		}
		return base, nil
	}
	base, err = s.repo.QueryHomeLatest(ctx, anonAccess, ids, limit)
	if err != nil {
		return nil, err
	}
	if s.effectiveCatalogGen(access) == catGen {
		s.homeCache.SetSharedLatest(sKey, ids, policy, catGen, base)
	}
	return base, nil
}

func (s *Service) loadHomeLatestShared(ctx context.Context, access UserAccess, ids []int64, limit int, catGen uint64) ([]ItemSummary, error) {
	loader, canOverlay := s.repo.(userStateSummaryLoader)
	if !canOverlay || s.homeCache == nil || limit > 100 {
		items, err := s.repo.QueryHomeLatest(ctx, access, ids, limit)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}
	base, err := s.loadHomeLatestBase(ctx, access, ids, limit, catGen)
	if err != nil {
		return nil, err
	}
	if access.UserID > 0 && len(base) > 0 {
		if err := loader.LoadUserStatesForSummaries(ctx, access.UserID, base); err != nil {
			return nil, err
		}
	}
	s.overlayWriteThroughList(access.UserID, base)
	return base, nil
}

func (s *Service) loadHomeSection(ctx context.Context, kind homeCacheKind, access UserAccess, ids []int64, limit int, catGen uint64) ([]ItemSummary, error) {
	switch kind {
	case homeKindResume:
		items, err := s.repo.QueryHomeResume(ctx, access, ids, limit)
		if err != nil {
			return nil, err
		}
		return s.overlayWriteThroughResume(ctx, access, items, s.getWriteThroughDeltas(access.UserID), limit), nil
	case homeKindNextUp:
		items, err := s.repo.QueryHomeNextUp(ctx, access, ids, limit)
		if err != nil {
			return nil, err
		}
		return filterWriteThroughNextUp(items, s.getWriteThroughDeltas(access.UserID)), nil
	default:
		return s.loadHomeLatestShared(ctx, access, ids, limit, catGen)
	}
}

// Home aggregates Views, Resume, NextUp, and Latest for the authenticated user.
func (s *Service) Home(ctx context.Context, access UserAccess, limit int) (HomeResult, error) {
	if limit <= 0 {
		limit = 20
	}
	canCache := s.homeCache != nil
	var (
		catGen uint64
		psGen  uint64
	)
	if canCache {
		catGen = s.effectiveCatalogGen(access)
		psGen = s.currentPlaystateGen(access.UserID)
	}

	var libBuf [16]int64
	sortedLibIDs, err := s.collectAllowedLibIDsPG(ctx, access, libBuf[:0])
	if err != nil {
		return HomeResult{}, err
	}
	if len(sortedLibIDs) == 0 {
		return HomeResult{}, nil
	}
	if !slices.IsSorted(sortedLibIDs) {
		slices.Sort(sortedLibIDs)
	}

	var (
		cacheKey homeCacheKey
		policy   accessPolicyKey
	)
	if canCache {
		var policyHash uint64
		policy, policyHash = normalizeAccessPolicy(access)
		cacheKey = homeCacheKey{
			userID:     access.UserID,
			kind:       homeKindFull,
			allLibs:    access.AllLibraries,
			limit:      limit,
			libsHash:   hashLibraryIDs(sortedLibIDs),
			policyHash: policyHash,
		}
		if cached, ok := s.homeCache.GetFull(cacheKey, sortedLibIDs, policy, catGen, psGen); ok {
			s.applyHomeOverlay(ctx, access, &cached, limit)
			return cached, nil
		}
		if s.homeFlight != nil {
			queryLibIDs := slices.Clone(sortedLibIDs)
			flightKey := homeFlightKey{
				cacheKey: cacheKey,
				catGen:   catGen,
				psGen:    psGen,
			}
			res, err, shared := s.homeFlight.DoShared(ctx, flightKey, func(flightCtx context.Context) (HomeResult, error) {
				if cached, ok := s.homeCache.GetFull(cacheKey, queryLibIDs, policy, catGen, psGen); ok {
					s.applyHomeOverlay(flightCtx, access, &cached, limit)
					return cached, nil
				}
				loaded, err := s.loadHomePG(flightCtx, access, limit, catGen)
				if err != nil {
					return HomeResult{}, err
				}
				if s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
					s.homeCache.SetFull(cacheKey, queryLibIDs, policy, catGen, psGen, loaded)
				}
				return loaded, nil
			})
			if err != nil {
				return HomeResult{}, err
			}
			if shared {
				return cloneHomeResult(res), nil
			}
			return res, nil
		}
	}

	res, err := s.loadHomePG(ctx, access, limit, catGen)
	if err != nil {
		return HomeResult{}, err
	}
	if canCache && s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
		s.homeCache.SetFull(cacheKey, sortedLibIDs, policy, catGen, psGen, res)
	}
	return res, nil
}

func (s *Service) loadHomePG(ctx context.Context, access UserAccess, limit int, catGen uint64) (HomeResult, error) {
	libs, err := s.getLibrariesPG(ctx)
	if err != nil {
		return HomeResult{}, err
	}
	var res HomeResult
	var libIDs []int64
	for _, lib := range libs {
		if access.AllowsLibrary(lib.ID) {
			res.Views = append(res.Views, lib)
			libIDs = append(libIDs, lib.ID)
		}
	}
	if len(libIDs) == 0 {
		return res, nil
	}
	if !slices.IsSorted(libIDs) {
		slices.Sort(libIDs)
	}
	if s.repo != nil {
		loader, canOverlay := s.repo.(userStateSummaryLoader)
		if canOverlay && s.homeCache != nil && limit <= 100 {
			latest, err := s.loadHomeLatestBase(ctx, access, libIDs, limit, catGen)
			if err != nil {
				return HomeResult{}, err
			}
			if access.UserID != 0 {
				if batchLoader, ok := s.repo.(homeUserBatchLoader); ok {
					resume, nextUp, err := batchLoader.QueryHomeUserBatch(ctx, access, libIDs, limit, latest)
					if err != nil {
						return HomeResult{}, err
					}
					res.Resume = resume
					res.NextUp = nextUp
				} else {
					if len(latest) > 0 {
						if err := loader.LoadUserStatesForSummaries(ctx, access.UserID, latest); err != nil {
							return HomeResult{}, err
						}
					}
					resume, err := s.repo.QueryHomeResume(ctx, access, libIDs, limit)
					if err != nil {
						return HomeResult{}, err
					}
					nextUp, err := s.repo.QueryHomeNextUp(ctx, access, libIDs, limit)
					if err != nil {
						return HomeResult{}, err
					}
					res.Resume = resume
					res.NextUp = nextUp
				}
			}
			res.Latest = latest
		} else {
			resume, nextUp, latest, err := s.repo.QueryHome(ctx, access, libIDs, limit)
			if err != nil {
				return HomeResult{}, err
			}
			res.Resume = resume
			res.NextUp = nextUp
			res.Latest = latest
		}
	}

	deltas := s.getWriteThroughDeltas(access.UserID)
	if len(deltas) > 0 {
		res.Resume = s.overlayWriteThroughResume(ctx, access, res.Resume, deltas, limit)
		res.NextUp = filterWriteThroughNextUp(res.NextUp, deltas)
		for i := range res.Latest {
			if d, ok := deltas[res.Latest[i].ID]; ok {
				ApplyOverlayEntry(&res.Latest[i], d)
			}
		}
	}
	return res, nil
}

func (s *Service) overlayWriteThroughResume(
	ctx context.Context,
	access UserAccess,
	items []ItemSummary,
	deltas map[int64]playstateoverlay.Entry,
	limit int,
) []ItemSummary {
	if len(deltas) == 0 {
		return items
	}
	seen := make(map[int64]struct{}, len(items))
	filtered := items[:0]
	for _, it := range items {
		if d, ok := deltas[it.ID]; ok {
			ApplyOverlayEntry(&it, d)
			if it.UserState.Watched || it.UserState.PositionMS == 0 {
				continue
			}
		}
		seen[it.ID] = struct{}{}
		filtered = append(filtered, it)
	}
	items = filtered

	// Promote in-flight write-through in-progress items not yet flushed to PG:
	// serve warm items directly from detailCache (0 DB RTTs, 0 deep clones) and
	// batch any cold misses via Repository.GetItemDetails in a single PG round-trip.
	// For progress-only deltas not returned by PG's Resume query, point-load their
	// persisted UserState in one batch so already-watched items are not re-promoted
	// into Resume and Favorite/PlayCount stay intact.
	var progressOnlyIDs []int64
	for itemID, d := range deltas {
		if _, already := seen[itemID]; already {
			continue
		}
		if d.State.PositionMS <= 0 || (!d.ProgressOnly && d.State.Watched) {
			continue
		}
		if d.ProgressOnly {
			progressOnlyIDs = append(progressOnlyIDs, itemID)
		}
	}
	var baseStates map[int64]UserItemSummary
	if len(progressOnlyIDs) > 0 && access.UserID != 0 && s.repo != nil {
		if loaded, err := s.repo.LoadUserItemStates(ctx, access.UserID, progressOnlyIDs); err == nil {
			baseStates = loaded
		}
	}

	var coldIDs []int64
	for itemID, d := range deltas {
		if _, already := seen[itemID]; already {
			continue
		}
		if d.State.PositionMS <= 0 || (!d.ProgressOnly && d.State.Watched) {
			continue
		}
		if d.ProgressOnly && baseStates[itemID].Watched {
			continue
		}
		if s.detailCache != nil {
			if cached, ok := s.detailCache.GetSummary(itemID); ok {
				if access.AllowsItem(&cached) && access.AllowsTags(cached.Tags) && cached.Kind.IsPlayable() {
					if st, ok := baseStates[itemID]; ok {
						cached.UserState = st
					}
					ApplyOverlayEntry(&cached, d)
					if cached.UserState.PositionMS > 0 && !cached.UserState.Watched {
						items = append(items, cached)
					}
				}
				continue
			}
		}
		coldIDs = append(coldIDs, itemID)
	}
	if len(coldIDs) > 0 && s.repo != nil {
		if fetched, err := s.fetchBatchDetailsToCache(ctx, coldIDs); err == nil {
			for _, itemID := range coldIDs {
				det := fetched[itemID]
				if det == nil || !access.AllowsItem(&det.ItemSummary) || !access.AllowsTags(det.Tags) || !det.Kind.IsPlayable() {
					continue
				}
				it := det.ItemSummary
				if st, ok := baseStates[itemID]; ok {
					it.UserState = st
				}
				ApplyOverlayEntry(&it, deltas[itemID])
				if it.UserState.PositionMS > 0 && !it.UserState.Watched {
					items = append(items, it)
				}
			}
		}
	}
	sortResume(items)
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

func filterWriteThroughNextUp(items []ItemSummary, deltas map[int64]playstateoverlay.Entry) []ItemSummary {
	if len(deltas) == 0 || len(items) == 0 {
		return items
	}
	filtered := items[:0]
	for _, it := range items {
		if d, ok := deltas[it.ID]; ok {
			ApplyOverlayEntry(&it, d)
			if it.UserState.Watched || it.UserState.PositionMS > 0 {
				continue
			}
		}
		filtered = append(filtered, it)
	}
	return filtered
}

func sortResume(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserState.LastPlayedUnix != items[j].UserState.LastPlayedUnix {
			return items[i].UserState.LastPlayedUnix > items[j].UserState.LastPlayedUnix
		}
		return items[i].ID > items[j].ID
	})
}
