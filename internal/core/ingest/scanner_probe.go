package ingest

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
)

func (s *Scanner) probeAndUpsert(
	ctx context.Context,
	target LibraryTarget,
	tasks []probeTask,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	workHasSidecar map[string]bool,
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
	resCh := make(chan probeResult, max(workerCount*4, 32))
	flushCh := make(chan []ScannedAsset, 4)
	var jobCh chan []jobs.EnqueueRequest
	if s.queue != nil {
		jobCh = make(chan []jobs.EnqueueRequest, 4)
	}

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

	// Stage 3: Dedicated async job-enqueuer goroutine overlaps jobs.EnqueueBatch
	// (no FK/lock overlap with catalog_items/media_assets) with Stage 2 DB upserts.
	// Only the job-enqueuer mutates stats.JobsEnqueued.
	var (
		jobErr error
		jobWG  sync.WaitGroup
	)
	if jobCh != nil {
		jobWG.Add(1)
		go func() {
			defer jobWG.Done()
			for pending := range jobCh {
				if jobErr != nil {
					continue
				}
				if err := s.enqueueJobs(ctx, target.LibraryID, pending, stats); err != nil {
					jobErr = err
					cancelWorkers()
				}
			}
		}()
	}

	// Stage 2: Dedicated async DB flusher goroutine overlaps PostgreSQL MVCC
	// UpsertBatch commits with Stage 1 disk/container probing and Stage 3 job
	// enqueueing. Only the flusher mutates stats.Upserted, enqueuedParents, and
	// touchedItemIDs, so there is zero shared mutable state across stages.
	var (
		flushErr error
		flushWG  sync.WaitGroup
	)
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		for batch := range flushCh {
			if flushErr != nil || workerCtx.Err() != nil {
				continue
			}
			pendingJobs, err := s.upsertBatchAndBuildJobs(ctx, target.LibraryID, batch, sidecars, enqueuedParents, workHasSidecar, stats, touchedItemIDs)
			if err != nil {
				flushErr = err
				cancelWorkers()
				continue
			}
			if jobCh != nil && len(pendingJobs) > 0 {
				select {
				case jobCh <- pendingJobs:
				case <-workerCtx.Done():
				}
			}
		}
	}()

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

	batchCap := min(s.cfg.BatchSize, len(tasks))
	batch := make([]ScannedAsset, 0, batchCap)
	var firstErr error

	sendBatch := func(b []ScannedAsset) {
		select {
		case flushCh <- b:
		case <-workerCtx.Done():
		}
	}

	for res := range resCh {
		if res.err != nil {
			if isContextError(res.err) || ctx.Err() != nil {
				if firstErr == nil {
					firstErr = res.err
					cancelWorkers()
				}
				continue
			}
			// Tolerate per-file open/fingerprint/probe failures so remaining
			// healthy files complete scanning cleanly.
			stats.Errors++
			continue
		}
		if res.probed {
			stats.Probed++
		}
		if res.pendingProbe {
			stats.PendingProbe++
		}
		batch = append(batch, res.asset)

		if len(batch) >= s.cfg.BatchSize {
			sendBatch(batch)
			batch = make([]ScannedAsset, 0, batchCap)
		}
	}

	if firstErr == nil && len(batch) > 0 {
		sendBatch(batch)
	}
	close(flushCh)
	flushWG.Wait()
	if jobCh != nil {
		close(jobCh)
		jobWG.Wait()
	}

	if firstErr != nil {
		return firstErr
	}
	if flushErr != nil {
		return flushErr
	}
	return jobErr
}

func (s *Scanner) probeOne(ctx context.Context, target LibraryTarget, task probeTask) probeResult {
	parsed := ParsePath(target.Kind, task.relPath)

	fingerprint := task.fingerprint
	if fingerprint == "" {
		readerAt, size, err := target.Backend.OpenReaderAt(ctx, task.relPath)
		if err != nil {
			return probeResult{err: fmt.Errorf("ingest: open %s: %w", task.relPath, err)}
		}
		var fpErr error
		fingerprint, fpErr = ComputeFingerprint(readerAt, size)
		_ = readerAt.Close()
		if fpErr != nil {
			return probeResult{err: fmt.Errorf("ingest: fingerprint %s: %w", task.relPath, fpErr)}
		}
	}

	var (
		facts        probe.AssetFacts
		probed       bool
		pendingProbe bool
	)
	if s.cfg.SyncProbe && s.prober != nil {
		pFacts, pErr := s.prober.Probe(ctx, target.Backend, task.relPath)
		if pErr != nil {
			return probeResult{err: fmt.Errorf("ingest: probe %s: %w", task.relPath, pErr)}
		}
		facts = pFacts
		if facts.Container == "" {
			facts.Container = ContainerHint(task.relPath)
		}
		if facts.ProbeSource == "" {
			facts.ProbeSource = probe.SourceRust
		}
		probed = true
	} else {
		facts = probe.AssetFacts{
			Container:   ContainerHint(task.relPath),
			ProbeSource: probe.SourcePending,
		}
		pendingProbe = true
	}

	return probeResult{
		asset: ScannedAsset{
			RelPath:          task.relPath,
			FileSize:         task.entry.Size,
			MtimeNS:          task.entry.MtimeNS,
			ETag:             task.entry.ETag,
			Fingerprint:      fingerprint,
			Parsed:           parsed,
			Facts:            facts,
			SidecarSubtitles: task.sidecarSubtitles,
			SidecarMetadata:  task.sidecarMetadata,
			SidecarPosters:   task.sidecarPosters,
			SidecarBackdrops: task.sidecarBackdrops,
			SidecarDigest:    task.sidecarDigest,
			MediaRevision:    task.nextRevision,
		},
		probed:       probed,
		pendingProbe: pendingProbe,
	}
}

