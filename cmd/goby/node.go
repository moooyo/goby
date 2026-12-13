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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
	bgPool           *gpupool.Pool
	searchClient     *search.Client
	searchSyncer     *catalog.SearchSyncer
	searchRestarts   *atomic.Int64
	identity         *identity.Service
	catalog          *catalog.Service
	collections      *collections.Service
	playstate        *playstate.Service
	metadata         *metadata.Service
	scanner        *ingest.Scanner
	mediaProber    ingest.Prober
	probeRepo      ingest.AssetProbeRepository
	targetResolver LibraryTargetResolver
	probeFlight    *singleflight.Group[int64, probeFlightResult]
	jobQueue       jobs.Queue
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
		blobStore   blob.Store
		segStore    segcache.Store = ringStore
		tieredStore *segcache.TieredStore
	)
	if cfg.S3Endpoint != "" && cfg.S3Bucket != "" {
		s3c, s3Err := s3client.New(s3client.Config{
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
		tieredStore, err = segcache.NewTieredStore(ringStore, s3c, cfg.S3Prefix)
		if err != nil {
			_ = ringStore.Close()
			_ = eventBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init S3 tiered segcache: %w", err)
		}
		segStore = tieredStore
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

	storageCache := newPGStorageCache(cfg.MediaRoot)
	assetResolver := newPGAssetResolver(pools.Foreground, storageCache)
	libAdmin := &pgLibraryAdmin{pool: pools.Foreground, eventBus: eventBus, mediaRoot: cfg.MediaRoot}
	setupLock := newPGSetupLock(pools)

	helperBin := resolveLocalHelperBin(cfg, ffmpeg.HardwareMatrix{})
	var localHW *ffmpeg.HardwareMatrix
	if backend := strings.ToLower(strings.TrimSpace(cfg.HWBackend)); backend != "" && backend != ffmpeg.BackendSoftware {
		probeCtx, probeCancel := context.WithTimeout(ctx, 30*time.Second)
		hw := compute.ProbeHardware(probeCtx, helperBin, backend, cfg.HWDevice)
		probeCancel()
		localHW = &hw
		logger.Info("local hardware probe complete",
			"node_id", cfg.NodeID,
			"helper_bin", helperBin,
			"requested_backend", backend,
			"backend", hw.Backend,
			"device", hw.DevicePath,
			"vendor", hw.Vendor,
			"decode_codecs", len(hw.Decode),
			"encode_codecs", len(hw.Encode),
		)
	}

	var leaseStore cluster.LeaseStore
	if strings.TrimSpace(cfg.InternalURL) != "" {
		leaseStore = cluster.NewPGLeaseStore(pools.Foreground)
	}

	deps := Dependencies{
		Logger:            logger,
		Pools:             pools,
		Bus:               eventBus,
		Blobs:             blobStore,
		Segments:          segStore,
		KeyRingStore:      newPGSecurityKeyStore(pools.Foreground),
		ClusterLeaseStore: leaseStore,
		LocalHardware:     localHW,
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
			return resolvePGLibraryTarget(resolveCtx, pools.Background, storageCache, libraryID)
		},
		LiveBlobKeyLister: func(listCtx context.Context) (map[string]struct{}, error) {
			return listPGLiveBlobKeys(listCtx, pools.Background)
		},
		ExternalSubtitleStore: &pgExternalSubtitleStore{pool: pools.Background},
		MediaIndexStore:       &pgMediaIndexStore{pool: pools.Background},
		AssetLibraryResolver:  assetResolver.ResolveAssetLibraryID,
		AssetItemResolver:     assetResolver.ResolveAssetItemID,
		LibraryAdmin:          libAdmin,
		SetupLock:             setupLock,
	}

	node, err := NewNode(cfg, deps)
	if err != nil {
		if tieredStore != nil {
			_ = tieredStore.Close()
		}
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
	node.ownedTieredStore = tieredStore
	if node.ticketSigner != nil {
		node.ticketSigner.SetRequireAuthGen(true)
	}
	if err := applyEnvBootstrap(ctx, cfg, node, setupLock, libAdmin); err != nil {
		_ = node.Close(context.Background())
		return nil, err
	}
	return node, nil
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
		peerStore      *segcache.PeerStore
		peerSegHandler http.Handler
		leaseManager   *cluster.LeaseManager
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

	catalogIdx := catalog.NewIndex(catalog.IndexConfig{
		MaxMemoryBytes: int64(cfg.CQRSMaxMB) << 20,
		MaxCachedUsers: catalog.DefaultMaxCachedUsers,
	})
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
	var bgPool *gpupool.Pool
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
			Pool:     warmPool,
			Hardware: localHW,
		}
		if workerAuth != nil {
			workerClient := &http.Client{
				Transport: &http.Transport{
					Proxy: http.ProxyFromEnvironment,
					DialContext: (&net.Dialer{
						Timeout:   5 * time.Second,
						KeepAlive: 30 * time.Second,
					}).DialContext,
					ForceAttemptHTTP2:     true,
					MaxIdleConns:          128,
					MaxIdleConnsPerHost:   32,
					IdleConnTimeout:       90 * time.Second,
					TLSHandshakeTimeout:   10 * time.Second,
					ResponseHeaderTimeout: 30 * time.Second,
					ExpectContinueTimeout: 1 * time.Second,
				},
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
		mediaPlaneSvc.SetMediaIndexBuilder(&rustMediaIndexBuilder{pool: bgPool})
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
		segments:        segments,
		peerStore:       peerStore,
		ownedRingStore:  ownedRingStore,
		ticketSigner:    signer,
		workerAuth:      workerAuth,
		keyStore:        keyStore,
		computeRing:     computeRing,
		leaseManager:    leaseManager,
		computeRouter:   cRouter,
		codecProvider:   codecProvider,
		localHW:         localHW,
		warmPool:        warmPool,
		bgPool:          bgPool,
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

// RotateTicketKeys atomically persists (when KeyRingStore is configured),
// swaps the node's media capability ticket signing and verification key ring,
// and broadcasts bus.TopicKeyRotation so peer replicas converge immediately.
func (n *Node) RotateTicketKeys(ring ticket.KeyRing) error {
	return n.RotateTicketKeysContext(context.Background(), ring)
}

// RotateTicketKeysContext is the context-aware variant of RotateTicketKeys.
func (n *Node) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	if n.ticketSigner == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	persisted, err := persistedFromTicketRing(ring)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx := ctx
	if _, hasDeadline := opCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(opCtx, 5*time.Second)
		defer cancel()
	}
	if n.keyStore != nil {
		if err := n.keyStore.EnsureSchema(opCtx); err != nil {
			return fmt.Errorf("goby-next: ensure key ring schema: %w", err)
		}
		if err := n.keyStore.SaveKeyRing(opCtx, persisted); err != nil {
			return fmt.Errorf("goby-next: persist ticket key ring: %w", err)
		}
	}
	if err := n.ticketSigner.Rotate(ring); err != nil {
		return err
	}
	if n.eventBus != nil {
		if err := n.eventBus.Publish(opCtx, bus.TopicKeyRotation, keyRotationEvent{
			Kind:        keyRingKindTicket,
			ActiveEpoch: ring.ActiveEpoch,
		}); err != nil {
			n.logger.Warn("failed to publish ticket key rotation notification",
				"node_id", n.cfg.NodeID,
				"active_epoch", ring.ActiveEpoch,
				"err", err,
			)
		}
	}
	return nil
}

// RotateWorkerKeys atomically persists (when KeyRingStore is configured),
// swaps the node's mutual HMAC worker/peer authentication key ring, and
// broadcasts bus.TopicKeyRotation so peer replicas converge immediately.
func (n *Node) RotateWorkerKeys(ring workerwire.KeyRing) error {
	return n.RotateWorkerKeysContext(context.Background(), ring)
}

// RotateWorkerKeysContext is the context-aware variant of RotateWorkerKeys.
func (n *Node) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	if n.workerAuth == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	persisted, err := persistedFromWorkerRing(ring)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opCtx := ctx
	if _, hasDeadline := opCtx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(opCtx, 5*time.Second)
		defer cancel()
	}
	if n.keyStore != nil {
		if err := n.keyStore.EnsureSchema(opCtx); err != nil {
			return fmt.Errorf("goby-next: ensure key ring schema: %w", err)
		}
		if err := n.keyStore.SaveKeyRing(opCtx, persisted); err != nil {
			return fmt.Errorf("goby-next: persist worker key ring: %w", err)
		}
	}
	if err := n.workerAuth.Rotate(ring); err != nil {
		return err
	}
	if n.eventBus != nil {
		if err := n.eventBus.Publish(opCtx, bus.TopicKeyRotation, keyRotationEvent{
			Kind:        keyRingKindWorker,
			ActiveEpoch: ring.ActiveEpoch,
		}); err != nil {
			n.logger.Warn("failed to publish worker key rotation notification",
				"node_id", n.cfg.NodeID,
				"active_epoch", ring.ActiveEpoch,
				"err", err,
			)
		}
	}
	return nil
}

