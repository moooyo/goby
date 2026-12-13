package catalog

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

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

	coldRebuildCommitTimeout = 120 * time.Second

	defaultSearchOutboxPruneInterval = 10 * time.Minute
	defaultSearchOutboxRetention     = 24 * time.Hour
	defaultSearchOutboxKeepMinRows   = 10000
	searchOutboxPruneTimeout         = 30 * time.Second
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
	TxID      uint64
	Seq       int64
	Op        int16
	ItemIDs   []int64
	LibraryID int64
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

// SearchSyncer keeps a node-local Tantivy SearchEngine synchronized with
// PostgreSQL 17 using the transactional search_outbox table guarded by the
// pg_snapshot_xmin(pg_current_snapshot()) MVCC visibility fence, with the
// committed outbox cursor persisted on disk (<IndexDir>/sync.seq).
type SearchSyncer struct {
	store    SearchStore
	engine   SearchEngine
	eventBus bus.Bus
	logger   *slog.Logger

	debounce      time.Duration
	batchSize     int
	pollInterval  time.Duration
	pruneInterval time.Duration

	syncMu sync.Mutex // serializes CatchUp / FullRebuild executions

	mu              sync.Mutex
	lastCursor      SearchOutboxCursor
	initialized     bool
	verifyLibs      bool
	restarted       bool
	deletedLibs     map[int64]struct{}
	knownLibs       map[int64]struct{}
	wakeCh          chan struct{}
	immediateWakeCh chan struct{}

	cancel     context.CancelFunc
	unsubDelta func()
	unsubEpoch func()
	wg         sync.WaitGroup
}

// SearchSyncerConfig configures SearchSyncer debounce, batch size, fallback cursor poll,
// and periodic search_outbox retention pruning.
type SearchSyncerConfig struct {
	Debounce      time.Duration
	BatchSize     int
	PollInterval  time.Duration
	PruneInterval time.Duration
	Logger        *slog.Logger
}

// NewSearchSyncer constructs a transactional search_outbox SearchSyncer.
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &SearchSyncer{
		store:           store,
		engine:          engine,
		eventBus:        eventBus,
		logger:          logger,
		debounce:        cfg.Debounce,
		batchSize:       cfg.BatchSize,
		pollInterval:    cfg.PollInterval,
		pruneInterval:   cfg.PruneInterval,
		deletedLibs:     make(map[int64]struct{}),
		knownLibs:       make(map[int64]struct{}),
		wakeCh:          make(chan struct{}, 1),
		immediateWakeCh: make(chan struct{}, 1),
	}
}

