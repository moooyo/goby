package ingest

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/core/jobs"
)

// partitionPlan captures one bounded directory-aligned partition emitted by
// Stage 1 for Stage 2 in-memory planning/matching and Stage 3 batch persistence.
type partitionPlan struct {
	target          LibraryTarget
	cleanPrefix     string
	libraryWasEmpty bool
	relocRepo       RelocationRepository
	scopedRepo      ScopedAssetRepository
	changedTasks    []probeTask
	readyDirs       []*dirBuffer
	unchanged       []ExistingAsset
	localMissing    []ExistingAsset
	sidecars        *sidecarIndex
	enqueuedParents map[string]struct{}
	relocatedOld    map[string]struct{}
	stats           *ScanStats
	touchedItemIDs  *touchedItemSet
}

// reconcilePartition executes Stage 2 (fingerprint relocation matching + sidecar
// attachment) and Stage 3 (batched probing/upserts + unchanged sidecar refresh)
// for a single bounded partition.
func (s *Scanner) reconcilePartition(ctx context.Context, plan partitionPlan) error {
	changedTasks := plan.changedTasks
	sortProbeTasksIfNeeded(changedTasks)

	// Stage 2a: Bounded fingerprint-based move/rename relocation.
	if plan.relocRepo != nil && !plan.libraryWasEmpty && len(changedTasks) > 0 {
		var err error
		changedTasks, err = s.relocatePartitionAssets(ctx, plan, changedTasks)
		if err != nil {
			return err
		}
	}

	// Stage 2b: Attach matching local sidecars and compute workHasSidecar.
	workHasSidecar := s.attachPartitionSidecars(ctx, plan.target.Kind, changedTasks, plan.sidecars)

	// Stage 3a: Bounded worker pool probing and batched MVCC upserts.
	if len(changedTasks) > 0 {
		if err := s.probeAndUpsert(
			ctx,
			plan.target,
			changedTasks,
			plan.sidecars,
			plan.enqueuedParents,
			workHasSidecar,
			plan.stats,
			plan.touchedItemIDs,
		); err != nil {
			return err
		}
	}

	// Stage 3b: Sidecar change detection for unchanged media files in this partition.
	if s.queue != nil {
		if err := s.reconcileUnchangedSidecars(ctx, plan); err != nil {
			return err
		}
	}

	return nil
}

