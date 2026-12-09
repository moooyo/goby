package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/dynamicsource"
	"github.com/moooyo/goby/internal/events"
	"github.com/moooyo/goby/internal/httpcore"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/notifications"
	"github.com/moooyo/goby/internal/providerconfig"
	"github.com/moooyo/goby/internal/providerext"
	"github.com/moooyo/goby/internal/settings"
	"github.com/moooyo/goby/internal/subtitlecache"
	"github.com/moooyo/goby/internal/systemstatus"
	"github.com/moooyo/goby/internal/tasks"
	"github.com/moooyo/goby/internal/transcode"
	"github.com/moooyo/goby/internal/updates"
)

type Server struct {
	cfg                       config.Config
	db                        *pgxpool.Pool
	playbackControlDB         *pgxpool.Pool
	identity                  *identity.Store
	log                       *slog.Logger
	version                   string
	serverID                  string
	limiter                   *loginLimiter
	library                   *library.Store
	images                    *imageCache
	streamSlots               chan struct{}
	originals                 *originalStreamRuntime
	subtitleSlots             chan struct{}
	subtitleExtractions       *subtitlecache.ExtractionCache
	subtitlePreextractor      *subtitlePreextractor
	eventHub                  *events.Hub
	sockets                   *socketRuntime
	notifier                  *userDataNotifier
	catalogNotifier           *libraryNotifier
	cqrs                      *cqrsRuntime
	hls                       *hlsRuntime
	mediaTickets              *mediaTicketSigner
	remoteWorkers             *remoteWorkerRuntime
	activeTranscodingTempPath string
	activeMetadataDir         string
	activeMetadataDirKnown    bool
	dynamicSources            *dynamicsource.Manager
	dynamicStreams            *dynamicStreamRuntime
	mediaPolicyOnce           sync.Once
	mediaPolicy               *mediaPolicyRuntime
	playbackStopIntents       playbackStopIntentGate
	playbackUnknownInputMu    sync.Mutex
	playbackUnknownInputs     *[maxPlaybackAdmissionReferences]*playbackOwnedInput
	// Qualification enables these only after the complete correlated file-HLS
	// ownership/admission chain and actual stop/recreation matrix are accepted.
	correlatedHLSOwnershipEnabled bool
	correlatedHLSEarlyStopEnabled bool
	hardwareEncodingOnce          sync.Once
	hardwareEncoding              *hardwareEncodingRuntime
	managedHardware               *managedHardwareInventory
	httpBinding                   runtimeHTTPBinding
	taskStore                     *tasks.Store
	taskManager                   *tasks.Manager
	settings                      *settings.Store
	settingsSnapCache             atomic.Pointer[requestSettingsSnapshot]
	serverPolicy                  *settings.ServerPolicyStore
	restartController             *adminRestartController
	updates                       *updates.Service
	providerConfiguration         *providerconfig.Store
	diagnostics                   *diagnostics.Store
	mediaDiagnostics              *mediaDiagnosticRuntime
	mediaOperations               *mediaOperationsRuntime
	mediaAnalysis                 *mediaAnalysisRuntime
	backgroundPreviews            *backgroundPreviewRuntime
	backgroundPreviewCacheTTL     time.Duration
	audioWaveforms                *audioWaveformRuntime
	subtitleTimelines             *subtitleTimelineRuntime
	notificationStore             *notifications.Store
	notificationRuntime           *notifications.Runtime
	notificationOptions           notifications.RuntimeOptions
	dashboardFiles                fs.FS
	activityCancel                context.CancelFunc
	activityDone                  chan struct{}
	hostStatus                    systemStatusReader
	providerExtensions            *providerext.Registry
	observability                 *observabilityRuntime
	shutdownOnce                  sync.Once
	shutdownDone                  chan struct{}
	shutdownErr                   error
}

// Option attaches dependencies whose lifetime is owned by the process entry
// point. Direct repository fixtures need not open a diagnostic directory.
type Option func(*Server)

