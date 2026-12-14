package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/api/router"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/jobs/handlers"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/cluster"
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

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: parseSlogLevel(cfg.LogLevel)}))

	ok := false
	var cleanups []func()
	addCleanup := func(fn func()) { cleanups = append(cleanups, fn) }
	defer func() {
		if !ok {
			for i := len(cleanups) - 1; i >= 0; i-- {
				cleanups[i]()
			}
		}
	}()

	pools, err := pg.Open(ctx, cfg.pgConfig())
	if err != nil {
		return nil, fmt.Errorf("goby-next: open postgres pools: %w", err)
	}
	addCleanup(pools.Close)

	directPool := pools.DirectPool()
	if err := pg.Migrate(ctx, directPool); err != nil {
		return nil, fmt.Errorf("goby-next: migrate postgres schema: %w", err)
	}

	backendKind, err := bus.ParseBackendKind(cfg.BusBackend)
	if err != nil {
		return nil, fmt.Errorf("goby-next: parse event bus backend: %w", err)
	}
	eventBus, err := bus.NewDeferred(ctx, bus.BusConfig{
		Backend:           backendKind,
		NodeID:            cfg.NodeID,
		PGPool:            directPool,
		DirectDatabaseURL: cfg.pgConfig().EffectiveDirectURL(),
		NATSURL:           cfg.NATSURL,
		NATSToken:         cfg.NATSToken,
		NATSStream:        cfg.NATSStream,
		NATSReplicas:      cfg.NATSReplicas,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: start event bus (%s): %w", backendKind, err)
	}
	addCleanup(func() { _ = eventBus.Close() })

	blobStore, s3c, err := blob.BuildStore(blob.StoreConfig{
		BlobDir:        cfg.BlobDir,
		S3Endpoint:     cfg.S3Endpoint,
		S3Region:       cfg.S3Region,
		S3Bucket:       cfg.S3Bucket,
		S3AccessKey:    cfg.S3AccessKey,
		S3SecretKey:    cfg.S3SecretKey,
		S3SessionToken: cfg.S3SessionToken,
		S3Prefix:       cfg.S3Prefix,
		S3PathStyle:    cfg.S3PathStyle,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}

	storageReg := storage.NewBackendRegistry(storage.RegistryConfig{
		MediaRoot: cfg.MediaRoot,
		S3Defaults: storage.S3Config{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			AccessKeyID:     cfg.S3AccessKey,
			SecretAccessKey: cfg.S3SecretKey,
			SessionToken:    cfg.S3SessionToken,
			UsePathStyle:    cfg.S3PathStyle,
		},
	})
	addCleanup(storageReg.Close)
	assetResolver := media.NewPGAssetResolver(pools.Foreground, storageReg)
	libAdmin := adminapi.NewLibraryAdmin(catalog.NewPGRepository(pools.Foreground), eventBus, cfg.MediaRoot)
	setupLock := newPGSetupLock(pools)

	var leaseStore cluster.LeaseStore
	if strings.TrimSpace(cfg.InternalURL) != "" {
		leaseStore = cluster.NewPGLeaseStore(pools.Foreground)
	}

	deps := Dependencies{
		Logger:            logger,
		Pools:             pools,
		Bus:               eventBus,
		Blobs:             blobStore,
		SegmentS3Client:   s3c,
		SegmentS3Prefix:   cfg.S3Prefix,
		KeyRingStore:      identity.NewPGSecurityKeyStore(pools.Foreground),
		ClusterLeaseStore: leaseStore,
		IdentityRepo:      identity.NewPGRepository(pools.Foreground),
		IdentityOpts:      []identity.Option{identity.WithRequireAuthGen(true)},
		CatalogRepo:       catalog.NewPGRepository(pools.Foreground),
		SearchCatalogRepo: catalog.NewPGRepository(pools.Background),
		CollectionsRepo:   collections.NewPGRepository(pools.Foreground),
		PlaystateStore:    playstate.NewPGStore(pools.Foreground),
		MetadataRepo:      metadata.NewPGRepository(pools.Background),
		IngestRepo:        ingest.NewPGRepository(pools.Background),
		JobQueue:          jobs.NewPGQueue(pools.Background),
		WorkerRepo:        compute.NewPGWorkerRepo(pools.Foreground),
		AssetResolver:     assetResolver,
		LibraryTargetResolver: func(resolveCtx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			return media.ResolveLibraryTarget(resolveCtx, pools.Background, storageReg, libraryID)
		},
		LiveBlobKeyLister: func(listCtx context.Context) (map[string]struct{}, error) {
			return blob.ListPGLiveBlobKeys(listCtx, pools.Background)
		},
		ExternalSubtitleStore: media.NewPGExternalSubtitleStore(pools.Background),
		MediaIndexStore:       media.NewPGMediaIndexStore(pools.Background),
		AssetLibraryResolver:  assetResolver.ResolveAssetLibraryID,
		AssetItemResolver:     assetResolver.ResolveAssetItemID,
		LibraryAdmin:          libAdmin,
		SetupLock:             setupLock,
	}

	node, err := NewNode(cfg, deps)
	if err != nil {
		return nil, err
	}
	node.ownsPools = true
	node.ownsBus = true
	node.ownedStorage = storageReg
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
// protocol adapters), and binds HTTP servers when ListenAddr is set.
func (n *Node) Start(ctx context.Context) error {
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return errors.New("goby-next: node already closed")
	}
	if n.started {
		n.mu.Unlock()
		return nil
	}
	n.started = true
	n.mu.Unlock()

	var (
		stateStream bus.StateStream
		watermark   bus.Watermark
	)
	if ss, ok := n.eventBus.(bus.StateStream); ok {
		stateStream = ss
		var err error
		watermark, err = stateStream.CurrentWatermark(ctx)
		if err != nil {
			return fmt.Errorf("goby-next: capture event bus watermark: %w", err)
		}
	}

	if err := n.keyManager.SyncFromStore(ctx, false); err != nil {
		return fmt.Errorf("goby-next: load persisted key rings: %w", err)
	}
	if err := n.identity.WarmRevocations(ctx); err != nil {
		return fmt.Errorf("goby-next: warm revocations: %w", err)
	}
	n.identity.StartPruneLoop(ctx, 0)
	if err := n.searchRuntime.CaptureInitialWatermark(ctx); err != nil {
		return fmt.Errorf("goby-next: capture catalog outbox watermark: %w", err)
	}
	if err := n.catalog.RefreshAll(ctx); err != nil {
		return fmt.Errorf("goby-next: initial catalog refresh: %w", err)
	}

	if stateStream != nil {
		if err := stateStream.StartFrom(ctx, watermark); err != nil {
			return fmt.Errorf("goby-next: start event bus from watermark: %w", err)
		}
	}

	if n.embyAdapter != nil {
		if err := n.embyAdapter.Start(ctx); err != nil {
			return fmt.Errorf("goby-next: start emby adapter: %w", err)
		}
	}

	n.helperRuntime.Start(ctx)
	n.searchRuntime.Start(ctx)
	n.playstate.Start(ctx)
	n.jobsRunner.Start(ctx)
	n.startPeriodicJobs(ctx)

	if addr := strings.TrimSpace(n.cfg.ListenAddr); addr != "" {
		ln, srv, err := n.startHTTPListener("primary", addr, n.primaryHandler, "enable_emby", n.cfg.EnableEmby)
		if err != nil {
			_ = n.Close(context.Background())
			return err
		}
		n.mu.Lock()
		n.primaryLn, n.primarySrv = ln, srv
		n.mu.Unlock()
	}

	if addr := strings.TrimSpace(n.cfg.InternalListenAddr); n.internalHandler != nil && addr != "" {
		ln, srv, err := n.startHTTPListener("internal", addr, n.internalHandler)
		if err != nil {
			_ = n.Close(context.Background())
			return err
		}
		n.mu.Lock()
		n.internalLn, n.internalSrv = ln, srv
		n.mu.Unlock()
	}

	if n.leaseManager != nil {
		if err := n.leaseManager.Start(ctx); err != nil {
			_ = n.Close(context.Background())
			return fmt.Errorf("goby-next: start cluster lease manager: %w", err)
		}
	}

	return nil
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

// Close gracefully shuts down HTTP listeners, jobs runner, playstate flusher,
// compute scheduler, protocol adapters, event subscriptions, and owned pools.
func (n *Node) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		return nil
	}
	n.closed = true
	primarySrv := n.primarySrv
	internalSrv := n.internalSrv
	started := n.started
	n.mu.Unlock()

	var errs []error
	addErr := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if n.leaseManager != nil {
		addErr(n.leaseManager.Close(ctx))
	}
	for _, srv := range []*http.Server{primarySrv, internalSrv} {
		if srv != nil {
			if err := srv.Shutdown(ctx); err != nil {
				_ = srv.Close()
				errs = append(errs, err)
			}
		}
	}
	n.srvWG.Wait()

	if started {
		n.stopPeriodicJobs()
		n.jobsRunner.Stop()
		n.playstate.Stop()
	}
	if n.scheduler != nil {
		addErr(n.scheduler.Close())
	}
	addErr(n.segStack.Close(ctx))
	addErr(n.searchRuntime.Close(ctx))
	addErr(n.helperRuntime.Close(ctx))
	if n.codecProvider != nil {
		n.codecProvider.Close()
	}
	if n.workers != nil {
		addErr(n.workers.Close())
	}
	if n.apiV1 != nil {
		addErr(n.apiV1.Close())
	}
	if n.embyAdapter != nil {
		addErr(n.embyAdapter.Close())
	}
	if n.unsubCatalog != nil {
		n.unsubCatalog()
	}
	if n.identity != nil {
		addErr(n.identity.Close())
	}
	if n.ownedStorage != nil {
		n.ownedStorage.Close()
	}
	if n.ownsBus && n.eventBus != nil {
		addErr(n.eventBus.Close())
	}
	if n.ownsPools && n.pools != nil {
		n.pools.Close()
	}
	return errors.Join(errs...)
}

func (n *Node) startPeriodicJobs(ctx context.Context) {
	runBlobGC := n.blobs != nil && n.liveBlobLister != nil && n.jobsRunner != nil
	runKeySync := n.keyManager.HasKeyStore()
	if !runBlobGC && !runKeySync {
		return
	}

	bgCtx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	n.bgCancel = cancel
	n.mu.Unlock()

	if runBlobGC {
		n.bgWG.Add(1)
		go func() {
			defer n.bgWG.Done()
			handlers.RunPeriodicBlobGC(bgCtx, n.jobsRunner, n.blobGCInterval, n.logger, n.cfg.NodeID)
		}()
	}

	if runKeySync {
		n.bgWG.Add(1)
		go func() {
			defer n.bgWG.Done()
			n.keyManager.RunSyncLoop(bgCtx)
		}()
	}
}

func (n *Node) stopPeriodicJobs() {
	n.mu.Lock()
	cancel := n.bgCancel
	n.bgCancel = nil
	n.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	n.bgWG.Wait()
}
