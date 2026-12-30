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
)

// ExistingAsset captures the persisted file metadata needed for O(1) skip
// comparison and move/rename relocation during incremental library rescans.
type ExistingAsset struct {
	ItemID              int64
	AssetID             int64
	VersionID           int64
	PartIndex           int
	SourceKey           string
	RelPath             string
	FileSize            int64
	MtimeNS             int64
	ETag                string
	MediaRevision       int32
	LocalIngestRevision int32
	Fingerprint         string
	Status              string
	ProbeSource         string
	SidecarDigest       string
}

// ScannedAsset holds a newly discovered or modified media file along with its
// parsed canonical identity, probed technical facts, and matched local sidecars.
type ScannedAsset struct {
	RelPath               string
	FileSize              int64
	MtimeNS               int64
	ETag                  string
	Fingerprint           string
	Parsed                ParsedMedia
	Facts                 probe.AssetFacts
	SidecarSubtitles      []string
	SidecarMetadata       []string
	SidecarPosters        []string
	SidecarBackdrops      []string
	SidecarStamps         map[string]SidecarFileStamp
	SeriesHasLocalSidecar bool
	SeasonHasLocalSidecar bool
	SkipMetaLocalIngest   bool
	SkipSubLocalIngest    bool
	SidecarDigest         string
	MediaRevision         int32
}