func WithDiagnostics(store *diagnostics.Store) Option {
	return func(server *Server) { server.diagnostics = store }
}

func WithBackgroundPreviewMetadataCache(ttl time.Duration) Option {
	return func(server *Server) { server.backgroundPreviewCacheTTL = ttl }
}

const (
	defaultStreamSlotLimit   = 256
	defaultSubtitleSlotLimit = 128
)

func New(ctx context.Context, cfg config.Config, db *pgxpool.Pool, users *identity.Store, logger *slog.Logger, version string, options ...Option) (*Server, error) {
	id, err := users.ServerID(ctx)
	if err != nil {
		return nil, err
	}
	var imageDisk *imageDiskCache
	if cfg.Transcoding.CacheDirectory != "" {
		imageDisk = newImageDiskCache(filepath.Join(filepath.Dir(cfg.Transcoding.CacheDirectory), "images"))
	}
	mediaTickets, err := newMediaTicketSignerWithSecret([]byte(cfg.MediaTicketSecret))
	if err != nil {
		return nil, fmt.Errorf("initialize media ticket signer: %w", err)
	}
	remoteWorkers, err := newRemoteWorkerRuntime(cfg.WorkerSharedSecret)
	if err != nil {
		return nil, fmt.Errorf("initialize remote worker runtime: %w", err)
	}
	app := &Server{cfg: cfg, db: db, identity: users, log: logger, version: version, serverID: id, limiter: newLoginLimiter(), images: newImageCacheWithDisk(imageDisk), streamSlots: make(chan struct{}, defaultStreamSlotLimit), subtitleSlots: make(chan struct{}, defaultSubtitleSlotLimit), sockets: newSocketRuntime(), mediaTickets: mediaTickets, remoteWorkers: remoteWorkers, providerExtensions: providerext.NewRegistry(), observability: newObservabilityRuntime(), shutdownDone: make(chan struct{})}
	app.updates, err = updates.New(updates.Options{CurrentVersion: version, FeedURL: cfg.Updates.FeedURL})
	if err != nil {
		return nil, fmt.Errorf("configure update source: %w", err)
	}
	app.correlatedHLSOwnershipEnabled = true
	app.correlatedHLSEarlyStopEnabled = true
	for _, option := range options {
		if option != nil {
			option(app)
		}
	}
	if app.playbackControlDB != nil {
		if app.playbackControlDB == db {
			return nil, fmt.Errorf("playback control requires a separate database pool")
		}
		app.identity = users.WithPlaybackControlPool(app.playbackControlDB)
	}
	catalogOptions, err := scanEvidenceLibraryOptions(cfg, id)
	if err != nil {
		return nil, err
	}
	if app.playbackControlDB != nil {
		catalogOptions = append(catalogOptions, library.WithPlaybackControlPool(app.playbackControlDB))
	}
	catalogOptions = append(catalogOptions, library.WithNFORecoveryRoots(cfg.NFORecoveryRoots))
	startupOverrides, err := settings.ReadStartupRuntimeOverrides(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("load startup runtime settings: %w", err)
	}
	selectedMetadataDir := ""
	if startupOverrides.MetadataDir != nil {
		selectedMetadataDir = *startupOverrides.MetadataDir
	}
	selectedTranscodeTempPath := cfg.Transcoding.CacheDirectory
	if startupOverrides.TranscodingTempPath != nil && *startupOverrides.TranscodingTempPath != "" {
		selectedTranscodeTempPath = *startupOverrides.TranscodingTempPath
	}
	if err := validateStartupMetadataDir(ctx, cfg, selectedMetadataDir, selectedTranscodeTempPath); err != nil {
		return nil, err
	}
	if selectedMetadataDir != "" {
		catalogOptions = append(catalogOptions, library.WithMetadataDir(selectedMetadataDir))
	}
	app.activeMetadataDir = selectedMetadataDir
	app.activeMetadataDirKnown = true
	if app.backgroundPreviewCacheTTL > 0 {
		catalogOptions = append(catalogOptions, library.WithBackgroundPreviewMetadataCache(app.backgroundPreviewCacheTTL))
	}
	// Keep declaration probing in the fast path. Optional whole-file evidence
	// belongs to a separate source operation after a successful scan.
	basicProbe := media.Prober{FFprobePath: cfg.FFprobePath, FFmpegPath: cfg.FFmpegPath, Timeout: 30 * time.Second}
	fullProbe := basicProbe
	fullProbe.AnalyzeVideoSeek = !cfg.Transcoding.ExplicitlyDisabled
	if cfg.FFmpegPath != "" {
		if option, ok := library.WithDolbyVisionVerifier(cfg.FFmpegPath, cfg.FastLibraryIngest); ok {
			catalogOptions = append(catalogOptions, option)
			basicProbe.SkipDolbyVisionRPU = cfg.FastLibraryIngest
		}
	}
	if cfg.FastLibraryIngest {
		basicProbe.SkipAudioTiming = true
		basicProbe.NativeContainerProbe = true
		if cfg.FFmpegPath != "" && !cfg.Transcoding.ExplicitlyDisabled {
			catalogOptions = append(catalogOptions, library.WithDeferredVideoSeek())
			if cfg.Transcoding.Enabled {
				catalogOptions = append(catalogOptions, library.WithSeekIndexYield())
			}
		}
		if cfg.FFprobePath != "" {
			catalogOptions = append(catalogOptions, library.WithBasicAudioScanProbe(basicProbe), library.WithDeferredAudioTiming())
		}
		catalogOptions = append(catalogOptions, library.WithBasicVideoScanProbe(basicProbe), library.WithDeferredLocalMetadata())
		if cfg.FastLibraryOnlineMetadata && cfg.OnlineProviders.Enabled {
			catalogOptions = append(catalogOptions, library.WithIngestOnlineMetadata())
		}
	}
	if app.isDataPlaneOnly() {
		catalogOptions = append(catalogOptions, library.WithStatelessReplica())
	}
	if cfg.RealtimeWatch && app.runsControlPlane() {
		catalogOptions = append(catalogOptions, library.WithLocalDirectoryWatcher(library.LocalDirectoryWatcherOptions{
			Debounce:   cfg.RealtimeWatchDebounce,
			MaxWatches: cfg.RealtimeWatchMaxWatches,
		}))
	}
	catalog, err := library.New(db, fullProbe, cfg.MediaRoots, catalogOptions...)
	if err != nil {
		return nil, err
	}
	hub, err := events.New(events.Options{})
	if err != nil {
		_ = catalog.Close(ctx)
		return nil, err
	}
	app.library, app.eventHub = catalog, hub
	app.managedHardware = newManagedHardwareInventory(cfg.Transcoding)
	app.originals = newOriginalStreamRuntime()
	if err := app.initializeSettings(ctx); err != nil {
		app.originals.stop()
		app.sockets.cancel()
		_ = hub.Close()
		_ = catalog.Close(ctx)
		return nil, err
	}
	app.hls, err = newHLSRuntime(ctx, app)
	if err != nil {
		app.originals.stop()
		app.sockets.cancel()
		_ = hub.Close()
		_ = catalog.Close(ctx)
		return nil, err
	}
	closeStartupFailure := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = app.Close(closeCtx)
	}
	var subtitleDisk *subtitlecache.DiskCache
	if cfg.SubtitleCache.Directory != "" {
		subtitleDisk, err = subtitlecache.OpenDiskCache(cfg.SubtitleCache.Directory, cfg.SubtitleCache.ResolvedMaxBytes(), subtitlecache.DiskCacheMaxEntries)
		if err != nil {
			closeStartupFailure()
			return nil, err
		}
	}
	app.subtitleExtractions = subtitlecache.NewExtractionCache(app.observeSubtitlePreparation, subtitleDisk)
	if cfg.SubtitleCache.Directory != "" && cfg.SubtitleCache.Preextract && subtitleDisk != nil && app.runsControlPlane() {
		app.subtitlePreextractor = newSubtitlePreextractor(app)
		app.subtitleExtractions.SetOnForegroundQueue(app.notifySubtitlePreextractorForeground)
	}
	app.notifier = newUserDataNotifier(catalog, hub)
	app.catalogNotifier = newLibraryNotifier(catalog, hub)
	if app.subtitlePreextractor != nil {
		app.catalogNotifier.SetOnChange(app.subtitlePreextractor.TriggerSweep)
	}
	app.cqrs = newCQRSRuntime(ctx, db, catalog, logger)
	app.catalogNotifier.AddOnChange(app.cqrs.enqueueLocalCatalogChange)
	app.notifier.AddOnChange(app.cqrs.enqueueLocalUserDataChange)
	app.serverPolicy, err = settings.NewServerPolicy(ctx, app.library)
	if err != nil {
		closeStartupFailure()
		return nil, err
	}
	if err := app.initializeProviderConfiguration(ctx); err != nil {
		closeStartupFailure()
		return nil, err
	}
	if app.runsControlPlane() {
		app.mediaOperations, err = newMediaOperationsRuntime(ctx, app)
		if err != nil {
			closeStartupFailure()
			return nil, err
		}
		app.mediaAnalysis, err = newMediaAnalysisRuntime(ctx, app)
		if err != nil {
			closeStartupFailure()
			return nil, err
		}
		app.backgroundPreviews, err = newBackgroundPreviewRuntime(ctx, app)
		if err != nil {
			closeStartupFailure()
			return nil, err
		}
		app.audioWaveforms, err = newAudioWaveformRuntime(ctx, app)
		if err != nil {
			closeStartupFailure()
			return nil, err
		}
		app.subtitleTimelines, err = newSubtitleTimelineRuntime(ctx, app)
		if err != nil {
			closeStartupFailure()
			return nil, err
		}
	}
	if err := app.initializeDynamicSources(ctx); err != nil {
		closeStartupFailure()
		return nil, err
	}
	if app.runsControlPlane() {
		if err := app.initializeTasks(ctx); err != nil {
			closeStartupFailure()
			return nil, err
		}
	}
	app.mediaDiagnostics, err = newMediaDiagnosticRuntime(app)
	if err != nil {
		closeStartupFailure()
		return nil, err
	}
	if app.runsControlPlane() {
		app.startActivityRetention()
		app.initializeNotifications()
	}
	runtimeSnapshot := app.settings.ValueSnapshot()
	app.hostStatus = systemstatus.NewWithOptions(cfg.MediaRoots, systemstatus.Options{
		Enabled:        runtimeSnapshot.HostStatusEnabled,
		IncludeStorage: runtimeSnapshot.HostStatusMediaStorage,
		Lazy:           true,
	})
	return app, nil
}

