package ingest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/storage"
)

func fingerprintStorageFile(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	knownSize int64,
	captureHead bool,
) (string, int64, []byte, error) {
	if knownSize == 0 {
		fp, err := ComputeFingerprint(nil, 0)
		if err != nil {
			return "", 0, nil, fmt.Errorf("ingest: fingerprint %s: %w", relPath, err)
		}
		return fp, 0, nil, nil
	}
	ra, size, err := storage.OpenReaderAtWithKnownSize(ctx, backend, relPath, knownSize)
	if err != nil {
		return "", 0, nil, fmt.Errorf("ingest: open %s: %w", relPath, err)
	}
	var (
		fp    string
		head  []byte
		fpErr error
	)
	if captureHead {
		fp, head, fpErr = ComputeFingerprintWithHead(ra, size)
	} else {
		fp, fpErr = ComputeFingerprint(ra, size)
	}
	_ = ra.Close()
	if fpErr != nil {
		return "", 0, nil, fmt.Errorf("ingest: fingerprint %s: %w", relPath, fpErr)
	}
	return fp, size, head, nil
}

// reconcilePlan captures one bounded directory-grouped batch ready for move/rename
// matching, sidecar attachment, batched probing/upserts, and unchanged sidecar refresh.
type reconcilePlan struct {
	target            LibraryTarget
	cleanPrefix       string
	libraryWasEmpty   bool
	libraryTrulyEmpty bool
	changedTasks      []probeTask
	unchanged         []ExistingAsset
	sidecars          *sidecarIndex
	enqueuedParents   map[string]struct{}
	relocatedOld      map[string]struct{}
	seenIDs           *seenIDSet
	stats             *ScanStats
	touchedItemIDs    *touchedItemSet
}

// reconcileBatch executes fingerprint relocation matching, sidecar attachment,
// batched probing/upserts, and unchanged sidecar digest checks for one batch.
func (s *Scanner) reconcileBatch(ctx context.Context, plan reconcilePlan) error {
	changedTasks := plan.changedTasks
	sortProbeTasksIfNeeded(changedTasks)

	// 1. Bounded (size, partial_fingerprint) move/rename relocation.
	if !plan.libraryWasEmpty && len(changedTasks) > 0 {
		var err error
		changedTasks, err = s.relocateBatchAssets(ctx, &plan)
		if err != nil {
			return err
		}
	}

	// 2. Attach matching local sidecars and compute workHasSidecar.
	workHasSidecar := s.attachBatchSidecars(ctx, plan.target.Kind, changedTasks, plan.sidecars)

	// 3. Bounded worker pool probing and batched MVCC upserts.
	if len(changedTasks) > 0 {
		if err := s.probeAndUpsert(
			ctx,
			plan.target,
			plan.libraryTrulyEmpty,
			changedTasks,
			plan.sidecars,
			plan.enqueuedParents,
			workHasSidecar,
			plan.stats,
			plan.touchedItemIDs,
			plan.seenIDs,
		); err != nil {
			return err
		}
	}

	// 4. Refresh sidecars for unchanged and relocated media in this batch.
	if s.queue != nil && len(plan.unchanged) > 0 {
		if err := s.reconcileUnchangedSidecars(ctx, plan); err != nil {
			return err
		}
	}

	return nil
}

