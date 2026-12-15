package ingest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
)

func formatWorkResourceKey(libraryID int64, canonicalKey string) string {
	var buf [160]byte
	b := append(buf[:0], "lib:"...)
	b = strconv.AppendInt(b, libraryID, 10)
	b = append(b, ":work:"...)
	b = append(b, canonicalKey...)
	return string(b)
}

func formatAssetRevKey(libraryID, assetID int64, relPath string, rev int32) string {
	var buf [160]byte
	if assetID > 0 {
		b := append(buf[:0], "asset:"...)
		b = strconv.AppendInt(b, assetID, 10)
		b = append(b, ":rev:"...)
		b = strconv.AppendInt(b, int64(rev), 10)
		return string(b)
	}
	b := append(buf[:0], "lib:"...)
	b = strconv.AppendInt(b, libraryID, 10)
	b = append(b, ":asset:"...)
	b = append(b, relPath...)
	b = append(b, ":rev:"...)
	b = strconv.AppendInt(b, int64(rev), 10)
	return string(b)
}

func formatSidecarMetaKey(libraryID, itemID int64, metaDigest string) string {
	var buf [128]byte
	b := append(buf[:0], "lib:"...)
	b = strconv.AppendInt(b, libraryID, 10)
	b = append(b, ":item:"...)
	b = strconv.AppendInt(b, itemID, 10)
	b = append(b, ":sidecar:"...)
	b = append(b, metaDigest...)
	return string(b)
}

func formatSidecarSubKey(libraryID int64, relPath, subDigest string) string {
	var buf [192]byte
	b := append(buf[:0], "lib:"...)
	b = strconv.AppendInt(b, libraryID, 10)
	b = append(b, ":asset:"...)
	b = append(b, relPath...)
	b = append(b, ":sub:"...)
	b = append(b, subDigest...)
	return string(b)
}

type queuedJobBatch struct {
	jobs []jobs.EnqueueRequest
	acks []JobSyncAck
}

func collectJobSyncAcks(records []UpsertedRecord) []JobSyncAck {
	if len(records) == 0 {
		return nil
	}
	seen := make(map[int64]int, len(records))
	acks := make([]JobSyncAck, 0, len(records))
	for _, rec := range records {
		if rec.AssetID <= 0 || rec.MediaRevision <= 0 {
			continue
		}
		if pos, dup := seen[rec.AssetID]; dup {
			if rec.MediaRevision > acks[pos].MediaRevision {
				acks[pos].MediaRevision = rec.MediaRevision
			}
			continue
		}
		seen[rec.AssetID] = len(acks)
		acks = append(acks, JobSyncAck{
			AssetID:       rec.AssetID,
			MediaRevision: rec.MediaRevision,
		})
	}
	return acks
}

func recordTouchedItemIDs(records []UpsertedRecord, touchedItemIDs *touchedItemSet) {
	if touchedItemIDs == nil || touchedItemIDs.overflow {
		return
	}
	for _, rec := range records {
		touchedItemIDs.add(rec.ItemID)
		touchedItemIDs.add(rec.SeriesID)
		touchedItemIDs.add(rec.SeasonID)
		if touchedItemIDs.overflow {
			return
		}
	}
}

func recordSeenAssetIDs(records []UpsertedRecord, seenIDs *seenIDSet) {
	if seenIDs == nil {
		return
	}
	for _, rec := range records {
		seenIDs.Add(rec.AssetID)
	}
}

