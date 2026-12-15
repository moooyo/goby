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

// SearchRuntimeConfig configures the local single-node Tantivy search sidecar
// and its in-process dirty-queue / timestamp-sweep syncer.
type SearchRuntimeConfig struct {
	NodeID              string
	DisableSearchClient bool // test-only: skip spawning goby-search
	BinPath             string
	IndexDir            string
	BlobDir             string
	SearchStore         SearchStore
	CatalogRepo         Repository
	EventBus            bus.Bus
	Catalog             *Service
	Logger              *slog.Logger
}

// SearchRuntime owns the local Tantivy search client, SearchSyncer, and restart
// counter. A nil *SearchRuntime is safe to Start and Close as a no-op.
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

// NewSearchRuntime initializes the local Tantivy client and SearchSyncer.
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
		SearchSyncerConfig{Logger: logger},
	)
	return rt
}

// Status returns the local Tantivy syncer status.
func (r *SearchRuntime) Status() SearchSyncerStatus {
	if r == nil || r.Syncer == nil {
		return SearchSyncerStatus{}
	}
	return r.Syncer.Status()
}

// Start launches the local Tantivy search subprocess and starts the syncer.
// If goby-search fails to start, search and catalog grid queries fail fast with
// ErrSearchUnavailable while PostgreSQL-backed Home, detail, and drill-down
// reads continue serving normally.
func (r *SearchRuntime) Start(ctx context.Context) {
	if r == nil || r.Syncer == nil {
		return
	}
	if r.Client != nil {
		startCtx, cancel := context.WithTimeout(ctx, defaultSearchStartTimeout)
		err := r.Client.Start(startCtx)
		cancel()
		if err != nil {
			r.logger.Warn("tantivy goby-search startup failed; search and catalog grids will return ErrSearchUnavailable",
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

// Close stops the syncer and terminates the local Tantivy search subprocess.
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
