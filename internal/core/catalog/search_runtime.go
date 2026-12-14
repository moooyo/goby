package catalog

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
)

const defaultSearchStartTimeout = 15 * time.Second

// SearchRuntimeConfig configures the unified catalog outbox projector and
// embedded node-local Tantivy search & multi-facet engine.
type SearchRuntimeConfig struct {
	NodeID              string
	DisableSearchClient bool // test-only: run cache/WS outbox projector without spawning goby-search
	BinPath             string
	IndexDir            string
	BlobDir             string
	SearchStore         SearchStore
	CatalogRepo         Repository
	EventBus            bus.Bus
	Catalog             *Service
	OnProjection        func(context.Context, CatalogProjectionBatch)
	OnCacheInvalidation func(context.Context, CatalogProjectionBatch)
	Logger              *slog.Logger
}

// SearchRuntime owns the unified search_outbox projector, optional Tantivy
// search client, and restart counter. A nil *SearchRuntime is safe to Start
// and Close as a no-op.
type SearchRuntime struct {
	Client   *search.Client
	Syncer   *SearchSyncer
	Restarts *atomic.Int64
	store    SearchStore
	catalog  *Service
	nodeID   string
	logger   *slog.Logger
}

type restartCountingSearchEngine struct {
	*search.Client
	restarts *atomic.Int64
}

func (e *restartCountingSearchEngine) SetOnRestart(fn func()) {
	e.Client.SetOnRestart(func() {
		if e.restarts != nil {
			e.restarts.Add(1)
		}
		if fn != nil {
			fn()
		}
	})
}

// NewSearchRuntime initializes the unified search_outbox projector whenever a
// SearchStore is available and attaches the embedded Tantivy search client
// unless DisableSearchClient is set (tests only).
func NewSearchRuntime(cfg SearchRuntimeConfig) *SearchRuntime {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	rt := &SearchRuntime{
		Restarts: &atomic.Int64{},
		catalog:  cfg.Catalog,
		nodeID:   cfg.NodeID,
		logger:   logger,
	}
	searchStore := cfg.SearchStore
	if searchStore == nil {
		searchStore, _ = cfg.CatalogRepo.(SearchStore)
	}
	if searchStore == nil {
		return rt
	}
	rt.store = searchStore

	var engine SearchEngine
	if !cfg.DisableSearchClient {
		indexDir := strings.TrimSpace(cfg.IndexDir)
		if indexDir == "" && strings.TrimSpace(cfg.BlobDir) != "" {
			indexDir = filepath.Join(filepath.Dir(cfg.BlobDir), "search-index")
		}
		client := search.NewClient(search.Config{
			BinPath:  cfg.BinPath,
			IndexDir: indexDir,
			OnRestart: func() {
				rt.Restarts.Add(1)
			},
			Logger: logger,
		})
		if cfg.Catalog != nil {
			cfg.Catalog.SetSearchEngine(client)
		}
		rt.Client = client
		engine = &restartCountingSearchEngine{Client: client, restarts: rt.Restarts}
	}

	rt.Syncer = NewSearchSyncer(
		searchStore,
		engine,
		cfg.EventBus,
		SearchSyncerConfig{
			OnProjection:        cfg.OnProjection,
			OnCacheInvalidation: cfg.OnCacheInvalidation,
			Logger:              logger,
		},
	)
	return rt
}

// HasProjector reports whether the unified PostgreSQL search_outbox projector
// is active for this node.
func (r *SearchRuntime) HasProjector() bool {
	return r != nil && r.Syncer != nil
}

// SetOnProjection attaches the post-commit local cache & WebSocket projection
// callback before Start.
func (r *SearchRuntime) SetOnProjection(fn func(context.Context, CatalogProjectionBatch)) {
	if r != nil && r.Syncer != nil {
		r.Syncer.SetOnProjection(fn)
	}
}

// SetOnCacheInvalidation attaches a dedicated cache/media invalidation hook
// that runs independently of Tantivy commit latency or failures.
func (r *SearchRuntime) SetOnCacheInvalidation(fn func(context.Context, CatalogProjectionBatch)) {
	if r != nil && r.Syncer != nil {
		r.Syncer.SetOnCacheInvalidation(fn)
	}
}

// Status returns independent invalidation age, search visibility lag, dataset
// generation, and rebuild/degraded state for this node's search projector.
func (r *SearchRuntime) Status() SearchSyncerStatus {
	if r == nil || r.Syncer == nil {
		return SearchSyncerStatus{}
	}
	return r.Syncer.Status()
}

// CaptureInitialWatermark snapshots the safe MVCC search_outbox watermark
// before the node loads its initial catalog snapshot (RefreshAll) so cache-only
// projectors never miss concurrent mutations committed during startup.
func (r *SearchRuntime) CaptureInitialWatermark(ctx context.Context) error {
	if r == nil || r.Syncer == nil || r.store == nil {
		return nil
	}
	wm, err := r.store.SafeSearchOutboxWatermark(ctx)
	if err != nil {
		return err
	}
	r.Syncer.SetInitialWatermark(wm)
	return nil
}

// Start launches the optional Tantivy search subprocess and starts the unified
// outbox projector. If Tantivy fails to start, the projector detaches the search
// engine and continues driving local cache invalidation and WebSocket updates.
func (r *SearchRuntime) Start(ctx context.Context) {
	if r == nil || r.Syncer == nil {
		return
	}
	if r.Client != nil {
		startCtx, cancel := context.WithTimeout(ctx, defaultSearchStartTimeout)
		err := r.Client.Start(startCtx)
		cancel()
		if err != nil {
			r.logger.Warn("tantivy goby-search startup failed; falling back to PostgreSQL search while keeping outbox projector active",
				"node_id", r.nodeID,
				"err", err,
			)
			if r.catalog != nil {
				r.catalog.SetSearchEngine(nil)
			}
			r.Syncer.DetachEngine()
		}
	}
	r.Syncer.Start(ctx)
}

// Close stops the outbox syncer and terminates the Tantivy search subprocess.
func (r *SearchRuntime) Close(ctx context.Context) error {
	if r == nil {
		return nil
	}
	if r.Syncer != nil {
		r.Syncer.Close()
	}
	if r.Client != nil {
		return r.Client.Close(ctx)
	}
	return nil
}