func (sy *SearchSyncer) seqFilePath() string {
	dir := strings.TrimSpace(sy.engine.IndexDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sync.seq")
}

func (sy *SearchSyncer) loadPersistedCursor(ctx context.Context) (SearchOutboxCursor, bool) {
	path := sy.seqFilePath()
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
	if st, err := sy.engine.Stats(ctx); err == nil && st.DocCount == 0 {
		return SearchOutboxCursor{}, false
	}
	return cur, true
}

func (sy *SearchSyncer) persistCursor(cur SearchOutboxCursor) {
	path := sy.seqFilePath()
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(cur.String()+"\n"), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// LastCursor returns the highest composite (txid, seq) search_outbox cursor
// committed into Tantivy.
func (sy *SearchSyncer) LastCursor() SearchOutboxCursor {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.lastCursor
}

// LastSeq returns the seq component of the last committed search_outbox cursor.
func (sy *SearchSyncer) LastSeq() int64 {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.lastCursor.Seq
}

func (sy *SearchSyncer) commitWithTimeout(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		return sy.engine.Commit(ctx)
	}
	commitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return sy.engine.Commit(commitCtx)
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

// CatchUp synchronizes Tantivy with PostgreSQL. On cold start (uninitialized),
// it snapshots the safe search_outbox watermark BEFORE streaming all active
// catalog_items keyset-paginated so concurrent transactions are never skipped.
// On warm incremental sync, it drains search_outbox strictly behind
// pg_snapshot_xmin(pg_current_snapshot()).
func (sy *SearchSyncer) CatchUp(ctx context.Context) (applied int, err error) {
	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	sy.mu.Lock()
	delLibs := make([]int64, 0, len(sy.deletedLibs))
	for id := range sy.deletedLibs {
		delLibs = append(delLibs, id)
	}
	curCursor := sy.lastCursor
	initialized := sy.initialized
	verifyLibs := sy.verifyLibs
	restarted := sy.restarted
	sy.mu.Unlock()

	// If goby-search restarted with an empty index (e.g. in-RAM mode or wiped dir),
	// force a clean cold rebuild from watermark + keyset scan.
	if restarted && initialized {
		if st, stErr := sy.engine.Stats(ctx); stErr == nil && st.DocCount == 0 && !curCursor.IsZero() {
			initialized = false
			curCursor = SearchOutboxCursor{}
		}
	}

	// If our saved cursor has fallen behind the pruned search_outbox floor, reset
	// the local Tantivy index and trigger a clean full rebuild so a lagging node
	// never misses pruned outbox entries.
	if initialized && !curCursor.IsZero() {
		if pruner, ok := sy.store.(SearchOutboxPruner); ok {
			floor, floorErr := pruner.SearchOutboxFloor(ctx)
			if floorErr != nil {
				sy.logger.Warn("tantivy search_outbox floor check failed", "err", floorErr)
			} else if !floor.IsZero() && cursorBehind(curCursor, floor) {
				sy.logger.Warn(
					"tantivy cursor behind pruned search_outbox floor; triggering full rebuild",
					"cursor", curCursor.String(),
					"floor", floor.String(),
				)
				if err := sy.engine.Reset(ctx); err != nil {
					return applied, err
				}
				initialized = false
				curCursor = SearchOutboxCursor{}
				sy.mu.Lock()
				sy.lastCursor = SearchOutboxCursor{}
				sy.initialized = false
				sy.mu.Unlock()
				sy.persistCursor(SearchOutboxCursor{})
			}
		}
	}

	dirty := false
	needsLongCommit := false

	// Cold build: snapshot the safe MVCC watermark FIRST, then stream active catalog_items.
	if !initialized {
		watermark, err := sy.store.SafeSearchOutboxWatermark(ctx)
		if err != nil {
			return applied, err
		}
		activeLibs, err := sy.store.ListActiveSearchLibraryIDs(ctx)
		if err != nil {
			return applied, err
		}

		var afterItemID int64
		for {
			docs, maxItemID, err := sy.store.FetchSearchDocsPage(ctx, 0, afterItemID, sy.batchSize)
			if err != nil {
				return applied, err
			}
			if len(docs) == 0 {
				break
			}
			if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
				return applied, err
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
			if err := sy.commitWithTimeout(ctx, coldRebuildCommitTimeout); err != nil {
				return applied, err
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
		sy.knownLibs = make(map[int64]struct{}, len(activeLibs))
		for _, id := range activeLibs {
			sy.knownLibs[id] = struct{}{}
		}
		sy.mu.Unlock()
		sy.persistCursor(curCursor)
	}

	// Delete explicitly notified libraries (do NOT clear sy.deletedLibs until Commit succeeds!).
	sort.Slice(delLibs, func(i, j int) bool { return delLibs[i] < delLibs[j] })
	for _, libID := range delLibs {
		if err := sy.engine.DeleteLibrary(ctx, libID, false); err != nil {
			return applied, err
		}
		dirty = true
	}

	// Verify active libraries against PG on TopicEpochReset (prevents ghost libraries).
	var verifiedActiveLibs []int64
	if verifyLibs {
		activeLibs, err := sy.store.ListActiveSearchLibraryIDs(ctx)
		if err != nil {
			return applied, err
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
			if err := sy.engine.DeleteLibrary(ctx, ghostID, false); err != nil {
				return applied, err
			}
			dirty = true
		}
	}

	// Incremental drain of search_outbox strictly behind pg_snapshot_xmin().
	for {
		entries, maxCursor, err := sy.store.FetchSearchOutboxAfterCursor(ctx, curCursor, sy.batchSize)
		if err != nil {
			return applied, err
		}
		if len(entries) == 0 {
			break
		}

		batchDirty, batchLongCommit, err := sy.applyOutboxBatch(ctx, entries)
		if err != nil {
			return applied, err
		}
		if batchDirty {
			dirty = true
		}
		if batchLongCommit {
			needsLongCommit = true
		}
		applied += len(entries)
		curCursor = maxCursor
		if len(entries) < sy.batchSize {
			break
		}
	}

	if dirty {
		var commitErr error
		if needsLongCommit {
			commitErr = sy.commitWithTimeout(ctx, coldRebuildCommitTimeout)
		} else {
			commitErr = sy.engine.Commit(ctx)
		}
		if commitErr != nil {
			return applied, commitErr
		}
	}

	sy.mu.Lock()
	sy.lastCursor = curCursor
	sy.initialized = true
	sy.restarted = false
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

	sy.persistCursor(curCursor)
	sy.engine.SetReady(true)
	return applied, nil
}

func (sy *SearchSyncer) applyOutboxBatch(ctx context.Context, entries []SearchOutboxEntry) (dirty bool, longCommit bool, err error) {
	pendingItems := make(map[int64]int16)

	flushItems := func() error {
		if len(pendingItems) == 0 {
			return nil
		}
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
			sort.Slice(upsertIDs, func(i, j int) bool { return upsertIDs[i] < upsertIDs[j] })
			docs, missingIDs, err := sy.store.FetchSearchDocsByItemIDs(ctx, upsertIDs)
			if err != nil {
				return err
			}
			if len(missingIDs) > 0 {
				deleteIDs = append(deleteIDs, missingIDs...)
			}
			if len(docs) > 0 {
				if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
					return err
				}
				for i := range docs {
					sy.recordKnownLibs(docs[i].LibraryID)
				}
				dirty = true
			}
		}
		if len(deleteIDs) > 0 {
			sort.Slice(deleteIDs, func(i, j int) bool { return deleteIDs[i] < deleteIDs[j] })
			if err := sy.engine.DeleteItems(ctx, deleteIDs, false); err != nil {
				return err
			}
			dirty = true
		}
		return nil
	}

	for _, e := range entries {
		switch e.Op {
		case SearchOutboxOpUpsertItem, SearchOutboxOpDeleteItem:
			for _, id := range e.ItemIDs {
				if id > 0 {
					pendingItems[id] = e.Op
				}
			}
		case SearchOutboxOpDeleteLibrary:
			if err := flushItems(); err != nil {
				return dirty, longCommit, err
			}
			if e.LibraryID > 0 {
				if err := sy.engine.DeleteLibrary(ctx, e.LibraryID, false); err != nil {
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
				if err := sy.engine.DeleteLibrary(ctx, e.LibraryID, false); err != nil {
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
					if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
						return dirty, longCommit, err
					}
					sy.recordKnownLibs(e.LibraryID)
					afterID = maxID
					if len(docs) < sy.batchSize {
						break
					}
				}
			}
		}
	}

	if err := flushItems(); err != nil {
		return dirty, longCommit, err
	}
	return dirty, longCommit, nil
}

// FullRebuild wipes Tantivy and rebuilds cleanly from a fresh MVCC watermark.
func (sy *SearchSyncer) FullRebuild(ctx context.Context) (int, error) {
	sy.syncMu.Lock()
	if err := sy.engine.Reset(ctx); err != nil {
		sy.syncMu.Unlock()
		return 0, err
	}
	sy.mu.Lock()
	sy.lastCursor = SearchOutboxCursor{}
	sy.initialized = false
	sy.mu.Unlock()
	sy.persistCursor(SearchOutboxCursor{})
	sy.syncMu.Unlock()

	return sy.CatchUp(ctx)
}

func (sy *SearchSyncer) signalImmediateWake() {
	select {
	case sy.immediateWakeCh <- struct{}{}:
	default:
	}
}

// Start resumes from the persisted outbox cursor, subscribes to TopicCatalogDelta
// and TopicEpochReset for low-latency wakeups and ghost-library reconciliation,
// hooks subprocess restart notifications, and polls as a safety net.
func (sy *SearchSyncer) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	sy.cancel = cancel

	if ra, ok := sy.engine.(restartAwareSearchEngine); ok {
		ra.SetOnRestart(func() {
			sy.mu.Lock()
			sy.restarted = true
			sy.verifyLibs = true
			sy.mu.Unlock()
			sy.signalImmediateWake()
		})
	}

	if sy.eventBus != nil {
		sy.unsubDelta = sy.eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
			var payload struct {
				LibraryID int64 `json:"library_id"`
				Deleted   bool  `json:"deleted"`
				AssetOnly bool  `json:"asset_only"`
			}
			if len(ev.Payload) > 0 {
				_ = json.Unmarshal(ev.Payload, &payload)
			}
			if payload.Deleted && payload.LibraryID > 0 {
				sy.mu.Lock()
				sy.deletedLibs[payload.LibraryID] = struct{}{}
				sy.mu.Unlock()
			}
			select {
			case sy.wakeCh <- struct{}{}:
			default:
			}
		})
		sy.unsubEpoch = sy.eventBus.Subscribe(bus.TopicEpochReset, func(_ context.Context, _ bus.Event) {
			sy.mu.Lock()
			sy.verifyLibs = true
			sy.mu.Unlock()
			sy.signalImmediateWake()
		})
	}

	sy.wg.Add(1)
	go func() {
		defer sy.wg.Done()
		resumed, hasPersisted := sy.loadPersistedCursor(ctx)
		sy.mu.Lock()
		sy.lastCursor = resumed
		sy.initialized = hasPersisted
		if hasPersisted {
			sy.verifyLibs = true
		}
		sy.mu.Unlock()

		if n, err := sy.CatchUp(ctx); err != nil {
			if ctx.Err() == nil {
				sy.logger.Warn("tantivy initial catch-up failed; staying on PG fallback", "err", err)
			}
		} else {
			cur := sy.LastCursor()
			sy.logger.Info("tantivy search index ready", "applied", n, "last_txid", cur.TxID, "last_seq", cur.Seq)
		}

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
			case <-sy.immediateWakeCh:
				if _, err := sy.CatchUp(ctx); err != nil && ctx.Err() == nil {
					sy.logger.Warn("tantivy immediate catch-up failed", "err", err)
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
				if _, err := sy.CatchUp(ctx); err != nil && ctx.Err() == nil {
					sy.logger.Warn("tantivy delta catch-up failed", "err", err)
				}
			case <-pollTicker.C:
				if _, err := sy.CatchUp(ctx); err != nil && ctx.Err() == nil {
					sy.logger.Warn("tantivy safety cursor poll failed", "err", err)
				}
			case <-pruneCh:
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
}

// Close stops background syncing and unsubscribes from the event bus.
func (sy *SearchSyncer) Close() {
	if sy == nil {
		return
	}
	if ra, ok := sy.engine.(restartAwareSearchEngine); ok {
		ra.SetOnRestart(nil)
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
