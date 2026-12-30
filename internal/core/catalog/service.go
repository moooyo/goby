package catalog

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/kernel/playstateoverlay"
	"github.com/moooyo/goby/internal/kernel/singleflight"
)

// Repository defines the persistence boundary for core/catalog.
// Production deployments backed by PostgreSQL 17 (*PGRepository) own
// transactional truth, deterministic catalog grids, multi-facet filtering,
// Home shelves, ItemDetail, and drill-down queries, while the in-process Go
// SearchEngine serves pure full-text / CJK / prefix search ranking.
type Repository interface {
	ListLibraries(ctx context.Context) ([]LibraryView, error)
	GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error)
	GetItemDetails(ctx context.Context, itemIDs []int64) (map[int64]ItemDetail, error)
	LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]UserItemSummary, error)
	CountItemsByKind(ctx context.Context, access UserAccess, libraryIDs []int64) (map[ItemKind]int, error)
	QueryGenreCards(ctx context.Context, access UserAccess, libraryIDs []int64) ([]GenreCardSummary, error)
	SupportsLongTail() bool
	QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error)
	QueryLibrary(ctx context.Context, access UserAccess, libraryID int64, kind ItemKind, sortBy SortField, desc bool, offset, limit int) ([]ItemSummary, int, error)
	QueryHome(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error)
	QueryHomeResume(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error)
	QueryHomeNextUp(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error)
	QueryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error)
	QuerySeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error)
	QueryAlbumDrillDown(ctx context.Context, access UserAccess, albumID int64) ([]ItemSummary, error)
	QueryItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error)
}

// SearchFallbackRepository is a test-only optional capability for in-memory
// unit-test repositories executing search without attaching SearchEngine. Production
// *PGRepository deliberately does not implement this interface.
type SearchFallbackRepository interface {
	QuerySearchFallback(ctx context.Context, access UserAccess, libraryIDs []int64, query string, kinds []ItemKind, limit int) ([]ItemSummary, error)
}

// UnimplementedRepository provides default no-op implementations of Repository
// methods for minimal test doubles.
type UnimplementedRepository struct{}

var _ Repository = UnimplementedRepository{}

func (UnimplementedRepository) ListLibraries(context.Context) ([]LibraryView, error) {
	return nil, nil
}

func (UnimplementedRepository) GetItemDetail(context.Context, int64) (*ItemDetail, error) {
	return nil, ErrNotFound
}

func (UnimplementedRepository) GetItemDetails(context.Context, []int64) (map[int64]ItemDetail, error) {
	return nil, nil
}

func (UnimplementedRepository) LoadUserItemStates(context.Context, int64, []int64) (map[int64]UserItemSummary, error) {
	return nil, nil
}

func (UnimplementedRepository) CountItemsByKind(context.Context, UserAccess, []int64) (map[ItemKind]int, error) {
	return nil, nil
}

func (UnimplementedRepository) QueryGenreCards(context.Context, UserAccess, []int64) ([]GenreCardSummary, error) {
	return nil, nil
}

func (UnimplementedRepository) SupportsLongTail() bool {
	return false
}

func (UnimplementedRepository) QueryLongTail(context.Context, UserAccess, LongTailFilter) ([]ItemSummary, int, error) {
	return nil, 0, ErrNotFound
}

func (UnimplementedRepository) QueryLibrary(context.Context, UserAccess, int64, ItemKind, SortField, bool, int, int) ([]ItemSummary, int, error) {
	return nil, 0, ErrNotFound
}

func (UnimplementedRepository) QueryHome(context.Context, UserAccess, []int64, int) ([]ItemSummary, []ItemSummary, []ItemSummary, error) {
	return nil, nil, nil, nil
}

func (UnimplementedRepository) QueryHomeResume(context.Context, UserAccess, []int64, int) ([]ItemSummary, error) {
	return nil, nil
}

func (UnimplementedRepository) QueryHomeNextUp(context.Context, UserAccess, []int64, int) ([]ItemSummary, error) {
	return nil, nil
}

func (UnimplementedRepository) QueryHomeLatest(context.Context, UserAccess, []int64, int) ([]ItemSummary, error) {
	return nil, nil
}

func (UnimplementedRepository) QuerySeriesDrillDown(context.Context, UserAccess, int64, int64) ([]ItemSummary, error) {
	return nil, ErrNotFound
}

func (UnimplementedRepository) QueryAlbumDrillDown(context.Context, UserAccess, int64) ([]ItemSummary, error) {
	return nil, ErrNotFound
}

func (UnimplementedRepository) QueryItemSummary(context.Context, UserAccess, int64) (ItemSummary, error) {
	return ItemSummary{}, ErrNotFound
}

