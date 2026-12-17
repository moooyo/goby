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
				records, inserted, err := s.repo.UpsertBatchWithQueue(
					ctx,
					target.LibraryID,
					IngestBatch{Assets: batch, LibraryWasEmpty: libraryTrulyEmpty, DeferMetadataScrape: s.cfg.DeferMetadataScrapeToSweeper},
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

			pendingJobs, err := s.upsertBatchAndBuildJobs(ctx, target.LibraryID, libraryTrulyEmpty, batch, sidecars, enqueuedParents, workHasSidecar, stats, touchedItemIDs, seenIDs)
			if err != nil {
				flushErr = err
				cancelWorkers()
				continue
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

	batchParents := make(map[string]struct{})
	pendingJobs := s.buildBatchJobs(libraryID, assets, records, sidecars, enqueuedParents, batchParents, workHasSidecar)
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
					jobKind := metadataJobKindForHints(sMeta, sPosters, sBackdrops)
					if jobKind == jobs.KindSidecarImport || !s.cfg.DeferMetadataScrapeToSweeper {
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
			}

			if primaryRec.SeasonID > 0 && asset.Parsed.SeasonCanonicalKey != "" {
				seasonKey := formatWorkResourceKey(libraryID, asset.Parsed.SeasonCanonicalKey)
				if !seenParent(seasonKey) {
					snMeta, snPosters, snBackdrops := sidecars.matchSeasonSidecars(asset.RelPath, asset.Parsed.SeasonNumber)
					jobKind := metadataJobKindForHints(snMeta, snPosters, snBackdrops)
					if jobKind == jobs.KindSidecarImport || !s.cfg.DeferMetadataScrapeToSweeper {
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
		}

		// Partition per-work metadata work: local NFO/artwork sidecars coalesce into
		// the asset's single KindAssetLocalIngest job (1 disk wake-up), while pure
		// online TMDB scraping remains an independent KindMetadataScrape job.
		hasLocalSidecars := len(asset.SidecarMetadata) > 0 || len(asset.SidecarPosters) > 0 || len(asset.SidecarBackdrops) > 0
		var sidecarItems []MetadataImportPayload
		for _, rec := range recs {
			canonicalKey := rec.CanonicalKey
			if canonicalKey == "" {
				canonicalKey = asset.Parsed.CanonicalKey
			}
			epNum := rec.EpisodeNumber
			if epNum <= 0 {
				epNum = asset.Parsed.EpisodeNumber
			}
			if hasLocalSidecars {
				sidecarItems = append(sidecarItems, MetadataImportPayload{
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
				})
				continue
			}
			if workHasSidecar[canonicalKey] || s.cfg.DeferMetadataScrapeToSweeper {
				// Either another version/part has local sidecars or online metadata
				// scraping is deferred to MetadataScrapeSweeper via catalog_items.metadata_scrape_pending.
				continue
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

		// Collect embedded subtitle stream indices (from inline SyncProbe) excluding
		// Matroska PGS tracks, which stream on-demand via goby.idx.v2.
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

		// Coalesce all local-disk work for this physical asset revision (Rust probe,
		// embedded + sidecar subtitle/font extraction, chapter/marker analysis, and
		// local NFO/artwork import) into ONE KindAssetLocalIngest job claim.
		// When DeferProbeOnlyToSweeper is enabled, pure probe-only assets without
		// walk-discovered sidecars are left for AssetLocalIngestSweeper via
		// media_assets.(local_ingest_revision < media_revision) to avoid flooding
		// the jobs table during large initial scans.
		needsProbe := asset.Facts.ProbeSource == probe.SourcePending
		hasSidecarOrEmbedded := len(embeddedSubIndices) > 0 || len(asset.SidecarSubtitles) > 0 || len(sidecarItems) > 0
		if (needsProbe && !s.cfg.DeferProbeOnlyToSweeper) || hasSidecarOrEmbedded {
			prio := priorityProbeMedia
			if len(sidecarItems) > 0 {
				prio = priorityMetadataImport
			} else if len(embeddedSubIndices) > 0 || len(asset.SidecarSubtitles) > 0 {
				prio = prioritySubtitleExtract
			}
			assetKey := formatAssetRevKey(libraryID, primaryRec.AssetID, asset.RelPath, rev)
			pendingJobs = append(pendingJobs, jobs.EnqueueRequest{
				Kind:        jobs.KindAssetLocalIngest,
				ResourceKey: assetKey,
				Priority:    prio,
				Payload: AssetLocalIngestPayload{
					LibraryID:             libraryID,
					AssetID:               primaryRec.AssetID,
					ItemID:                primaryRec.ItemID,
					RelPath:               asset.RelPath,
					MediaRevision:         rev,
					NeedsProbe:            needsProbe,
					EmbeddedStreamIndices: embeddedSubIndices,
					SidecarSubtitles:      asset.SidecarSubtitles,
					SidecarItems:          sidecarItems,
				},
			})
		}
	}

	return pendingJobs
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