func metadataJobKindForHints(meta, posters, backdrops []string) string {
	if len(meta) > 0 || len(posters) > 0 || len(backdrops) > 0 {
		return jobs.KindSidecarImport
	}
	return jobs.KindMetadataScrape
}

func (s *Scanner) upsertBatchAndBuildJobs(
	ctx context.Context,
	libraryID int64,
	assets []ScannedAsset,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	workHasSidecar map[string]bool,
	stats *ScanStats,
	touchedItemIDs map[int64]struct{},
) ([]jobs.EnqueueRequest, error) {
	if len(assets) == 0 {
		return nil, nil
	}

	records, err := s.repo.UpsertBatch(ctx, libraryID, IngestBatch{Assets: assets})
	if err != nil {
		return nil, fmt.Errorf("ingest: upsert batch for library %d: %w", libraryID, err)
	}
	stats.Upserted += len(assets)

	for _, rec := range records {
		if rec.ItemID > 0 {
			touchedItemIDs[rec.ItemID] = struct{}{}
		}
		if rec.SeriesID > 0 {
			touchedItemIDs[rec.SeriesID] = struct{}{}
		}
		if rec.SeasonID > 0 {
			touchedItemIDs[rec.SeasonID] = struct{}{}
		}
	}

	if s.queue == nil {
		return nil, nil
	}

	recsByPath := make(map[string][]UpsertedRecord, len(records))
	for _, rec := range records {
		recsByPath[rec.RelPath] = append(recsByPath[rec.RelPath], rec)
	}

	pendingJobs := make([]jobs.EnqueueRequest, 0, len(assets)*2)
	for _, asset := range assets {
		recs := recsByPath[asset.RelPath]
		if len(recs) == 0 {
			recs = []UpsertedRecord{{}}
		}
		primaryRec := recs[0]
		rev := asset.MediaRevision
		if primaryRec.MediaRevision > 0 {
			rev = primaryRec.MediaRevision
		}

		// Enqueue parent series and season MetadataImport jobs (deduplicated) with
		// higher priority than episodes so series-level TMDB IDs populate first.
		if asset.Parsed.Kind == ItemKindEpisode {
			if primaryRec.SeriesID > 0 && asset.Parsed.SeriesCanonicalKey != "" {
				seriesKey := fmt.Sprintf("lib:%d:work:%s", libraryID, asset.Parsed.SeriesCanonicalKey)
				if _, seen := enqueuedParents[seriesKey]; !seen {
					enqueuedParents[seriesKey] = struct{}{}
					sMeta, sPosters, sBackdrops := sidecars.matchSeriesSidecars(asset.RelPath)
					pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
						Kind:        metadataJobKindForHints(sMeta, sPosters, sBackdrops),
						ResourceKey: seriesKey,
						Priority:    prioritySeriesMetadataImport,
						Payload: MetadataImportPayload{
							LibraryID:         libraryID,
							ItemID:            primaryRec.SeriesID,
							CanonicalKey:      asset.Parsed.SeriesCanonicalKey,
							Kind:              ItemKindSeries,
							RelPath:           asset.RelPath,
							SidecarMetadata:   sMeta,
							SidecarPosters:    sPosters,
							SidecarBackdrops:  sBackdrops,
							SidecarHintsKnown: true,
							ExternalIDs:       asset.Parsed.ExternalIDs,
							SeriesTitle:       asset.Parsed.SeriesTitle,
							ReleaseYear:       int(asset.Parsed.ReleaseYear),
						},
					})
				}
			}

			if primaryRec.SeasonID > 0 && asset.Parsed.SeasonCanonicalKey != "" {
				seasonKey := fmt.Sprintf("lib:%d:work:%s", libraryID, asset.Parsed.SeasonCanonicalKey)
				if _, seen := enqueuedParents[seasonKey]; !seen {
					enqueuedParents[seasonKey] = struct{}{}
					snMeta, snPosters, snBackdrops := sidecars.matchSeasonSidecars(asset.RelPath, asset.Parsed.SeasonNumber)
					pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
						Kind:        metadataJobKindForHints(snMeta, snPosters, snBackdrops),
						ResourceKey: seasonKey,
						Priority:    prioritySeasonMetadataImport,
						Payload: MetadataImportPayload{
							LibraryID:         libraryID,
							ItemID:            primaryRec.SeasonID,
							CanonicalKey:      asset.Parsed.SeasonCanonicalKey,
							Kind:              ItemKindSeason,
							RelPath:           asset.RelPath,
							SidecarMetadata:   snMeta,
							SidecarPosters:    snPosters,
							SidecarBackdrops:  snBackdrops,
							SidecarHintsKnown: true,
							ExternalIDs:       asset.Parsed.ExternalIDs,
							SeriesTitle:       asset.Parsed.SeriesTitle,
							ReleaseYear:       int(asset.Parsed.ReleaseYear),
							SeasonNumber:      asset.Parsed.SeasonNumber,
						},
					})
				}
			}
		}

		// Enqueue asynchronous metadata import (deduplicated per canonical work,
		// emitting one job per covered episode for multi-episode files).
		for _, rec := range recs {
			canonicalKey := rec.CanonicalKey
			if canonicalKey == "" {
				canonicalKey = asset.Parsed.CanonicalKey
			}
			epNum := rec.EpisodeNumber
			if epNum <= 0 {
				epNum = asset.Parsed.EpisodeNumber
			}
			metaKey := fmt.Sprintf("lib:%d:work:%s", libraryID, canonicalKey)
			hasLocalSidecars := len(asset.SidecarMetadata) > 0 || len(asset.SidecarPosters) > 0 || len(asset.SidecarBackdrops) > 0
			if !hasLocalSidecars && workHasSidecar[canonicalKey] {
				// Another version/part of this canonical work has local sidecars and
				// will enqueue KindSidecarImport; skip redundant KindMetadataScrape.
				continue
			}
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        metadataJobKindForHints(asset.SidecarMetadata, asset.SidecarPosters, asset.SidecarBackdrops),
				ResourceKey: metaKey,
				Priority:    priorityMetadataImport,
				Payload: MetadataImportPayload{
					LibraryID:         libraryID,
					ItemID:            rec.ItemID,
					CanonicalKey:      canonicalKey,
					Kind:              asset.Parsed.Kind,
					RelPath:           asset.RelPath,
					SidecarMetadata:   asset.SidecarMetadata,
					SidecarPosters:    asset.SidecarPosters,
					SidecarBackdrops:  asset.SidecarBackdrops,
					SidecarHintsKnown: true,
					ExternalIDs:       asset.Parsed.ExternalIDs,
					SeriesTitle:       asset.Parsed.SeriesTitle,
					ReleaseYear:       int(asset.Parsed.ReleaseYear),
					SeasonNumber:      asset.Parsed.SeasonNumber,
					EpisodeNumber:     epNum,
				},
			})
		}

		// Enqueue low-priority subtitle extraction once per physical asset when embedded
		// or sidecar subtitles exist. Embedded Matroska PGS tracks are streamed on-demand
		// per 60s window via goby.idx.v2 without scanning full 60 GiB Blu-ray files.
		isMKV := isMKVAssetContainer(asset.Facts.Container, asset.RelPath)
		var embeddedSubIndices []int
		for _, st := range asset.Facts.Streams {
			if st.Kind == probe.KindSubtitle {
				if isMKV && isPGSSubtitleCodecName(st.Codec) {
					continue
				}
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
					ItemID:                primaryRec.ItemID,
					AssetID:               primaryRec.AssetID,
					RelPath:               asset.RelPath,
					MediaRevision:         rev,
					EmbeddedStreamIndices: embeddedSubIndices,
					SidecarSubtitles:      asset.SidecarSubtitles,
				},
			})
		}

		// Enqueue Phase 2 Rust media probe + precomputed CMAF container index build
		// once per physical asset (all pending assets get probed; indexable containers
		// additionally build goby.idx.v2).
		if asset.Facts.ProbeSource == probe.SourcePending || isCMAFIndexableContainer(asset.Facts.Container, asset.RelPath) {
			idxKey := fmt.Sprintf("lib:%d:asset:%s:rev:%d", libraryID, asset.RelPath, rev)
			if primaryRec.AssetID > 0 {
				idxKey = "asset:" + strconv.FormatInt(primaryRec.AssetID, 10)
			}
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        jobs.KindBuildMediaIndex,
				ResourceKey: idxKey,
				Priority:    priorityBuildMediaIndex,
				Payload: BuildMediaIndexPayload{
					LibraryID:     libraryID,
					AssetID:       primaryRec.AssetID,
					RelPath:       asset.RelPath,
					MediaRevision: rev,
				},
			})
		}
	}

	return pendingJobs, nil
}

func isCMAFIndexableContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

func isMKVAssetContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mkv", "matroska", "webm", "mka", "mks":
		return true
	default:
		return false
	}
}

func isPGSSubtitleCodecName(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
		return true
	default:
		return false
	}
}

func (s *Scanner) enqueueJobs(
	ctx context.Context,
	libraryID int64,
	pendingJobs []jobs.EnqueueRequest,
	stats *ScanStats,
) error {
	if len(pendingJobs) == 0 || s.queue == nil {
		return nil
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