type detailFlightKey struct {
	itemID int64
	epoch  uint64
}

type genresFlightKey struct {
	libraryID int64
	epoch     uint64
}

// Service serves protocol-neutral catalog queries directly against the backing
// Repository (PostgreSQL 17 in production) while owning DetailCache for hot
// ItemDetail reads, HomeCache as the single generation-fenced Home shelf cache,
// and delegating Read-Your-Writes playstate overlays to playstateoverlay.Reader.
type Service struct {
	repo         Repository
	detailCache  *detailCache
	homeCache    *userHomeCache
	queryCache   *catalogQueryCache
	notifier     CatalogNotifier
	searchEngine SearchEngine

	overlay    atomic.Pointer[overlayHolder]
	fallbackMu sync.Mutex

	globalCatalogGen  atomic.Uint64
	allLibsCatalogGen atomic.Uint64
	libCatalogGen     [libraryGenBuckets]atomic.Uint64
	userPlaystateGen  [playstateGenBuckets]atomic.Uint64
	playstateAllGen   atomic.Uint64

	homeFlight         *singleflight.Group[homeFlightKey, HomeResult]
	sectionFlight      *singleflight.Group[homeFlightKey, []ItemSummary]
	sharedLatestFlight *singleflight.Group[sharedLatestFlightKey, []ItemSummary]
	genreCardsFlight   *singleflight.Group[genreCardsFlightKey, []GenreCardSummary]
	facetsFlight       *singleflight.Group[facetsFlightKey, CatalogFacets]
	recsStaticFlight   *singleflight.Group[recsStaticFlightKey, []ItemSummary]
	recsUserFlight     *singleflight.Group[recsUserFlightKey, []ItemSummary]

	libsMu           sync.RWMutex
	cachedLibs       []LibraryView
	cachedLibsLoaded bool
	libsEpoch        uint64

	genresMu       sync.RWMutex
	libGenres      map[int64][]string
	libGenresEpoch map[int64]uint64
	allGenresEpoch uint64
	genresFlights  singleflight.Group[genresFlightKey, []string]

	detailFlight      *singleflight.Group[detailFlightKey, *ItemDetail]
	batchDetailFlight *singleflight.Group[string, map[int64]*ItemDetail]
	entityCache       *cache.ShardedSIEVE[entityListCacheKey, cachedEntityPage]
	entityFlight      *singleflight.Group[entityListCacheKey, cachedEntityPage]
}

// NewService creates a catalog Service backed by repo.
func NewService(repo Repository) *Service {
	return &Service{
		repo:               repo,
		detailCache:        newDetailCache(defaultDetailCacheCap),
		homeCache:          newUserHomeCache(defaultHomeCacheCap),
		queryCache:         newCatalogQueryCache(defaultQueryCacheTTL, nil),
		homeFlight:         singleflight.New[homeFlightKey, HomeResult](singleflightLoadTimeout),
		sectionFlight:      singleflight.New[homeFlightKey, []ItemSummary](singleflightLoadTimeout),
		sharedLatestFlight: singleflight.New[sharedLatestFlightKey, []ItemSummary](singleflightLoadTimeout),
		genreCardsFlight:   singleflight.New[genreCardsFlightKey, []GenreCardSummary](singleflightLoadTimeout),
		facetsFlight:       singleflight.New[facetsFlightKey, CatalogFacets](singleflightLoadTimeout),
		recsStaticFlight:   singleflight.New[recsStaticFlightKey, []ItemSummary](singleflightLoadTimeout),
		recsUserFlight:     singleflight.New[recsUserFlightKey, []ItemSummary](singleflightLoadTimeout),
		genresFlights:      singleflight.Group[genresFlightKey, []string]{Timeout: singleflightLoadTimeout},
		detailFlight:       singleflight.New[detailFlightKey, *ItemDetail](singleflightLoadTimeout),
		batchDetailFlight:  singleflight.New[string, map[int64]*ItemDetail](singleflightLoadTimeout),
		entityCache:        cache.NewShardedSIEVE[entityListCacheKey, cachedEntityPage](4, defaultEntityCacheEntries, nil),
		entityFlight:       singleflight.New[entityListCacheKey, cachedEntityPage](singleflightLoadTimeout),
	}
}

// SetCatalogNotifier attaches a direct in-process CatalogNotifier invoked after
// identity-graph or edition mutations commit.
func (s *Service) SetCatalogNotifier(n CatalogNotifier) {
	if s != nil {
		s.notifier = n
	}
}

