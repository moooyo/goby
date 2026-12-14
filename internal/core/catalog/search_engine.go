package catalog

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
)

const (
	// SearchOutboxOpUpsertItem reindexes an item (or removes it if soft-deleted/missing).
	SearchOutboxOpUpsertItem int16 = 1
	// SearchOutboxOpDeleteItem removes an item tombstone from Tantivy.
	SearchOutboxOpDeleteItem int16 = 2
	// SearchOutboxOpDeleteLibrary deletes all documents for library_id from Tantivy.
	SearchOutboxOpDeleteLibrary int16 = 3
	// SearchOutboxOpReindexLibrary clears and re-streams all active items of library_id.
	SearchOutboxOpReindexLibrary int16 = 4
	// SearchOutboxOpInvalidate signals non-Tantivy asset/detail/library cache invalidation.
	SearchOutboxOpInvalidate int16 = 5

	coldRebuildCommitTimeout = 120 * time.Second

	defaultSearchOutboxPruneInterval = 10 * time.Minute
	defaultSearchOutboxRetention     = 24 * time.Hour
	defaultSearchOutboxKeepMinRows   = 10000
	searchOutboxPruneTimeout         = 30 * time.Second

	defaultSearchRetryMinBackoff = 50 * time.Millisecond
	defaultSearchRetryMaxBackoff = 2 * time.Second

	datasetGenerationKeyKind = "dataset_generation"
)

// SearchOutboxCursor identifies a monotonic position in search_outbox ordered by
// composite (txid, seq). Ordering by txid first guarantees that concurrent
// PostgreSQL transactions allocating sequence values out of txid order can
// never be skipped once txid < pg_snapshot_xmin(pg_current_snapshot()).
type SearchOutboxCursor struct {
	TxID uint64
	Seq  int64
}

// IsZero reports whether the cursor is at the initial empty position.
func (c SearchOutboxCursor) IsZero() bool {
	return c.TxID == 0 && c.Seq == 0
}

// After reports whether c strictly follows other in (txid, seq) order.
func (c SearchOutboxCursor) After(other SearchOutboxCursor) bool {
	return c.TxID > other.TxID || (c.TxID == other.TxID && c.Seq > other.Seq)
}

func cursorBehind(a, b SearchOutboxCursor) bool {
	return a.TxID < b.TxID || (a.TxID == b.TxID && a.Seq < b.Seq)
}

// String formats the cursor as "<txid>:<seq>" for on-disk persistence.
func (c SearchOutboxCursor) String() string {
	return strconv.FormatUint(c.TxID, 10) + ":" + strconv.FormatInt(c.Seq, 10)
}

func parseSearchOutboxCursor(raw string) (SearchOutboxCursor, bool) {
	s := strings.TrimSpace(raw)
	txStr, seqStr, ok := strings.Cut(s, ":")
	if !ok {
		// Reject legacy plain-integer sync.seq files so the syncer resets
		// cleanly to {0, 0} and catches up safely under composite (txid, seq).
		return SearchOutboxCursor{}, false
	}
	txid, err := strconv.ParseUint(txStr, 10, 64)
	if err != nil || txid == 0 {
		return SearchOutboxCursor{}, false
	}
	seq, err := strconv.ParseInt(seqStr, 10, 64)
	if err != nil || seq <= 0 {
		return SearchOutboxCursor{}, false
	}
	return SearchOutboxCursor{TxID: txid, Seq: seq}, true
}

// SearchOutboxEntry represents one transactional mutation recorded in search_outbox.
type SearchOutboxEntry struct {
	TxID            uint64
	Seq             int64
	Op              int16
	ItemIDs         []int64
	LibraryID       int64
	AssetIDs        []int64
	AffectedUserIDs []int64
}

// LibraryProjectionDelta summarizes coalesced outbox mutations for a single
// library within one projector drain cycle.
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
}

// CatalogProjectionBatch summarizes one search_outbox drain cycle (or full
// reset/rebuild). Cache/media invalidations (CacheOnly=true) execute
// independently without waiting for Tantivy commits; search-visible batches
// (CacheOnly=false, InitialCatchUp=false) execute strictly AFTER Tantivy
// commits, locked to the committed (txid, seq) cut.
type CatalogProjectionBatch struct {
	FullReset          bool
	InitialCatchUp     bool
	CacheOnly          bool
	InvalidateAllUsers bool
	Libraries          []LibraryProjectionDelta
	AssetIDs           []int64
	AffectedUserIDs    []int64
	Reason             string
}

// IsEmpty reports whether the batch carries zero cache or client mutations.
func (b CatalogProjectionBatch) IsEmpty() bool {
	return !b.FullReset &&
		!b.InvalidateAllUsers &&
		len(b.Libraries) == 0 &&
		len(b.AssetIDs) == 0 &&
		len(b.AffectedUserIDs) == 0
}

// Limit the cache and notification summary independently of document indexing.
// Large catch-ups retain library scope rather than unbounded per-item sets.
const maxProjectionKeys = 8192

type projectionAccumulator struct {
	keys     int
	allUsers bool
	byLib    map[int64]*libDeltaBuilder
	assets   map[int64]struct{}
	users    map[int64]struct{}
}

type libDeltaBuilder struct {
	coarse      bool
	libraryID   int64
	deleted     bool
	reindexed   bool
	libraryOnly bool
	hasCatalog  bool
	upserted    map[int64]struct{}
	deletedIDs  map[int64]struct{}
	invalidated map[int64]struct{}
	assets      map[int64]struct{}
}

func newProjectionAccumulator() *projectionAccumulator {
	return &projectionAccumulator{
		byLib:  make(map[int64]*libDeltaBuilder),
		assets: make(map[int64]struct{}),
		users:  make(map[int64]struct{}),
	}
}

func (a *projectionAccumulator) lib(libraryID int64) *libDeltaBuilder {
	if libraryID < 0 {
		libraryID = 0
	}
	b := a.byLib[libraryID]
	if b == nil {
		b = &libDeltaBuilder{
			libraryID:   libraryID,
			upserted:    make(map[int64]struct{}),
			deletedIDs:  make(map[int64]struct{}),
			invalidated: make(map[int64]struct{}),
			assets:      make(map[int64]struct{}),
		}
		a.byLib[libraryID] = b
	}
	return b
}

func (a *projectionAccumulator) recordEntry(e SearchOutboxEntry) {
	if !a.allUsers {
		for _, uid := range e.AffectedUserIDs {
			if uid > 0 {
				a.users[uid] = struct{}{}
			}
			if len(a.users) > maxProjectionKeys {
				a.users = nil
				a.allUsers = true
				break
			}
		}
	}
	lb := a.lib(e.LibraryID)
	if e.Op == SearchOutboxOpDeleteLibrary && e.LibraryID > 0 {
		lb.deleted = true
	}
	if lb.coarse {
		return
	}
	if len(e.ItemIDs)+len(e.AssetIDs) > maxProjectionKeys-a.keys {
		// This delta subsumes all prior item IDs in this library. Continue
		// applying every raw entry to the search engine in transaction order.
		lb.coarse = true
		lb.hasCatalog = true
		lb.libraryOnly = true
		lb.assets, lb.upserted, lb.deletedIDs, lb.invalidated = nil, nil, nil, nil
		return
	}
	before := len(lb.assets) + len(lb.upserted) + len(lb.deletedIDs) + len(lb.invalidated)
	for _, aid := range e.AssetIDs {
		if aid > 0 {
			lb.assets[aid] = struct{}{}
			a.assets[aid] = struct{}{}
		}
	}
	switch e.Op {
	case SearchOutboxOpUpsertItem:
		lb.hasCatalog = true
		for _, id := range e.ItemIDs {
			if id > 0 {
				lb.upserted[id] = struct{}{}
			}
		}
	case SearchOutboxOpDeleteItem:
		lb.hasCatalog = true
		for _, id := range e.ItemIDs {
			if id > 0 {
				lb.deletedIDs[id] = struct{}{}
			}
		}
	case SearchOutboxOpDeleteLibrary:
		if e.LibraryID > 0 {
			lb.hasCatalog = true
			lb.deleted = true
		}
	case SearchOutboxOpReindexLibrary:
		if e.LibraryID > 0 {
			lb.hasCatalog = true
			lb.reindexed = true
		}
	case SearchOutboxOpInvalidate:
		for _, id := range e.ItemIDs {
			if id > 0 {
				lb.invalidated[id] = struct{}{}
			}
		}
		// Library-scoped op=5 with no item_ids and no asset_ids indicates library
		// metadata changed (CreateLibrary / UpdateLibrary name).
		if e.LibraryID > 0 && len(e.ItemIDs) == 0 && len(e.AssetIDs) == 0 {
			lb.libraryOnly = true
			lb.hasCatalog = true
		}
	}
	a.keys += len(lb.assets) + len(lb.upserted) + len(lb.deletedIDs) + len(lb.invalidated) - before
}

