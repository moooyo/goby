package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/api/router"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/compat/emby"
	"github.com/moooyo/goby/internal/core/catalog"
	catalogdiag "github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/jobs/handlers"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Dependencies supplies clean-room substrates for constructing a single-instance Node.
type Dependencies struct {
	Logger *slog.Logger
	Now    func() time.Time

	Pools        *pg.Pools
	CustomBlobs  blob.Store
	Blobs        blob.Store
	Segments     segcache.Store
	TicketSigner *ticket.Signer

	IdentityRepo      identity.Repository
	IdentityOpts      []identity.Option
	CatalogRepo       catalog.Repository
	SearchCatalogRepo catalog.SearchStore
	CollectionsRepo   collections.Repository
	CuratorStore      apiv1.CuratorStore
	PlaystateStore    playstate.Store
	MetadataRepo      metadata.Repository
	IngestRepo        ingest.Repository
	JobQueue          jobs.Queue
	AssetResolver     media.AssetResolver
	BGAssetResolver   media.AssetResolver

	TranscodeRunner       compute.BackendRunner
	LocalHardware         *hwspec.HardwareMatrix
	SchedulerConfig       compute.SchedulerConfig
	Prober                ingest.Prober
	LibraryTargetResolver media.LibraryTargetResolver
	ExternalSubtitleStore media.ExternalSubtitleStore
	RemuxEngine           mediaplane.RemuxEngine
	LibraryAdmin          adminapi.LibraryAdmin

	PlaystateConfig playstate.Config
	JobsConfig      jobs.RunnerConfig

	pgDepsFilled bool
}

// Node is a complete, homogeneous, stateless goby server node.
type Node struct {
	cfg    Config
	logger *slog.Logger

	pools         *pg.Pools
	customBlobs   blob.Store
	blobs         blob.Store
	segments      segcache.Store
	ticketSigner  *ticket.Signer
	helperRuntime *compute.HelperRuntime
	searchRuntime *catalog.SearchRuntime
	identity      *identity.Service
	catalog       *catalog.Service
	playstate     *playstate.Service
	metadata      *metadata.Service
	scanner       *ingest.Scanner
	jobsRunner    *jobs.Runner
	scheduler     *compute.Scheduler
	mediaPlane    *mediaplane.Service
	apiV1         *apiv1.Handler

	primaryHandler http.Handler
	lifecycle      *lifecycleGroup

	mu         sync.Mutex
	primaryLn  net.Listener
	primarySrv *http.Server
	srvWG      sync.WaitGroup
}

// pressureRegistry aggregates runtime playback/IO backpressure predicates.
type pressureRegistry struct {
	mu     sync.RWMutex
	checks []func() bool
}

func (p *pressureRegistry) add(fn func() bool) {
	if fn != nil {
		p.mu.Lock()
		p.checks = append(p.checks, fn)
		p.mu.Unlock()
	}
}

func (p *pressureRegistry) active() bool {
	p.mu.RLock()
	checks := p.checks
	p.mu.RUnlock()
	for _, fn := range checks {
		if fn() {
			return true
		}
	}
	return false
}

// fillPGDependencies populates any nil repository/store fields in deps from pools
// (and optional storageReg) so NewPGNode and NewNode share a single PG wiring path.
func fillPGDependencies(cfg Config, pools *pg.Pools, storageReg *storage.BackendRegistry, deps *Dependencies) {
	if pools == nil {
		return
	}
	fg, bg := pools.Foreground, pools.Background
	if bg == nil {
		bg = fg
	}
	if fg != nil {
		var fgCatalogRepo *catalog.PGRepository
		getFGCatalogRepo := func() *catalog.PGRepository {
			if fgCatalogRepo == nil {
				fgCatalogRepo = catalog.NewPGRepositoryWithMaintenance(fg, pools.Background)
			}
			return fgCatalogRepo
		}
		if deps.IdentityRepo == nil {
			if pools.Background != nil {
				deps.IdentityRepo = identity.NewPGRepositoryWithMaintenance(fg, pools.Background)
			} else {
				deps.IdentityRepo = identity.NewPGRepository(fg)
			}
		}
		if deps.CatalogRepo == nil {
			deps.CatalogRepo = getFGCatalogRepo()
		}
		if deps.CollectionsRepo == nil {
			deps.CollectionsRepo = collections.NewPGRepository(fg)
		}
		if deps.CuratorStore == nil {
			deps.CuratorStore = getFGCatalogRepo()
		}
		if deps.PlaystateStore == nil {
			deps.PlaystateStore = playstate.NewPGStoreWithMaintenance(fg, pools.Background)
		}
		if deps.LibraryAdmin == nil {
			deps.LibraryAdmin = adminapi.NewLibraryAdmin(getFGCatalogRepo(), nil, cfg.MediaRoot)
		}
		if deps.AssetResolver == nil && storageReg != nil {
			deps.AssetResolver = media.NewPGAssetResolver(fg, storageReg)
		}
	}
	if bg != nil {
		if deps.SearchCatalogRepo == nil {
			deps.SearchCatalogRepo = catalog.NewPGRepository(bg)
		}
		if deps.MetadataRepo == nil {
			deps.MetadataRepo = metadata.NewPGRepository(bg)
		}
		if deps.IngestRepo == nil {
			deps.IngestRepo = ingest.NewPGRepository(bg)
		}
		if deps.JobQueue == nil {
			deps.JobQueue = jobs.NewPGQueue(bg)
		}
		if deps.ExternalSubtitleStore == nil {
			deps.ExternalSubtitleStore = media.NewPGExternalSubtitleStore(bg)
		}
		if deps.BGAssetResolver == nil && storageReg != nil {
			deps.BGAssetResolver = media.NewPGAssetResolver(bg, storageReg)
		}
		if deps.LibraryTargetResolver == nil && storageReg != nil {
			if cachedResolver, ok := deps.BGAssetResolver.(interface {
				ResolveLibraryTarget(context.Context, int64) (ingest.LibraryTarget, error)
			}); ok {
				deps.LibraryTargetResolver = cachedResolver.ResolveLibraryTarget
			} else {
				bgPool := bg
				deps.LibraryTargetResolver = func(resolveCtx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
					return media.ResolveLibraryTarget(resolveCtx, bgPool, storageReg, libraryID)
				}
			}
		}
	}
	deps.pgDepsFilled = true
}