// SetPlaystateOverlay attaches the authoritative playstateoverlay.Reader (owned
// by playstate.Service in production) for zero-allocation Read-Your-Writes queries.
func (s *Service) SetPlaystateOverlay(overlay playstateoverlay.Reader) {
	if s == nil {
		return
	}
	if overlay == nil {
		s.overlay.Store(nil)
		return
	}
	s.overlay.Store(&overlayHolder{ov: overlay})
}

func (s *Service) playstateOverlay() playstateoverlay.Reader {
	if s == nil {
		return nil
	}
	if h := s.overlay.Load(); h != nil {
		return h.ov
	}
	return nil
}

func (s *Service) ensureStandaloneOverlay() *standaloneOverlay {
	if h := s.overlay.Load(); h != nil {
		if so, ok := h.ov.(*standaloneOverlay); ok {
			return so
		}
		return nil
	}
	s.fallbackMu.Lock()
	defer s.fallbackMu.Unlock()
	if h := s.overlay.Load(); h != nil {
		if so, ok := h.ov.(*standaloneOverlay); ok {
			return so
		}
		return nil
	}
	so := &standaloneOverlay{
		users: make(map[int64]map[int64]playstateoverlay.Entry),
	}
	s.overlay.Store(&overlayHolder{ov: so})
	return so
}

// BumpUserPlaystateGen advances userID's playstate cache-fencing generation so
// HomeCache refreshes on the next read without copying playstate records into
// catalog.
func (s *Service) BumpUserPlaystateGen(userID int64) {
	s.bumpUserPlaystateGen(userID)
}

