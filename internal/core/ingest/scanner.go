package ingest

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultScanWorkers   = 4
	defaultScanBatchSize = 64

	maxTargetedDeltaItemIDs = 32

	priorityMetadataImport  int16 = 80
	prioritySubtitleExtract int16 = 120
)

// ExistingAsset captures the persisted file metadata needed for O(1) skip
// comparison and move/rename relocation during incremental library rescans.
type ExistingAsset struct {
	AssetID       int64
	RelPath       string
	FileSize      int64
	MtimeNS       int64
	MediaRevision int32
	Fingerprint   string
	Status        string
}

// ScannedAsset holds a newly discovered or modified media file along with its
// parsed canonical identity, probed technical facts, and matched local sidecars.
type ScannedAsset struct {
	RelPath          string
	FileSize         int64
	MtimeNS          int64
	Fingerprint      string
	Parsed           ParsedMedia
	Facts            probe.AssetFacts
	SidecarSubtitles []string
	SidecarMetadata  []string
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
	VersionID     int64
	AssetID       int64
	RelPath       string
	MediaRevision int32
}

// Repository defines the persistence boundary for fast read-only media ingest.
type Repository interface {
	LoadExistingAssets(ctx context.Context, libraryID int64) (map[string]ExistingAsset, error)
	UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error)
	MarkMissing(ctx context.Context, libraryID int64, relPaths []string) (int, error)
}

// RelocateRequest describes an in-place path and mtime update for an existing
// media asset whose partial content fingerprint matched a moved or renamed file.
type RelocateRequest struct {
	AssetID    int64
	NewRelPath string
	MtimeNS    int64
}

// RelocationRepository is an optional Repository extension that preserves
// media_assets primary keys (and attached subtitles, fonts, markers, and
// segment cache entries) when files are moved or renamed.
type RelocationRepository interface {
	RelocateAssets(ctx context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error)
}

// FallbackProber is invoked only when the pure-Go kernel/probe returns ok=false
// (e.g., exotic containers, HDR/Dolby Vision streams, or fragmented MP4).
type FallbackProber interface {
	ProbeFallback(ctx context.Context, backend storage.Backend, relPath string) (probe.AssetFacts, error)
}

// ScanStats summarizes one library scan pass.
type ScanStats struct {
	LibraryID        int64
	FilesVisited     int
	UnchangedSkipped int
	ProbedNative     int
	ProbedFallback   int
	Upserted         int
	Relocated        int
	MarkedMissing    int
	JobsEnqueued     int
	Duration         time.Duration
}

// CatalogDeltaEvent is published on bus.TopicCatalogDelta when a scan modifies
// a library's catalog items or assets so CQRS shards refresh incrementally.
type CatalogDeltaEvent struct {
	LibraryID     int64   `json:"library_id"`
	Upserted      int     `json:"upserted"`
	Relocated     int     `json:"relocated,omitempty"`
	MarkedMissing int     `json:"marked_missing"`
	ItemIDs       []int64 `json:"item_ids,omitempty"`
}

// MetadataImportPayload is the job payload enqueued for jobs.KindMetadataImport.
type MetadataImportPayload struct {
	LibraryID       int64    `json:"library_id"`
	ItemID          int64    `json:"item_id,omitempty"`
	CanonicalKey    string   `json:"canonical_key"`
	Kind            string   `json:"kind"`
	RelPath         string   `json:"rel_path"`
	SidecarMetadata []string `json:"sidecar_metadata,omitempty"`
}

// SubtitleExtractPayload is the job payload enqueued for jobs.KindSubtitleExtract.
type SubtitleExtractPayload struct {
	LibraryID             int64    `json:"library_id"`
	AssetID               int64    `json:"asset_id,omitempty"`
	RelPath               string   `json:"rel_path"`
	MediaRevision         int32    `json:"media_revision"`
	EmbeddedStreamIndices []int    `json:"embedded_stream_indices,omitempty"`
	SidecarSubtitles      []string `json:"sidecar_subtitles,omitempty"`
}

// ScannerConfig tunes worker concurrency, transaction batch size, and Walk pagination.
type ScannerConfig struct {
	Workers      int
	BatchSize    int
	WalkPageSize int
}