// dualAssetInvalidator wraps the foreground and background AssetResolvers so
// CatalogProjector invalidations evict both caches without sharing pools or
// letting background sweeps evict hot foreground playback entries.
type dualAssetInvalidator struct {
	media.AssetResolver
	secondary media.AssetResolver
}

func (d dualAssetInvalidator) ContainsAssetResolver(target media.AssetResolver) bool {
	return target != nil && (target == d.AssetResolver || target == d.secondary)
}

func (d dualAssetInvalidator) each(fn func(media.AssetCacheInvalidator)) {
	for _, r := range [2]media.AssetResolver{d.AssetResolver, d.secondary} {
		if inv, ok := r.(media.AssetCacheInvalidator); ok {
			fn(inv)
		}
	}
}

func (d dualAssetInvalidator) InvalidateAsset(assetID int64) {
	d.each(func(inv media.AssetCacheInvalidator) { inv.InvalidateAsset(assetID) })
}
func (d dualAssetInvalidator) InvalidateLibrary(libraryID int64) {
	d.each(func(inv media.AssetCacheInvalidator) { inv.InvalidateLibrary(libraryID) })
}
func (d dualAssetInvalidator) InvalidateAll() {
	d.each(func(inv media.AssetCacheInvalidator) { inv.InvalidateAll() })
}

type nodeBuilder struct {
	cfg      Config
	deps     Dependencies
	logger   *slog.Logger
	nowFn    func() time.Time
	lc           *lifecycleGroup
	pressure     pressureRegistry
	apiSink      atomic.Pointer[apiv1.Handler]
	playbackSink atomic.Pointer[playback.SessionFacade]

	// Stage 1: storage & catalog
	customBlobs     blob.Store
	derivedBlobs    blob.Store
	importedArtwork blob.Store
	signer          *ticket.Signer
	segments        segcache.Store
	identity        *identity.Service
	catalog         *catalog.Service
	searchRuntime   *catalog.SearchRuntime
	projector       *media.CatalogProjector
	collections     *collections.Service
	playstate       *playstate.Service
	metadata        *metadata.Service

	// Stage 2: compute & mediaplane
	helperRT      *compute.HelperRuntime
	codecProvider *compute.ServerVideoCodecProvider
	scheduler     *compute.Scheduler
	diagnostics   *playback.DecisionLog
	mediaPlane    *mediaplane.Service

	// Stage 3: background workers
	jobsRunner       *jobs.Runner
	scanner          *ingest.Scanner
	sweeper          *ingest.AssetLocalIngestSweeper
	metaSweeper      *metadata.MetadataScrapeSweeper
	autoMediaSweeper *media.AutoMediaSweeper
	onDemandProbe    func(ctx context.Context, detail *catalog.ItemDetail) bool

	// Stage 4: edge handlers
	apiV1          *apiv1.Handler
	embyAdapter    *emby.Adapter
	primaryHandler http.Handler
}

// NewNode constructs a homogeneous stateless Node from cfg and injected deps
// using a top-down 4-stage builder DAG managed by a strict LIFO lifecycleGroup.
func NewNode(cfg Config, deps Dependencies) (*Node, error) {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: parseSlogLevel(cfg.LogLevel)}))
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if deps.Pools != nil && !deps.pgDepsFilled {
		fillPGDependencies(cfg, deps.Pools, nil, &deps)
	}

	b := &nodeBuilder{
		cfg:    cfg,
		deps:   deps,
		logger: logger,
		nowFn:  nowFn,
		lc:     &lifecycleGroup{},
	}
	ok := false
	defer func() {
		if !ok {
			_ = b.lc.Close(context.Background())
		}
	}()

	if err := b.buildStorageAndCatalog(); err != nil {
		return nil, err
	}
	if err := b.buildComputeAndMediaPlane(); err != nil {
		return nil, err
	}
	b.buildBackgroundWorkers()
	b.buildEdgeHandlers()
	b.registerWorkerLifecycle()

	n := &Node{
		cfg:            cfg,
		logger:         logger,
		pools:          deps.Pools,
		customBlobs:    b.customBlobs,
		blobs:          b.derivedBlobs,
		segments:       b.segments,
		ticketSigner:   b.signer,
		helperRuntime:  b.helperRT,
		searchRuntime:  b.searchRuntime,
		identity:       b.identity,
		catalog:        b.catalog,
		playstate:      b.playstate,
		metadata:       b.metadata,
		scanner:        b.scanner,
		jobsRunner:     b.jobsRunner,
		scheduler:      b.scheduler,
		mediaPlane:     b.mediaPlane,
		apiV1:          b.apiV1,
		primaryHandler: b.primaryHandler,
		lifecycle:      b.lc,
	}
	b.lc.Add("http_listener", n.startPrimaryListener, n.stopPrimaryListener)
	// Registered after http_listener so LIFO Close tears down SSE/WS before Shutdown drains.
	b.lc.AddCloser("edge_streams", b.closeEdgeStreams)

	ok = true
	return n, nil
}

func (b *nodeBuilder) addOwnedCloser(name string, store any, owned bool) {
	if !owned || store == nil {
		return
	}
	if closer, ok := store.(io.Closer); ok {
		b.lc.AddCloser(name, func(context.Context) error { return closer.Close() })
	}
}

