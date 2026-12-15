package ingest

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultScanWorkers            = 8
	defaultScanBatchSize          = 512
	defaultScanPartitionSize      = 1024
	defaultScanDBPageSize         = 4096
	defaultMaxConcurrentLibraries = 2

	maxEnqueuedParentsCache = 16384
	maxTargetedDeltaItemIDs = 32

	prioritySeriesMetadataImport int16 = 70
	prioritySeasonMetadataImport int16 = 75
	priorityMetadataImport       int16 = 80
	prioritySubtitleExtract      int16 = 120
	priorityProbeMedia           int16 = 130
)

// ExistingAsset captures the persisted file metadata needed for O(1) skip
// comparison and move/rename relocation during incremental library rescans.
type ExistingAsset struct {
	ItemID        int64
	AssetID       int64
	VersionID     int64
	PartIndex     int
	SourceKey     string
	RelPath       string
	FileSize      int64
	MtimeNS       int64
	ETag          string
	MediaRevision int32
	JobsRevision  int32
	Fingerprint   string
	Status        string
	SidecarDigest string
}

// ScannedAsset holds a newly discovered or modified media file along with its
// parsed canonical identity, probed technical facts, and matched local sidecars.
type ScannedAsset struct {
	RelPath          string
	FileSize         int64
	MtimeNS          int64
	ETag             string
	Fingerprint      string
	Parsed           ParsedMedia
	Facts            probe.AssetFacts
	SidecarSubtitles []string
	SidecarMetadata  []string
	SidecarPosters   []string
	SidecarBackdrops []string
	SidecarDigest    string
	MediaRevision    int32
}

// IngestBatch carries a bounded batch of probed assets (and optional missing paths)
// to be committed in a single concurrent MVCC transaction.
type IngestBatch struct {
	Assets       []ScannedAsset
	MissingPaths []string
	// LibraryWasEmpty indicates that the caller verified via LibraryPresenceRepository
	// (without excluding status='missing' rows with empty fingerprints) that the
	// library had zero persisted media_assets rows before the scan started.
	// Only when true may PGRepository skip in-transaction FOR UPDATE binding lookups.
	LibraryWasEmpty bool
}

// UpsertedRecord reports the persisted database identifiers for an upserted asset.
type UpsertedRecord struct {
	ItemID        int64
	SeriesID      int64
	SeasonID      int64
	VersionID     int64
	AssetID       int64
	RelPath       string
	MediaRevision int32
	CanonicalKey  string
	EpisodeNumber int
}

// Repository defines the persistence boundary for fast read-only media ingest.
type Repository interface {
	PagedAssetRepository
	UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error)
	MarkMissing(ctx context.Context, libraryID int64, relPaths []string) (int, error)
}

// RelocateRequest describes an in-place path, mtime, validator, and source key
// update for an existing media asset whose partial content fingerprint matched
// a moved or renamed file.
type RelocateRequest struct {
	AssetID    int64
	NewRelPath string
	MtimeNS    int64
	ETag       string
	SourceKey  string
}

// RelocationRepository is an optional Repository extension that preserves
// media_assets primary keys (and attached subtitles, fonts, markers, and
// segment cache entries) when files are moved or renamed.
type RelocationRepository interface {
	RelocateAssets(ctx context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error)
}

// FingerprintSizeKey identifies a move/rename candidate by partial content
// fingerprint and exact file size.
type FingerprintSizeKey struct {
	Fingerprint string
	FileSize    int64
}

// ScopedAssetRepository resolves cross-directory move candidates in batches.
type ScopedAssetRepository interface {
	LoadRelocationCandidates(ctx context.Context, libraryID int64, keys []FingerprintSizeKey) ([]ExistingAsset, error)
}

// ExistingAssetPage holds one keyset-paginated slice of persisted assets ordered
// strictly by UTF-8 lexical rel_path (COLLATE "C").
type ExistingAssetPage struct {
	Assets     []ExistingAsset
	NextCursor string
	Done       bool
}

// PagedAssetRepository streams persisted library assets in bounded keyset pages
// ordered by rel_path COLLATE "C", eliminating full-library existing-asset maps
// on large library scans.
type PagedAssetRepository interface {
	LoadExistingAssetsPage(ctx context.Context, libraryID int64, prefix, afterRelPath string, limit int) (ExistingAssetPage, error)
}

// BatchPathAssetRepository is an optional Repository extension that fetches
// persisted assets for an arbitrary batch of discovered relative paths in one
// indexed query regardless of directory walk order.
type BatchPathAssetRepository interface {
	LoadExistingAssetsByPaths(ctx context.Context, libraryID int64, relPaths []string) (map[string]ExistingAsset, error)
}

