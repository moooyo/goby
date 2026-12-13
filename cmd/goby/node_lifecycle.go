package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/s3client"
	"github.com/moooyo/goby/internal/platform/segcache"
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

	pools, err := pg.Open(ctx, cfg.pgConfig())
	if err != nil {
		return nil, fmt.Errorf("goby-next: open postgres pools: %w", err)
	}

	directPool := pools.DirectPool()
	if err := pg.Migrate(ctx, directPool); err != nil {
		pools.Close()
		return nil, fmt.Errorf("goby-next: migrate postgres schema: %w", err)
	}

	backendKind, err := bus.ParseBackendKind(cfg.BusBackend)
	if err != nil {
		pools.Close()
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
		pools.Close()
		return nil, fmt.Errorf("goby-next: start event bus (%s): %w", backendKind, err)
	}

	ringStore, err := segcache.NewRingStoreWithConfig(segcache.Config{
		MaxBytes: int64(cfg.SegCacheMaxMB) << 20,
		SpillDir: cfg.SegCacheSpillDir,
		NodeID:   cfg.NodeID,
	})
	if err != nil {
		_ = eventBus.Close()
		pools.Close()
		return nil, fmt.Errorf("goby-next: init segcache: %w", err)
	}

	var (
		blobStore blob.Store
		s3c       *s3client.Client
	)
	if cfg.S3Endpoint != "" && cfg.S3Bucket != "" {
		var s3Err error
		s3c, s3Err = s3client.New(s3client.Config{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			Bucket:          cfg.S3Bucket,
			AccessKeyID:     cfg.S3AccessKey,
			SecretAccessKey: cfg.S3SecretKey,
			SessionToken:    cfg.S3SessionToken,
			UsePathStyle:    cfg.S3PathStyle,
		})
		if s3Err != nil {
			_ = ringStore.Close()
			_ = eventBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init S3 client: %w", s3Err)
		}
		blobStore, err = blob.NewS3Store(s3c, cfg.S3Prefix)
		if err != nil {
			_ = ringStore.Close()
			_ = eventBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init S3 blob store: %w", err)
		}
	} else {
		blobDir := cfg.BlobDir
		if blobDir == "" {
			blobDir = filepath.Join(os.TempDir(), "goby-blobs")
		}
		blobStore, err = blob.NewLocalCAS(blobDir)
		if err != nil {
			_ = ringStore.Close()
			_ = eventBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init local blob CAS: %w", err)
		}
	}

	storageCache := storage.NewConfinedCache(cfg.MediaRoot)
	assetResolver := media.NewPGAssetResolver(pools.Foreground, storageCache)
	libAdmin := &pgLibraryAdmin{pool: pools.Foreground, eventBus: eventBus, mediaRoot: cfg.MediaRoot}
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
		Segments:          ringStore,
		SegmentS3Client:   s3c,
		SegmentS3Prefix:   cfg.S3Prefix,
		KeyRingStore:      newPGSecurityKeyStore(pools.Foreground),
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
			return media.ResolveLibraryTarget(resolveCtx, pools.Background, storageCache, libraryID)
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
		_ = ringStore.Close()
		storageCache.Close()
		_ = eventBus.Close()
		pools.Close()
		return nil, err
	}
	node.ownsPools = true
	node.ownsBus = true
	node.ownedStorage = storageCache
	node.ownedRingStore = ringStore
	if node.ticketSigner != nil {
		node.ticketSigner.SetRequireAuthGen(true)
	}
	if err := applyEnvBootstrap(ctx, cfg, node, setupLock, libAdmin); err != nil {
		_ = node.Close(context.Background())
		return nil, err
	}
	return node, nil
}

