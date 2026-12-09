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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/compat/emby"
	"github.com/moooyo/goby/internal/compat/plex"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/s3client"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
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

	Pools        *pg.Pools
	Bus          bus.Bus
	Blobs        blob.Store
	Segments     segcache.Store
	TicketSigner *ticket.Signer
	WorkerAuth   *workerwire.Authenticator

	IdentityRepo   identity.Repository
	IdentityOpts   []identity.Option
	CatalogRepo    catalog.Repository
	PlaystateStore playstate.Store
	MetadataRepo   metadata.Repository
	IngestRepo     ingest.Repository
	JobQueue       jobs.Queue
	WorkerRepo     compute.WorkerRepository
	AssetResolver  mediaplane.AssetResolver

	TranscodeRunner       compute.BackendRunner
	SchedulerConfig       compute.SchedulerConfig
	FallbackProber        ingest.FallbackProber
	LibraryTargetResolver LibraryTargetResolver
	LiveBlobKeyLister     LiveBlobKeyLister
	ExternalSubtitleStore ExternalSubtitleStore
	AssetLibraryResolver  func(ctx context.Context, assetID int64) (int64, bool)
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
	now    func() time.Time

	pools        *pg.Pools
	ownsPools    bool
	eventBus     bus.Bus
	ownsBus      bool
	ownedStorage *pgStorageCache

	blobs      blob.Store
	segments   segcache.Store
	identity   *identity.Service
	catalog    *catalog.Service
	playstate  *playstate.Service
	metadata   *metadata.Service
	scanner    *ingest.Scanner
	jobsRunner *jobs.Runner
	workers    *compute.WorkerRegistry
	scheduler  *compute.Scheduler
	mediaPlane *mediaplane.Service

	apiV1       *apiv1.Handler
	adminAPI    *adminapi.Handler
	embyAdapter *emby.Adapter
	plexAdapter *plex.Adapter

	primaryHandler http.Handler
	plexHandler    http.Handler

	unsubCatalog func()

	mu         sync.Mutex
	started    bool
	closed     bool
	primaryLn  net.Listener
	plexLn     net.Listener
	primarySrv *http.Server
	plexSrv    *http.Server
	srvWG      sync.WaitGroup
}

