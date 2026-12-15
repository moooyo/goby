package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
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

	TranscodeRunner       compute.BackendRunner
	LocalHardware         *ffmpeg.HardwareMatrix
	SchedulerConfig       compute.SchedulerConfig
	Prober                ingest.Prober
	LibraryTargetResolver media.LibraryTargetResolver
	ExternalSubtitleStore media.ExternalSubtitleStore
	MediaIndexStore       media.MediaIndexStore
	MediaIndexBuilder     media.MediaIndexBuilder
	AssetLibraryResolver  func(ctx context.Context, assetID int64) (int64, bool)
	AssetItemResolver     func(ctx context.Context, assetID int64) (int64, bool)
	LibraryAdmin          adminapi.LibraryAdmin
	SetupLock             adminapi.SetupLock

	PlaystateConfig playstate.Config
	JobsConfig      jobs.RunnerConfig
}

// Node is a complete, homogeneous, stateless goby-next server node. Every node
// runs identical control, catalog CQRS, playstate, media delivery, and job
// runner logic with zero leader role split.
type Node struct {
	cfg    Config
	logger *slog.Logger

	pools        *pg.Pools
	ownsPools    bool
	ownedStorage *storage.BackendRegistry

	customBlobs   blob.Store
	blobs         blob.Store
	readBlobs     blob.Store
	segments      segcache.Store
	segStack      *segcache.Stack
	ticketSigner  *ticket.Signer
	codecProvider *compute.ServerVideoCodecProvider
	helperRuntime *compute.HelperRuntime
	localHW       ffmpeg.HardwareMatrix
	warmPool      *gpupool.Pool
	bgPool        *gpupool.Pool
	searchRuntime *catalog.SearchRuntime
	identity      *identity.Service
	catalog       *catalog.Service
	playstate     *playstate.Service
	metadata      *metadata.Service
	scanner       *ingest.Scanner
	jobsRunner    *jobs.Runner
	scheduler     *compute.Scheduler
	mediaPlane    *mediaplane.Service

	apiV1       *apiv1.Handler
	embyAdapter *emby.Adapter

	primaryHandler http.Handler

	mu         sync.Mutex
	started    bool
	closed     bool
	bgCancel   context.CancelFunc
	bgWG       sync.WaitGroup
	primaryLn  net.Listener
	primarySrv *http.Server
	srvWG      sync.WaitGroup
}