func (s *Scanner) relocatePartitionAssets(
	ctx context.Context,
	plan partitionPlan,
	changedTasks []probeTask,
) ([]probeTask, error) {
	localMissingPaths := make(map[string]struct{}, len(plan.localMissing))
	missingBySize := make(map[int64]int, len(plan.localMissing))
	missingByFPSize := make(map[fpSizeKey][]ExistingAsset, len(plan.localMissing))
	for _, ex := range plan.localMissing {
		if ex.Fingerprint == "" {
			continue
		}
		if _, already := plan.relocatedOld[ex.RelPath]; already {
			continue
		}
		localMissingPaths[ex.RelPath] = struct{}{}
		key := fpSizeKey{fingerprint: ex.Fingerprint, fileSize: ex.FileSize}
		missingByFPSize[key] = append(missingByFPSize[key], ex)
		missingBySize[ex.FileSize]++
	}

	needsCrossDirLookup := plan.scopedRepo != nil
	var candTaskIndices []int
	for i, task := range changedTasks {
		if task.existsAtPath {
			continue
		}
		if needsCrossDirLookup || missingBySize[task.entry.Size] > 0 {
			candTaskIndices = append(candTaskIndices, i)
		}
	}
	if len(candTaskIndices) == 0 {
		return changedTasks, nil
	}

	type fpOutcome struct {
		fp   string
		size int64
		err  error
	}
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
				ra, size, openErr := plan.target.Backend.OpenReaderAt(ctx, task.relPath)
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
		return nil, err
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
			extraCands, err := plan.scopedRepo.LoadRelocationCandidates(ctx, plan.target.LibraryID, lookupKeys)
			if err != nil {
				return nil, fmt.Errorf("ingest: load relocation candidates for library %d: %w", plan.target.LibraryID, err)
			}
			for _, cand := range extraCands {
				if cand.Fingerprint == "" {
					continue
				}
				if _, already := plan.relocatedOld[cand.RelPath]; already {
					continue
				}
				if _, inLocal := localMissingPaths[cand.RelPath]; inLocal {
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
			slices.SortFunc(cands, compareRelocationCandidate)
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
					return nil, out.err
				}
				plan.stats.Errors++
				continue
			}
			if out.size == task.entry.Size {
				key := fpSizeKey{fingerprint: out.fp, fileSize: out.size}
				cands := missingByFPSize[key]
				matchedIdx := -1
				for ci, cand := range cands {
					if cand.RelPath == task.relPath {
						continue
					}
					if !canRelocateAsset(plan.target.Kind, cand.RelPath, task.relPath) {
						continue
					}
					_, confirmedLocalMissing := localMissingPaths[cand.RelPath]
					if cand.Status != "missing" && !confirmedLocalMissing {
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
					missingByFPSize[key] = append(cands[:matchedIdx], cands[matchedIdx+1:]...)
					missingBySize[out.size]--
					plan.relocatedOld[cand.RelPath] = struct{}{}
					taskParsed := parsePathClean(plan.target.Kind, task.relPath)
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
		relocRecords, err := plan.relocRepo.RelocateAssets(ctx, plan.target.LibraryID, relocations)
		if err != nil {
			return nil, fmt.Errorf("ingest: relocate assets for library %d: %w", plan.target.LibraryID, err)
		}
		plan.stats.Relocated += len(relocRecords)
		for _, rec := range relocRecords {
			plan.touchedItemIDs.add(rec.ItemID)
		}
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

func (s *Scanner) attachPartitionSidecars(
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
			t.sidecarSubtitles, t.sidecarMetadata, t.sidecarPosters, t.sidecarBackdrops, t.sidecarDigest = sidecars.matchAllForChanged(t.relPath, sc)
			if len(t.sidecarMetadata) > 0 || len(t.sidecarPosters) > 0 || len(t.sidecarBackdrops) > 0 {
				t.parsed = parsePathClean(libraryKind, t.relPath)
				t.hasParsed = true
				localHasSidecar[t.parsed.CanonicalKey] = true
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

func checkUnchangedAssetSidecars(
	target LibraryTarget,
	cleanPrefix string,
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
	if cleanPrefix != "" && cleanPrefix == rel {
		return
	}
	if sidecars.isEmpty() {
		if prev.SidecarDigest == "" {
			return
		}
		if prev.AssetID > 0 {
			*digestUpdates = append(*digestUpdates, SidecarDigestUpdate{
				AssetID:       prev.AssetID,
				SidecarDigest: "",
			})
		}
		return
	}
	if sidecars.combinedDigestMatches(rel, prev.SidecarDigest, sc) {
		return
	}

	metaPaths, posterPaths, backdropPaths, maxMetaMtime, metaDigest := sidecars.matchMediaSidecarsWithScratch(rel, sc)
	subPaths, maxSubMtime, subDigest := sidecars.matchSubtitlesWithScratch(rel, sc)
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
		subKey := formatSidecarSubKey(target.LibraryID, rel, subDigest)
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

func (s *Scanner) reconcileUnchangedSidecars(ctx context.Context, plan partitionPlan) error {
	totalUnchanged := len(plan.unchanged)
	for _, d := range plan.readyDirs {
		totalUnchanged += len(d.unchanged)
	}
	if totalUnchanged == 0 {
		return nil
	}

	var (
		sidecarJobs   []jobs.EnqueueRequest
		digestUpdates []SidecarDigestUpdate
	)

	if totalUnchanged >= 256 && s.cfg.Workers > 1 && !plan.sidecars.isEmpty() {
		type workerOut struct {
			jobs    []jobs.EnqueueRequest
			updates []SidecarDigestUpdate
			err     error
		}
		workerCount := min(s.cfg.Workers, (totalUnchanged+127)/128)
		outs := make([]workerOut, workerCount)
		var wg sync.WaitGroup

		if len(plan.unchanged) == 0 && len(plan.readyDirs) > 1 {
			// Partition dirBuffers across workers in order without copying ExistingAsset structs.
			targetPerWorker := (totalUnchanged + workerCount - 1) / workerCount
			dirStart := 0
			for w := 0; w < workerCount && dirStart < len(plan.readyDirs); w++ {
				dirEnd := dirStart
				acc := 0
				for dirEnd < len(plan.readyDirs) {
					n := len(plan.readyDirs[dirEnd].unchanged)
					if dirEnd > dirStart && acc+n > targetPerWorker && w < workerCount-1 {
						break
					}
					acc += n
					dirEnd++
				}
				if w == workerCount-1 {
					dirEnd = len(plan.readyDirs)
				}
				dirs := plan.readyDirs[dirStart:dirEnd]
				dirStart = dirEnd
				wg.Add(1)
				go func(idx int, chunk []*dirBuffer) {
					defer wg.Done()
					sc := newSidecarScratch()
					var localJobs []jobs.EnqueueRequest
					var localUpdates []SidecarDigestUpdate
					checked := 0
					for _, d := range chunk {
						for _, prev := range d.unchanged {
							if checked&63 == 0 {
								if err := ctx.Err(); err != nil {
									outs[idx].err = err
									return
								}
							}
							checked++
							checkUnchangedAssetSidecars(plan.target, plan.cleanPrefix, plan.sidecars, sc, prev, &localJobs, &localUpdates)
						}
					}
					outs[idx].jobs = localJobs
					outs[idx].updates = localUpdates
				}(w, dirs)
			}
		} else {
			// Single large flat directory or root delta slice: slice directly with zero copy.
			var flat []ExistingAsset
			if len(plan.unchanged) == 0 && len(plan.readyDirs) == 1 {
				flat = plan.readyDirs[0].unchanged
			} else if len(plan.readyDirs) == 0 {
				flat = plan.unchanged
			} else {
				flat = make([]ExistingAsset, 0, totalUnchanged)
				flat = append(flat, plan.unchanged...)
				for _, d := range plan.readyDirs {
					flat = append(flat, d.unchanged...)
				}
			}
			chunkSize := (len(flat) + workerCount - 1) / workerCount
			for w := 0; w < workerCount; w++ {
				start := w * chunkSize
				if start >= len(flat) {
					break
				}
				end := min(start+chunkSize, len(flat))
				wg.Add(1)
				go func(idx, st, en int) {
					defer wg.Done()
					sc := newSidecarScratch()
					var localJobs []jobs.EnqueueRequest
					var localUpdates []SidecarDigestUpdate
					for i := st; i < en; i++ {
						if i&63 == 0 {
							if err := ctx.Err(); err != nil {
								outs[idx].err = err
								return
							}
						}
						checkUnchangedAssetSidecars(plan.target, plan.cleanPrefix, plan.sidecars, sc, flat[i], &localJobs, &localUpdates)
					}
					outs[idx].jobs = localJobs
					outs[idx].updates = localUpdates
				}(w, start, end)
			}
		}
		wg.Wait()

		for _, o := range outs {
			if o.err != nil {
				return o.err
			}
			if len(o.jobs) > 0 {
				sidecarJobs = append(sidecarJobs, o.jobs...)
			}
			if len(o.updates) > 0 {
				digestUpdates = append(digestUpdates, o.updates...)
			}
		}
	} else {
		var sc *sidecarScratch
		if !plan.sidecars.isEmpty() {
			sc = newSidecarScratch()
		}
		for _, prev := range plan.unchanged {
			if err := ctx.Err(); err != nil {
				return err
			}
			checkUnchangedAssetSidecars(plan.target, plan.cleanPrefix, plan.sidecars, sc, prev, &sidecarJobs, &digestUpdates)
		}
		for _, d := range plan.readyDirs {
			for _, prev := range d.unchanged {
				if err := ctx.Err(); err != nil {
					return err
				}
				checkUnchangedAssetSidecars(plan.target, plan.cleanPrefix, plan.sidecars, sc, prev, &sidecarJobs, &digestUpdates)
			}
		}
	}

	if len(sidecarJobs) == 0 && len(digestUpdates) == 0 {
		return nil
	}

	atomicDigestRepo, isAtomicDigest := s.repo.(AtomicSidecarDigestRepository)
	_, isTxQueue := s.queue.(jobs.TxBatchEnqueuer)
	if isAtomicDigest && isTxQueue {
		inserted, err := atomicDigestRepo.UpdateSidecarDigestsWithQueue(ctx, plan.target.LibraryID, digestUpdates, s.queue, sidecarJobs)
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
		if digestRepo, ok := s.repo.(SidecarDigestRepository); ok {
			if err := digestRepo.UpdateSidecarDigests(ctx, plan.target.LibraryID, digestUpdates); err != nil {
				return fmt.Errorf("ingest: update sidecar digests for library %d: %w", plan.target.LibraryID, err)
			}
		}
	}
	return nil
}