func (s *Service) notifyCatalogChanged(ctx context.Context, delta CatalogDelta) {
	if s != nil && s.notifier != nil {
		s.notifier.NotifyCatalogChanged(ctx, delta)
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

func (s *Service) catalogGenForLibraries(access UserAccess, sortedLibIDs []int64) uint64 {
	if s == nil {
		return 0
	}
	if len(sortedLibIDs) == 0 {
		return s.effectiveCatalogGen(access)
	}
	gen := s.globalCatalogGen.Load()
	for _, libID := range sortedLibIDs {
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
	return s.userPlaystateGen[slot].Load() + s.playstateAllGen.Load()
}

// InvalidateDetail evicts a single item's cached ItemDetail on catalog delta
// events and advances only that item's library catalog generation when known.
func (s *Service) InvalidateDetail(itemID int64) {
	s.InvalidateItemInLibrary(0, itemID)
}

// InvalidateItemInLibrary evicts itemID from DetailCache and advances only
// libraryID's genre cache and catalog generation when libraryID > 0 (or when
// itemID's library was known from DetailCache), avoiding global cache wipes
// when a cold item is not yet in DetailCache.
func (s *Service) InvalidateItemInLibrary(libraryID, itemID int64) {
	if s == nil {
		return
	}
	var cachedLibID int64
	if s.detailCache != nil && itemID > 0 {
		cachedLibID, _ = s.detailCache.InvalidateItem(itemID)
	}
	if libraryID <= 0 {
		libraryID = cachedLibID
	}
	if libraryID > 0 {
		s.invalidateLibraryGenres(libraryID)
		s.bumpLibraryCatalogGen(libraryID)
		return
	}
	s.invalidateAllGenres()
	s.bumpGlobalCatalogGen()
}

// RefreshAssetItems evicts itemIDs from DetailCache for asset-only updates
// (probing, analysis, markers, external subtitles) without invalidating library
// genres or bumping catalog/Home cache generations.
func (s *Service) RefreshAssetItems(libraryID int64, itemIDs []int64) {
	_ = libraryID
	if s == nil || s.detailCache == nil || len(itemIDs) == 0 {
		return
	}
	s.detailCache.invalidateItems(itemIDs)
}

// InvalidateLibraryDetails evicts all cached ItemDetails belonging to libraryID.
func (s *Service) InvalidateLibraryDetails(libraryID int64) {
	if s == nil {
		return
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.invalidateLibraryGenres(libraryID)
	s.bumpLibraryCatalogGen(libraryID)
}

// InvalidateUser evicts cached playstate, write-through deltas, and cached Home
// results for userID.
func (s *Service) InvalidateUser(userID int64) {
	if s == nil {
		return
	}
	if ov := s.playstateOverlay(); ov != nil {
		ov.InvalidateUserOverlay(userID)
	}
	s.bumpUserPlaystateGen(userID)
}

// InvalidateAllUsers evicts cached playstate and cached Home results for all users.
func (s *Service) InvalidateAllUsers() {
	if s == nil {
		return
	}
	if ov := s.playstateOverlay(); ov != nil {
		ov.InvalidateAllUserOverlays()
	}
	s.bumpAllPlaystateGen()
}

// Stats returns live operational metrics for the attached playstate overlay and DetailCache.
func (s *Service) Stats() ServiceStats {
	var st ServiceStats
	if s == nil {
		return st
	}
	if ov := s.playstateOverlay(); ov != nil {
		st.CachedUsers, st.UserStateBytes = ov.OverlayStats()
	}
	if s.detailCache != nil {
		st.DetailCacheBytes = s.detailCache.EstimatedBytes()
	}
	st.TotalMemoryBytes = st.UserStateBytes + st.DetailCacheBytes
	return st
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

func (s *Service) genreEpochForLibraryLocked(libraryID int64) uint64 {
	return s.allGenresEpoch + s.libGenresEpoch[libraryID]
}

func (s *Service) invalidateAllGenres() {
	if s == nil {
		return
	}
	s.genresMu.Lock()
	s.allGenresEpoch++
	clear(s.libGenres)
	s.genresMu.Unlock()
}

func (s *Service) invalidateLibraryGenres(libraryID int64) {
	if s == nil {
		return
	}
	if libraryID <= 0 {
		s.invalidateAllGenres()
		return
	}
	s.genresMu.Lock()
	if s.libGenresEpoch == nil {
		s.libGenresEpoch = make(map[int64]uint64, 8)
	}
	s.libGenresEpoch[libraryID]++
	delete(s.libGenres, libraryID)
	s.genresMu.Unlock()
}

func (s *Service) RefreshAll(ctx context.Context) error {
	s.invalidateNavigation()
	s.invalidateAllGenres()
	if s.detailCache != nil {
		s.detailCache.InvalidateAll()
	}
	s.bumpGlobalCatalogGen()
	_, err := s.refreshCachedLibraries(ctx)
	return err
}

func (s *Service) RefreshLibrary(ctx context.Context, libraryID int64) error {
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
	s.invalidateLibraryGenres(libraryID)
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpGlobalCatalogGen()
}

// RefreshItems invalidates cached ItemDetails for itemIDs and advances the
// library catalog generation so cached Home views refresh on the next read.
func (s *Service) RefreshItems(ctx context.Context, libraryID int64, groups ...[]int64) error {
	if s.detailCache != nil {
		for _, ids := range groups {
			s.detailCache.invalidateItems(ids)
		}
	}
	s.invalidateLibraryGenres(libraryID)
	s.bumpLibraryCatalogGen(libraryID)
	return nil
}

// ApplyPlaystate synchronously writes a playstate transition into the standalone
// fallback overlay (when no external playstateoverlay.Reader is attached) and
// advances userID's playstate generation for HomeCache fencing.
func (s *Service) ApplyPlaystate(userID, itemID int64, state UserItemSummary) {
	if s == nil || userID == 0 || itemID <= 0 {
		return
	}
	if so := s.ensureStandaloneOverlay(); so != nil {
		so.applyState(userID, itemID, state)
	}
	s.bumpUserPlaystateGen(userID)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// into the standalone fallback overlay (when no external playstateoverlay.Reader
// is attached) without overwriting Watched, Favorite, or PlayCount.
func (s *Service) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	if s == nil || userID == 0 || itemID <= 0 {
		return
	}
	if so := s.ensureStandaloneOverlay(); so != nil {
		so.applyProgress(userID, itemID, positionMS, lastPlayedUnix)
	}
	s.bumpUserPlaystateGen(userID)
}

func (s *Service) getWriteThroughDeltas(userID int64) map[int64]playstateoverlay.Entry {
	if s == nil || userID == 0 {
		return nil
	}
	if ov := s.playstateOverlay(); ov != nil {
		return ov.RecentUserDeltas(userID)
	}
	return nil
}

func (s *Service) overlayWriteThroughList(userID int64, items []ItemSummary) {
	if userID == 0 || len(items) == 0 || s == nil {
		return
	}
	ov := s.playstateOverlay()
	if ov == nil || !ov.HasUserOverlay(userID) {
		return
	}
	if len(items) > maxLockedOverlayPage {
		deltas := ov.RecentUserDeltas(userID)
		if len(deltas) == 0 {
			return
		}
		for i := range items {
			if d, ok := deltas[items[i].ID]; ok {
				ApplyOverlayEntry(&items[i], d)
			}
		}
		return
	}
	for i := range items {
		if d, ok := ov.LookupOverlay(userID, items[i].ID); ok {
			ApplyOverlayEntry(&items[i], d)
		}
	}
}

func (s *Service) overlayWriteThroughItem(userID int64, it *ItemSummary) {
	if it == nil || userID == 0 || s == nil {
		return
	}
	ov := s.playstateOverlay()
	if ov == nil {
		return
	}
	if d, ok := ov.LookupOverlay(userID, it.ID); ok {
		ApplyOverlayEntry(it, d)
	}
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
