package catalog

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
)

// SearchEngine is the protocol-neutral search and multi-facet grid boundary
// (RFC: Embedded Node-Local Tantivy Search & Facet Offload).
// Implementations return ordered item IDs and total counts; PostgreSQL 17
// hydrates the page via SearchStore.
type SearchEngine interface {
	Ready() bool
	SetReady(ready bool)
	Reset(ctx context.Context) error
	UpsertBatch(ctx context.Context, docs []search.Document, commit bool) error
	DeleteItems(ctx context.Context, itemIDs []int64, commit bool) error
	DeleteLibrary(ctx context.Context, libraryID int64, commit bool) error
	Commit(ctx context.Context) error
	Search(ctx context.Context, q search.SearchQuery) ([]int64, error)
	QueryGrid(ctx context.Context, q search.GridQuery) ([]int64, int, error)
}

// SearchStore extends Repository with bulk document export, ordered page
// hydration, and sparse per-user watched/favorite ID queries.
type SearchStore interface {
	FetchSearchDocsBatch(ctx context.Context, afterID int64, limit int) (docs []search.Document, lastID int64, err error)
	FetchSearchDocsByIDs(ctx context.Context, itemIDs []int64) (docs []search.Document, deletedIDs []int64, err error)
	FetchSearchDocsByLibrary(ctx context.Context, libraryID int64, afterID int64, limit int) (docs []search.Document, lastID int64, err error)
	HydrateItemSummariesByIDs(ctx context.Context, userID int64, orderedIDs []int64) ([]ItemSummary, error)
	FetchUserWatchedItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
	FetchUserFavoriteItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
}

// SetSearchEngine attaches an optional CatalogSearch backend (e.g. Tantivy)
// to Service. When Ready() returns true in pgDirect mode, Search, BrowseLibrary,
// and QueryLongTail route through the SearchEngine and hydrate pages from PG17.
func (s *Service) SetSearchEngine(engine SearchEngine) {
	if s != nil {
		s.searchEngine = engine
	}
}

func buildSearchAccessFilter(access UserAccess, allowedLibIDs []int64) search.AccessFilter {
	af := search.AccessFilter{
		AllLibraries:      access.AllLibraries && len(allowedLibIDs) == 0,
		MaxParentalRating: access.MaxParentalRating,
		BlockedTags:       access.BlockedTags,
	}
	if len(allowedLibIDs) > 0 {
		af.AllLibraries = false
		af.AllowedLibraryIDs = allowedLibIDs
	} else if !access.AllLibraries {
		ids := make([]int64, 0, len(access.AllowedLibraries))
		for id := range access.AllowedLibraries {
			ids = append(ids, id)
		}
		af.AllowedLibraryIDs = ids
	}
	return af
}

func itemKindsToStrings(kinds []ItemKind) []string {
	if len(kinds) == 0 {
		return nil
	}
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if k != "" {
			out = append(out, string(k))
		}
	}
	return out
}