// ReloadKeysFromFiles re-reads configured GOBY_TICKET_KEYS_FILE and/or
// GOBY_WORKER_KEYS_FILE and atomically rotates the live key rings with
// structured audit logging (never logging secret material).
func (n *Node) ReloadKeysFromFiles() error {
	var errs []error
	ticketFile := strings.TrimSpace(n.cfg.TicketKeysFile)
	workerFile := strings.TrimSpace(n.cfg.WorkerKeysFile)
	if ticketFile == "" && workerFile == "" {
		n.logger.Info("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("node_id", n.cfg.NodeID),
			slog.String("status", "skipped_no_files"),
		)
		return nil
	}

	if ticketFile != "" {
		raw, err := readKeyRingFile(ticketFile)
		if err != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "read_error"),
				slog.Any("err", err),
			)
			errs = append(errs, fmt.Errorf("ticket keys file read: %w", err))
		} else if ring, parseErr := ticket.ParseKeyRing(raw, ""); parseErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "parse_error"),
			)
			errs = append(errs, errors.New("ticket keys file invalid key ring"))
		} else if rotErr := n.RotateTicketKeys(ring); rotErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "rotate_error"),
				slog.Any("err", rotErr),
			)
			errs = append(errs, rotErr)
		} else {
			n.logger.Info("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "ticket"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "ok"),
				slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
				slog.Int("key_count", len(ring.Keys)),
			)
		}
	}

	if workerFile != "" {
		raw, err := readKeyRingFile(workerFile)
		if err != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "read_error"),
				slog.Any("err", err),
			)
			errs = append(errs, fmt.Errorf("worker keys file read: %w", err))
		} else if ring, parseErr := workerwire.ParseKeyRing(raw, ""); parseErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "parse_error"),
			)
			errs = append(errs, errors.New("worker keys file invalid key ring"))
		} else if rotErr := n.RotateWorkerKeys(ring); rotErr != nil {
			n.logger.Error("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "rotate_error"),
				slog.Any("err", rotErr),
			)
			errs = append(errs, rotErr)
		} else {
			n.logger.Info("key_rotation_audit",
				slog.String("event", "key_rotation_audit"),
				slog.String("trigger", "sighup"),
				slog.String("kind", "worker"),
				slog.String("node_id", n.cfg.NodeID),
				slog.String("status", "ok"),
				slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
				slog.Int("key_count", len(ring.Keys)),
			)
		}
	}

	return errors.Join(errs...)
}