func (a *projectionAccumulator) recordDeletedLibrary(libraryID int64) {
	if libraryID <= 0 {
		return
	}
	lb := a.lib(libraryID)
	lb.deleted = true
	lb.hasCatalog = true
}

func sortedKeysInt64(m map[int64]struct{}) []int64 {
	if len(m) == 0 {
		return nil
	}
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (a *projectionAccumulator) build(fullReset, initialCatchUp bool) CatalogProjectionBatch {
	batch := CatalogProjectionBatch{
		FullReset:          fullReset,
		InvalidateAllUsers: a.allUsers,
		InitialCatchUp:     initialCatchUp,
		AssetIDs:           sortedKeysInt64(a.assets),
		AffectedUserIDs:    sortedKeysInt64(a.users),
	}
	if len(a.byLib) > 0 {
		libIDs := make([]int64, 0, len(a.byLib))
		for id := range a.byLib {
			libIDs = append(libIDs, id)
		}
		sort.Slice(libIDs, func(i, j int) bool { return libIDs[i] < libIDs[j] })
		batch.Libraries = make([]LibraryProjectionDelta, 0, len(libIDs))
		for _, id := range libIDs {
			lb := a.byLib[id]
			d := LibraryProjectionDelta{
				LibraryID:        lb.libraryID,
				Deleted:          lb.deleted,
				Reindexed:        lb.reindexed,
				LibraryOnly:      lb.libraryOnly,
				UpsertedItemIDs:  sortedKeysInt64(lb.upserted),
				DeletedItemIDs:   sortedKeysInt64(lb.deletedIDs),
				InvalidatedItems: sortedKeysInt64(lb.invalidated),
				AssetIDs:         sortedKeysInt64(lb.assets),
				AssetOnly:        !lb.hasCatalog && !lb.deleted && !lb.reindexed && !lb.libraryOnly,
			}
			batch.Libraries = append(batch.Libraries, d)
		}
	}
	return batch
}

// SearchEngine is the protocol-neutral search and multi-facet grid boundary.
// Implementations store and return static ItemSummary projections directly so
// catalog search and browsing execute zero static PostgreSQL JOINs.
type SearchEngine interface {
	IndexDir() string
	Ready() bool
	SetReady(ready bool)
	Stats(ctx context.Context) (search.Stats, error)
	Reset(ctx context.Context) error
	UpsertBatch(ctx context.Context, docs []search.Document, commit bool) error
	DeleteItems(ctx context.Context, itemIDs []int64, commit bool) error
	DeleteLibrary(ctx context.Context, libraryID int64, commit bool) error
	Commit(ctx context.Context) error
	Search(ctx context.Context, q search.SearchQuery) ([]search.Summary, error)
	QueryGrid(ctx context.Context, q search.GridQuery) ([]search.Summary, int, error)
}

type restartAwareSearchEngine interface {
	SetOnRestart(fn func())
}

// SearchStore extends Repository with MVCC-safe search_outbox delta export,
// keyset cold-build streaming, zero-catalog-JOIN user state overlay, and sparse
// watched/favorite ID sets.
type SearchStore interface {
	SafeSearchOutboxWatermark(ctx context.Context) (SearchOutboxCursor, error)
	FetchSearchOutboxAfterCursor(ctx context.Context, after SearchOutboxCursor, limit int) (entries []SearchOutboxEntry, maxCursor SearchOutboxCursor, err error)
	FetchSearchDocsByItemIDs(ctx context.Context, itemIDs []int64) (docs []search.Document, missingIDs []int64, err error)
	FetchSearchDocsPage(ctx context.Context, libraryID int64, afterItemID int64, limit int) (docs []search.Document, maxItemID int64, err error)
	ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error)
	LoadUserStatesForSummaries(ctx context.Context, userID int64, items []ItemSummary) error
	FetchUserWatchedItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
	FetchUserFavoriteItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
}

// SearchOutboxPruner is an optional interface implemented by SearchStore
// backends that support bounded search_outbox retention pruning with a
// persisted watermark floor.
type SearchOutboxPruner interface {
	SearchOutboxFloor(ctx context.Context) (SearchOutboxCursor, error)
	PruneSearchOutbox(ctx context.Context, olderThan time.Duration, keepMinRows int) (int64, error)
}

// DatasetGenerationProvider is an optional interface implemented by SearchStore
// backends that expose the cluster-wide transactional dataset generation
// rotated on every backup restore so replicas invalidate stale search volumes.
type DatasetGenerationProvider interface {
	DatasetGeneration(ctx context.Context) (string, error)
}

// SearchOutboxUnsettledChecker is an optional interface implemented by
// SearchStore backends that can report whether committed search_outbox rows
// exist strictly after a cursor at or ahead of pg_snapshot_xmin() (waiting on
// an unrelated older transaction).
type SearchOutboxUnsettledChecker interface {
	HasUnsettledSearchOutbox(ctx context.Context, after SearchOutboxCursor) (bool, error)
}

var (
	_ DatasetGenerationProvider    = (*PGRepository)(nil)
	_ SearchOutboxUnsettledChecker = (*PGRepository)(nil)
)

// DatasetGeneration returns the current PostgreSQL dataset generation token
// (empty string if none has been persisted yet).
func (r *PGRepository) DatasetGeneration(ctx context.Context) (string, error) {
	if err := r.ensurePool(); err != nil {
		return "", err
	}
	var (
		epoch int32
		key   []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT active_epoch, active_key
		FROM goby_security_key_rings
		WHERE kind = $1
	`, datasetGenerationKeyKind).Scan(&epoch, &key)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("catalog: load dataset generation: %w", err)
	}
	if epoch <= 0 || len(key) == 0 {
		return "", nil
	}
	return fmt.Sprintf("g%d-%s", epoch, hex.EncodeToString(key)), nil
}

// HasUnsettledSearchOutbox reports whether any committed search_outbox row
// exists strictly after after that is currently held behind the MVCC
// pg_snapshot_xmin() visibility fence by an unrelated older transaction.
func (r *PGRepository) HasUnsettledSearchOutbox(ctx context.Context, after SearchOutboxCursor) (bool, error) {
	if err := r.ensurePool(); err != nil {
		return false, err
	}
	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM search_outbox
			WHERE (txid, seq) > ($1::text::xid8, $2::bigint)
			  AND txid >= pg_snapshot_xmin(pg_current_snapshot())
			LIMIT 1
		)`,
		strconv.FormatUint(after.TxID, 10), after.Seq,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("catalog: check unsettled search outbox after %s: %w", after, err)
	}
	return exists, nil
}

// SetSearchEngine attaches the embedded Tantivy SearchEngine to Service.
func (s *Service) SetSearchEngine(engine SearchEngine) {
	if s != nil {
		s.searchEngine = engine
	}
}