func (b *nodeBuilder) buildStorageAndCatalog() error {
	var err error
	blobCfg := blob.StoreConfig{BlobDir: b.cfg.BlobDir, ArtworkDir: b.cfg.ArtworkDir}
	if b.deps.Pools != nil {
		blobCfg.ReadPool = b.deps.Pools.Foreground
	}
	b.customBlobs, b.derivedBlobs, b.importedArtwork, err = blob.ResolveNodeStores(
		blobCfg,
		b.deps.Pools.PreferredBackground(), b.deps.CustomBlobs, b.deps.Blobs,
	)
	if err != nil {
		return fmt.Errorf("goby: %w", err)
	}
	hasPool := b.deps.Pools != nil && (b.deps.Pools.Foreground != nil || b.deps.Pools.Background != nil)
	b.addOwnedCloser("custom_blobs", b.customBlobs, b.deps.CustomBlobs == nil && (hasPool || b.deps.Blobs == nil))
	b.addOwnedCloser("derived_blobs", b.derivedBlobs, b.deps.Blobs == nil && (hasPool || b.deps.CustomBlobs != nil))
	b.addOwnedCloser("imported_artwork", b.importedArtwork, true)

	b.signer = b.deps.TicketSigner
	if b.signer == nil {
		b.signer, err = identity.BuildTicketSigner(b.cfg.TicketSecret, b.cfg.TicketPreviousSecret)
		if err != nil {
			return fmt.Errorf("goby: %w", err)
		}
	}

	segStack, err := segcache.BuildStack(segcache.StackConfig{
		Base:     b.deps.Segments,
		MaxBytes: int64(b.cfg.SegCacheMaxMB) << 20,
		SpillDir: b.cfg.SegCacheSpillDir,
	})
	if err != nil {
		return fmt.Errorf("goby: %w", err)
	}
	b.lc.AddCloser("segcache", segStack.Close)
	b.segments = segStack.Store

	idOpts := append([]identity.Option{identity.WithClock(b.nowFn)}, b.deps.IdentityOpts...)
	b.identity = identity.NewService(b.deps.IdentityRepo, idOpts...)
	b.identity.OnRevocation(func(ev identity.RevocationEntry) {
		if h := b.apiSink.Load(); h != nil {
			h.NotifyRevocation(ev)
		}
		if ev.Clear || ev.RefreshTokenOnly {
			return
		}
		if pf := b.playbackSink.Load(); pf != nil {
			switch {
			case ev.Scope == identity.RevocationSession && ev.TargetID > 0:
				pf.ReleaseLogin(context.Background(), ev.UserID, ev.TargetID)
			case ev.AuthState != nil && ev.AuthState.Disabled && ev.AuthState.UserID > 0:
				pf.ReleaseUser(context.Background(), ev.AuthState.UserID)
			case ev.Scope == identity.RevocationUser && ev.TargetID > 0 && (ev.AuthState == nil || len(ev.RevokedSessionIDs) > 0 || !ev.ExpiresAt.IsZero()):
				pf.ReleaseUser(context.Background(), ev.TargetID)
			case ev.Scope == identity.RevocationPolicy && ev.TargetID > 0:
				pf.ReleaseUser(context.Background(), ev.TargetID)
			}
		}
	})
	b.lc.Add("identity",
		func(ctx context.Context) error {
			if err := b.identity.WarmRevocations(ctx); err != nil {
				return err
			}
			b.identity.StartPruneLoop(ctx, 0)
			return nil
		},
		func(context.Context) error { return b.identity.Close() },
	)

	b.catalog = catalog.NewService(b.deps.CatalogRepo)
	b.lc.Add("catalog", b.catalog.RefreshAll, nil)

	var searchSnapshotPath string
	if dir := strings.TrimSpace(b.cfg.BlobDir); dir != "" {
		searchSnapshotPath = filepath.Join(dir, "search-index.snap")
	}
	b.searchRuntime = catalog.NewSearchRuntime(catalog.SearchRuntimeConfig{
		NodeID:       b.cfg.NodeID,
		SnapshotPath: searchSnapshotPath,
		SearchStore:  b.deps.SearchCatalogRepo,
		CatalogRepo:  b.deps.CatalogRepo,
		Catalog:      b.catalog,
		Logger:       b.logger,
	})
	b.lc.Add("search",
		func(ctx context.Context) error { b.searchRuntime.Start(ctx); return nil },
		b.searchRuntime.Close,
	)

	projAssetResolver := b.deps.AssetResolver
	if b.deps.BGAssetResolver != nil && b.deps.BGAssetResolver != b.deps.AssetResolver {
		projAssetResolver = dualAssetInvalidator{
			AssetResolver: b.deps.AssetResolver,
			secondary:     b.deps.BGAssetResolver,
		}
	}
	b.projector = media.NewCatalogProjector(media.CatalogSyncConfig{
		NodeID:        b.cfg.NodeID,
		Catalog:       b.catalog,
		AssetResolver: projAssetResolver,
		OnProjected: func(batch catalog.CatalogProjectionBatch) {
			if h := b.apiSink.Load(); h != nil {
				h.NotifyCatalogProjected(batch)
			}
		},
		OnSearchDelta: b.searchRuntime.Syncer.EnqueueDelta,
		Logger:        b.logger,
	})
	b.catalog.SetCatalogNotifier(b.projector)
	if setter, ok := b.deps.LibraryAdmin.(interface{ SetCatalogNotifier(catalog.CatalogNotifier) }); ok {
		setter.SetCatalogNotifier(b.projector)
	}

	b.collections = collections.NewService(b.deps.CollectionsRepo)
	b.collections.SetClock(b.nowFn)

	psCfg := b.deps.PlaystateConfig
	if psCfg.NodeID == "" {
		psCfg.NodeID = b.cfg.NodeID
	}
	if psCfg.RetentionDays <= 0 && b.cfg.RetentionDays > 0 {
		psCfg.RetentionDays = b.cfg.RetentionDays
	}
	b.playstate = playstate.NewService(b.deps.PlaystateStore, psCfg)
	b.catalog.SetPlaystateOverlay(b.playstate.LiveOverlay())
	b.playstate.OnDelta(func(st playstate.ItemState) {
		b.catalog.BumpUserPlaystateGen(st.UserID)
		if h := b.apiSink.Load(); h != nil {
			h.NotifyPlaystateChanged(st)
		}
	})
	b.playstate.OnProgressDelta(func(delta playstate.ProgressDelta) {
		if delta.Transition {
			b.catalog.BumpUserPlaystateGen(delta.UserID)
		}
	})
	b.playstate.OnProgressFlushed(func(userIDs []int64) {
		for _, uid := range userIDs {
			b.catalog.BumpUserPlaystateGen(uid)
		}
	})
	b.playstate.OnLiveSessionChanged(func() {
		if h := b.apiSink.Load(); h != nil {
			h.NotifyLiveSessionsChanged()
		}
	})

	b.metadata = metadata.NewService(b.deps.MetadataRepo, b.customBlobs,
		metadata.WithImportedArtwork(b.importedArtwork),
		metadata.WithCatalogDeltaHook(func(evCtx context.Context, ev metadata.CatalogDeltaEvent) {
			b.projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID: ev.LibraryID,
				ItemIDs:   []int64{ev.ItemID},
				Reason:    ev.Reason,
			})
		}),
	)
	metaReg, err := metadata.NewDefaultRegistry(b.cfg.MetadataRegistryConfig())
	if err != nil {
		return fmt.Errorf("goby: %w", err)
	}
	if err := metaReg.Register(b.metadata); err != nil {
		return fmt.Errorf("goby: %w", err)
	}
	return nil
}