// NewPGNode opens isolated PostgreSQL 17 foreground/background pools, executes
// idempotent schema migrations under a PostgreSQL transaction advisory lock
// (zero leader role split), wires production substrates, and returns a Node.
func NewPGNode(ctx context.Context, cfg Config) (*Node, error) {
	cfg = cfg.withDefaults()
	if err := cfg.ValidateForPG(); err != nil {
		return nil, err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	pools, err := pg.Open(ctx, pg.DefaultConfig(cfg.DatabaseURL))
	if err != nil {
		return nil, fmt.Errorf("goby-next: open postgres pools: %w", err)
	}

	if err := pg.Migrate(ctx, pools.Foreground); err != nil {
		pools.Close()
		return nil, fmt.Errorf("goby-next: migrate postgres schema: %w", err)
	}

	pgBus, err := bus.NewPGBus(ctx, pools.Background, cfg.NodeID)
	if err != nil {
		pools.Close()
		return nil, fmt.Errorf("goby-next: start postgres event bus: %w", err)
	}

	ringStore, err := segcache.NewRingStore(int64(cfg.SegCacheMaxMB)<<20, cfg.SegCacheSpillDir)
	if err != nil {
		_ = pgBus.Close()
		pools.Close()
		return nil, fmt.Errorf("goby-next: init segcache: %w", err)
	}

	var (
		blobStore blob.Store
		segStore  segcache.Store = ringStore
	)
	if cfg.S3Endpoint != "" && cfg.S3Bucket != "" {
		s3c, s3Err := s3client.New(s3client.Config{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			Bucket:          cfg.S3Bucket,
			AccessKeyID:     cfg.S3AccessKey,
			SecretAccessKey: cfg.S3SecretKey,
			UsePathStyle:    cfg.S3PathStyle,
		})
		if s3Err != nil {
			_ = pgBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init S3 client: %w", s3Err)
		}
		blobStore, err = blob.NewS3Store(s3c, cfg.S3Prefix)
		if err != nil {
			_ = pgBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init S3 blob store: %w", err)
		}
		segStore, err = segcache.NewTieredStore(ringStore, s3c, cfg.S3Prefix)
		if err != nil {
			_ = pgBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init S3 tiered segcache: %w", err)
		}
	} else {
		blobDir := cfg.BlobDir
		if blobDir == "" {
			blobDir = filepath.Join(os.TempDir(), "goby-blobs")
		}
		blobStore, err = blob.NewLocalCAS(blobDir)
		if err != nil {
			_ = pgBus.Close()
			pools.Close()
			return nil, fmt.Errorf("goby-next: init local blob CAS: %w", err)
		}
	}

	storageCache := newPGStorageCache(cfg.MediaRoot)
	assetResolver := newPGAssetResolver(pools.Foreground, storageCache)
	libAdmin := &pgLibraryAdmin{pool: pools.Foreground, eventBus: pgBus}
	setupLock := &pgSetupLock{pool: pools.Background}

	deps := Dependencies{
		Logger:         logger,
		Pools:          pools,
		Bus:            pgBus,
		Blobs:          blobStore,
		Segments:       segStore,
		IdentityRepo:   identity.NewPGRepository(pools.Foreground),
		CatalogRepo:    catalog.NewPGRepository(pools.Foreground),
		PlaystateStore: playstate.NewPGStore(pools.Foreground),
		MetadataRepo:   metadata.NewPGRepository(pools.Foreground),
		IngestRepo:     ingest.NewPGRepository(pools.Background),
		JobQueue:       jobs.NewPGQueue(pools.Background),
		WorkerRepo:     compute.NewPGWorkerRepo(pools.Foreground),
		AssetResolver:  assetResolver,
		FallbackProber: &ffprobeFallbackProber{
			FFprobeBin: resolveFFprobeBin(cfg.FFprobeBin, cfg.FFmpegBin),
		},
		LibraryTargetResolver: func(resolveCtx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			return resolvePGLibraryTarget(resolveCtx, pools.Background, storageCache, libraryID)
		},
		LiveBlobKeyLister: func(listCtx context.Context) (map[string]struct{}, error) {
			return listPGLiveBlobKeys(listCtx, pools.Background)
		},
		ExternalSubtitleStore: &pgExternalSubtitleStore{pool: pools.Background},
		AssetLibraryResolver:  assetResolver.ResolveAssetLibraryID,
		LibraryAdmin:         libAdmin,
		SetupLock:            setupLock,
	}

	node, err := NewNode(cfg, deps)
	if err != nil {
		storageCache.Close()
		_ = pgBus.Close()
		pools.Close()
		return nil, err
	}
	node.ownsPools = true
	node.ownsBus = true
	node.ownedStorage = storageCache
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
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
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

	segments := deps.Segments
	if segments == nil {
		var err error
		segments, err = segcache.NewRingStore(int64(cfg.SegCacheMaxMB)<<20, cfg.SegCacheSpillDir)
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init segment cache: %w", err)
		}
	}

	signer := deps.TicketSigner
	if signer == nil {
		if len(cfg.TicketSecret) < minSecretBytes {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: ticket signer or >=%d-byte TicketSecret is required", minSecretBytes)
		}
		var err error
		signer, err = ticket.NewSigner(ticket.KeyRing{
			ActiveEpoch: 1,
			Keys: map[uint32][]byte{
				1: []byte(cfg.TicketSecret),
			},
		})
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init ticket signer: %w", err)
		}
	}

	workerAuth := deps.WorkerAuth
	if workerAuth == nil && cfg.WorkerSharedSecret != "" {
		var err error
		workerAuth, err = workerwire.NewAuthenticator([]byte(cfg.WorkerSharedSecret))
		if err != nil {
			if ownsBus {
				_ = eventBus.Close()
			}
			return nil, fmt.Errorf("goby-next: init worker authenticator: %w", err)
		}
	}

	var peerSegHandler http.Handler
	if len(cfg.PeerURLs) > 0 && workerAuth != nil && cfg.InternalURL != "" {
		peerStore, err := segcache.NewPeerStore(segments, segcache.PeerConfig{
			SelfURL:  cfg.InternalURL,
			PeerURLs: cfg.PeerURLs,
			Auth:     workerAuth,
			NodeID:   cfg.NodeID,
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
		lastPlayedMS := st.LastPlayedUnix
		if lastPlayedMS > 0 && lastPlayedMS < 1_000_000_000_000 {
			lastPlayedMS *= 1000
		}
		if st.PartialProgress {
			catalogSvc.ApplyProgressDelta(st.UserID, st.ItemID, st.PositionMS, lastPlayedMS)
			return
		}
		catalogSvc.ApplyPlaystate(st.UserID, st.ItemID, catalog.UserItemSummary{
			Watched:        st.Watched,
			PositionMS:     st.PositionMS,
			PlayCount:      st.PlayCount,
			Favorite:       st.Favorite,
			LastPlayedUnix: lastPlayedMS,
		})
	})
	playstateSvc.OnProgressDelta(func(delta playstate.ProgressDelta) {
		lastPlayedMS := delta.LastPlayedUnix
		if lastPlayedMS > 0 && lastPlayedMS < 1_000_000_000_000 {
			lastPlayedMS *= 1000
		}
		catalogSvc.ApplyProgressDelta(delta.UserID, delta.ItemID, delta.PositionMS, lastPlayedMS)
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

	workerRepo := deps.WorkerRepo
	if workerRepo == nil {
		workerRepo = compute.NewMemoryWorkerRepo()
	}
	workers := compute.NewWorkerRegistry(workerRepo, eventBus, 0)
	workers.SetClock(nowFn)

	tcRunner := deps.TranscodeRunner
	if tcRunner == nil {
		localRunner := &compute.LocalFFmpegRunner{
			FFmpegBin: cfg.FFmpegBin,
		}
		if workerAuth != nil {
			tcRunner = &compute.HybridRunner{
				Remote: &compute.RemoteWorkerRunner{
					Registry: workers,
					Auth:     workerAuth,
					CallerID: cfg.NodeID,
					Now:      nowFn,
				},
				Local: localRunner,
			}
		} else {
			tcRunner = localRunner
		}
	}
	scheduler, err := compute.NewScheduler(tcRunner, segments, deps.SchedulerConfig)
	if err != nil {
		_ = identitySvc.Close()
		if ownsBus {
			_ = eventBus.Close()
		}
		return nil, fmt.Errorf("goby-next: init compute scheduler: %w", err)
	}

	transcodeAdapter := &schedulerTranscodeAdapter{
		scheduler:   scheduler,
		blobs:       blobs,
		ffmpegBin:   cfg.FFmpegBin,
		internalURL: cfg.InternalURL,
		signer:      signer,
		now:         nowFn,
	}

	mediaPlaneSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations: identitySvc.RevocationCache(),
		Assets:      deps.AssetResolver,
		Segments:    segments,
		Blobs:       blobs,
		Transcoder:  transcodeAdapter,
		Now:         nowFn,
	})
	if err != nil {
		_ = scheduler.Close()
		_ = identitySvc.Close()
		if ownsBus {
			_ = eventBus.Close()
		}
		return nil, fmt.Errorf("goby-next: init mediaplane: %w", err)
	}

	jobQueue := deps.JobQueue
	if jobQueue == nil {
		jobQueue = jobs.NewMemoryQueue()
	}
	scanner := ingest.NewScanner(deps.IngestRepo, jobQueue, eventBus, deps.FallbackProber, ingest.ScannerConfig{})

	jobsCfg := deps.JobsConfig
	if jobsCfg.NodeID == "" {
		jobsCfg.NodeID = cfg.NodeID
	}
	jobsRunner := jobs.NewRunner(jobQueue, eventBus, jobsCfg)

	diagnostics := playback.NewDecisionLog(256)

	apiV1Handler := apiv1.NewHandler(apiv1.Config{
		NodeID:      cfg.NodeID,
		Identity:    identitySvc,
		Catalog:     catalogSvc,
		Playstate:   playstateSvc,
		MediaPlane:  mediaPlaneSvc,
		Workers:     workers,
		WorkerAuth:  workerAuth,
		Diagnostics: diagnostics,
		Now:         nowFn,
	})

	adminAPIHandler := adminapi.NewHandler(adminapi.Config{
		NodeID:         cfg.NodeID,
		Identity:       identitySvc,
		Playstate:      playstateSvc,
		Workers:        workers,
		Jobs:           jobsRunner,
		Metadata:       &metadataAdminAdapter{svc: metadataSvc},
		Libraries:      deps.LibraryAdmin,
		SetupLock:      deps.SetupLock,
		SegmentStats:   segments,
		SchedulerStats: scheduler,
		CatalogStats:   catalogMetricsAdapter{svc: catalogSvc},
		Diagnostics:    diagnostics,
		Now:            nowFn,
	})

	var embyAdapter *emby.Adapter
	var embyHandler http.Handler
	if cfg.EnableEmby {
		embyAdapter = emby.NewAdapter(emby.Config{
			ServerName:  "Goby",
			ListenAddr:  cfg.ListenAddr,
			Identity:    identitySvc,
			Catalog:     catalogSvc,
			Playstate:   playstateSvc,
			MediaPlane:  mediaPlaneSvc,
			Blobs:       blobs,
			Bus:         eventBus,
			Diagnostics: diagnostics,
			Now:         nowFn,
		})
		embyHandler = embyAdapter.Handler()
	}

	var plexAdapter *plex.Adapter
	var plexHandler http.Handler
	if cfg.EnablePlex {
		assetLibFn := deps.AssetLibraryResolver
		if assetLibFn == nil && deps.AssetResolver != nil {
			resolver := deps.AssetResolver
			assetLibFn = func(resolveCtx context.Context, assetID int64) (int64, bool) {
				meta, _, err := resolver.ResolveAsset(resolveCtx, assetID)
				if err != nil || meta.LibraryID <= 0 {
					return 0, false
				}
				return meta.LibraryID, true
			}
		}
		plexAdapter = plex.NewAdapter(plex.Config{
			FriendlyName:   "Goby",
			Identity:       identitySvc,
			Catalog:        catalogSvc,
			Playstate:      playstateSvc,
			MediaPlane:     mediaPlaneSvc,
			Diagnostics:    diagnostics,
			AssetLibraryID: assetLibFn,
			Now:            nowFn,
		})
		plexHandler = plexAdapter.Handler()
	}

	primaryHandler := buildPrimaryHandler(
		adminAPIHandler.Routes(),
		apiV1Handler.Routes(),
		mediaPlaneSvc.Handler(),
		peerSegHandler,
		embyHandler,
	)

	n := &Node{
		cfg:            cfg,
		logger:         logger,
		now:            nowFn,
		pools:          deps.Pools,
		eventBus:       eventBus,
		ownsBus:        ownsBus,
		blobs:          blobs,
		segments:       segments,
		identity:       identitySvc,
		catalog:        catalogSvc,
		playstate:      playstateSvc,
		metadata:       metadataSvc,
		scanner:        scanner,
		jobsRunner:     jobsRunner,
		workers:        workers,
		scheduler:      scheduler,
		mediaPlane:     mediaPlaneSvc,
		apiV1:          apiV1Handler,
		adminAPI:       adminAPIHandler,
		embyAdapter:    embyAdapter,
		plexAdapter:    plexAdapter,
		primaryHandler: primaryHandler,
		plexHandler:    plexHandler,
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
			LibraryID int64   `json:"library_id"`
			ItemID    int64   `json:"item_id"`
			ItemIDs   []int64 `json:"item_ids"`
			AssetID   int64   `json:"asset_id"`
		}
		if len(ev.Payload) > 0 {
			_ = json.Unmarshal(ev.Payload, &payload)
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
			if err := catalogSvc.RefreshLibrary(evCtx, payload.LibraryID); err != nil && !errors.Is(err, catalog.ErrNotFound) {
				logger.Warn("catalog delta refresh failed", "node_id", cfg.NodeID, "library_id", payload.LibraryID, "err", err)
			}
			return
		}
		if err := catalogSvc.RefreshAll(evCtx); err != nil {
			logger.Warn("catalog full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
	})

	// Register homogeneous background job handlers.
	n.registerJobHandlers(deps.LibraryTargetResolver, deps.LiveBlobKeyLister, deps.ExternalSubtitleStore)

	return n, nil
}