func (s *Service) searchViaEngine(
	ctx context.Context,
	access UserAccess,
	libIDs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) ([]ItemSummary, bool, error) {
	if s.searchEngine == nil || !s.searchEngine.Ready() {
		return nil, false, nil
	}
	store, ok := s.repo.(SearchStore)
	if !ok {
		return nil, false, nil
	}
	ids, err := s.searchEngine.Search(ctx, search.SearchQuery{
		Q:      query,
		Access: buildSearchAccessFilter(access, libIDs),
		Kinds:  itemKindsToStrings(kinds),
		Limit:  limit,
	})
	if err != nil {
		return nil, false, err
	}
	if len(ids) == 0 {
		return nil, true, nil
	}
	items, err := store.HydrateItemSummariesByIDs(ctx, access.UserID, ids)
	if err != nil {
		return nil, false, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, true, nil
}

func (s *Service) queryGridViaEngine(
	ctx context.Context,
	access UserAccess,
	filter LongTailFilter,
) ([]ItemSummary, int, bool, error) {
	if s.searchEngine == nil || !s.searchEngine.Ready() {
		return nil, 0, false, nil
	}
	store, ok := s.repo.(SearchStore)
	if !ok {
		return nil, 0, false, nil
	}

	// Resolve effective library list against RBAC.
	libs, err := s.getLibrariesPG(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		for _, id := range filter.LibraryIDs {
			if access.AllowsLibrary(id) {
				allowedLibs = append(allowedLibs, id)
			}
		}
	} else {
		for _, l := range libs {
			if access.AllowsLibrary(l.ID) {
				allowedLibs = append(allowedLibs, l.ID)
			}
		}
	}
	if len(allowedLibs) == 0 {
		return nil, 0, true, nil
	}

	// Sparse per-user watched/favorite filtering without writing user state to Tantivy.
	var includeIDs *[]int64
	var excludeIDs []int64

	if filter.Watched != nil && access.UserID > 0 {
		watchedIDs, err := store.FetchUserWatchedItemIDs(ctx, access.UserID, allowedLibs)
		if err != nil {
			return nil, 0, false, err
		}
		// Apply write-through deltas so Read-Your-Writes stays exact.
		watchedIDs = s.applyWriteThroughWatchedSet(access.UserID, watchedIDs)
		if *filter.Watched {
			cp := watchedIDs
			includeIDs = &cp
		} else {
			excludeIDs = watchedIDs
		}
	}

	if filter.Favorite != nil && access.UserID > 0 {
		favIDs, err := store.FetchUserFavoriteItemIDs(ctx, access.UserID, allowedLibs)
		if err != nil {
			return nil, 0, false, err
		}
		favIDs = s.applyWriteThroughFavoriteSet(access.UserID, favIDs)
		if *filter.Favorite {
			if includeIDs != nil {
				inter := intersectIDs(*includeIDs, favIDs)
				includeIDs = &inter
			} else {
				cp := favIDs
				includeIDs = &cp
			}
		} else {
			excludeIDs = append(excludeIDs, favIDs...)
		}
	}

	sortBy := filter.SortBy
	if sortBy == "" {
		sortBy = SortBySortTitle
	}

	ids, total, err := s.searchEngine.QueryGrid(ctx, search.GridQuery{
		Access:         buildSearchAccessFilter(access, allowedLibs),
		LibraryIDs:     allowedLibs,
		Kinds:          itemKindsToStrings(filter.Kinds),
		Genres:         filter.Genres,
		Tags:           filter.Tags,
		EntityID:       filter.EntityID,
		YearMin:        filter.YearMin,
		YearMax:        filter.YearMax,
		Years:          filter.Years,
		NameStartsWith: filter.NameStartsWith,
		Codec:          filter.Codec,
		MinHeight:      filter.MinHeight,
		MaxHeight:      filter.MaxHeight,
		IncludeIDs:     includeIDs,
		ExcludeIDs:     excludeIDs,
		SortBy:         string(sortBy),
		Desc:           filter.Desc,
		Offset:         filter.Offset,
		Limit:          filter.Limit,
	})
	if err != nil {
		return nil, 0, false, err
	}
	if len(ids) == 0 {
		return nil, total, true, nil
	}
	items, err := store.HydrateItemSummariesByIDs(ctx, access.UserID, ids)
	if err != nil {
		return nil, 0, false, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, total, true, nil
}

func (s *Service) applyWriteThroughWatchedSet(userID int64, base []int64) []int64 {
	deltas := s.index.getWriteThroughDeltas(userID)
	if len(deltas) == 0 {
		return base
	}
	set := make(map[int64]struct{}, len(base)+len(deltas))
	for _, id := range base {
		set[id] = struct{}{}
	}
	for id, d := range deltas {
		if d.progressOnly {
			continue
		}
		if d.state.Watched {
			set[id] = struct{}{}
		} else {
			delete(set, id)
		}
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func (s *Service) applyWriteThroughFavoriteSet(userID int64, base []int64) []int64 {
	deltas := s.index.getWriteThroughDeltas(userID)
	if len(deltas) == 0 {
		return base
	}
	set := make(map[int64]struct{}, len(base)+len(deltas))
	for _, id := range base {
		set[id] = struct{}{}
	}
	for id, d := range deltas {
		if d.progressOnly {
			continue
		}
		if d.state.Favorite {
			set[id] = struct{}{}
		} else {
			delete(set, id)
		}
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func intersectIDs(a, b []int64) []int64 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	set := make(map[int64]struct{}, len(b))
	for _, id := range b {
		set[id] = struct{}{}
	}
	out := make([]int64, 0, min(len(a), len(b)))
	for _, id := range a {
		if _, ok := set[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

// SearchSyncer keeps a local SearchEngine synchronized with PostgreSQL 17 via
// cold-start bulk build + debounced TopicCatalogDelta incremental updates.
type SearchSyncer struct {
	store    SearchStore
	engine   SearchEngine
	eventBus bus.Bus
	logger   *slog.Logger

	debounce   time.Duration
	batchSize  int
	reconcile  time.Duration

	mu          sync.Mutex
	dirtyItems  map[int64]struct{}
	dirtyLibs   map[int64]struct{}
	deletedLibs map[int64]struct{}
	wakeCh      chan struct{}

	cancel   context.CancelFunc
	unsub    func()
	wg       sync.WaitGroup
}

// SearchSyncerConfig configures SearchSyncer batching and reconciliation intervals.
type SearchSyncerConfig struct {
	Debounce  time.Duration
	BatchSize int
	Reconcile time.Duration
	Logger    *slog.Logger
}

// NewSearchSyncer creates a SearchSyncer backed by store, engine, and optional eventBus.
func NewSearchSyncer(store SearchStore, engine SearchEngine, eventBus bus.Bus, cfg SearchSyncerConfig) *SearchSyncer {
	if cfg.Debounce <= 0 {
		cfg.Debounce = 200 * time.Millisecond
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 1000
	}
	if cfg.Reconcile <= 0 {
		cfg.Reconcile = 15 * time.Minute
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &SearchSyncer{
		store:       store,
		engine:      engine,
		eventBus:    eventBus,
		logger:      logger,
		debounce:    cfg.Debounce,
		batchSize:   cfg.BatchSize,
		reconcile:   cfg.Reconcile,
		dirtyItems:  make(map[int64]struct{}),
		dirtyLibs:   make(map[int64]struct{}),
		deletedLibs: make(map[int64]struct{}),
		wakeCh:      make(chan struct{}, 1),
	}
}

// FullRebuild performs a synchronous cold full build of the Tantivy index from PostgreSQL 17
// and marks the engine ready upon completion.
func (sy *SearchSyncer) FullRebuild(ctx context.Context) (int, error) {
	if err := sy.engine.Reset(ctx); err != nil {
		return 0, err
	}
	var (
		afterID int64
		total   int
	)
	for {
		docs, lastID, err := sy.store.FetchSearchDocsBatch(ctx, afterID, sy.batchSize)
		if err != nil {
			return total, err
		}
		if len(docs) == 0 {
			break
		}
		if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
			return total, err
		}
		total += len(docs)
		afterID = lastID
		if len(docs) < sy.batchSize {
			break
		}
	}
	if err := sy.engine.Commit(ctx); err != nil {
		return total, err
	}
	sy.engine.SetReady(true)
	return total, nil
}

// SyncItems synchronously refreshes specific item IDs (upserting active rows and deleting soft-deleted/missing rows).
func (sy *SearchSyncer) SyncItems(ctx context.Context, itemIDs []int64) error {
	if len(itemIDs) == 0 {
		return nil
	}
	docs, deleted, err := sy.store.FetchSearchDocsByIDs(ctx, itemIDs)
	if err != nil {
		return err
	}
	if len(deleted) > 0 {
		if err := sy.engine.DeleteItems(ctx, deleted, false); err != nil {
			return err
		}
	}
	if len(docs) > 0 {
		if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
			return err
		}
	}
	return sy.engine.Commit(ctx)
}

// SyncLibrary synchronously replaces all indexed documents for libraryID.
func (sy *SearchSyncer) SyncLibrary(ctx context.Context, libraryID int64) error {
	if libraryID <= 0 {
		return nil
	}
	if err := sy.engine.DeleteLibrary(ctx, libraryID, false); err != nil {
		return err
	}
	var afterID int64
	for {
		docs, lastID, err := sy.store.FetchSearchDocsByLibrary(ctx, libraryID, afterID, sy.batchSize)
		if err != nil {
			return err
		}
		if len(docs) == 0 {
			break
		}
		if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
			return err
		}
		afterID = lastID
		if len(docs) < sy.batchSize {
			break
		}
	}
	return sy.engine.Commit(ctx)
}

// Start launches background initial build, bus subscription, and periodic reconciliation.
func (sy *SearchSyncer) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	sy.cancel = cancel

	if sy.eventBus != nil {
		sy.unsub = sy.eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
			var payload struct {
				LibraryID int64   `json:"library_id"`
				Deleted   bool    `json:"deleted"`
				ItemID    int64   `json:"item_id"`
				ItemIDs   []int64 `json:"item_ids"`
				AssetOnly bool    `json:"asset_only"`
			}
			if len(ev.Payload) > 0 {
				_ = json.Unmarshal(ev.Payload, &payload)
			}
			if payload.AssetOnly {
				return
			}
			sy.mu.Lock()
			if payload.Deleted && payload.LibraryID > 0 {
				sy.deletedLibs[payload.LibraryID] = struct{}{}
				delete(sy.dirtyLibs, payload.LibraryID)
			} else if len(payload.ItemIDs) > 0 || payload.ItemID > 0 {
				if payload.ItemID > 0 {
					sy.dirtyItems[payload.ItemID] = struct{}{}
				}
				for _, id := range payload.ItemIDs {
					if id > 0 {
						sy.dirtyItems[id] = struct{}{}
					}
				}
			} else if payload.LibraryID > 0 {
				sy.dirtyLibs[payload.LibraryID] = struct{}{}
			}
			sy.mu.Unlock()
			select {
			case sy.wakeCh <- struct{}{}:
			default:
			}
		})
	}

	sy.wg.Add(1)
	go func() {
		defer sy.wg.Done()
		if n, err := sy.FullRebuild(ctx); err != nil {
			if ctx.Err() == nil {
				sy.logger.Warn("tantivy initial full rebuild failed; staying on PG fallback", "err", err)
			}
		} else {
			sy.logger.Info("tantivy search index ready", "docs", n)
		}

		reconcileTicker := time.NewTicker(sy.reconcile)
		defer reconcileTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-sy.wakeCh:
				timer := time.NewTimer(sy.debounce)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				sy.flushPending(ctx)
			case <-reconcileTicker.C:
				if _, err := sy.FullRebuild(ctx); err != nil && ctx.Err() == nil {
					sy.logger.Warn("tantivy periodic reconcile failed", "err", err)
				}
			}
		}
	}()
}

func (sy *SearchSyncer) flushPending(ctx context.Context) {
	sy.mu.Lock()
	delLibs := make([]int64, 0, len(sy.deletedLibs))
	for id := range sy.deletedLibs {
		delLibs = append(delLibs, id)
	}
	dirtyLibs := make([]int64, 0, len(sy.dirtyLibs))
	for id := range sy.dirtyLibs {
		dirtyLibs = append(dirtyLibs, id)
	}
	dirtyItems := make([]int64, 0, len(sy.dirtyItems))
	for id := range sy.dirtyItems {
		dirtyItems = append(dirtyItems, id)
	}
	clear(sy.deletedLibs)
	clear(sy.dirtyLibs)
	clear(sy.dirtyItems)
	sy.mu.Unlock()

	for _, libID := range delLibs {
		if err := sy.engine.DeleteLibrary(ctx, libID, true); err != nil && ctx.Err() == nil {
			sy.logger.Warn("tantivy delete library failed", "library_id", libID, "err", err)
		}
	}
	for _, libID := range dirtyLibs {
		if err := sy.SyncLibrary(ctx, libID); err != nil && ctx.Err() == nil {
			sy.logger.Warn("tantivy sync library failed", "library_id", libID, "err", err)
		}
	}
	if len(dirtyItems) > 0 {
		if err := sy.SyncItems(ctx, dirtyItems); err != nil && ctx.Err() == nil {
			sy.logger.Warn("tantivy sync items failed", "count", len(dirtyItems), "err", err)
		}
	}
}

// Close stops background indexing and unsubscribes from the event bus.
func (sy *SearchSyncer) Close() {
	if sy == nil {
		return
	}
	if sy.unsub != nil {
		sy.unsub()
	}
	if sy.cancel != nil {
		sy.cancel()
	}
	sy.wg.Wait()
}