func mergeHardwareEncodeCodecs(swCodecs []string, hw ffmpeg.HardwareMatrix) []string {
	if len(hw.Encode) == 0 {
		return swCodecs
	}
	merged := append([]string(nil), swCodecs...)
	for _, capEntry := range hw.Encode {
		c := strings.ToLower(strings.TrimSpace(capEntry.Codec))
		if c != "" && !slices.Contains(merged, c) {
			merged = append(merged, c)
		}
	}
	return merged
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
		watermark   int64
	)
	if ss, ok := n.eventBus.(bus.StateStream); ok {
		stateStream = ss
		var err error
		watermark, err = stateStream.CurrentWatermark(ctx)
		if err != nil {
			return fmt.Errorf("goby-next: capture event bus watermark: %w", err)
		}
	}

	if err := n.syncKeyRingsFromStore(ctx, false); err != nil {
		return fmt.Errorf("goby-next: load persisted key rings: %w", err)
	}
	if err := n.identity.WarmRevocations(ctx); err != nil {
		return fmt.Errorf("goby-next: warm revocations: %w", err)
	}
	n.identity.StartPruneLoop(ctx, 0)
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

	if n.warmPool != nil {
		if n.localHW.Backend != "" && n.localHW.Backend != ffmpeg.BackendSoftware {
			warmCtx, warmCancel := context.WithTimeout(ctx, 15*time.Second)
			warmRes := gpupool.WarmupGPUCaches(warmCtx, resolveLocalHelperBin(n.cfg, n.localHW), n.localHW, n.warmPool.CacheDir())
			warmCancel()
			n.warmPool.SetWarmupResult(warmRes)
		}
		startCtx, startCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := n.warmPool.Start(startCtx); startErr != nil {
			n.logger.Error("resident Rust media engine interactive pool startup had errors",
				"node_id", n.cfg.NodeID,
				"err", startErr,
			)
		} else {
			st := n.warmPool.Stats()
			n.logger.Info("local warm GPU helper pool initialized",
				"node_id", n.cfg.NodeID,
				"pool_size", st.PoolSize,
				"warm_ready", st.WarmReady,
				"shaders_warmed", st.ShadersWarmed,
				"cache_dir", st.CacheDir,
			)
		}
		startCancel()
	}

	if n.audioPool != nil {
		audStartCtx, audStartCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := n.audioPool.Start(audStartCtx); startErr != nil {
			n.logger.Warn("audio CPU media engine pool startup had errors",
				"node_id", n.cfg.NodeID,
				"err", startErr,
			)
		}
		audStartCancel()
	}

	if n.bgPool != nil {
		bgStartCtx, bgStartCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := n.bgPool.Start(bgStartCtx); startErr != nil {
			n.logger.Warn("background media engine pool startup had errors",
				"node_id", n.cfg.NodeID,
				"err", startErr,
			)
		}
		bgStartCancel()
	}

	if n.searchClient != nil {
		searchStartCtx, searchStartCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := n.searchClient.Start(searchStartCtx); startErr != nil {
			n.logger.Warn("tantivy goby-search startup failed; falling back to PostgreSQL search",
				"node_id", n.cfg.NodeID,
				"err", startErr,
			)
		} else if n.searchSyncer != nil {
			n.searchSyncer.Start(ctx)
		}
		searchStartCancel()
	}

	n.playstate.Start(ctx)
	n.jobsRunner.Start(ctx)
	n.startPeriodicJobs(ctx)

	if strings.TrimSpace(n.cfg.ListenAddr) != "" {
		ln, err := net.Listen("tcp", n.cfg.ListenAddr)
		if err != nil {
			_ = n.Close(context.Background())
			return fmt.Errorf("goby-next: listen primary %s: %w", n.cfg.ListenAddr, err)
		}
		srv := &http.Server{
			Handler:           n.primaryHandler,
			Protocols:         newH2CProtocols(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		n.mu.Lock()
		n.primaryLn = ln
		n.primarySrv = srv
		n.mu.Unlock()

		n.srvWG.Add(1)
		go func() {
			defer n.srvWG.Done()
			n.logger.Info("goby-next primary listener started",
				"node_id", n.cfg.NodeID,
				"addr", ln.Addr().String(),
				"enable_emby", n.cfg.EnableEmby,
			)
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				n.logger.Error("primary HTTP server exited with error", "node_id", n.cfg.NodeID, "err", err)
			}
		}()
	}

	if n.internalHandler != nil && strings.TrimSpace(n.cfg.InternalListenAddr) != "" {
		ln, err := net.Listen("tcp", n.cfg.InternalListenAddr)
		if err != nil {
			_ = n.Close(context.Background())
			return fmt.Errorf("goby-next: listen internal %s: %w", n.cfg.InternalListenAddr, err)
		}
		srv := &http.Server{
			Handler:           n.internalHandler,
			Protocols:         newH2CProtocols(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		n.mu.Lock()
		n.internalLn = ln
		n.internalSrv = srv
		n.mu.Unlock()

		n.srvWG.Add(1)
		go func() {
			defer n.srvWG.Done()
			n.logger.Info("goby-next internal listener started",
				"node_id", n.cfg.NodeID,
				"addr", ln.Addr().String(),
			)
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				n.logger.Error("internal HTTP server exited with error", "node_id", n.cfg.NodeID, "err", err)
			}
		}()
	}

	if n.leaseManager != nil {
		if err := n.leaseManager.Start(ctx); err != nil {
			_ = n.Close(context.Background())
			return fmt.Errorf("goby-next: start cluster lease manager: %w", err)
		}
	}

	return nil
}

// newH2CProtocols enables HTTP/1.1 alongside unencrypted HTTP/2 (h2c) so LAN,
// Docker, and proxy-to-origin connections multiplex concurrent segment pulls
// over a single TCP connection without external dependencies.
func newH2CProtocols() *http.Protocols {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &protocols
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
	if n.leaseManager != nil {
		if err := n.leaseManager.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if primarySrv != nil {
		if err := primarySrv.Shutdown(ctx); err != nil {
			_ = primarySrv.Close()
			errs = append(errs, err)
		}
	}
	if internalSrv != nil {
		if err := internalSrv.Shutdown(ctx); err != nil {
			_ = internalSrv.Close()
			errs = append(errs, err)
		}
	}
	n.srvWG.Wait()

	if started {
		n.stopPeriodicJobs()
		n.jobsRunner.Stop()
		n.playstate.Stop()
	}
	if n.scheduler != nil {
		if err := n.scheduler.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.peerStore != nil {
		if err := n.peerStore.WaitReplications(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if n.ownedTieredStore != nil {
		if err := n.ownedTieredStore.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.ownedRingStore != nil {
		if err := n.ownedRingStore.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.searchSyncer != nil {
		n.searchSyncer.Close()
	}
	if n.searchClient != nil {
		if err := n.searchClient.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if n.bgPool != nil {
		if err := n.bgPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if n.audioPool != nil {
		if err := n.audioPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if n.warmPool != nil {
		if err := n.warmPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if n.codecProvider != nil {
		n.codecProvider.Close()
	}
	if n.workers != nil {
		if err := n.workers.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.apiV1 != nil {
		if err := n.apiV1.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.embyAdapter != nil {
		if err := n.embyAdapter.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.unsubCatalog != nil {
		n.unsubCatalog()
	}
	if n.identity != nil {
		if err := n.identity.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.ownedStorage != nil {
		n.ownedStorage.Close()
	}
	if n.ownsBus && n.eventBus != nil {
		if err := n.eventBus.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.ownsPools && n.pools != nil {
		n.pools.Close()
	}
	return errors.Join(errs...)
}

func (n *Node) startPeriodicJobs(ctx context.Context) {
	runBlobGC := n.blobs != nil && n.liveBlobLister != nil && n.jobsRunner != nil
	runKeySync := n.keyStore != nil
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
			n.runKeyRingSyncLoop(bgCtx)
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

// buildInternalHandler mounts strictly the mutual-HMAC authenticated peer-to-peer
// internal routes (/internal/v1/segments/* and /internal/v1/compute/segment) for
// dedicated private-interface isolation when GOBY_INTERNAL_LISTEN_ADDR is set.
func buildInternalHandler(peerSegH, peerComputeH http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/internal/v1/segments/"):
			if peerSegH != nil {
				peerSegH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		case p == internalComputeSegmentPath:
			if peerComputeH != nil {
				peerComputeH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func isExplicitWebUIPath(p string) bool {
	if p == "/" || p == "/admin" || strings.HasPrefix(p, "/admin/") || strings.HasPrefix(p, "/assets/") {
		return true
	}
	switch p {
	case "/index.html", "/favicon.ico", "/favicon.svg", "/manifest.webmanifest":
		return true
	}
	return false
}

// buildPrimaryHandler mounts native /healthz, /admin/v1/*, /api/v1/*, /media/v1/*,
// internal peer-segment / compute-owner routes, optional embedded/static Web UI
// (/ and /admin/), and the Emby compatibility adapter with strict prefix isolation
// so neither the Web UI nor Emby can ever shadow core API routes.
func buildPrimaryHandler(adminH, apiV1H, mediaH, peerSegH, peerComputeH, embyH, uiH http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/healthz" || p == "/admin/v1" || strings.HasPrefix(p, "/admin/v1/"):
			adminH.ServeHTTP(w, r)
		case p == "/api/v1" || strings.HasPrefix(p, "/api/v1/"):
			apiV1H.ServeHTTP(w, r)
		case p == "/media/v1" || strings.HasPrefix(p, "/media/v1/"):
			mediaH.ServeHTTP(w, r)
		case strings.HasPrefix(p, "/internal/v1/segments/"):
			if peerSegH != nil {
				peerSegH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		case p == internalComputeSegmentPath:
			if peerComputeH != nil {
				peerComputeH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		case uiH != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead) && isExplicitWebUIPath(p):
			uiH.ServeHTTP(w, r)
		default:
			if embyH != nil {
				embyH.ServeHTTP(w, r)
				return
			}
			if uiH != nil {
				uiH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		}
	})
}
