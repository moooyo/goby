package library

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/activity"
	"github.com/moooyo/goby/internal/cachebus"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/systemevents"
)

// New acquires exclusive catalog ownership before recovering interrupted jobs.
// Missing configured roots do not prevent server startup.
func New(pool *pgxpool.Pool, prober Prober, allowedRoots []string, options ...Option) (*Store, error) {
	if pool == nil || prober == nil {
		return nil, fmt.Errorf("%w: database and media prober are required", ErrInvalidInput)
	}
	s := &Store{pool: pool, prober: prober, versions: cachebus.NewVersionBus(), active: make(map[string]*scanTask), queue: make(chan *scanTask, 128),
		scanUpdates: make(chan struct{}, 1), done: make(chan struct{})}
	var settings storeOptions
	for _, option := range options {
		if option == nil {
			return nil, fmt.Errorf("%w: nil library option", ErrInvalidInput)
		}
		if err := option(&settings); err != nil {
			return nil, err
		}
	}
	s.playbackControlPool = settings.playbackControlPool
	s.statelessReplica = settings.statelessReplica
	s.basicVideoScanProbe = settings.basicVideoScanProbe
	s.basicAudioScanProbe = settings.basicAudioScanProbe
	s.deferLocalMetadata = settings.deferLocalMetadata
	s.enrichOnlineMetadata = settings.enrichOnlineMetadata
	s.deferVideoSeek = settings.deferVideoSeek
	s.deferAudioTiming = settings.deferAudioTiming
	if s.deferVideoSeek && settings.seekIndexYield {
		s.seekIndexYield = &seekIndexYieldPolicy{}
	}
	s.dolbyVisionVerifier = settings.dolbyVisionVerifier
	s.libraryStorageDirectoryHook = settings.libraryStorageDirectoryHook
	s.backgroundPreviewCache = newBackgroundPreviewMetadataCache(settings.backgroundPreviewCacheTTL)
	seen := make(map[string]bool)
	for _, path := range allowedRoots {
		if strings.TrimSpace(path) == "" || strings.ContainsRune(path, '\x00') {
			return nil, fmt.Errorf("%w: configured roots must identify local directories", ErrInvalidInput)
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid configured root", ErrInvalidInput)
		}
		configuredPath := absolute
		canonical, err := canonicalConfiguredStorageRoot(absolute)
		if err == nil {
			absolute = canonical
		}
		absolute = filepath.Clean(absolute)
		s.configuredRoots = append(s.configuredRoots, configuredStorageRoot{path: path, absolute: configuredPath, anchor: absolute})
		if !seen[absolute] {
			seen[absolute] = true
			s.roots = append(s.roots, approvedRoot{path: absolute})
		}
	}
	// Prefer the narrowest approved root for nested configurations.
	sort.Slice(s.roots, func(i, j int) bool { return len(s.roots[i].path) > len(s.roots[j].path) })
	nfoRecoveryRoots, err := assignNFORecoveryRoots(settings.nfoRecoveryPaths, s.roots)
	if err != nil {
		return nil, err
	}
	s.nfoRecoveryRoots = nfoRecoveryRoots
	if settings.metadataDir != "" {
		metaStore, err := openMetadataStore(settings.metadataDir)
		if err != nil {
			return nil, err
		}
		s.metadataStore = metaStore
	}
	started := false
	defer func() {
		if !started && s.metadataStore != nil {
			_ = s.metadataStore.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Per-connection configuration hooks can change pooled cache capacities.
	// Preserve defaults when BeforeConnect or a connection tracer can do so.
	poolConfig := pool.Config()
	_, connectionTracer := poolConfig.ConnConfig.Tracer.(pgx.ConnectTracer)
	if poolConfig.BeforeConnect == nil && !connectionTracer && poolConfig.ConnConfig.StatementCacheCapacity > 0 {
		s.scanPooledReadMode = pgx.QueryExecModeCacheStatement
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	if settings.statelessReplica {
		scopeKey, err := readCatalogScopeKey(ctx, pool.QueryRow)
		if err != nil {
			s.cancel()
			return nil, err
		}
		s.catalogScopeKey = scopeKey
		started = true
		return s, nil
	}
	ownership, err := acquireScanOwnership(ctx, pool)
	if err != nil {
		s.cancel()
		return nil, err
	}
	s.ownership = ownership
	s.catalogScopeKey = ownership.key
	if err := s.restoreLocalBackdropLock(ctx); err != nil {
		s.cancel()
		return nil, errors.Join(fmt.Errorf("restore local backdrop execution lock: %w", err), ownership.release())
	}
	// The reserved owner's physical configuration remains fixed for this Store.
	if ownership.conn.Conn().Config().StatementCacheCapacity > 0 {
		s.scanOwnedReadMode = pgx.QueryExecModeCacheStatement
	}
	if settings.scanEvidence != nil {
		scope, scopeErr := s.scanEvidenceScope(ctx, settings.scanEvidence.ServerID)
		if scopeErr == nil {
			s.scanEvidence, scopeErr = newScanEvidenceManager(s.ctx, scope, *settings.scanEvidence, allowedRoots)
		}
		if scopeErr != nil {
			s.cancel()
			return nil, errors.Join(scopeErr, ownership.release())
		}
	}
	if err := s.recoverTaskScans(ctx); err != nil {
		s.cancel()
		return nil, errors.Join(fmt.Errorf("recover interrupted scans: %w", err), s.retireScanEvidenceOwnership())
	}
	for i := 0; i < 2; i++ {
		s.workers.Add(1)
		go s.worker()
	}
	started = true
	if settings.localWatcher != nil {
		watcher, err := s.startLocalDirectoryWatcher(*settings.localWatcher)
		if err != nil {
			_ = s.Close(ctx)
			return nil, fmt.Errorf("start local directory watcher: %w", err)
		}
		s.localWatcher = watcher
	}
	return s, nil
}

// CreateLibrary registers metadata only; it never modifies media directories.
func (s *Store) CreateLibrary(ctx context.Context, name, collectionType string, paths []string) (Library, error) {
	return s.createLibrary(ctx, nil, name, collectionType, paths)
}

// CreateLibraryAsAdministrator revalidates the API credential inside the owned
// catalog transaction and records the committed registration without paths.
func (s *Store) CreateLibraryAsAdministrator(ctx context.Context, actor identity.Principal, audience identity.AdministratorAudience, name, collectionType string, paths []string) (Library, error) {
	return s.createLibrary(ctx, &catalogAdministrator{actor: actor, audience: audience}, name, collectionType, paths)
}

func (s *Store) CreateLibraryWithOptionsAsAdministrator(ctx context.Context, actor identity.Principal, audience identity.AdministratorAudience, name, collectionType string, paths []string, options LibraryOptions) (Library, error) {
	return s.createLibraryWithCapture(ctx, &catalogAdministrator{actor: actor, audience: audience}, name, collectionType, paths, captureRootBindingRegistrationTopology, options)
}

func (s *Store) createLibrary(ctx context.Context, administrator *catalogAdministrator, name, collectionType string, paths []string) (Library, error) {
	return s.createLibraryWithCapture(ctx, administrator, name, collectionType, paths, captureRootBindingRegistrationTopology)
}

func (s *Store) createLibraryWithCapture(ctx context.Context, administrator *catalogAdministrator, name, collectionType string, paths []string, captureRoot rootBindingRegistrationCaptureFactory, configuredOptions ...LibraryOptions) (Library, error) {
	for {
		library, err := s.createLibraryWithCaptureAttempt(ctx, administrator, name, collectionType, paths, captureRoot, configuredOptions...)
		retry, waitErr := waitDirectoryPrimaryError(ctx, err)
		if !retry || waitErr != nil {
			return library, waitErr
		}
	}
}

func (s *Store) createLibraryWithCaptureAttempt(ctx context.Context, administrator *catalogAdministrator, name, collectionType string, paths []string, captureRoot rootBindingRegistrationCaptureFactory, configuredOptions ...LibraryOptions) (Library, error) {
	if ctx == nil || captureRoot == nil {
		return Library{}, ErrInvalidInput
	}
	if s == nil {
		return Library{}, ErrUnavailable
	}
	options := DefaultLibraryOptions()
	if len(configuredOptions) > 0 {
		options = configuredOptions[0]
	}
	encodedOptions, err := json.Marshal(options)
	if err != nil {
		return Library{}, err
	}
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 128 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return Library{}, fmt.Errorf("%w: library name must contain 1 to 128 printable characters", ErrInvalidInput)
	}
	collectionType, err = normalizeCollectionType(collectionType)
	if err != nil {
		return Library{}, err
	}
	if err := validateLibraryOptions(collectionType, options); err != nil {
		return Library{}, err
	}
	if len(paths) < 1 || len(paths) > 32 {
		return Library{}, fmt.Errorf("%w: a library requires 1 to 32 directories", ErrInvalidInput)
	}
	if err := s.checkLibraryRegistrationAdministrator(ctx, administrator); err != nil {
		return Library{}, err
	}
	boundBy, err := rootBindingRegistrationActorID(administrator)
	if err != nil {
		return Library{}, err
	}
	id, err := randomID()
	if err != nil {
		return Library{}, err
	}
	roots := make([]*rootBindingRegistration, 0, len(paths))
	defer func() {
		for _, registration := range roots {
			_ = registration.Close()
		}
	}()
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return Library{}, err
		}
		registration, err := s.authorizePathContext(ctx, path)
		if err != nil {
			return Library{}, err
		}
		root := &registration.root
		overlaps := false
		for _, existing := range roots {
			if pathWithin(existing.root.path, root.path) || pathWithin(root.path, existing.root.path) {
				overlaps = true
				break
			}
		}
		roots = append(roots, registration)
		if overlaps {
			return Library{}, fmt.Errorf("%w: library directories must not overlap", ErrInvalidInput)
		}
		root.libraryID = id
		root.id, err = randomID()
		if err != nil {
			return Library{}, err
		}
		if err := registration.prepare(ctx, captureRoot); err != nil {
			return Library{}, err
		}
	}
	for _, registration := range roots {
		if err := registration.RevalidateQueued(ctx); err != nil {
			return Library{}, err
		}
	}
	// Hold admission through commit and anchor publication. Filesystem capture
	// and the ownership wait happen outside Store.mu; revalidation never
	// consults the Store.
	tx, err := s.beginOwnedAdmission(ctx, false)
	if err != nil {
		return Library{}, fmt.Errorf("begin library creation: %w", err)
	}
	defer s.mu.Unlock()
	defer rollback(tx)
	for _, registration := range roots {
		if !s.rootBindingPathConfiguredLocked(registration.root.allowedPath) {
			return Library{}, ErrUnavailable
		}
	}
	protected := tx.(*ownedTx).ctx
	if err := administrator.check(protected, tx, true); err != nil {
		return Library{}, err
	}
	var createdAt time.Time
	if err := tx.QueryRow(protected, `INSERT INTO libraries (id, name, collection_type, options)
		VALUES ($1, $2, $3, $4) RETURNING created_at`, id, name, collectionType, encodedOptions).Scan(&createdAt); err != nil {
		return Library{}, fmt.Errorf("create library: %w", err)
	}
	if _, err := tx.Exec(protected, `INSERT INTO items (id, library_id, name, sort_name, type, is_folder)
		VALUES ($1, $1, $2, $3, 'CollectionFolder', true)`, id, name, strings.ToLower(name)); err != nil {
		return Library{}, fmt.Errorf("create library root item: %w", err)
	}
	if err := syncScannedMetadata(protected, tx, id); err != nil {
		return Library{}, err
	}
	library := Library{ID: id, Name: name, CollectionType: collectionType, CreatedAt: createdAt, Paths: make([]string, 0, len(roots))}
	for _, registration := range roots {
		root := registration.root
		var document, actor any
		if registration.document != nil {
			document, actor = string(registration.document), boundBy
		}
		if _, err := tx.Exec(protected, `INSERT INTO library_roots
			(id, library_id, path, allowed_path, relative_path, binding_revision, storage_binding, bound_at, bound_by)
			VALUES ($1, $2, $3, $4, $5, 1, $6::jsonb,
				CASE WHEN $6::jsonb IS NOT NULL THEN clock_timestamp() END, $7)`,
			root.id, id, root.path, root.allowedPath, root.relativePath, document, actor); err != nil {
			return Library{}, fmt.Errorf("register library directory: %w", err)
		}
		library.Paths = append(library.Paths, root.path)
	}
	if err := tx.QueryRow(protected, `SELECT revision::text FROM libraries WHERE id=$1`, id).Scan(&library.Revision); err != nil {
		return Library{}, fmt.Errorf("read created library revision: %w", err)
	}
	library.Options = &options
	event := administrator.event(activity.ActionLibraryCreated, activity.Resource{Kind: activity.ResourceLibrary, ID: id})
	event.Count = int64(len(roots))
	if err := activity.RecordOwned(catalogActivityTx{tx: tx}, event); err != nil {
		return Library{}, err
	}
	if err := recordCatalogChanges(tx, CatalogChange{Kind: CatalogAdded, ItemID: id, LibraryID: id,
		IsFolder: true, IsCollectionFolder: true}); err != nil {
		return Library{}, err
	}
	if options.EnableIntroDetection {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.IntroAnalysisRequested, id); err != nil {
			return Library{}, err
		}
	}
	if options.EnableOnlineImages {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.OnlineImagesRequested, id); err != nil {
			return Library{}, err
		}
	}
	if options.EnablePreviewGeneration {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.PreviewGenerationRequested, id); err != nil {
			return Library{}, err
		}
	}
	if options.EnableBackgroundPreviewGeneration {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.BackgroundPreviewGenerationRequested, id); err != nil {
			return Library{}, err
		}
	}
	if options.EnableAudioWaveformGeneration {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.AudioWaveformGenerationRequested, id); err != nil {
			return Library{}, err
		}
	}
	if options.EnableCreditsDetection {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.CreditsAnalysisRequested, id); err != nil {
			return Library{}, err
		}
	}
	if options.EnableSubtitleTimelineGeneration {
		if err := systemevents.RecordForLibrary((catalogActivityTx{tx: tx}).Exec, systemevents.SubtitleTimelineGenerationRequested, id); err != nil {
			return Library{}, err
		}
	}
	finalObservationCtx, cancelFinalObservation := context.WithTimeout(protected, storageObservationTimeout)
	defer cancelFinalObservation()
	for _, registration := range roots {
		if err := registration.RevalidateBounded(finalObservationCtx); err != nil {
			return Library{}, rootBindingRegistrationError(err)
		}
	}
	if err := administrator.check(protected, tx, false); err != nil {
		return Library{}, err
	}
	if err := tx.Commit(protected); err != nil {
		return Library{}, fmt.Errorf("commit library creation: %w", err)
	}
	s.notifyWatcherRefresh()
	for _, registration := range roots {
		s.installRootBindingAnchorLocked(registration.root, registration.anchor)
		registration.anchor = nil
	}
	sort.Strings(library.Paths)
	return library, nil
}