func summariesToItemSummaries(src []search.Summary) []ItemSummary {
	if len(src) == 0 {
		return nil
	}
	out := make([]ItemSummary, len(src))
	for i, ss := range src {
		out[i] = ItemSummary{
			ID:              ss.ID,
			LibraryID:       ss.LibraryID,
			Kind:            ItemKind(ss.Kind),
			Title:           ss.Title,
			SortTitle:       ss.SortTitle,
			OriginalTitle:   ss.OriginalTitle,
			ReleaseYear:     ss.ReleaseYear,
			PremiereDate:    ss.PremiereDate,
			ParentalRating:  ss.ParentalRating,
			CommunityRating: ss.CommunityRating,
			AddedAtUnix:     ss.AddedAtUnix,
			PosterBlobKey:   ss.PosterBlobKey,
			BackdropBlobKey: ss.BackdropBlobKey,
			DurationMS:      ss.DurationMS,
			SeriesID:        ss.SeriesID,
			ParentID:        ss.ParentID,
			GroupNum:        ss.GroupNum,
			ItemNum:         ss.ItemNum,
			Tags:            ss.Tags,
		}
	}
	return out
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
	raw, err := s.searchEngine.Search(ctx, search.SearchQuery{
		Q:      query,
		Access: buildSearchAccessFilter(access, libIDs),
		Kinds:  itemKindsToStrings(kinds),
		Limit:  limit,
	})
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, true, nil
	}
	items := summariesToItemSummaries(raw)
	if access.UserID > 0 {
		if err := store.LoadUserStatesForSummaries(ctx, access.UserID, items); err != nil {
			return nil, false, err
		}
		s.overlayWriteThroughList(access.UserID, items)
	}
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

	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		for _, id := range filter.LibraryIDs {
			if access.AllowsLibrary(id) {
				allowedLibs = append(allowedLibs, id)
			}
		}
	} else {
		var err error
		allowedLibs, err = s.collectAllowedLibIDsPG(ctx, access, nil)
		if err != nil {
			return nil, 0, false, err
		}
	}
	if len(allowedLibs) == 0 {
		return nil, 0, true, nil
	}

	var includeIDs *[]int64
	var excludeIDs []int64

	if filter.Watched != nil && access.UserID > 0 {
		watchedIDs, err := store.FetchUserWatchedItemIDs(ctx, access.UserID, allowedLibs)
		if err != nil {
			return nil, 0, false, err
		}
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

	raw, total, err := s.searchEngine.QueryGrid(ctx, search.GridQuery{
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
	if len(raw) == 0 {
		return nil, total, true, nil
	}
	items := summariesToItemSummaries(raw)
	if access.UserID > 0 {
		if err := store.LoadUserStatesForSummaries(ctx, access.UserID, items); err != nil {
			return nil, 0, false, err
		}
		s.overlayWriteThroughList(access.UserID, items)
	}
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

// SearchSyncerStatus reports independent cache-invalidation progress,
// search-visibility lag, and rebuild/degraded state separately from liveness.
type SearchSyncerStatus struct {
	DatasetGeneration       string
	InvalidationCursor      SearchOutboxCursor
	SearchCursor            SearchOutboxCursor
	InvalidationInitialized bool
	SearchInitialized       bool
	SearchAttached          bool
	SearchReady             bool
	SearchRebuilding        bool
	SearchDegraded          bool
	SearchConsecutiveErrors int
	LastSearchError         string
	LastInvalidationAt      time.Time
	LastSearchCommitAt      time.Time
	InvalidationUnsettled   bool
	SearchUnsettled         bool
	InvalidationAge         time.Duration
	SearchVisibilityLag     time.Duration
}

// SearchSyncer is the unified node-local catalog outbox projector. It drains
// PostgreSQL 17's transactional search_outbox strictly behind
// pg_snapshot_xmin(pg_current_snapshot()) in composite (txid, seq) order using
// two independent consumers over the same log:
//   - Cache/media invalidation advances without waiting on Tantivy commits.
//   - Search indexing commits to Tantivy and emits search-visible notifications
//     strictly after Tantivy commit succeeds.
type SearchSyncer struct {
	store               SearchStore
	engine              SearchEngine
	eventBus            bus.Bus
	logger              *slog.Logger
	onProjection        func(context.Context, CatalogProjectionBatch)
	onCacheInvalidation func(context.Context, CatalogProjectionBatch)

	debounce        time.Duration
	batchSize       int
	pollInterval    time.Duration
	pruneInterval   time.Duration
	retryMinBackoff time.Duration
	retryMaxBackoff time.Duration

	syncMu    sync.Mutex // serializes search CatchUp / FullRebuild executions
	invSyncMu sync.Mutex // serializes independent cache/media invalidation drain

	mu               sync.Mutex
	lastCursor       SearchOutboxCursor
	initialWatermark SearchOutboxCursor
	hasInitWatermark bool
	initialized      bool
	verifyLibs       bool
	restarted        bool
	deletedLibs      map[int64]struct{}
	knownLibs        map[int64]struct{}

	searchDatasetGen    string
	hasSearchDatasetGen bool

	invCursor        SearchOutboxCursor
	invInitialized   bool
	invDeletedLibs   map[int64]struct{}
	invDatasetGen    string
	hasInvDatasetGen bool

	searchRebuilding        bool
	searchDegraded          bool
	searchConsecutiveErrors int
	lastSearchError         string
	lastInvalidationAt      time.Time
	lastSearchCommitAt      time.Time
	invPendingSince         time.Time
	searchPendingSince      time.Time
	invUnsettled            bool
	searchUnsettled         bool

	wakeCh             chan struct{}
	immediateWakeCh    chan struct{}
	invWakeCh          chan struct{}
	invImmediateWakeCh chan struct{}

	cancel     context.CancelFunc
	unsubDelta func()
	unsubEpoch func()
	wg         sync.WaitGroup
}

// SearchSyncerConfig configures SearchSyncer debounce, batch size, fallback cursor poll,
// periodic search_outbox retention pruning, bounded retry backoff, and projection hooks.
type SearchSyncerConfig struct {
	Debounce            time.Duration
	BatchSize           int
	PollInterval        time.Duration
	PruneInterval       time.Duration
	RetryMinBackoff     time.Duration
	RetryMaxBackoff     time.Duration
	OnProjection        func(context.Context, CatalogProjectionBatch)
	OnCacheInvalidation func(context.Context, CatalogProjectionBatch)
	Logger              *slog.Logger
}

// NewSearchSyncer constructs a transactional search_outbox SearchSyncer.
// engine may be nil in test-only projector setups so outbox-driven cache
// invalidation, WebSocket notification, and retention pruning still run.
func NewSearchSyncer(store SearchStore, engine SearchEngine, eventBus bus.Bus, cfg SearchSyncerConfig) *SearchSyncer {
	if cfg.Debounce <= 0 {
		cfg.Debounce = 100 * time.Millisecond
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 1000
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 30 * time.Second
	}
	if cfg.PruneInterval <= 0 {
		cfg.PruneInterval = defaultSearchOutboxPruneInterval
	}
	if cfg.RetryMinBackoff <= 0 {
		cfg.RetryMinBackoff = defaultSearchRetryMinBackoff
	}
	if cfg.RetryMaxBackoff <= 0 {
		cfg.RetryMaxBackoff = defaultSearchRetryMaxBackoff
	}
	if cfg.RetryMaxBackoff < cfg.RetryMinBackoff {
		cfg.RetryMaxBackoff = cfg.RetryMinBackoff
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &SearchSyncer{
		store:               store,
		engine:              engine,
		eventBus:            eventBus,
		logger:              logger,
		onProjection:        cfg.OnProjection,
		onCacheInvalidation: cfg.OnCacheInvalidation,
		debounce:            cfg.Debounce,
		batchSize:           cfg.BatchSize,
		pollInterval:        cfg.PollInterval,
		pruneInterval:       cfg.PruneInterval,
		retryMinBackoff:     cfg.RetryMinBackoff,
		retryMaxBackoff:     cfg.RetryMaxBackoff,
		deletedLibs:         make(map[int64]struct{}),
		knownLibs:           make(map[int64]struct{}),
		invDeletedLibs:      make(map[int64]struct{}),
		wakeCh:              make(chan struct{}, 1),
		immediateWakeCh:     make(chan struct{}, 1),
		invWakeCh:           make(chan struct{}, 1),
		invImmediateWakeCh:  make(chan struct{}, 1),
	}
}

// SetOnProjection attaches or replaces the post-commit local projection hook.
func (sy *SearchSyncer) SetOnProjection(fn func(context.Context, CatalogProjectionBatch)) {
	if sy == nil {
		return
	}
	sy.mu.Lock()
	sy.onProjection = fn
	sy.mu.Unlock()
}

// SetOnCacheInvalidation attaches or replaces the dedicated cache/media
// invalidation hook executed independently of Tantivy commits.
func (sy *SearchSyncer) SetOnCacheInvalidation(fn func(context.Context, CatalogProjectionBatch)) {
	if sy == nil {
		return
	}
	sy.mu.Lock()
	sy.onCacheInvalidation = fn
	sy.mu.Unlock()
}

// SetInitialWatermark seeds the starting MVCC watermark captured before the
// node's initial catalog snapshot (RefreshAll) so cache-only projectors never
// miss mutations committed between RefreshAll and Start.
func (sy *SearchSyncer) SetInitialWatermark(cur SearchOutboxCursor) {
	if sy == nil {
		return
	}
	sy.mu.Lock()
	sy.initialWatermark = cur
	sy.hasInitWatermark = true
	sy.mu.Unlock()
}

// DetachEngine clears the Tantivy engine reference (e.g. after startup failure)
// while keeping outbox projection, cache invalidation, and pruning operational.
func (sy *SearchSyncer) DetachEngine() {
	if sy == nil {
		return
	}
	sy.syncMu.Lock()
	sy.mu.Lock()
	sy.engine = nil
	sy.searchRebuilding = false
	sy.searchDegraded = false
	sy.searchConsecutiveErrors = 0
	sy.lastSearchError = ""
	sy.searchPendingSince = time.Time{}
	sy.mu.Unlock()
	sy.syncMu.Unlock()
}

// WakeImmediate triggers an immediate outbox drain on both consumers without
// waiting for debounce.
func (sy *SearchSyncer) WakeImmediate() {
	if sy == nil {
		return
	}
	sy.markPendingNow()
	sy.signalImmediateWake()
}

func (sy *SearchSyncer) markPendingNow() {
	now := time.Now().UTC()
	sy.mu.Lock()
	if sy.invPendingSince.IsZero() {
		sy.invPendingSince = now
	}
	if sy.engine != nil && sy.searchPendingSince.IsZero() {
		sy.searchPendingSince = now
	}
	sy.mu.Unlock()
}

func (sy *SearchSyncer) currentEngine() SearchEngine {
	sy.mu.Lock()
	eng := sy.engine
	sy.mu.Unlock()
	return eng
}

func (sy *SearchSyncer) currentOnProjection() func(context.Context, CatalogProjectionBatch) {
	sy.mu.Lock()
	fn := sy.onProjection
	sy.mu.Unlock()
	return fn
}

func (sy *SearchSyncer) seqFilePath(eng SearchEngine) string {
	if eng == nil {
		return ""
	}
	dir := strings.TrimSpace(eng.IndexDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sync.seq")
}

func (sy *SearchSyncer) genFilePath(eng SearchEngine) string {
	if eng == nil {
		return ""
	}
	dir := strings.TrimSpace(eng.IndexDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sync.gen")
}

func (sy *SearchSyncer) loadPersistedDatasetGen(eng SearchEngine) string {
	path := sy.genFilePath(eng)
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func (sy *SearchSyncer) loadPersistedCursor(ctx context.Context) (SearchOutboxCursor, bool) {
	eng := sy.currentEngine()
	path := sy.seqFilePath(eng)
	if path == "" {
		return SearchOutboxCursor{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return SearchOutboxCursor{}, false
	}
	cur, ok := parseSearchOutboxCursor(string(raw))
	if !ok {
		return SearchOutboxCursor{}, false
	}
	// If the local index was wiped/recreated (e.g. schema upgrade), reset cursor to {0, 0}.
	if st, err := eng.Stats(ctx); err == nil && st.DocCount == 0 {
		return SearchOutboxCursor{}, false
	}
	return cur, true
}

func (sy *SearchSyncer) persistCursor(eng SearchEngine, cur SearchOutboxCursor) {
	path := sy.seqFilePath(eng)
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(cur.String()+"\n"), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

func (sy *SearchSyncer) persistDatasetGen(eng SearchEngine, gen string) {
	path := sy.genFilePath(eng)
	if path == "" {
		return
	}
	gen = strings.TrimSpace(gen)
	if gen == "" {
		_ = os.Remove(path)
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(gen+"\n"), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// LastCursor returns the highest composite (txid, seq) search_outbox cursor
// committed by the search projector (or invalidation projector in cache-only mode).
func (sy *SearchSyncer) LastCursor() SearchOutboxCursor {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.lastCursor
}

// InvalidationCursor returns the highest composite (txid, seq) cursor processed
// by the independent cache/media invalidation consumer.
func (sy *SearchSyncer) InvalidationCursor() SearchOutboxCursor {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	if sy.invInitialized {
		return sy.invCursor
	}
	return sy.lastCursor
}

// LastSeq returns the seq component of the last committed search_outbox cursor.
func (sy *SearchSyncer) LastSeq() int64 {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.lastCursor.Seq
}

// Status returns a point-in-time snapshot of independent invalidation age,
// search visibility lag, dataset generation, and rebuild/degraded state.
func (sy *SearchSyncer) Status() SearchSyncerStatus {
	if sy == nil {
		return SearchSyncerStatus{}
	}
	now := time.Now().UTC()
	sy.mu.Lock()
	eng := sy.engine
	gen := sy.searchDatasetGen
	if gen == "" {
		gen = sy.invDatasetGen
	}
	invCur := sy.invCursor
	if !sy.invInitialized {
		invCur = sy.lastCursor
	}
	st := SearchSyncerStatus{
		DatasetGeneration:       gen,
		InvalidationCursor:      invCur,
		SearchCursor:            sy.lastCursor,
		InvalidationInitialized: sy.invInitialized || (eng == nil && sy.initialized),
		SearchInitialized:       sy.initialized,
		SearchAttached:          eng != nil,
		SearchRebuilding:        sy.searchRebuilding,
		SearchDegraded:          sy.searchDegraded,
		SearchConsecutiveErrors: sy.searchConsecutiveErrors,
		LastSearchError:         sy.lastSearchError,
		LastInvalidationAt:      sy.lastInvalidationAt,
		LastSearchCommitAt:      sy.lastSearchCommitAt,
		InvalidationUnsettled:   sy.invUnsettled,
		SearchUnsettled:         sy.searchUnsettled,
	}
	if !sy.invPendingSince.IsZero() {
		if age := now.Sub(sy.invPendingSince); age > 0 {
			st.InvalidationAge = age
		}
	}
	if eng != nil && !sy.searchPendingSince.IsZero() {
		if lag := now.Sub(sy.searchPendingSince); lag > 0 {
			st.SearchVisibilityLag = lag
		}
	}
	sy.mu.Unlock()
	if eng != nil {
		st.SearchReady = eng.Ready()
	}
	return st
}

func (sy *SearchSyncer) shouldPausePruning() bool {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	if sy.engine == nil {
		return false
	}
	if !sy.initialized || sy.searchRebuilding || sy.searchDegraded {
		return true
	}
	if sy.invInitialized && sy.invCursor.After(sy.lastCursor) {
		return true
	}
	return false
}

func (sy *SearchSyncer) loadDBDatasetGeneration(ctx context.Context) (string, bool, error) {
	provider, ok := sy.store.(DatasetGenerationProvider)
	if !ok {
		return "", false, nil
	}
	gen, err := provider.DatasetGeneration(ctx)
	if err != nil {
		return "", true, err
	}
	return strings.TrimSpace(gen), true, nil
}

func (sy *SearchSyncer) checkUnsettled(ctx context.Context, after SearchOutboxCursor) bool {
	checker, ok := sy.store.(SearchOutboxUnsettledChecker)
	if !ok {
		return false
	}
	unsettled, err := checker.HasUnsettledSearchOutbox(ctx, after)
	if err != nil {
		if ctx.Err() == nil {
			sy.logger.Warn("catalog projector unsettled outbox check failed", "err", err)
		}
		return false
	}
	return unsettled
}

func (sy *SearchSyncer) commitWithTimeout(ctx context.Context, eng SearchEngine, timeout time.Duration) error {
	if eng == nil {
		return nil
	}
	if timeout <= 0 {
		return eng.Commit(ctx)
	}
	commitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return eng.Commit(commitCtx)
}

func (sy *SearchSyncer) recordKnownLibs(ids ...int64) {
	sy.mu.Lock()
	for _, id := range ids {
		if id > 0 {
			sy.knownLibs[id] = struct{}{}
		}
	}
	sy.mu.Unlock()
}

func (sy *SearchSyncer) removeKnownLib(id int64) {
	sy.mu.Lock()
	delete(sy.knownLibs, id)
	sy.mu.Unlock()
}

// CatchUpInvalidations advances only the local cache/media invalidation
// consumer without waiting on Tantivy indexing or commits.
func (sy *SearchSyncer) CatchUpInvalidations(ctx context.Context) (int, error) {
	applied, _, err := sy.catchUpInvalidations(ctx, sy.currentEngine() != nil)
	return applied, err
}

func (sy *SearchSyncer) catchUpInvalidations(ctx context.Context, cacheOnlyIfEngine bool) (applied int, unsettled bool, err error) {
	sy.invSyncMu.Lock()
	defer sy.invSyncMu.Unlock()

	sy.mu.Lock()
	eng := sy.engine
	onProj := sy.onProjection
	onCacheInv := sy.onCacheInvalidation
	delLibs := make([]int64, 0, len(sy.invDeletedLibs))
	for id := range sy.invDeletedLibs {
		delLibs = append(delLibs, id)
	}
	curCursor := sy.invCursor
	initialized := sy.invInitialized
	if !initialized && eng == nil && sy.initialized {
		curCursor = sy.lastCursor
		initialized = true
	}
	wasInitialized := initialized
	initWatermark := sy.initialWatermark
	hasInitWatermark := sy.hasInitWatermark
	curGen := sy.invDatasetGen
	hasCurGen := sy.hasInvDatasetGen
	sy.mu.Unlock()

	dbGen, hasGenProvider, genErr := sy.loadDBDatasetGeneration(ctx)
	if genErr != nil {
		return 0, false, genErr
	}

	fullReset := false
	if hasGenProvider && hasCurGen && dbGen != curGen {
		sy.logger.Warn(
			"catalog invalidation projector detected dataset generation change; triggering full cache reset",
			"old_generation", curGen,
			"new_generation", dbGen,
		)
		initialized = false
		fullReset = true
		curCursor = SearchOutboxCursor{}
	}

	if initialized && !curCursor.IsZero() {
		if pruner, ok := sy.store.(SearchOutboxPruner); ok {
			floor, floorErr := pruner.SearchOutboxFloor(ctx)
			if floorErr != nil {
				sy.logger.Warn("catalog invalidation projector search_outbox floor check failed", "err", floorErr)
			} else if !floor.IsZero() && cursorBehind(curCursor, floor) {
				sy.logger.Warn(
					"catalog invalidation projector cursor behind pruned search_outbox floor; triggering full reset",
					"cursor", curCursor.String(),
					"floor", floor.String(),
				)
				initialized = false
				fullReset = true
				curCursor = SearchOutboxCursor{}
			}
		}
	}

	if !initialized {
		var watermark SearchOutboxCursor
		if hasInitWatermark && !fullReset {
			watermark = initWatermark
		} else {
			var wmErr error
			watermark, wmErr = sy.store.SafeSearchOutboxWatermark(ctx)
			if wmErr != nil {
				return 0, false, wmErr
			}
		}
		curCursor = watermark
		initialized = true
	}

	acc := newProjectionAccumulator()
	sort.Slice(delLibs, func(i, j int) bool { return delLibs[i] < delLibs[j] })
	for _, libID := range delLibs {
		acc.recordDeletedLibrary(libID)
	}

	for {
		entries, maxCursor, fetchErr := sy.store.FetchSearchOutboxAfterCursor(ctx, curCursor, sy.batchSize)
		if fetchErr != nil {
			return applied, false, fetchErr
		}
		if len(entries) == 0 {
			break
		}
		for _, e := range entries {
			acc.recordEntry(e)
		}
		applied += len(entries)
		curCursor = maxCursor
		if len(entries) < sy.batchSize {
			break
		}
	}

	unsettled = sy.checkUnsettled(ctx, curCursor)
	now := time.Now().UTC()

	sy.mu.Lock()
	sy.invCursor = curCursor
	sy.invInitialized = true
	if hasGenProvider {
		sy.invDatasetGen = dbGen
		sy.hasInvDatasetGen = true
	}
	if eng == nil {
		sy.lastCursor = curCursor
		sy.initialized = true
		sy.hasInitWatermark = false
	}
	for _, libID := range delLibs {
		delete(sy.invDeletedLibs, libID)
		if eng == nil {
			delete(sy.deletedLibs, libID)
		}
	}
	if applied > 0 || fullReset || !wasInitialized {
		sy.lastInvalidationAt = now
	}
	sy.invUnsettled = unsettled
	if unsettled {
		if sy.invPendingSince.IsZero() {
			sy.invPendingSince = now
		}
	} else {
		sy.invPendingSince = time.Time{}
	}
	if eng != nil && curCursor.After(sy.lastCursor) && sy.searchPendingSince.IsZero() {
		sy.searchPendingSince = now
	}
	sy.mu.Unlock()

	batch := acc.build(fullReset, !wasInitialized || fullReset)
	if fullReset {
		batch.InvalidateAllUsers = true
	}
	if !batch.IsEmpty() {
		if onCacheInv != nil {
			invBatch := batch
			invBatch.CacheOnly = true
			onCacheInv(ctx, invBatch)
			if eng == nil && onProj != nil {
				onProj(ctx, batch)
			}
		} else if onProj != nil {
			if eng != nil && cacheOnlyIfEngine {
				// Invalidate local Detail/Asset/User/Catalog caches immediately
				// while suppressing premature WebSocket search-visible events until
				// Tantivy commits.
				invBatch := batch
				invBatch.CacheOnly = true
				invBatch.InitialCatchUp = true
				if invBatch.Reason == "" {
					invBatch.Reason = "cache_invalidation"
				}
				onProj(ctx, invBatch)
			} else {
				onProj(ctx, batch)
			}
		}
	}
	return applied, unsettled, nil
}

func (sy *SearchSyncer) catchUpSearch(ctx context.Context) (applied int, batch CatalogProjectionBatch, unsettled bool, err error) {
	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	sy.mu.Lock()
	eng := sy.engine
	delLibs := make([]int64, 0, len(sy.deletedLibs))
	for id := range sy.deletedLibs {
		delLibs = append(delLibs, id)
	}
	curCursor := sy.lastCursor
	initialized := sy.initialized
	wasInitialized := initialized
	verifyLibs := sy.verifyLibs
	restarted := sy.restarted
	curGen := sy.searchDatasetGen
	hasCurGen := sy.hasSearchDatasetGen
	sy.mu.Unlock()

	if eng == nil {
		return 0, CatalogProjectionBatch{}, false, nil
	}

	failSearch := func(serr error) (int, CatalogProjectionBatch, bool, error) {
		eng.SetReady(false)
		now := time.Now().UTC()
		sy.mu.Lock()
		sy.searchRebuilding = false
		sy.searchDegraded = true
		sy.searchConsecutiveErrors++
		sy.lastSearchError = serr.Error()
		if sy.searchPendingSince.IsZero() {
			sy.searchPendingSince = now
		}
		sy.mu.Unlock()
		return applied, CatalogProjectionBatch{}, false, serr
	}

	dbGen, hasGenProvider, genErr := sy.loadDBDatasetGeneration(ctx)
	if genErr != nil {
		return failSearch(genErr)
	}

	// If goby-search restarted with an empty index (e.g. in-RAM mode or wiped dir),
	// force a clean cold rebuild from watermark + keyset scan.
	if restarted && initialized {
		if st, stErr := eng.Stats(ctx); stErr == nil && st.DocCount == 0 && !curCursor.IsZero() {
			initialized = false
			curCursor = SearchOutboxCursor{}
		}
	}

	fullReset := false
	didReset := false

	// Detect database restore via transactional dataset generation rotation so
	// every replica wipes stale pre-restore search documents and refuses stale
	// search queries while rebuilding.
	if hasGenProvider && hasCurGen && dbGen != curGen {
		sy.logger.Warn(
			"catalog search projector detected dataset generation change; wiping index for clean rebuild",
			"old_generation", curGen,
			"new_generation", dbGen,
		)
		eng.SetReady(false)
		sy.mu.Lock()
		sy.searchRebuilding = true
		sy.mu.Unlock()
		if rerr := eng.Reset(ctx); rerr != nil {
			return failSearch(rerr)
		}
		didReset = true
		fullReset = true
		initialized = false
		curCursor = SearchOutboxCursor{}
		sy.mu.Lock()
		sy.lastCursor = SearchOutboxCursor{}
		sy.initialized = false
		sy.searchDatasetGen = dbGen
		sy.hasSearchDatasetGen = true
		sy.mu.Unlock()
		sy.persistCursor(eng, SearchOutboxCursor{})
		sy.persistDatasetGen(eng, dbGen)
	}

	// If our saved cursor has fallen behind the pruned search_outbox floor, reset
	// the local index/caches and trigger a clean full rebuild so a lagging node
	// never misses pruned outbox entries.
	if initialized && !curCursor.IsZero() {
		if pruner, ok := sy.store.(SearchOutboxPruner); ok {
			floor, floorErr := pruner.SearchOutboxFloor(ctx)
			if floorErr != nil {
				sy.logger.Warn("catalog projector search_outbox floor check failed", "err", floorErr)
			} else if !floor.IsZero() && cursorBehind(curCursor, floor) {
				sy.logger.Warn(
					"catalog projector cursor behind pruned search_outbox floor; triggering full reset",
					"cursor", curCursor.String(),
					"floor", floor.String(),
				)
				eng.SetReady(false)
				sy.mu.Lock()
				sy.searchRebuilding = true
				sy.mu.Unlock()
				if rerr := eng.Reset(ctx); rerr != nil {
					return failSearch(rerr)
				}
				didReset = true
				initialized = false
				fullReset = true
				curCursor = SearchOutboxCursor{}
				sy.mu.Lock()
				sy.lastCursor = SearchOutboxCursor{}
				sy.initialized = false
				sy.mu.Unlock()
				sy.persistCursor(eng, SearchOutboxCursor{})
			}
		}
	}

	dirty := false
	needsLongCommit := false
	acc := newProjectionAccumulator()

	// Cold build: never serve obsolete search documents while rebuilding; wipe
	// any pre-existing stale docs from retained volumes before streaming active
	// catalog_items behind a fresh MVCC watermark.
	if !initialized {
		eng.SetReady(false)
		sy.mu.Lock()
		sy.searchRebuilding = true
		sy.mu.Unlock()

		if !didReset {
			if st, stErr := eng.Stats(ctx); stErr == nil && st.DocCount > 0 {
				if rerr := eng.Reset(ctx); rerr != nil {
					return failSearch(rerr)
				}
				didReset = true
			}
		}

		watermark, wmErr := sy.store.SafeSearchOutboxWatermark(ctx)
		if wmErr != nil {
			return failSearch(wmErr)
		}
		activeLibs, libErr := sy.store.ListActiveSearchLibraryIDs(ctx)
		if libErr != nil {
			return failSearch(libErr)
		}

		var afterItemID int64
		for {
			docs, maxItemID, pageErr := sy.store.FetchSearchDocsPage(ctx, 0, afterItemID, sy.batchSize)
			if pageErr != nil {
				return failSearch(pageErr)
			}
			if len(docs) == 0 {
				break
			}
			if uerr := eng.UpsertBatch(ctx, docs, false); uerr != nil {
				return failSearch(uerr)
			}
			dirty = true
			needsLongCommit = true
			applied += len(docs)
			afterItemID = maxItemID
			if len(docs) < sy.batchSize {
				break
			}
		}

		if dirty {
			if cerr := sy.commitWithTimeout(ctx, eng, coldRebuildCommitTimeout); cerr != nil {
				return failSearch(cerr)
			}
			dirty = false
			needsLongCommit = false
		}

		curCursor = watermark
		initialized = true
		sy.mu.Lock()
		sy.lastCursor = curCursor
		sy.initialized = true
		sy.restarted = false
		sy.hasInitWatermark = false
		if hasGenProvider {
			sy.searchDatasetGen = dbGen
			sy.hasSearchDatasetGen = true
		}
		sy.knownLibs = make(map[int64]struct{}, len(activeLibs))
		for _, id := range activeLibs {
			sy.knownLibs[id] = struct{}{}
		}
		sy.mu.Unlock()
		sy.persistCursor(eng, curCursor)
		if hasGenProvider {
			sy.persistDatasetGen(eng, dbGen)
		}
	}

	// Delete explicitly notified libraries (do NOT clear sy.deletedLibs until Commit succeeds!).
	sort.Slice(delLibs, func(i, j int) bool { return delLibs[i] < delLibs[j] })
	for _, libID := range delLibs {
		acc.recordDeletedLibrary(libID)
		if derr := eng.DeleteLibrary(ctx, libID, false); derr != nil {
			return failSearch(derr)
		}
		dirty = true
	}

	// Verify active libraries against PG on TopicEpochReset (prevents ghost libraries).
	var verifiedActiveLibs []int64
	if verifyLibs {
		activeLibs, lerr := sy.store.ListActiveSearchLibraryIDs(ctx)
		if lerr != nil {
			return failSearch(lerr)
		}
		verifiedActiveLibs = activeLibs
		activeSet := make(map[int64]struct{}, len(activeLibs))
		for _, id := range activeLibs {
			activeSet[id] = struct{}{}
		}
		sy.mu.Lock()
		var ghostLibs []int64
		for id := range sy.knownLibs {
			if _, ok := activeSet[id]; !ok {
				ghostLibs = append(ghostLibs, id)
			}
		}
		sy.mu.Unlock()
		sort.Slice(ghostLibs, func(i, j int) bool { return ghostLibs[i] < ghostLibs[j] })
		for _, ghostID := range ghostLibs {
			acc.recordDeletedLibrary(ghostID)
			if derr := eng.DeleteLibrary(ctx, ghostID, false); derr != nil {
				return failSearch(derr)
			}
			dirty = true
		}
	}

	// A page bounds outbox rows, not document IDs. Keep hot keys across
	// pages until the next library barrier, distinct-ID limit or final drain.
	pendingItems := make(map[int64]int16)
	for {
		entries, maxCursor, ferr := sy.store.FetchSearchOutboxAfterCursor(ctx, curCursor, sy.batchSize)
		if ferr != nil {
			return failSearch(ferr)
		}
		if len(entries) == 0 {
			break
		}

		for _, e := range entries {
			acc.recordEntry(e)
		}
		changed, longCommit, err := sy.applyOutboxBatch(ctx, eng, pendingItems, entries)
		if err != nil {
			return failSearch(err)
		}
		dirty = dirty || changed
		needsLongCommit = needsLongCommit || longCommit
		applied += len(entries)
		curCursor = maxCursor
		if len(entries) < sy.batchSize {
			break
		}
	}
	if len(pendingItems) > 0 {
		if err := sy.flushSearchItems(ctx, eng, pendingItems); err != nil {
			return failSearch(err)
		}
		dirty = true
	}

	if dirty {
		var commitErr error
		if needsLongCommit {
			commitErr = sy.commitWithTimeout(ctx, eng, coldRebuildCommitTimeout)
		} else {
			commitErr = eng.Commit(ctx)
		}
		if commitErr != nil {
			return failSearch(commitErr)
		}
	}

	unsettled = sy.checkUnsettled(ctx, curCursor)
	now := time.Now().UTC()

	sy.mu.Lock()
	sy.lastCursor = curCursor
	sy.initialized = true
	sy.restarted = false
	sy.searchRebuilding = false
	sy.searchDegraded = false
	sy.searchConsecutiveErrors = 0
	sy.lastSearchError = ""
	if hasGenProvider {
		sy.searchDatasetGen = dbGen
		sy.hasSearchDatasetGen = true
	}
	if dirty || applied > 0 || fullReset || !wasInitialized {
		sy.lastSearchCommitAt = now
	}
	sy.searchUnsettled = unsettled
	if unsettled {
		if sy.searchPendingSince.IsZero() {
			sy.searchPendingSince = now
		}
	} else if !sy.invInitialized || !sy.invCursor.After(curCursor) {
		sy.searchPendingSince = time.Time{}
	}
	for _, libID := range delLibs {
		delete(sy.deletedLibs, libID)
		delete(sy.knownLibs, libID)
	}
	if verifyLibs {
		sy.verifyLibs = false
		sy.knownLibs = make(map[int64]struct{}, len(verifiedActiveLibs))
		for _, id := range verifiedActiveLibs {
			sy.knownLibs[id] = struct{}{}
		}
	}
	sy.mu.Unlock()

	sy.persistCursor(eng, curCursor)
	if hasGenProvider {
		sy.persistDatasetGen(eng, dbGen)
	}
	eng.SetReady(true)

	batch = acc.build(fullReset, !wasInitialized || fullReset)
	if fullReset {
		batch.InvalidateAllUsers = true
	}
	return applied, batch, unsettled, nil
}

// CatchUp synchronizes the optional Tantivy engine and local catalog caches
// with PostgreSQL in strict (txid, seq) order behind pg_snapshot_xmin().
// If Tantivy fails, local cache/media invalidations still proceed independently
// without waiting for Tantivy recovery.
func (sy *SearchSyncer) CatchUp(ctx context.Context) (applied int, err error) {
	if sy.currentEngine() == nil {
		applied, _, err = sy.catchUpInvalidations(ctx, false)
		return applied, err
	}

	applied, searchBatch, _, searchErr := sy.catchUpSearch(ctx)
	if searchErr != nil {
		// Isolate runtime search failure from media/cache invalidation: advance
		// the invalidation consumer independently so Detail/Asset/User caches
		// never block behind a failing Tantivy commit.
		if _, _, invErr := sy.catchUpInvalidations(ctx, true); invErr != nil && ctx.Err() == nil {
			sy.logger.Warn("catalog invalidation catch-up failed after search error", "err", invErr)
		}
		return applied, searchErr
	}

	// Sync invalidation consumer cursor to at least the committed search cursor
	// so future invalidation passes do not replay rows already projected below.
	sy.invSyncMu.Lock()
	sy.mu.Lock()
	if !sy.invInitialized || sy.lastCursor.After(sy.invCursor) || searchBatch.FullReset {
		sy.invCursor = sy.lastCursor
		sy.invInitialized = true
	}
	if sy.hasSearchDatasetGen {
		sy.invDatasetGen = sy.searchDatasetGen
		sy.hasInvDatasetGen = true
	}
	for _, lib := range searchBatch.Libraries {
		if lib.Deleted && lib.LibraryID > 0 {
			delete(sy.invDeletedLibs, lib.LibraryID)
		}
	}
	if !sy.invUnsettled {
		sy.invPendingSince = time.Time{}
	}
	if !searchBatch.IsEmpty() {
		sy.lastInvalidationAt = time.Now().UTC()
	}
	onCacheInv := sy.onCacheInvalidation
	onProj := sy.onProjection
	sy.mu.Unlock()
	sy.invSyncMu.Unlock()

	if !searchBatch.IsEmpty() {
		if onCacheInv != nil {
			invBatch := searchBatch
			invBatch.CacheOnly = true
			onCacheInv(ctx, invBatch)
		}
		if onProj != nil {
			onProj(ctx, searchBatch)
		}
	}
	return applied, nil
}

func (sy *SearchSyncer) flushSearchItems(ctx context.Context, eng SearchEngine, pendingItems map[int64]int16) error {
	var upsertIDs, deleteIDs []int64
	for id, op := range pendingItems {
		if id <= 0 {
			continue
		}
		if op == SearchOutboxOpDeleteItem {
			deleteIDs = append(deleteIDs, id)
		} else {
			upsertIDs = append(upsertIDs, id)
		}
	}
	clear(pendingItems)

	if len(upsertIDs) > 0 {
		slices.Sort(upsertIDs)
		docs, missingIDs, err := sy.store.FetchSearchDocsByItemIDs(ctx, upsertIDs)
		if err != nil {
			return err
		}
		if len(missingIDs) > 0 {
			deleteIDs = append(deleteIDs, missingIDs...)
		}
		if len(docs) > 0 {
			if err := eng.UpsertBatch(ctx, docs, false); err != nil {
				return err
			}
			sy.mu.Lock()
			for i := range docs {
				if id := docs[i].LibraryID; id > 0 {
					sy.knownLibs[id] = struct{}{}
				}
			}
			sy.mu.Unlock()
		}
	}
	if len(deleteIDs) > 0 {
		slices.Sort(deleteIDs)
		if err := eng.DeleteItems(ctx, deleteIDs, false); err != nil {
			return err
		}
	}
	return nil
}

func (sy *SearchSyncer) applyOutboxBatch(ctx context.Context, eng SearchEngine, pendingItems map[int64]int16, entries []SearchOutboxEntry) (dirty bool, longCommit bool, err error) {
	flushItems := func() error {
		if len(pendingItems) == 0 {
			return nil
		}
		dirty = true
		return sy.flushSearchItems(ctx, eng, pendingItems)
	}

	for _, e := range entries {
		switch e.Op {
		case SearchOutboxOpUpsertItem, SearchOutboxOpDeleteItem:
			for _, id := range e.ItemIDs {
				if id <= 0 {
					continue
				}
				if len(pendingItems) >= sy.batchSize {
					if _, exists := pendingItems[id]; !exists {
						if err := flushItems(); err != nil {
							return dirty, longCommit, err
						}
					}
				}
				pendingItems[id] = e.Op
			}
		case SearchOutboxOpDeleteLibrary:
			if err := flushItems(); err != nil {
				return dirty, longCommit, err
			}
			if e.LibraryID > 0 {
				if err := eng.DeleteLibrary(ctx, e.LibraryID, false); err != nil {
					return dirty, longCommit, err
				}
				sy.removeKnownLib(e.LibraryID)
				dirty = true
			}
		case SearchOutboxOpReindexLibrary:
			if err := flushItems(); err != nil {
				return dirty, longCommit, err
			}
			if e.LibraryID > 0 {
				if err := eng.DeleteLibrary(ctx, e.LibraryID, false); err != nil {
					return dirty, longCommit, err
				}
				dirty = true
				longCommit = true
				var afterID int64
				for {
					docs, maxID, err := sy.store.FetchSearchDocsPage(ctx, e.LibraryID, afterID, sy.batchSize)
					if err != nil {
						return dirty, longCommit, err
					}
					if len(docs) == 0 {
						break
					}
					if err := eng.UpsertBatch(ctx, docs, false); err != nil {
						return dirty, longCommit, err
					}
					sy.recordKnownLibs(e.LibraryID)
					afterID = maxID
					if len(docs) < sy.batchSize {
						break
					}
				}
			}
		case SearchOutboxOpInvalidate:
			// Cache/detail/asset-only invalidation: zero Tantivy work required.
		}
	}

	return dirty, longCommit, nil
}

// FullRebuild wipes Tantivy (when attached), rebuilds cleanly from a fresh MVCC
// watermark, and resets local catalog caches without flooding WebSocket clients.
func (sy *SearchSyncer) FullRebuild(ctx context.Context) (int, error) {
	sy.syncMu.Lock()
	eng := sy.currentEngine()
	if eng != nil {
		eng.SetReady(false)
		sy.mu.Lock()
		sy.searchRebuilding = true
		sy.mu.Unlock()
		if err := eng.Reset(ctx); err != nil {
			sy.mu.Lock()
			sy.searchRebuilding = false
			sy.mu.Unlock()
			sy.syncMu.Unlock()
			return 0, err
		}
	}
	sy.mu.Lock()
	sy.lastCursor = SearchOutboxCursor{}
	sy.initialized = false
	sy.hasInitWatermark = false
	sy.mu.Unlock()
	sy.persistCursor(eng, SearchOutboxCursor{})
	sy.syncMu.Unlock()

	applied, err := sy.CatchUp(ctx)
	if err != nil {
		return applied, err
	}
	if onProj := sy.currentOnProjection(); onProj != nil {
		onProj(ctx, CatalogProjectionBatch{
			FullReset:          true,
			InitialCatchUp:     true,
			InvalidateAllUsers: true,
		})
	}
	return applied, nil
}

func (sy *SearchSyncer) signalImmediateWake() {
	select {
	case sy.invImmediateWakeCh <- struct{}{}:
	default:
	}
	select {
	case sy.immediateWakeCh <- struct{}{}:
	default:
	}
}

func (sy *SearchSyncer) signalSearchImmediateWake() {
	select {
	case sy.immediateWakeCh <- struct{}{}:
	default:
	}
}

func (sy *SearchSyncer) signalWake() {
	select {
	case sy.invWakeCh <- struct{}{}:
	default:
	}
	select {
	case sy.wakeCh <- struct{}{}:
	default:
	}
}

func nextRetryBackoff(cur, minB, maxB time.Duration) time.Duration {
	if cur <= 0 {
		return minB
	}
	next := cur * 2
	if next > maxB {
		return maxB
	}
	return next
}

func resetRetryTimer(timer *time.Timer, active *bool, d time.Duration) {
	if *active {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	timer.Reset(d)
	*active = true
}

func stopRetryTimer(timer *time.Timer, active *bool) {
	if !*active {
		return
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	*active = false
}

// Start resumes from the persisted outbox cursor, subscribes to TopicCatalogWakeup
// and TopicEpochReset for low-latency wakeups and ghost-library reconciliation,
// hooks subprocess restart notifications, and runs independent cache-invalidation
// and search-indexing consumer loops with bounded retry backoff.
func (sy *SearchSyncer) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	sy.cancel = cancel

	engAtStart := sy.currentEngine()
	if engAtStart != nil {
		if ra, ok := engAtStart.(restartAwareSearchEngine); ok {
			ra.SetOnRestart(func() {
				sy.mu.Lock()
				sy.restarted = true
				sy.verifyLibs = true
				if sy.searchPendingSince.IsZero() {
					sy.searchPendingSince = time.Now().UTC()
				}
				sy.mu.Unlock()
				sy.signalSearchImmediateWake()
			})
		}
	}

	if sy.eventBus != nil {
		sy.unsubDelta = sy.eventBus.Subscribe(bus.TopicCatalogWakeup, func(_ context.Context, ev bus.Event) {
			var payload struct {
				LibraryID int64 `json:"library_id"`
				Deleted   bool  `json:"deleted"`
				Immediate bool  `json:"immediate"`
			}
			if len(ev.Payload) > 0 {
				_ = json.Unmarshal(ev.Payload, &payload)
			}
			sy.markPendingNow()
			if payload.Deleted && payload.LibraryID > 0 {
				sy.mu.Lock()
				sy.deletedLibs[payload.LibraryID] = struct{}{}
				sy.invDeletedLibs[payload.LibraryID] = struct{}{}
				sy.mu.Unlock()
			}
			if payload.Immediate {
				sy.signalImmediateWake()
				return
			}
			sy.signalWake()
		})
		sy.unsubEpoch = sy.eventBus.Subscribe(bus.TopicEpochReset, func(_ context.Context, _ bus.Event) {
			sy.markPendingNow()
			sy.mu.Lock()
			sy.verifyLibs = true
			sy.mu.Unlock()
			sy.signalImmediateWake()
		})
	}

	// Goroutine 1: Independent cache/media invalidation consumer + safe outbox pruner.
	// Never waits on Tantivy commits or search sync locks.
	sy.wg.Add(1)
	go func() {
		defer sy.wg.Done()

		retryTimer := time.NewTimer(time.Hour)
		retryTimer.Stop()
		retryActive := false
		var retryBackoff time.Duration
		defer stopRetryTimer(retryTimer, &retryActive)

		runInv := func(label string) {
			_, unsettled, err := sy.catchUpInvalidations(ctx, sy.currentEngine() != nil)
			if err != nil {
				if ctx.Err() == nil {
					sy.logger.Warn("catalog invalidation projector "+label+" failed", "err", err)
					retryBackoff = nextRetryBackoff(retryBackoff, sy.retryMinBackoff, sy.retryMaxBackoff)
					resetRetryTimer(retryTimer, &retryActive, retryBackoff)
				}
				return
			}
			if unsettled {
				retryBackoff = nextRetryBackoff(retryBackoff, sy.retryMinBackoff, sy.retryMaxBackoff)
				resetRetryTimer(retryTimer, &retryActive, retryBackoff)
				return
			}
			retryBackoff = 0
			stopRetryTimer(retryTimer, &retryActive)
		}

		runInv("initial catch-up")

		pollTicker := time.NewTicker(sy.pollInterval)
		defer pollTicker.Stop()

		pruner, hasPruner := sy.store.(SearchOutboxPruner)
		var pruneCh <-chan time.Time
		if hasPruner && sy.pruneInterval > 0 {
			pruneTicker := time.NewTicker(sy.pruneInterval)
			defer pruneTicker.Stop()
			pruneCh = pruneTicker.C
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-sy.invImmediateWakeCh:
				runInv("immediate catch-up")
			case <-sy.invWakeCh:
				timer := time.NewTimer(sy.debounce)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-sy.invImmediateWakeCh:
					timer.Stop()
				case <-timer.C:
				}
				runInv("delta catch-up")
			case <-retryTimer.C:
				retryActive = false
				runInv("backoff retry")
			case <-pollTicker.C:
				runInv("safety poll")
			case <-pruneCh:
				if sy.shouldPausePruning() {
					continue
				}
				pruneCtx, pruneCancel := context.WithTimeout(ctx, searchOutboxPruneTimeout)
				pruned, err := pruner.PruneSearchOutbox(pruneCtx, defaultSearchOutboxRetention, defaultSearchOutboxKeepMinRows)
				pruneCancel()
				if err != nil {
					if ctx.Err() == nil {
						sy.logger.Warn("search_outbox retention prune failed", "err", err)
					}
				} else if pruned > 0 {
					sy.logger.Info("pruned search_outbox entries", "deleted", pruned)
				}
			}
		}
	}()

	// Goroutine 2: Independent Tantivy search indexing & search-visible projection loop.
	if engAtStart != nil {
		sy.wg.Add(1)
		go func() {
			defer sy.wg.Done()

			resumed, hasPersisted := sy.loadPersistedCursor(ctx)
			persistedGen := sy.loadPersistedDatasetGen(engAtStart)
			sy.mu.Lock()
			if hasPersisted {
				sy.lastCursor = resumed
				sy.initialized = true
				sy.verifyLibs = true
				sy.searchDatasetGen = persistedGen
				sy.hasSearchDatasetGen = true
			}
			sy.mu.Unlock()

			retryTimer := time.NewTimer(time.Hour)
			retryTimer.Stop()
			retryActive := false
			var retryBackoff time.Duration
			defer stopRetryTimer(retryTimer, &retryActive)

			runSearch := func(label string, logReady bool) bool {
				if sy.currentEngine() == nil {
					return false
				}
				n, batch, unsettled, err := sy.catchUpSearch(ctx)
				if err != nil {
					if ctx.Err() == nil {
						sy.logger.Warn("catalog search projector "+label+" failed", "err", err)
						retryBackoff = nextRetryBackoff(retryBackoff, sy.retryMinBackoff, sy.retryMaxBackoff)
						resetRetryTimer(retryTimer, &retryActive, retryBackoff)
					}
					return true
				}
				if logReady {
					cur := sy.LastCursor()
					sy.logger.Info("catalog outbox projector ready", "applied", n, "last_txid", cur.TxID, "last_seq", cur.Seq, "tantivy", true)
				}
				if !batch.IsEmpty() {
					if onProj := sy.currentOnProjection(); onProj != nil {
						onProj(ctx, batch)
					}
				}
				if unsettled {
					retryBackoff = nextRetryBackoff(retryBackoff, sy.retryMinBackoff, sy.retryMaxBackoff)
					resetRetryTimer(retryTimer, &retryActive, retryBackoff)
					return true
				}
				retryBackoff = 0
				stopRetryTimer(retryTimer, &retryActive)
				return true
			}

			if !runSearch("initial catch-up", true) {
				return
			}

			pollTicker := time.NewTicker(sy.pollInterval)
			defer pollTicker.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-sy.immediateWakeCh:
					if !runSearch("immediate catch-up", false) {
						return
					}
				case <-sy.wakeCh:
					timer := time.NewTimer(sy.debounce)
					select {
					case <-ctx.Done():
						timer.Stop()
						return
					case <-sy.immediateWakeCh:
						timer.Stop()
					case <-timer.C:
					}
					if !runSearch("delta catch-up", false) {
						return
					}
				case <-retryTimer.C:
					retryActive = false
					if !runSearch("backoff retry", false) {
						return
					}
				case <-pollTicker.C:
					if !runSearch("safety cursor poll", false) {
						return
					}
				}
			}
		}()
	}
}

// Close stops background syncing and unsubscribes from the event bus.
func (sy *SearchSyncer) Close() {
	if sy == nil {
		return
	}
	if eng := sy.currentEngine(); eng != nil {
		if ra, ok := eng.(restartAwareSearchEngine); ok {
			ra.SetOnRestart(nil)
		}
	}
	if sy.unsubDelta != nil {
		sy.unsubDelta()
	}
	if sy.unsubEpoch != nil {
		sy.unsubEpoch()
	}
	if sy.cancel != nil {
		sy.cancel()
	}
	sy.wg.Wait()
}