func (s *Server) initializeSettings(ctx context.Context) error {
	hostName, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("resolve server host name: %w", err)
	}
	limits := s.cfg.Transcoding
	// Direct constructors historically use the zero value to disable the
	// conversion engine. Its display/planning defaults still need valid values.
	if limits == (config.TranscodingConfig{}) {
		limits.MaxBitrate = config.DefaultMaxBitrate
		limits.MaxWidth = config.DefaultMaxWidth
		limits.MaxHeight = config.DefaultMaxHeight
		limits.MaxAudioChannels = config.DefaultMaxAudioChannels
	}
	binding, err := config.HTTPBindingDefaults(s.cfg.ListenAddress)
	if err != nil {
		return err
	}
	if s.managedHardware == nil {
		s.managedHardware = newManagedHardwareInventory(s.cfg.Transcoding)
	}
	execution := limits.Execution
	if execution == (transcode.ExecutionOptions{}) {
		execution = transcode.DefaultExecutionOptions(limits.Threads)
	}
	extractionThreads := limits.ResolvedExtractionThreadCount()
	allowVideoTranscoding := !limits.DisableVideoPlaybackTranscoding
	allowAudioTranscoding := !limits.DisableAudioPlaybackTranscoding
	allowRemuxing := !limits.DisablePlaybackRemuxing
	runtimeDefaults := settings.RuntimeOptions{
		Network:  settings.NetworkValues{BindHost: binding.BindHost, HttpPort: binding.HttpPort},
		Hardware: s.managedHardware.defaultSelection(), Execution: execution,
		Transcoding: settings.DefaultTranscodingPolicy(), TranscodingTempPath: limits.CacheDirectory,
		MetadataDir:                    "",
		MetadataDirExclusions:          s.cfg.MetadataDirExclusions(),
		HostStatusEnabled:              s.cfg.HostStatusEnabled,
		HostStatusMediaStorage:         s.cfg.HostStatusMediaStorage,
		CodecProfileLimits:             limits.CodecProfileLimits,
		SubtitleOptions:                &settings.RuntimeSubtitleOptions{AllowAssToText: !limits.DisableAssToText},
		EnableThrottling:               limits.EnableThrottling,
		GeneratedHLSWindows:            limits.GeneratedHLSWindows,
		EnableVideoPlaybackTranscoding: &allowVideoTranscoding,
		EnableAudioPlaybackTranscoding: &allowAudioTranscoding,
		EnablePlaybackRemuxing:         &allowRemuxing,
		ExtractionThreadCount:          &extractionThreads,
		TranscodingTempPathExclusions:  s.cfg.TranscodingTempPathExclusions(),
		AuthorizedDeviceIDs:            s.managedHardware.authorizedDeviceIDs(),
		AvailableDeviceIDs:             s.managedHardware.availableDeviceIDs(),
		LegacyHardwareDefault:          s.managedHardware.legacyDefault(),
	}
	store, err := settings.New(ctx, s.db, s.library, settings.Values{
		ServerName: s.cfg.ServerName, MaxBitrate: limits.MaxBitrate,
		MaxWidth: limits.MaxWidth, MaxHeight: limits.MaxHeight,
		MaxAudioChannels: limits.MaxAudioChannels,
	}, hostName, runtimeDefaults)
	if err != nil {
		return err
	}
	s.settings = store
	return nil
}