func (b *nodeBuilder) buildComputeAndMediaPlane() error {
	b.helperRT = compute.BuildHelperPoolsAndRunner(compute.HelperRuntimeConfig{
		NodeID:           b.cfg.NodeID,
		HelperBin:        b.cfg.HelperBin,
		VideoWorkerBin:   b.cfg.VideoWorkerBin,
		CPUWorkerBin:     b.cfg.CPUWorkerBin,
		HelperArgs:       b.cfg.HelperArgs,
		HWBackend:        b.cfg.HWBackend,
		HWDevice:         b.cfg.HWDevice,
		LocalHardware:    b.deps.LocalHardware,
		GPUCacheDir:      b.cfg.GPUCacheDir,
		WarmPoolSize:     b.cfg.WarmPoolSize,
		MaxJobsPerHelper: b.cfg.MaxJobsPerHelper,
		TranscodeRunner:  b.deps.TranscodeRunner,
		Now:              b.nowFn,
		Logger:           b.logger,
	})
	b.lc.Add("helper_runtime",
		func(ctx context.Context) error { b.helperRT.Start(ctx); return nil },
		b.helperRT.Close,
	)

	b.codecProvider = compute.NewServerVideoCodecProvider(b.helperRT.LocalSWEncoders, b.helperRT.LocalHW)
	b.lc.AddCloser("codec_provider", func(context.Context) error { b.codecProvider.Close(); return nil })

	schedCfg := b.deps.SchedulerConfig
	if schedCfg.MaxPoolSlots <= 0 && b.cfg.MaxPoolSlots > 0 {
		schedCfg.MaxPoolSlots = b.cfg.MaxPoolSlots
	}
	if schedCfg.MaxPoolSlots <= 0 && b.helperRT.VideoPool != nil {
		schedCfg.MaxPoolSlots = b.helperRT.VideoPool.PoolSize()
	} else if b.helperRT.VideoPool != nil && b.helperRT.VideoPool.PoolSize() > 0 && schedCfg.MaxPoolSlots > b.helperRT.VideoPool.PoolSize() {
		b.logger.Warn("clamping scheduler max_pool_slots to video warm pool size",
			"configured_max_pool_slots", schedCfg.MaxPoolSlots,
			"video_pool_size", b.helperRT.VideoPool.PoolSize(),
		)
		schedCfg.MaxPoolSlots = b.helperRT.VideoPool.PoolSize()
	}
	if schedCfg.QueueTimeout <= 0 && b.cfg.QueueTimeout > 0 {
		schedCfg.QueueTimeout = b.cfg.QueueTimeout
	}
	if schedCfg.NodeID == "" {
		schedCfg.NodeID = b.cfg.NodeID
	}
	var err error
	b.scheduler, err = compute.NewScheduler(b.helperRT.Runner, b.segments, schedCfg)
	if err != nil {
		return fmt.Errorf("goby: init compute scheduler: %w", err)
	}
	b.lc.AddCloser("scheduler", func(context.Context) error { return b.scheduler.Close() })
	b.pressure.add(b.scheduler.PlaybackPressure)

	sharedFonts, err := b.buildSharedFonts()
	if err != nil {
		return err
	}

	var burnSubDir, artworkCacheDir string
	if dir := strings.TrimSpace(b.cfg.BlobDir); dir != "" {
		burnSubDir = filepath.Join(dir, "burn-subs")
		artworkCacheDir = filepath.Join(dir, "artwork-resized")
	}
	transcodeAdapter := mediaplane.NewTranscodeAdapter(mediaplane.TranscodeAdapterConfig{
		Scheduler:    b.scheduler,
		CustomBlobs:  b.customBlobs,
		DerivedBlobs: b.derivedBlobs,
		SharedFonts:  sharedFonts,
		BurnSubDir:   burnSubDir,
		Now:          b.nowFn,
		Logger:       b.logger,
	})

	b.diagnostics = playback.NewDecisionLog(256)
	b.mediaPlane, err = mediaplane.NewService(mediaplane.Config{
		BlockCacheMaxInFlightBytes:      int64(b.cfg.OriginInFlightMB) << 20,
		BlockCacheMaxForegroundRequests: b.cfg.OriginRequests,
		MaxDownloadsPerUser:             b.cfg.MaxDownloadsPerUser,
		MaxBandwidthBytesPerSec:         int64(b.cfg.MaxBandwidthMBps) << 20,
		Diagnostics:                     b.diagnostics,
		Signer:                          b.signer,
		Revocations:                     b.identity.RevocationCache(),
		Assets:                          b.deps.AssetResolver,
		Segments:                        b.segments,
		ArtworkCacheDir:                 artworkCacheDir,
		CustomBlobs:                     b.customBlobs,
		ImportedArtwork:                 b.importedArtwork,
		DerivedBlobs:                    b.derivedBlobs,
		SharedFonts:                     sharedFonts,
		Transcoder:                      transcodeAdapter,
		GridDurationMS:                  b.cfg.TranscodeGridMS,
		TrustedProxies:                  b.cfg.TrustedProxies,
		Now:                             b.nowFn,
	})
	if err != nil {
		return fmt.Errorf("goby: init mediaplane: %w", err)
	}
	b.lc.AddCloser("mediaplane", func(context.Context) error { return b.mediaPlane.Close() })
	b.pressure.add(b.mediaPlane.IOPressure)

	if cpuPool := b.helperRT.CPUPool; cpuPool != nil {
		b.mediaPlane.SetExternalResizer(func(rctx context.Context, src []byte, width, height, quality int, format string) ([]byte, string, error) {
			return media.ResizeImage(rctx, cpuPool, src, width, height, quality, format)
		})
		b.mediaPlane.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			return media.SubsetFont(rctx, cpuPool, src, faceIndex, codepoints, outputFormat)
		})
		b.mediaPlane.SetExternalFontFileSubsetter(func(rctx context.Context, inFile *os.File, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			return media.SubsetFontFile(rctx, cpuPool, inFile, faceIndex, codepoints, outputFormat)
		})
		b.mediaPlane.SetExternalFontNameScanner(makeFontNameScanner(cpuPool, helperwire.LaneInteractive))
	}
	remuxEngine := b.deps.RemuxEngine
	if remuxEngine == nil && b.helperRT.CPUPool != nil {
		remuxEngine = media.NewRustRemuxEngine(b.helperRT.CPUPool)
	}
	b.mediaPlane.SetRemuxEngine(remuxEngine)
	return nil
}

