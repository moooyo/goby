package catalog

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

// Repository defines the persistence boundary for core/catalog.
// Production deployments backed by PostgreSQL 17 (*PGRepository) own
// transactional truth, Home shelves, ItemDetail, and drill-down queries while
// Tantivy (SearchEngine) owns all full-text search and catalog grids.
type Repository interface {
	ListLibraries(ctx context.Context) ([]LibraryView, error)
	GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error)
}

// GridFallbackRepository is an optional extension of Repository used by
// in-memory unit-test doubles to serve BrowseLibrary and QueryLongTail without
// spawning a goby-search Tantivy subprocess. Production *PGRepository does NOT
// implement this interface; all production catalog grids execute in Tantivy.
type GridFallbackRepository interface {
	QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error)
	QueryLibraryFallback(ctx context.Context, access UserAccess, libraryID int64, kind ItemKind, sortBy SortField, desc bool, offset, limit int) ([]ItemSummary, int, error)
}

// HomeFallbackRepository is an optional extension of Repository that serves Home
// sections (Resume, NextUp, Latest) directly from persistence.
type HomeFallbackRepository interface {
	QueryHomeFallback(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error)
}

// SearchFallbackRepository is an optional extension of Repository that executes
// search directly against persistence.
type SearchFallbackRepository interface {
	QuerySearchFallback(ctx context.Context, access UserAccess, libraryIDs []int64, query string, kinds []ItemKind, limit int) ([]ItemSummary, error)
}

// DrillDownFallbackRepository is an optional extension of Repository that serves
// SeriesDrillDown and GetItemSummary directly from persistence.
type DrillDownFallbackRepository interface {
	QuerySeriesDrillDownFallback(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error)
	QueryItemSummaryFallback(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error)
}

