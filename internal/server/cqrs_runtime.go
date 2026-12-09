package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/cachebus"
	"github.com/moooyo/goby/internal/catalogindex"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/library"
)

const (
	cqrsDefaultRefreshDebounce = 150 * time.Millisecond
	cqrsDefaultPublishTimeout  = 2 * time.Second
	cqrsDefaultWarmupTimeout   = 60 * time.Second
	cqrsPublishQueueCapacity   = 64
)

type cqrsPublishTask struct {
	msg database.InvalidationMessage
}

// cqrsRuntimeStats summarizes CQRS read-model readiness, fast-path hit ratio,
// and PostgreSQL LISTEN/NOTIFY invalidation counters.
type cqrsRuntimeStats struct {
	Ready           bool
	Hits            uint64
	Fallbacks       uint64
	NotifyReceived  uint64
	NotifyPublished uint64
	NotifyErrors    uint64
	Rebuilds        uint64
	DocCount        int
	TrigramCount    int
	TrackedUsers    int
	CatalogEpoch    uint64
}

type cqrsRuntimeOptions struct {
	versionBus      *cachebus.VersionBus
	refreshDebounce time.Duration
	disableDebounce bool
	loadCatalogFn   func(context.Context) ([]catalogindex.ItemRecord, uint64, bool, error)
	publishFn       func(context.Context, database.InvalidationMessage) error
}

// cqrsRuntime owns the in-memory CQRS catalog read-model engine and bridges it
// with PostgreSQL LISTEN/NOTIFY cache invalidation across replicas.
type cqrsRuntime struct {
	engine     *catalogindex.Engine
	db         *pgxpool.Pool
	catalog    *library.Store
	versionBus *cachebus.VersionBus
	log        *slog.Logger

	publisher  *database.NotifyPublisher
	subscriber *database.NotifySubscriber
	origin     string

	ready          atomic.Bool
	hasCollections atomic.Bool

	hits            atomic.Uint64
	fallbacks       atomic.Uint64
	notifyReceived  atomic.Uint64
	notifyPublished atomic.Uint64
	notifyErrors    atomic.Uint64
	rebuilds        atomic.Uint64

	refreshDebounce time.Duration
	loadCatalogFn   func(context.Context) ([]catalogindex.ItemRecord, uint64, bool, error)
	publishFn       func(context.Context, database.InvalidationMessage) error

	refreshCh chan struct{}
	publishCh chan cqrsPublishTask

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	closeOnce sync.Once
	closed    atomic.Bool
}

func newCQRSOriginID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "goby-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("goby-%d-%d", os.Getpid(), time.Now().UnixNano())
}

func newCQRSRuntime(ctx context.Context, db *pgxpool.Pool, catalog *library.Store, logger *slog.Logger) *cqrsRuntime {
	return newCQRSRuntimeWithOptions(ctx, db, catalog, logger, cqrsRuntimeOptions{})
}