type keyRotatorAdapter struct {
	node       *Node
	signer     *ticket.Signer
	workerAuth *workerwire.Authenticator
}

func (a *keyRotatorAdapter) RotateTicketKeys(ring ticket.KeyRing) error {
	if a.node != nil {
		return a.node.RotateTicketKeys(ring)
	}
	if a.signer == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	return a.signer.Rotate(ring)
}

func (a *keyRotatorAdapter) RotateTicketKeysContext(ctx context.Context, ring ticket.KeyRing) error {
	if a.node != nil {
		return a.node.RotateTicketKeysContext(ctx, ring)
	}
	return a.RotateTicketKeys(ring)
}

func (a *keyRotatorAdapter) RotateWorkerKeys(ring workerwire.KeyRing) error {
	if a.node != nil {
		return a.node.RotateWorkerKeys(ring)
	}
	if a.workerAuth == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	return a.workerAuth.Rotate(ring)
}

func (a *keyRotatorAdapter) RotateWorkerKeysContext(ctx context.Context, ring workerwire.KeyRing) error {
	if a.node != nil {
		return a.node.RotateWorkerKeysContext(ctx, ring)
	}
	return a.RotateWorkerKeys(ring)
}

func (a *keyRotatorAdapter) KeyRingStatus() adminapi.KeyRingStatus {
	var st adminapi.KeyRingStatus
	if a.signer != nil {
		st.TicketActiveEpoch, st.TicketKeyCount = a.signer.KeyRingStats()
	}
	if a.workerAuth != nil {
		st.WorkerActiveEpoch, st.WorkerKeyCount = a.workerAuth.KeyRingStats()
	}
	return st
}