func (n *Node) registerJobHandlers(targetResolver LibraryTargetResolver, liveBlobLister LiveBlobKeyLister, subStore ExternalSubtitleStore) {
	n.jobsRunner.Register(jobs.KindLibraryScan, func(ctx context.Context, job jobs.Job) error {
		var payload struct {
			LibraryID int64  `json:"library_id"`
			Prefix    string `json:"prefix,omitempty"`
			Force     bool   `json:"force,omitempty"`
		}
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode library_scan payload: %w", err)
			}
		}
		if payload.LibraryID <= 0 {
			return errors.New("jobs: library_scan requires positive library_id")
		}
		if targetResolver == nil {
			return errors.New("jobs: library target resolver not configured")
		}
		target, err := targetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		if payload.Prefix != "" {
			target.Prefix = payload.Prefix
		}
		stats, err := n.scanner.ScanLibrary(ctx, target)
		if err != nil {
			return err
		}
		if payload.Force || stats.Upserted > 0 || stats.MarkedMissing > 0 {
			_ = n.catalog.RefreshLibrary(ctx, payload.LibraryID)
		}
		return nil
	})

	n.jobsRunner.Register(jobs.KindMetadataImport, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.MetadataImportPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode metadata_import payload: %w", err)
			}
		}
		if payload.ItemID <= 0 || payload.RelPath == "" || targetResolver == nil {
			return nil
		}
		target, err := targetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		if _, err := n.metadata.ImportSidecar(ctx, payload.ItemID, target.Backend, payload.RelPath); err != nil {
			if !errors.Is(err, metadata.ErrNotFound) {
				return err
			}
			// No adjacent .goby.json / .nfo / artwork sidecars: automatically fall back
			// to the built-in TMDB online scraper when configured.
			if strings.TrimSpace(n.cfg.TMDBAPIKey) == "" {
				return nil
			}
			parsed := ingest.ParsePath(target.Kind, payload.RelPath)
			req := metadata.ScrapeRequest{
				ItemID:        payload.ItemID,
				Kind:          payload.Kind,
				Title:         parsed.Title,
				ReleaseYear:   int(parsed.ReleaseYear),
				Language:      n.cfg.TMDBLanguage,
				SeasonNumber:  parsed.SeasonNumber,
				EpisodeNumber: parsed.EpisodeNumber,
			}
			if parsed.Kind == ingest.ItemKindEpisode && parsed.SeriesTitle != "" {
				req.Title = parsed.SeriesTitle
			}
			if existing, getErr := n.metadata.Get(ctx, payload.ItemID); getErr == nil {
				if req.Title == "" {
					req.Title = existing.Canonical.Title
				}
				if req.ReleaseYear == 0 {
					req.ReleaseYear = existing.Canonical.ReleaseYear
				}
				if len(existing.Canonical.ExternalIDs) > 0 {
					req.ExternalIDs = existing.Canonical.ExternalIDs
				}
			}
			if _, scrapeErr := n.metadata.RunScraper(ctx, payload.ItemID, "tmdb", req); scrapeErr != nil {
				if errors.Is(scrapeErr, metadata.ErrNotFound) {
					return nil
				}
				return scrapeErr
			}
		}
		return nil
	})

	n.jobsRunner.Register(jobs.KindSubtitleExtract, func(ctx context.Context, job jobs.Job) error {
		const maxSubtitleBytes = 8 << 20
		var payload ingest.SubtitleExtractPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode subtitle_extract payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || targetResolver == nil || n.blobs == nil {
			return nil
		}
		if len(payload.SidecarSubtitles) == 0 && len(payload.EmbeddedStreamIndices) == 0 {
			return nil
		}
		target, err := targetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}

		updated := false
		if len(payload.SidecarSubtitles) > 0 && subStore != nil {
			records := make([]ExternalSubtitleRecord, 0, len(payload.SidecarSubtitles))
			for _, subRelPath := range payload.SidecarSubtitles {
				rc, err := target.Backend.OpenRange(ctx, subRelPath, 0, 0)
				if err != nil {
					continue
				}
				raw, readErr := io.ReadAll(io.LimitReader(rc, maxSubtitleBytes+1))
				_ = rc.Close()
				if readErr != nil || len(raw) == 0 || len(raw) > maxSubtitleBytes {
					continue
				}
				key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(raw))
				if putErr != nil {
					return fmt.Errorf("jobs: store sidecar subtitle %q: %w", subRelPath, putErr)
				}
				info := subtitle.ParseSidecarFilename(payload.RelPath, subRelPath)
				records = append(records, ExternalSubtitleRecord{
					Codec:     info.Codec,
					Language:  info.Language,
					Title:     info.Title,
					IsDefault: info.IsDefault,
					IsForced:  info.IsForced,
					BlobKey:   key,
				})
			}
			if err := subStore.ReplaceExternalSubtitles(ctx, payload.AssetID, records); err != nil {
				return err
			}
			updated = true
		}

		if len(payload.EmbeddedStreamIndices) > 0 && payload.RelPath != "" {
			if embStore, ok := subStore.(EmbeddedSubtitleStore); ok {
				codecs, _ := embStore.GetEmbeddedSubtitleCodecs(ctx, payload.AssetID)
				for _, streamIdx := range payload.EmbeddedStreamIndices {
					if codecs != nil {
						if c, found := codecs[streamIdx]; found && !isExtractableTextSubtitleCodec(c) {
							continue
						}
					}
					vttBytes, extErr := extractEmbeddedSubtitleWebVTT(ctx, n.cfg.FFmpegBin, target.Backend, payload.RelPath, streamIdx, maxSubtitleBytes)
					if extErr != nil || len(vttBytes) == 0 {
						continue
					}
					key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(vttBytes))
					if putErr != nil {
						return fmt.Errorf("jobs: store embedded subtitle %s#%d: %w", payload.RelPath, streamIdx, putErr)
					}
					if err := embStore.SetEmbeddedSubtitleBlob(ctx, payload.AssetID, streamIdx, key); err != nil {
						return err
					}
					updated = true
				}
			}
		}

		if updated && n.eventBus != nil && payload.LibraryID > 0 {
			_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
				"library_id": payload.LibraryID,
				"asset_id":   payload.AssetID,
				"reason":     "subtitle_extract",
			})
		}
		return nil
	})

	n.jobsRunner.Register(jobs.KindBlobGC, func(ctx context.Context, job jobs.Job) error {
		if n.blobs == nil || liveBlobLister == nil {
			return nil
		}
		var payload struct {
			GracePeriodSeconds int64 `json:"grace_period_seconds,omitempty"`
		}
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode blob_gc payload: %w", err)
			}
		}
		grace := blob.DefaultGCGracePeriod
		if payload.GracePeriodSeconds > 0 {
			grace = time.Duration(payload.GracePeriodSeconds) * time.Second
		}
		liveKeys, err := liveBlobLister(ctx)
		if err != nil {
			return err
		}
		_, err = blob.MarkAndSweep(ctx, n.blobs, liveKeys, n.now().UTC(), grace)
		return err
	})
}