func newCQRSRuntimeWithOptions(_ context.Context, db *pgxpool.Pool, catalog *library.Store, logger *slog.Logger, opts cqrsRuntimeOptions) *cqrsRuntime {
	runCtx, cancel := context.WithCancel(context.Background())

	versionBus := opts.versionBus
	if versionBus == nil && catalog != nil {
		versionBus = catalog.VersionBus()
	}

	debounce := opts.refreshDebounce
	if debounce <= 0 && !opts.disableDebounce {
		debounce = cqrsDefaultRefreshDebounce
	}

	origin := newCQRSOriginID()
	rt := &cqrsRuntime{
		engine:          catalogindex.NewEngineWithOptions(catalogindex.Options{}),
		db:              db,
		catalog:         catalog,
		versionBus:      versionBus,
		log:             logger,
		origin:          origin,
		refreshDebounce: debounce,
		loadCatalogFn:   opts.loadCatalogFn,
		publishFn:       opts.publishFn,
		refreshCh:       make(chan struct{}, 1),
		publishCh:       make(chan cqrsPublishTask, cqrsPublishQueueCapacity),
		ctx:             runCtx,
		cancel:          cancel,
	}

	if db != nil {
		rt.publisher = database.NewNotifyPublisher(db, origin)
		if rt.publishFn == nil {
			rt.publishFn = rt.publisher.Publish
		}
		if rt.loadCatalogFn == nil {
			rt.loadCatalogFn = rt.loadCatalogFromDB
		}

		sub, err := database.NewNotifySubscriber(
			db,
			origin,
			rt.handleInvalidation,
			database.WithNotifyErrorHandler(func(err error) {
				if rt.ctx.Err() != nil {
					return
				}
				rt.notifyErrors.Add(1)
				if rt.log != nil {
					rt.log.Warn("cqrs notify subscriber error", "error", err)
				}
			}),
		)
		if err != nil {
			if rt.log != nil {
				rt.log.Warn("cqrs notify subscriber unavailable; continuing in single-node mode", "error", err)
			}
		} else {
			rt.subscriber = sub
			sub.Start(rt.ctx)
		}
	}

	rt.wg.Add(2)
	go rt.refreshLoop()
	go rt.publishLoop()

	// Asynchronous non-blocking initial warm-up when backed by PostgreSQL.
	// Startup must never fail or block if warm-up is slow or the DB is minimal.
	if db != nil && rt.loadCatalogFn != nil {
		rt.wg.Add(1)
		go func() {
			defer rt.wg.Done()
			warmCtx, warmCancel := context.WithTimeout(rt.ctx, cqrsDefaultWarmupTimeout)
			defer warmCancel()
			if err := rt.refreshOnce(warmCtx); err != nil {
				if rt.ctx.Err() == nil && rt.log != nil {
					rt.log.Warn("cqrs initial catalog warm-up failed; requests will fall back to database", "error", err)
				}
			}
		}()
	}

	return rt
}

// Ready reports whether the CQRS read-model snapshot has been populated and
// the runtime has not been closed.
func (r *cqrsRuntime) Ready() bool {
	return r != nil && !r.closed.Load() && r.ready.Load()
}

// Rebuild atomically replaces the in-memory catalog projection and marks the
// runtime ready for fast-path queries.
func (r *cqrsRuntime) Rebuild(items []catalogindex.ItemRecord, epoch uint64) {
	if r == nil || r.closed.Load() {
		return
	}
	r.engine.Rebuild(items, epoch)
	r.rebuilds.Add(1)
	r.ready.Store(true)
}

func (r *cqrsRuntime) recordHit() {
	if r != nil {
		r.hits.Add(1)
	}
}

func (r *cqrsRuntime) recordFallback() {
	if r != nil {
		r.fallbacks.Add(1)
	}
}

// ScheduleRefresh requests a coalesced background rebuild of the CQRS snapshot.
func (r *cqrsRuntime) ScheduleRefresh() {
	if r == nil || r.closed.Load() {
		return
	}
	select {
	case r.refreshCh <- struct{}{}:
	default:
	}
}

// handleInvalidation routes an incoming distributed invalidation message to
// the local VersionBus and CQRS projection engine.
func (r *cqrsRuntime) handleInvalidation(msg database.InvalidationMessage) {
	if r == nil || r.closed.Load() {
		return
	}
	r.notifyReceived.Add(1)

	if r.versionBus != nil {
		database.DispatchToVersionBus(msg, r.versionBus)
	}

	switch msg.Kind {
	case database.InvalidationKindCatalogEpoch, database.InvalidationKindFullResync, database.InvalidationKindSettings:
		r.ScheduleRefresh()
	case database.InvalidationKindItemDeleted:
		if len(msg.ItemIDs) > 0 {
			r.engine.ApplyCatalogDelta(catalogindex.CatalogDelta{
				Deletes: msg.ItemIDs,
				Epoch:   msg.Epoch,
			})
		}
		r.ScheduleRefresh()
	case database.InvalidationKindUserData, database.InvalidationKindPolicyChange:
		if msg.UserID != "" {
			r.engine.EvictUser(msg.UserID)
		}
	}
}