const (
	keyRingKindTicket = "ticket"
	keyRingKindWorker = "worker"
)

type keyRotationEvent struct {
	Kind        string `json:"kind"`
	ActiveEpoch uint32 `json:"active_epoch"`
}

// PersistedKeyRing stores the active and optional previous verification epoch
// for a cluster-synchronized key ring ("ticket" or "worker").
type PersistedKeyRing struct {
	Kind          string
	ActiveEpoch   uint32
	ActiveKey     []byte
	PreviousEpoch uint32
	PreviousKey   []byte
	UpdatedAt     time.Time
}

// ErrStaleKeyEpoch is returned by SecurityKeyStore.SaveKeyRing when the caller
// attempts to persist a key ring whose active_epoch is strictly older than the
// cluster's currently persisted active_epoch, preventing HA split-brain.
var ErrStaleKeyEpoch = errors.New("security key rotation rejected: stale epoch behind persisted cluster epoch")

// SecurityKeyStore persists cluster-wide rotated key epochs in authoritative
// shared storage (PostgreSQL goby_security_key_rings) so all homogeneous nodes
// converge on live rotations and survive cold restarts.
type SecurityKeyStore interface {
	EnsureSchema(ctx context.Context) error
	LoadKeyRing(ctx context.Context, kind string) (PersistedKeyRing, bool, error)
	SaveKeyRing(ctx context.Context, ring PersistedKeyRing) error
}

type pgSecurityKeyStore struct {
	pool       *pgxpool.Pool
	schemaMu   sync.Mutex
	schemaDone bool
}

func newPGSecurityKeyStore(pool *pgxpool.Pool) *pgSecurityKeyStore {
	if pool == nil {
		return nil
	}
	return &pgSecurityKeyStore{pool: pool}
}

func (s *pgSecurityKeyStore) EnsureSchema(ctx context.Context) error {
	if s == nil || s.pool == nil {
		return nil
	}
	s.schemaMu.Lock()
	if s.schemaDone {
		s.schemaMu.Unlock()
		return nil
	}
	s.schemaMu.Unlock()

	if _, err := s.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS goby_security_key_rings (
			kind           TEXT PRIMARY KEY,
			active_epoch   INTEGER NOT NULL,
			active_key     BYTEA NOT NULL,
			previous_epoch INTEGER,
			previous_key   BYTEA,
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return err
	}

	s.schemaMu.Lock()
	s.schemaDone = true
	s.schemaMu.Unlock()
	return nil
}