// Handler returns the primary HTTP handler mounting /healthz, /admin/v1/*,
// /api/v1/*, /media/v1/*, and (when EnableEmby is true) the Emby adapter.
func (n *Node) Handler() http.Handler {
	return n.primaryHandler
}

// PlexHandler returns the Plex adapter HTTP handler when EnablePlex is true, or nil.
func (n *Node) PlexHandler() http.Handler {
	return n.plexHandler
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

// PlexAddr returns the bound TCP address of the Plex HTTP listener after Start,
// or empty string if no Plex HTTP listener is running.
func (n *Node) PlexAddr() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.plexLn == nil {
		return ""
	}
	return n.plexLn.Addr().String()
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

// Start warms caches, launches background loops (playstate flush, job runner,
// protocol adapters), and binds HTTP servers when ListenAddr / PlexListenAddr are set.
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

	if err := n.identity.WarmRevocations(ctx); err != nil {
		return fmt.Errorf("goby-next: warm revocations: %w", err)
	}
	if err := n.catalog.RefreshAll(ctx); err != nil {
		return fmt.Errorf("goby-next: initial catalog refresh: %w", err)
	}

	if n.embyAdapter != nil {
		if err := n.embyAdapter.Start(ctx); err != nil {
			return fmt.Errorf("goby-next: start emby adapter: %w", err)
		}
	}
	if n.plexAdapter != nil {
		if err := n.plexAdapter.Start(ctx); err != nil {
			return fmt.Errorf("goby-next: start plex adapter: %w", err)
		}
	}

	n.playstate.Start(ctx)
	n.jobsRunner.Start(ctx)

	if strings.TrimSpace(n.cfg.ListenAddr) != "" {
		ln, err := net.Listen("tcp", n.cfg.ListenAddr)
		if err != nil {
			_ = n.Close(context.Background())
			return fmt.Errorf("goby-next: listen primary %s: %w", n.cfg.ListenAddr, err)
		}
		srv := &http.Server{
			Handler:           n.primaryHandler,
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
				"enable_plex", n.cfg.EnablePlex,
			)
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				n.logger.Error("primary HTTP server exited with error", "node_id", n.cfg.NodeID, "err", err)
			}
		}()
	}

	if n.cfg.EnablePlex && n.plexHandler != nil && strings.TrimSpace(n.cfg.PlexListenAddr) != "" {
		ln, err := net.Listen("tcp", n.cfg.PlexListenAddr)
		if err != nil {
			_ = n.Close(context.Background())
			return fmt.Errorf("goby-next: listen plex %s: %w", n.cfg.PlexListenAddr, err)
		}
		srv := &http.Server{
			Handler:           n.plexHandler,
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		n.mu.Lock()
		n.plexLn = ln
		n.plexSrv = srv
		n.mu.Unlock()

		n.srvWG.Add(1)
		go func() {
			defer n.srvWG.Done()
			n.logger.Info("goby-next plex listener started",
				"node_id", n.cfg.NodeID,
				"addr", ln.Addr().String(),
			)
			if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				n.logger.Error("plex HTTP server exited with error", "node_id", n.cfg.NodeID, "err", err)
			}
		}()
	}

	return nil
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
	plexSrv := n.plexSrv
	started := n.started
	n.mu.Unlock()

	var errs []error
	if primarySrv != nil {
		if err := primarySrv.Shutdown(ctx); err != nil {
			_ = primarySrv.Close()
			errs = append(errs, err)
		}
	}
	if plexSrv != nil {
		if err := plexSrv.Shutdown(ctx); err != nil {
			_ = plexSrv.Close()
			errs = append(errs, err)
		}
	}
	n.srvWG.Wait()

	if started {
		n.jobsRunner.Stop()
		n.playstate.Stop()
	}
	if n.scheduler != nil {
		if err := n.scheduler.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.embyAdapter != nil {
		if err := n.embyAdapter.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if n.plexAdapter != nil {
		if err := n.plexAdapter.Close(); err != nil {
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

// buildPrimaryHandler mounts native /healthz, /admin/v1/*, /api/v1/*, /media/v1/*,
// and internal peer-segment routes with strict prefix isolation so an enabled Emby
// adapter can never shadow core routes.
func buildPrimaryHandler(adminH, apiV1H, mediaH, peerSegH, embyH http.Handler) http.Handler {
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
		default:
			if embyH != nil {
				embyH.ServeHTTP(w, r)
				return
			}
			http.NotFound(w, r)
		}
	})
}

// --- Adapter: compute.Scheduler -> mediaplane.TranscodeProvider ---

type poolBusyError struct {
	err           error
	retryAfterSec int
}

func (e poolBusyError) Error() string          { return e.err.Error() }
func (e poolBusyError) Unwrap() error          { return e.err }
func (e poolBusyError) PoolExhausted() bool    { return true }
func (e poolBusyError) RetryAfterSeconds() int { return e.retryAfterSec }

type schedulerTranscodeAdapter struct {
	scheduler   *compute.Scheduler
	blobs       blob.Store
	ffmpegBin   string
	internalURL string
	signer      *ticket.Signer
	now         func() time.Time
}

var _ mediaplane.TranscodeProvider = (*schedulerTranscodeAdapter)(nil)

func (a *schedulerTranscodeAdapter) EnsureSegment(ctx context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	if a.scheduler == nil {
		return nil, mediaplane.ErrNoTranscoder
	}

	inputPath := resolvePOSIXInputPath(req.Backend, req.Asset.RelPath)
	segReq := compute.SegmentRequest{
		SessionID:       req.Claims.SessionID,
		AssetID:         req.Asset.AssetID,
		MediaRevision:   req.Asset.MediaRevision,
		ProfileHash:     req.ProfileHash,
		Track:           req.Track,
		SegmentIndex:    req.SegmentIndex,
		GridDurationMS:  req.GridMS,
		TotalDurationMS: req.Asset.DurationMS,
		Mode:            req.Mode,
		SegmentSchedule: req.SegmentSchedule,
	}

	// Mint a short-lived internal read-only HTTP Range URL when InternalURL is
	// configured so stateless remote goby-worker nodes can seek exotic (~5%)
	// containers without mounting media volumes.
	if a.internalURL != "" && a.signer != nil && req.Asset.AssetID > 0 {
		now := time.Now().UTC()
		if a.now != nil {
			now = a.now().UTC()
		}
		claims := req.Claims
		claims.AssetID = req.Asset.AssetID
		claims.MediaRevision = req.Asset.MediaRevision
		claims.AllowedPrefix = fmt.Sprintf("/media/v1/assets/%d/", req.Asset.AssetID)
		if tok, _, err := a.signer.Sign(claims, now, ticket.InternalTTL); err == nil {
			segReq.SourceRangeURL = fmt.Sprintf("%s/media/v1/assets/%d/direct?%s=%s",
				a.internalURL, req.Asset.AssetID, ticket.QueryParam, url.QueryEscape(tok))
		}
	}

	// Prefer true Demux-at-Edge bounded GOP window streaming from mediaplane
	// when available; only fall back to whole-file OpenRange if neither a local
	// POSIX path nor an internal HTTP Range URL exists.
	if req.DemuxWindowReader != nil {
		segReq.DemuxWindowReader = req.DemuxWindowReader
		segReq.DemuxInputFormat = req.DemuxInputFormat
		segReq.DemuxRemapped = true
		if inputPath == "" {
			inputPath = "pipe:0"
		}
	} else if req.Backend != nil && (inputPath == "" || segReq.SourceRangeURL == "") {
		backend := req.Backend
		relPath := req.Asset.RelPath
		segReq.DemuxWindowReader = func(readCtx context.Context, _, _ int64) (io.ReadCloser, error) {
			return backend.OpenRange(readCtx, relPath, 0, 0)
		}
		if inputPath == "" {
			inputPath = "pipe:0"
		}
	}

	switch req.Mode {
	case mediaplane.TranscodeModeAudioCMAF:
		audioCodec := "aac"
		channels := 2
		if req.Spec != nil {
			if req.Spec.AudioCodec != "" {
				audioCodec = req.Spec.AudioCodec
			}
			if req.Spec.AudioChannels > 0 {
				channels = req.Spec.AudioChannels
			}
		} else if strings.Contains(strings.ToLower(req.ProfileHash), "opus") {
			audioCodec = "opus"
		}
		audioIdx := req.AudioTrackIdx
		if audioIdx < 0 {
			audioIdx = 0
		}
		segReq.AudioSpec = &ffmpeg.AudioTranscodeSpec{
			Input:             inputPath,
			AudioStreamIndex:  audioIdx,
			AudioCodec:        audioCodec,
			Channels:          channels,
			StartMS:           req.StartMS,
			SegmentDurationMS: req.GridMS,
		}
	case mediaplane.TranscodeModeWindowCMAF:
		vcodec, acodec, w, h, bps := inferTranscodeProfile(req.ProfileHash)
		targetBitDepth := 8
		audioChannels := 2
		audioIdx := req.AudioTrackIdx
		burnSubPath := ""

		if req.Spec != nil {
			if req.Spec.VideoCodec != "" {
				vcodec = req.Spec.VideoCodec
			}
			if req.Spec.AudioCodec != "" {
				acodec = req.Spec.AudioCodec
			}
			if req.Spec.TargetWidth > 0 {
				w = req.Spec.TargetWidth
			}
			if req.Spec.TargetHeight > 0 {
				h = req.Spec.TargetHeight
			}
			if req.Spec.VideoBitrateBPS > 0 {
				bps = req.Spec.VideoBitrateBPS
			}
			if req.Spec.AudioChannels > 0 {
				audioChannels = req.Spec.AudioChannels
			}
			if req.Spec.TargetBitDepth > 0 {
				targetBitDepth = req.Spec.TargetBitDepth
			}
			if req.Spec.SelectedAudioIdx >= 0 {
				audioIdx = req.Spec.SelectedAudioIdx
			}
			if req.Spec.BurnSubtitleIdx >= 0 {
				if p, bErr := a.materializeBurnSubtitle(ctx, req.Asset.Subtitles, req.Spec.BurnSubtitleIdx); bErr == nil && p != "" {
					burnSubPath = p
					// Subtitle burn-in references a local materialized file on this node.
					segReq.DemuxWindowReader = nil
					segReq.DemuxInputFormat = ""
					segReq.DemuxRemapped = false
					segReq.SourceRangeURL = ""
				}
			}
		} else if strings.Contains(strings.ToLower(req.ProfileHash), "10bit") && (vcodec == "hevc" || vcodec == "av1") {
			targetBitDepth = 10
		}

		wSpec := &ffmpeg.WindowTranscodeSpec{
			Input:            inputPath,
			VideoStreamIndex: 0,
			AudioStreamIndex: audioIdx,
			StartMS:          req.StartMS,
			GridDurationMS:   req.GridMS,
			VideoCodec:       vcodec,
			TargetWidth:      w,
			TargetHeight:     h,
			VideoBitrateBPS:  bps,
			TargetBitDepth:   targetBitDepth,
			AudioCodec:       acodec,
			AudioChannels:    audioChannels,
			BurnSubtitlePath: burnSubPath,
		}
		if v := req.Asset.Video; v != nil {
			wSpec.VideoStreamIndex = v.Index
			wSpec.SourceCodec = v.Codec
			wSpec.SourceBitDepth = v.BitDepth
			wSpec.SourceChroma = v.Chroma
			wSpec.SourceHDR = classifySourceHDR(v.ColorTransfer, v.DVProfile)
		}
		segReq.WindowSpec = wSpec
	default:
		return nil, mediaplane.ErrInvalidRequest
	}

	data, err := a.scheduler.FetchSegment(ctx, segReq)
	if err != nil {
		if errors.Is(err, compute.ErrPoolBusy) {
			return nil, poolBusyError{err: err, retryAfterSec: 2}
		}
		return nil, err
	}
	return data, nil
}

// materializeBurnSubtitle writes a content-addressed subtitle blob into a
// deterministic temp cache path under os.TempDir() (writable tmpfs even on
// read-only OCI containers) so FFmpeg's subtitles filter can burn it in.
func (a *schedulerTranscodeAdapter) materializeBurnSubtitle(ctx context.Context, subs []mediaplane.SubtitleMeta, subIdx int) (string, error) {
	if a.blobs == nil || subIdx < 0 {
		return "", nil
	}
	var target *mediaplane.SubtitleMeta
	for i := range subs {
		if subs[i].Index == subIdx {
			target = &subs[i]
			break
		}
	}
	if target == nil || !blob.IsValidKey(target.BlobKey) {
		return "", nil
	}
	ext := ".srt"
	switch strings.ToLower(strings.TrimSpace(target.Codec)) {
	case "ass":
		ext = ".ass"
	case "ssa":
		ext = ".ssa"
	case "vtt", "webvtt":
		ext = ".vtt"
	case "srt", "subrip":
		ext = ".srt"
	default:
		// Only text subtitles can be passed to FFmpeg's subtitles= filter.
		return "", nil
	}

	dir := filepath.Join(os.TempDir(), "goby-burn-subs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(dir, target.BlobKey+ext)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}

	rc, _, err := a.blobs.Get(ctx, target.BlobKey)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()

	tmp, err := os.CreateTemp(dir, target.BlobKey+"-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := io.Copy(tmp, rc); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		if _, statErr := os.Stat(dst); statErr == nil {
			return dst, nil
		}
		return "", err
	}
	return dst, nil
}

func (a *schedulerTranscodeAdapter) ServeProgressive(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	req mediaplane.ProgressiveRequest,
) error {
	bin := strings.TrimSpace(a.ffmpegBin)
	if bin == "" {
		bin = defaultFFmpegBin
	}
	inputPath := resolvePOSIXInputPath(req.Backend, req.Asset.RelPath)
	var stdin io.ReadCloser
	if inputPath == "" {
		if req.Backend == nil {
			return mediaplane.ErrAssetNotFound
		}
		rc, err := req.Backend.OpenRange(ctx, req.Asset.RelPath, 0, 0)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		stdin = rc
		inputPath = "pipe:0"
	}

	container := strings.ToLower(strings.TrimSpace(req.Container))
	if container == "" {
		container = "mp4"
	}
	vcodec, acodec, wPx, hPx, bps := inferTranscodeProfile(req.ProfileHash)
	progSpec := ffmpeg.ProgressiveSpec{
		Input:            inputPath,
		Container:        container,
		VideoStreamIndex: 0,
		AudioStreamIndex: req.AudioTrackIdx,
		StartMS:          req.StartMS,
		VideoCodec:       vcodec,
		TargetWidth:      wPx,
		TargetHeight:     hPx,
		VideoBitrateBPS:  bps,
		AudioCodec:       acodec,
		AudioChannels:    2,
	}
	if v := req.Asset.Video; v != nil {
		progSpec.VideoStreamIndex = v.Index
		progSpec.SourceCodec = v.Codec
		progSpec.SourceBitDepth = v.BitDepth
		progSpec.SourceChroma = v.Chroma
		progSpec.SourceHDR = classifySourceHDR(v.ColorTransfer, v.DVProfile)
	}
	args, err := ffmpeg.BuildProgressiveArgs(progSpec)
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	switch container {
	case "mkv":
		w.Header().Set("Content-Type", "video/x-matroska")
	case "webm":
		w.Header().Set("Content-Type", "video/webm")
	default:
		w.Header().Set("Content-Type", "video/mp4")
	}
	w.WriteHeader(http.StatusOK)
	if r != nil && r.Method == http.MethodHead {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil
	}

	_, copyErr := io.Copy(w, stdout)
	waitErr := cmd.Wait()
	if copyErr != nil {
		return copyErr
	}
	return waitErr
}

func resolvePOSIXInputPath(backend storage.Backend, relPath string) string {
	posix, ok := backend.(*storage.POSIXBackend)
	if !ok || posix == nil {
		return ""
	}
	clean, err := storage.CleanRelPath(relPath)
	if err != nil {
		return ""
	}
	return filepath.Join(posix.RootDir(), filepath.FromSlash(clean))
}

func inferTranscodeProfile(profileHash string) (vcodec, acodec string, width, height int, bitrateBPS int64) {
	lower := strings.ToLower(profileHash)
	vcodec = "h264"
	switch {
	case strings.Contains(lower, "hevc"), strings.Contains(lower, "h265"):
		vcodec = "hevc"
	case strings.Contains(lower, "av1"):
		vcodec = "av1"
	}
	acodec = "aac"
	if strings.Contains(lower, "opus") {
		acodec = "opus"
	}
	switch {
	case strings.HasPrefix(lower, "2160p"):
		return vcodec, acodec, 3840, 2160, 20_000_000
	case strings.HasPrefix(lower, "1080p-8m"):
		return vcodec, acodec, 1920, 1080, 8_000_000
	case strings.HasPrefix(lower, "1080p"):
		return vcodec, acodec, 1920, 1080, 4_000_000
	case strings.HasPrefix(lower, "720p"):
		return vcodec, acodec, 1280, 720, 3_000_000
	case strings.HasPrefix(lower, "480p"):
		return vcodec, acodec, 854, 480, 1_500_000
	default:
		return vcodec, acodec, 1920, 1080, 4_000_000
	}
}

// --- Adapter: catalog.Service -> adminapi.CatalogStatsProvider ---

type catalogMetricsAdapter struct {
	svc *catalog.Service
}

func (a catalogMetricsAdapter) CatalogMetrics() adminapi.CatalogMetricsSnapshot {
	if a.svc == nil {
		return adminapi.CatalogMetricsSnapshot{}
	}
	st := a.svc.Stats()
	return adminapi.CatalogMetricsSnapshot{
		LoadedShards:   st.LoadedShards,
		DegradedShards: st.DegradedShards,
		TotalItems:     st.TotalItems,
		MemoryBytes:    st.MemoryBytes,
		MaxMemoryBytes: st.MaxMemoryBytes,
		CachedUsers:    st.CachedUsers,
		PatchCount:     st.PatchCount,
		RebuildCount:   st.RebuildCount,
	}
}

// --- Adapter: metadata.Service -> adminapi.MetadataAdmin ---

type metadataAdminAdapter struct {
	svc *metadata.Service
}

var _ adminapi.MetadataAdmin = (*metadataAdminAdapter)(nil)

func (a *metadataAdminAdapter) GetMetadata(ctx context.Context, itemID int64) (adminapi.MetadataDocument, error) {
	stored, err := a.svc.Get(ctx, itemID)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) UpdateMetadata(
	ctx context.Context,
	itemID int64,
	doc metacodec.CanonicalMetadata,
	lockFields []string,
) (adminapi.MetadataDocument, error) {
	stored, err := a.svc.UpdateManual(ctx, itemID, doc, lockFields)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) ImportMetadata(
	ctx context.Context,
	itemID int64,
	format string,
	r io.Reader,
) (adminapi.MetadataDocument, error) {
	stored, err := a.svc.ImportReader(ctx, itemID, format, r)
	if err != nil {
		return adminapi.MetadataDocument{}, mapMetadataAdminError(err)
	}
	return toAdminMetadataDocument(stored), nil
}

func (a *metadataAdminAdapter) ExportMetadata(
	ctx context.Context,
	itemID int64,
	format string,
	w io.Writer,
) (string, error) {
	if err := a.svc.ExportItem(ctx, itemID, format, w); err != nil {
		return "", mapMetadataAdminError(err)
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "emby_nfo":
		return "application/xml; charset=utf-8", nil
	default:
		// Both "goby" and "plex" codecs encode JSON documents.
		return "application/json; charset=utf-8", nil
	}
}

func toAdminMetadataDocument(stored metadata.StoredMetadata) adminapi.MetadataDocument {
	locks := stored.LockedFields
	if locks == nil {
		locks = []string{}
	}
	return adminapi.MetadataDocument{
		ItemID:       stored.ItemID,
		Metadata:     stored.Canonical,
		LockedFields: locks,
	}
}

func mapMetadataAdminError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, metadata.ErrNotFound) {
		return fmt.Errorf("%w: %v", adminapi.ErrMetadataNotFound, err)
	}
	return err
}

