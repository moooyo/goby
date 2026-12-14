package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/obs"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/s3client"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// Dependencies supplies clean-room substrates for constructing a homogeneous Node.
// NewPGNode wires production PostgreSQL 17 substrates; tests construct Dependencies
// with shared in-memory substrates to verify multi-node HA behavior.
type Dependencies struct {
	Logger *slog.Logger
	Now    func() time.Time

	Pools             *pg.Pools
	Bus               bus.Bus
	Blobs             blob.Store
	Segments          segcache.Store
	SegmentS3Client   *s3client.Client
	SegmentS3Prefix   string
	DatasetGeneration string
	TicketSigner      *ticket.Signer
	WorkerAuth        *workerwire.Authenticator
	KeyRingStore      identity.SecurityKeyStore

	IdentityRepo      identity.Repository
	IdentityOpts      []identity.Option
	CatalogRepo       catalog.Repository
	SearchCatalogRepo catalog.SearchStore
	CollectionsRepo   collections.Repository
	PlaystateStore    playstate.Store
	MetadataRepo      metadata.Repository
	IngestRepo        ingest.Repository
	JobQueue          jobs.Queue
	WorkerRepo        compute.WorkerRepository
	AssetResolver     media.AssetResolver

	TranscodeRunner       compute.BackendRunner
	LocalHardware         *ffmpeg.HardwareMatrix
	SchedulerConfig       compute.SchedulerConfig
	Prober                ingest.Prober
	LibraryTargetResolver media.LibraryTargetResolver
	LiveBlobKeyLister     media.LiveBlobKeyLister
	RunBlobGC             func(context.Context, time.Time, time.Duration) error
	ExternalSubtitleStore media.ExternalSubtitleStore
	MediaIndexStore       media.MediaIndexStore
	MediaIndexBuilder     media.MediaIndexBuilder
	AssetLibraryResolver  func(ctx context.Context, assetID int64) (int64, bool)
	AssetItemResolver     func(ctx context.Context, assetID int64) (int64, bool)
	LibraryAdmin          adminapi.LibraryAdmin
	SetupLock             adminapi.SetupLock

	PlaystateConfig playstate.Config
	JobsConfig      jobs.RunnerConfig
	BlobGCInterval  time.Duration
}