func (s *Scanner) probeAndUpsert(
	ctx context.Context,
	target LibraryTarget,
	tasks []probeTask,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	workHasSidecar map[string]bool,
	stats *ScanStats,
	touchedItemIDs *touchedItemSet,
	seenIDs *seenIDSet,
) error {
	workerCount := min(s.cfg.Workers, len(tasks))
	if workerCount < 1 {
		workerCount = 1
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	atomicRepo, isAtomicRepo := s.repo.(AtomicJobRepository)
	_, isTxQueue := s.queue.(jobs.TxBatchEnqueuer)
	useAtomicJobs := s.queue != nil && isAtomicRepo && isTxQueue
	jobSyncRepo, _ := s.repo.(JobSyncRepository)

	taskCh := make(chan probeTask, workerCount*2)
	resCh := make(chan probeResult, max(workerCount*4, 32))
	flushCh := make(chan []ScannedAsset, 4)
	var jobCh chan queuedJobBatch
	if s.queue != nil && !useAtomicJobs {
		jobCh = make(chan queuedJobBatch, 4)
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

	// Stage 3 (non-atomic fallback only): Dedicated async job-enqueuer goroutine.
	// Marks assets synced only after enqueueJobs succeeds so any queue failure leaves
	// jobs_revision < media_revision for automatic recovery on the next ordinary rescan.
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
				if len(pending.jobs) > 0 {
					if err := s.enqueueJobs(ctx, target.LibraryID, pending.jobs, stats); err != nil {
						jobErr = err
						cancelWorkers()
						continue
					}
				}
				if jobSyncRepo != nil && len(pending.acks) > 0 {
					if err := jobSyncRepo.MarkJobsSynced(ctx, target.LibraryID, pending.acks); err != nil {
						jobErr = fmt.Errorf("ingest: mark jobs synced for library %d: %w", target.LibraryID, err)
						cancelWorkers()
					}
				}
			}
		}()
	}

	// Stage 2: Dedicated DB flusher goroutine overlaps PostgreSQL MVCC commits with
	// Stage 1 disk/container probing. When both repository and queue support atomic
	// transactional enqueue, catalog rows and derived jobs commit in one transaction.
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
			if useAtomicJobs {
				batchParents := make(map[string]struct{})
				records, inserted, err := atomicRepo.UpsertBatchWithQueue(
					ctx,
					target.LibraryID,
					IngestBatch{Assets: batch},
					s.queue,
					func(recs []UpsertedRecord) []jobs.EnqueueRequest {
						return s.buildBatchJobs(target.LibraryID, batch, recs, sidecars, enqueuedParents, batchParents, workHasSidecar)
					},
				)
				if err != nil {
					flushErr = fmt.Errorf("ingest: atomic upsert batch for library %d: %w", target.LibraryID, err)
					cancelWorkers()
					continue
				}
				for k := range batchParents {
					enqueuedParents[k] = struct{}{}
				}
				stats.Upserted += len(batch)
				stats.JobsEnqueued += inserted
				recordTouchedItemIDs(records, touchedItemIDs)
				recordSeenAssetIDs(records, seenIDs)
				continue
			}

			pendingJobs, syncAcks, err := s.upsertBatchAndBuildJobs(ctx, target.LibraryID, batch, sidecars, enqueuedParents, workHasSidecar, stats, touchedItemIDs, seenIDs)
			if err != nil {
				flushErr = err
				cancelWorkers()
				continue
			}
			if jobCh != nil && (len(pendingJobs) > 0 || (jobSyncRepo != nil && len(syncAcks) > 0)) {
				select {
				case jobCh <- queuedJobBatch{jobs: pendingJobs, acks: syncAcks}:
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
	var parsed ParsedMedia
	if task.hasParsed {
		parsed = task.parsed
	} else {
		parsed = parsePathClean(target.Kind, task.relPath)
	}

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
	touchedItemIDs *touchedItemSet,
	seenIDs *seenIDSet,
) ([]jobs.EnqueueRequest, []JobSyncAck, error) {
	if len(assets) == 0 {
		return nil, nil, nil
	}

	records, err := s.repo.UpsertBatch(ctx, libraryID, IngestBatch{Assets: assets})
	if err != nil {
		return nil, nil, fmt.Errorf("ingest: upsert batch for library %d: %w", libraryID, err)
	}
	stats.Upserted += len(assets)
	recordTouchedItemIDs(records, touchedItemIDs)
	recordSeenAssetIDs(records, seenIDs)

	if s.queue == nil {
		return nil, nil, nil
	}

	batchParents := make(map[string]struct{})
	pendingJobs := s.buildBatchJobs(libraryID, assets, records, sidecars, enqueuedParents, batchParents, workHasSidecar)
	for k := range batchParents {
		enqueuedParents[k] = struct{}{}
	}
	return pendingJobs, collectJobSyncAcks(records), nil
}

func (s *Scanner) buildBatchJobs(
	libraryID int64,
	assets []ScannedAsset,
	records []UpsertedRecord,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	batchParents map[string]struct{},
	workHasSidecar map[string]bool,
) []jobs.EnqueueRequest {
	primaryByPath := make(map[string]UpsertedRecord, len(records))
	var multiByPath map[string][]UpsertedRecord
	for _, rec := range records {
		if prev, exists := primaryByPath[rec.RelPath]; exists {
			if multiByPath == nil {
				multiByPath = make(map[string][]UpsertedRecord)
			}
			if len(multiByPath[rec.RelPath]) == 0 {
				multiByPath[rec.RelPath] = []UpsertedRecord{prev, rec}
			} else {
				multiByPath[rec.RelPath] = append(multiByPath[rec.RelPath], rec)
			}
			continue
		}
		primaryByPath[rec.RelPath] = rec
	}

	seenParent := func(key string) bool {
		if _, ok := enqueuedParents[key]; ok {
			return true
		}
		if _, ok := batchParents[key]; ok {
			return true
		}
		batchParents[key] = struct{}{}
		return false
	}

	pendingJobs := make([]jobs.EnqueueRequest, 0, len(assets)*2)
	var singleRec [1]UpsertedRecord
	for _, asset := range assets {
		var recs []UpsertedRecord
		if multi := multiByPath[asset.RelPath]; len(multi) > 0 {
			recs = multi
		} else if primary, ok := primaryByPath[asset.RelPath]; ok {
			singleRec[0] = primary
			recs = singleRec[:]
		} else {
			singleRec[0] = UpsertedRecord{}
			recs = singleRec[:]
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
				seriesKey := formatWorkResourceKey(libraryID, asset.Parsed.SeriesCanonicalKey)
				if !seenParent(seriesKey) {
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
				seasonKey := formatWorkResourceKey(libraryID, asset.Parsed.SeasonCanonicalKey)
				if !seenParent(seasonKey) {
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
			metaKey := formatWorkResourceKey(libraryID, canonicalKey)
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

		// Enqueue low-priority subtitle extraction once per physical asset revision
		// when embedded or sidecar subtitles exist. Embedded Matroska PGS tracks are
		// streamed on-demand per 60s window via goby.idx.v2 without scanning full
		// 60 GiB Blu-ray files.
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
			subKey := formatAssetRevKey(libraryID, primaryRec.AssetID, asset.RelPath, rev)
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
		// once per physical asset revision (all pending assets get probed; indexable
		// containers additionally build goby.idx.v2).
		if asset.Facts.ProbeSource == probe.SourcePending || isCMAFIndexableContainer(asset.Facts.Container, asset.RelPath) {
			idxKey := formatAssetRevKey(libraryID, primaryRec.AssetID, asset.RelPath, rev)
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

	return pendingJobs
}

func isCMAFIndexableContainer(container, relPath string) bool {
	key := strings.TrimSpace(container)
	if key == "" {
		ext := cleanExt(relPath)
		if len(ext) > 1 {
			key = ext[1:]
		}
	}
	switch len(key) {
	case 3:
		return equalFoldASCII(key, "mp4") || equalFoldASCII(key, "m4v") || equalFoldASCII(key, "mov") || equalFoldASCII(key, "mkv")
	case 4:
		return equalFoldASCII(key, "webm")
	case 8:
		return equalFoldASCII(key, "matroska")
	default:
		return false
	}
}

func isMKVAssetContainer(container, relPath string) bool {
	key := strings.TrimSpace(container)
	if key == "" {
		ext := cleanExt(relPath)
		if len(ext) > 1 {
			key = ext[1:]
		}
	}
	switch len(key) {
	case 3:
		return equalFoldASCII(key, "mkv") || equalFoldASCII(key, "mka") || equalFoldASCII(key, "mks")
	case 4:
		return equalFoldASCII(key, "webm")
	case 8:
		return equalFoldASCII(key, "matroska")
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