// --- PostgreSQL Production Storage, Asset Resolver & Blob GC Helpers ---

type pgStorageCache struct {
	mediaRoot string

	mu       sync.Mutex
	backends map[string]*storage.POSIXBackend
}

func newPGStorageCache(mediaRoot string) *pgStorageCache {
	return &pgStorageCache{
		mediaRoot: strings.TrimSpace(mediaRoot),
		backends:  make(map[string]*storage.POSIXBackend),
	}
}

func (c *pgStorageCache) BackendForURI(storageURI string) (storage.Backend, error) {
	dir, err := resolveStorageDir(c.mediaRoot, storageURI)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if b, ok := c.backends[dir]; ok {
		return b, nil
	}
	b, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		return nil, err
	}
	c.backends[dir] = b
	return b, nil
}

func (c *pgStorageCache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, b := range c.backends {
		_ = b.Close()
		delete(c.backends, k)
	}
}

func resolveStorageDir(mediaRoot, storageURI string) (string, error) {
	raw := strings.TrimSpace(storageURI)
	if raw == "" {
		if mediaRoot == "" {
			return "", errors.New("storage: empty storage_uri and GOBY_MEDIA_ROOT")
		}
		return filepath.Clean(mediaRoot), nil
	}
	if strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		raw = u.Path
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	if mediaRoot != "" {
		return filepath.Clean(filepath.Join(mediaRoot, raw)), nil
	}
	return filepath.Clean(raw), nil
}

