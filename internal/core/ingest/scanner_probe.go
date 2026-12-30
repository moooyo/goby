package ingest

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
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

func recordTouchedItemIDs(records []UpsertedRecord, touchedItemIDs *touchedItemSet) {
	if touchedItemIDs == nil || (touchedItemIDs.overflow && touchedItemIDs.assetOverflow) {
		return
	}
	for _, rec := range records {
		touchedItemIDs.add(rec.ItemID)
		touchedItemIDs.add(rec.SeriesID)
		touchedItemIDs.add(rec.SeasonID)
		touchedItemIDs.addAsset(rec.AssetID)
		if touchedItemIDs.overflow && touchedItemIDs.assetOverflow {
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
	libraryTrulyEmpty bool,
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

	_, isTxQueue := s.queue.(jobs.TxBatchEnqueuer)
	useAtomicJobs := s.queue != nil && isTxQueue

	taskCh := make(chan probeTask, workerCount*2)
	resCh := make(chan probeResult, max(workerCount*4, 32))
	flushCh := make(chan []ScannedAsset, 4)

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

	// Stage 2: Dedicated DB flusher goroutine overlaps PostgreSQL MVCC commits with
	// Stage 1 disk/container probing. When the queue supports atomic transactional
	// enqueue, catalog rows and derived jobs commit in one PostgreSQL transaction.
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
				hook := &containerDigestTxHook{}
				var fallbackFilter func(map[string]string) (map[string]bool, error)
				if store, ok := s.repo.(ContainerSidecarDigestStore); ok {
					fallbackFilter = func(digests map[string]string) (map[string]bool, error) {
						return store.FilterAndUpdateContainerSidecarDigests(ctx, target.LibraryID, digests)
					}
				}
				hookCtx := context.WithValue(ctx, containerDigestTxHookKey{}, hook)
				records, inserted, err := s.repo.UpsertBatchWithQueue(
					hookCtx,
					target.LibraryID,
					IngestBatch{Assets: batch, LibraryWasEmpty: libraryTrulyEmpty, DeferMetadataScrape: s.cfg.DeferMetadataScrapeToSweeper},
					s.queue,
					func(recs []UpsertedRecord) []jobs.EnqueueRequest {
						filterFn := hook.filter
						if filterFn == nil {
							filterFn = fallbackFilter
						}
						reqs, bErr := s.buildBatchJobs(target.LibraryID, batch, recs, sidecars, enqueuedParents, batchParents, workHasSidecar, filterFn)
						if bErr != nil {
							hook.err = bErr
							return nil
						}
						return reqs
					},
				)
				if err == nil && hook.err != nil {
					err = hook.err
				}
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
				if !s.cfg.SyncProbe && len(records) > 0 && s.cfg.OnLocalIngestPending != nil {
					s.cfg.OnLocalIngestPending()
				}
				continue
			}

			pendingJobs, err := s.upsertBatchAndBuildJobs(ctx, target.LibraryID, libraryTrulyEmpty, batch, sidecars, enqueuedParents, workHasSidecar, stats, touchedItemIDs, seenIDs)
			if err != nil {
				flushErr = err
				cancelWorkers()
				continue
			}
			if !s.cfg.SyncProbe && len(batch) > 0 && s.cfg.OnLocalIngestPending != nil {
				s.cfg.OnLocalIngestPending()
			}
			if len(pendingJobs) > 0 {
				if err := s.enqueueJobs(ctx, target.LibraryID, pendingJobs, stats); err != nil {
					flushErr = err
					cancelWorkers()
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

	if firstErr != nil {
		return firstErr
	}
	return flushErr
}

func (s *Scanner) probeOne(ctx context.Context, target LibraryTarget, task probeTask) probeResult {
	var parsed ParsedMedia
	if task.hasParsed {
		parsed = task.parsed
	} else {
		parsed = parsePathClean(target.Kind, task.relPath)
	}

	captureHead := s.cfg.HeadCache != nil || (s.cfg.SyncProbe && s.prober != nil)
	fingerprint := task.fingerprint
	headWindow := task.headWindow
	if fingerprint == "" {
		var fpErr error
		fingerprint, _, headWindow, fpErr = fingerprintStorageFile(ctx, target.Backend, task.relPath, task.entry.Size, captureHead)
		if fpErr != nil {
			return probeResult{err: fpErr}
		}
	}

	var (
		facts        probe.AssetFacts
		probed       bool
		pendingProbe bool
	)
	if s.cfg.SyncProbe && s.prober != nil {
		probeCtx := ctx
		if task.entry.Size > 0 {
			probeCtx = storage.WithKnownSize(probeCtx, task.entry.Size)
		}
		if len(headWindow) > 0 {
			probeCtx = storage.WithKnownHead(probeCtx, headWindow)
		}
		pFacts, pErr := s.prober.Probe(probeCtx, target.Backend, task.relPath)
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
		if s.cfg.HeadCache != nil && len(headWindow) > 0 && task.entry.Size > 0 {
			s.cfg.HeadCache.Put(storage.HeadWindowKey{
				LibraryID: target.LibraryID,
				RelPath:   task.relPath,
				Size:      task.entry.Size,
				MtimeNS:   task.entry.MtimeNS,
			}, headWindow)
		}
		facts = probe.AssetFacts{
			Container:   ContainerHint(task.relPath),
			ProbeSource: probe.SourcePending,
		}
		pendingProbe = true
	}

	return probeResult{
		asset: ScannedAsset{
			RelPath:               task.relPath,
			FileSize:              task.entry.Size,
			MtimeNS:               task.entry.MtimeNS,
			ETag:                  task.entry.ETag,
			Fingerprint:           fingerprint,
			Parsed:                parsed,
			Facts:                 facts,
			SidecarSubtitles:      task.sidecarSubtitles,
			SidecarMetadata:       task.sidecarMetadata,
			SidecarPosters:        task.sidecarPosters,
			SidecarBackdrops:      task.sidecarBackdrops,
			SidecarStamps:         task.sidecarStamps,
			SeriesHasLocalSidecar: task.seriesHasLocalSidecar,
			SeasonHasLocalSidecar: task.seasonHasLocalSidecar,
			SkipMetaLocalIngest:   task.skipMetaLocalIngest,
			SkipSubLocalIngest:    task.skipSubLocalIngest,
			SidecarDigest:         task.sidecarDigest,
			MediaRevision:         task.nextRevision,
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
	libraryTrulyEmpty bool,
	assets []ScannedAsset,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	workHasSidecar map[string]bool,
	stats *ScanStats,
	touchedItemIDs *touchedItemSet,
	seenIDs *seenIDSet,
) ([]jobs.EnqueueRequest, error) {
	if len(assets) == 0 {
		return nil, nil
	}

	records, err := s.repo.UpsertBatch(ctx, libraryID, IngestBatch{
		Assets:              assets,
		LibraryWasEmpty:     libraryTrulyEmpty,
		DeferMetadataScrape: s.cfg.DeferMetadataScrapeToSweeper,
	})
	if err != nil {
		return nil, fmt.Errorf("ingest: upsert batch for library %d: %w", libraryID, err)
	}
	stats.Upserted += len(assets)
	recordTouchedItemIDs(records, touchedItemIDs)
	recordSeenAssetIDs(records, seenIDs)

	if s.queue == nil {
		return nil, nil
	}

	var filterFn func(map[string]string) (map[string]bool, error)
	if store, ok := s.repo.(ContainerSidecarDigestStore); ok {
		filterFn = func(digests map[string]string) (map[string]bool, error) {
			return store.FilterAndUpdateContainerSidecarDigests(ctx, libraryID, digests)
		}
	}
	batchParents := make(map[string]struct{})
	pendingJobs, err := s.buildBatchJobs(libraryID, assets, records, sidecars, enqueuedParents, batchParents, workHasSidecar, filterFn)
	if err != nil {
		return nil, fmt.Errorf("ingest: filter container sidecar digests for library %d: %w", libraryID, err)
	}
	for k := range batchParents {
		enqueuedParents[k] = struct{}{}
	}
	return pendingJobs, nil
}

func (s *Scanner) buildBatchJobs(
	libraryID int64,
	assets []ScannedAsset,
	records []UpsertedRecord,
	sidecars *sidecarIndex,
	enqueuedParents map[string]struct{},
	batchParents map[string]struct{},
	workHasSidecar map[string]bool,
	filterContainerDigests func(digests map[string]string) (map[string]bool, error),
) ([]jobs.EnqueueRequest, error) {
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

	var containerDigests map[string]string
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

		// Enqueue parent series and season MetadataImport jobs (deduplicated) with
		// higher priority than episodes so series-level TMDB IDs populate first.
		if asset.Parsed.Kind == ItemKindEpisode {
			if primaryRec.SeriesID > 0 && asset.Parsed.SeriesCanonicalKey != "" {
				seriesKey := formatWorkResourceKey(libraryID, asset.Parsed.SeriesCanonicalKey)
				if !seenParent(seriesKey) {
					sm := sidecars.matchSeriesSidecarsWithDigest(asset.RelPath)
					jobKind := metadataJobKindForHints(sm.meta, sm.posters, sm.backdrops)
					if jobKind == jobs.KindSidecarImport || !s.cfg.DeferMetadataScrapeToSweeper {
						if jobKind == jobs.KindSidecarImport && sm.digest != "" {
							if containerDigests == nil {
								containerDigests = make(map[string]string)
							}
							containerDigests[asset.Parsed.SeriesCanonicalKey] = sm.digest
						}
						pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
							Kind:        jobKind,
							ResourceKey: seriesKey,
							Priority:    prioritySeriesMetadataImport,
							Payload: MetadataImportPayload{
								LibraryID:         libraryID,
								ItemID:            primaryRec.SeriesID,
								CanonicalKey:      asset.Parsed.SeriesCanonicalKey,
								Kind:              ItemKindSeries,
								RelPath:           asset.RelPath,
								SidecarMetadata:   sm.meta,
								SidecarPosters:    sm.posters,
								SidecarBackdrops:  sm.backdrops,
								SidecarStamps:     sm.stamps,
								SidecarHintsKnown: true,
								ExternalIDs:       asset.Parsed.ExternalIDs,
								SeriesTitle:       asset.Parsed.SeriesTitle,
								ReleaseYear:       int(asset.Parsed.ReleaseYear),
							},
						})
					}
				}
			}

			if primaryRec.SeasonID > 0 && asset.Parsed.SeasonCanonicalKey != "" {
				seasonKey := formatWorkResourceKey(libraryID, asset.Parsed.SeasonCanonicalKey)
				if !seenParent(seasonKey) {
					snm := sidecars.matchSeasonSidecarsWithDigest(asset.RelPath, asset.Parsed.SeasonNumber)
					jobKind := metadataJobKindForHints(snm.meta, snm.posters, snm.backdrops)
					if jobKind == jobs.KindSidecarImport || !s.cfg.DeferMetadataScrapeToSweeper {
						if jobKind == jobs.KindSidecarImport && snm.digest != "" {
							if containerDigests == nil {
								containerDigests = make(map[string]string)
							}
							containerDigests[asset.Parsed.SeasonCanonicalKey] = snm.digest
						}
						pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
							Kind:        jobKind,
							ResourceKey: seasonKey,
							Priority:    prioritySeasonMetadataImport,
							Payload: MetadataImportPayload{
								LibraryID:         libraryID,
								ItemID:            primaryRec.SeasonID,
								CanonicalKey:      asset.Parsed.SeasonCanonicalKey,
								Kind:              ItemKindSeason,
								RelPath:           asset.RelPath,
								SidecarMetadata:   snm.meta,
								SidecarPosters:    snm.posters,
								SidecarBackdrops:  snm.backdrops,
								SidecarStamps:     snm.stamps,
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
		}

		// Local NFO/artwork sidecars and subtitle/probe hints are persisted on
		// media_assets.local_ingest_hints and processed by AssetLocalIngestSweeper.
		// Only pure online TMDB scraping (when not deferred to MetadataScrapeSweeper)
		// enqueues a KindMetadataScrape job here.
		hasLocalSidecars := len(asset.SidecarMetadata) > 0 || len(asset.SidecarPosters) > 0 || len(asset.SidecarBackdrops) > 0
		if !hasLocalSidecars && !s.cfg.DeferMetadataScrapeToSweeper {
			for _, rec := range recs {
				canonicalKey := rec.CanonicalKey
				if canonicalKey == "" {
					canonicalKey = asset.Parsed.CanonicalKey
				}
				if workHasSidecar[canonicalKey] {
					continue
				}
				epNum := rec.EpisodeNumber
				if epNum <= 0 {
					epNum = asset.Parsed.EpisodeNumber
				}
				metaKey := formatWorkResourceKey(libraryID, canonicalKey)
				pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
					Kind:        jobs.KindMetadataScrape,
					ResourceKey: metaKey,
					Priority:    priorityMetadataImport,
					Payload: MetadataImportPayload{
						LibraryID:         libraryID,
						ItemID:            rec.ItemID,
						CanonicalKey:      canonicalKey,
						Kind:              asset.Parsed.Kind,
						RelPath:           asset.RelPath,
						SidecarHintsKnown: true,
						ExternalIDs:       asset.Parsed.ExternalIDs,
						SeriesTitle:       asset.Parsed.SeriesTitle,
						ReleaseYear:       int(asset.Parsed.ReleaseYear),
						SeasonNumber:      asset.Parsed.SeasonNumber,
						EpisodeNumber:     epNum,
					},
				})
			}
		}
	}

	if len(containerDigests) > 0 && filterContainerDigests != nil {
		changed, err := filterContainerDigests(containerDigests)
		if err != nil {
			return nil, err
		}
		kept := pendingJobs[:0]
		for _, req := range pendingJobs {
			if req.Kind == jobs.KindSidecarImport {
				if p, ok := req.Payload.(MetadataImportPayload); ok && (p.Kind == ItemKindSeries || p.Kind == ItemKindSeason) {
					if _, expected := containerDigests[p.CanonicalKey]; expected && !changed[p.CanonicalKey] {
						continue
					}
				}
			}
			kept = append(kept, req)
		}
		clear(pendingJobs[len(kept):])
		pendingJobs = kept
	}

	return pendingJobs, nil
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