// IngestBatch carries a bounded batch of probed assets (and optional missing paths)
// to be committed in a single concurrent MVCC transaction.
type IngestBatch struct {
	Assets       []ScannedAsset
	MissingPaths []string
	// LibraryWasEmpty indicates that the caller verified via Repository.HasAnyAssets
	// (without excluding status='missing' rows with empty fingerprints) that the
	// library had zero persisted media_assets rows before the scan started.
	// Only when true may PGRepository skip in-transaction FOR UPDATE binding lookups.
	LibraryWasEmpty bool
	// DeferMetadataScrape marks newly inserted scrapable catalog_items with
	// metadata_scrape_pending = true so MetadataScrapeSweeper handles online
	// metadata scraping without inserting per-item KindMetadataScrape jobs.
	DeferMetadataScrape bool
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

// FingerprintSizeKey identifies a move/rename candidate by partial content
// fingerprint and exact file size.
type FingerprintSizeKey struct {
	Fingerprint string
	FileSize    int64
}

// ExistingAssetPage holds one keyset-paginated slice of persisted assets ordered
// strictly by UTF-8 lexical rel_path (COLLATE "C").
type ExistingAssetPage struct {
	Assets     []ExistingAsset
	NextCursor string
	Done       bool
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

// SidecarDigestUpdate carries the new deterministic sidecar digest for an
// unchanged media asset whose sidecars were newly discovered or modified.
type SidecarDigestUpdate struct {
	AssetID       int64
	SidecarDigest string
}

// TouchRequest describes an in-place mtime/ETag/status refresh for an existing
// probed asset whose path, file_size, and partial content fingerprint all match.
type TouchRequest struct {
	AssetID int64
	MtimeNS int64
	ETag    string
}

// AssetToucher is an optional Repository extension implemented by PGRepository
// to refresh mtime/ETag/status in-place without wiping probe facts, streams,
// markers, or bumping media_revision. Returned UpsertedRecords correspond to
// assets whose status transitioned from non-active (e.g. missing) to active.
type AssetToucher interface {
	TouchAssets(ctx context.Context, libraryID int64, touches []TouchRequest) ([]UpsertedRecord, error)
}

// ActiveAssetCounter is an optional Repository extension implemented by
// PGRepository so full-scan EOF absence sweeps can short-circuit in a single
// index-only COUNT(*) when every active asset in the library was observed.
type ActiveAssetCounter interface {
	CountActiveAssets(ctx context.Context, libraryID int64) (int64, error)
}

// AssetPrimaryItemResolver is an optional Repository extension implemented by
// PGRepository to lazily resolve primary catalog_items.id only for unchanged
// assets whose sidecar digest actually changed.
type AssetPrimaryItemResolver interface {
	ResolveAssetPrimaryItemIDs(ctx context.Context, assetIDs []int64) (map[int64]int64, error)
}

// ContainerSidecarDigestStore is an optional Repository extension implemented by
// PGRepository to persist and diff catalog_items.sidecar_digest for Series and
// Season containers, skipping redundant KindSidecarImport jobs when new episodes
// arrive under unchanged show/season sidecars.
type ContainerSidecarDigestStore interface {
	FilterAndUpdateContainerSidecarDigests(ctx context.Context, libraryID int64, digestsByCanonicalKey map[string]string) (map[string]bool, error)
}

type containerDigestTxHookKey struct{}

// containerDigestTxHook lets Scanner run container sidecar_digest filtering
// inside Repository.UpsertBatchWithQueue's active transaction without adding
// a parallel unexported method that would bypass wrapper overrides.
type containerDigestTxHook struct {
	filter func(digests map[string]string) (map[string]bool, error)
	err    error
}

// Repository defines the cohesive persistence boundary for fast read-only media
// ingest, keyset enumeration, relocation, transactional job enqueueing, and
// deterministic sidecar digest tracking.
type Repository interface {
	HasAnyAssets(ctx context.Context, libraryID int64) (bool, error)
	LoadExistingAssetsPage(ctx context.Context, libraryID int64, prefix, afterRelPath string, limit int) (ExistingAssetPage, error)
	LoadExistingAssetsByPaths(ctx context.Context, libraryID int64, relPaths []string) (map[string]ExistingAsset, error)
	LoadActiveAssetsPage(ctx context.Context, libraryID int64, afterRelPath string, limit int) (ActiveAssetPage, error)
	LoadRelocationCandidates(ctx context.Context, libraryID int64, keys []FingerprintSizeKey) ([]ExistingAsset, error)
	RelocateAssets(ctx context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error)
	UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error)
	UpsertBatchWithQueue(
		ctx context.Context,
		libraryID int64,
		batch IngestBatch,
		queue jobs.Queue,
		buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
	) ([]UpsertedRecord, int, error)
	MarkMissing(ctx context.Context, libraryID int64, relPaths []string) (int, error)
	UpdateSidecarDigests(ctx context.Context, libraryID int64, updates []SidecarDigestUpdate) error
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
	AssetIDs            []int64
	StagePreviews       []DiscoveredStagePreview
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
	AssetIDs      []int64 `json:"asset_ids,omitempty"`
}

// SidecarFileStamp captures the scanner-observed size and mtime of a sidecar
// file so downstream workers can safely reuse cached NFO parses, artwork blob
// keys, and unchanged sibling subtitle blobs without re-reading cold storage.
type SidecarFileStamp struct {
	Size    int64 `json:"size"`
	MtimeNS int64 `json:"mtime_ns"`
}

// MetadataImportPayload is the job payload enqueued for jobs.KindSidecarImport
// (local sidecar discovery/import) and jobs.KindMetadataScrape (pure online scrape).
type MetadataImportPayload struct {
	LibraryID         int64                       `json:"library_id"`
	ItemID            int64                       `json:"item_id,omitempty"`
	CanonicalKey      string                      `json:"canonical_key"`
	Kind              string                      `json:"kind"`
	RelPath           string                      `json:"rel_path"`
	SidecarMetadata   []string                    `json:"sidecar_metadata,omitempty"`
	SidecarPosters    []string                    `json:"sidecar_posters,omitempty"`
	SidecarBackdrops  []string                    `json:"sidecar_backdrops,omitempty"`
	SidecarStamps     map[string]SidecarFileStamp `json:"sidecar_stamps,omitempty"`
	SidecarHintsKnown bool                        `json:"sidecar_hints_known,omitempty"`
	SidecarOnly       bool                        `json:"sidecar_only,omitempty"`
	ExternalIDs       map[string]string           `json:"external_ids,omitempty"`
	SeriesTitle       string                      `json:"series_title,omitempty"`
	ReleaseYear       int                         `json:"release_year,omitempty"`
	SeasonNumber      int                         `json:"season_number,omitempty"`
	EpisodeNumber     int                         `json:"episode_number,omitempty"`
}

// SubtitleExtractPayload is the job payload enqueued for jobs.KindSubtitleExtract.
// A nil SidecarSubtitles list leaves sidecars alone; an empty list removes them.
// SubtitleDigest binds the replacement to the discovered subtitle set.
type SubtitleExtractPayload struct {
	LibraryID             int64                       `json:"library_id"`
	ItemID                int64                       `json:"item_id,omitempty"`
	AssetID               int64                       `json:"asset_id,omitempty"`
	RelPath               string                      `json:"rel_path"`
	MediaRevision         int32                       `json:"media_revision"`
	EmbeddedStreamIndices []int                       `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string                    `json:"sidecar_subtitles"`
	SidecarStamps         map[string]SidecarFileStamp `json:"sidecar_stamps,omitempty"`
	SubtitleDigest        string                      `json:"subtitle_digest,omitempty"`
	// SkipExistingLookup is an internal-only optimization hint set when a brand-new
	// media_revision == 1 asset was just probed for the first time and cannot have
	// any previously persisted sidecar subtitle blobs in PostgreSQL.
	SkipExistingLookup bool `json:"-"`
}

// ProbeMediaPayload is the job payload enqueued for jobs.KindProbeMedia.
type ProbeMediaPayload struct {
	LibraryID     int64  `json:"library_id"`
	AssetID       int64  `json:"asset_id"`
	RelPath       string `json:"rel_path"`
	MediaRevision int32  `json:"media_revision"`
}

// AssetLocalIngestHints stores optional walk-discovered sidecar and embedded
// subtitle hints persisted on media_assets.local_ingest_hints (JSONB, NULL for
// pure media assets) and consumed by AssetLocalIngestSweeper.
type AssetLocalIngestHints struct {
	EmbeddedStreamIndices []int                       `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string                    `json:"sidecar_subtitles,omitempty"`
	SidecarStamps         map[string]SidecarFileStamp `json:"sidecar_stamps,omitempty"`
	SubtitleDigest        string                      `json:"subtitle_digest,omitempty"`
	SidecarItems          []MetadataImportPayload     `json:"sidecar_items,omitempty"`
}

// IsEmpty reports whether h carries no sidecar or embedded subtitle hints.
func (h AssetLocalIngestHints) IsEmpty() bool {
	return len(h.EmbeddedStreamIndices) == 0 &&
		len(h.SidecarSubtitles) == 0 &&
		h.SubtitleDigest == "" &&
		len(h.SidecarItems) == 0
}

// AssetLocalIngestPayload is the coalesced local-disk ingest payload processed
// by AssetLocalIngestSweeper. It executes container probing, embedded + sidecar
// subtitle/font extraction, chapter/marker detection, and local sidecar NFO and
// artwork import within a single disk wake-up window.
type AssetLocalIngestPayload struct {
	LibraryID             int64                       `json:"library_id"`
	AssetID               int64                       `json:"asset_id"`
	ItemID                int64                       `json:"item_id,omitempty"`
	RelPath               string                      `json:"rel_path"`
	FileSize              int64                       `json:"file_size,omitempty"`
	MtimeNS               int64                       `json:"mtime_ns,omitempty"`
	MediaRevision         int32                       `json:"media_revision"`
	ProbeSource           string                      `json:"probe_source,omitempty"`
	NeedsProbe            bool                        `json:"needs_probe,omitempty"`
	EmbeddedStreamIndices []int                       `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string                    `json:"sidecar_subtitles"`
	SidecarStamps         map[string]SidecarFileStamp `json:"sidecar_stamps,omitempty"`
	SubtitleDigest        string                      `json:"subtitle_digest,omitempty"`
	SidecarItems          []MetadataImportPayload     `json:"sidecar_items,omitempty"`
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
	// Repository. Zero uses defaultScanDBPageSize (4096).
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
	// deferring container probing to AssetLocalIngestSweeper + on-demand playback.
	SyncProbe bool
	// DeferMetadataScrapeToSweeper skips inserting per-item KindMetadataScrape rows
	// into the durable jobs table, instead flagging newly inserted catalog_items with
	// metadata_scrape_pending = true for MetadataScrapeSweeper.
	DeferMetadataScrapeToSweeper bool
	// HeadCache optionally retains each newly fingerprinted file's 64 KiB head
	// window so Phase 2 probing can reuse it without re-reading the first 64 KiB.
	HeadCache *storage.HeadWindowCache
	// OnCatalogDelta is invoked after a scan modifies catalog items or assets.
	OnCatalogDelta func(ctx context.Context, ev CatalogDeltaEvent)
	// OnJobsEnqueued is invoked after a scan enqueues background follow-up jobs.
	OnJobsEnqueued func()
	// OnLocalIngestPending is invoked after a scan commits media_assets that may
	// need background local ingest sweeping.
	OnLocalIngestPending func()
	// OnMetadataScrapePending is invoked after a scan commits catalog_items that
	// may need background metadata scraping.
	OnMetadataScrapePending func()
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
	entry                 storage.FileEntry
	relPath               string
	nextRevision          int32
	fingerprint           string
	headWindow            []byte
	existsAtPath          bool
	existing              ExistingAsset
	hasParsed             bool
	parsed                ParsedMedia // populated inline when pre-parsed for sidecar grouping
	sidecarSubtitles      []string
	sidecarMetadata       []string
	sidecarPosters        []string
	sidecarBackdrops      []string
	sidecarStamps         map[string]SidecarFileStamp
	seriesHasLocalSidecar bool
	seasonHasLocalSidecar bool
	skipMetaLocalIngest   bool
	skipSubLocalIngest    bool
	sidecarDigest         string
}

type touchedItemSet struct {
	ids           map[int64]struct{}
	overflow      bool
	assetIDs      map[int64]struct{}
	assetOverflow bool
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

func (t *touchedItemSet) addAsset(id int64) {
	if id <= 0 || t.assetOverflow {
		return
	}
	if _, ok := t.assetIDs[id]; ok {
		return
	}
	if len(t.assetIDs) >= maxTargetedDeltaItemIDs {
		t.assetOverflow = true
		t.assetIDs = nil
		return
	}
	if t.assetIDs == nil {
		t.assetIDs = make(map[int64]struct{}, 8)
	}
	t.assetIDs[id] = struct{}{}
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
	if touchedItemIDs != nil && !touchedItemIDs.assetOverflow && len(touchedItemIDs.assetIDs) > 0 {
		stats.AssetIDs = make([]int64, 0, len(touchedItemIDs.assetIDs))
		for id := range touchedItemIDs.assetIDs {
			stats.AssetIDs = append(stats.AssetIDs, id)
		}
		slices.Sort(stats.AssetIDs)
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
			if stats.MarkedMissing == 0 && len(stats.AssetIDs) > 0 {
				ev.AssetIDs = stats.AssetIDs
			}
			s.cfg.OnCatalogDelta(ctx, ev)
		}
	}
	if stats.JobsEnqueued > 0 && s.cfg.OnJobsEnqueued != nil {
		s.cfg.OnJobsEnqueued()
	}
	if stats.Upserted > 0 && s.cfg.OnLocalIngestPending != nil {
		s.cfg.OnLocalIngestPending()
	}
	if stats.Upserted > 0 && s.cfg.OnMetadataScrapePending != nil {
		s.cfg.OnMetadataScrapePending()
	}
}