// AlbumDrillDownFallbackRepository is an optional extension of Repository that
// serves AlbumDrillDown directly from persistence.
type AlbumDrillDownFallbackRepository interface {
	QueryAlbumDrillDownFallback(ctx context.Context, access UserAccess, albumID int64) ([]ItemSummary, error)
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

// Service serves protocol-neutral catalog queries directly against the backing
// Repository (PostgreSQL 17 in production) while keeping DetailCache for hot
// ItemDetail reads, HomeCache for Home/Resume/NextUp shelves, and delegating
// Read-Your-Writes playstate overlays to the attached LivePlaystateOverlay.
type Service struct {
	index        *Index
	repo         Repository
	detailCache  *detailCache
	homeCache    *userHomeCache
	userSetCache *userStateSetCache
	notifier     CatalogNotifier
	searchEngine SearchEngine

	globalCatalogGen  atomic.Uint64
	allLibsCatalogGen atomic.Uint64
	libCatalogGen     [libraryGenBuckets]atomic.Uint64
	userPlaystateGen  [playstateGenBuckets]atomic.Uint64
	playstateAllGen   atomic.Uint64

	homeFlight    *singleflight.Group[homeFlightKey, HomeResult]
	sectionFlight *singleflight.Group[homeFlightKey, []ItemSummary]
	userSetFlight *singleflight.Group[userSetFlightKey, []int64]

	libsMu           sync.RWMutex
	cachedLibs       []LibraryView
	cachedLibsLoaded bool
	libsEpoch        uint64

	detailFlight      *singleflight.Group[int64, *ItemDetail]
	batchDetailFlight *singleflight.Group[string, map[int64]*ItemDetail]
}

// SetCatalogNotifier attaches a direct in-process CatalogNotifier invoked after
// identity-graph or edition mutations commit.
func (s *Service) SetCatalogNotifier(n CatalogNotifier) {
	if s != nil {
		s.notifier = n
	}
}

// SetPlaystateOverlay attaches the authoritative LivePlaystateOverlay (owned by
// playstate.Service in production) for zero-allocation Read-Your-Writes queries.
func (s *Service) SetPlaystateOverlay(overlay LivePlaystateOverlay) {
	if s != nil && s.index != nil {
		s.index.SetPlaystateOverlay(overlay)
	}
}

// BumpUserPlaystateGen advances userID's playstate cache-fencing generation so
// HomeCache and UserStateSetCache refresh on the next read without copying
// playstate records into catalog.
func (s *Service) BumpUserPlaystateGen(userID int64) {
	s.bumpUserPlaystateGen(userID)
}

func (s *Service) notifyCatalogChanged(ctx context.Context, delta CatalogDelta) {
	if s != nil && s.notifier != nil {
		s.notifier.NotifyCatalogChanged(ctx, delta)
	}
}

// NewService creates a catalog Service backed by idx and repo, sharing idx's
// detailCache.
func NewService(idx *Index, repo Repository) *Service {
	if idx == nil {
		idx = NewIndex(DefaultIndexConfig())
	}
	return &Service{
		index:         idx,
		repo:          repo,
		detailCache:       idx.detailCache,
		homeCache:         newUserHomeCache(defaultHomeCacheCap),
		userSetCache:      newUserStateSetCache(defaultUserSetCacheCap),
		homeFlight:        singleflight.New[homeFlightKey, HomeResult](singleflightLoadTimeout),
		sectionFlight:     singleflight.New[homeFlightKey, []ItemSummary](singleflightLoadTimeout),
		userSetFlight:     singleflight.New[userSetFlightKey, []int64](singleflightLoadTimeout),
		detailFlight:      singleflight.New[int64, *ItemDetail](singleflightLoadTimeout),
		batchDetailFlight: singleflight.New[string, map[int64]*ItemDetail](singleflightLoadTimeout),
	}
}

func (s *Service) bumpGlobalCatalogGen() {
	if s != nil {
		s.globalCatalogGen.Add(1)
	}
}

func (s *Service) bumpLibraryCatalogGen(libraryID int64) {
	if s == nil {
		return
	}
	if libraryID <= 0 {
		s.globalCatalogGen.Add(1)
		return
	}
	s.libCatalogGen[uint64(libraryID)&(libraryGenBuckets-1)].Add(1)
	s.allLibsCatalogGen.Add(1)
}

func (s *Service) effectiveCatalogGen(access UserAccess) uint64 {
	if s == nil {
		return 0
	}
	gen := s.globalCatalogGen.Load()
	if access.AllLibraries {
		return gen + s.allLibsCatalogGen.Load()
	}
	for libID := range access.AllowedLibraries {
		if libID > 0 {
			gen += s.libCatalogGen[uint64(libID)&(libraryGenBuckets-1)].Load()
		}
	}
	return gen
}

func (s *Service) effectiveCatalogGenForLibs(sortedLibs []int64) uint64 {
	if s == nil {
		return 0
	}
	gen := s.globalCatalogGen.Load()
	for _, libID := range sortedLibs {
		if libID > 0 {
			gen += s.libCatalogGen[uint64(libID)&(libraryGenBuckets-1)].Load()
		}
	}
	return gen
}

func (s *Service) bumpUserPlaystateGen(userID int64) {
	if s == nil {
		return
	}
	if userID == 0 {
		s.playstateAllGen.Add(1)
		return
	}
	s.userPlaystateGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
}

func (s *Service) bumpAllPlaystateGen() {
	if s != nil {
		s.playstateAllGen.Add(1)
	}
}

func (s *Service) currentPlaystateGen(userID int64) uint64 {
	if s == nil {
		return 0
	}
	slot := uint64(userID) & (playstateGenBuckets - 1)
	gen := s.userPlaystateGen[slot].Load() + s.playstateAllGen.Load()
	if s.index != nil {
		gen += s.index.userInvalidGen[slot].Load() + s.index.userInvalidAllGen.Load()
	}
	return gen
}

// InvalidateDetail evicts a single item's cached ItemDetail on catalog delta events.
func (s *Service) InvalidateDetail(itemID int64) {
	if s == nil {
		return
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateItem(itemID)
	}
	s.bumpGlobalCatalogGen()
}

// InvalidateLibraryDetails evicts all cached ItemDetails belonging to libraryID.
func (s *Service) InvalidateLibraryDetails(libraryID int64) {
	if s == nil {
		return
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpLibraryCatalogGen(libraryID)
}

// InvalidateUser evicts cached playstate, write-through deltas, and cached Home
// results for userID.
func (s *Service) InvalidateUser(userID int64) {
	if s == nil {
		return
	}
	if s.index != nil {
		s.index.InvalidateUser(userID)
	}
	s.bumpUserPlaystateGen(userID)
}

// InvalidateAllUsers evicts cached playstate and cached Home results for all users.
func (s *Service) InvalidateAllUsers() {
	if s == nil {
		return
	}
	if s.index != nil {
		s.index.InvalidateAllUsers()
	}
	s.bumpAllPlaystateGen()
}

// Index returns the underlying Index.
func (s *Service) Index() *Index {
	return s.index
}

// Stats returns live operational metrics from Index and DetailCache.
func (s *Service) Stats() IndexStats {
	if s == nil || s.index == nil {
		return IndexStats{}
	}
	return s.index.Stats()
}

func (s *Service) refreshCachedLibraries(ctx context.Context) ([]LibraryView, error) {
	if s.repo == nil {
		return nil, nil
	}
	s.libsMu.RLock()
	epoch := s.libsEpoch
	s.libsMu.RUnlock()
	libs, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	cp := slices.Clone(libs)
	s.libsMu.Lock()
	if epoch == s.libsEpoch {
		s.cachedLibs = cp
		s.cachedLibsLoaded = true
	}
	s.libsMu.Unlock()
	return slices.Clone(cp), nil
}

func (s *Service) getLibrariesPG(ctx context.Context) ([]LibraryView, error) {
	s.libsMu.RLock()
	if s.cachedLibsLoaded {
		cp := slices.Clone(s.cachedLibs)
		s.libsMu.RUnlock()
		return cp, nil
	}
	s.libsMu.RUnlock()
	return s.refreshCachedLibraries(ctx)
}

func (s *Service) collectAllowedLibIDsPG(ctx context.Context, access UserAccess, dst []int64) ([]int64, error) {
	s.libsMu.RLock()
	if s.cachedLibsLoaded {
		for _, lib := range s.cachedLibs {
			if access.AllowsLibrary(lib.ID) {
				dst = append(dst, lib.ID)
			}
		}
		s.libsMu.RUnlock()
		return dst, nil
	}
	s.libsMu.RUnlock()

	libs, err := s.refreshCachedLibraries(ctx)
	if err != nil {
		return nil, err
	}
	for _, lib := range libs {
		if access.AllowsLibrary(lib.ID) {
			dst = append(dst, lib.ID)
		}
	}
	return dst, nil
}

// Invalidate before I/O: a failed refresh or a late read from before a
// restore must not keep serving the old dataset from local caches.
func (s *Service) invalidateNavigation() {
	s.libsMu.Lock()
	s.libsEpoch++
	s.cachedLibs = nil
	s.cachedLibsLoaded = false
	s.libsMu.Unlock()
}

func (s *Service) RefreshAll(ctx context.Context) error {
	if repo, ok := s.repo.(interface{ resetHomeLatest() }); ok {
		repo.resetHomeLatest()
	}
	s.invalidateNavigation()
	if s.detailCache != nil {
		s.detailCache.InvalidateAll()
	}
	s.bumpGlobalCatalogGen()
	_, err := s.refreshCachedLibraries(ctx)
	return err
}

func (s *Service) RefreshLibrary(ctx context.Context, libraryID int64) error {
	if repo, ok := s.repo.(interface{ InvalidateHomeLatest(int64) }); ok {
		repo.InvalidateHomeLatest(libraryID)
	}
	s.invalidateNavigation()
	s.InvalidateLibraryDetails(libraryID)
	if s.repo == nil {
		return ErrNotFound
	}
	_, err := s.refreshCachedLibraries(ctx)
	return err
}

// RemoveLibrary removes a deleted library from cached navigation views and
// evicts any cached item details belonging to that library.
func (s *Service) RemoveLibrary(libraryID int64) {
	if s == nil {
		return
	}
	if repo, ok := s.repo.(interface{ InvalidateHomeLatest(int64) }); ok {
		repo.InvalidateHomeLatest(libraryID)
	}
	s.libsMu.Lock()
	s.libsEpoch++
	if len(s.cachedLibs) > 0 {
		filtered := s.cachedLibs[:0]
		for _, lib := range s.cachedLibs {
			if lib.ID != libraryID {
				filtered = append(filtered, lib)
			}
		}
		s.cachedLibs = filtered
	}
	s.libsMu.Unlock()
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpGlobalCatalogGen()
}

// RefreshItems invalidates cached ItemDetails for itemIDs and advances the
// library catalog generation so cached Home views refresh on the next read.
func (s *Service) RefreshItems(_ context.Context, libraryID int64, groups ...[]int64) error {
	if repo, ok := s.repo.(interface{ InvalidateHomeLatest(int64) }); ok {
		repo.InvalidateHomeLatest(libraryID)
	}
	if s.detailCache != nil {
		for _, ids := range groups {
			s.detailCache.invalidateItems(ids)
		}
	}
	s.bumpLibraryCatalogGen(libraryID)
	return nil
}

// ApplyPlaystate synchronously writes a playstate transition into the write-through
// overlay for instant Read-Your-Writes across all catalog reads.
func (s *Service) ApplyPlaystate(userID, itemID int64, state UserItemSummary) {
	s.index.ApplyUserStateDelta(userID, itemID, state)
	s.bumpUserPlaystateGen(userID)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// into the write-through overlay without overwriting Watched, Favorite, or PlayCount.
func (s *Service) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	s.index.ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix)
	s.bumpUserPlaystateGen(userID)
}

func (s *Service) overlayWriteThroughList(userID int64, items []ItemSummary) {
	if userID == 0 || len(items) == 0 || s == nil || s.index == nil {
		return
	}
	if ov := s.index.playstateOverlay(); ov != nil {
		ov.OverlayItems(userID, items)
	}
}

func (s *Service) overlayWriteThroughItem(userID int64, it *ItemSummary) {
	if it == nil || userID == 0 || s == nil || s.index == nil {
		return
	}
	ov := s.index.playstateOverlay()
	if ov == nil {
		return
	}
	if it.Kind.IsContainer() {
		prevUnplayed := it.UserState.UnplayedCount
		prevPct := it.UserState.PlayedPercent
		prevWatched := it.UserState.Watched
		if ov.OverlayItem(userID, it.ID, &it.UserState) {
			it.UserState.UnplayedCount = prevUnplayed
			it.UserState.PlayedPercent = prevPct
			if prevWatched {
				it.UserState.Watched = true
			}
		}
		return
	}
	ov.OverlayItem(userID, it.ID, &it.UserState)
}

// UserItemStatePointLoader is an optional Repository capability that loads
// live UserItemSummary records strictly for the requested itemIDs instead of
// scanning a user's entire watch history.
type UserItemStatePointLoader interface {
	LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]UserItemSummary, error)
}

// ListLibraries returns the libraries visible to access from the in-memory
// library cache (zero PostgreSQL round trips on warm reads).
func (s *Service) ListLibraries(ctx context.Context, access UserAccess) ([]LibraryView, error) {
	libs, err := s.getLibrariesPG(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LibraryView, 0, len(libs))
	for _, lib := range libs {
		if access.AllowsLibrary(lib.ID) {
			out = append(out, lib)
		}
	}
	return out, nil
}