const (
	assetCacheShards  = 16
	assetCachePerShrd = 256 // 4,096 hot assets bounded in memory
)

type cachedAssetEntry struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

type assetCacheShard struct {
	mu    sync.RWMutex
	items map[int64]cachedAssetEntry
	order []int64
}

type pgAssetResolver struct {
	pool    *pgxpool.Pool
	storage *pgStorageCache
	shards  [assetCacheShards]assetCacheShard
}

func newPGAssetResolver(pool *pgxpool.Pool, storageCache *pgStorageCache) *pgAssetResolver {
	r := &pgAssetResolver{
		pool:    pool,
		storage: storageCache,
	}
	for i := range r.shards {
		r.shards[i].items = make(map[int64]cachedAssetEntry, 64)
	}
	return r
}

func (r *pgAssetResolver) shard(assetID int64) *assetCacheShard {
	h := uint64(assetID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &r.shards[h&(assetCacheShards-1)]
}

func (r *pgAssetResolver) InvalidateAsset(assetID int64) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	delete(sh.items, assetID)
	sh.mu.Unlock()
}

func (r *pgAssetResolver) InvalidateLibrary(libraryID int64) {
	if r == nil || libraryID <= 0 {
		return
	}
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		for id, ent := range sh.items {
			if ent.meta.LibraryID == libraryID {
				delete(sh.items, id)
			}
		}
		sh.mu.Unlock()
	}
}