func (b *nodeBuilder) bgCPUPool() *gpupool.Pool {
	if b.helperRT.BGCPUPool != nil {
		return b.helperRT.BGCPUPool
	}
	return b.helperRT.CPUPool
}

func (b *nodeBuilder) closeEdgeStreams(context.Context) error {
	var err1, err2 error
	if b.apiV1 != nil {
		err1 = b.apiV1.Close()
	}
	if b.embyAdapter != nil {
		err2 = b.embyAdapter.Close()
	}
	return errors.Join(err1, err2)
}

func makeFontNameScanner(pool *gpupool.Pool, lane string) func(context.Context, *os.File, []byte) ([]subtitle.FontFaceNames, bool, error) {
	return func(ctx context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		var (
			out media.RustScanFontNamesOutput
			err error
		)
		if inFile != nil {
			out, err = media.ScanFontNamesFileInLane(ctx, pool, lane, inFile)
		} else {
			out, err = media.ScanFontNamesInLane(ctx, pool, lane, data)
		}
		if err != nil {
			return nil, false, err
		}
		return out.SubtitleFaces(), out.Valid, nil
	}
}

func (b *nodeBuilder) buildSharedFonts() (*mediaplane.SharedFontLibrary, error) {
	sf, err := mediaplane.OpenSharedFontLibraryDeferred(b.cfg.FontDir)
	if err != nil {
		return nil, fmt.Errorf("goby: open shared font library: %w", err)
	}
	if sf == nil {
		return nil, nil
	}
	if dir := strings.TrimSpace(b.cfg.BlobDir); dir != "" {
		sf.SetIndexCachePath(filepath.Join(dir, "shared-fonts-index.json"))
	}
	bgCPUPool := b.bgCPUPool()
	if bgCPUPool == nil {
		if serr := sf.Scan(context.Background(), nil); serr != nil {
			_ = sf.Close()
			return nil, fmt.Errorf("goby: open shared font library: %w", serr)
		}
		b.lc.AddCloser("shared_fonts", func(context.Context) error { return sf.Close() })
		b.logger.Info("goby shared font library loaded", "dir", b.cfg.FontDir, "fonts", sf.Count())
		return sf, nil
	}
	bgFontScanner := makeFontNameScanner(bgCPUPool, helperwire.LaneBackground)
	b.lc.Add("shared_fonts",
		func(sctx context.Context) error {
			if serr := sf.Scan(sctx, bgFontScanner); serr != nil {
				return fmt.Errorf("goby: scan shared font library: %w", serr)
			}
			b.logger.Info("goby shared font library loaded", "dir", b.cfg.FontDir, "fonts", sf.Count())
			return nil
		},
		func(context.Context) error { return sf.Close() },
	)
	return sf, nil
}