// PublishCatalogChange triggers a local coalesced refresh and broadcasts a
// catalog_epoch invalidation event to sibling replicas within a bounded timeout.
func (r *cqrsRuntime) PublishCatalogChange(ctx context.Context) {
	if r == nil || r.closed.Load() {
		return
	}
	r.ScheduleRefresh()
	r.publishMessage(ctx, database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  r.origin,
		Kind:    database.InvalidationKindCatalogEpoch,
		Epoch:   r.engine.Stats().CatalogEpoch,
	})
}

// PublishUserDataChange evicts userID's cached projection locally and
// broadcasts a user_data invalidation event to sibling replicas within a bounded timeout.
func (r *cqrsRuntime) PublishUserDataChange(ctx context.Context, userID string) {
	if r == nil || r.closed.Load() || userID == "" {
		return
	}
	r.engine.EvictUser(userID)
	r.publishMessage(ctx, database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  r.origin,
		Kind:    database.InvalidationKindUserData,
		UserID:  userID,
	})
}

// enqueueLocalCatalogChange is the non-blocking callback hooked into libraryNotifier.
func (r *cqrsRuntime) enqueueLocalCatalogChange() {
	if r == nil || r.closed.Load() {
		return
	}
	r.ScheduleRefresh()
	r.enqueuePublish(database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  r.origin,
		Kind:    database.InvalidationKindCatalogEpoch,
		Epoch:   r.engine.Stats().CatalogEpoch,
	})
}

// enqueueLocalUserDataChange is the non-blocking callback hooked into userDataNotifier.
func (r *cqrsRuntime) enqueueLocalUserDataChange(userID string) {
	if r == nil || r.closed.Load() || userID == "" {
		return
	}
	r.engine.EvictUser(userID)
	r.enqueuePublish(database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  r.origin,
		Kind:    database.InvalidationKindUserData,
		UserID:  userID,
	})
}

func (r *cqrsRuntime) enqueuePublish(msg database.InvalidationMessage) {
	if r == nil || r.publishFn == nil || r.closed.Load() {
		return
	}
	select {
	case r.publishCh <- cqrsPublishTask{msg: msg}:
	default:
	}
}

func (r *cqrsRuntime) publishMessage(ctx context.Context, msg database.InvalidationMessage) {
	if r == nil || r.publishFn == nil || r.closed.Load() {
		return
	}
	if ctx == nil {
		ctx = r.ctx
	}
	pubCtx, cancel := context.WithTimeout(ctx, cqrsDefaultPublishTimeout)
	defer cancel()
	if err := r.publishFn(pubCtx, msg); err != nil {
		r.notifyErrors.Add(1)
		if r.ctx.Err() == nil && r.log != nil {
			r.log.Warn("cqrs notify publish failed", "kind", string(msg.Kind), "error", err)
		}
		return
	}
	r.notifyPublished.Add(1)
}

func (r *cqrsRuntime) publishLoop() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case task := <-r.publishCh:
			r.publishMessage(r.ctx, task.msg)
		}
	}
}

func (r *cqrsRuntime) refreshLoop() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.refreshCh:
		}

		if r.refreshDebounce > 0 {
			timer := time.NewTimer(r.refreshDebounce)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}

		// Drain any coalesced signal queued during the debounce window.
		select {
		case <-r.refreshCh:
		default:
		}

		if r.ctx.Err() != nil {
			return
		}
		refCtx, cancel := context.WithTimeout(r.ctx, cqrsDefaultWarmupTimeout)
		err := r.refreshOnce(refCtx)
		cancel()
		if err != nil && r.ctx.Err() == nil && r.log != nil {
			r.log.Warn("cqrs catalog refresh failed", "error", err)
		}
	}
}