// NewNode constructs a homogeneous stateless Node from cfg and injected deps.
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

	customBlobs, derivedBlobs, readBlobs, err := resolveNodeBlobs(cfg, deps)
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}

	signer := deps.TicketSigner
	if signer == nil {
		var err error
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
	addCleanup(func() { _ = segStack.Close(context.Background()) })
	segments := segStack.Store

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
	addCleanup(func() { _ = identitySvc.Close() })

	catalogSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), deps.CatalogRepo)

	searchRuntime := catalog.NewSearchRuntime(catalog.SearchRuntimeConfig{
		NodeID:      cfg.NodeID,
		BinPath:     cfg.SearchBin,
		IndexDir:    cfg.SearchIndexDir,
		BlobDir:     cfg.BlobDir,
		SearchStore: deps.SearchCatalogRepo,
		CatalogRepo: deps.CatalogRepo,
		Catalog:     catalogSvc,
		Logger:      logger,
	})

	var apiV1Handler *apiv1.Handler
	projector := media.NewCatalogProjector(media.CatalogSyncConfig{
		NodeID:        cfg.NodeID,
		Catalog:       catalogSvc,
		AssetResolver: deps.AssetResolver,
		OnProjected: func(batch catalog.CatalogProjectionBatch) {
			apiV1Handler.NotifyCatalogProjected(batch)
		},
		OnSearchDelta: func(delta catalog.CatalogDelta) {
			searchRuntime.Syncer.EnqueueDelta(delta)
		},
		Logger: logger,
	})
	catalogSvc.SetCatalogNotifier(projector)
	if setter, ok := deps.LibraryAdmin.(interface{ SetCatalogNotifier(catalog.CatalogNotifier) }); ok {
		setter.SetCatalogNotifier(projector)
	}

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
	catalogSvc.SetPlaystateOverlay(newPlaystateOverlayAdapter(playstateSvc))
	playstateSvc.OnDelta(func(st playstate.ItemState) {
		catalogSvc.BumpUserPlaystateGen(st.UserID)
	})
	playstateSvc.OnProgressDelta(func(delta playstate.ProgressDelta) {
		catalogSvc.BumpUserPlaystateGen(delta.UserID)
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
	metaReg, err := metadata.NewDefaultRegistry(metadata.DefaultRegistryConfig{
		TMDBAPIKey:        cfg.TMDBAPIKey,
		TMDBLanguage:      cfg.TMDBLanguage,
		TMDBBaseURL:       cfg.TMDBBaseURL,
		TMDBImageBaseURL:  cfg.TMDBImageBaseURL,
		MetadataProviders: cfg.MetadataProviders,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}
	if err := metaReg.Register(metadataSvc); err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}

	helperRT := compute.BuildHelperPoolsAndRunner(compute.HelperRuntimeConfig{
		NodeID:           cfg.NodeID,
		HelperBin:        cfg.HelperBin,
		HelperArgs:       cfg.HelperArgs,
		HWBackend:        cfg.HWBackend,
		HWDevice:          cfg.HWDevice,
		LocalHardware:     deps.LocalHardware,
		GPUCacheDir:       cfg.GPUCacheDir,
		WarmPoolSize:      cfg.WarmPoolSize,
		MaxJobsPerHelper:  cfg.MaxJobsPerHelper,
		TranscodeRunner:   deps.TranscodeRunner,
		Now:               nowFn,
		Logger:            logger,
	})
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
	addCleanup(func() { _ = scheduler.Close() })

	sharedFonts, err := mediaplane.OpenSharedFontLibrary(cfg.FontDir)
	if err != nil {
		return nil, fmt.Errorf("goby-next: open shared font library: %w", err)
	}
	if sharedFonts != nil {
		addCleanup(func() { _ = sharedFonts.Close() })
		logger.Info("goby-next shared font library loaded", "dir", cfg.FontDir, "fonts", sharedFonts.Count())
	}

	transcodeAdapter := mediaplane.NewTranscodeAdapter(mediaplane.TranscodeAdapterConfig{
		Scheduler:   scheduler,
		Blobs:       readBlobs,
		SharedFonts: sharedFonts,
		Now:         nowFn,
		Logger:      logger,
	})

	jobQueue := deps.JobQueue
	if jobQueue == nil && deps.Pools != nil {
		if deps.Pools.Background != nil {
			jobQueue = jobs.NewPGQueue(deps.Pools.Background)
		} else if deps.Pools.Foreground != nil {
			jobQueue = jobs.NewPGQueue(deps.Pools.Foreground)
		}
	}
	mediaProber := deps.Prober
	if helperRT.BackgroundCPUPool != nil {
		mediaProber = media.NewRustMediaProber(helperRT.BackgroundCPUPool, mediaProber)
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
	var mediaPlaneSvc *mediaplane.Service
	priorPressure := jobsCfg.PlaybackPressure
	jobsCfg.PlaybackPressure = func() bool {
		return scheduler.PlaybackPressure() || mediaPlaneSvc.IOPressure() || (priorPressure != nil && priorPressure())
	}
	jobsRunner := jobs.NewRunner(jobQueue, jobsCfg)

	scanner := ingest.NewScanner(deps.IngestRepo, jobQueue, mediaProber, ingest.ScannerConfig{
		OnCatalogDelta: func(evCtx context.Context, ev ingest.CatalogDeltaEvent) {
			projector.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID:     ev.LibraryID,
				ItemIDs:       ev.ItemIDs,
				Upserted:      ev.Upserted,
				MarkedMissing: ev.MarkedMissing,
			})
		},
		OnJobsEnqueued: jobsRunner.Wake,
	})

	diagnostics := playback.NewDecisionLog(256)
	mediaPlaneSvc, err = mediaplane.NewService(mediaplane.Config{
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
		Blobs:                           readBlobs,
		SharedFonts:                     sharedFonts,
		Transcoder:                      transcodeAdapter,
		GridDurationMS:                  cfg.TranscodeGridMS,
		OnIndexMiss: handlers.OnIndexMiss(handlers.Deps{
			Runner: jobsRunner, Logger: logger, NodeID: cfg.NodeID, Blobs: derivedBlobs, MediaIndexStore: deps.MediaIndexStore,
			AssetResolver: deps.AssetResolver, Catalog: catalogSvc, Notifier: projector,
		}),
		Now: nowFn,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: init mediaplane: %w", err)
	}
	addCleanup(func() { _ = mediaPlaneSvc.Close() })
	if helperRT.InteractiveCPUPool != nil {
		interactiveCPU := helperRT.InteractiveCPUPool
		mediaPlaneSvc.SetExternalResizer(func(rctx context.Context, src []byte, width, height, quality int, format string) ([]byte, string, error) {
			return media.ResizeImage(rctx, interactiveCPU, src, width, height, quality, format)
		})
		mediaPlaneSvc.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			return media.SubsetFont(rctx, interactiveCPU, src, faceIndex, codepoints, outputFormat)
		})
	}
	interactiveIndexBuilder := deps.MediaIndexBuilder
	if interactiveIndexBuilder == nil {
		interactiveIndexBuilder = media.NewPureGoMediaIndexBuilder()
	}
	mediaPlaneSvc.SetMediaIndexBuilder(interactiveIndexBuilder)
	bgIndexBuilder := deps.MediaIndexBuilder
	if bgIndexBuilder == nil {
		bgIndexBuilder = media.NewPureGoMediaIndexBuilder()
	}

	codecProvider := compute.NewServerVideoCodecProvider(helperRT.LocalSWEncoders, helperRT.LocalHW)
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

	apiV1Handler = apiv1.NewHandler(apiv1.Config{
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
	apiV1Handler.SetTrustedProxies(cfg.TrustedProxies)
	identitySvc.OnRevocation(apiV1Handler.NotifyRevocation)
	playstateSvc.OnDelta(apiV1Handler.NotifyPlaystateChanged)
	playstateSvc.OnLiveSessionChanged(apiV1Handler.NotifyLiveSessionsChanged)
	jobsRunner.OnChanged(apiV1Handler.NotifyJobsChanged)

	httpStats := obs.NewHTTPMetrics()
	pgPoolStats, healthChecker, mediaDiag := buildPGAdminProviders(deps, jobsRunner, projector)

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		NodeID:          cfg.NodeID,
		Logger:          logger,
		MetricsToken:    cfg.MetricsToken,
		WebhookToken:    cfg.WebhookToken,
		Identity:        identitySvc,
		Playstate:       playstateSvc,
		Jobs:            jobsRunner,
		JobsQueue:       jobQueue,
		Metadata:        adminapi.NewMetadataAdmin(metadataSvc),
		IdentityGraph:   adminapi.NewIdentityGraphAdmin(catalogSvc),
		Libraries:       deps.LibraryAdmin,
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
		CatalogStats:     adminapi.NewCatalogMetricsProvider(catalogSvc),
		HTTPMetrics:      adminapi.NewHTTPMetricsProvider(httpStats),
		PGPoolStats:      pgPoolStats,
		IndexBlobStats:   adminapi.NewIndexBlobStatsProvider(mediaPlaneSvc),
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
	}

	primaryHandler := router.AssembleHandlers(router.AssemblyConfig{
		EnableEmby:     cfg.EnableEmby,
		ServeUI:        cfg.ServeUI,
		UIDir:          cfg.UIDir,
		MetricsToken:   cfg.MetricsToken,
		TrustedProxies: cfg.TrustedProxies,
		Identity:       identitySvc,
		Admin:          adminAPIHandler.Routes(),
		APIV1:          apiV1Handler.Routes(),
		Media:          mediaPlaneSvc.Handler(),
		Emby:           embyHandler,
		HTTPStats:      httpStats,
		Logger:         logger,
	})

	pCfg := media.PipelinesConfig{
		Logger:         logger,
		Blobs:          derivedBlobs,
		BGPool:         helperRT.BackgroundCPUPool,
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

	n := &Node{
		cfg:            cfg,
		logger:         logger,
		pools:          deps.Pools,
		customBlobs:    customBlobs,
		blobs:          derivedBlobs,
		readBlobs:      readBlobs,
		segments:       segments,
		segStack:       segStack,
		ticketSigner:   signer,
		codecProvider:  codecProvider,
		helperRuntime:  helperRT,
		localHW:        helperRT.LocalHW,
		warmPool:       helperRT.VideoPool,
		bgPool:         helperRT.BackgroundCPUPool,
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
		embyAdapter:    embyAdapter,
		primaryHandler: primaryHandler,
	}

	adminAPIHandler.SetExtendedOpsMetrics(adminapi.NewExtendedOpsMetricsCollector(adminapi.ExtendedOpsMetricsConfig{
		SearchClient:   searchRuntime.Client,
		SearchSyncer:   searchRuntime.Syncer,
		SearchRestarts: searchRuntime.Restarts,
		Identity:       identitySvc,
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

	handlers.RegisterAll(handlers.Deps{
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
		IndexBuilder:          bgIndexBuilder,
		TargetResolver:        deps.LibraryTargetResolver,
		ExternalSubtitleStore: deps.ExternalSubtitleStore,
		MediaIndexStore:       deps.MediaIndexStore,
		AssetItemIDResolver:   pipelines.AssetItemIDResolver,
		Analyzer:              pipelines.Analyzer,
		Subtitles:             pipelines.Subtitles,
	})

	ok = true
	return n, nil
}

func resolveNodeBlobs(cfg Config, deps Dependencies) (custom, derived, reader blob.Store, err error) {
	derived = deps.Blobs
	if deps.CustomBlobs != nil {
		if derived == nil {
			derived = blob.NewMemoryStore()
		}
		custom = deps.CustomBlobs
		return custom, derived, blob.NewLayeredStore(custom, derived), nil
	}
	if deps.Pools != nil && deps.Pools.Foreground != nil {
		if derived == nil {
			if strings.TrimSpace(cfg.BlobDir) != "" {
				derived, err = blob.BuildStore(blob.StoreConfig{BlobDir: cfg.BlobDir})
				if err != nil {
					return nil, nil, nil, err
				}
			} else {
				derived = blob.NewMemoryStore()
			}
		}
		custom = blob.NewPGCustomBlobStore(deps.Pools.Foreground)
		return custom, derived, blob.NewLayeredStore(custom, derived), nil
	}
	if derived == nil {
		derived = blob.NewMemoryStore()
	}
	return derived, derived, derived, nil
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
func (n *Node) LocalHardware() ffmpeg.HardwareMatrix { return n.localHW }

// WarmPoolStats returns live operational stats for the local resident Rust GPU
// helper pool when configured, or nil when running CLI FFmpeg only.
func (n *Node) WarmPoolStats() *gpupool.Stats {
	if n.warmPool == nil {
		return nil
	}
	st := n.warmPool.Stats()
	return &st
}

// playstateCatalogOverlay adapts *playstate.Service to catalog.LivePlaystateOverlay
// so catalog reads directly from playstate's authoritative 64-shard in-memory
// overlay with zero duplicate writes and zero package coupling.
type playstateCatalogOverlay struct {
	svc *playstate.Service
}

var _ catalog.LivePlaystateOverlay = (*playstateCatalogOverlay)(nil)

func newPlaystateOverlayAdapter(svc *playstate.Service) *playstateCatalogOverlay {
	return &playstateCatalogOverlay{svc: svc}
}

func catalogItemID(it *catalog.ItemSummary) int64 { return it.ID }

func toCatalogOverlayEntry(e playstate.OverlayEntry) catalog.PlaystateOverlayEntry {
	return catalog.PlaystateOverlayEntry{
		State: catalog.UserItemSummary{
			Watched:        e.State.Watched,
			PositionMS:     e.State.PositionMS,
			PlayCount:      e.State.PlayCount,
			Favorite:       e.State.Favorite,
			LastPlayedUnix: e.State.LastPlayedUnix,
		},
		ProgressOnly: e.ProgressOnly,
	}
}

func applyCatalogOverlayItem(it *catalog.ItemSummary, e playstate.OverlayEntry) {
	catalog.ApplyOverlayEntry(it, toCatalogOverlayEntry(e))
}

func (a *playstateCatalogOverlay) OverlayItem(userID, itemID int64, dst *catalog.UserItemSummary) bool {
	if a == nil || a.svc == nil || dst == nil {
		return false
	}
	entry, ok := a.svc.LookupOverlay(userID, itemID)
	if !ok {
		return false
	}
	if entry.ProgressOnly {
		if entry.State.LastPlayedUnix >= dst.LastPlayedUnix || dst.LastPlayedUnix == 0 {
			dst.PositionMS = entry.State.PositionMS
			dst.LastPlayedUnix = entry.State.LastPlayedUnix
			return true
		}
		return false
	}
	*dst = catalog.UserItemSummary{
		Watched:        entry.State.Watched,
		PositionMS:     entry.State.PositionMS,
		PlayCount:      entry.State.PlayCount,
		Favorite:       entry.State.Favorite,
		LastPlayedUnix: entry.State.LastPlayedUnix,
	}
	return true
}

func (a *playstateCatalogOverlay) OverlayItems(userID int64, items []catalog.ItemSummary) {
	if a == nil || a.svc == nil {
		return
	}
	playstate.OverlaySlice(a.svc, userID, items, catalogItemID, applyCatalogOverlayItem)
}

func (a *playstateCatalogOverlay) RecentUserDeltas(userID int64) map[int64]catalog.PlaystateOverlayEntry {
	if a == nil || a.svc == nil {
		return nil
	}
	raw := a.svc.RecentUserDeltas(userID)
	if len(raw) == 0 {
		return nil
	}
	out := make(map[int64]catalog.PlaystateOverlayEntry, len(raw))
	for id, e := range raw {
		out[id] = toCatalogOverlayEntry(e)
	}
	return out
}

func (a *playstateCatalogOverlay) InvalidateUser(userID int64) {
	if a != nil && a.svc != nil {
		a.svc.InvalidateUserOverlay(userID)
	}
}

func (a *playstateCatalogOverlay) InvalidateAllUsers() {
	if a != nil && a.svc != nil {
		a.svc.InvalidateAllUserOverlays()
	}
}

func (a *playstateCatalogOverlay) Stats() (int, int64) {
	if a == nil || a.svc == nil {
		return 0, 0
	}
	return a.svc.OverlayStats()
}