func (b *nodeBuilder) buildBackgroundWorkers() {
	bgCPUPool := b.bgCPUPool()
	mediaProber := b.deps.Prober
	if bgCPUPool != nil {
		mediaProber = media.NewRustMediaProber(bgCPUPool, b.mediaPlane.RangeProxy(), mediaProber)
	}
	probeRepo, _ := b.deps.IngestRepo.(ingest.AssetProbeRepository)

	jobsCfg := b.deps.JobsConfig
	priorClaimLimit := jobsCfg.ClaimLimit
	jobsCfg.ClaimLimit = func(maxJobs int) int {
		if b.scheduler.PlaybackPressure() {
			return 0
		}
		if priorClaimLimit != nil {
			return priorClaimLimit(maxJobs)
		}
		return maxJobs
	}
	if jobsCfg.NodeID == "" {
		jobsCfg.NodeID = b.cfg.NodeID
	}
	if jobsCfg.PlaybackPressure != nil {
		b.pressure.add(jobsCfg.PlaybackPressure)
	}
	jobsCfg.PlaybackPressure = b.pressure.active
	b.jobsRunner = jobs.NewRunner(b.deps.JobQueue, jobsCfg)
	b.jobsRunner.OnChanged(func() {
		if h := b.apiSink.Load(); h != nil {
			h.NotifyJobsChanged()
		}
	})

	headCache := storage.NewHeadWindowCache(storage.DefaultHeadWindowCacheBytes)
	sweepRepo, hasSweepRepo := b.deps.IngestRepo.(ingest.LocalIngestSweepRepository)
	metaSweepRepo, hasMetaSweepRepo := b.deps.MetadataRepo.(metadata.MetadataScrapeSweepRepository)
	b.scanner = ingest.NewScanner(b.deps.IngestRepo, b.deps.JobQueue, mediaProber, ingest.ScannerConfig{
		DeferMetadataScrapeToSweeper: hasMetaSweepRepo,
		HeadCache:                    headCache,
		OnCatalogDelta: func(evCtx context.Context, ev ingest.CatalogDeltaEvent) {
			b.projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID:     ev.LibraryID,
				ItemIDs:       ev.ItemIDs,
				AssetIDs:      ev.AssetIDs,
				Upserted:      ev.Upserted,
				MarkedMissing: ev.MarkedMissing,
				Reason:        "library_scan",
			})
		},
		OnJobsEnqueued: b.jobsRunner.Wake,
		OnLocalIngestPending: func() {
			if b.sweeper != nil {
				b.sweeper.Wake()
			}
		},
		OnMetadataScrapePending: func() {
			if b.metaSweeper != nil {
				b.metaSweeper.Wake()
			}
		},
	})

	bgAssetResolver := b.deps.BGAssetResolver
	if bgAssetResolver == nil {
		bgAssetResolver = b.deps.AssetResolver
	}

	pCfg := media.PipelinesConfig{
		Logger:         b.logger,
		Blobs:          b.derivedBlobs,
		BGPool:         bgCPUPool,
		RangeProxy:     b.mediaPlane.RangeProxy(),
		Prober:         mediaProber,
		ProbeRepo:      probeRepo,
		TargetResolver: b.deps.LibraryTargetResolver,
		AssetResolver:  bgAssetResolver,
		Catalog:        b.catalog,
		Notifier:       b.projector,
		JobsRunner:     b.jobsRunner,
	}
	if b.deps.Pools != nil && b.deps.Pools.Background != nil {
		pCfg.BackgroundPG = b.deps.Pools.Background
	}
	pipelines := media.BuildPipelines(pCfg)

	stagePreviewStore, _ := b.deps.IngestRepo.(ingest.StagePreviewStore)
	handlerDeps := handlers.Deps{
		NodeID:                b.cfg.NodeID,
		Logger:                b.logger,
		Now:                   b.nowFn,
		TMDBAPIKey:            b.cfg.TMDBAPIKey,
		TMDBLanguage:          b.cfg.TMDBLanguage,
		Runner:                b.jobsRunner,
		Scanner:               b.scanner,
		Catalog:               b.catalog,
		Metadata:              b.metadata,
		Blobs:                 b.derivedBlobs,
		Notifier:              b.projector,
		AssetResolver:         bgAssetResolver,
		TargetResolver:        b.deps.LibraryTargetResolver,
		ExternalSubtitleStore: b.deps.ExternalSubtitleStore,
		AssetItemIDResolver:   pipelines.AssetItemIDResolver,
		StagePreviews:         stagePreviewStore,
		Analyzer:              pipelines.Analyzer,
		Subtitles:             pipelines.Subtitles,
		HeadCache:             headCache,
	}
	if b.deps.Pools != nil && b.deps.Pools.Background != nil {
		bgPool := b.deps.Pools.Background
		gcTargets := []blob.GCTarget{
			{Name: "derived", Store: b.derivedBlobs},
			{Name: "imported_artwork", Store: b.importedArtwork},
			{Name: "custom", Store: b.customBlobs},
		}
		handlerDeps.BlobGC = func(gcCtx context.Context) (blob.GCStats, error) {
			pruneStats, pruneErr := blob.PruneStalePGState(gcCtx, bgPool, b.nowFn().UTC(), blob.DefaultMissingAssetRetention)
			if pruneErr != nil {
				return blob.GCStats{}, pruneErr
			}
			if b.logger != nil && (pruneStats.MissingAssetsDeleted > 0 || pruneStats.OrphanVersionsDeleted > 0 || pruneStats.OrphanEntitiesDeleted > 0) {
				b.logger.Info("blob gc pruned stale pg state",
					"missing_assets_deleted", pruneStats.MissingAssetsDeleted,
					"orphan_versions_deleted", pruneStats.OrphanVersionsDeleted,
					"orphan_entities_deleted", pruneStats.OrphanEntitiesDeleted,
				)
			}
			return blob.RunGC(gcCtx, blob.GCConfig{
				LiveKeys: func(lkCtx context.Context) (map[string]struct{}, error) {
					return blob.CollectPGLiveBlobKeys(lkCtx, bgPool)
				},
				Targets:    gcTargets,
				MinAge:     blob.DefaultGCMinAge,
				Now:        b.nowFn,
				PauseCheck: b.pressure.active,
				Logger:     b.logger,
			})
		}
	}
	if pipelines.AutoMediaRepo != nil {
		b.autoMediaSweeper = media.NewAutoMediaSweeper(pipelines.AutoMediaRepo, media.AutoMediaSweeperConfig{
			WaitForScrape:    strings.TrimSpace(b.cfg.TMDBAPIKey) != "",
			PlaybackPressure: b.pressure.active,
			BGPool:           bgCPUPool,
			RangeProxy:       b.mediaPlane.RangeProxy(),
			DerivedBlobs:     b.derivedBlobs,
			Artwork:          b.metadata,
			TargetResolver:   b.deps.LibraryTargetResolver,
			Catalog:          b.catalog,
			Notifier:         b.projector,
			Logger:           b.logger,
		})
	}
	if hasSweepRepo {
		b.sweeper = ingest.NewAssetLocalIngestSweeper(sweepRepo, ingest.LocalIngestSweeperConfig{
			PlaybackPressure: b.pressure.active,
			Logger:           b.logger,
			Process: func(sweepCtx context.Context, asset ingest.PendingLocalIngestAsset) error {
				err := handlers.RunAssetLocalIngest(sweepCtx, handlerDeps, asset.ToPayload())
				if err == nil && b.autoMediaSweeper != nil {
					b.autoMediaSweeper.Wake()
				}
				return err
			},
		})
	}
	if hasMetaSweepRepo && strings.TrimSpace(b.cfg.TMDBAPIKey) != "" && b.metadata != nil {
		tmdbLang := b.cfg.TMDBLanguage
		b.metaSweeper = metadata.NewMetadataScrapeSweeper(metaSweepRepo, metadata.MetadataScrapeSweeperConfig{
			PlaybackPressure: b.pressure.active,
			Logger:           b.logger,
			Process: func(sweepCtx context.Context, item metadata.PendingMetadataScrapeItem) error {
				_, err := b.metadata.RunScraper(sweepCtx, item.ItemID, "tmdb", metadata.BuildScrapeRequest(item, tmdbLang))
				if b.autoMediaSweeper != nil {
					b.autoMediaSweeper.Wake()
				}
				return err
			},
		})
	}
	handlers.RegisterAll(handlerDeps)

	if mediaProber != nil && probeRepo != nil {
		b.onDemandProbe = pipelines.Analyzer.OnDemandProbeItem
	}
}