// Node is a complete, homogeneous, stateless goby-next server node. Every node
// runs identical control, catalog CQRS, playstate, media delivery, and job
// runner logic with zero leader role split.
type Node struct {
	cfg    Config
	logger *slog.Logger

	pools        *pg.Pools
	ownsPools    bool
	eventBus     bus.Bus
	ownsBus      bool
	ownedStorage *storage.BackendRegistry

	blobs         blob.Store
	segments      segcache.Store
	segStack      *segcache.Stack
	ticketSigner  *ticket.Signer
	workerAuth    *workerwire.Authenticator
	keyManager    *identity.KeyRingManager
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
	workers       *compute.WorkerRegistry
	scheduler     *compute.Scheduler
	mediaPlane    *mediaplane.Service
	buffering     *playstate.BufferingPolicy

	busEpochResets atomic.Int64

	apiV1       *apiv1.Handler
	embyAdapter *emby.Adapter

	primaryHandler http.Handler

	unsubCatalog   func()
	hasBlobGC      bool
	blobGCInterval time.Duration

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

	eventBus := deps.Bus
	ownsBus := false
	if eventBus == nil {
		eventBus = bus.NewMemoryBus(cfg.NodeID)
		ownsBus = true
		addCleanup(func() { _ = eventBus.Close() })
	}

	blobs := deps.Blobs
	if blobs == nil {
		blobs = blob.NewMemoryStore()
	}

	signer := deps.TicketSigner
	if signer == nil {
		var err error
		signer, err = identity.BuildTicketSigner(cfg.TicketKeys, cfg.TicketKeysFile, cfg.TicketSecret)
		if err != nil {
			return nil, fmt.Errorf("goby-next: %w", err)
		}
	}

	workerAuth := deps.WorkerAuth
	if workerAuth == nil {
		var err error
		workerAuth, err = identity.BuildWorkerAuthenticator(cfg.WorkerSharedKeys, cfg.WorkerKeysFile, cfg.WorkerSharedSecret)
		if err != nil {
			return nil, fmt.Errorf("goby-next: %w", err)
		}
	}

	segStack, err := segcache.BuildStack(segcache.StackConfig{
		Base:              deps.Segments,
		MaxBytes:          int64(cfg.SegCacheMaxMB) << 20,
		SpillDir:          cfg.SegCacheSpillDir,
		NodeID:            cfg.NodeID,
		S3Client:          deps.SegmentS3Client,
		S3Prefix:          deps.SegmentS3Prefix,
		DatasetGeneration: deps.DatasetGeneration,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: %w", err)
	}
	addCleanup(func() { _ = segStack.Close(context.Background()) })
	segments := segStack.Store

	identityRepo := deps.IdentityRepo
	if identityRepo == nil {
		identityRepo = identity.NewMemoryRepository()
	}
	idOpts := append([]identity.Option{identity.WithClock(nowFn)}, deps.IdentityOpts...)
	identitySvc := identity.NewService(identityRepo, eventBus, idOpts...)
	addCleanup(func() { _ = identitySvc.Close() })

	catalogSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), deps.CatalogRepo)
	catalogSvc.SetEventBus(eventBus)

	searchRuntime := catalog.NewSearchRuntime(catalog.SearchRuntimeConfig{
		DisableSearchClient: !cfg.Role.projectsSearch(),
		NodeID:              cfg.NodeID,
		BinPath:             cfg.SearchBin,
		IndexDir:            cfg.SearchIndexDir,
		BlobDir:             cfg.BlobDir,
		SearchStore:         deps.SearchCatalogRepo,
		CatalogRepo:         deps.CatalogRepo,
		EventBus:            eventBus,
		Catalog:             catalogSvc,
		Logger:              logger,
	})

	collectionsRepo := deps.CollectionsRepo
	if collectionsRepo == nil {
		if deps.Pools != nil && deps.Pools.Foreground != nil {
			collectionsRepo = collections.NewPGRepository(deps.Pools.Foreground)
		} else {
			collectionsRepo = collections.NewMemoryRepository()
		}
	}
	collectionsSvc := collections.NewService(collectionsRepo)
	collectionsSvc.SetClock(nowFn)

	psStore := deps.PlaystateStore
	if psStore == nil {
		psStore = playstate.NewMemoryStore()
	}
	psCfg := deps.PlaystateConfig
	if psCfg.NodeID == "" {
		psCfg.NodeID = cfg.NodeID
	}
	playstateSvc := playstate.NewService(psStore, eventBus, psCfg)
	playstateSvc.OnDelta(func(st playstate.ItemState) {
		if st.PartialProgress {
			catalogSvc.ApplyProgressDelta(st.UserID, st.ItemID, st.PositionMS, st.LastPlayedUnix)
			return
		}
		catalogSvc.ApplyPlaystate(st.UserID, st.ItemID, catalog.UserItemSummary{
			Watched:        st.Watched,
			PositionMS:     st.PositionMS,
			PlayCount:      st.PlayCount,
			Favorite:       st.Favorite,
			LastPlayedUnix: st.LastPlayedUnix,
		})
	})
	playstateSvc.OnProgressDelta(func(delta playstate.ProgressDelta) {
		catalogSvc.ApplyProgressDelta(delta.UserID, delta.ItemID, delta.PositionMS, delta.LastPlayedUnix)
	})

	metaRepo := deps.MetadataRepo
	if metaRepo == nil {
		metaRepo = metadata.NewMemoryRepository()
	}
	metadataSvc := metadata.NewService(metaRepo, blobs, eventBus)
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

	workerRepo := deps.WorkerRepo
	if workerRepo == nil {
		workerRepo = compute.NewMemoryWorkerRepo()
	}
	workers := compute.NewWorkerRegistry(workerRepo, eventBus, 0)
	workers.SetClock(nowFn)
	addCleanup(func() { _ = workers.Close() })

	helperRT := compute.BuildHelperPoolsAndRunner(compute.HelperRuntimeConfig{
		DatasetGeneration: deps.DatasetGeneration,
		BackgroundOnly:    cfg.Role == roleIngest,
		DisableHelpers:    cfg.Role == roleIndex || cfg.Role == roleMaintenance,
		NodeID:            cfg.NodeID,
		HelperBin:         cfg.HelperBin,
		CPUHelperBin:      cfg.CPUHelperBin,
		FontHelperBin:     cfg.FontHelperBin,
		HelperArgs:        cfg.HelperArgs,
		HWBackend:         cfg.HWBackend,
		HWDevice:          cfg.HWDevice,
		LocalHardware:     deps.LocalHardware,
		GPUCacheDir:       cfg.GPUCacheDir,
		WarmPoolSize:      cfg.WarmPoolSize,
		MaxJobsPerHelper:  cfg.MaxJobsPerHelper,
		TranscodeRunner:   deps.TranscodeRunner,
		Workers:           workers,
		WorkerAuth:        workerAuth,
		Now:               nowFn,
		Logger:            logger,
	})
	schedCfg := deps.SchedulerConfig
	if schedCfg.MaxPoolSlots <= 0 && cfg.MaxPoolSlots > 0 {
		schedCfg.MaxPoolSlots = cfg.MaxPoolSlots
	}
	if schedCfg.QueueTimeout <= 0 && cfg.QueueTimeout > 0 {
		schedCfg.QueueTimeout = cfg.QueueTimeout
	}
	if schedCfg.EventBus == nil {
		schedCfg.EventBus = eventBus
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

	transcodeAdapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Scheduler:   scheduler,
		Blobs:       blobs,
		SharedFonts: sharedFonts,
		InternalURL: cfg.InternalURL,
		Signer:      signer,
		Now:         nowFn,
		Logger:      logger,
	})

	jobQueue := deps.JobQueue
	if jobQueue == nil {
		jobQueue = jobs.NewMemoryQueue()
	}
	mediaProber := deps.Prober
	if helperRT.BGPool != nil {
		mediaProber = media.NewRustMediaProber(helperRT.BGPool, mediaProber)
	}
	probeRepo, _ := deps.IngestRepo.(ingest.AssetProbeRepository)
	scanner := ingest.NewScanner(deps.IngestRepo, jobQueue, eventBus, mediaProber, ingest.ScannerConfig{})

	jobsCfg := deps.JobsConfig
	governor := obs.NewGovernor(deps.Pools, jobsCfg.ClaimLimit)
	jobsCfg.ClaimLimit = governor.Limit
	if cfg.Role != roleAll {
		filter := jobsCfg.AcceptKind
		jobsCfg.AcceptKind = func(kind string) bool { return cfg.Role.acceptsJob(kind) && (filter == nil || filter(kind)) }
	}
	if jobsCfg.NodeID == "" {
		jobsCfg.NodeID = cfg.NodeID
	}
	var mediaPlaneSvc *mediaplane.Service
	priorPressure := jobsCfg.PlaybackPressure
	jobsCfg.PlaybackPressure = func() bool {
		return scheduler.PlaybackPressure() || mediaPlaneSvc.IOPressure() || (priorPressure != nil && priorPressure())
	}
	jobsRunner := jobs.NewRunner(jobQueue, eventBus, jobsCfg)

	policyCtx, cancelPolicy := context.WithTimeout(context.Background(), 10*time.Second)
	buffering, err := playstate.NewBufferingPolicy(policyCtx, deps.Pools.DirectPool(), eventBus)
	cancelPolicy()
	if err != nil {
		return nil, fmt.Errorf("init playback buffering policy: %w", err)
	}
	addCleanup(buffering.Close)
	diagnostics := playback.NewDecisionLog(256)
	mediaPlaneSvc, err = mediaplane.NewService(mediaplane.Config{
		BlockCacheMaxInFlightBytes:      int64(cfg.OriginInFlightMB) << 20,
		BlockCacheMaxForegroundRequests: cfg.OriginRequests,
		MediaInFlightMaxBytes:           int64(cfg.RemuxInFlightMB) << 20,
		Diagnostics:                     diagnostics,
		BufferingPolicy:                 buffering,
		Signer:                          signer,
		Revocations:                     identitySvc.RevocationCache(),
		Assets:                          deps.AssetResolver,
		Segments:                        segments,
		Blobs:                           blobs,
		SharedFonts:                     sharedFonts,
		Transcoder:                      transcodeAdapter,
		GridDurationMS:                  cfg.TranscodeGridMS,
		OnIndexMiss: handlers.OnIndexMiss(handlers.Deps{
			Runner: jobsRunner, Logger: logger, NodeID: cfg.NodeID, Blobs: blobs, MediaIndexStore: deps.MediaIndexStore,
			AssetResolver: deps.AssetResolver, Catalog: catalogSvc, EventBus: eventBus,
		}),
		Now: nowFn,
	})
	if err != nil {
		return nil, fmt.Errorf("goby-next: init mediaplane: %w", err)
	}
	addCleanup(func() { _ = mediaPlaneSvc.Close() })
	if helperRT.FastCPUPool != nil {
		fastPool := helperRT.FastCPUPool
		mediaPlaneSvc.SetExternalResizer(func(rctx context.Context, src []byte, width, height, quality int, format string) ([]byte, string, error) {
			return media.ResizeImage(rctx, fastPool, src, width, height, quality, format)
		})
	}
	if helperRT.FontPool != nil {
		fontPool := helperRT.FontPool
		mediaPlaneSvc.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			return media.SubsetFont(rctx, fontPool, src, faceIndex, codepoints, outputFormat)
		})
	}
	interactiveIndexBuilder := deps.MediaIndexBuilder
	if interactiveIndexBuilder == nil && helperRT.FastCPUPool != nil {
		interactiveIndexBuilder = media.NewRustMediaIndexBuilder(helperRT.FastCPUPool)
	}
	if interactiveIndexBuilder != nil {
		mediaPlaneSvc.SetMediaIndexBuilder(interactiveIndexBuilder)
	}
	bgIndexBuilder := deps.MediaIndexBuilder
	if bgIndexBuilder == nil && helperRT.BGPool != nil {
		bgIndexBuilder = media.NewRustMediaIndexBuilder(helperRT.BGPool)
	}

	codecProvider := compute.NewServerVideoCodecProvider(helperRT.LocalSWEncoders, helperRT.LocalHW, workers, eventBus, nowFn)
	loginRLCfg := identity.DefaultLoginRateLimiterConfig()
	loginRLCfg.TrustedProxies = cfg.TrustedProxies
	loginRLCfg.Now = nowFn
	loginLimiter := identity.NewLoginRateLimiter(loginRLCfg)

	var mediaCurator apiv1.MediaCurator
	if deps.Pools != nil && deps.Pools.Foreground != nil {
		mediaCurator = apiv1.NewMediaCurator(catalog.NewPGRepository(deps.Pools.Foreground), blobs, catalogSvc, eventBus)
	}

	apiV1Handler := apiv1.NewHandler(apiv1.Config{
		PlaybackRollout:           cfg.PlaybackRollout,
		NodeID:                    cfg.NodeID,
		Identity:                  identitySvc,
		LoginRateLimiter:          loginLimiter,
		Catalog:                   catalogSvc,
		Collections:               collectionsSvc,
		Playstate:                 playstateSvc,
		MediaPlane:                mediaPlaneSvc,
		Curator:                   mediaCurator,
		EventBus:                  eventBus,
		Workers:                   workers,
		WorkerAuth:                workerAuth,
		Diagnostics:               diagnostics,
		ReleaseSession:            scheduler.ReleaseSession,
		ReleaseSessionIntent:      scheduler.ReleaseSessionIntent,
		ServerVideoCodecsProvider: codecProvider.Codecs,
		GridDurationMS:            cfg.TranscodeGridMS,
		Now:                       nowFn,
	})
	apiV1Handler.SetTrustedProxies(cfg.TrustedProxies)

	httpStats := obs.NewHTTPMetrics()
	pgPoolStats, healthChecker, mediaDiag := buildPGAdminProviders(deps, jobsRunner, eventBus)
	if cfg.Role == roleIndex {
		check := healthChecker
		healthChecker = func(ctx context.Context) error {
			if check != nil {
				if err := check(ctx); err != nil {
					return err
				}
			}
			if searchRuntime.Client == nil || !searchRuntime.Status().SearchReady {
				return fmt.Errorf("search index not ready")
			}
			return nil
		}
	}

	keyStore := deps.KeyRingStore
	if keyStore == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		keyStore = identity.NewPGSecurityKeyStore(deps.Pools.Foreground)
	}
	keyManager := identity.NewKeyRingManager(identity.KeyRingManagerConfig{
		NodeID:         cfg.NodeID,
		TicketSigner:   signer,
		WorkerAuth:     workerAuth,
		KeyStore:       keyStore,
		EventBus:       eventBus,
		TicketKeysFile: cfg.TicketKeysFile,
		WorkerKeysFile: cfg.WorkerKeysFile,
		Logger:         logger,
	})

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		BufferingPolicy: buffering,
		NodeID:          cfg.NodeID,
		Logger:          logger,
		MetricsToken:    cfg.MetricsToken,
		WebhookToken:    cfg.WebhookToken,
		Identity:        identitySvc,
		Playstate:       playstateSvc,
		Workers:         workers,
		Jobs:            jobsRunner,
		JobsQueue:       jobQueue,
		Metadata:        adminapi.NewMetadataAdmin(metadataSvc),
		ExportBlobs:     blobs,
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
		KeyRotator:       adminapi.NewKeyRotator(keyManager, signer, workerAuth),
		Diagnostics:      diagnostics,
		MediaDiagnostics: mediaDiag,
		HealthChecker:    healthChecker,
		Now:              nowFn,
	})

	var embyAdapter *emby.Adapter
	var embyHandler http.Handler
	if cfg.EnableEmby {
		embyAdapter = emby.NewAdapter(emby.Config{
			PlaybackRollout:           cfg.PlaybackRollout,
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
			Bus:                       eventBus,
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
		Media:          governor.Media(mediaPlaneSvc.Handler()),
		Emby:           embyHandler,
		HTTPStats:      httpStats,
		Logger:         logger,
	})

	pCfg := media.PipelinesConfig{
		Logger:         logger,
		Blobs:          blobs,
		BGPool:         helperRT.BGPool,
		Prober:         mediaProber,
		ProbeRepo:      probeRepo,
		TargetResolver: deps.LibraryTargetResolver,
		AssetResolver:  deps.AssetResolver,
		Catalog:        catalogSvc,
		EventBus:       eventBus,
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
		eventBus:       eventBus,
		ownsBus:        ownsBus,
		blobs:          blobs,
		segments:       segments,
		segStack:       segStack,
		ticketSigner:   signer,
		workerAuth:     workerAuth,
		keyManager:     keyManager,
		codecProvider:  codecProvider,
		helperRuntime:  helperRT,
		localHW:        helperRT.LocalHW,
		warmPool:       helperRT.WarmPool,
		bgPool:         helperRT.BGPool,
		searchRuntime:  searchRuntime,
		identity:       identitySvc,
		catalog:        catalogSvc,
		playstate:      playstateSvc,
		metadata:       metadataSvc,
		scanner:        scanner,
		jobsRunner:     jobsRunner,
		workers:        workers,
		scheduler:      scheduler,
		mediaPlane:     mediaPlaneSvc,
		buffering:      buffering,
		apiV1:          apiV1Handler,
		embyAdapter:    embyAdapter,
		primaryHandler: cfg.Role.routes(primaryHandler),
		hasBlobGC:      deps.RunBlobGC != nil || deps.LiveBlobKeyLister != nil,
		blobGCInterval: deps.BlobGCInterval,
	}

	adminAPIHandler.SetExtendedOpsMetrics(adminapi.NewExtendedOpsMetricsCollector(adminapi.ExtendedOpsMetricsConfig{
		SearchClient:   searchRuntime.Client,
		SearchSyncer:   searchRuntime.Syncer,
		SearchRestarts: searchRuntime.Restarts,
		Identity:       identitySvc,
		BusEpochResets: &n.busEpochResets,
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

	syncCfg := media.CatalogSyncConfig{
		NodeID:        cfg.NodeID,
		EventBus:      eventBus,
		Catalog:       catalogSvc,
		AssetResolver: deps.AssetResolver,
		OutboxDriven:  searchRuntime.HasProjector(),
		OnProjected: func(batch catalog.CatalogProjectionBatch) {
			apiV1Handler.NotifyCatalogProjected(batch)
			if embyAdapter != nil {
				embyAdapter.NotifyCatalogProjected(batch)
			}
		},
		EpochResets: &n.busEpochResets,
		OnEpochReset: func(evCtx context.Context) error {
			return keyManager.SyncFromStore(evCtx, true)
		},
		Logger: logger,
	}
	searchRuntime.SetOnProjection(func(projCtx context.Context, batch catalog.CatalogProjectionBatch) {
		media.ApplyCatalogProjection(projCtx, syncCfg, batch)
	})
	unsubSync := media.SubscribeCatalogSync(syncCfg)
	unsubKeyRotation := keyManager.SubscribeKeyRotation()
	n.unsubCatalog = func() {
		unsubSync()
		unsubKeyRotation()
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
		Blobs:                 blobs,
		EventBus:              eventBus,
		AssetResolver:         deps.AssetResolver,
		IndexBuilder:          bgIndexBuilder,
		TargetResolver:        deps.LibraryTargetResolver,
		LiveBlobLister:        deps.LiveBlobKeyLister,
		RunBlobGC:             deps.RunBlobGC,
		ExternalSubtitleStore: deps.ExternalSubtitleStore,
		MediaIndexStore:       deps.MediaIndexStore,
		AssetItemIDResolver:   pipelines.AssetItemIDResolver,
		Analyzer:              pipelines.Analyzer,
		Subtitles:             pipelines.Subtitles,
	})

	ok = true
	return n, nil
}

func buildPGAdminProviders(
	deps Dependencies,
	jobsRunner *jobs.Runner,
	eventBus bus.Bus,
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
			eventBus,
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

// RotateTicketKeys delegates live ticket key ring rotation to the node's KeyRingManager.
func (n *Node) RotateTicketKeys(ring ticket.KeyRing) error {
	return n.keyManager.RotateTicketKeys(ring)
}

// RotateTicketKeysContext is the context-aware variant of RotateTicketKeys.
func (n *Node) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	return n.keyManager.RotateTicketKeysContext(ctx, ring)
}

// RotateWorkerKeys delegates live worker key ring rotation to the node's KeyRingManager.
func (n *Node) RotateWorkerKeys(ring workerwire.KeyRing) error {
	return n.keyManager.RotateWorkerKeys(ring)
}

// RotateWorkerKeysContext is the context-aware variant of RotateWorkerKeys.
func (n *Node) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	return n.keyManager.RotateWorkerKeysContext(ctx, ring)
}

// ReloadKeysFromFiles re-reads configured key ring files and rotates live key rings.
func (n *Node) ReloadKeysFromFiles() error {
	return n.keyManager.ReloadKeysFromFiles()
}