// LibraryPresenceRepository is an optional Repository extension that checks
// whether a library contains any persisted media_assets row at all (including
// status='missing' rows with empty fingerprints) in one indexed probe.
type LibraryPresenceRepository interface {
	HasAnyAssets(ctx context.Context, libraryID int64) (bool, error)
}

// ActiveAssetRef carries the minimal identifier pair required for EOF absence
// diffing against the in-memory seen-ID bitmap.
type ActiveAssetRef struct {
	AssetID int64
	RelPath string
}

// ActiveAssetPage holds one keyset-paginated slice of active library assets.
type ActiveAssetPage struct {
	Assets     []ActiveAssetRef
	NextCursor string
	Done       bool
}

// ActiveAssetPageRepository is an optional Repository extension that streams
// only (id, rel_path) for active assets without joining media_versions during
// the EOF absence sweep.
type ActiveAssetPageRepository interface {
	LoadActiveAssetsPage(ctx context.Context, libraryID int64, afterRelPath string, limit int) (ActiveAssetPage, error)
}

// JobSyncAck records that all required background jobs for AssetID at
// MediaRevision have been durably registered.
type JobSyncAck struct {
	AssetID       int64
	MediaRevision int32
}

// JobSyncRepository is an optional Repository extension that records when
// derived jobs for an asset revision have been durably registered so ordinary
// rescans automatically recover missed jobs after non-transactional queue failures.
type JobSyncRepository interface {
	MarkJobsSynced(ctx context.Context, libraryID int64, acks []JobSyncAck) error
}

// AtomicJobRepository is an optional Repository extension that commits catalog
// upserts and derived job registration in one PostgreSQL transaction whenever
// queue implements jobs.TxBatchEnqueuer.
type AtomicJobRepository interface {
	UpsertBatchWithQueue(
		ctx context.Context,
		libraryID int64,
		batch IngestBatch,
		queue jobs.Queue,
		buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
	) ([]UpsertedRecord, int, error)
}

// SidecarDigestUpdate carries the new deterministic sidecar digest for an
// unchanged media asset whose sidecars were newly discovered or modified.
type SidecarDigestUpdate struct {
	AssetID       int64
	SidecarDigest string
}

// SidecarDigestRepository is an optional Repository extension that persists
// updated sidecar digests on media_assets so subsequent rescans with unchanged
// sidecars enqueue zero duplicate jobs.
type SidecarDigestRepository interface {
	UpdateSidecarDigests(ctx context.Context, libraryID int64, updates []SidecarDigestUpdate) error
}

// AtomicSidecarDigestRepository is an optional Repository extension that updates
// sidecar digests and enqueues sidecar jobs in the same PostgreSQL transaction.
type AtomicSidecarDigestRepository interface {
	UpdateSidecarDigestsWithQueue(
		ctx context.Context,
		libraryID int64,
		updates []SidecarDigestUpdate,
		queue jobs.Queue,
		reqs []jobs.EnqueueRequest,
	) (int, error)
}

// Prober extracts authoritative technical container, stream, and chapter facts
// for a media file via the resident Rust libavformat engine.
type Prober interface {
	Probe(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error)
}

// ScanStats summarizes one library scan pass.
type ScanStats struct {
	LibraryID           int64
	FilesVisited        int
	UnchangedSkipped    int
	Probed              int
	PendingProbe        int
	Upserted            int
	Relocated           int
	MarkedMissing       int
	Errors              int
	JobsEnqueued        int
	Partitions          int
	CompleteEnumeration bool
	ItemIDs             []int64
	Duration            time.Duration
}

// CatalogDeltaEvent is emitted via ScannerConfig.OnCatalogDelta when a scan
// modifies a library's catalog items or assets so local caches and search refresh.
type CatalogDeltaEvent struct {
	LibraryID     int64   `json:"library_id"`
	Upserted      int     `json:"upserted"`
	Relocated     int     `json:"relocated,omitempty"`
	MarkedMissing int     `json:"marked_missing"`
	ItemIDs       []int64 `json:"item_ids,omitempty"`
}