func (b *nodeBuilder) buildEdgeHandlers() {
	loginRLCfg := identity.DefaultLoginRateLimiterConfig()
	loginRLCfg.TrustedProxies = b.cfg.TrustedProxies
	loginRLCfg.Now = b.nowFn
	loginLimiter := identity.NewLoginRateLimiter(loginRLCfg)

	var mediaCurator apiv1.MediaCurator
	if b.deps.CuratorStore != nil {
		mediaCurator = apiv1.NewMediaCurator(b.deps.CuratorStore, b.customBlobs, b.catalog, b.projector)
	}

	// Single shared SessionFacade used by both Native /api/v1 and Emby compat adapter.
	sharedFacade := playback.NewSessionFacade(playback.FacadeConfig{
		Catalog:                   b.catalog,
		Playstate:                 b.playstate,
		Tickets:                   b.mediaPlane,
		Diagnostics:               b.diagnostics,
		ReleaseSession:            b.scheduler.ReleaseSession,
		ReleaseSessionIntent:      b.scheduler.ReleaseSessionIntent,
		ServerVideoCodecsProvider: b.codecProvider.Codecs,
		GridDurationMS:            b.cfg.TranscodeGridMS,
		TicketTTL:                 ticket.DefaultTTL,
		Now:                       b.nowFn,
	})
	if b.onDemandProbe != nil {
		sharedFacade.SetOnDemandProber(b.onDemandProbe)
	}
	b.playbackSink.Store(sharedFacade)

	httpStats := obs.NewHTTPMetrics()
	pgPoolStats, healthChecker, mediaDiag := buildPGAdminProviders(b.deps, b.jobsRunner, b.projector)

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		NodeID:         b.cfg.NodeID,
		Logger:         b.logger,
		MetricsToken:   b.cfg.MetricsToken,
		WebhookToken:   b.cfg.WebhookToken,
		TrustedProxies: b.cfg.TrustedProxies,
		Identity:       b.identity,
		Playstate:      b.playstate,
		Jobs:           b.jobsRunner,
		JobsQueue:      b.deps.JobQueue,
		Metadata:       b.metadata,
		IdentityGraph:  b.catalog,
		Libraries:      b.deps.LibraryAdmin,
		AutoMedia:      b.autoMediaSweeper,
		OnLibraryDeleted: func(libraryID int64) {
			b.catalog.RemoveLibrary(libraryID)
		},
		StopPlaybackSession: func(stopCtx context.Context, sessionID int64) error {
			b.scheduler.ReleaseSession(sessionID)
			b.playstate.ClearActiveStream(stopCtx, sessionID)
			return nil
		},
		SegmentStats:     b.segments,
		SchedulerStats:   b.scheduler,
		CatalogStats:     b.catalog,
		HTTPMetrics:      httpStats,
		PGPoolStats:      pgPoolStats,
		Diagnostics:      b.diagnostics,
		MediaDiagnostics: mediaDiag,
		HealthChecker:    healthChecker,
		Now:              b.nowFn,
	})

	b.apiV1 = apiv1.NewHandler(apiv1.Config{
		NodeID:           b.cfg.NodeID,
		Identity:         b.identity,
		LoginRateLimiter: loginLimiter,
		Catalog:          b.catalog,
		Collections:      b.collections,
		Playstate:        b.playstate,
		MediaPlane:       b.mediaPlane,
		PlaybackFacade:   sharedFacade,
		Curator:          mediaCurator,
		Auditor:          adminAPIHandler.Audit,
		Diagnostics:      b.diagnostics,
		OnEmbeddedSubtitlesNeeded: func(libraryID, itemID, assetID int64, relPath string, mediaRevision int32, streamIndices []int) {
			if b.jobsRunner == nil || len(streamIndices) == 0 {
				return
			}
			enqCtx, enqCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, _, _ = b.jobsRunner.Enqueue(enqCtx, jobs.EnqueueRequest{
				Kind:        jobs.KindSubtitleExtract,
				ResourceKey: fmt.Sprintf("lib:%d:asset:%s:rev:%d:embedded", libraryID, relPath, mediaRevision),
				Priority:    140,
				Payload: ingest.SubtitleExtractPayload{
					LibraryID:             libraryID,
					ItemID:                itemID,
					AssetID:               assetID,
					RelPath:               relPath,
					MediaRevision:         mediaRevision,
					EmbeddedStreamIndices: streamIndices,
				},
			})
			enqCancel()
		},
		GridDurationMS:    b.cfg.TranscodeGridMS,
		TrustedProxies:    b.cfg.TrustedProxies,
		WebAuthnRPID:      b.cfg.WebAuthnRPID,
		WebAuthnRPOrigins: b.cfg.WebAuthnRPOrigins,
		Now:               b.nowFn,
	})
	b.apiSink.Store(b.apiV1)

	var jobCacheTTL time.Duration
	if b.deps.Pools != nil && b.deps.Pools.Background != nil {
		jobCacheTTL = adminapi.DefaultExtendedJobStatsCacheTTL
	}
	adminAPIHandler.SetExtendedOpsMetrics(adminapi.NewExtendedOpsMetricsCollector(adminapi.ExtendedOpsMetricsConfig{
		SearchClient: b.searchRuntime.Client,
		SearchSyncer: b.searchRuntime.Syncer,
		JobQueue:     b.deps.JobQueue,
		JobCacheTTL:  jobCacheTTL,
		Now:          b.nowFn,
	}))

	var embyHandler http.Handler
	if b.cfg.EnableEmby {
		embyAdapter := emby.NewAdapter(emby.Config{
			ServerName:       "Goby",
			ListenAddr:       b.cfg.ListenAddr,
			TrustedProxies:   b.cfg.TrustedProxies,
			Identity:         b.identity,
			LoginRateLimiter: loginLimiter,
			Catalog:          b.catalog,
			Collections:      b.collections,
			Playstate:        b.playstate,
			MediaPlane:       b.mediaPlane,
			PlaybackFacade:   sharedFacade,
			Diagnostics:      b.diagnostics,
			ReleaseSession:   b.scheduler.ReleaseSession,
			Now:              b.nowFn,
		})
		b.embyAdapter = embyAdapter
		embyHandler = embyAdapter.Handler()
		b.lc.Add("emby", embyAdapter.Start, nil)
	}

	b.primaryHandler = router.AssembleHandlers(router.AssemblyConfig{
		EnableEmby:     b.cfg.EnableEmby,
		ServeUI:        b.cfg.ServeUI,
		UIDir:          b.cfg.UIDir,
		TrustedProxies: b.cfg.TrustedProxies,
		Admin:          adminAPIHandler.Routes(),
		APIV1:          b.apiV1.Routes(),
		Media:          b.mediaPlane.Handler(),
		Emby:           embyHandler,
		HTTPStats:      httpStats,
		Logger:         b.logger,
	})
}

func (b *nodeBuilder) addWorkerHook(name string, start func(context.Context), stop func()) {
	var started atomic.Bool
	b.lc.Add(name,
		func(ctx context.Context) error {
			started.Store(true)
			start(ctx)
			return nil
		},
		func(context.Context) error {
			if started.Swap(false) {
				stop()
			}
			return nil
		},
	)
}