func (s *Store) ListLibraries(ctx context.Context) ([]Library, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+libraryColumns+" FROM libraries l WHERE l.id <> $1 ORDER BY lower(l.name), l.id", collectionLibraryID)
	if err != nil {
		return nil, fmt.Errorf("list libraries: %w", err)
	}
	defer rows.Close()
	libraries := make([]Library, 0)
	for rows.Next() {
		library, err := scanLibrary(rows)
		if err != nil {
			return nil, fmt.Errorf("read library: %w", err)
		}
		libraries = append(libraries, library)
	}
	return libraries, rows.Err()
}

func (s *Store) GetLibrary(ctx context.Context, id string) (Library, error) {
	if id == collectionLibraryID {
		return Library{}, ErrNotFound
	}
	library, err := scanLibrary(s.pool.QueryRow(ctx, "SELECT "+libraryColumns+" FROM libraries l WHERE l.id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, fmt.Errorf("get library: %w", err)
	}
	return library, nil
}

// DeleteLibrary removes catalog records, retaining every file on disk. An active
// scan must be cancelled and reach its terminal status before deletion.
func (s *Store) DeleteLibrary(ctx context.Context, id string) error {
	return s.deleteLibrary(ctx, nil, id)
}

// DeleteLibraryAsAdministrator records removal only after a fresh credential
// check, retaining the same active-scan guard and catalog ownership.
func (s *Store) DeleteLibraryAsAdministrator(ctx context.Context, actor identity.Principal, audience identity.AdministratorAudience, id string) error {
	return s.deleteLibrary(ctx, &catalogAdministrator{actor: actor, audience: audience}, id)
}

func (s *Store) deleteLibrary(ctx context.Context, administrator *catalogAdministrator, id string) error {
	if id == collectionLibraryID {
		return ErrNotFound
	}
	tx, err := s.beginOwnedAdmission(ctx, false)
	if err != nil {
		return fmt.Errorf("begin library deletion: %w", err)
	}
	defer s.mu.Unlock()
	defer rollback(tx)
	if err := administrator.check(ctx, tx, true); err != nil {
		return err
	}
	var exists string
	if err := tx.QueryRow(ctx, "SELECT id FROM libraries WHERE id = $1 FOR UPDATE", id).Scan(&exists); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return fmt.Errorf("lock library: %w", err)
	}
	if err := administrator.check(ctx, tx, false); err != nil {
		return err
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scan_jobs WHERE library_id = $1 AND status IN ('Queued', 'Running'))`, id).Scan(&active); err != nil {
		return fmt.Errorf("read active library scan: %w", err)
	}
	if active {
		return ErrBusy
	}
	if err := tx.QueryRow(ctx, mediaPublicationLibraryActiveSQL, id).Scan(&active); err != nil {
		return fmt.Errorf("read active library media publication: %w", err)
	}
	if active {
		return ErrBusy
	}
	var paths int64
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM library_roots WHERE library_id = $1", id).Scan(&paths); err != nil {
		return fmt.Errorf("count removed library directories: %w", err)
	}
	change := CatalogChange{Kind: CatalogRemoved, ItemID: exists, LibraryID: exists, IsFolder: true, IsCollectionFolder: true}
	if err := recordCollectionSourceRemovals(tx, []CatalogChange{change}); err != nil {
		return err
	}
	if err := recordCatalogChanges(tx, change); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM libraries WHERE id = $1", id); err != nil {
		return fmt.Errorf("delete library: %w", err)
	}
	event := administrator.event(activity.ActionLibraryRemoved, activity.Resource{Kind: activity.ResourceLibrary, ID: id})
	event.Count = paths
	if err := activity.RecordOwned(catalogActivityTx{tx: tx}, event); err != nil {
		return err
	}
	if err := administrator.check(ctx, tx, false); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.retireRootBindingAnchorsLocked(id)
	s.notifyWatcherRefresh()
	return nil
}

// Close cancels all owned jobs, drains the queue, then releases catalog ownership
// and root handles. A caller deadline does not abandon cleanup.
func (s *Store) Close(ctx context.Context) error {
	// Fence new opens before waiting for admission. A slow already-admitted
	// operation must not prevent this caller from observing its own deadline.
	s.closing.Store(true)
	s.beginCloseMediaSources()
	s.closeOnce.Do(func() {
		go func() {
			if s.localWatcher != nil {
				s.localWatcher.stop()
			}
			s.mu.Lock()
			s.closed = true
			s.cancel()
			close(s.queue)
			s.mu.Unlock()
			s.workers.Wait()
			// A canceled filesystem call can complete after its HTTP caller has
			// returned. Keep ownership until every admitted deletion has finished
			// its syscall and recovery work, so a successor cannot clear its journal
			// while an old rename is still capable of taking effect.
			s.fileDeletions.Wait()
			// Source requests may already have returned after cancellation. Keep
			// catalog ownership and root resources until their actual workers and
			// undelivered descriptor cleanup have completed.
			s.mediaSourceOwners.owners.Wait()
			ownershipErr := s.retireScanEvidenceOwnership()
			// Failed evidence retirement retains its filesystem lock and catalog
			// fence outside the pool until process exit. Pool.Close must not wait
			// for a deliberately quarantined ownership checkout.
			s.closeCatalogChangeListener()
			s.mu.Lock()
			s.shutdownErr = errors.Join(s.shutdownErr, ownershipErr)
			for _, root := range s.roots {
				s.retireRootAnchorLocked(root.root)
			}
			s.retireRootBindingAnchorsLocked("")
			s.mu.Unlock()
			s.rootOpens.Wait()
			s.rootClosures.Wait()
			s.musicCatalog.Close()
			s.mediaInfoCache.clear()
			s.collagePixels.clear()
			s.rootHints.clear()
			s.directSnapshots.clear()
			s.directPlayHot.clear()
			s.hlsVerifyHot.clear()
			s.latestShapeCache.clear()
			s.itemCapCache.clear()
			s.folderLeafCache.clear()
			s.browseCache.clear()
			s.timeUpdateHot.clear()
			s.nowPlayingCache.clear()
			s.imageTokenCache.clear()
			if s.versions != nil {
				s.versions.ResetAll()
			}
			if s.metadataStore != nil {
				s.mu.Lock()
				s.shutdownErr = errors.Join(s.shutdownErr, s.metadataStore.Close())
				s.mu.Unlock()
			}
			close(s.done)
		}()
	})
	select {
	case <-s.done:
		return s.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func normalizeCollectionType(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "movie", "movies":
		return "movies", nil
	case "series", "tvshows":
		return "tvshows", nil
	case "audio", "music":
		return "music", nil
	case "", "mixed":
		return "mixed", nil
	default:
		return "", fmt.Errorf("%w: unsupported collection type", ErrInvalidInput)
	}
}

func randomID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", fmt.Errorf("generate library identifier: %w", err)
	}
	return hex.EncodeToString(bytes[:]), nil
}

func rollback(tx pgx.Tx) { database.Rollback(tx) }