// LibraryTarget describes one library root to scan read-only.
type LibraryTarget struct {
	LibraryID int64
	Kind      string
	Prefix    string // Optional sub-prefix; missing detection runs only on full walks (Prefix == "").
	Backend   storage.Backend
}

// Scanner executes Stage 1 fast read-only scans (RFC v1.2 Section 4.1):
// paginated walk, O(1) unchanged skip, pure-Go probing with bounded workers,
// batched MVCC upserts, non-destructive missing marking, async job enqueueing,
// and catalog delta publication.
type Scanner struct {
	repo     Repository
	queue    jobs.Queue
	eventBus bus.Bus
	fallback FallbackProber
	cfg      ScannerConfig
}

// NewScanner constructs a Scanner with normalized defaults (Workers=4, BatchSize=64).
func NewScanner(
	repo Repository,
	queue jobs.Queue,
	eventBus bus.Bus,
	fallback FallbackProber,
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
	return &Scanner{
		repo:     repo,
		queue:    queue,
		eventBus: eventBus,
		fallback: fallback,
		cfg:      cfg,
	}
}

// ScanLibraries scans multiple libraries concurrently, taking advantage of
// PostgreSQL 17 MVCC transactions with zero global single-writer lock.
func (s *Scanner) ScanLibraries(ctx context.Context, targets []LibraryTarget) ([]ScanStats, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	results := make([]ScanStats, len(targets))
	errs := make([]error, len(targets))

	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Add(1)
		go func(idx int, tgt LibraryTarget) {
			defer wg.Done()
			st, err := s.ScanLibrary(ctx, tgt)
			results[idx] = st
			errs[idx] = err
		}(i, target)
	}
	wg.Wait()

	return results, errors.Join(errs...)
}

type probeTask struct {
	entry            storage.FileEntry
	relPath          string
	nextRevision     int32
	fingerprint      string
	sidecarSubtitles []string
	sidecarMetadata  []string
}

type probeResult struct {
	asset        ScannedAsset
	probedNative bool
	probedFallbk bool
	err          error
}

type fpSizeKey struct {
	fingerprint string
	fileSize    int64
}

