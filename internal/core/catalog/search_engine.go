package catalog

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
)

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

// SearchStore extends Repository with monotonic search_seq delta export,
// zero-catalog-JOIN user state overlay, and sparse watched/favorite ID sets.
type SearchStore interface {
	FetchSearchDeltaAfterSeq(ctx context.Context, afterSeq int64, limit int) (docs []search.Document, deletedIDs []int64, maxSeq int64, totalRows int, err error)
	LoadUserStatesForSummaries(ctx context.Context, userID int64, items []ItemSummary) error
	FetchUserWatchedItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
	FetchUserFavoriteItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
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
// PostgreSQL 17 using the monotonic catalog_items.search_seq cursor persisted
// on disk (<IndexDir>/sync.seq). Cold starts catch up from seq 0; restarts
// resume in milliseconds; periodic full rebuilds are eliminated completely.
type SearchSyncer struct {
	store    SearchStore
	engine   SearchEngine
	eventBus bus.Bus
	logger   *slog.Logger

	debounce     time.Duration
	batchSize    int
	pollInterval time.Duration

	mu          sync.Mutex
	lastSeq     int64
	deletedLibs map[int64]struct{}
	wakeCh      chan struct{}

	cancel context.CancelFunc
	unsub  func()
	wg     sync.WaitGroup
}

// SearchSyncerConfig configures SearchSyncer debounce, batch size, and fallback cursor poll.
type SearchSyncerConfig struct {
	Debounce     time.Duration
	BatchSize    int
	PollInterval time.Duration
	Logger       *slog.Logger
}

// NewSearchSyncer constructs a cursor-based SearchSyncer.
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &SearchSyncer{
		store:        store,
		engine:       engine,
		eventBus:     eventBus,
		logger:       logger,
		debounce:     cfg.Debounce,
		batchSize:    cfg.BatchSize,
		pollInterval: cfg.PollInterval,
		deletedLibs:  make(map[int64]struct{}),
		wakeCh:       make(chan struct{}, 1),
	}
}

func (sy *SearchSyncer) seqFilePath() string {
	dir := strings.TrimSpace(sy.engine.IndexDir())
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sync.seq")
}

func (sy *SearchSyncer) loadPersistedSeq(ctx context.Context) int64 {
	path := sy.seqFilePath()
	if path == "" {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	// If the local index was wiped/recreated (e.g. schema upgrade), reset cursor to 0.
	if st, err := sy.engine.Stats(ctx); err == nil && st.DocCount == 0 {
		return 0
	}
	return v
}

func (sy *SearchSyncer) persistSeq(seq int64) {
	path := sy.seqFilePath()
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(seq, 10)+"\n"), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// LastSeq returns the highest search_seq committed into Tantivy.
func (sy *SearchSyncer) LastSeq() int64 {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.lastSeq
}

// CatchUp incrementally applies all PostgreSQL changes with search_seq > lastSeq,
// commits once, persists the new cursor, and marks the engine ready.
func (sy *SearchSyncer) CatchUp(ctx context.Context) (applied int, err error) {
	sy.mu.Lock()
	delLibs := make([]int64, 0, len(sy.deletedLibs))
	for id := range sy.deletedLibs {
		delLibs = append(delLibs, id)
	}
	clear(sy.deletedLibs)
	curSeq := sy.lastSeq
	sy.mu.Unlock()

	dirty := false
	for _, libID := range delLibs {
		if err := sy.engine.DeleteLibrary(ctx, libID, false); err != nil {
			return applied, err
		}
		dirty = true
	}

	for {
		docs, deletedIDs, maxSeq, totalRows, err := sy.store.FetchSearchDeltaAfterSeq(ctx, curSeq, sy.batchSize)
		if err != nil {
			return applied, err
		}
		if totalRows == 0 {
			break
		}
		if len(deletedIDs) > 0 {
			if err := sy.engine.DeleteItems(ctx, deletedIDs, false); err != nil {
				return applied, err
			}
			dirty = true
		}
		if len(docs) > 0 {
			if err := sy.engine.UpsertBatch(ctx, docs, false); err != nil {
				return applied, err
			}
			dirty = true
		}
		applied += totalRows
		curSeq = maxSeq
		if totalRows < sy.batchSize {
			break
		}
	}

	if dirty {
		if err := sy.engine.Commit(ctx); err != nil {
			return applied, err
		}
	}

	sy.mu.Lock()
	sy.lastSeq = curSeq
	sy.mu.Unlock()
	sy.persistSeq(curSeq)
	sy.engine.SetReady(true)
	return applied, nil
}

// FullRebuild wipes Tantivy and rebuilds cleanly from search_seq = 0.
func (sy *SearchSyncer) FullRebuild(ctx context.Context) (int, error) {
	if err := sy.engine.Reset(ctx); err != nil {
		return 0, err
	}
	sy.mu.Lock()
	sy.lastSeq = 0
	sy.mu.Unlock()
	sy.persistSeq(0)
	return sy.CatchUp(ctx)
}

// Start resumes from the persisted search_seq cursor, subscribes to TopicCatalogDelta
// for low-latency wakeups, and polls the lightweight O(1) cursor index as a safety net.
func (sy *SearchSyncer) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	sy.cancel = cancel

	if sy.eventBus != nil {
		sy.unsub = sy.eventBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
			var payload struct {
				LibraryID int64 `json:"library_id"`
				Deleted   bool  `json:"deleted"`
				AssetOnly bool  `json:"asset_only"`
			}
			if len(ev.Payload) > 0 {
				_ = json.Unmarshal(ev.Payload, &payload)
			}
			if payload.AssetOnly {
				return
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
	}

	sy.wg.Add(1)
	go func() {
		defer sy.wg.Done()
		resumed := sy.loadPersistedSeq(ctx)
		sy.mu.Lock()
		sy.lastSeq = resumed
		sy.mu.Unlock()

		if n, err := sy.CatchUp(ctx); err != nil {
			if ctx.Err() == nil {
				sy.logger.Warn("tantivy initial catch-up failed; staying on PG fallback", "err", err)
			}
		} else {
			sy.logger.Info("tantivy search index ready", "applied", n, "last_seq", sy.LastSeq())
		}

		pollTicker := time.NewTicker(sy.pollInterval)
		defer pollTicker.Stop()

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
				if _, err := sy.CatchUp(ctx); err != nil && ctx.Err() == nil {
					sy.logger.Warn("tantivy delta catch-up failed", "err", err)
				}
			case <-pollTicker.C:
				if _, err := sy.CatchUp(ctx); err != nil && ctx.Err() == nil {
					sy.logger.Warn("tantivy safety cursor poll failed", "err", err)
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
	if sy.unsub != nil {
		sy.unsub()
	}
	if sy.cancel != nil {
		sy.cancel()
	}
	sy.wg.Wait()
}
