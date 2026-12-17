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
				fgCatalogRepo = catalog.NewPGRepository(fg)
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
			bgPool := bg
			deps.LibraryTargetResolver = func(resolveCtx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
				return media.ResolveLibraryTarget(resolveCtx, bgPool, storageReg, libraryID)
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

func (d dualAssetInvalidator) InvalidateAsset(assetID int64) {
	if inv, ok := d.AssetResolver.(media.AssetCacheInvalidator); ok {
		inv.InvalidateAsset(assetID)
	}
	if inv, ok := d.secondary.(media.AssetCacheInvalidator); ok {
		inv.InvalidateAsset(assetID)
	}
}

func (d dualAssetInvalidator) InvalidateLibrary(libraryID int64) {
	if inv, ok := d.AssetResolver.(media.AssetCacheInvalidator); ok {
		inv.InvalidateLibrary(libraryID)
	}
	if inv, ok := d.secondary.(media.AssetCacheInvalidator); ok {
		inv.InvalidateLibrary(libraryID)
	}
}

func (d dualAssetInvalidator) InvalidateAll() {
	if inv, ok := d.AssetResolver.(media.AssetCacheInvalidator); ok {
		inv.InvalidateAll()
	}
	if inv, ok := d.secondary.(media.AssetCacheInvalidator); ok {
		inv.InvalidateAll()
	}
}

type nodeBuilder struct {
	cfg      Config
	deps     Dependencies
	logger   *slog.Logger
	nowFn    func() time.Time
	lc       *lifecycleGroup
	pressure pressureRegistry
	apiSink  atomic.Pointer[apiv1.Handler]

	// Stage 1: storage & catalog
	customBlobs         blob.Store
	derivedBlobs        blob.Store
	scrapedArtworkBlobs blob.Store
	signer              *ticket.Signer
	segments            segcache.Store
	identity            *identity.Service
	catalog             *catalog.Service
	searchRuntime       *catalog.SearchRuntime
	projector           *media.CatalogProjector
	collections         *collections.Service
	playstate           *playstate.Service
	metadata            *metadata.Service

	// Stage 2: compute & mediaplane
	helperRT      *compute.HelperRuntime
	codecProvider *compute.ServerVideoCodecProvider
	scheduler     *compute.Scheduler
	diagnostics   *playback.DecisionLog
	mediaPlane    *mediaplane.Service

	// Stage 3: background workers
	jobsRunner    *jobs.Runner
	scanner       *ingest.Scanner
	sweeper       *ingest.AssetLocalIngestSweeper
	metaSweeper   *metadata.MetadataScrapeSweeper
	onDemandProbe func(ctx context.Context, detail *catalog.ItemDetail) bool

	// Stage 4: edge handlers
	apiV1          *apiv1.Handler
	primaryHandler http.Handler
}

// NewNode constructs a homogeneous stateless Node from cfg and injected deps
// using a top-down 4-stage builder DAG managed by a strict LIFO lifecycleGroup.
func NewNode(cfg Config, deps Dependencies) (*Node, error) {
	cfg = cfg.withDefaults()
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

	ok = true
	return n, nil
}

func (b *nodeBuilder) buildStorageAndCatalog() error {
	var err error
	b.customBlobs, b.derivedBlobs, b.scrapedArtworkBlobs, err = resolveNodeBlobs(b.cfg, b.deps)
	if err != nil {
		return fmt.Errorf("goby: %w", err)
	}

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

	b.searchRuntime = catalog.NewSearchRuntime(catalog.SearchRuntimeConfig{
		NodeID:      b.cfg.NodeID,
		BinPath:     b.cfg.SearchBin,
		IndexDir:    b.cfg.SearchIndexDir,
		SearchStore: b.deps.SearchCatalogRepo,
		CatalogRepo: b.deps.CatalogRepo,
		Catalog:     b.catalog,
		Logger:      b.logger,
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
	b.playstate.OnLiveSessionChanged(func() {
		if h := b.apiSink.Load(); h != nil {
			h.NotifyLiveSessionsChanged()
		}
	})

	b.metadata = metadata.NewService(b.deps.MetadataRepo, b.customBlobs,
		metadata.WithDerivedBlobs(b.scrapedArtworkBlobs),
		metadata.WithCatalogDeltaHook(func(evCtx context.Context, ev metadata.CatalogDeltaEvent) {
			b.projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID: ev.LibraryID,
				ItemIDs:   []int64{ev.ItemID},
				Reason:    ev.Reason,
			})
		}),
	)
	metaReg, err := metadata.NewDefaultRegistry(b.cfg.metadataRegistryConfig())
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

	transcodeAdapter := mediaplane.NewTranscodeAdapter(mediaplane.TranscodeAdapterConfig{
		Scheduler:    b.scheduler,
		CustomBlobs:  b.customBlobs,
		DerivedBlobs: b.derivedBlobs,
		SharedFonts:  sharedFonts,
		Now:          b.nowFn,
		Logger:       b.logger,
	})

	mediaPlaneCustomBlobs := b.customBlobs
	if b.scrapedArtworkBlobs != nil {
		mediaPlaneCustomBlobs = &artworkReadFallbackStore{
			scraped: b.scrapedArtworkBlobs,
			custom:  b.customBlobs,
		}
	}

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
		CustomBlobs:                     mediaPlaneCustomBlobs,
		DerivedBlobs:                    b.derivedBlobs,
		SharedFonts:                     sharedFonts,
		Transcoder:                      transcodeAdapter,
		GridDurationMS:                  b.cfg.TranscodeGridMS,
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
		b.mediaPlane.SetExternalFontNameScanner(func(rctx context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
			var (
				out  media.RustScanFontNamesOutput
				serr error
			)
			if inFile != nil {
				out, serr = media.ScanFontNamesFile(rctx, cpuPool, inFile)
			} else {
				out, serr = media.ScanFontNames(rctx, cpuPool, data)
			}
			if serr != nil {
				return nil, false, serr
			}
			return out.SubtitleFaces(), out.Valid, nil
		})
	}
	remuxEngine := b.deps.RemuxEngine
	if remuxEngine == nil && b.helperRT.CPUPool != nil {
		remuxEngine = media.NewRustRemuxEngine(b.helperRT.CPUPool)
	}
	b.mediaPlane.SetRemuxEngine(remuxEngine)
	return nil
}