func isAssetActive(status string) bool {
	return status == "" || status == "active"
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

	existing, err := s.repo.LoadExistingAssets(ctx, target.LibraryID)
	if err != nil {
		return stats, fmt.Errorf("ingest: load existing assets for library %d: %w", target.LibraryID, err)
	}

	seenMedia := make(map[string]struct{}, len(existing))
	changedTasks := make([]probeTask, 0)
	dirSubtitles := make(map[string][]string)
	dirMetadata := make(map[string][]string)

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
			if prev, ok := existing[rel]; ok && isAssetActive(prev.Status) && prev.FileSize == entry.Size && prev.MtimeNS == entry.MtimeNS {
				stats.UnchangedSkipped++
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
			dir := path.Dir(rel)
			dirSubtitles[dir] = append(dirSubtitles[dir], rel)

		case IsMetadataSidecar(rel):
			dir := path.Dir(rel)
			dirMetadata[dir] = append(dirMetadata[dir], rel)
		}
		return nil
	}

	// Phase 1: Single-pass streaming WalkStream when supported, otherwise paginated cursor Walk.
	if sw, ok := target.Backend.(storage.StreamWalker); ok {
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

	touchedItemIDs := make(map[int64]struct{})
	relocatedOldPaths := make(map[string]struct{})

	// Phase 1.5: Fingerprint-based move/rename relocation (preserves asset_id,
	// extracted subtitles, ASS fonts, markers, and segcache entries).
	if relocRepo, ok := s.repo.(RelocationRepository); ok && len(changedTasks) > 0 && len(existing) > 0 {
		missingBySize := make(map[int64]int)
		missingByFPSize := make(map[fpSizeKey][]ExistingAsset)
		for relPath, ex := range existing {
			if ex.Fingerprint == "" {
				continue
			}
			if _, seen := seenMedia[relPath]; seen {
				continue
			}
			if target.Prefix != "" && ex.Status != "missing" {
				continue
			}
			key := fpSizeKey{fingerprint: ex.Fingerprint, fileSize: ex.FileSize}
			missingByFPSize[key] = append(missingByFPSize[key], ex)
			missingBySize[ex.FileSize]++
		}

		if len(missingByFPSize) > 0 {
			for key, cands := range missingByFPSize {
				if len(cands) > 1 {
					sort.Slice(cands, func(i, j int) bool {
						if cands[i].AssetID != cands[j].AssetID {
							return cands[i].AssetID < cands[j].AssetID
						}
						return cands[i].RelPath < cands[j].RelPath
					})
					missingByFPSize[key] = cands
				}
			}

			var relocations []RelocateRequest
			remainingTasks := make([]probeTask, 0, len(changedTasks))
			for _, task := range changedTasks {
				if _, exists := existing[task.relPath]; !exists && missingBySize[task.entry.Size] > 0 {
					if err := ctx.Err(); err != nil {
						return stats, err
					}
					ra, size, openErr := target.Backend.OpenReaderAt(ctx, task.relPath)
					if openErr != nil {
						return stats, fmt.Errorf("ingest: open %s: %w", task.relPath, openErr)
					}
					fp, fpErr := ComputeFingerprint(ra, size)
					_ = ra.Close()
					if fpErr != nil {
						return stats, fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)
					}

					if size == task.entry.Size {
						key := fpSizeKey{fingerprint: fp, fileSize: size}
						if cands := missingByFPSize[key]; len(cands) > 0 {
							cand := cands[0]
							missingByFPSize[key] = cands[1:]
							missingBySize[size]--
							relocatedOldPaths[cand.RelPath] = struct{}{}
							relocations = append(relocations, RelocateRequest{
								AssetID:    cand.AssetID,
								NewRelPath: task.relPath,
								MtimeNS:    task.entry.MtimeNS,
							})
							continue
						}
					}
					task.fingerprint = fp
				}
				remainingTasks = append(remainingTasks, task)
			}
			changedTasks = remainingTasks

			if len(relocations) > 0 {
				relocRecords, err := relocRepo.RelocateAssets(ctx, target.LibraryID, relocations)
				if err != nil {
					return stats, fmt.Errorf("ingest: relocate assets for library %d: %w", target.LibraryID, err)
				}
				stats.Relocated += len(relocRecords)
				for _, rec := range relocRecords {
					if rec.ItemID > 0 {
						touchedItemIDs[rec.ItemID] = struct{}{}
					}
				}
			}
		}
	}

	// Attach matching local sidecar subtitles and metadata to each changed media file.
	for i := range changedTasks {
		dir := path.Dir(changedTasks[i].relPath)
		if subs := dirSubtitles[dir]; len(subs) > 0 {
			for _, sub := range subs {
				if _, ok := ParseSubtitleSidecar(changedTasks[i].relPath, sub); ok {
					changedTasks[i].sidecarSubtitles = append(changedTasks[i].sidecarSubtitles, sub)
				}
			}
		}
		if metas := dirMetadata[dir]; len(metas) > 0 {
			for _, meta := range metas {
				if matchesMetadataSidecar(changedTasks[i].relPath, meta) {
					changedTasks[i].sidecarMetadata = append(changedTasks[i].sidecarMetadata, meta)
				}
			}
		}
	}

	// Phase 2: Bounded worker pool probing (pure-Go probe first, optional fallback)
	// and batched MVCC upserts.
	if len(changedTasks) > 0 {
		if err := s.probeAndUpsert(ctx, target, changedTasks, &stats, touchedItemIDs); err != nil {
			return stats, err
		}
	}

	// Phase 3: Non-destructive missing detection after a complete library walk.
	// Only updates media_assets.status = 'missing'; preserves catalog_items and watch history.
	if target.Prefix == "" && len(existing) > 0 {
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

	// Phase 4: Publish compact event-bus notifications for CQRS refresh and job wakeup.
	if s.eventBus != nil {
		if stats.Upserted > 0 || stats.Relocated > 0 || stats.MarkedMissing > 0 {
			ev := CatalogDeltaEvent{
				LibraryID:     target.LibraryID,
				Upserted:      stats.Upserted,
				Relocated:     stats.Relocated,
				MarkedMissing: stats.MarkedMissing,
			}
			if stats.MarkedMissing == 0 && len(touchedItemIDs) > 0 && len(touchedItemIDs) <= maxTargetedDeltaItemIDs {
				ev.ItemIDs = make([]int64, 0, len(touchedItemIDs))
				for id := range touchedItemIDs {
					ev.ItemIDs = append(ev.ItemIDs, id)
				}
				sort.Slice(ev.ItemIDs, func(i, j int) bool { return ev.ItemIDs[i] < ev.ItemIDs[j] })
			}
			_ = s.eventBus.Publish(ctx, bus.TopicCatalogDelta, ev)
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

func (s *Scanner) probeAndUpsert(
	ctx context.Context,
	target LibraryTarget,
	tasks []probeTask,
	stats *ScanStats,
	touchedItemIDs map[int64]struct{},
) error {
	workerCount := min(s.cfg.Workers, len(tasks))
	if workerCount < 1 {
		workerCount = 1
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	taskCh := make(chan probeTask, workerCount*2)
	resCh := make(chan probeResult, workerCount*2)

	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskCh {
				if workerCtx.Err() != nil {
					return
				}
				res := s.probeOne(workerCtx, target, task)
				select {
				case resCh <- res:
				case <-workerCtx.Done():
					return
				}
			}
		}()
	}

	// Feeder goroutine pushes tasks and closes taskCh; waiter closes resCh once workers exit.
	go func() {
		defer close(taskCh)
		for _, task := range tasks {
			select {
			case taskCh <- task:
			case <-workerCtx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(resCh)
	}()

	batch := make([]ScannedAsset, 0, min(s.cfg.BatchSize, len(tasks)))
	var firstErr error

	for res := range resCh {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
				cancelWorkers()
			}
			continue
		}
		if res.probedNative {
			stats.ProbedNative++
		}
		if res.probedFallbk {
			stats.ProbedFallback++
		}
		batch = append(batch, res.asset)

		if len(batch) >= s.cfg.BatchSize {
			if err := s.flushBatch(ctx, target.LibraryID, batch, stats, touchedItemIDs); err != nil {
				if firstErr == nil {
					firstErr = err
					cancelWorkers()
				}
			}
			batch = batch[:0]
		}
	}

	if firstErr != nil {
		return firstErr
	}
	if len(batch) > 0 {
		if err := s.flushBatch(ctx, target.LibraryID, batch, stats, touchedItemIDs); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scanner) probeOne(ctx context.Context, target LibraryTarget, task probeTask) probeResult {
	parsed := ParsePath(target.Kind, task.relPath)

	readerAt, size, err := target.Backend.OpenReaderAt(ctx, task.relPath)
	if err != nil {
		return probeResult{err: fmt.Errorf("ingest: open %s: %w", task.relPath, err)}
	}
	facts, ok := probe.Probe(readerAt, size)
	fingerprint := task.fingerprint
	var fpErr error
	if fingerprint == "" {
		fingerprint, fpErr = ComputeFingerprint(readerAt, size)
	}
	_ = readerAt.Close()
	if fpErr != nil {
		return probeResult{err: fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)}
	}

	probedNative := false
	probedFallback := false
	if ok {
		probedNative = true
		if facts.ProbeSource == "" {
			facts.ProbeSource = probe.SourceNative
		}
	} else if s.fallback != nil {
		fbFacts, fbErr := s.fallback.ProbeFallback(ctx, target.Backend, task.relPath)
		if fbErr != nil {
			return probeResult{err: fmt.Errorf("ingest: fallback probe %s: %w", task.relPath, fbErr)}
		}
		facts = fbFacts
		if facts.ProbeSource == "" {
			facts.ProbeSource = "ffprobe"
		}
		probedFallback = true
	} else {
		facts = probe.AssetFacts{
			Container:   ContainerHint(task.relPath),
			ProbeSource: probe.SourceNative,
		}
	}

	return probeResult{
		asset: ScannedAsset{
			RelPath:          task.relPath,
			FileSize:         task.entry.Size,
			MtimeNS:          task.entry.MtimeNS,
			Fingerprint:      fingerprint,
			Parsed:           parsed,
			Facts:            facts,
			SidecarSubtitles: task.sidecarSubtitles,
			SidecarMetadata:  task.sidecarMetadata,
			MediaRevision:    task.nextRevision,
		},
		probedNative: probedNative,
		probedFallbk: probedFallback,
	}
}

func (s *Scanner) flushBatch(
	ctx context.Context,
	libraryID int64,
	assets []ScannedAsset,
	stats *ScanStats,
	touchedItemIDs map[int64]struct{},
) error {
	if len(assets) == 0 {
		return nil
	}

	batchCopy := make([]ScannedAsset, len(assets))
	copy(batchCopy, assets)

	records, err := s.repo.UpsertBatch(ctx, libraryID, IngestBatch{Assets: batchCopy})
	if err != nil {
		return fmt.Errorf("ingest: upsert batch for library %d: %w", libraryID, err)
	}
	stats.Upserted += len(batchCopy)

	for _, rec := range records {
		if rec.ItemID > 0 {
			touchedItemIDs[rec.ItemID] = struct{}{}
		}
	}

	if s.queue == nil {
		return nil
	}

	recByPath := make(map[string]UpsertedRecord, len(records))
	for _, rec := range records {
		recByPath[rec.RelPath] = rec
	}

	var pendingJobs []jobs.EnqueueRequest
	for _, asset := range batchCopy {
		rec := recByPath[asset.RelPath]
		rev := asset.MediaRevision
		if rec.MediaRevision > 0 {
			rev = rec.MediaRevision
		}

		// Enqueue asynchronous metadata import (deduplicated per canonical work).
		metaKey := fmt.Sprintf("lib:%d:work:%s", libraryID, asset.Parsed.CanonicalKey)
		pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
			Kind:        jobs.KindMetadataImport,
			ResourceKey: metaKey,
			Priority:    priorityMetadataImport,
			Payload: MetadataImportPayload{
				LibraryID:       libraryID,
				ItemID:          rec.ItemID,
				CanonicalKey:    asset.Parsed.CanonicalKey,
				Kind:            asset.Parsed.Kind,
				RelPath:         asset.RelPath,
				SidecarMetadata: asset.SidecarMetadata,
			},
		})

		// Enqueue low-priority subtitle extraction when embedded or sidecar subtitles exist.
		var embeddedSubIndices []int
		for _, st := range asset.Facts.Streams {
			if st.Kind == probe.KindSubtitle {
				embeddedSubIndices = append(embeddedSubIndices, st.Index)
			}
		}
		if len(embeddedSubIndices) > 0 || len(asset.SidecarSubtitles) > 0 {
			subKey := fmt.Sprintf("lib:%d:asset:%s:rev:%d", libraryID, asset.RelPath, rev)
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        jobs.KindSubtitleExtract,
				ResourceKey: subKey,
				Priority:    prioritySubtitleExtract,
				Payload: SubtitleExtractPayload{
					LibraryID:             libraryID,
					AssetID:               rec.AssetID,
					RelPath:               asset.RelPath,
					MediaRevision:         rev,
					EmbeddedStreamIndices: embeddedSubIndices,
					SidecarSubtitles:      asset.SidecarSubtitles,
				},
			})
		}
	}

	if batcher, ok := s.queue.(jobs.BatchEnqueuer); ok {
		inserted, err := batcher.EnqueueBatch(ctx, pendingJobs)
		if err != nil {
			return fmt.Errorf("ingest: bulk enqueue jobs for library %d: %w", libraryID, err)
		}
		stats.JobsEnqueued += inserted
	} else {
		for _, req := range pendingJobs {
			_, inserted, err := s.queue.Enqueue(ctx, req)
			if err != nil {
				return fmt.Errorf("ingest: enqueue %s (%s): %w", req.Kind, req.ResourceKey, err)
			}
			if inserted {
				stats.JobsEnqueued++
			}
		}
	}

	return nil
}