func (s *Server) initializeTasks(ctx context.Context) error {
	executors, err := s.managementTaskExecutors()
	if err != nil {
		return err
	}
	store, err := tasks.New(s.db, s.library, executors)
	if err != nil {
		return err
	}
	if err := store.Reconcile(ctx); err != nil {
		return err
	}
	if err := store.RecoverRuns(ctx); err != nil {
		return err
	}
	manager, err := tasks.NewManager(store, s.library, tasks.ManagerOptions{Logger: s.log,
		MaxConcurrent: func() int { return s.settings.TaskMaxConcurrent() }})
	if err != nil {
		return err
	}
	s.taskStore, s.taskManager = store, manager
	return nil
}

func (s *Server) Close(ctx context.Context) error {
	s.subtitlePreextractor.beginClose()
	s.subtitleExtractions.BeginClose()
	if s.updates != nil {
		s.updates.Close()
	}
	if s.correlatedHLSOwnershipEnabled {
		// Closing rejects new lifetime owners. Existing loans/callbacks still
		// release only after actual domain work and descriptor/worker join.
		s.playbackStopIntents.close()
	}
	if collector, ok := s.hostStatus.(interface{ Close() }); ok {
		collector.Close()
	}
	s.notificationRuntime.BeginClose()
	s.mediaAnalysis.BeginClose()
	if s.mediaOperations != nil {
		s.mediaOperations.BeginClose()
	}
	s.stopMediaPolicy()
	s.hardwareEncodingRuntime().cancel()
	s.mediaDiagnostics.BeginClose()
	s.catalogNotifier.Close()
	s.cancelActivityRetention()
	s.originals.stop()

	s.shutdownOnce.Do(func() {
		if s.shutdownDone == nil {
			s.shutdownDone = make(chan struct{})
		}
		done := s.shutdownDone
		s.taskManager.BeginClose()
		s.stopSockets()
		if s.eventHub != nil {
			_ = s.eventHub.Close()
		}
		go func() {
			defer close(done)
			// Start conversion cancellation immediately. Its manager may wait for
			// the diagnostic reservation, but an unrelated stuck diagnostic must
			// not postpone cancellation of active playback jobs.
			hlsDone := make(chan error, 1)
			if s.hls != nil {
				go func() { hlsDone <- s.hls.Close(context.Background()) }()
			} else {
				hlsDone <- nil
			}
			dynamicDone := make(chan error, 1)
			go func() { dynamicDone <- s.closeDynamicSources(context.Background()) }()
			if s.notifier != nil {
				s.notifier.Close()
			}
			var cqrsErr error
			if s.cqrs != nil {
				cqrsErr = s.cqrs.Close(context.Background())
			}
			s.waitSockets()
			s.originals.wait()
			// Cleanup continues even if an individual Close caller times out.
			_ = s.waitActivityRetention(context.Background())
			diagnosticErr := s.mediaDiagnostics.Close(context.Background())
			var operationErr error
			if s.mediaOperations != nil {
				operationErr = s.mediaOperations.Close(context.Background())
			}
			notificationErr := s.notificationRuntime.Close(context.Background())
			taskErr := s.taskManager.Close(context.Background())
			analysisErr := s.mediaAnalysis.Close(context.Background())
			preextractErr := s.subtitlePreextractor.close(context.Background())
			subtitleErr := s.subtitleExtractions.Close(context.Background())
			var libraryErr error
			if s.library != nil {
				libraryErr = s.library.Close(context.Background())
			}
			s.shutdownErr = errors.Join(diagnosticErr, operationErr, notificationErr, <-hlsDone, <-dynamicDone, taskErr, analysisErr, preextractErr, subtitleErr, cqrsErr, libraryErr)
		}()
	})

	var err error
	select {
	case <-s.shutdownDone:
		err = s.shutdownErr
	case <-ctx.Done():
		err = ctx.Err()
	}
	if s.correlatedHLSOwnershipEnabled && !s.playbackStopIntents.close() {
		return errors.Join(err, library.ErrUnavailable)
	}
	return err
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { jsonResponse(w, 200, map[string]string{"Status": "ok"}) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /admin/v1/bootstrap", s.bootstrapStatus)
	mux.HandleFunc("POST /admin/v1/bootstrap", s.bootstrap)
	mux.HandleFunc("POST /admin/v1/session", s.adminLogin)
	mux.HandleFunc("GET /admin/v1/session", s.requireAdmin(s.adminSession))
	mux.HandleFunc("DELETE /admin/v1/session", s.requireAdmin(s.adminLogout))
	mux.HandleFunc("GET /admin/v1/overview", s.requireAdmin(s.overview))
	mux.HandleFunc("GET /admin/v1/system/status", s.requireAdmin(s.adminSystemStatus))
	mux.HandleFunc("GET /admin/v1/capabilities", s.requireAdmin(s.capabilities))
	mux.HandleFunc("GET /admin/v1/users", s.requireAdmin(s.users))
	mux.HandleFunc("POST /admin/v1/users", s.requireAdmin(s.createUser))
	s.registerAdminUserRoutes(mux)
	s.registerLocalCredentialRoutes(mux)
	s.registerAdminSessionRoutes(mux)
	s.registerAdminDeviceRoutes(mux)
	s.registerAdminTaskRoutes(mux)
	s.registerAdminMediaDiagnosticRoutes(mux)
	s.registerAdminMediaOperationRoutes(mux)
	s.registerAdminMediaAnalysisRoutes(mux)
	s.registerAdminRuntimeResourcesRoutes(mux)
	s.registerAdminSettingsRoutes(mux)
	s.registerAdminServerPolicyRoutes(mux)
	s.registerCoreUpdateRoutes(mux)
	s.registerCoreRestartRoutes(mux)
	s.registerAdminLogicalBackupRoutes(mux)
	s.registerAdminDetachedMetadataRoutes(mux)
	s.registerConfigurationRoutes(mux)
	s.registerUserSettingsRoutes(mux)
	s.registerBrandingRoutes(mux)
	s.registerObservabilityRoutes(mux)
	s.registerScheduledTaskRoutes(mux)
	s.registerDeviceRoutes(mux)
	s.registerApplicationKeyRoutes(mux)
	s.registerAdminMetadataRoutes(mux)
	s.registerIntroMarkerRoutes(mux)
	s.registerCreditsMarkerRoutes(mux)
	s.registerBackgroundPreviewRoutes(mux)
	s.registerAudioWaveformRoutes(mux)
	s.registerSubtitleTimelineRoutes(mux)
	s.registerViewingStatisticsRoutes(mux)
	s.registerAnalysisPreviewRoutes(mux, s.mediaAnalysis)
	s.registerLibraryRoutes(mux)
	s.registerSelectedManagementRoutes(mux)
	s.registerEntityRoutes(mux)
	s.registerMusicEntityRoutes(mux)
	s.registerMusicDiscoveryRoutes(mux)
	s.registerSearchHintRoutes(mux)
	s.registerSuggestionsRoutes(mux)
	s.registerExpectedEpisodeRoutes(mux)
	s.registerNavigationRoutes(mux)
	s.registerImageRoutes(mux)
	s.registerArtworkManagementRoutes(mux)
	s.registerAvatarRoutes(mux)
	s.registerStreamRoutes(mux)
	s.registerPlaybackRoutes(mux)
	s.registerClientSessionRoutes(mux)
	s.registerNotificationRoutes(mux)
	s.registerSubtitleRoutes(mux)
	s.registerRemoteCommandRoutes(mux)
	s.registerHLSRoutes(mux)
	s.registerNativePlaybackRoutes(mux)
	s.registerRemoteWorkerRoutes(mux)
	s.registerHLSSubtitleRoutes(mux)
	s.registerLiveStreamRoutes(mux)
	s.registerCollectionRoutes(mux)
	s.registerProviderRoutes(mux)
	s.registerProviderExtensionRoutes(mux, s.providerExtensions)
	s.registerUserManagementRoutes(mux)
	s.registerMediaDownloadRoutes(mux)
	s.registerMediaManagementRoutes(mux)
	s.registerFeatureRoutes(mux)
	s.registerFeatureLicensingRoutes(mux)
	mux.HandleFunc("/admin/v1/", func(w http.ResponseWriter, r *http.Request) {
		apiError(w, r, 404, "not_found", "The requested administrator API is not available.")
	})
	mux.HandleFunc("GET /emby/System/Info/Public", s.publicSystemInfo)
	mux.HandleFunc("GET /emby/System/Info", s.requireEmby(s.systemInfo))
	mux.HandleFunc("GET /emby/System/Endpoint", s.requireEmby(s.systemEndpoint))
	mux.HandleFunc("GET /emby/System/Ping", s.ping)
	mux.HandleFunc("POST /emby/System/Ping", s.ping)
	mux.HandleFunc("GET /emby/Users/Public", s.publicUsers)
	mux.HandleFunc("POST /emby/Users/AuthenticateByName", s.embyLogin)
	mux.HandleFunc("POST /emby/Users/{Id}/Authenticate", s.embyLoginByID)
	mux.HandleFunc("GET /emby/Users/{Id}", s.requireEmby(s.embyUser))
	mux.HandleFunc("GET /emby/Users", s.requireEmby(s.embyUsersBare))
	mux.HandleFunc("GET /emby/Users/Query", s.requireEmby(s.embyUsers))
	mux.HandleFunc("GET /emby/LiveTv/Programs", s.requireEmby(s.embyLiveTVPrograms))
	mux.HandleFunc("POST /emby/Sessions/Logout", s.requireEmby(s.embyLogout))
	mux.HandleFunc("/emby/", func(w http.ResponseWriter, r *http.Request) {
		apiError(w, r, 404, "not_implemented", "This operation has not been implemented.")
	})
	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/admin/", s.dashboard)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		apiError(w, r, 404, "not_found", "The requested resource was not found.")
	})
	return s.withSettingsSnapshot(withBoundedRequestBodies(s.middleware(mux)))
}