func (s *pgSecurityKeyStore) LoadKeyRing(ctx context.Context, kind string) (PersistedKeyRing, bool, error) {
	if s == nil || s.pool == nil {
		return PersistedKeyRing{}, false, nil
	}
	var (
		activeEpoch int32
		activeKey   []byte
		prevEpoch   *int32
		prevKey     []byte
		updatedAt   time.Time
	)
	err := s.pool.QueryRow(ctx, `
		SELECT active_epoch, active_key, previous_epoch, previous_key, updated_at
		FROM goby_security_key_rings
		WHERE kind = $1
	`, kind).Scan(&activeEpoch, &activeKey, &prevEpoch, &prevKey, &updatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PersistedKeyRing{}, false, nil
		}
		return PersistedKeyRing{}, false, err
	}
	if activeEpoch <= 0 || len(activeKey) == 0 {
		return PersistedKeyRing{}, false, nil
	}
	out := PersistedKeyRing{
		Kind:        kind,
		ActiveEpoch: uint32(activeEpoch),
		ActiveKey:   append([]byte(nil), activeKey...),
		UpdatedAt:   updatedAt,
	}
	if prevEpoch != nil && *prevEpoch > 0 && len(prevKey) > 0 {
		out.PreviousEpoch = uint32(*prevEpoch)
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, true, nil
}