// MetadataImportPayload is the job payload enqueued for jobs.KindSidecarImport
// (local sidecar discovery/import) and jobs.KindMetadataScrape (pure online scrape).
type MetadataImportPayload struct {
	LibraryID         int64             `json:"library_id"`
	ItemID            int64             `json:"item_id,omitempty"`
	CanonicalKey      string            `json:"canonical_key"`
	Kind              string            `json:"kind"`
	RelPath           string            `json:"rel_path"`
	SidecarMetadata   []string          `json:"sidecar_metadata,omitempty"`
	SidecarPosters    []string          `json:"sidecar_posters,omitempty"`
	SidecarBackdrops  []string          `json:"sidecar_backdrops,omitempty"`
	SidecarHintsKnown bool              `json:"sidecar_hints_known,omitempty"`
	SidecarOnly       bool              `json:"sidecar_only,omitempty"`
	ExternalIDs       map[string]string `json:"external_ids,omitempty"`
	SeriesTitle       string            `json:"series_title,omitempty"`
	ReleaseYear       int               `json:"release_year,omitempty"`
	SeasonNumber      int               `json:"season_number,omitempty"`
	EpisodeNumber     int               `json:"episode_number,omitempty"`
}

// SubtitleExtractPayload is the job payload enqueued for jobs.KindSubtitleExtract.
type SubtitleExtractPayload struct {
	LibraryID             int64    `json:"library_id"`
	ItemID                int64    `json:"item_id,omitempty"`
	AssetID               int64    `json:"asset_id,omitempty"`
	RelPath               string   `json:"rel_path"`
	MediaRevision         int32    `json:"media_revision"`
	EmbeddedStreamIndices []int    `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string `json:"sidecar_subtitles,omitempty"`
}

// ProbeMediaPayload is the job payload enqueued for jobs.KindProbeMedia.
type ProbeMediaPayload struct {
	LibraryID     int64  `json:"library_id"`
	AssetID       int64  `json:"asset_id"`
	RelPath       string `json:"rel_path"`
	MediaRevision int32  `json:"media_revision"`
}

// ScannerConfig tunes worker concurrency, transaction batch size, and Walk pagination.
type ScannerConfig struct {
	Workers      int
	BatchSize    int
	WalkPageSize int
	// PartitionSize bounds how many media files are buffered per directory-grouped
	// reconciliation batch. Zero uses max(BatchSize*2, defaultScanPartitionSize).
	PartitionSize int
	// DBPageSize bounds how many media_assets rows are fetched per keyset page from
	// ActiveAssetPageRepository or PagedAssetRepository. Zero uses defaultScanDBPageSize (4096).
	DBPageSize int
	// WalkWorkers overrides per-library directory/stat concurrency when the backend
	// supports storage.DirStreamWalker or storage.FilteredStreamWalker. Zero preserves
	// the backend default.
	WalkWorkers int
	// MaxConcurrentLibraries bounds cross-library scan concurrency via an internal
	// I/O semaphore to avoid stat storms across multiple libraries sharing a NAS.
	// Zero uses defaultMaxConcurrentLibraries (2).
	MaxConcurrentLibraries int
	// MtimeTolerance allows unchanged-file skipping when |prev.MtimeNS - entry.MtimeNS|
	// is within this tolerance (e.g. SMB/CIFS or FAT mtime rounding) and FileSize matches.
	// Zero requires exact MtimeNS equality unless both entries supply matching ETags.
	MtimeTolerance time.Duration
	// SyncProbe forces inline Prober execution during Phase 1 scan instead of
	// deferring container probing to Phase 2 background jobs + on-demand playback.
	SyncProbe bool
	// OnCatalogDelta is invoked after a scan modifies catalog items or assets.
	OnCatalogDelta func(ctx context.Context, ev CatalogDeltaEvent)
	// OnJobsEnqueued is invoked after a scan enqueues background follow-up jobs.
	OnJobsEnqueued func()
}

// LibraryTarget describes one library root to scan read-only.
type LibraryTarget struct {
	LibraryID int64
	Kind      string
	Prefix    string // Optional sub-prefix; missing detection runs only on full walks (Prefix == "").
	Backend   storage.Backend
}

// DeltaTarget describes a trusted incremental change batch for one library
// (for example from a filesystem watcher, webhook, or external sync feed).
// ChangedPaths may contain media files, sidecar files, or directories;
// DeletedPaths may contain media files, sidecar files, or directories reported
// removed. Deleted paths are always verified absent via Backend.Stat before any
// asset is marked missing.
type DeltaTarget struct {
	LibraryID    int64
	Kind         string
	Backend      storage.Backend
	ChangedPaths []string
	DeletedPaths []string
}

// Scanner executes Phase 1 fast read-only library scans: paginated walk, O(1)
// unchanged skip, fast partial fingerprinting, batched MVCC upserts with
// probe_source='pending', non-destructive missing marking, async Phase 2
// probe/index/metadata job enqueueing, and catalog delta publication.
type Scanner struct {
	repo   Repository
	queue  jobs.Queue
	prober Prober
	cfg    ScannerConfig
	libSem chan struct{}
}

// NewScanner constructs a Scanner with normalized defaults (Workers=8, BatchSize=512).
func NewScanner(
	repo Repository,
	queue jobs.Queue,
	prober Prober,
	cfg ScannerConfig,
) *Scanner {
	if cfg.Workers <= 0 {
		cfg.Workers = defaultScanWorkers
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultScanBatchSize
	}
	if cfg.WalkPageSize <= 0 {
		cfg.WalkPageSize = storage.DefaultWalkPageSize
	}
	if cfg.PartitionSize <= 0 {
		cfg.PartitionSize = max(cfg.BatchSize*2, defaultScanPartitionSize)
	}
	if cfg.DBPageSize <= 0 {
		cfg.DBPageSize = defaultScanDBPageSize
	}
	if cfg.MaxConcurrentLibraries <= 0 {
		cfg.MaxConcurrentLibraries = defaultMaxConcurrentLibraries
	}
	if cfg.MtimeTolerance < 0 {
		cfg.MtimeTolerance = 0
	}
	return &Scanner{
		repo:   repo,
		queue:  queue,
		prober: prober,
		cfg:    cfg,
		libSem: make(chan struct{}, cfg.MaxConcurrentLibraries),
	}
}

// ScanLibraries scans multiple libraries concurrently up to MaxConcurrentLibraries,
// taking advantage of PostgreSQL 17 MVCC transactions while preventing cross-library
// stat storms against shared NAS mounts.
func (s *Scanner) ScanLibraries(ctx context.Context, targets []LibraryTarget) ([]ScanStats, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	results := make([]ScanStats, len(targets))
	errs := make([]error, len(targets))

	limit := s.cfg.MaxConcurrentLibraries
	if limit <= 0 {
		limit = defaultMaxConcurrentLibraries
	}
	workerCount := min(limit, len(targets))
	idxCh := make(chan int, len(targets))
	for i := range targets {
		idxCh <- i
	}
	close(idxCh)

	var wg sync.WaitGroup
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range idxCh {
				st, err := s.ScanLibrary(ctx, targets[idx])
				results[idx] = st
				errs[idx] = err
			}
		}()
	}
	wg.Wait()

	return results, errors.Join(errs...)
}

type probeTask struct {
	entry            storage.FileEntry
	relPath          string
	nextRevision     int32
	fingerprint      string
	existsAtPath     bool
	existing         ExistingAsset
	hasParsed        bool
	parsed           ParsedMedia // populated inline when pre-parsed for sidecar grouping
	sidecarSubtitles []string
	sidecarMetadata  []string
	sidecarPosters   []string
	sidecarBackdrops []string
	sidecarDigest    string
}

type touchedItemSet struct {
	ids      map[int64]struct{}
	overflow bool
}

func (t *touchedItemSet) add(id int64) {
	if id <= 0 || t.overflow {
		return
	}
	if _, ok := t.ids[id]; ok {
		return
	}
	if len(t.ids) >= maxTargetedDeltaItemIDs {
		t.overflow = true
		t.ids = nil
		return
	}
	if t.ids == nil {
		t.ids = make(map[int64]struct{}, 8)
	}
	t.ids[id] = struct{}{}
}

func sortProbeTasksIfNeeded(tasks []probeTask) {
	if len(tasks) <= 1 {
		return
	}
	for i := 1; i < len(tasks); i++ {
		if tasks[i].relPath < tasks[i-1].relPath {
			slices.SortFunc(tasks, func(a, b probeTask) int {
				return strings.Compare(a.relPath, b.relPath)
			})
			return
		}
	}
}

type probeResult struct {
	asset        ScannedAsset
	probed       bool
	pendingProbe bool
	err          error
}

type fpSizeKey struct {
	fingerprint string
	fileSize    int64
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func isAssetActive(status string) bool {
	return status == "" || status == "active"
}

// isRelevantScanFilename reports whether a base filename matches a supported
// media or local sidecar file so FilteredStreamWalker can skip Stat syscalls on
// unrelated files (e.g. .txt, .DS_Store, .pdf, .zip, Thumbs.db).
func isRelevantScanFilename(name string) bool {
	return IsVideoFile(name) || IsAudioFile(name) || IsSidecarFile(name)
}

func isWeakETag(etag string) bool {
	return strings.HasPrefix(etag, "W/") || strings.HasPrefix(etag, "w/")
}

func mtimeMatches(prevMtimeNS, entryMtimeNS int64, mtimeTolerance time.Duration) bool {
	if prevMtimeNS == entryMtimeNS {
		return true
	}
	if mtimeTolerance > 0 {
		var delta int64
		if entryMtimeNS >= prevMtimeNS {
			delta = entryMtimeNS - prevMtimeNS
		} else {
			delta = prevMtimeNS - entryMtimeNS
		}
		return delta >= 0 && delta <= mtimeTolerance.Nanoseconds()
	}
	return false
}

func isUnchangedMedia(prev ExistingAsset, entry storage.FileEntry, mtimeTolerance time.Duration) bool {
	if !isAssetActive(prev.Status) || prev.FileSize != entry.Size {
		return false
	}
	if prev.ETag != "" || entry.ETag != "" {
		if prev.ETag != entry.ETag {
			return false
		}
		if isWeakETag(prev.ETag) || isWeakETag(entry.ETag) {
			return mtimeMatches(prev.MtimeNS, entry.MtimeNS, mtimeTolerance)
		}
		return true
	}
	return mtimeMatches(prev.MtimeNS, entry.MtimeNS, mtimeTolerance)
}

func matchesRelPathPrefix(relPath, cleanPrefix string) bool {
	if cleanPrefix == "" {
		return true
	}
	return relPath == cleanPrefix || (len(relPath) > len(cleanPrefix) && strings.HasPrefix(relPath, cleanPrefix) && relPath[len(cleanPrefix)] == '/')
}

// canRelocateAsset guards fingerprint-based relocation against hijacking a
// provably different work (different catalog kind or conflicting explicit
// provider IDs).
func canRelocateAsset(libraryKind, oldRelPath, newRelPath string) bool {
	oldParsed := ParsePath(libraryKind, oldRelPath)
	newParsed := ParsePath(libraryKind, newRelPath)
	if normalizeCatalogKind(oldParsed.Kind) != normalizeCatalogKind(newParsed.Kind) {
		return false
	}
	return !externalIDsConflict(oldParsed.ExternalIDs, newParsed.ExternalIDs)
}

func isStorageNotFound(err error) bool {
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, os.ErrNotExist)
}

// ScanLibrary executes a complete (or prefix-scoped) read-only scan of target.
func (s *Scanner) ScanLibrary(ctx context.Context, target LibraryTarget) (stats ScanStats, err error) {
	start := time.Now()
	stats = ScanStats{LibraryID: target.LibraryID}
	defer func() {
		stats.Duration = time.Since(start)
	}()

	if s == nil || s.repo == nil {
		return stats, errors.New("ingest: scanner repository is nil")
	}
	if target.Backend == nil {
		return stats, errors.New("ingest: library storage backend is nil")
	}

	if s.libSem != nil {
		select {
		case s.libSem <- struct{}{}:
			defer func() { <-s.libSem }()
		case <-ctx.Done():
			return stats, ctx.Err()
		}
	}

	cleanPrefix := normalizeRelPath(target.Prefix)
	err = s.scanLibraryTree(ctx, target, cleanPrefix, &stats, nil, true)
	return stats, err
}

func (s *Scanner) finalizeScanStatsAndNotify(
	ctx context.Context,
	libraryID int64,
	stats *ScanStats,
	touchedItemIDs *touchedItemSet,
) {
	if touchedItemIDs != nil && !touchedItemIDs.overflow && len(touchedItemIDs.ids) > 0 {
		stats.ItemIDs = make([]int64, 0, len(touchedItemIDs.ids))
		for id := range touchedItemIDs.ids {
			stats.ItemIDs = append(stats.ItemIDs, id)
		}
		slices.Sort(stats.ItemIDs)
	}

	if stats.Upserted > 0 || stats.Relocated > 0 || stats.MarkedMissing > 0 {
		if s.cfg.OnCatalogDelta != nil {
			ev := CatalogDeltaEvent{
				LibraryID:     libraryID,
				Upserted:      stats.Upserted,
				Relocated:     stats.Relocated,
				MarkedMissing: stats.MarkedMissing,
			}
			if stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 {
				ev.ItemIDs = stats.ItemIDs
			}
			s.cfg.OnCatalogDelta(ctx, ev)
		}
	}
	if stats.JobsEnqueued > 0 && s.cfg.OnJobsEnqueued != nil {
		s.cfg.OnJobsEnqueued()
	}
}