func (s *Scanner) relocateBatchAssets(ctx context.Context, plan *reconcilePlan) ([]probeTask, error) {
	changedTasks := plan.changedTasks
	toucher, canTouch := s.repo.(AssetToucher)
	var candTaskIndices []int
	for i, task := range changedTasks {
		if !task.existsAtPath {
			candTaskIndices = append(candTaskIndices, i)
			continue
		}
		if canTouch &&
			task.existing.AssetID > 0 &&
			task.existing.FileSize == task.entry.Size &&
			task.existing.Fingerprint != "" &&
			task.existing.ProbeSource != "" &&
			task.existing.ProbeSource != probe.SourcePending {
			candTaskIndices = append(candTaskIndices, i)
		}
	}
	if len(candTaskIndices) == 0 {
		return changedTasks, nil
	}

	type fpOutcome struct {
		fp   string
		size int64
		head []byte
		err  error
	}
	captureHead := s.cfg.HeadCache != nil || (s.cfg.SyncProbe && s.prober != nil)
	outcomes := make([]fpOutcome, len(candTaskIndices))
	workerCount := max(min(s.cfg.Workers, len(candTaskIndices)), 1)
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
				fp, size, head, fpErr := fingerprintStorageFile(ctx, plan.target.Backend, task.relPath, task.entry.Size, captureHead)
				if fpErr != nil {
					outcomes[pos] = fpOutcome{err: fpErr}
					continue
				}
				outcomes[pos] = fpOutcome{fp: fp, size: size, head: head}
			}
		}()
	}
	fpWG.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	seenKeys := make(map[fpSizeKey]struct{}, len(candTaskIndices))
	lookupKeys := make([]FingerprintSizeKey, 0, len(candTaskIndices))
	for pos, taskIdx := range candTaskIndices {
		if changedTasks[taskIdx].existsAtPath {
			continue
		}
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

	var byFPSize map[fpSizeKey][]ExistingAsset
	if len(lookupKeys) > 0 {
		cands, err := s.repo.LoadRelocationCandidates(ctx, plan.target.LibraryID, lookupKeys)
		if err != nil {
			return nil, fmt.Errorf("ingest: load relocation candidates for library %d: %w", plan.target.LibraryID, err)
		}
		if len(cands) > 0 {
			byFPSize = make(map[fpSizeKey][]ExistingAsset, len(cands))
			for _, cand := range cands {
				if cand.Fingerprint == "" {
					continue
				}
				if _, already := plan.relocatedOld[cand.RelPath]; already {
					continue
				}
				if plan.seenIDs != nil && plan.seenIDs.Has(cand.AssetID) {
					continue
				}
				k := fpSizeKey{fingerprint: cand.Fingerprint, fileSize: cand.FileSize}
				byFPSize[k] = append(byFPSize[k], cand)
			}
			for key, group := range byFPSize {
				if len(group) > 1 {
					slices.SortFunc(group, compareRelocationCandidate)
					byFPSize[key] = group
				}
			}
		}
	}

	candPosByTask := make(map[int]int, len(candTaskIndices))
	for pos, taskIdx := range candTaskIndices {
		candPosByTask[taskIdx] = pos
	}

	var (
		relocations        []RelocateRequest
		moved              []ExistingAsset
		touches            []TouchRequest
		touchedUnchanged   []ExistingAsset
		activeTouchedCount int
	)
	remainingTasks := changedTasks[:0]
	for idx, task := range changedTasks {
		if pos, isCand := candPosByTask[idx]; isCand {
			out := outcomes[pos]
			if out.err != nil {
				if isContextError(out.err) {
					return nil, out.err
				}
				plan.stats.Errors++
				continue
			}
			if task.existsAtPath {
				if out.size == task.entry.Size && out.fp == task.existing.Fingerprint {
					touches = append(touches, TouchRequest{
						AssetID: task.existing.AssetID,
						MtimeNS: task.entry.MtimeNS,
						ETag:    task.entry.ETag,
					})
					if isAssetActive(task.existing.Status) {
						activeTouchedCount++
					}
					plan.seenIDs.Add(task.existing.AssetID)
					if s.queue != nil {
						refreshed := task.existing
						refreshed.MtimeNS = task.entry.MtimeNS
						refreshed.ETag = task.entry.ETag
						refreshed.Status = "active"
						touchedUnchanged = append(touchedUnchanged, refreshed)
					}
					continue
				}
				task.fingerprint = out.fp
				task.headWindow = out.head
				remainingTasks = append(remainingTasks, task)
				continue
			}
			if out.size == task.entry.Size && len(byFPSize) > 0 {
				key := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
				cands := byFPSize[key]
				matchedIdx := -1
				for ci, cand := range cands {
					if cand.RelPath == task.relPath {
						continue
					}
					if !canRelocateAsset(plan.target.Kind, cand.RelPath, task.relPath) {
						continue
					}
					if cand.Status != "missing" {
						_, statErr := plan.target.Backend.Stat(ctx, cand.RelPath)
						if statErr == nil {
							// Source path still exists on storage; treat as copy, not move.
							continue
						}
						if isContextError(statErr) {
							return nil, statErr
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
					byFPSize[key] = append(cands[:matchedIdx], cands[matchedIdx+1:]...)
					plan.relocatedOld[cand.RelPath] = struct{}{}
					plan.seenIDs.Add(cand.AssetID)
					taskParsed := parsePathClean(plan.target.Kind, task.relPath)
					relocations = append(relocations, RelocateRequest{
						AssetID:    cand.AssetID,
						NewRelPath: task.relPath,
						MtimeNS:    task.entry.MtimeNS,
						ETag:       task.entry.ETag,
						SourceKey:  taskParsed.CanonicalKey,
					})
					if s.queue != nil {
						cand.RelPath = task.relPath
						cand.MtimeNS = task.entry.MtimeNS
						moved = append(moved, cand)
					}
					continue
				}
			}
			task.fingerprint = out.fp
			task.headWindow = out.head
		}
		remainingTasks = append(remainingTasks, task)
	}
	clear(changedTasks[len(remainingTasks):])
	changedTasks = remainingTasks

	if len(touches) > 0 {
		restoredRecs, err := toucher.TouchAssets(ctx, plan.target.LibraryID, touches)
		if err != nil {
			return nil, fmt.Errorf("ingest: touch assets for library %d: %w", plan.target.LibraryID, err)
		}
		plan.stats.UnchangedSkipped += activeTouchedCount
		plan.stats.Relocated += len(restoredRecs)
		for _, rec := range restoredRecs {
			plan.touchedItemIDs.add(rec.ItemID)
			plan.touchedItemIDs.addAsset(rec.AssetID)
			plan.seenIDs.Add(rec.AssetID)
		}
		plan.unchanged = append(plan.unchanged, touchedUnchanged...)
	}

	if len(relocations) > 0 {
		relocRecords, err := s.repo.RelocateAssets(ctx, plan.target.LibraryID, relocations)
		if err != nil {
			return nil, fmt.Errorf("ingest: relocate assets for library %d: %w", plan.target.LibraryID, err)
		}
		plan.stats.Relocated += len(relocRecords)
		for _, rec := range relocRecords {
			plan.touchedItemIDs.add(rec.ItemID)
			plan.touchedItemIDs.addAsset(rec.AssetID)
			plan.seenIDs.Add(rec.AssetID)
		}
		// The media bytes and revision are unchanged, but the sidecar paths are not.
		plan.unchanged = append(plan.unchanged, moved...)
	}
	return changedTasks, nil
}

func compareRelocationCandidate(a, b ExistingAsset) int {
	aMissing := a.Status == "missing"
	bMissing := b.Status == "missing"
	if aMissing != bMissing {
		if aMissing {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(a.AssetID, b.AssetID), strings.Compare(a.RelPath, b.RelPath))
}

func (s *Scanner) attachBatchSidecars(
	ctx context.Context,
	libraryKind string,
	changedTasks []probeTask,
	sidecars *sidecarIndex,
) map[string]bool {
	if sidecars.isEmpty() || len(changedTasks) == 0 {
		return nil
	}
	workHasSidecar := make(map[string]bool)
	attachRange := func(start, end int, localHasSidecar map[string]bool) {
		sc := newSidecarScratch()
		for i := start; i < end; i++ {
			if ctx.Err() != nil {
				return
			}
			t := &changedTasks[i]
			t.sidecarSubtitles, t.sidecarMetadata, t.sidecarPosters, t.sidecarBackdrops, t.sidecarStamps, t.sidecarDigest = sidecars.matchAllForChanged(t.relPath, sc)
			if len(t.sidecarMetadata) > 0 || len(t.sidecarPosters) > 0 || len(t.sidecarBackdrops) > 0 {
				t.parsed = parsePathClean(libraryKind, t.relPath)
				t.hasParsed = true
				localHasSidecar[t.parsed.CanonicalKey] = true
			}
			if t.existsAtPath && t.existing.SidecarDigest != "" && t.existing.MediaRevision > 0 && t.existing.LocalIngestRevision >= t.existing.MediaRevision {
				if !t.hasParsed {
					t.parsed = parsePathClean(libraryKind, t.relPath)
					t.hasParsed = true
				}
				if t.existing.SourceKey == "" || t.existing.SourceKey == t.parsed.CanonicalKey {
					prevMeta, prevSub, hasPrev := parseCombinedSidecarDigest(t.existing.SidecarDigest)
					newMeta, newSub, _ := parseCombinedSidecarDigest(t.sidecarDigest)
					if hasPrev {
						if prevMeta != "" && newMeta == prevMeta {
							t.skipMetaLocalIngest = true
						}
						if prevSub != "" && newSub == prevSub && len(t.sidecarSubtitles) > 0 {
							t.skipSubLocalIngest = true
						}
					}
				}
			}
			if sidecars.hasParentContainerSidecars(t.relPath) {
				if !t.hasParsed {
					t.parsed = parsePathClean(libraryKind, t.relPath)
					t.hasParsed = true
				}
				if t.parsed.Kind == ItemKindEpisode {
					if sMeta, sPosters, sBackdrops := sidecars.matchSeriesSidecars(t.relPath); len(sMeta) > 0 || len(sPosters) > 0 || len(sBackdrops) > 0 {
						t.seriesHasLocalSidecar = true
					}
					if snMeta, snPosters, snBackdrops := sidecars.matchSeasonSidecars(t.relPath, t.parsed.SeasonNumber); len(snMeta) > 0 || len(snPosters) > 0 || len(snBackdrops) > 0 {
						t.seasonHasLocalSidecar = true
					}
				}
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
	return workHasSidecar
}

func buildUnchangedAssetSidecarJobs(
	target LibraryTarget,
	sidecars *sidecarIndex,
	sc *sidecarScratch,
	prev ExistingAsset,
	sidecarJobs *[]jobs.EnqueueRequest,
	digestUpdates *[]SidecarDigestUpdate,
) {
	rel := prev.RelPath
	if prev.ItemID <= 0 {
		return
	}

	var (
		metaPaths, posterPaths, backdropPaths, subPaths []string
		metaStamps, subStamps                           map[string]SidecarFileStamp
		maxMetaMtime                                    int64
		metaDigest, subDigest                           string
	)
	if !sidecars.isEmpty() {
		metaPaths, posterPaths, backdropPaths, metaStamps, maxMetaMtime, metaDigest = sidecars.matchMediaSidecarsWithStamps(rel, sc)
		subPaths, subStamps, _, subDigest = sidecars.matchSubtitlesWithStamps(rel, sc)
	}
	currentDigest := formatCombinedSidecarDigest(metaDigest, subDigest)
	if currentDigest == prev.SidecarDigest {
		return
	}

	prevMetaDigest, prevSubDigest, hasPrevDigest := parseCombinedSidecarDigest(prev.SidecarDigest)
	metaChanged := (hasPrevDigest && metaDigest != prevMetaDigest) || (!hasPrevDigest && maxMetaMtime > prev.MtimeNS)
	if metaChanged && (len(metaPaths) > 0 || len(posterPaths) > 0 || len(backdropPaths) > 0) {
		parsed := parsePathClean(target.Kind, rel)
		metaKey := formatSidecarMetaKey(target.LibraryID, prev.ItemID, metaDigest)
		*sidecarJobs = append(*sidecarJobs, jobs.EnqueueRequest{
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
				SidecarStamps:     metaStamps,
				SidecarHintsKnown: true,
				ExternalIDs:       parsed.ExternalIDs,
				SeriesTitle:       parsed.SeriesTitle,
				ReleaseYear:       int(parsed.ReleaseYear),
				SeasonNumber:      parsed.SeasonNumber,
				EpisodeNumber:     parsed.EpisodeNumber,
			},
		})
	}

	if subDigest != prevSubDigest {
		if subPaths == nil {
			subPaths = []string{}
		}
		rev := prev.MediaRevision
		if rev < 1 {
			rev = 1
		}
		subKey := formatAssetRevKey(target.LibraryID, prev.AssetID, rel, rev) + ":sub:" + subDigest
		*sidecarJobs = append(*sidecarJobs, jobs.EnqueueRequest{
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
				SidecarStamps:    subStamps,
				SubtitleDigest:   subDigest,
			},
		})
	}

	if prev.AssetID > 0 {
		*digestUpdates = append(*digestUpdates, SidecarDigestUpdate{
			AssetID:       prev.AssetID,
			SidecarDigest: currentDigest,
		})
	}
}

func (s *Scanner) reconcileUnchangedSidecars(ctx context.Context, plan reconcilePlan) error {
	unchanged := plan.unchanged
	if len(unchanged) == 0 {
		return nil
	}

	// Pass 1: Filter to only assets whose deterministic sidecar digest actually
	// changed before inspecting or resolving ItemID, keeping unchanged rescans
	// strictly join-free and zero-query.
	var dirty []ExistingAsset
	if len(unchanged) >= 256 && s.cfg.Workers > 1 && !plan.sidecars.isEmpty() {
		type workerOut struct {
			dirty []ExistingAsset
			err   error
		}
		workerCount := min(s.cfg.Workers, (len(unchanged)+127)/128)
		outs := make([]workerOut, workerCount)
		chunkSize := (len(unchanged) + workerCount - 1) / workerCount
		var wg sync.WaitGroup
		for w := 0; w < workerCount; w++ {
			start := w * chunkSize
			if start >= len(unchanged) {
				break
			}
			end := min(start+chunkSize, len(unchanged))
			wg.Add(1)
			go func(idx, st, en int) {
				defer wg.Done()
				sc := newSidecarScratch()
				var localDirty []ExistingAsset
				for i := st; i < en; i++ {
					if i&63 == 0 {
						if err := ctx.Err(); err != nil {
							outs[idx].err = err
							return
						}
					}
					prev := unchanged[i]
					if plan.cleanPrefix != "" && plan.cleanPrefix == prev.RelPath {
						continue
					}
					if plan.sidecars.combinedDigestMatches(prev.RelPath, prev.SidecarDigest, sc) {
						continue
					}
					localDirty = append(localDirty, prev)
				}
				outs[idx].dirty = localDirty
			}(w, start, end)
		}
		wg.Wait()

		for _, o := range outs {
			if o.err != nil {
				return o.err
			}
			if len(o.dirty) > 0 {
				dirty = append(dirty, o.dirty...)
			}
		}
	} else {
		var sc *sidecarScratch
		if !plan.sidecars.isEmpty() {
			sc = newSidecarScratch()
		}
		for _, prev := range unchanged {
			if err := ctx.Err(); err != nil {
				return err
			}
			if plan.cleanPrefix != "" && plan.cleanPrefix == prev.RelPath {
				continue
			}
			if plan.sidecars.combinedDigestMatches(prev.RelPath, prev.SidecarDigest, sc) {
				continue
			}
			dirty = append(dirty, prev)
		}
	}

	if len(dirty) == 0 {
		return nil
	}

	// Pass 2: Lazily batch-resolve primary ItemIDs only for digest-changed assets
	// whose ItemID was not populated by join-free LoadExistingAssetsByPaths.
	var missingItemAssetIDs []int64
	for i := range dirty {
		if dirty[i].ItemID <= 0 && dirty[i].AssetID > 0 {
			missingItemAssetIDs = append(missingItemAssetIDs, dirty[i].AssetID)
		}
	}
	if len(missingItemAssetIDs) > 0 {
		if resolver, ok := s.repo.(AssetPrimaryItemResolver); ok {
			resolved, err := resolver.ResolveAssetPrimaryItemIDs(ctx, missingItemAssetIDs)
			if err != nil {
				return fmt.Errorf("ingest: resolve primary item IDs for library %d: %w", plan.target.LibraryID, err)
			}
			for i := range dirty {
				if dirty[i].ItemID <= 0 && dirty[i].AssetID > 0 {
					dirty[i].ItemID = resolved[dirty[i].AssetID]
				}
			}
		}
	}

	// Pass 3: Build sidecar refresh jobs and digest updates for dirty assets.
	var (
		sidecarJobs   []jobs.EnqueueRequest
		digestUpdates []SidecarDigestUpdate
	)
	var sc *sidecarScratch
	if !plan.sidecars.isEmpty() {
		sc = newSidecarScratch()
	}
	for _, prev := range dirty {
		if err := ctx.Err(); err != nil {
			return err
		}
		buildUnchangedAssetSidecarJobs(plan.target, plan.sidecars, sc, prev, &sidecarJobs, &digestUpdates)
	}

	if len(sidecarJobs) == 0 && len(digestUpdates) == 0 {
		return nil
	}

	if _, isTxQueue := s.queue.(jobs.TxBatchEnqueuer); isTxQueue {
		inserted, err := s.repo.UpdateSidecarDigestsWithQueue(ctx, plan.target.LibraryID, digestUpdates, s.queue, sidecarJobs)
		if err != nil {
			return fmt.Errorf("ingest: update sidecar digests and enqueue jobs for library %d: %w", plan.target.LibraryID, err)
		}
		plan.stats.JobsEnqueued += inserted
		return nil
	}
	if len(sidecarJobs) > 0 {
		if err := s.enqueueJobs(ctx, plan.target.LibraryID, sidecarJobs, plan.stats); err != nil {
			return err
		}
	}
	if len(digestUpdates) > 0 {
		if err := s.repo.UpdateSidecarDigests(ctx, plan.target.LibraryID, digestUpdates); err != nil {
			return fmt.Errorf("ingest: update sidecar digests for library %d: %w", plan.target.LibraryID, err)
		}
	}
	return nil
}