func (b *nodeBuilder) buildSharedFonts() (*mediaplane.SharedFontLibrary, error) {
	if b.helperRT.CPUPool == nil {
		sf, err := mediaplane.OpenSharedFontLibrary(b.cfg.FontDir)
		if err != nil {
			return nil, fmt.Errorf("goby: open shared font library: %w", err)
		}
		if sf != nil {
			b.lc.AddCloser("shared_fonts", func(context.Context) error { return sf.Close() })
			b.logger.Info("goby shared font library loaded", "dir", b.cfg.FontDir, "fonts", sf.Count())
		}
		return sf, nil
	}
	sf, err := mediaplane.OpenSharedFontLibraryDeferred(b.cfg.FontDir)
	if err != nil {
		return nil, fmt.Errorf("goby: open shared font library: %w", err)
	}
	if sf == nil {
		return nil, nil
	}
	cpuPool := b.helperRT.CPUPool
	bgFontScanner := func(sctx context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		var (
			out  media.RustScanFontNamesOutput
			serr error
		)
		if inFile != nil {
			out, serr = media.ScanFontNamesFileInLane(sctx, cpuPool, helperwire.LaneBackground, inFile)
		} else {
			out, serr = media.ScanFontNamesInLane(sctx, cpuPool, helperwire.LaneBackground, data)
		}
		if serr != nil {
			return nil, false, serr
		}
		return out.SubtitleFaces(), out.Valid, nil
	}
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
	mediaProber := b.deps.Prober
	if b.helperRT.CPUPool != nil {
		mediaProber = media.NewRustMediaProber(b.helperRT.CPUPool, mediaProber)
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

	sweepRepo, hasSweepRepo := b.deps.IngestRepo.(ingest.LocalIngestSweepRepository)
	metaSweepRepo, hasMetaSweepRepo := b.deps.MetadataRepo.(metadata.MetadataScrapeSweepRepository)
	b.scanner = ingest.NewScanner(b.deps.IngestRepo, b.deps.JobQueue, mediaProber, ingest.ScannerConfig{
		DeferProbeOnlyToSweeper:      hasSweepRepo,
		DeferMetadataScrapeToSweeper: hasMetaSweepRepo,
		OnCatalogDelta: func(evCtx context.Context, ev ingest.CatalogDeltaEvent) {
			b.projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID:     ev.LibraryID,
				ItemIDs:       ev.ItemIDs,
				Upserted:      ev.Upserted,
				MarkedMissing: ev.MarkedMissing,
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
		BGPool:         b.helperRT.CPUPool,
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
		Analyzer:              pipelines.Analyzer,
		Subtitles:             pipelines.Subtitles,
	}
	if hasSweepRepo {
		handlerDeps.LocalIngestMarker = sweepRepo.MarkLocalIngestRevision
		// AssetLocalIngestSweeper.processOne already calls MarkLocalIngestRevision
		// on success, so omit LocalIngestMarker inside the sweeper callback to
		// avoid double-writing media_assets.local_ingest_revision while preserving
		// revision marking for standalone durable KindAssetLocalIngest jobs.
		sweepHandlerDeps := handlerDeps
		sweepHandlerDeps.LocalIngestMarker = nil
		b.sweeper = ingest.NewAssetLocalIngestSweeper(sweepRepo, ingest.LocalIngestSweeperConfig{
			PlaybackPressure: b.pressure.active,
			Logger:           b.logger,
			Process: func(sweepCtx context.Context, asset ingest.PendingLocalIngestAsset) error {
				return handlers.RunAssetLocalIngest(sweepCtx, sweepHandlerDeps, ingest.AssetLocalIngestPayload{
					LibraryID:     asset.LibraryID,
					AssetID:       asset.AssetID,
					ItemID:        asset.ItemID,
					RelPath:       asset.RelPath,
					MediaRevision: asset.MediaRevision,
					NeedsProbe:    true,
				})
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
		GridDurationMS:   b.cfg.TranscodeGridMS,
		Now:              b.nowFn,
	})
	b.lc.AddCloser("api_v1", func(context.Context) error { return b.apiV1.Close() })
	b.apiSink.Store(b.apiV1)

	httpStats := obs.NewHTTPMetrics()
	pgPoolStats, healthChecker, mediaDiag := buildPGAdminProviders(b.deps, b.jobsRunner, b.projector)

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		NodeID:        b.cfg.NodeID,
		Logger:        b.logger,
		MetricsToken:  b.cfg.MetricsToken,
		WebhookToken:  b.cfg.WebhookToken,
		Identity:      b.identity,
		Playstate:     b.playstate,
		Jobs:          b.jobsRunner,
		JobsQueue:     b.deps.JobQueue,
		Metadata:      b.metadata,
		IdentityGraph: b.catalog,
		Libraries:     b.deps.LibraryAdmin,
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

	var jobCacheTTL time.Duration
	if b.deps.Pools != nil && b.deps.Pools.Background != nil {
		jobCacheTTL = adminapi.DefaultExtendedJobStatsCacheTTL
	}
	adminAPIHandler.SetExtendedOpsMetrics(adminapi.NewExtendedOpsMetricsCollector(adminapi.ExtendedOpsMetricsConfig{
		SearchClient:   b.searchRuntime.Client,
		SearchSyncer:   b.searchRuntime.Syncer,
		SearchRestarts: b.searchRuntime.Restarts,
		JobQueue:       b.deps.JobQueue,
		JobCacheTTL:    jobCacheTTL,
		Now:            b.nowFn,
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
		embyHandler = embyAdapter.Handler()
		b.lc.Add("emby", embyAdapter.Start, func(context.Context) error { return embyAdapter.Close() })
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

func (b *nodeBuilder) registerWorkerLifecycle() {
	// Register late-starting / early-stopping lifecycle hooks in exact FIFO start / LIFO close order:
	// On Close: HTTP drains first -> playstate flushes dirty rows -> sweeper & jobsRunner stop -> adapters/pools close.
	if b.sweeper != nil {
		b.lc.Add("local_ingest_sweeper",
			func(ctx context.Context) error { b.sweeper.Start(ctx); return nil },
			func(context.Context) error {
				if b.lc.isStarted() {
					b.sweeper.Stop()
				}
				return nil
			},
		)
	}
	if b.metaSweeper != nil {
		b.lc.Add("metadata_scrape_sweeper",
			func(ctx context.Context) error { b.metaSweeper.Start(ctx); return nil },
			func(context.Context) error {
				if b.lc.isStarted() {
					b.metaSweeper.Stop()
				}
				return nil
			},
		)
	}
	b.lc.Add("jobs",
		func(ctx context.Context) error { b.jobsRunner.Start(ctx); return nil },
		func(context.Context) error {
			if b.lc.isStarted() {
				b.jobsRunner.Stop()
			}
			return nil
		},
	)
	b.lc.Add("playstate",
		func(ctx context.Context) error { b.playstate.Start(ctx); return nil },
		func(ctx context.Context) error {
			if b.lc.isStarted() {
				b.playstate.Stop()
			} else {
				_ = b.playstate.Flush(ctx)
			}
			return nil
		},
	)
}

// artworkReadFallbackStore serves content-addressed artwork for mediaplane by
// checking local NVMe scraped artwork first (zero PG RTTs) and falling back to
// PG-backed customBlobs for irreplaceable admin-uploaded artwork and subtitles.
// Disposable media derivatives (subtitles/fonts/BIF in derivedBlobs) are never
// exposed on custom routes.
type artworkReadFallbackStore struct {
	scraped blob.Store
	custom  blob.Store
}

func (s *artworkReadFallbackStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	return s.custom.Put(ctx, r)
}

func (s *artworkReadFallbackStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if s.scraped != nil {
		if rc, sz, err := s.scraped.Get(ctx, key); err == nil {
			return rc, sz, nil
		} else if !errors.Is(err, blob.ErrNotFound) {
			return nil, 0, err
		}
	}
	return s.custom.Get(ctx, key)
}

func (s *artworkReadFallbackStore) Stat(ctx context.Context, key string) (blob.BlobInfo, error) {
	if s.scraped != nil {
		if info, err := s.scraped.Stat(ctx, key); err == nil {
			return info, nil
		} else if !errors.Is(err, blob.ErrNotFound) {
			return blob.BlobInfo{}, err
		}
	}
	return s.custom.Stat(ctx, key)
}

func (s *artworkReadFallbackStore) Delete(ctx context.Context, key string) error {
	return s.custom.Delete(ctx, key)
}

func (s *artworkReadFallbackStore) Walk(ctx context.Context, fn func(blob.BlobInfo) error) error {
	return s.custom.Walk(ctx, fn)
}

func resolveNodeBlobs(cfg Config, deps Dependencies) (custom, derived, scrapedArtwork blob.Store, err error) {
	derived = deps.Blobs
	if deps.CustomBlobs != nil {
		if derived == nil {
			derived = blob.NewMemoryStore()
		}
		return deps.CustomBlobs, derived, nil, nil
	}
	if deps.Pools != nil && (deps.Pools.Background != nil || deps.Pools.Foreground != nil) {
		customPool := deps.Pools.Background
		if customPool == nil {
			customPool = deps.Pools.Foreground
		}
		if strings.TrimSpace(cfg.BlobDir) != "" {
			customStore, builtDerived, buildErr := blob.BuildStores(blob.StoreConfig{BlobDir: cfg.BlobDir}, customPool)
			if buildErr != nil {
				return nil, nil, nil, buildErr
			}
			artStore, artErr := blob.NewLocalCAS(filepath.Join(cfg.BlobDir, "artwork"))
			if artErr != nil {
				return nil, nil, nil, fmt.Errorf("init scraped artwork blob store: %w", artErr)
			}
			if derived == nil {
				derived = builtDerived
			}
			return customStore, derived, artStore, nil
		}
		if derived == nil {
			derived = blob.NewMemoryStore()
		}
		return blob.NewPGCustomBlobStore(customPool), derived, nil, nil
	}
	if derived == nil {
		derived = blob.NewMemoryStore()
	}
	return derived, derived, nil, nil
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
