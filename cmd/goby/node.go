package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

	TranscodeRunner       compute.BackendRunner
	LocalHardware         *hwspec.HardwareMatrix
	SchedulerConfig       compute.SchedulerConfig
	Prober                ingest.Prober
	LibraryTargetResolver media.LibraryTargetResolver
	ExternalSubtitleStore media.ExternalSubtitleStore
	RemuxEngine           mediaplane.RemuxEngine
	LibraryAdmin          adminapi.LibraryAdmin
	SetupLock             adminapi.SetupLock

	PlaystateConfig playstate.Config
	JobsConfig      jobs.RunnerConfig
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

// NewNode constructs a homogeneous stateless Node from cfg and injected deps
// using a top-down DAG wired through an in-process typed eventBus and managed
// by a strict LIFO lifecycleGroup.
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

	lc := &lifecycleGroup{}
	ok := false
	defer func() {
		if !ok {
			_ = lc.Close(context.Background())
		}
	}()

	bus := newEventBus()
	pressure := &pressureRegistry{}

	customBlobs, derivedBlobs, err := resolveNodeBlobs(cfg, deps)
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}

	signer := deps.TicketSigner
	if signer == nil {
		signer, err = identity.BuildTicketSigner(cfg.TicketSecret, cfg.TicketPreviousSecret)
		if err != nil {
			return nil, fmt.Errorf("goby-next: %w", err)
		}
	}

	segStack, err := segcache.BuildStack(segcache.StackConfig{
		Base:     deps.Segments,
		MaxBytes: int64(cfg.SegCacheMaxMB) << 20,
		SpillDir: cfg.SegCacheSpillDir,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}
	lc.AddCloser("segcache", segStack.Close)
	segments := segStack.Store

	// 1. Identity & Catalog core
	identityRepo := deps.IdentityRepo
	if identityRepo == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		if deps.Pools.Background != nil {
			identityRepo = identity.NewPGRepositoryWithMaintenance(deps.Pools.Foreground, deps.Pools.Background)
		} else {
			identityRepo = identity.NewPGRepository(deps.Pools.Foreground)
		}
	}
	idOpts := append([]identity.Option{identity.WithClock(nowFn)}, deps.IdentityOpts...)
	identitySvc := identity.NewService(identityRepo, idOpts...)
	identitySvc.OnRevocation(func(ev identity.RevocationEntry) { publish(bus, ev) })
	lc.Add("identity",
		func(ctx context.Context) error {
			if err := identitySvc.WarmRevocations(ctx); err != nil {
				return err
			}
			identitySvc.StartPruneLoop(ctx, 0)
			return nil
		},
		func(context.Context) error { return identitySvc.Close() },
	)

	catalogSvc := catalog.NewService(deps.CatalogRepo)
	lc.Add("catalog", catalogSvc.RefreshAll, nil)

	searchRuntime := catalog.NewSearchRuntime(catalog.SearchRuntimeConfig{
		NodeID:      cfg.NodeID,
		BinPath:     cfg.SearchBin,
		IndexDir:    cfg.SearchIndexDir,
		SearchStore: deps.SearchCatalogRepo,
		CatalogRepo: deps.CatalogRepo,
		Catalog:     catalogSvc,
		Logger:      logger,
	})
	subscribe(bus, func(delta catalog.CatalogDelta) {
		searchRuntime.Syncer.EnqueueDelta(delta)
	})
	lc.Add("search",
		func(ctx context.Context) error { searchRuntime.Start(ctx); return nil },
		searchRuntime.Close,
	)

	projector := media.NewCatalogProjector(media.CatalogSyncConfig{
		NodeID:        cfg.NodeID,
		Catalog:       catalogSvc,
		AssetResolver: deps.AssetResolver,
		OnProjected: func(batch catalog.CatalogProjectionBatch) {
			publish(bus, batch)
		},
		OnSearchDelta: func(delta catalog.CatalogDelta) {
			publish(bus, delta)
		},
		Logger: logger,
	})
	catalogSvc.SetCatalogNotifier(projector)
	if setter, ok := deps.LibraryAdmin.(interface{ SetCatalogNotifier(catalog.CatalogNotifier) }); ok {
		setter.SetCatalogNotifier(projector)
	}

	// 2. Collections, Playstate & Metadata
	collectionsRepo := deps.CollectionsRepo
	if collectionsRepo == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		collectionsRepo = collections.NewPGRepository(deps.Pools.Foreground)
	}
	collectionsSvc := collections.NewService(collectionsRepo)
	collectionsSvc.SetClock(nowFn)

	psStore := deps.PlaystateStore
	if psStore == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		psStore = playstate.NewPGStoreWithMaintenance(deps.Pools.Foreground, deps.Pools.Background)
	}
	psCfg := deps.PlaystateConfig
	if psCfg.NodeID == "" {
		psCfg.NodeID = cfg.NodeID
	}
	if psCfg.RetentionDays <= 0 && cfg.RetentionDays > 0 {
		psCfg.RetentionDays = cfg.RetentionDays
	}
	playstateSvc := playstate.NewService(psStore, psCfg)
	catalogSvc.SetPlaystateOverlay(playstateSvc.LiveOverlay())
	playstateSvc.OnDelta(func(st playstate.ItemState) {
		catalogSvc.BumpUserPlaystateGen(st.UserID)
		publish(bus, st)
	})
	playstateSvc.OnProgressDelta(func(delta playstate.ProgressDelta) {
		if delta.Transition {
			catalogSvc.BumpUserPlaystateGen(delta.UserID)
		}
	})
	playstateSvc.OnLiveSessionChanged(func() {
		publish(bus, liveSessionsChangedEvent{})
	})

	metaRepo := deps.MetadataRepo
	if metaRepo == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		metaRepo = metadata.NewPGRepository(deps.Pools.Foreground)
	}
	metadataSvc := metadata.NewService(metaRepo, customBlobs, metadata.WithCatalogDeltaHook(func(evCtx context.Context, ev metadata.CatalogDeltaEvent) {
		projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
			LibraryID: ev.LibraryID,
			ItemIDs:   []int64{ev.ItemID},
			Reason:    ev.Reason,
		})
	}))
	metaReg, err := metadata.NewDefaultRegistry(cfg.metadataRegistryConfig())
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}
	if err := metaReg.Register(metadataSvc); err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}

	// 3. Compute Runtime, Scheduler, Fonts & MediaPlane
	helperRT := compute.BuildHelperPoolsAndRunner(compute.HelperRuntimeConfig{
		NodeID:           cfg.NodeID,
		HelperBin:        cfg.HelperBin,
		HelperArgs:       cfg.HelperArgs,
		HWBackend:        cfg.HWBackend,
		HWDevice:         cfg.HWDevice,
		LocalHardware:    deps.LocalHardware,
		GPUCacheDir:      cfg.GPUCacheDir,
		WarmPoolSize:     cfg.WarmPoolSize,
		MaxJobsPerHelper: cfg.MaxJobsPerHelper,
		TranscodeRunner:  deps.TranscodeRunner,
		Now:              nowFn,
		Logger:           logger,
	})
	lc.Add("helper_runtime",
		func(ctx context.Context) error { helperRT.Start(ctx); return nil },
		helperRT.Close,
	)

	codecProvider := compute.NewServerVideoCodecProvider(helperRT.LocalSWEncoders, helperRT.LocalHW)
	lc.AddCloser("codec_provider", func(context.Context) error { codecProvider.Close(); return nil })

	schedCfg := deps.SchedulerConfig
	if schedCfg.MaxPoolSlots <= 0 && cfg.MaxPoolSlots > 0 {
		schedCfg.MaxPoolSlots = cfg.MaxPoolSlots
	}
	if schedCfg.MaxPoolSlots <= 0 && helperRT.VideoPool != nil {
		schedCfg.MaxPoolSlots = helperRT.VideoPool.PoolSize()
	}
	if schedCfg.QueueTimeout <= 0 && cfg.QueueTimeout > 0 {
		schedCfg.QueueTimeout = cfg.QueueTimeout
	}
	if schedCfg.NodeID == "" {
		schedCfg.NodeID = cfg.NodeID
	}
	scheduler, err := compute.NewScheduler(helperRT.Runner, segments, schedCfg)
	if err != nil {
		return nil, fmt.Errorf("goby-next: init compute scheduler: %w", err)
	}
	lc.AddCloser("scheduler", func(context.Context) error { return scheduler.Close() })
	pressure.add(scheduler.PlaybackPressure)

	var sharedFonts *mediaplane.SharedFontLibrary
	if helperRT.CPUPool != nil {
		sharedFonts, err = mediaplane.OpenSharedFontLibraryDeferred(cfg.FontDir)
		if err != nil {
			return nil, fmt.Errorf("goby-next: open shared font library: %w", err)
		}
		if sharedFonts != nil {
			cpuPool := helperRT.CPUPool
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
			lc.Add("shared_fonts",
				func(sctx context.Context) error {
					if serr := sharedFonts.Scan(sctx, bgFontScanner); serr != nil {
						return fmt.Errorf("goby-next: scan shared font library: %w", serr)
					}
					logger.Info("goby-next shared font library loaded", "dir", cfg.FontDir, "fonts", sharedFonts.Count())
					return nil
				},
				func(context.Context) error { return sharedFonts.Close() },
			)
		}
	} else {
		sharedFonts, err = mediaplane.OpenSharedFontLibrary(cfg.FontDir)
		if err != nil {
			return nil, fmt.Errorf("goby-next: open shared font library: %w", err)
		}
		if sharedFonts != nil {
			lc.AddCloser("shared_fonts", func(context.Context) error { return sharedFonts.Close() })
			logger.Info("goby-next shared font library loaded", "dir", cfg.FontDir, "fonts", sharedFonts.Count())
		}
	}

	transcodeAdapter := mediaplane.NewTranscodeAdapter(mediaplane.TranscodeAdapterConfig{
		Scheduler:    scheduler,
		CustomBlobs:  customBlobs,
		DerivedBlobs: derivedBlobs,
		SharedFonts:  sharedFonts,
		Now:          nowFn,
		Logger:       logger,
	})

	diagnostics := playback.NewDecisionLog(256)
	mediaPlaneSvc, err := mediaplane.NewService(mediaplane.Config{
		BlockCacheMaxInFlightBytes:      int64(cfg.OriginInFlightMB) << 20,
		BlockCacheMaxForegroundRequests: cfg.OriginRequests,
		MediaInFlightMaxBytes:           int64(cfg.RemuxInFlightMB) << 20,
		MaxDownloadsPerUser:             cfg.MaxDownloadsPerUser,
		MaxBandwidthBytesPerSec:         int64(cfg.MaxBandwidthMBps) << 20,
		Diagnostics:                     diagnostics,
		Signer:                          signer,
		Revocations:                     identitySvc.RevocationCache(),
		Assets:                          deps.AssetResolver,
		Segments:                        segments,
		CustomBlobs:                     customBlobs,
		DerivedBlobs:                    derivedBlobs,
		SharedFonts:                     sharedFonts,
		Transcoder:                      transcodeAdapter,
		GridDurationMS:                  cfg.TranscodeGridMS,
		Now:                             nowFn,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: init mediaplane: %w", err)
	}
	lc.AddCloser("mediaplane", func(context.Context) error { return mediaPlaneSvc.Close() })
	pressure.add(mediaPlaneSvc.IOPressure)

	if helperRT.CPUPool != nil {
		cpuPool := helperRT.CPUPool
		mediaPlaneSvc.SetExternalResizer(func(rctx context.Context, src []byte, width, height, quality int, format string) ([]byte, string, error) {
			return media.ResizeImage(rctx, cpuPool, src, width, height, quality, format)
		})
		mediaPlaneSvc.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			return media.SubsetFont(rctx, cpuPool, src, faceIndex, codepoints, outputFormat)
		})
		mediaPlaneSvc.SetExternalFontFileSubsetter(func(rctx context.Context, inFile *os.File, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			return media.SubsetFontFile(rctx, cpuPool, inFile, faceIndex, codepoints, outputFormat)
		})
		mediaPlaneSvc.SetExternalFontNameScanner(func(rctx context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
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
	remuxEngine := deps.RemuxEngine
	if remuxEngine == nil && helperRT.CPUPool != nil {
		remuxEngine = media.NewRustRemuxEngine(helperRT.CPUPool)
	}
	mediaPlaneSvc.SetRemuxEngine(remuxEngine)

	// 4. Jobs Runner & Ingest Scanner
	jobQueue := deps.JobQueue
	if jobQueue == nil && deps.Pools != nil {
		if deps.Pools.Background != nil {
			jobQueue = jobs.NewPGQueue(deps.Pools.Background)
		} else if deps.Pools.Foreground != nil {
			jobQueue = jobs.NewPGQueue(deps.Pools.Foreground)
		}
	}
	mediaProber := deps.Prober
	if helperRT.CPUPool != nil {
		mediaProber = media.NewRustMediaProber(helperRT.CPUPool, mediaProber)
	}
	probeRepo, _ := deps.IngestRepo.(ingest.AssetProbeRepository)

	jobsCfg := deps.JobsConfig
	priorClaimLimit := jobsCfg.ClaimLimit
	jobsCfg.ClaimLimit = func(maxJobs int) int {
		if scheduler.PlaybackPressure() {
			return 0
		}
		if priorClaimLimit != nil {
			return priorClaimLimit(maxJobs)
		}
		return maxJobs
	}
	if jobsCfg.NodeID == "" {
		jobsCfg.NodeID = cfg.NodeID
	}
	if jobsCfg.PlaybackPressure != nil {
		pressure.add(jobsCfg.PlaybackPressure)
	}
	jobsCfg.PlaybackPressure = pressure.active
	jobsRunner := jobs.NewRunner(jobQueue, jobsCfg)
	jobsRunner.OnChanged(func() { publish(bus, jobsChangedEvent{}) })

	sweepRepo, hasSweepRepo := deps.IngestRepo.(ingest.LocalIngestSweepRepository)
	var localIngestSweeper *ingest.AssetLocalIngestSweeper

	scannerCfg := ingest.ScannerConfig{
		DeferProbeOnlyToSweeper: hasSweepRepo,
		OnCatalogDelta: func(evCtx context.Context, ev ingest.CatalogDeltaEvent) {
			projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID:     ev.LibraryID,
				ItemIDs:       ev.ItemIDs,
				Upserted:      ev.Upserted,
				MarkedMissing: ev.MarkedMissing,
			})
		},
		OnJobsEnqueued: jobsRunner.Wake,
		OnLocalIngestPending: func() {
			if localIngestSweeper != nil {
				localIngestSweeper.Wake()
			}
		},
	}
	scanner := ingest.NewScanner(deps.IngestRepo, jobQueue, mediaProber, scannerCfg)

	// 5. HTTP Edge Handlers (v1, admin, Emby)
	loginRLCfg := identity.DefaultLoginRateLimiterConfig()
	loginRLCfg.TrustedProxies = cfg.TrustedProxies
	loginRLCfg.Now = nowFn
	loginLimiter := identity.NewLoginRateLimiter(loginRLCfg)

	curatorStore := deps.CuratorStore
	if curatorStore == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		curatorStore = catalog.NewPGRepository(deps.Pools.Foreground)
	}
	var mediaCurator apiv1.MediaCurator
	if curatorStore != nil {
		mediaCurator = apiv1.NewMediaCurator(curatorStore, customBlobs, catalogSvc, projector)
	}

	apiV1Handler := apiv1.NewHandler(apiv1.Config{
		NodeID:                    cfg.NodeID,
		Identity:                  identitySvc,
		LoginRateLimiter:          loginLimiter,
		Catalog:                   catalogSvc,
		Collections:               collectionsSvc,
		Playstate:                 playstateSvc,
		MediaPlane:                mediaPlaneSvc,
		Curator:                   mediaCurator,
		Diagnostics:               diagnostics,
		ReleaseSession:            scheduler.ReleaseSession,
		ReleaseSessionIntent:      scheduler.ReleaseSessionIntent,
		ServerVideoCodecsProvider: codecProvider.Codecs,
		GridDurationMS:            cfg.TranscodeGridMS,
		Now:                       nowFn,
	})
	lc.AddCloser("api_v1", func(context.Context) error { return apiV1Handler.Close() })
	subscribe(bus, apiV1Handler.NotifyCatalogProjected)
	subscribe(bus, apiV1Handler.NotifyRevocation)
	subscribe(bus, apiV1Handler.NotifyPlaystateChanged)
	subscribe(bus, func(liveSessionsChangedEvent) { apiV1Handler.NotifyLiveSessionsChanged() })
	subscribe(bus, func(jobsChangedEvent) { apiV1Handler.NotifyJobsChanged() })

	httpStats := obs.NewHTTPMetrics()
	pgPoolStats, healthChecker, mediaDiag := buildPGAdminProviders(deps, jobsRunner, projector)

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		NodeID:        cfg.NodeID,
		Logger:        logger,
		MetricsToken:  cfg.MetricsToken,
		WebhookToken:  cfg.WebhookToken,
		Identity:      identitySvc,
		Playstate:     playstateSvc,
		Jobs:          jobsRunner,
		JobsQueue:     jobQueue,
		Metadata:      metadataSvc,
		IdentityGraph: catalogSvc,
		Libraries:     deps.LibraryAdmin,
		OnLibraryDeleted: func(libraryID int64) {
			catalogSvc.RemoveLibrary(libraryID)
		},
		StopPlaybackSession: func(stopCtx context.Context, sessionID int64) error {
			scheduler.ReleaseSession(sessionID)
			playstateSvc.ClearActiveStream(stopCtx, sessionID)
			return nil
		},
		SetupLock:        deps.SetupLock,
		SegmentStats:     segments,
		SchedulerStats:   scheduler,
		CatalogStats:     catalogSvc,
		HTTPMetrics:      httpStats,
		PGPoolStats:      pgPoolStats,
		Diagnostics:      diagnostics,
		MediaDiagnostics: mediaDiag,
		HealthChecker:    healthChecker,
		Now:              nowFn,
	})

	var embyAdapter *emby.Adapter
	var embyHandler http.Handler
	if cfg.EnableEmby {
		embyAdapter = emby.NewAdapter(emby.Config{
			ServerName:                "Goby",
			ListenAddr:                cfg.ListenAddr,
			ServerVideoCodecsProvider: codecProvider.Codecs,
			GridDurationMS:            cfg.TranscodeGridMS,
			TrustedProxies:            cfg.TrustedProxies,
			Identity:                  identitySvc,
			LoginRateLimiter:          loginLimiter,
			Catalog:                   catalogSvc,
			Collections:               collectionsSvc,
			Playstate:                 playstateSvc,
			MediaPlane:                mediaPlaneSvc,
			Diagnostics:               diagnostics,
			ReleaseSession:            scheduler.ReleaseSession,
			Now:                       nowFn,
		})
		embyHandler = embyAdapter.Handler()
		lc.Add("emby", embyAdapter.Start, func(context.Context) error { return embyAdapter.Close() })
	}

	primaryHandler := router.AssembleHandlers(router.AssemblyConfig{
		EnableEmby:     cfg.EnableEmby,
		ServeUI:        cfg.ServeUI,
		UIDir:          cfg.UIDir,
		TrustedProxies: cfg.TrustedProxies,
		Admin:          adminAPIHandler.Routes(),
		APIV1:          apiV1Handler.Routes(),
		Media:          mediaPlaneSvc.Handler(),
		Emby:           embyHandler,
		HTTPStats:      httpStats,
		Logger:         logger,
	})

	// 6. Media Pipelines, Extended Telemetry & Job Registration
	pCfg := media.PipelinesConfig{
		Logger:         logger,
		Blobs:          derivedBlobs,
		BGPool:         helperRT.CPUPool,
		Prober:         mediaProber,
		ProbeRepo:      probeRepo,
		TargetResolver: deps.LibraryTargetResolver,
		AssetResolver:  deps.AssetResolver,
		Catalog:        catalogSvc,
		Notifier:       projector,
		JobsRunner:     jobsRunner,
	}
	var jobCacheTTL time.Duration
	if deps.Pools != nil && deps.Pools.Background != nil {
		pCfg.BackgroundPG = deps.Pools.Background
		jobCacheTTL = adminapi.DefaultExtendedJobStatsCacheTTL
	}
	pipelines := media.BuildPipelines(pCfg)

	adminAPIHandler.SetExtendedOpsMetrics(adminapi.NewExtendedOpsMetricsCollector(adminapi.ExtendedOpsMetricsConfig{
		SearchClient:   searchRuntime.Client,
		SearchSyncer:   searchRuntime.Syncer,
		SearchRestarts: searchRuntime.Restarts,
		JobQueue:       jobQueue,
		JobCacheTTL:    jobCacheTTL,
		Now:            nowFn,
	}))
	if mediaProber != nil && probeRepo != nil {
		apiV1Handler.SetOnDemandProber(pipelines.Analyzer.OnDemandProbeItem)
		if embyAdapter != nil {
			embyAdapter.SetOnDemandProber(pipelines.Analyzer.OnDemandProbeItem)
		}
	}

	handlerDeps := handlers.Deps{
		NodeID:                cfg.NodeID,
		Logger:                logger,
		Now:                   nowFn,
		TMDBAPIKey:            cfg.TMDBAPIKey,
		TMDBLanguage:          cfg.TMDBLanguage,
		Runner:                jobsRunner,
		Scanner:               scanner,
		Catalog:               catalogSvc,
		Metadata:              metadataSvc,
		Blobs:                 derivedBlobs,
		Notifier:              projector,
		AssetResolver:         deps.AssetResolver,
		TargetResolver:        deps.LibraryTargetResolver,
		ExternalSubtitleStore: deps.ExternalSubtitleStore,
		AssetItemIDResolver:   pipelines.AssetItemIDResolver,
		Analyzer:              pipelines.Analyzer,
		Subtitles:             pipelines.Subtitles,
	}
	if hasSweepRepo {
		handlerDeps.LocalIngestMarker = sweepRepo.MarkLocalIngestRevision
		localIngestSweeper = ingest.NewAssetLocalIngestSweeper(sweepRepo, ingest.LocalIngestSweeperConfig{
			PlaybackPressure: pressure.active,
			Logger:           logger,
			Process: func(sweepCtx context.Context, asset ingest.PendingLocalIngestAsset) error {
				return handlers.RunAssetLocalIngest(sweepCtx, handlerDeps, ingest.AssetLocalIngestPayload{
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
	handlers.RegisterAll(handlerDeps)

	// Register late-starting / early-stopping lifecycle hooks in exact FIFO start / LIFO close order:
	// On Close: HTTP drains first -> playstate flushes dirty rows -> sweeper & jobsRunner stop -> adapters/pools close.
	if localIngestSweeper != nil {
		lc.Add("local_ingest_sweeper",
			func(ctx context.Context) error { localIngestSweeper.Start(ctx); return nil },
			func(context.Context) error {
				if lc.isStarted() {
					localIngestSweeper.Stop()
				}
				return nil
			},
		)
	}
	lc.Add("jobs",
		func(ctx context.Context) error { jobsRunner.Start(ctx); return nil },
		func(context.Context) error {
			if lc.isStarted() {
				jobsRunner.Stop()
			}
			return nil
		},
	)
	lc.Add("playstate",
		func(ctx context.Context) error { playstateSvc.Start(ctx); return nil },
		func(ctx context.Context) error {
			if lc.isStarted() {
				playstateSvc.Stop()
			} else {
				_ = playstateSvc.Flush(ctx)
			}
			return nil
		},
	)

	n := &Node{
		cfg:            cfg,
		logger:         logger,
		pools:          deps.Pools,
		customBlobs:    customBlobs,
		blobs:          derivedBlobs,
		segments:       segments,
		ticketSigner:   signer,
		helperRuntime:  helperRT,
		searchRuntime:  searchRuntime,
		identity:       identitySvc,
		catalog:        catalogSvc,
		playstate:      playstateSvc,
		metadata:       metadataSvc,
		scanner:        scanner,
		jobsRunner:     jobsRunner,
		scheduler:      scheduler,
		mediaPlane:     mediaPlaneSvc,
		apiV1:          apiV1Handler,
		primaryHandler: primaryHandler,
		lifecycle:      lc,
	}

	lc.Add("http_listener", n.startPrimaryListener, n.stopPrimaryListener)

	ok = true
	return n, nil
}

func resolveNodeBlobs(cfg Config, deps Dependencies) (custom, derived blob.Store, err error) {
	derived = deps.Blobs
	if deps.CustomBlobs != nil {
		if derived == nil {
			derived = blob.NewMemoryStore()
		}
		return deps.CustomBlobs, derived, nil
	}
	if deps.Pools != nil && (deps.Pools.Background != nil || deps.Pools.Foreground != nil) {
		customPool := deps.Pools.Background
		if customPool == nil {
			customPool = deps.Pools.Foreground
		}
		if derived == nil {
			if strings.TrimSpace(cfg.BlobDir) != "" {
				derived, err = blob.BuildStore(blob.StoreConfig{BlobDir: cfg.BlobDir})
				if err != nil {
					return nil, nil, err
				}
			} else {
				derived = blob.NewMemoryStore()
			}
		}
		var customStore blob.Store = blob.NewPGCustomBlobStore(customPool)
		if strings.TrimSpace(cfg.BlobDir) != "" {
			customStore, err = blob.NewDiskReadThroughCache(customStore, filepath.Join(cfg.BlobDir, "custom-cache"), blob.DefaultCustomBlobCacheMaxBytes)
			if err != nil {
				return nil, nil, err
			}
		}
		return customStore, derived, nil
	}
	if derived == nil {
		derived = blob.NewMemoryStore()
	}
	return derived, derived, nil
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
		if inv, ok := deps.AssetResolver.(interface{ InvalidateAsset(int64) }); ok {
			invFn = inv.InvalidateAsset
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