func (r *cqrsRuntime) refreshOnce(ctx context.Context) error {
	if r == nil || r.loadCatalogFn == nil || r.closed.Load() {
		return nil
	}
	records, epoch, hasCols, err := r.loadCatalogFn(ctx)
	if err != nil {
		return err
	}
	if r.closed.Load() {
		return nil
	}
	r.hasCollections.Store(hasCols)
	r.Rebuild(records, epoch)
	return nil
}

// loadCatalogFromDB reads a compact flat projection of ordinary catalog items
// from PostgreSQL along with the current catalog invalidation epoch.
func (r *cqrsRuntime) loadCatalogFromDB(ctx context.Context) ([]catalogindex.ItemRecord, uint64, bool, error) {
	if r.db == nil {
		return nil, 0, false, database.ErrNotifyUnavailable
	}

	var epochRaw int64
	var hasCols bool
	const metaSQL = `SELECT
		COALESCE((SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq), 0)::bigint,
		EXISTS (SELECT 1 FROM media_collections LIMIT 1)`
	if err := r.db.QueryRow(ctx, metaSQL).Scan(&epochRaw, &hasCols); err != nil {
		return nil, 0, false, fmt.Errorf("read catalog epoch: %w", err)
	}
	var epoch uint64
	if epochRaw > 0 {
		epoch = uint64(epochRaw)
	}

	metaExpr := `COALESCE(NULLIF(ms.effective, 'null'::jsonb), NULLIF(i.local_metadata, 'null'::jsonb))`
	itemsSQL := `SELECT
		i.id,
		i.library_id,
		COALESCE(i.parent_id, ''),
		i.type,
		i.name,
		i.sort_name,
		i.is_folder,
		i.index_number,
		i.parent_index_number,
		EXTRACT(EPOCH FROM i.created_at)::bigint,
		COALESCE(` + metaExpr + `->>'OriginalTitle', ''),
		CASE
			WHEN jsonb_typeof(` + metaExpr + `->'ProductionYear') = 'number'
				AND (` + metaExpr + `->>'ProductionYear')::numeric BETWEEN 1 AND 9999
				THEN trunc((` + metaExpr + `->>'ProductionYear')::numeric)::integer
			ELSE 0
		END,
		CASE
			WHEN jsonb_typeof(i.media->'DurationTicks') = 'number'
				AND (i.media->>'DurationTicks')::numeric BETWEEN 0 AND 9223372036854775807
				THEN trunc((i.media->>'DurationTicks')::numeric)::bigint
			ELSE 0
		END,
		CASE
			WHEN jsonb_typeof(` + metaExpr + `->'Genres') = 'array'
				THEN ARRAY(SELECT jsonb_array_elements_text(` + metaExpr + `->'Genres'))
			ELSE '{}'::text[]
		END
	FROM items i
	LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
	WHERE ` + database.CatalogOrdinaryItemSQL("i") + `
		AND i.type NOT IN ('CollectionFolder', 'Playlist', 'BoxSet')`

	rows, err := r.db.Query(ctx, itemsSQL)
	if err != nil {
		return nil, 0, false, fmt.Errorf("query catalog projection: %w", err)
	}
	defer rows.Close()

	records := make([]catalogindex.ItemRecord, 0, 256)
	for rows.Next() {
		var rec catalogindex.ItemRecord
		if err := rows.Scan(
			&rec.ID,
			&rec.LibraryID,
			&rec.ParentID,
			&rec.Type,
			&rec.Name,
			&rec.SortName,
			&rec.IsFolder,
			&rec.EpisodeNumber,
			&rec.SeasonNumber,
			&rec.CreatedAtUnix,
			&rec.OriginalTitle,
			&rec.PremiereYear,
			&rec.RunTimeTicks,
			&rec.Genres,
		); err != nil {
			return nil, 0, false, fmt.Errorf("scan catalog projection row: %w", err)
		}
		rec.Playable = isCQRSPlayableItem(rec.Type, rec.IsFolder)
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, fmt.Errorf("iterate catalog projection rows: %w", err)
	}

	resolveCQRSTVParents(records)
	return records, epoch, hasCols, nil
}