func (r *pgAssetResolver) InvalidateAll() {
	if r == nil {
		return
	}
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		clear(sh.items)
		sh.order = sh.order[:0]
		sh.mu.Unlock()
	}
}

var _ mediaplane.AssetResolver = (*pgAssetResolver)(nil)

func (r *pgAssetResolver) ResolveAsset(ctx context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if r == nil || r.pool == nil {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	sh := r.shard(assetID)
	sh.mu.RLock()
	if ent, ok := sh.items[assetID]; ok {
		sh.mu.RUnlock()
		return ent.meta, ent.backend, nil
	}
	sh.mu.RUnlock()

	var (
		meta       mediaplane.AssetMeta
		storageURI string
	)
	err := r.pool.QueryRow(ctx, `
		SELECT
			ma.id, ma.library_id, ma.rel_path, ma.file_size, ma.mtime_ns,
			ma.container, ma.duration_ms, ma.media_revision, l.storage_uri
		FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id
		WHERE ma.id = $1 AND ma.status = 'active'
	`, assetID).Scan(
		&meta.AssetID,
		&meta.LibraryID,
		&meta.RelPath,
		&meta.FileSize,
		&meta.MtimeNS,
		&meta.Container,
		&meta.DurationMS,
		&meta.MediaRevision,
		&storageURI,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
		}
		return mediaplane.AssetMeta{}, nil, err
	}

	rows, err := r.pool.Query(ctx, `
		SELECT
			stream_index, kind, codec, profile, bit_depth, chroma, width, height,
			color_space, color_transfer, dv_profile,
			language, title, channels, is_default, is_external, blob_key
		FROM media_streams
		WHERE asset_id = $1
		ORDER BY stream_index ASC
	`, assetID)
	if err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			idx           int32
			kind          string
			codec         string
			profile       string
			bitDepth      int16
			chroma        string
			width         int32
			height        int32
			colorSpace    string
			colorTransfer string
			dvProfile     int16
			language      string
			title         string
			channels      int16
			isDefault     bool
			isExternal    bool
			blobKey       string
		)
		if err := rows.Scan(
			&idx, &kind, &codec, &profile, &bitDepth, &chroma, &width, &height,
			&colorSpace, &colorTransfer, &dvProfile,
			&language, &title, &channels, &isDefault, &isExternal, &blobKey,
		); err != nil {
			return mediaplane.AssetMeta{}, nil, err
		}
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "video":
			if meta.Video == nil {
				meta.Video = &mediaplane.VideoTrackMeta{
					Index:         int(idx),
					Codec:         codec,
					Profile:       profile,
					BitDepth:      int(bitDepth),
					Chroma:        chroma,
					Width:         int(width),
					Height:        int(height),
					ColorSpace:    colorSpace,
					ColorTransfer: colorTransfer,
					DVProfile:     int(dvProfile),
				}
			}
		case "audio":
			meta.AudioTracks = append(meta.AudioTracks, mediaplane.TrackMeta{
				Index:     int(idx),
				Codec:     codec,
				Language:  language,
				Title:     title,
				Channels:  int(channels),
				IsDefault: isDefault,
			})
		case "subtitle":
			meta.Subtitles = append(meta.Subtitles, mediaplane.SubtitleMeta{
				Index:      int(idx),
				Codec:      codec,
				Language:   language,
				Title:      title,
				IsExternal: isExternal,
				BlobKey:    blobKey,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}

	backend, err := r.storage.BackendForURI(storageURI)
	if err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}

	sh.mu.Lock()
	if sh.items == nil {
		sh.items = make(map[int64]cachedAssetEntry, 64)
	}
	if _, exists := sh.items[assetID]; !exists {
		if len(sh.items) >= assetCachePerShrd && len(sh.order) > 0 {
			evictID := sh.order[0]
			sh.order = sh.order[1:]
			delete(sh.items, evictID)
		}
		sh.order = append(sh.order, assetID)
	}
	sh.items[assetID] = cachedAssetEntry{meta: meta, backend: backend}
	sh.mu.Unlock()

	return meta, backend, nil
}

