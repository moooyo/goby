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

// SearchRuntimeConfig configures optional Tantivy full-text search wiring.
type SearchRuntimeConfig struct {
	NodeID      string
	Backend     string
	BinPath     string
	IndexDir    string
	BlobDir     string
	SearchStore SearchStore
	CatalogRepo Repository
	EventBus    bus.Bus
	Catalog     *Service
	Logger      *slog.Logger
}

// SearchRuntime owns the optional Tantivy search client, outbox syncer, and
// restart counter. A nil *SearchRuntime is safe to Start and Close as a no-op.
type SearchRuntime struct {
	Client   *search.Client
	Syncer   *SearchSyncer
	Restarts *atomic.Int64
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

// NewSearchRuntime initializes the optional Tantivy search client and syncer
// when Backend is "tantivy" and a SearchStore is available, and attaches the
// client to cfg.Catalog.
func NewSearchRuntime(cfg SearchRuntimeConfig) *SearchRuntime {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	rt := &SearchRuntime{
		Restarts: &atomic.Int64{},
		nodeID:   cfg.NodeID,
		logger:   logger,
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.Backend), "tantivy") {
		return rt
	}
	searchStore := cfg.SearchStore
	if searchStore == nil {
		searchStore, _ = cfg.CatalogRepo.(SearchStore)
	}
	if searchStore == nil {
		return rt
	}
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
	syncer := NewSearchSyncer(
		searchStore,
		&restartCountingSearchEngine{Client: client, restarts: rt.Restarts},
		cfg.EventBus,
		SearchSyncerConfig{Logger: logger},
	)
	if cfg.Catalog != nil {
		cfg.Catalog.SetSearchEngine(client)
	}
	rt.Client = client
	rt.Syncer = syncer
	return rt
}

// Start launches the Tantivy search subprocess and starts the outbox syncer on
// success, falling back gracefully to PostgreSQL search on startup failure.
func (r *SearchRuntime) Start(ctx context.Context) {
	if r == nil || r.Client == nil {
		return
	}
	startCtx, cancel := context.WithTimeout(ctx, defaultSearchStartTimeout)
	defer cancel()
	if err := r.Client.Start(startCtx); err != nil {
		r.logger.Warn("tantivy goby-search startup failed; falling back to PostgreSQL search",
			"node_id", r.nodeID,
			"err", err,
		)
		return
	}
	if r.Syncer != nil {
		r.Syncer.Start(ctx)
	}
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
