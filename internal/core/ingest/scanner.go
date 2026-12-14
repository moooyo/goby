package ingest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultScanWorkers            = 8
	defaultScanBatchSize          = 512
	defaultMaxConcurrentLibraries = 2

	maxTargetedDeltaItemIDs = 32

	prioritySeriesMetadataImport int16 = 70
	prioritySeasonMetadataImport int16 = 75
	priorityMetadataImport       int16 = 80
	prioritySubtitleExtract      int16 = 120
	priorityBuildMediaIndex      int16 = 130
)

// ExistingAsset captures the persisted file metadata needed for O(1) skip
// comparison and move/rename relocation during incremental library rescans.
type ExistingAsset struct {
	ItemID        int64
	AssetID       int64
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
	LoadExistingAssets(ctx context.Context, libraryID int64) (map[string]ExistingAsset, error)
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

// ScopedAssetRepository is an optional Repository extension that bounds prefix
// scan state to the requested storage prefix and resolves cross-directory
// move/rename candidates in bounded batches without loading the full library.
type ScopedAssetRepository interface {
	LoadExistingAssetsByPrefix(ctx context.Context, libraryID int64, prefix string) (map[string]ExistingAsset, error)
	LoadRelocationCandidates(ctx context.Context, libraryID int64, keys []FingerprintSizeKey) ([]ExistingAsset, error)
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
	LibraryID        int64
	FilesVisited     int
	UnchangedSkipped int
	Probed           int
	PendingProbe     int
	Upserted         int
	Relocated        int
	MarkedMissing    int
	Errors           int
	JobsEnqueued     int
	ItemIDs          []int64
	Duration         time.Duration
}

// CatalogDeltaEvent is published on bus.TopicCatalogWakeup when a scan modifies
// a library's catalog items or assets so CQRS shards refresh incrementally.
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
	RequiredAttachments   []string `json:"required_attachments,omitempty"`
	RestoreRequired       bool     `json:"restore_required,omitempty"`
	LibraryID             int64    `json:"library_id"`
	ItemID                int64    `json:"item_id,omitempty"`
	AssetID               int64    `json:"asset_id,omitempty"`
	RelPath               string   `json:"rel_path"`
	MediaRevision         int32    `json:"media_revision"`
	EmbeddedStreamIndices []int    `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string `json:"sidecar_subtitles,omitempty"`
}

// BuildMediaIndexPayload is the job payload enqueued for jobs.KindBuildMediaIndex.
type BuildMediaIndexPayload struct {
	RestoreRequired bool   `json:"restore_required,omitempty"`
	LibraryID       int64  `json:"library_id"`
	AssetID         int64  `json:"asset_id"`
	RelPath         string `json:"rel_path"`
	MediaRevision   int32  `json:"media_revision"`
}

// ScannerConfig tunes worker concurrency, transaction batch size, and Walk pagination.
type ScannerConfig struct {
	Workers      int
	BatchSize    int
	WalkPageSize int
	// WalkWorkers overrides per-library directory/stat concurrency when the backend
	// supports storage.FilteredStreamWalker. Zero preserves the backend default.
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
}

// LibraryTarget describes one library root to scan read-only.
type LibraryTarget struct {
	LibraryID int64
	Kind      string
	Prefix    string // Optional sub-prefix; missing detection runs only on full walks (Prefix == "").
	Backend   storage.Backend
}

// Scanner executes Phase 1 fast read-only library scans: paginated walk, O(1)
// unchanged skip, fast partial fingerprinting, batched MVCC upserts with
// probe_source='pending', non-destructive missing marking, async Phase 2
// probe/index/metadata job enqueueing, and catalog delta publication.
type Scanner struct {
	repo     Repository
	queue    jobs.Queue
	eventBus bus.Bus
	prober   Prober
	cfg      ScannerConfig
	libSem   chan struct{}
}

// NewScanner constructs a Scanner with normalized defaults (Workers=8, BatchSize=512).
func NewScanner(
	repo Repository,
	queue jobs.Queue,
	eventBus bus.Bus,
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
	if cfg.MaxConcurrentLibraries <= 0 {
		cfg.MaxConcurrentLibraries = defaultMaxConcurrentLibraries
	}
	if cfg.MtimeTolerance < 0 {
		cfg.MtimeTolerance = 0
	}
	return &Scanner{
		repo:     repo,
		queue:    queue,
		eventBus: eventBus,
		prober:   prober,
		cfg:      cfg,
		libSem:   make(chan struct{}, cfg.MaxConcurrentLibraries),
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
	parsed           *ParsedMedia // only for tasks already parsed to group sidecars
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
			sort.Slice(tasks, func(a, b int) bool {
				return tasks[a].relPath < tasks[b].relPath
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
func (s *Scanner) ScanLibrary(ctx context.Context, target LibraryTarget) (ScanStats, error) {
	start := time.Now()
	stats := ScanStats{LibraryID: target.LibraryID}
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
	scopedRepo, isScopedRepo := s.repo.(ScopedAssetRepository)
	_, tracksJobs := s.repo.(JobSyncRepository)

	var (
		existing map[string]ExistingAsset
		err      error
	)
	if cleanPrefix != "" && isScopedRepo {
		existing, err = scopedRepo.LoadExistingAssetsByPrefix(ctx, target.LibraryID, cleanPrefix)
	} else {
		existing, err = s.repo.LoadExistingAssets(ctx, target.LibraryID)
	}
	if err != nil {
		return stats, fmt.Errorf("ingest: load existing assets for library %d: %w", target.LibraryID, err)
	}

	seenMedia := make(map[string]struct{}, len(existing))
	changedTasks := make([]probeTask, 0)
	var unchangedMedia []string
	if s.queue != nil && len(existing) > 0 {
		unchangedMedia = make([]string, 0, len(existing))
	}
	sidecars := newSidecarIndex()

	visitEntry := func(entry storage.FileEntry) error {
		if entry.IsDir {
			return nil
		}
		stats.FilesVisited++
		rel := normalizeRelPath(entry.RelPath)
		if rel == "" {
			return nil
		}

		switch {
		case IsMediaFile(rel):
			seenMedia[rel] = struct{}{}
			if prev, ok := existing[rel]; ok && isUnchangedMedia(prev, entry, s.cfg.MtimeTolerance) {
				needsJobRecovery := s.queue != nil && tracksJobs && prev.JobsRevision < prev.MediaRevision
				if !needsJobRecovery {
					stats.UnchangedSkipped++
					if s.queue != nil {
						unchangedMedia = append(unchangedMedia, rel)
					}
					return nil
				}
				nextRev := prev.MediaRevision + 1
				if nextRev < 1 {
					nextRev = 1
				}
				changedTasks = append(changedTasks, probeTask{
					entry:        entry,
					relPath:      rel,
					nextRevision: nextRev,
					fingerprint:  prev.Fingerprint,
				})
				return nil
			}
			nextRev := int32(1)
			if prev, ok := existing[rel]; ok && prev.MediaRevision >= 1 {
				nextRev = prev.MediaRevision + 1
			}
			changedTasks = append(changedTasks, probeTask{
				entry:        entry,
				relPath:      rel,
				nextRevision: nextRev,
			})

		case IsSubtitleSidecar(rel):
			sidecars.addSubtitle(rel, entry.Size, entry.MtimeNS)

		case IsMetadataSidecar(rel):
			sidecars.addMetadata(rel, entry.Size, entry.MtimeNS)

		case IsArtworkSidecar(rel):
			sidecars.addArtwork(rel, entry.Size, entry.MtimeNS)
		}
		return nil
	}

	// Phase 1: Prefer FilteredStreamWalker (pre-stat extension filter + bounded workers),
	// then StreamWalker, falling back to paginated cursor Walk.
	if fsw, ok := target.Backend.(storage.FilteredStreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		walkOpts := storage.WalkOptions{
			NameFilter: isRelevantScanFilename,
			Workers:    s.cfg.WalkWorkers,
		}
		if err := fsw.WalkStreamFiltered(ctx, target.Prefix, walkOpts, visitEntry); err != nil {
			return stats, fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
	} else if sw, ok := target.Backend.(storage.StreamWalker); ok {
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		if err := sw.WalkStream(ctx, target.Prefix, visitEntry); err != nil {
			return stats, fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
		}
	} else {
		cursor := ""
		for {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			page, err := target.Backend.Walk(ctx, target.Prefix, cursor, s.cfg.WalkPageSize)
			if err != nil {
				return stats, fmt.Errorf("ingest: walk library %d: %w", target.LibraryID, err)
			}

			for _, entry := range page.Entries {
				_ = visitEntry(entry)
			}

			if page.Done || page.NextCursor == "" {
				break
			}
			cursor = page.NextCursor
		}
	}

	sidecars.finalize()
	sortProbeTasksIfNeeded(changedTasks)

	var touchedItemIDs touchedItemSet
	relocatedOldPaths := make(map[string]struct{})

	// Phase 1.5: Parallel fingerprint-based move/rename relocation (preserves asset_id,
	// extracted subtitles, ASS fonts, markers, manual split/merge curation, and segcache).
	// On prefix-scoped scans, unresolved new files are fingerprinted and matched in one
	// bounded cross-directory lookup without loading the full library into heap.
	if relocRepo, ok := s.repo.(RelocationRepository); ok && len(changedTasks) > 0 {
		missingBySize := make(map[int64]int)
		missingByFPSize := make(map[fpSizeKey][]ExistingAsset)
		for relPath, ex := range existing {
			if ex.Fingerprint == "" {
				continue
			}
			if _, seen := seenMedia[relPath]; seen {
				continue
			}
			key := fpSizeKey{fingerprint: ex.Fingerprint, fileSize: ex.FileSize}
			missingByFPSize[key] = append(missingByFPSize[key], ex)
			missingBySize[ex.FileSize]++
		}

		needsCrossDirLookup := cleanPrefix != "" && isScopedRepo
		candTaskIndices := make([]int, 0)
		for i, task := range changedTasks {
			if _, exists := existing[task.relPath]; exists {
				continue
			}
			if needsCrossDirLookup || missingBySize[task.entry.Size] > 0 {
				candTaskIndices = append(candTaskIndices, i)
			}
		}

		if len(candTaskIndices) > 0 {
			type fpOutcome struct {
				fp   string
				size int64
				err  error
			}
			outcomes := make([]fpOutcome, len(candTaskIndices))
			workerCount := min(s.cfg.Workers, len(candTaskIndices))
			if workerCount < 1 {
				workerCount = 1
			}
			jobCh := make(chan int, len(candTaskIndices))
			for pos := range candTaskIndices {
				jobCh <- pos
			}
			close(jobCh)

			var fpWG sync.WaitGroup
			for w := 0; w < workerCount; w++ {
				fpWG.Add(1)
				go func() {
					defer fpWG.Done()
					for pos := range jobCh {
						if err := ctx.Err(); err != nil {
							outcomes[pos] = fpOutcome{err: err}
							continue
						}
						task := changedTasks[candTaskIndices[pos]]
						ra, size, openErr := target.Backend.OpenReaderAt(ctx, task.relPath)
						if openErr != nil {
							outcomes[pos] = fpOutcome{err: fmt.Errorf("ingest: open %s: %w", task.relPath, openErr)}
							continue
						}
						fp, fpErr := ComputeFingerprint(ra, size)
						_ = ra.Close()
						if fpErr != nil {
							outcomes[pos] = fpOutcome{err: fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)}
							continue
						}
						outcomes[pos] = fpOutcome{fp: fp, size: size}
					}
				}()
			}
			fpWG.Wait()

			if err := ctx.Err(); err != nil {
				return stats, err
			}

			if needsCrossDirLookup {
				seenKeys := make(map[fpSizeKey]struct{}, len(candTaskIndices))
				lookupKeys := make([]FingerprintSizeKey, 0, len(candTaskIndices))
				for pos, taskIdx := range candTaskIndices {
					out := outcomes[pos]
					if out.err != nil || out.fp == "" || out.size != changedTasks[taskIdx].entry.Size {
						continue
					}
					k := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
					if _, dup := seenKeys[k]; dup {
						continue
					}
					seenKeys[k] = struct{}{}
					lookupKeys = append(lookupKeys, FingerprintSizeKey{
						Fingerprint: out.fp,
						FileSize:    out.size,
					})
				}
				if len(lookupKeys) > 0 {
					extraCands, err := scopedRepo.LoadRelocationCandidates(ctx, target.LibraryID, lookupKeys)
					if err != nil {
						return stats, fmt.Errorf("ingest: load relocation candidates for library %d: %w", target.LibraryID, err)
					}
					for _, cand := range extraCands {
						if cand.Fingerprint == "" {
							continue
						}
						if _, seen := seenMedia[cand.RelPath]; seen {
							continue
						}
						if _, inLocal := existing[cand.RelPath]; inLocal {
							continue
						}
						k := fpSizeKey{fingerprint: cand.Fingerprint, fileSize: cand.FileSize}
						missingByFPSize[k] = append(missingByFPSize[k], cand)
						missingBySize[cand.FileSize]++
					}
				}
			}

			for key, cands := range missingByFPSize {
				if len(cands) > 1 {
					sort.Slice(cands, func(i, j int) bool {
						iMissing := cands[i].Status == "missing"
						jMissing := cands[j].Status == "missing"
						if iMissing != jMissing {
							return iMissing
						}
						if cands[i].AssetID != cands[j].AssetID {
							return cands[i].AssetID < cands[j].AssetID
						}
						return cands[i].RelPath < cands[j].RelPath
					})
					missingByFPSize[key] = cands
				}
			}

			candPosByTask := make(map[int]int, len(candTaskIndices))
			for pos, taskIdx := range candTaskIndices {
				candPosByTask[taskIdx] = pos
			}

			var relocations []RelocateRequest
			remainingTasks := changedTasks[:0]
			for idx, task := range changedTasks {
				if pos, isCand := candPosByTask[idx]; isCand {
					out := outcomes[pos]
					if out.err != nil {
						if isContextError(out.err) {
							return stats, out.err
						}
						stats.Errors++
						continue
					}
					if out.size == task.entry.Size {
						key := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
						cands := missingByFPSize[key]
						matchedIdx := -1
						for ci, cand := range cands {
							if !canRelocateAsset(target.Kind, cand.RelPath, task.relPath) {
								continue
							}
							if cand.Status != "missing" && cleanPrefix != "" && !matchesRelPathPrefix(cand.RelPath, cleanPrefix) {
								_, statErr := target.Backend.Stat(ctx, cand.RelPath)
								if statErr == nil {
									// Source path still exists on storage; treat as copy, not move.
									continue
								}
								if isContextError(statErr) {
									return stats, statErr
								}
								if !isStorageNotFound(statErr) {
									// Cannot prove source disappeared (e.g. transient storage error).
									continue
								}
							}
							matchedIdx = ci
							break
						}
						if matchedIdx >= 0 {
							cand := cands[matchedIdx]
							missingByFPSize[key] = append(cands[:matchedIdx], cands[matchedIdx+1:]...)
							missingBySize[out.size]--
							relocatedOldPaths[cand.RelPath] = struct{}{}
							taskParsed := ParsePath(target.Kind, task.relPath)
							relocations = append(relocations, RelocateRequest{
								AssetID:    cand.AssetID,
								NewRelPath: task.relPath,
								MtimeNS:    task.entry.MtimeNS,
								ETag:       task.entry.ETag,
								SourceKey:  taskParsed.CanonicalKey,
							})
							continue
						}
					}
					task.fingerprint = out.fp
				}
				remainingTasks = append(remainingTasks, task)
			}
			clear(changedTasks[len(remainingTasks):])
			changedTasks = remainingTasks

			if len(relocations) > 0 {
				relocRecords, err := relocRepo.RelocateAssets(ctx, target.LibraryID, relocations)
				if err != nil {
					return stats, fmt.Errorf("ingest: relocate assets for library %d: %w", target.LibraryID, err)
				}
				stats.Relocated += len(relocRecords)
				for _, rec := range relocRecords {
					touchedItemIDs.add(rec.ItemID)
				}
			}
		}
	}

	// Attach matching local sidecar subtitles, metadata, artwork hints, and
	// deterministic sidecar digest to each changed media file. Track which
	// canonical works have local sidecars across all versions/parts so multi-version
	// works never enqueue both sidecar_import and metadata_scrape.
	workHasSidecar := make(map[string]bool)
	if !sidecars.isEmpty() && len(changedTasks) > 0 {
		attachRange := func(start, end int, localHasSidecar map[string]bool) {
			sc := newSidecarScratch()
			for i := start; i < end; i++ {
				if ctx.Err() != nil {
					return
				}
				var subDigest, metaDigest string
				changedTasks[i].sidecarSubtitles, _, subDigest = sidecars.matchSubtitlesWithScratch(changedTasks[i].relPath, sc)
				changedTasks[i].sidecarMetadata, changedTasks[i].sidecarPosters, changedTasks[i].sidecarBackdrops, _, metaDigest = sidecars.matchMediaSidecarsWithScratch(changedTasks[i].relPath, sc)
				changedTasks[i].sidecarDigest = formatCombinedSidecarDigest(metaDigest, subDigest)
				if len(changedTasks[i].sidecarMetadata) > 0 || len(changedTasks[i].sidecarPosters) > 0 || len(changedTasks[i].sidecarBackdrops) > 0 {
					parsed := ParsePath(target.Kind, changedTasks[i].relPath)
					changedTasks[i].parsed = &parsed
					localHasSidecar[parsed.CanonicalKey] = true
				}
			}
		}
		if len(changedTasks) >= 256 && s.cfg.Workers > 1 {
			workerCount := min(s.cfg.Workers, (len(changedTasks)+127)/128)
			localMaps := make([]map[string]bool, workerCount)
			chunkSize := (len(changedTasks) + workerCount - 1) / workerCount
			var attWG sync.WaitGroup
			for w := 0; w < workerCount; w++ {
				start := w * chunkSize
				if start >= len(changedTasks) {
					break
				}
				end := min(start+chunkSize, len(changedTasks))
				localMaps[w] = make(map[string]bool)
				attWG.Add(1)
				go func(st, en int, m map[string]bool) {
					defer attWG.Done()
					attachRange(st, en, m)
				}(start, end, localMaps[w])
			}
			attWG.Wait()
			for _, m := range localMaps {
				for k := range m {
					workHasSidecar[k] = true
				}
			}
		} else {
			attachRange(0, len(changedTasks), workHasSidecar)
		}
	}

	// Phase 2: Bounded worker pool probing (pure-Go probe first, optional fallback)
	// and batched MVCC upserts with single-file error tolerance.
	enqueuedParents := make(map[string]struct{})
	if len(changedTasks) > 0 {
		if err := s.probeAndUpsert(ctx, target, changedTasks, sidecars, enqueuedParents, workHasSidecar, &stats, &touchedItemIDs); err != nil {
			return stats, err
		}
	}

	// Phase 2.5: Sidecar change detection for unchanged media files.
	// Compare the deterministic digest over discovered sidecar (rel_path, size, mtime_ns)
	// tuples against the persisted media_assets.sidecar_digest so modified/added sidecars
	// enqueue MetadataImport / SubtitleExtract once and subsequent scans with unchanged
	// sidecars enqueue zero duplicate jobs.
	if s.queue != nil && len(unchangedMedia) > 0 {
		var sidecarJobs []jobs.EnqueueRequest
		var digestUpdates []SidecarDigestUpdate
		var sc *sidecarScratch
		if !sidecars.isEmpty() {
			sc = newSidecarScratch()
		}
		for _, rel := range unchangedMedia {
			if err := ctx.Err(); err != nil {
				return stats, err
			}
			prev := existing[rel]
			if prev.ItemID <= 0 {
				continue
			}
			// A single-file prefix scan does not list sibling sidecars in path.Dir(rel);
			// never overwrite the persisted sidecar_digest from an incomplete directory listing.
			if cleanPrefix != "" && cleanPrefix == rel {
				continue
			}
			if sidecars.isEmpty() {
				if prev.SidecarDigest == "" {
					continue
				}
				if prev.AssetID > 0 {
					digestUpdates = append(digestUpdates, SidecarDigestUpdate{
						AssetID:       prev.AssetID,
						SidecarDigest: "",
					})
				}
				continue
			}
			if sidecars.combinedDigestMatches(rel, prev.SidecarDigest, sc) {
				continue
			}
			metaPaths, posterPaths, backdropPaths, maxMetaMtime, metaDigest := sidecars.matchMediaSidecarsWithScratch(rel, sc)
			subPaths, maxSubMtime, subDigest := sidecars.matchSubtitlesWithScratch(rel, sc)
			currentDigest := formatCombinedSidecarDigest(metaDigest, subDigest)
			if currentDigest == prev.SidecarDigest {
				continue
			}

			prevMetaDigest, prevSubDigest, hasPrevDigest := parseCombinedSidecarDigest(prev.SidecarDigest)
			metaChanged := (hasPrevDigest && metaDigest != prevMetaDigest) || (!hasPrevDigest && maxMetaMtime > prev.MtimeNS)
			if metaChanged && (len(metaPaths) > 0 || len(posterPaths) > 0 || len(backdropPaths) > 0) {
				parsed := ParsePath(target.Kind, rel)
				metaKey := fmt.Sprintf("lib:%d:item:%d:sidecar:%s", target.LibraryID, prev.ItemID, metaDigest)
				sidecarJobs = append(sidecarJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindSidecarImport,
					ResourceKey: metaKey,
					Priority:    priorityMetadataImport,
					Payload: MetadataImportPayload{
						LibraryID:         target.LibraryID,
						ItemID:            prev.ItemID,
						CanonicalKey:      parsed.CanonicalKey,
						Kind:              parsed.Kind,
						RelPath:           rel,
						SidecarMetadata:   metaPaths,
						SidecarPosters:    posterPaths,
						SidecarBackdrops:  backdropPaths,
						SidecarHintsKnown: true,
						ExternalIDs:       parsed.ExternalIDs,
						SeriesTitle:       parsed.SeriesTitle,
						ReleaseYear:       int(parsed.ReleaseYear),
						SeasonNumber:      parsed.SeasonNumber,
						EpisodeNumber:     parsed.EpisodeNumber,
					},
				})
			}

			subChanged := (hasPrevDigest && subDigest != prevSubDigest) || (!hasPrevDigest && maxSubMtime > prev.MtimeNS)
			if subChanged && len(subPaths) > 0 {
				rev := prev.MediaRevision
				if rev < 1 {
					rev = 1
				}
				subKey := fmt.Sprintf("lib:%d:asset:%s:sub:%s", target.LibraryID, rel, subDigest)
				sidecarJobs = append(sidecarJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindSubtitleExtract,
					ResourceKey: subKey,
					Priority:    prioritySubtitleExtract,
					Payload: SubtitleExtractPayload{
						LibraryID:        target.LibraryID,
						ItemID:           prev.ItemID,
						AssetID:          prev.AssetID,
						RelPath:          rel,
						MediaRevision:    rev,
						SidecarSubtitles: subPaths,
					},
				})
			}

			if prev.AssetID > 0 {
				digestUpdates = append(digestUpdates, SidecarDigestUpdate{
					AssetID:       prev.AssetID,
					SidecarDigest: currentDigest,
				})
			}
		}

		atomicDigestRepo, isAtomicDigest := s.repo.(AtomicSidecarDigestRepository)
		_, isTxQueue := s.queue.(jobs.TxBatchEnqueuer)
		if isAtomicDigest && isTxQueue && (len(sidecarJobs) > 0 || len(digestUpdates) > 0) {
			inserted, err := atomicDigestRepo.UpdateSidecarDigestsWithQueue(ctx, target.LibraryID, digestUpdates, s.queue, sidecarJobs)
			if err != nil {
				return stats, fmt.Errorf("ingest: update sidecar digests and enqueue jobs for library %d: %w", target.LibraryID, err)
			}
			stats.JobsEnqueued += inserted
		} else {
			if len(sidecarJobs) > 0 {
				if err := s.enqueueJobs(ctx, target.LibraryID, sidecarJobs, &stats); err != nil {
					return stats, err
				}
			}
			if len(digestUpdates) > 0 {
				if digestRepo, ok := s.repo.(SidecarDigestRepository); ok {
					if err := digestRepo.UpdateSidecarDigests(ctx, target.LibraryID, digestUpdates); err != nil {
						return stats, fmt.Errorf("ingest: update sidecar digests for library %d: %w", target.LibraryID, err)
					}
				}
			}
		}
	}

	// Phase 3: Non-destructive missing detection after a complete library walk.
	// Only updates media_assets.status = 'missing'; preserves catalog_items and watch history.
	if cleanPrefix == "" && len(existing) > 0 {
		var missingPaths []string
		for relPath, ex := range existing {
			if !isAssetActive(ex.Status) {
				continue
			}
			if _, seen := seenMedia[relPath]; seen {
				continue
			}
			if _, relocated := relocatedOldPaths[relPath]; relocated {
				continue
			}
			missingPaths = append(missingPaths, relPath)
		}
		if len(missingPaths) > 0 {
			sort.Strings(missingPaths)
			marked, err := s.repo.MarkMissing(ctx, target.LibraryID, missingPaths)
			if err != nil {
				return stats, fmt.Errorf("ingest: mark missing for library %d: %w", target.LibraryID, err)
			}
			stats.MarkedMissing = marked
		}
	}

	if !touchedItemIDs.overflow && len(touchedItemIDs.ids) > 0 {
		stats.ItemIDs = make([]int64, 0, len(touchedItemIDs.ids))
		for id := range touchedItemIDs.ids {
			stats.ItemIDs = append(stats.ItemIDs, id)
		}
		sort.Slice(stats.ItemIDs, func(i, j int) bool { return stats.ItemIDs[i] < stats.ItemIDs[j] })
	}

	// Phase 4: Emit ephemeral wakeup notifications for non-PG buses and job runners.
	if s.eventBus != nil {
		if stats.Upserted > 0 || stats.Relocated > 0 || stats.MarkedMissing > 0 {
			ev := CatalogDeltaEvent{
				LibraryID:     target.LibraryID,
				Upserted:      stats.Upserted,
				Relocated:     stats.Relocated,
				MarkedMissing: stats.MarkedMissing,
			}
			if stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 {
				ev.ItemIDs = stats.ItemIDs
			}
			_ = bus.PublishCatalogWakeup(ctx, s.eventBus, ev)
		}
		if stats.JobsEnqueued > 0 {
			_ = s.eventBus.Publish(ctx, bus.TopicJobsWakeup, map[string]any{
				"library_id":    target.LibraryID,
				"jobs_enqueued": stats.JobsEnqueued,
			})
		}
	}

	return stats, nil
}