func (r *pgAssetResolver) ResolveAssetLibraryID(ctx context.Context, assetID int64) (int64, bool) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return 0, false
	}
	var libID int64
	if err := r.pool.QueryRow(ctx, `SELECT library_id FROM media_assets WHERE id = $1`, assetID).Scan(&libID); err != nil {
		return 0, false
	}
	return libID, true
}

func resolvePGLibraryTarget(
	ctx context.Context,
	pool *pgxpool.Pool,
	storageCache *pgStorageCache,
	libraryID int64,
) (ingest.LibraryTarget, error) {
	var (
		kind       string
		storageURI string
	)
	err := pool.QueryRow(ctx, `
		SELECT kind, storage_uri
		FROM libraries
		WHERE id = $1
	`, libraryID).Scan(&kind, &storageURI)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ingest.LibraryTarget{}, fmt.Errorf("library %s not found", strconv.FormatInt(libraryID, 10))
		}
		return ingest.LibraryTarget{}, err
	}
	backend, err := storageCache.BackendForURI(storageURI)
	if err != nil {
		return ingest.LibraryTarget{}, err
	}
	return ingest.LibraryTarget{
		LibraryID: libraryID,
		Kind:      kind,
		Backend:   backend,
	}, nil
}

func listPGLiveBlobKeys(ctx context.Context, pool *pgxpool.Pool) (map[string]struct{}, error) {
	live := make(map[string]struct{})
	const q = `
		SELECT key FROM (
			SELECT value AS key FROM catalog_metadata, jsonb_each_text(artwork)
			UNION
			SELECT blob_key AS key FROM media_streams WHERE blob_key <> ''
			UNION
			SELECT blob_key AS key FROM media_attachments WHERE blob_key <> ''
			UNION
			SELECT image_blob_key AS key FROM entities WHERE image_blob_key <> ''
			UNION
			SELECT poster_blob_key AS key FROM collections WHERE poster_blob_key <> ''
		) refs
		WHERE key <> ''
	`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if blob.IsValidKey(key) {
			live[key] = struct{}{}
		}
	}
	return live, rows.Err()
}

type pgExternalSubtitleStore struct {
	pool *pgxpool.Pool
}

func (s *pgExternalSubtitleStore) ReplaceExternalSubtitles(ctx context.Context, assetID int64, subs []ExternalSubtitleRecord) error {
	if s == nil || s.pool == nil || assetID <= 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var maxEmbedded int32
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(stream_index), -1)
		FROM media_streams
		WHERE asset_id = $1 AND is_external = FALSE
	`, assetID).Scan(&maxEmbedded); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM media_streams
		WHERE asset_id = $1 AND is_external = TRUE
	`, assetID); err != nil {
		return err
	}

	baseIdx := maxEmbedded + 1
	if baseIdx < 100 {
		baseIdx = 100
	}
	for i, sub := range subs {
		if strings.TrimSpace(sub.BlobKey) == "" {
			continue
		}
		codec := strings.TrimSpace(sub.Codec)
		if codec == "" {
			codec = "srt"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_streams (
				asset_id, stream_index, kind, codec,
				language, title, is_default, is_forced, is_external, blob_key
			) VALUES ($1, $2, 'subtitle', $3, $4, $5, $6, $7, TRUE, $8)
		`, assetID, baseIdx+int32(i), codec, sub.Language, sub.Title, sub.IsDefault, sub.IsForced, sub.BlobKey); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *pgExternalSubtitleStore) GetEmbeddedSubtitleCodecs(ctx context.Context, assetID int64) (map[int]string, error) {
	if s == nil || s.pool == nil || assetID <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT stream_index, codec
		FROM media_streams
		WHERE asset_id = $1 AND kind = 'subtitle' AND is_external = FALSE
	`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]string)
	for rows.Next() {
		var idx int32
		var codec string
		if err := rows.Scan(&idx, &codec); err != nil {
			return nil, err
		}
		out[int(idx)] = codec
	}
	return out, rows.Err()
}

func (s *pgExternalSubtitleStore) SetEmbeddedSubtitleBlob(ctx context.Context, assetID int64, streamIndex int, blobKey string) error {
	if s == nil || s.pool == nil || assetID <= 0 || strings.TrimSpace(blobKey) == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_streams
		SET blob_key = $3
		WHERE asset_id = $1 AND stream_index = $2 AND kind = 'subtitle' AND is_external = FALSE
	`, assetID, streamIndex, blobKey)
	return err
}

func classifySourceHDR(colorTransfer string, dvProfile int) string {
	if dvProfile > 0 {
		return ffmpeg.HDRDolbyVision
	}
	switch strings.ToLower(strings.TrimSpace(colorTransfer)) {
	case "smpte2084", "pq":
		return ffmpeg.HDR10
	case "arib-std-b67", "hlg":
		return ffmpeg.HDRHLG
	default:
		return ffmpeg.HDRNone
	}
}

func isExtractableTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "subrip", "srt", "ass", "ssa", "webvtt", "vtt", "mov_text", "text", "utf8":
		return true
	default:
		return false
	}
}

func extractEmbeddedSubtitleWebVTT(
	ctx context.Context,
	ffmpegBin string,
	backend storage.Backend,
	relPath string,
	streamIndex int,
	maxBytes int,
) ([]byte, error) {
	if backend == nil || streamIndex < 0 {
		return nil, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		bin = defaultFFmpegBin
	}

	inputPath := resolvePOSIXInputPath(backend, relPath)
	var stdin io.ReadCloser
	if inputPath == "" {
		rc, err := backend.OpenRange(runCtx, relPath, 0, 0)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		stdin = rc
		inputPath = "pipe:0"
	}

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-loglevel", "error",
		"-i", inputPath,
		"-map", fmt.Sprintf("0:%d", streamIndex),
		"-f", "webvtt",
		"pipe:1",
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, max: maxBytes + 1}
	cmd.Stderr = &limitedWriter{w: &stderr, max: 32 << 10}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg extract subtitle 0:%d failed: %w: %s", streamIndex, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 || stdout.Len() > maxBytes {
		return nil, nil
	}
	return stdout.Bytes(), nil
}
