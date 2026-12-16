package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/api/router"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

// NewPGNode opens isolated PostgreSQL 17 foreground/background pools, executes
// idempotent schema migrations under a PostgreSQL transaction advisory lock
// (zero leader role split), wires production substrates, and returns a Node.
func NewPGNode(ctx context.Context, cfg Config) (*Node, error) {
	cfg = cfg.withDefaults()
	if err := cfg.ValidateForPG(); err != nil {
		return nil, err
	}

	logger := slog.Default()

	var preLC lifecycleGroup
	ok := false
	defer func() {
		if !ok {
			_ = preLC.Close(context.Background())
		}
	}()

	pools, err := pg.Open(ctx, cfg.pgConfig())
	if err != nil {
		return nil, fmt.Errorf("goby-next: open postgres pools: %w", err)
	}
	preLC.AddCloser("pg_pools", func(context.Context) error { pools.Close(); return nil })

	if err := pg.Migrate(ctx, pools.Background); err != nil {
		return nil, fmt.Errorf("goby-next: migrate postgres schema: %w", err)
	}

	customPool := pools.Background
	if customPool == nil {
		customPool = pools.Foreground
	}
	customBlobs, derivedBlobs, err := blob.BuildStores(blob.StoreConfig{
		BlobDir: cfg.BlobDir,
	}, customPool)
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}

	storageReg := storage.NewBackendRegistry(cfg.storageRegistryConfig())
	preLC.AddCloser("storage_registry", func(context.Context) error { storageReg.Close(); return nil })

	assetResolver := media.NewPGAssetResolver(pools.Foreground, storageReg)
	libAdmin := adminapi.NewLibraryAdmin(catalog.NewPGRepository(pools.Foreground), nil, cfg.MediaRoot)
	setupLock := newLocalSetupLock()

	deps := Dependencies{
		Logger:            logger,
		Pools:             pools,
		CustomBlobs:       customBlobs,
		Blobs:             derivedBlobs,
		IdentityRepo:      identity.NewPGRepositoryWithMaintenance(pools.Foreground, pools.Background),
		IdentityOpts:      []identity.Option{identity.WithRequireAuthGen(true)},
		CatalogRepo:       catalog.NewPGRepository(pools.Foreground),
		SearchCatalogRepo: catalog.NewPGRepository(pools.Background),
		CollectionsRepo:   collections.NewPGRepository(pools.Foreground),
		PlaystateStore:    playstate.NewPGStoreWithMaintenance(pools.Foreground, pools.Background),
		MetadataRepo:      metadata.NewPGRepository(pools.Background),
		IngestRepo:        ingest.NewPGRepository(pools.Background),
		JobQueue:          jobs.NewPGQueue(pools.Background),
		AssetResolver:     assetResolver,
		LibraryTargetResolver: func(resolveCtx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			return media.ResolveLibraryTarget(resolveCtx, pools.Background, storageReg, libraryID)
		},
		ExternalSubtitleStore: media.NewPGExternalSubtitleStore(pools.Background),
		LibraryAdmin:          libAdmin,
		SetupLock:             setupLock,
	}

	node, err := NewNode(cfg, deps)
	if err != nil {
		return nil, err
	}
	// Transfer ownership of storageReg and pools to node's LIFO lifecycleGroup
	// so storage closes before PG pools and both close after all services drain.
	node.lifecycle.PrependCloser("storage_registry", func(context.Context) error { storageReg.Close(); return nil })
	node.lifecycle.PrependCloser("pg_pools", func(context.Context) error { pools.Close(); return nil })
	if node.ticketSigner != nil {
		node.ticketSigner.SetRequireAuthGen(true)
	}
	ok = true
	if err := applyEnvBootstrap(ctx, cfg, node, setupLock, libAdmin); err != nil {
		_ = node.Close(context.Background())
		return nil, err
	}
	return node, nil
}

// Start warms caches, launches background loops (playstate flush, job runner,
// protocol adapters), and binds the HTTP server when ListenAddr is set. On partial
// failure, already-started components are rolled back in strict LIFO order.
func (n *Node) Start(ctx context.Context) error {
	return n.lifecycle.Start(ctx)
}

// Close gracefully shuts down HTTP listeners, flushes dirty playstate, stops
// background workers, closes media/font/scheduler/search/helper runtimes, and
// releases owned storage and PostgreSQL pools in strict LIFO order.
func (n *Node) Close(ctx context.Context) error {
	return n.lifecycle.Close(ctx)
}

func (n *Node) startPrimaryListener(_ context.Context) error {
	addr := strings.TrimSpace(n.cfg.ListenAddr)
	if addr == "" {
		return nil
	}
	ln, srv, err := n.startHTTPListener("primary", addr, n.primaryHandler, "enable_emby", n.cfg.EnableEmby)
	if err != nil {
		return err
	}
	n.mu.Lock()
	n.primaryLn, n.primarySrv = ln, srv
	n.mu.Unlock()
	return nil
}

func (n *Node) stopPrimaryListener(ctx context.Context) error {
	n.mu.Lock()
	primarySrv := n.primarySrv
	n.primarySrv = nil
	n.mu.Unlock()

	var err error
	if primarySrv != nil {
		if sErr := primarySrv.Shutdown(ctx); sErr != nil {
			_ = primarySrv.Close()
			err = sErr
		}
	}
	n.srvWG.Wait()
	return err
}

func (n *Node) startHTTPListener(label, addr string, handler http.Handler, extraAttrs ...any) (net.Listener, *http.Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("goby-next: listen %s %s: %w", label, addr, err)
	}
	srv := &http.Server{
		Handler:           handler,
		Protocols:         router.NewH2CProtocols(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	logAttrs := append([]any{"node_id", n.cfg.NodeID, "addr", ln.Addr().String()}, extraAttrs...)
	n.srvWG.Add(1)
	go func() {
		defer n.srvWG.Done()
		n.logger.Info("goby-next "+label+" listener started", logAttrs...)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			n.logger.Error(label+" HTTP server exited with error", "node_id", n.cfg.NodeID, "err", err)
		}
	}()
	return ln, srv, nil
}
