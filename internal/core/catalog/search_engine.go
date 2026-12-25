package catalog

import (
	"context"

	"github.com/moooyo/goby/internal/core/catalog/searchsync"
	"github.com/moooyo/goby/internal/platform/search"
)

// LibraryProjectionDelta describes the committed mutations for one library.
type LibraryProjectionDelta struct {
	LibraryID        int64
	Deleted          bool
	Reindexed        bool
	LibraryOnly      bool
	UpsertedItemIDs  []int64
	DeletedItemIDs   []int64
	InvalidatedItems []int64
	AssetIDs         []int64
	AssetOnly        bool
	Upserted         int
	MarkedMissing    int
}

// CatalogProjectionBatch aggregates local cache & SSE notifications for a
// committed catalog or asset mutation.
type CatalogProjectionBatch struct {
	FullReset          bool
	InvalidateAllUsers bool
	InitialCatchUp     bool
	CacheOnly          bool
	AssetIDs           []int64
	AffectedUserIDs    []int64
	Reason             string
	Libraries          []LibraryProjectionDelta
}

// IsEmpty reports whether the batch contains no catalog or asset work.
func (b CatalogProjectionBatch) IsEmpty() bool {
	return !b.FullReset &&
		!b.InvalidateAllUsers &&
		len(b.Libraries) == 0 &&
		len(b.AssetIDs) == 0 &&
		len(b.AffectedUserIDs) == 0
}

// SearchEngine is the protocol-neutral pure full-text / CJK / prefix matcher
// boundary backed by the node-local in-process search engine.
type SearchEngine = searchsync.Engine

// SearchSyncerConfig tunes the incremental search index syncer.
type SearchSyncerConfig = searchsync.Config

// SearchSyncerStatus reports local search sync state and lag for observability.
type SearchSyncerStatus = searchsync.Status

type (
	searchSweepCursor         = searchsync.SweepCursor
	searchSweepRow            = searchsync.SweepRow
	searchClockStore          = searchsync.ClockStore
	pagedSearchSweepStore     = searchsync.PagedSweepStore
	timestampedSearchDocStore = searchsync.TimestampedDocStore
	timestampedSearchSweepStore = searchsync.TimestampedSweepStore
)

// SearchStore extends Repository with timestamp-based sweep queries,
// keyset cold-build streaming, and ranked PK hydration for search hits.
type SearchStore interface {
	searchsync.Store
	LoadItemSummariesByIDs(ctx context.Context, access UserAccess, itemIDs []int64) ([]ItemSummary, error)
}

// SetSearchEngine attaches the local in-process SearchEngine to Service.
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
	itemIDs, err := s.searchEngine.Search(ctx, search.SearchQuery{
		Q:      query,
		Access: buildSearchAccessFilter(access, libIDs),
		Kinds:  itemKindsToStrings(kinds),
		Limit:  limit,
	})
	if err != nil {
		return nil, false, err
	}
	if len(itemIDs) == 0 {
		return nil, true, nil
	}
	items, err := store.LoadItemSummariesByIDs(ctx, access, itemIDs)
	if err != nil {
		return nil, false, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, true, nil
}

// SearchSyncer keeps the node-local in-process search index synchronized with
// PostgreSQL 17 via coalesced direct-PK deltas, bounded keyset sweeps, and cold rebuilds.
type SearchSyncer struct {
	inner *searchsync.Syncer
}

// NewSearchSyncer constructs a single-node SearchSyncer.
func NewSearchSyncer(store SearchStore, engine SearchEngine, cfg SearchSyncerConfig) *SearchSyncer {
	return &SearchSyncer{inner: searchsync.NewSyncer(store, engine, cfg)}
}

// DetachEngine detaches the search engine (for example when startup fails).
func (sy *SearchSyncer) DetachEngine() {
	if sy != nil {
		sy.inner.DetachEngine()
	}
}

// LastSeq returns the monotonic local commit counter (used for metrics).
func (sy *SearchSyncer) LastSeq() int64 {
	if sy == nil {
		return 0
	}
	return sy.inner.LastSeq()
}

// Status returns a snapshot of the local search syncer status.
func (sy *SearchSyncer) Status() SearchSyncerStatus {
	if sy == nil {
		return SearchSyncerStatus{}
	}
	return sy.inner.Status()
}

// EnqueueDelta notifies the syncer of a committed catalog mutation.
func (sy *SearchSyncer) EnqueueDelta(delta CatalogDelta) {
	if sy == nil {
		return
	}
	sy.inner.EnqueueDelta(searchsync.Delta{
		LibraryID:      delta.LibraryID,
		Deleted:        delta.Deleted,
		Reindexed:      delta.Reindexed,
		ItemIDs:        delta.ItemIDs,
		DeletedItemIDs: delta.DeletedItemIDs,
		AssetOnly:      delta.AssetOnly,
	})
}

// Start launches the startup FullRebuild, event-driven coalesced sync loop,
// and 5-minute safety-net sweep.
func (sy *SearchSyncer) Start(ctx context.Context) {
	if sy != nil {
		sy.inner.Start(ctx)
	}
}

// Close stops background indexing loops cleanly.
func (sy *SearchSyncer) Close() {
	if sy != nil {
		sy.inner.Close()
	}
}

// Sync applies startup bootstrap, pending full rebuild, hard-delete evictions,
// or bounded incremental search_updated_at sweeps into the local search index.
func (sy *SearchSyncer) Sync(ctx context.Context) error {
	if sy == nil {
		return nil
	}
	return sy.inner.Sync(ctx)
}

// SweepUpdated indexes any catalog_items whose search_updated_at >= last_indexed_at - 10s.
func (sy *SearchSyncer) SweepUpdated(ctx context.Context) error {
	if sy == nil {
		return nil
	}
	return sy.inner.SweepUpdated(ctx)
}

// FullRebuild resets the local search index and streams all active libraries
// from PostgreSQL 17 using keyset pagination and non-deleting InsertBatch.
func (sy *SearchSyncer) FullRebuild(ctx context.Context) error {
	if sy == nil {
		return nil
	}
	return sy.inner.FullRebuild(ctx)
}

func (sy *SearchSyncer) hasPendingWork() bool {
	return sy != nil && sy.inner.HasPendingWork()
}

func (sy *SearchSyncer) needsRebuildNow() bool {
	return sy != nil && sy.inner.NeedsRebuildNow()
}

func (sy *SearchSyncer) deltaIndexedCount() int {
	if sy == nil {
		return 0
	}
	return sy.inner.DeltaIndexedCount()
}