func (b *nodeBuilder) registerWorkerLifecycle() {
	// Register late-starting / early-stopping lifecycle hooks in exact FIFO start / LIFO close order:
	// On Close: edge streams close -> HTTP drains -> playstate flushes -> sweepers & jobs stop -> pools close.
	if b.sweeper != nil {
		b.addWorkerHook("local_ingest_sweeper", b.sweeper.Start, b.sweeper.Stop)
	}
	if b.metaSweeper != nil {
		b.addWorkerHook("metadata_scrape_sweeper", b.metaSweeper.Start, b.metaSweeper.Stop)
	}
	if b.autoMediaSweeper != nil {
		b.addWorkerHook("auto_media_sweeper", b.autoMediaSweeper.Start, b.autoMediaSweeper.Stop)
	}
	if b.deps.Pools != nil && b.deps.Pools.Background != nil && b.deps.JobQueue != nil {
		var (
			gcStopCh chan struct{}
			gcWG     sync.WaitGroup
		)
		b.addWorkerHook("blob_gc_scheduler",
			func(runCtx context.Context) {
				gcStopCh = make(chan struct{})
				gcWG.Add(1)
				go func() {
					defer gcWG.Done()
					const (
						initialDelay = time.Hour
						gcInterval   = 24 * time.Hour
					)
					timer := time.NewTimer(initialDelay)
					defer timer.Stop()
					for {
						select {
						case <-runCtx.Done():
							return
						case <-gcStopCh:
							return
						case <-timer.C:
							if _, _, err := b.deps.JobQueue.Enqueue(runCtx, jobs.EnqueueRequest{
								Kind:        jobs.KindBlobGC,
								ResourceKey: "blob_gc:global",
								Priority:    -10,
							}); err == nil && b.jobsRunner != nil {
								b.jobsRunner.Wake()
							}
							timer.Reset(gcInterval)
						}
					}
				}()
			},
			func() {
				if gcStopCh != nil {
					close(gcStopCh)
					gcWG.Wait()
				}
			},
		)
	}
	b.addWorkerHook("jobs", b.jobsRunner.Start, b.jobsRunner.Stop)
	var psStarted atomic.Bool
	b.lc.Add("playstate",
		func(ctx context.Context) error {
			psStarted.Store(true)
			b.playstate.Start(ctx)
			return nil
		},
		func(ctx context.Context) error {
			if psStarted.Swap(false) {
				b.playstate.Stop()
			} else {
				_ = b.playstate.Flush(ctx)
			}
			return nil
		},
	)
}

func buildPGAdminProviders(
	deps Dependencies,
	jobsRunner *jobs.Runner,
	notifier catalog.CatalogNotifier,
) (adminapi.PGPoolStatsProvider, func(context.Context) error, adminapi.MediaDiagnosticsAdmin) {
	if deps.Pools == nil {
		return nil, nil, nil
	}
	pools := deps.Pools
	pgPoolStats := adminapi.PGPoolStatsFunc(func() []adminapi.PGPoolStatsSnapshot {
		raw := pools.Stats()
		out := make([]adminapi.PGPoolStatsSnapshot, len(raw))
		for i, s := range raw {
			out[i] = adminapi.PGPoolStatsSnapshot{
				Pool:          s.Pool,
				AcquiredConns: s.AcquiredConns,
				IdleConns:     s.IdleConns,
				TotalConns:    s.TotalConns,
				MaxConns:      s.MaxConns,
			}
		}
		return out
	})
	var healthChecker func(context.Context) error
	if pools.Foreground != nil {
		fgPool := pools.Foreground
		healthChecker = fgPool.Ping
	}
	var mediaDiag adminapi.MediaDiagnosticsAdmin
	diagPool := pools.Background
	if diagPool == nil {
		diagPool = pools.Foreground
	}
	if diagPool != nil {
		var invFn func(int64)
		fgInv, hasFGInv := deps.AssetResolver.(interface{ InvalidateAsset(int64) })
		bgInv, hasBGInv := deps.BGAssetResolver.(interface{ InvalidateAsset(int64) })
		if hasFGInv || hasBGInv {
			invFn = func(assetID int64) {
				if hasFGInv {
					fgInv.InvalidateAsset(assetID)
				}
				if hasBGInv && deps.BGAssetResolver != deps.AssetResolver {
					bgInv.InvalidateAsset(assetID)
				}
			}
		}
		mediaDiag = adminapi.NewMediaDiagnosticsAdmin(
			catalogdiag.NewDiagnosticsStore(diagPool),
			jobsRunner,
			invFn,
			notifier,
		)
	}
	return pgPoolStats, healthChecker, mediaDiag
}

// Handler returns the primary HTTP handler mounting /healthz, /admin/v1/*,
// /api/v1/*, /media/v1/*, and (when EnableEmby is true) the Emby adapter.
func (n *Node) Handler() http.Handler { return n.primaryHandler }

// PrimaryAddr returns the bound TCP address of the primary HTTP listener after Start,
// or empty string if no HTTP listener is running.
func (n *Node) PrimaryAddr() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.primaryLn == nil {
		return ""
	}
	return n.primaryLn.Addr().String()
}

// Identity returns the node's protocol-neutral identity service.
func (n *Node) Identity() *identity.Service { return n.identity }

// Catalog returns the node's sharded CQRS catalog service.
func (n *Node) Catalog() *catalog.Service { return n.catalog }

// Playstate returns the node's write-through playstate service.
func (n *Node) Playstate() *playstate.Service { return n.playstate }

// Metadata returns the node's canonical metadata service.
func (n *Node) Metadata() *metadata.Service { return n.metadata }

// Jobs returns the node's distributed job runner.
func (n *Node) Jobs() *jobs.Runner { return n.jobsRunner }

// MediaPlane returns the node's stateless media delivery service.
func (n *Node) MediaPlane() *mediaplane.Service { return n.mediaPlane }

// Scheduler returns the node's compute scheduler.
func (n *Node) Scheduler() *compute.Scheduler { return n.scheduler }

// LocalHardware returns the probed local GPU hardware matrix for single-node
// hardware transcoding (or a software matrix when GPU acceleration is disabled).
func (n *Node) LocalHardware() hwspec.HardwareMatrix {
	if n.helperRuntime == nil {
		return hwspec.HardwareMatrix{}
	}
	return n.helperRuntime.LocalHW
}

// WarmPoolStats returns live operational stats for the local resident Rust GPU
// helper pool when configured, or nil when disabled.
func (n *Node) WarmPoolStats() *gpupool.Stats {
	if n.helperRuntime == nil || n.helperRuntime.VideoPool == nil {
		return nil
	}
	st := n.helperRuntime.VideoPool.Stats()
	return &st
}
