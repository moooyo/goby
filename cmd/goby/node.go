package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/compat/emby"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/netguard"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/s3client"
	"github.com/moooyo/goby/internal/platform/search"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/webui"
)

// LibraryTargetResolver resolves a library ID into its read-only ingest scan target.
type LibraryTargetResolver func(ctx context.Context, libraryID int64) (ingest.LibraryTarget, error)

// LiveBlobKeyLister returns the set of all currently referenced SHA-256 blob keys
// for Mark-and-Sweep garbage collection.
type LiveBlobKeyLister func(ctx context.Context) (map[string]struct{}, error)

// ExternalSubtitleRecord describes one sidecar subtitle file ingested into
// blob.Store and registered on a media asset.
type ExternalSubtitleRecord struct {
	Codec     string
	Language  string
	Title     string
	IsDefault bool
	IsForced  bool
	BlobKey   string
}

// ExternalSubtitleStore persists external sidecar subtitle streams for an asset.
type ExternalSubtitleStore interface {
	ReplaceExternalSubtitles(ctx context.Context, assetID int64, subs []ExternalSubtitleRecord) error
}

// EmbeddedSubtitleStore optionally updates extracted blob keys on embedded
// text subtitle streams so players can serve them without burn-in.
type EmbeddedSubtitleStore interface {
	GetEmbeddedSubtitleCodecs(ctx context.Context, assetID int64) (map[int]string, error)
	SetEmbeddedSubtitleBlob(ctx context.Context, assetID int64, streamIndex int, blobKey string) error
}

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
	TicketSigner      *ticket.Signer
	WorkerAuth        *workerwire.Authenticator
	KeyRingStore      SecurityKeyStore
	ComputeRing       *cluster.Ring
	ClusterLeaseStore cluster.LeaseStore
	ComputeHTTPClient *http.Client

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
	AssetResolver     mediaplane.AssetResolver

	TranscodeRunner       compute.BackendRunner
	LocalHardware         *ffmpeg.HardwareMatrix
	SchedulerConfig       compute.SchedulerConfig
	Prober                ingest.Prober
	LibraryTargetResolver LibraryTargetResolver
	LiveBlobKeyLister     LiveBlobKeyLister
	ExternalSubtitleStore ExternalSubtitleStore
	MediaIndexStore       MediaIndexStore
	MediaIndexBuilder     mediaplane.MediaIndexBuilder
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
	now    func() time.Time

	pools        *pg.Pools
	ownsPools    bool
	eventBus     bus.Bus
	ownsBus      bool
	ownedStorage *pgStorageCache

	blobs            blob.Store
	segments         segcache.Store
	peerStore        *segcache.PeerStore
	ownedTieredStore *segcache.TieredStore
	ownedRingStore   *segcache.RingStore
	ticketSigner     *ticket.Signer
	workerAuth       *workerwire.Authenticator
	keyStore         SecurityKeyStore
	computeRing      *cluster.Ring
	leaseManager     *cluster.LeaseManager
	computeRouter    *computeRouter
	codecProvider    *serverVideoCodecProvider
	localHW          ffmpeg.HardwareMatrix
	warmPool         *gpupool.Pool
	audioPool        *gpupool.Pool
	bgPool           *gpupool.Pool
	indexBuilder     mediaplane.MediaIndexBuilder
	searchClient     *search.Client
	searchSyncer     *catalog.SearchSyncer
	searchRestarts   *atomic.Int64
	identity         *identity.Service
	catalog          *catalog.Service
	collections      *collections.Service
	playstate        *playstate.Service
	metadata         *metadata.Service
	scanner          *ingest.Scanner
	mediaProber      ingest.Prober
	probeRepo        ingest.AssetProbeRepository
	targetResolver   LibraryTargetResolver
	probeFlight      *singleflight.Group[int64, probeFlightResult]
	jobQueue         jobs.Queue
	jobsRunner       *jobs.Runner
	workers          *compute.WorkerRegistry
	scheduler        *compute.Scheduler
	assetResolver    mediaplane.AssetResolver
	mediaPlane       *mediaplane.Service

	busEpochResets atomic.Int64

	apiV1       *apiv1.Handler
	adminAPI    *adminapi.Handler
	embyAdapter *emby.Adapter

	primaryHandler  http.Handler
	internalHandler http.Handler

	unsubCatalog   func()
	liveBlobLister LiveBlobKeyLister
	blobGCInterval time.Duration

	mu          sync.Mutex
	started     bool
	closed      bool
	bgCancel    context.CancelFunc
	bgWG        sync.WaitGroup
	primaryLn   net.Listener
	internalLn  net.Listener
	primarySrv  *http.Server
	internalSrv *http.Server
	srvWG       sync.WaitGroup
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

	eventBus := deps.Bus
	ownsBus := false
	if eventBus == nil {
		eventBus = bus.NewMemoryBus(cfg.NodeID)
		ownsBus = true
	}

	blobs := deps.Blobs
	if blobs == nil {
		blobs = blob.NewMemoryStore()
	}

	var ownedRingStore *segcache.RingStore
	segments := deps.Segments
	if segments == nil {
		var err error
		ownedRingStore, err = segcache.NewRingStoreWithConfig(segcache.Config{
			MaxBytes: int64(cfg.SegCacheMaxMB) << 20,
			SpillDir: cfg.SegCacheSpillDir,
			NodeID:   cfg.NodeID,
		})
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init segment cache: %w", err)
		}
		segments = ownedRingStore
	}

	signer := deps.TicketSigner
	if signer == nil {
		rawTicketKeys, err := cfg.resolveTicketKeys()
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: read ticket keys file: %w", err)
		}
		ring, err := ticket.ParseKeyRing(rawTicketKeys, cfg.TicketSecret)
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init ticket key ring: %w", err)
		}
		signer, err = ticket.NewSigner(ring)
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init ticket signer: %w", err)
		}
	}

	workerAuth := deps.WorkerAuth
	if workerAuth == nil {
		rawWorkerKeys, err := cfg.resolveWorkerKeys()
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: read worker keys file: %w", err)
		}
		if strings.TrimSpace(rawWorkerKeys) != "" || cfg.WorkerSharedSecret != "" {
			ring, err := workerwire.ParseKeyRing(rawWorkerKeys, cfg.WorkerSharedSecret)
			if err != nil {
				if ownsBus {
					_ = eventBus.Close()
				}
				return nil, fmt.Errorf("goby-next: init worker key ring: %w", err)
			}
			workerAuth, err = workerwire.NewAuthenticatorWithKeyRing(ring)
			if err != nil {
				if ownsBus {
					_ = eventBus.Close()
				}
				return nil, fmt.Errorf("goby-next: init worker authenticator: %w", err)
			}
		}
	}

	enableClusterMesh := workerAuth != nil && cfg.InternalURL != "" &&
		(len(cfg.PeerURLs) > 0 || deps.ClusterLeaseStore != nil || deps.ComputeRing != nil)

	computeRing := deps.ComputeRing
	if computeRing == nil && enableClusterMesh {
		computeRing = cluster.NewRing(cluster.RingConfig{
			SelfURL:  cfg.InternalURL,
			PeerURLs: cfg.PeerURLs,
			Now:      nowFn,
		})
	}

	var (
		peerStore        *segcache.PeerStore
		peerSegHandler   http.Handler
		ownedTieredStore *segcache.TieredStore
		leaseManager     *cluster.LeaseManager
	)
	if enableClusterMesh {
		var err error
		peerStore, err = segcache.NewPeerStore(segments, segcache.PeerConfig{
			Ring:       computeRing,
			SelfURL:    cfg.InternalURL,
			PeerURLs:   cfg.PeerURLs,
			Auth:       workerAuth,
			NodeID:     cfg.NodeID,
			HTTPClient: deps.ComputeHTTPClient,
			Now:        nowFn,
		})
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init peer segcache: %w", err)
		}
		segments = peerStore
		peerSegHandler = http.HandlerFunc(peerStore.ServeInternalSegment)
	}
	// Wrap L1 (RingStore, or PeerStore(RingStore) in HA mesh) with shared S3 L2
	// AFTER PeerStore so reads always check L1 -> LAN Peer -> S3 L2, writes
	// upload to S3 exactly once, and DeletePrefix sweeps S3 once instead of N times.
	if deps.SegmentS3Client != nil {
		var err error
		ownedTieredStore, err = segcache.NewTieredStore(segments, deps.SegmentS3Client, deps.SegmentS3Prefix)
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init S3 tiered segcache: %w", err)
		}
		segments = ownedTieredStore
	}
	if deps.ClusterLeaseStore != nil && computeRing != nil && cfg.InternalURL != "" {
		var err error
		leaseManager, err = cluster.NewLeaseManager(deps.ClusterLeaseStore, computeRing, cluster.LeaseConfig{
			NodeID:         cfg.NodeID,
			InternalURL:    cfg.InternalURL,
			StaticPeerURLs: cfg.PeerURLs,
			Logger:         logger,
		})
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init cluster lease manager: %w", err)
		}
	}

	identityRepo := deps.IdentityRepo
	if identityRepo == nil {
		identityRepo = identity.NewMemoryRepository()
	}
	idOpts := append([]identity.Option{identity.WithClock(nowFn)}, deps.IdentityOpts...)
	// identity.NewService subscribes identitySvc.RevocationCache() to bus.TopicRevocation.
	identitySvc := identity.NewService(identityRepo, eventBus, idOpts...)

	catalogIdx := catalog.NewIndex(catalog.DefaultIndexConfig())
	catalogSvc := catalog.NewService(catalogIdx, deps.CatalogRepo)
	catalogSvc.SetEventBus(eventBus)

	searchRestarts := &atomic.Int64{}
	var (
		searchClient *search.Client
		searchSyncer *catalog.SearchSyncer
	)
	if strings.EqualFold(strings.TrimSpace(cfg.SearchBackend), "tantivy") {
		searchStore := deps.SearchCatalogRepo
		if searchStore == nil {
			searchStore, _ = deps.CatalogRepo.(catalog.SearchStore)
		}
		if searchStore != nil {
			indexDir := strings.TrimSpace(cfg.SearchIndexDir)
			if indexDir == "" && strings.TrimSpace(cfg.BlobDir) != "" {
				indexDir = filepath.Join(filepath.Dir(cfg.BlobDir), "search-index")
			}
			searchClient = search.NewClient(search.Config{
				BinPath:  cfg.SearchBin,
				IndexDir: indexDir,
				OnRestart: func() {
					searchRestarts.Add(1)
				},
				Logger: logger,
			})
			searchSyncer = catalog.NewSearchSyncer(searchStore, &restartCountingSearchEngine{
				Client:   searchClient,
				restarts: searchRestarts,
			}, eventBus, catalog.SearchSyncerConfig{
				Logger: logger,
			})
			catalogSvc.SetSearchEngine(searchClient)
		}
	}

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

	// Synchronous Read-Your-Writes: critical playstate deltas update the full
	// local CQRS summary, while regular progress heartbeats merge only position
	// and timestamp so Watched/Favorite flags are never clobbered.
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
	if strings.TrimSpace(cfg.TMDBAPIKey) != "" {
		tmdbScraper, err := metadata.NewTMDBScraper(metadata.TMDBConfig{
			APIKey:       cfg.TMDBAPIKey,
			Language:     cfg.TMDBLanguage,
			BaseURL:      cfg.TMDBBaseURL,
			ImageBaseURL: cfg.TMDBImageBaseURL,
		})
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init tmdb scraper: %w", err)
		}
		if err := metadataSvc.RegisterScraper(tmdbScraper); err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: register tmdb scraper: %w", err)
		}
	}
	if strings.TrimSpace(cfg.MetadataProviders) != "" {
		providerSpecs, err := metadata.ParseProviderSpecs(cfg.MetadataProviders)
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: parse metadata providers: %w", err)
		}
		for _, spec := range providerSpecs {
			hp, err := metadata.NewHTTPProvider(spec)
			if err != nil {
				if ownsBus {
					_ = eventBus.Close()
				}
				return nil, fmt.Errorf("goby-next: init metadata provider %q: %w", spec.Name, err)
			}
			if err := metadataSvc.RegisterProvider(hp); err != nil {
				if ownsBus {
					_ = eventBus.Close()
				}
				return nil, fmt.Errorf("goby-next: register metadata provider %q: %w", spec.Name, err)
			}
		}
	}

	workerRepo := deps.WorkerRepo
	if workerRepo == nil {
		workerRepo = compute.NewMemoryWorkerRepo()
	}
	workers := compute.NewWorkerRegistry(workerRepo, eventBus, 0)
	workers.SetClock(nowFn)

	helperBin := resolveLocalHelperBin(cfg, ffmpeg.HardwareMatrix{})
	var localHW ffmpeg.HardwareMatrix
	var localSWEncoders []string
	if deps.LocalHardware != nil {
		localHW = *deps.LocalHardware
		if helperBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, localSWEncoders = compute.ProbeHardwareWithEncoders(probeCtx, helperBin, ffmpeg.BackendSoftware, "")
			probeCancel()
		}
	} else {
		backend := strings.ToLower(strings.TrimSpace(cfg.HWBackend))
		if backend == "" {
			backend = ffmpeg.BackendSoftware
		}
		if helperBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			localHW, localSWEncoders = compute.ProbeHardwareWithEncoders(probeCtx, helperBin, backend, cfg.HWDevice)
			probeCancel()
			if backend != ffmpeg.BackendSoftware {
				logger.Info("local hardware probe complete",
					"node_id", cfg.NodeID,
					"helper_bin", helperBin,
					"requested_backend", backend,
					"backend", localHW.Backend,
					"device", localHW.DevicePath,
					"vendor", localHW.Vendor,
					"decode_codecs", len(localHW.Decode),
					"encode_codecs", len(localHW.Encode),
				)
			}
		} else {
			localHW = ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		}
	}

	var warmPool *gpupool.Pool
	var (
		audioPool *gpupool.Pool
		bgPool    *gpupool.Pool
	)
	if helperBin != "" {
		resolvedCacheDir, _, cacheErr := gpupool.PrepareGPUCacheEnv(cfg.GPUCacheDir)
		if cacheErr != nil {
			logger.Warn("failed to prepare local GPU shader cache directory",
				"node_id", cfg.NodeID,
				"cache_dir", cfg.GPUCacheDir,
				"err", cacheErr,
			)
		}
		warmPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       cfg.HelperArgs,
			Lane:             helperwire.LaneInteractive,
			PoolSize:         cfg.WarmPoolSize,
			MinWarmProcs:     1,
			IdleReapTimeout:  5 * time.Minute,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         localHW,
			Logger:           logger,
		})
		// Dedicated lightweight software pool for interactive CPU-only audio
		// transcoding (zero GPU/VRAM context, scale-to-zero when idle, isolated
		// from background scan/BIF workloads).
		audioPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       cfg.HelperArgs,
			Lane:             helperwire.LaneInteractive,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			Logger:           logger,
		})
		bgPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       cfg.HelperArgs,
			Lane:             helperwire.LaneBackground,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			Logger:           logger,
		})
	}
	tcRunner := deps.TranscodeRunner
	if tcRunner == nil {
		localExec := &compute.HelperPoolRunner{
			Pool:      warmPool,
			AudioPool: audioPool,
			Hardware:  localHW,
		}
		if workerAuth != nil {
			workerClient := &http.Client{
				Transport: &http.Transport{
					Proxy: http.ProxyFromEnvironment,
					DialContext: netguard.NewSafeDialContext(&net.Dialer{
						Timeout:   5 * time.Second,
						KeepAlive: 30 * time.Second,
					}, netguard.Options{
						AllowLoopback: true,
						AllowPrivate:  true,
					}),
					ForceAttemptHTTP2:     true,
					MaxIdleConns:          128,
					MaxIdleConnsPerHost:   32,
					IdleConnTimeout:       90 * time.Second,
					TLSHandshakeTimeout:   10 * time.Second,
					ResponseHeaderTimeout: 30 * time.Second,
					ExpectContinueTimeout: 1 * time.Second,
				},
				CheckRedirect: netguard.DisableRedirects,
			}
			tcRunner = &compute.HybridRunner{
				Remote: &compute.RemoteWorkerRunner{
					Registry: workers,
					Auth:     workerAuth,
					CallerID: cfg.NodeID,
					Client:   workerClient,
					Now:      nowFn,
				},
				Local: localExec,
			}
		} else {
			tcRunner = localExec
		}
	}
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
	scheduler, err := compute.NewScheduler(tcRunner, segments, schedCfg)
	if err != nil {
		_ = workers.Close()
		_ = identitySvc.Close()
		if ownsBus {
			_ = eventBus.Close()
		}
		return nil, fmt.Errorf("goby-next: init compute scheduler: %w", err)
	}

	transcodeAdapter := &schedulerTranscodeAdapter{
		scheduler:   scheduler,
		blobs:       blobs,
		warmPool:    warmPool,
		internalURL: cfg.InternalURL,
		signer:      signer,
		now:         nowFn,
		logger:      logger,
	}
	transcodeAdapter.SetLocalHardware(localHW)

	var (
		cRouter            *computeRouter
		peerComputeHandler http.Handler
	)
	if workerAuth != nil {
		computeHC := deps.ComputeHTTPClient
		if computeHC == nil {
			computeHC = newDefaultComputeHTTPClient()
		}
		cRouter = &computeRouter{
			ring:              computeRing,
			auth:              workerAuth,
			nodeID:            cfg.NodeID,
			httpClient:        computeHC,
			forwardTimeout:    defaultComputeForwardTimeout,
			segments:          segments,
			adapter:           transcodeAdapter,
			localMediaFrameFn: transcodeAdapter.streamSegmentFramesLocal,
			now:               nowFn,
		}
		transcodeAdapter.computeRouter = cRouter
		peerComputeHandler = http.HandlerFunc(cRouter.ServeInternalComputeSegment)
	}

	jobQueue := deps.JobQueue
	if jobQueue == nil {
		jobQueue = jobs.NewMemoryQueue()
	}
	mediaProber := deps.Prober
	if bgPool != nil {
		mediaProber = newRustMediaProber(bgPool, mediaProber)
	}
	probeRepo, _ := deps.IngestRepo.(ingest.AssetProbeRepository)
	scanner := ingest.NewScanner(deps.IngestRepo, jobQueue, eventBus, mediaProber, ingest.ScannerConfig{})

	jobsCfg := deps.JobsConfig
	if jobsCfg.NodeID == "" {
		jobsCfg.NodeID = cfg.NodeID
	}
	jobsRunner := jobs.NewRunner(jobQueue, eventBus, jobsCfg)

	mediaPlaneSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Revocations:    identitySvc.RevocationCache(),
		Assets:         deps.AssetResolver,
		Segments:       segments,
		Blobs:          blobs,
		Transcoder:     transcodeAdapter,
		GridDurationMS: cfg.TranscodeGridMS,
		OnIndexMiss: func(missCtx context.Context, asset mediaplane.AssetMeta) {
			if asset.AssetID <= 0 {
				return
			}
			enqCtx, cancel := context.WithTimeout(missCtx, 5*time.Second)
			defer cancel()
			_, _, enqErr := jobsRunner.Enqueue(enqCtx, jobs.EnqueueRequest{
				Kind:        jobs.KindBuildMediaIndex,
				ResourceKey: fmt.Sprintf("asset:%d", asset.AssetID),
				Priority:    130,
				Payload: ingest.BuildMediaIndexPayload{
					LibraryID:     asset.LibraryID,
					AssetID:       asset.AssetID,
					RelPath:       asset.RelPath,
					MediaRevision: asset.MediaRevision,
				},
			})
			if enqErr != nil && !errors.Is(enqErr, context.Canceled) {
				logger.Warn("enqueue build_media_index on miss failed",
					"node_id", cfg.NodeID,
					"asset_id", asset.AssetID,
					"err", enqErr,
				)
			}
		},
		Now: nowFn,
	})
	if err != nil {
		_ = scheduler.Close()
		_ = workers.Close()
		_ = identitySvc.Close()
		if ownsBus {
			_ = eventBus.Close()
		}
		return nil, fmt.Errorf("goby-next: init mediaplane: %w", err)
	}

	if cRouter != nil {
		cRouter.mediaPlane = mediaPlaneSvc
	}
	if bgPool != nil {
		mediaPlaneSvc.SetExternalResizer(func(rctx context.Context, src []byte, width, height, quality int, format string) ([]byte, string, error) {
			if !bgPool.Enabled() {
				return nil, "", gpupool.ErrFallbackRequired
			}
			var out bytes.Buffer
			_, rerr := bgPool.RunJobWithFDs(rctx, helperwire.JobKindResizeImage, map[string]any{
				"job_id":        "img-resize",
				"target_width":  width,
				"target_height": height,
				"quality":       quality,
				"output_format": format,
			}, nil, bytes.NewReader(src), true, func(r io.Reader) (bool, error) {
				_, cerr := io.Copy(&out, r)
				return false, cerr
			})
			if rerr != nil {
				return nil, "", rerr
			}
			ct := "image/jpeg"
			switch strings.ToLower(strings.TrimSpace(format)) {
			case "webp":
				ct = "image/webp"
			case "png":
				ct = "image/png"
			}
			return out.Bytes(), ct, nil
		})
		mediaPlaneSvc.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
			if !bgPool.Enabled() {
				return nil, "", gpupool.ErrFallbackRequired
			}
			var out bytes.Buffer
			rawRes, rerr := bgPool.RunJobWithFDs(rctx, helperwire.JobKindSubsetFont, map[string]any{
				"job_id":        "font-subset",
				"face_index":    faceIndex,
				"codepoints":    codepoints,
				"output_format": outputFormat,
			}, nil, bytes.NewReader(src), true, func(r io.Reader) (bool, error) {
				_, cerr := io.Copy(&out, r)
				return false, cerr
			})
			if rerr != nil {
				return nil, "", rerr
			}
			ct := ""
			if len(rawRes) > 0 {
				var meta struct {
					ContentType string `json:"content_type"`
				}
				if json.Unmarshal(rawRes, &meta) == nil {
					ct = meta.ContentType
				}
			}
			return out.Bytes(), ct, nil
		})
	}
	indexBuilder := deps.MediaIndexBuilder
	if indexBuilder == nil && bgPool != nil {
		indexBuilder = &rustMediaIndexBuilder{pool: bgPool}
	}
	if indexBuilder != nil {
		mediaPlaneSvc.SetMediaIndexBuilder(indexBuilder)
	}

	diagnostics := playback.NewDecisionLog(256)
	codecProvider := newServerVideoCodecProvider(localSWEncoders, localHW, workers, eventBus, nowFn)
	loginRLCfg := identity.DefaultLoginRateLimiterConfig()
	loginRLCfg.TrustedProxies = cfg.TrustedProxies
	loginRLCfg.Now = nowFn
	loginLimiter := identity.NewLoginRateLimiter(loginRLCfg)

	var mediaCurator apiv1.MediaCurator
	if deps.Pools != nil && deps.Pools.Foreground != nil {
		mediaCurator = newPGMediaCurator(deps.Pools.Foreground, blobs, catalogSvc, eventBus)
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
		EventBus:                  eventBus,
		Workers:                   workers,
		WorkerAuth:                workerAuth,
		Diagnostics:               diagnostics,
		ReleaseSession:            scheduler.ReleaseSession,
		ServerVideoCodecsProvider: codecProvider.Codecs,
		GridDurationMS:            cfg.TranscodeGridMS,
		Now:                       nowFn,
	})
	apiV1Handler.SetTrustedProxies(cfg.TrustedProxies)

	httpStats := newHTTPMetrics()
	var (
		pgPoolStats   adminapi.PGPoolStatsProvider
		healthChecker func(ctx context.Context) error
	)
	if deps.Pools != nil {
		pgPoolStats = pgPoolStatsAdapter{pools: deps.Pools}
		if deps.Pools.Foreground != nil {
			fgPool := deps.Pools.Foreground
			healthChecker = func(ctx context.Context) error {
				return fgPool.Ping(ctx)
			}
		}
	}

	keyStore := deps.KeyRingStore
	if keyStore == nil && deps.Pools != nil && deps.Pools.Foreground != nil {
		keyStore = newPGSecurityKeyStore(deps.Pools.Foreground)
	}

	rotatorAdapter := &keyRotatorAdapter{signer: signer, workerAuth: workerAuth}

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		NodeID:        cfg.NodeID,
		Logger:        logger,
		MetricsToken:  cfg.MetricsToken,
		WebhookToken:  cfg.WebhookToken,
		Identity:      identitySvc,
		Playstate:     playstateSvc,
		Workers:       workers,
		Jobs:          jobsRunner,
		JobsQueue:     jobQueue,
		Metadata:      &metadataAdminAdapter{svc: metadataSvc},
		ExportBlobs:   blobs,
		IdentityGraph: &identityGraphAdminAdapter{svc: catalogSvc},
		Libraries:     deps.LibraryAdmin,
		OnLibraryDeleted: func(libraryID int64) {
			catalogSvc.RemoveLibrary(libraryID)
		},
		StopPlaybackSession: func(stopCtx context.Context, sessionID int64) error {
			scheduler.ReleaseSession(sessionID)
			playstateSvc.ClearActiveStream(stopCtx, sessionID)
			return nil
		},
		SetupLock:          deps.SetupLock,
		SegmentStats:       segments,
		SchedulerStats:     scheduler,
		CatalogStats:       catalogMetricsAdapter{svc: catalogSvc},
		HTTPMetrics:        httpStats,
		PGPoolStats:        pgPoolStats,
		IndexBlobStats:     indexBlobStatsAdapter{svc: mediaPlaneSvc},
		ComputeRouterStats: computeRouterStatsAdapter{router: cRouter},
		KeyRotator:         rotatorAdapter,
		Diagnostics:        diagnostics,
		MediaDiagnostics:   newNodeMediaDiagnosticsAdapter(deps.Pools, jobsRunner, deps.AssetResolver, eventBus),
		HealthChecker:      healthChecker,
		Now:                nowFn,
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
			Blobs:                     blobs,
			Bus:                       eventBus,
			Diagnostics:               diagnostics,
			ReleaseSession:            scheduler.ReleaseSession,
			Now:                       nowFn,
		})
		embyHandler = embyAdapter.Handler()
	}

	defaultPrimaryGroup := "/other"
	if cfg.EnableEmby {
		defaultPrimaryGroup = "/emby"
	}

	var (
		primaryPeerSegH     = peerSegHandler
		primaryPeerComputeH = peerComputeHandler
		internalHandler     http.Handler
	)
	if strings.TrimSpace(cfg.InternalListenAddr) != "" {
		// Isolate peer-to-peer internal routes exclusively onto the dedicated
		// internal listener, removing them from the public primary handler.
		primaryPeerSegH = nil
		primaryPeerComputeH = nil
		internalHandler = wrapObservability(
			buildInternalHandler(peerSegHandler, peerComputeHandler),
			logger,
			httpStats,
			"/internal",
		)
	}

	uiHandler, _ := webui.NewHandler(webui.Config{
		Enabled: cfg.ServeUI,
		Dir:     cfg.UIDir,
	})
	pprofHandler := newAdminPprofHandler(identitySvc, cfg.MetricsToken)
	primaryMux := http.NewServeMux()
	primaryMux.Handle("/admin/v1/debug/pprof/", pprofHandler)
	primaryMux.Handle("/admin/v1/debug/pprof", pprofHandler)
	primaryMux.Handle("/", buildPrimaryHandler(
		adminAPIHandler.Routes(),
		apiV1Handler.Routes(),
		mediaPlaneSvc.Handler(),
		primaryPeerSegH,
		primaryPeerComputeH,
		embyHandler,
		uiHandler,
	))

	primaryHandler := wrapObservability(
		primaryMux,
		logger,
		httpStats,
		defaultPrimaryGroup,
		newTrustedProxyIPResolver(cfg.TrustedProxies),
	)

	n := &Node{
		cfg:             cfg,
		logger:          logger,
		now:             nowFn,
		pools:           deps.Pools,
		eventBus:        eventBus,
		ownsBus:         ownsBus,
		blobs:           blobs,
		segments:         segments,
		peerStore:        peerStore,
		ownedTieredStore: ownedTieredStore,
		ownedRingStore:   ownedRingStore,
		ticketSigner:     signer,
		workerAuth:       workerAuth,
		keyStore:         keyStore,
		computeRing:      computeRing,
		leaseManager:     leaseManager,
		computeRouter:    cRouter,
		codecProvider:    codecProvider,
		localHW:          localHW,
		warmPool:         warmPool,
		audioPool:        audioPool,
		bgPool:           bgPool,
		indexBuilder:    indexBuilder,
		searchClient:    searchClient,
		searchSyncer:    searchSyncer,
		searchRestarts:  searchRestarts,
		identity:        identitySvc,
		catalog:         catalogSvc,
		collections:     collectionsSvc,
		playstate:       playstateSvc,
		metadata:        metadataSvc,
		scanner:         scanner,
		mediaProber:     mediaProber,
		probeRepo:       probeRepo,
		targetResolver:  deps.LibraryTargetResolver,
		probeFlight:     singleflight.New[int64, probeFlightResult](defaultRustProbeLimit),
		jobQueue:        jobQueue,
		jobsRunner:      jobsRunner,
		workers:         workers,
		scheduler:       scheduler,
		assetResolver:   deps.AssetResolver,
		mediaPlane:      mediaPlaneSvc,
		apiV1:           apiV1Handler,
		adminAPI:        adminAPIHandler,
		embyAdapter:     embyAdapter,
		primaryHandler:  primaryHandler,
		internalHandler: internalHandler,
		liveBlobLister:  deps.LiveBlobKeyLister,
		blobGCInterval:  deps.BlobGCInterval,
	}
	rotatorAdapter.node = n
	adminAPIHandler.SetExtendedOpsMetrics(newExtendedOpsMetricsAdapter(n))
	if mediaProber != nil && probeRepo != nil {
		catalogSvc.SetOnDemandProber(n.onDemandProbeItem)
	}

	// Subscribe bus.TopicCatalogDelta -> incremental catalog.Service.RefreshItems (or RefreshLibrary fallback)
	// + detail/asset cache invalidation.
	type assetCacheInvalidator interface {
		InvalidateAsset(assetID int64)
		InvalidateLibrary(libraryID int64)
		InvalidateAll()
	}
	assetInv, _ := deps.AssetResolver.(assetCacheInvalidator)
	n.unsubCatalog = eventBus.Subscribe(bus.TopicCatalogDelta, func(evCtx context.Context, ev bus.Event) {
		var payload struct {
			LibraryID       int64   `json:"library_id"`
			Deleted         bool    `json:"deleted"`
			ItemID          int64   `json:"item_id"`
			ItemIDs         []int64 `json:"item_ids"`
			AssetID         int64   `json:"asset_id"`
			AssetOnly       bool    `json:"asset_only"`
			AffectedUserIDs []int64 `json:"affected_user_ids"`
			InvalidateUsers bool    `json:"invalidate_users"`
		}
		if len(ev.Payload) > 0 {
			_ = json.Unmarshal(ev.Payload, &payload)
		}
		if payload.InvalidateUsers {
			catalogSvc.Index().InvalidateAllUsers()
		} else {
			for _, uid := range payload.AffectedUserIDs {
				if uid > 0 {
					catalogSvc.Index().InvalidateUser(uid)
				}
			}
		}
		if payload.Deleted && payload.LibraryID > 0 {
			if assetInv != nil {
				assetInv.InvalidateLibrary(payload.LibraryID)
			}
			catalogSvc.RemoveLibrary(payload.LibraryID)
			return
		}
		if payload.ItemID > 0 {
			catalogSvc.InvalidateDetail(payload.ItemID)
		}
		for _, id := range payload.ItemIDs {
			if id > 0 {
				catalogSvc.InvalidateDetail(id)
			}
		}
		if assetInv != nil {
			if payload.AssetID > 0 {
				assetInv.InvalidateAsset(payload.AssetID)
			} else if payload.LibraryID > 0 {
				assetInv.InvalidateLibrary(payload.LibraryID)
			} else {
				assetInv.InvalidateAll()
			}
		}
		if payload.AssetOnly {
			return
		}
		if payload.LibraryID > 0 {
			targetIDs := payload.ItemIDs
			if len(targetIDs) == 0 && payload.ItemID > 0 {
				targetIDs = []int64{payload.ItemID}
			}
			if len(targetIDs) > 0 {
				if err := catalogSvc.RefreshItems(evCtx, payload.LibraryID, targetIDs); err != nil && !errors.Is(err, catalog.ErrNotFound) {
					logger.Warn("catalog incremental refresh failed", "node_id", cfg.NodeID, "library_id", payload.LibraryID, "err", err)
				}
				return
			}
			if err := catalogSvc.RefreshLibrary(evCtx, payload.LibraryID); err != nil {
				if errors.Is(err, catalog.ErrNotFound) {
					catalogSvc.RemoveLibrary(payload.LibraryID)
				} else {
					logger.Warn("catalog delta refresh failed", "node_id", cfg.NodeID, "library_id", payload.LibraryID, "err", err)
				}
			}
			return
		}
		if err := catalogSvc.RefreshAll(evCtx); err != nil {
			logger.Warn("catalog full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
	})
	unsubEpoch := eventBus.Subscribe(bus.TopicEpochReset, func(evCtx context.Context, ev bus.Event) {
		n.busEpochResets.Add(1)
		logger.Warn("event bus epoch reset received; reloading full catalog snapshot and security key rings",
			"node_id", cfg.NodeID,
			"payload", string(ev.Payload),
		)
		catalogSvc.Index().InvalidateAllUsers()
		if assetInv != nil {
			assetInv.InvalidateAll()
		}
		if err := catalogSvc.RefreshAll(evCtx); err != nil {
			logger.Warn("catalog epoch-reset full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
		if err := n.syncKeyRingsFromStore(evCtx, true); err != nil {
			logger.Warn("security key ring epoch-reset reload failed", "node_id", cfg.NodeID, "err", err)
		}
	})
	unsubKeyRotation := eventBus.Subscribe(bus.TopicKeyRotation, func(evCtx context.Context, ev bus.Event) {
		if ev.NodeID != "" && ev.NodeID == cfg.NodeID {
			return
		}
		var payload keyRotationEvent
		if len(ev.Payload) > 0 {
			_ = json.Unmarshal(ev.Payload, &payload)
		}
		reloadCtx := evCtx
		if reloadCtx == nil {
			reloadCtx = context.Background()
		}
		reloadCtx, cancel := context.WithTimeout(reloadCtx, 5*time.Second)
		defer cancel()
		if err := n.reloadKeyRingKind(reloadCtx, payload.Kind, true); err != nil {
			logger.Warn("cluster key rotation reload failed",
				"node_id", cfg.NodeID,
				"kind", payload.Kind,
				"active_epoch", payload.ActiveEpoch,
				"err", err,
			)
		}
	})
	unsubDelta := n.unsubCatalog
	n.unsubCatalog = func() {
		unsubDelta()
		unsubEpoch()
		unsubKeyRotation()
	}

	// Register homogeneous background job handlers.
	n.registerJobHandlers(deps.LibraryTargetResolver, deps.LiveBlobKeyLister, deps.ExternalSubtitleStore, deps.MediaIndexStore)

	return n, nil
}

// Handler returns the primary HTTP handler mounting /healthz, /admin/v1/*,
// /api/v1/*, /media/v1/*, and (when EnableEmby is true) the Emby adapter.
func (n *Node) Handler() http.Handler {
	return n.primaryHandler
}

// InternalHandler returns the dedicated internal peer-to-peer HTTP handler
// mounting /internal/v1/segments/* and /internal/v1/compute/segment when
// InternalListenAddr is configured, or nil in single-listener setups.
func (n *Node) InternalHandler() http.Handler {
	return n.internalHandler
}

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

// InternalAddr returns the bound TCP address of the dedicated internal HTTP
// listener after Start, or empty string if no internal listener is running.
func (n *Node) InternalAddr() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.internalLn == nil {
		return ""
	}
	return n.internalLn.Addr().String()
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

// ComputeRing returns the node's consistent-hash cluster ring when configured, or nil.
func (n *Node) ComputeRing() *cluster.Ring { return n.computeRing }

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