type contextKey int

const requestIDKey contextKey = 1
const principalKey contextKey = 2

func nextRequestID() string {
	return httpcore.NextRequestID()
}

var (
	headerNosniff    = []string{"nosniff"}
	headerSameOrigin = []string{"same-origin"}
	headerDeny       = []string{"DENY"}
	headerNoStore    = []string{"no-store"}
)

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = compatibilityNamespace(r)
		requestID := nextRequestID()
		ctx := context.WithValue(r.Context(), requestIDKey, requestID)
		r = r.WithContext(ctx)
		loggedRequest := r
		response := acquireRequestLogWriter(w)
		surface := s.observability.beginRequest(r.URL.Path)
		w = response
		defer func() {
			s.finishRequestLogging(response, loggedRequest, surface, requestID, recover())
		}()
		hdr := w.Header()
		hdr["X-Request-Id"] = []string{requestID}
		hdr["X-Content-Type-Options"] = headerNosniff
		hdr["Referrer-Policy"] = headerSameOrigin
		hdr["X-Frame-Options"] = headerDeny
		hdr["Cache-Control"] = headerNoStore
		var finishPolicy func()
		var policyAllowed bool
		r, finishPolicy, policyAllowed = s.admitServerPolicy(w, r)
		if !policyAllowed {
			return
		}
		if finishPolicy != nil {
			defer finishPolicy()
		}
		if r != loggedRequest {
			// Policy admission may clone the request. Copy only the mux pattern;
			// normal policy cleanup cancels the clone's context after dispatch.
			defer func() { loggedRequest.Pattern = r.Pattern }()
		}
		if s.embyCORS(w, r) {
			return
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				response.markAborted()
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				s.log.Error("request panic", "request_id", requestID)
				apiError(w, r, 500, "internal_error", "The request could not be completed.")
			}
		}()
		if isSocketRequest(r) {
			s.requireEmby(s.clientSocket)(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	// Readiness includes an enabled conversion engine. Temporary capacity
	// pressure does not make the engine unhealthy; sticky cache failure and
	// shutdown do. A deliberately disabled engine does not block readiness.
	if status := s.transcodingStatus(); status.Configured && !status.Available {
		apiError(w, r, http.StatusServiceUnavailable, "transcoding_"+status.Reason, "The conversion engine is unavailable. Check its reported status and restart after repairing the cause.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if s.db.Ping(ctx) != nil {
		apiError(w, r, 503, "not_ready", "The service is not ready.")
		return
	}
	if s.library.CheckOwnership(ctx) != nil {
		apiError(w, r, 503, "catalog_not_ready", "The media catalog is not ready. Restart the service if its database session was lost.")
		return
	}
	if s.taskManager != nil && !s.taskManager.Available() {
		apiError(w, r, 503, "tasks_not_ready", "The task scheduler is not ready.")
		return
	}
	if s.diagnostics != nil && !s.diagnostics.Status().Healthy {
		apiError(w, r, 503, "diagnostics_not_ready", "Diagnostic storage is unavailable. Check the service logs and configured storage.")
		return
	}
	jsonResponse(w, 200, map[string]string{"Status": "ready"})
}