func (s *pgSecurityKeyStore) SaveKeyRing(ctx context.Context, ring PersistedKeyRing) error {
	if s == nil || s.pool == nil {
		return nil
	}
	var prevEpoch any
	var prevKey any
	if ring.PreviousEpoch > 0 && len(ring.PreviousKey) > 0 {
		prevEpoch = int32(ring.PreviousEpoch)
		prevKey = ring.PreviousKey
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO goby_security_key_rings (kind, active_epoch, active_key, previous_epoch, previous_key, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (kind) DO UPDATE
		SET active_epoch   = EXCLUDED.active_epoch,
		    active_key     = EXCLUDED.active_key,
		    previous_epoch = EXCLUDED.previous_epoch,
		    previous_key   = EXCLUDED.previous_key,
		    updated_at     = now()
		WHERE EXCLUDED.active_epoch >= goby_security_key_rings.active_epoch
	`, ring.Kind, int32(ring.ActiveEpoch), ring.ActiveKey, prevEpoch, prevKey)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrStaleKeyEpoch
	}
	return nil
}

func persistedFromTicketRing(ring ticket.KeyRing) (PersistedKeyRing, error) {
	if ring.ActiveEpoch == 0 || len(ring.Keys) == 0 {
		return PersistedKeyRing{}, ticket.ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < 32 {
		return PersistedKeyRing{}, ticket.ErrWeakSecret
	}
	var prevEpoch uint32
	var prevKey []byte
	for ep, k := range ring.Keys {
		if len(k) < 32 {
			return PersistedKeyRing{}, ticket.ErrWeakSecret
		}
		if ep < ring.ActiveEpoch && ep > prevEpoch {
			prevEpoch = ep
			prevKey = k
		}
	}
	out := PersistedKeyRing{
		Kind:        keyRingKindTicket,
		ActiveEpoch: ring.ActiveEpoch,
		ActiveKey:   append([]byte(nil), activeKey...),
	}
	if prevEpoch > 0 && len(prevKey) >= 32 {
		out.PreviousEpoch = prevEpoch
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, nil
}

func ticketRingFromPersisted(p PersistedKeyRing) (ticket.KeyRing, error) {
	if p.ActiveEpoch == 0 || len(p.ActiveKey) < 32 {
		return ticket.KeyRing{}, ticket.ErrWeakSecret
	}
	keys := map[uint32][]byte{
		p.ActiveEpoch: append([]byte(nil), p.ActiveKey...),
	}
	if p.PreviousEpoch > 0 && p.PreviousEpoch != p.ActiveEpoch && len(p.PreviousKey) >= 32 {
		keys[p.PreviousEpoch] = append([]byte(nil), p.PreviousKey...)
	}
	return ticket.KeyRing{ActiveEpoch: p.ActiveEpoch, Keys: keys}, nil
}

func persistedFromWorkerRing(ring workerwire.KeyRing) (PersistedKeyRing, error) {
	if ring.ActiveEpoch == 0 || len(ring.Keys) == 0 {
		return PersistedKeyRing{}, workerwire.ErrWeakSecret
	}
	activeKey, ok := ring.Keys[ring.ActiveEpoch]
	if !ok || len(activeKey) < 32 {
		return PersistedKeyRing{}, workerwire.ErrWeakSecret
	}
	var prevEpoch uint32
	var prevKey []byte
	for ep, k := range ring.Keys {
		if len(k) < 32 {
			return PersistedKeyRing{}, workerwire.ErrWeakSecret
		}
		if ep < ring.ActiveEpoch && ep > prevEpoch {
			prevEpoch = ep
			prevKey = k
		}
	}
	out := PersistedKeyRing{
		Kind:        keyRingKindWorker,
		ActiveEpoch: ring.ActiveEpoch,
		ActiveKey:   append([]byte(nil), activeKey...),
	}
	if prevEpoch > 0 && len(prevKey) >= 32 {
		out.PreviousEpoch = prevEpoch
		out.PreviousKey = append([]byte(nil), prevKey...)
	}
	return out, nil
}

func workerRingFromPersisted(p PersistedKeyRing) (workerwire.KeyRing, error) {
	if p.ActiveEpoch == 0 || len(p.ActiveKey) < 32 {
		return workerwire.KeyRing{}, workerwire.ErrWeakSecret
	}
	keys := map[uint32][]byte{
		p.ActiveEpoch: append([]byte(nil), p.ActiveKey...),
	}
	if p.PreviousEpoch > 0 && p.PreviousEpoch != p.ActiveEpoch && len(p.PreviousKey) >= 32 {
		keys[p.PreviousEpoch] = append([]byte(nil), p.PreviousKey...)
	}
	return workerwire.KeyRing{ActiveEpoch: p.ActiveEpoch, Keys: keys}, nil
}

func (n *Node) syncKeyRingsFromStore(ctx context.Context, allowEqual bool) error {
	if n == nil || n.keyStore == nil {
		return nil
	}
	if err := n.keyStore.EnsureSchema(ctx); err != nil {
		return err
	}
	return errors.Join(
		n.reloadKeyRingKind(ctx, keyRingKindTicket, allowEqual),
		n.reloadKeyRingKind(ctx, keyRingKindWorker, allowEqual),
	)
}

func (n *Node) reloadKeyRingKind(ctx context.Context, kind string, allowEqual bool) error {
	if n == nil || n.keyStore == nil {
		return nil
	}
	if kind == "" {
		return n.syncKeyRingsFromStore(ctx, allowEqual)
	}
	switch kind {
	case keyRingKindTicket:
		if n.ticketSigner == nil {
			return nil
		}
		persisted, ok, err := n.keyStore.LoadKeyRing(ctx, keyRingKindTicket)
		if err != nil || !ok {
			return err
		}
		curEpoch, _ := n.ticketSigner.KeyRingStats()
		if persisted.ActiveEpoch < curEpoch || (!allowEqual && persisted.ActiveEpoch == curEpoch) {
			return nil
		}
		ring, err := ticketRingFromPersisted(persisted)
		if err != nil {
			return err
		}
		return n.ticketSigner.Rotate(ring)
	case keyRingKindWorker:
		if n.workerAuth == nil {
			return nil
		}
		persisted, ok, err := n.keyStore.LoadKeyRing(ctx, keyRingKindWorker)
		if err != nil || !ok {
			return err
		}
		curEpoch, _ := n.workerAuth.KeyRingStats()
		if persisted.ActiveEpoch < curEpoch || (!allowEqual && persisted.ActiveEpoch == curEpoch) {
			return nil
		}
		ring, err := workerRingFromPersisted(persisted)
		if err != nil {
			return err
		}
		return n.workerAuth.Rotate(ring)
	default:
		return nil
	}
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