func isCQRSPlayableItem(itemType string, isFolder bool) bool {
	if isFolder {
		return false
	}
	switch itemType {
	case "Movie", "Episode", "Audio", "Video", "MusicVideo", "Trailer":
		return true
	default:
		return false
	}
}

// resolveCQRSTVParents populates SeriesID and SeasonID across flat catalog
// records using at most two parent hops in the same library, matching
// library's itemTVParentsColumn semantics without a SQL self-join.
func resolveCQRSTVParents(records []catalogindex.ItemRecord) {
	if len(records) == 0 {
		return
	}
	idxByID := make(map[string]int, len(records))
	for i := range records {
		if records[i].ID != "" {
			idxByID[records[i].ID] = i
		}
	}
	for i := range records {
		rec := &records[i]
		if rec.ParentID == "" || rec.ParentID == rec.ID {
			continue
		}
		pIdx, ok := idxByID[rec.ParentID]
		if !ok {
			continue
		}
		parent := &records[pIdx]
		if !parent.IsFolder || parent.LibraryID != rec.LibraryID {
			continue
		}
		switch {
		case rec.Type == "Season" && rec.IsFolder:
			if parent.Type == "Series" {
				rec.SeriesID = parent.ID
			}
		case rec.Type == "Episode" && !rec.IsFolder:
			if parent.Type == "Series" {
				rec.SeriesID = parent.ID
			} else if parent.Type == "Season" {
				rec.SeasonID = parent.ID
				if parent.ParentID != "" && parent.ParentID != parent.ID && parent.ParentID != rec.ID {
					if gpIdx, ok := idxByID[parent.ParentID]; ok {
						gp := &records[gpIdx]
						if gp.IsFolder && gp.Type == "Series" && gp.LibraryID == rec.LibraryID {
							rec.SeriesID = gp.ID
						}
					}
				}
			}
		}
	}
}

// Stats returns a point-in-time snapshot of CQRS runtime and index counters.
func (r *cqrsRuntime) Stats() cqrsRuntimeStats {
	if r == nil {
		return cqrsRuntimeStats{}
	}
	es := r.engine.Stats()
	return cqrsRuntimeStats{
		Ready:           r.Ready(),
		Hits:            r.hits.Load(),
		Fallbacks:       r.fallbacks.Load(),
		NotifyReceived:  r.notifyReceived.Load(),
		NotifyPublished: r.notifyPublished.Load(),
		NotifyErrors:    r.notifyErrors.Load(),
		Rebuilds:        r.rebuilds.Load(),
		DocCount:        es.DocCount,
		TrigramCount:    es.TrigramCount,
		TrackedUsers:    es.TrackedUsers,
		CatalogEpoch:    es.CatalogEpoch,
	}
}

// Close cancels background goroutines, stops the PostgreSQL LISTEN subscriber,
// and waits for all background work to finish with zero goroutine leaks.
func (r *cqrsRuntime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.closed.Store(true)
		r.ready.Store(false)
		r.cancel()
		if r.subscriber != nil {
			_ = r.subscriber.Close()
		}
	})
	if ctx == nil || ctx.Done() == nil {
		r.wg.Wait()
		return nil
	}
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cqrsStatus returns the server's current CQRS runtime statistics snapshot.
func (s *Server) cqrsStatus() cqrsRuntimeStats {
	if s == nil || s.cqrs == nil {
		return cqrsRuntimeStats{}
	}
	return s.cqrs.Stats()
}
