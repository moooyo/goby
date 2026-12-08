package library

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/media"
)

var errScanBatchFallback = errors.New("fresh media batch fell back to individual publication")

type readyProbeWork struct {
	work   *scanProbePending
	result scanProbeResult
}

type preparedInlineSubtitle struct {
	entry *scannedSubtitle
	path  string // OS-native path relative to library root (state.opened)
}

type preparedBatchMedia struct {
	ready                      readyProbeWork
	pubIO                      *PrimaryRootIO
	id                         string
	path                       string
	relative                   string
	fullPath                   string
	itemType                   string
	parentID                   string
	name                       string
	sortName                   string
	overview                   string
	indexNumber                int
	parentIndex                int
	mediaJSON                  []byte
	local                      localMetadata
	deferred                   scanMetadataImport
	nfoProof                   *scannedNFOProof
	seek                       bool
	audioTiming                bool
	dolbyVision                []int
	hasMusicSource             bool
	deferEmbeddedArtwork       bool
	inlineAbsentEmbedded       bool
	knownNoDiskSubtitles       bool
	knownNoDiskBitmapSubtitles bool
	knownNoDiskImages          bool
	inlineSubtitleDir          string
	inlineSubtitleDirInfo      os.FileInfo
	inlineSubtitles            []preparedInlineSubtitle
	inlineSubtitlesPublished   bool
}

func (item *preparedBatchMedia) closeInlineSubtitles() error {
	if len(item.inlineSubtitles) == 0 {
		return nil
	}
	var closeErr error
	for _, sub := range item.inlineSubtitles {
		if sub.entry != nil && sub.entry.file != nil {
			if err := sub.entry.file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				closeErr = errors.Join(closeErr, err)
			}
			sub.entry.file = nil
		}
	}
	item.inlineSubtitles = nil
	return closeErr
}

func (item *preparedBatchMedia) closePubIO() error {
	subErr := item.closeInlineSubtitles()
	if item.pubIO == nil {
		return subErr
	}
	err := closeScanPublicationIO(item.pubIO)
	item.pubIO = nil
	if item.ready.work != nil && item.ready.work.input != nil && item.ready.work.input.primary != nil {
		item.ready.work.input.primary.publicationIO = nil
	}
	return errors.Join(subErr, err)
}

// acceptWorkBatch publishes one or more completed probes from the bounded window.
// Single ready items take the existing single-item path with zero overhead;
// multiple simultaneously ready fresh items share one owned write transaction.
func (window *scanProbeWindow) acceptWorkBatch(ready []readyProbeWork) (resultErr error) {
	if len(ready) == 0 {
		return nil
	}
	if len(ready) == 1 {
		if err := window.publishWork(ready[0].work, ready[0].result); err != nil {
			return err
		}
		if ready[0].work.dir != nil {
			return window.state.tryFinalizeDirectory(ready[0].work.dir)
		}
		return nil
	}
	state := window.state
	var batch []*preparedBatchMedia
	var existingBatch []*preparedBatchMedia
	var singles []readyProbeWork
	// Track every popped input so any early return or failure reliably closes
	// pre-opened publication IOs, retires unconsumed descriptors, and releases
	// directory lease refcounts.
	unretired := make(map[*scanProbePending]struct{}, len(ready))
	for _, entry := range ready {
		if entry.work != nil {
			unretired[entry.work] = struct{}{}
		}
	}
	defer func() {
		for _, p := range batch {
			resultErr = errors.Join(resultErr, p.closePubIO())
		}
		for _, p := range existingBatch {
			resultErr = errors.Join(resultErr, p.closePubIO())
		}
		if len(unretired) > 0 {
			if resultErr != nil {
				window.cancel()
			}
			for _, entry := range ready {
				work := entry.work
				if work == nil {
					continue
				}
				if _, stillOwned := unretired[work]; !stillOwned {
					continue
				}
				delete(unretired, work)
				if work.input != nil {
					resultErr = errors.Join(resultErr, work.input.close())
				}
				if work.dir != nil {
					work.dir.pendingFiles--
				}
			}
		}
	}()
	seenRelatives := make(map[string]bool, len(ready))
	seenExistingIDs := make(map[string]bool, len(ready))
	for _, entry := range ready {
		work, result := entry.work, entry.result
		if result.err != nil || work.input == nil || work.input.primary == nil || work.input.authority == nil ||
			work.input.unchanged {
			singles = append(singles, entry)
			continue
		}
		if !scanProbeFactsFit(struct {
			Stored storedFile
			Info   media.Info
		}{work.input.stored, result.info}, scanProbeFactsBytes) {
			singles = append(singles, entry)
			continue
		}
		rel := filepath.ToSlash(work.path)
		if seenRelatives[rel] {
			singles = append(singles, entry)
			continue
		}
		if work.input.stored.id != "" {
			if seenExistingIDs[work.input.stored.id] {
				singles = append(singles, entry)
				continue
			}
			prepared, ok, err := state.prepareExistingBatchMediaItem(entry)
			if err != nil {
				return err
			}
			if !ok {
				singles = append(singles, entry)
				continue
			}
			seenRelatives[rel] = true
			seenExistingIDs[work.input.stored.id] = true
			existingBatch = append(existingBatch, prepared)
			continue
		}
		prepared, ok, err := state.prepareBatchMediaItem(entry)
		if err != nil {
			return err
		}
		if !ok {
			singles = append(singles, entry)
			continue
		}
		seenRelatives[rel] = true
		batch = append(batch, prepared)
	}
	if len(batch) == 1 {
		// Only one item qualified for batching; retire its pre-opened pubIO and
		// fall through to the standard single-item publisher.
		pubErr := batch[0].closePubIO()
		sole := batch[0].ready
		batch = nil
		if pubErr != nil {
			return pubErr
		}
		singles = append(singles, sole)
	}
	if len(existingBatch) == 1 {
		pubErr := existingBatch[0].closePubIO()
		sole := existingBatch[0].ready
		existingBatch = nil
		if pubErr != nil {
			return pubErr
		}
		singles = append(singles, sole)
	}
	if len(batch) >= 2 {
		committed, fallback, batchErr := state.publishFreshMediaBatch(batch)
		var closePubErr error
		for _, p := range batch {
			closePubErr = errors.Join(closePubErr, p.closePubIO())
		}
		currentBatch := batch
		batch = nil
		if closePubErr != nil {
			return errors.Join(batchErr, closePubErr)
		}
		if committed {
			for _, p := range currentBatch {
				delete(unretired, p.ready.work)
			}
			if err := window.finishCommittedBatch(currentBatch); err != nil {
				return err
			}
		} else if fallback {
			// Batch rolled back cleanly; fall back to individual publication to
			// isolate whichever item encountered a conflict, source edit, or retry.
			for _, p := range currentBatch {
				singles = append(singles, p.ready)
			}
		} else {
			return batchErr
		}
	}
	if len(existingBatch) >= 2 {
		committed, fallback, batchErr := state.publishExistingMediaBatch(existingBatch)
		var closePubErr error
		for _, p := range existingBatch {
			closePubErr = errors.Join(closePubErr, p.closePubIO())
		}
		currentBatch := existingBatch
		existingBatch = nil
		if closePubErr != nil {
			return errors.Join(batchErr, closePubErr)
		}
		if committed {
			for _, p := range currentBatch {
				delete(unretired, p.ready.work)
			}
			if err := window.finishCommittedBatch(currentBatch); err != nil {
				return err
			}
		} else if fallback {
			for _, p := range currentBatch {
				singles = append(singles, p.ready)
			}
		} else {
			return batchErr
		}
	}
	for _, entry := range singles {
		delete(unretired, entry.work)
		if err := window.publishWork(entry.work, entry.result); err != nil {
			return err
		}
		if entry.work.dir != nil {
			if err := state.tryFinalizeDirectory(entry.work.dir); err != nil {
				return err
			}
		}
	}
	return nil
}

func (state *scanState) prepareBatchMediaItem(entry readyProbeWork) (*preparedBatchMedia, bool, error) {
	work := entry.work
	input := work.input
	probeCopy := entry.result.info
	input.probe = &probeCopy
	accepted, err := state.acceptScannedMedia(input, work.kind, nil)
	if err != nil {
		return nil, false, err
	}
	if !accepted {
		// Let single-item path handle warning/retirement cleanly.
		return nil, false, nil
	}
	path, kind, current := work.path, work.kind, work.hierarchy
	info, probe := input.info, input.probe
	relative := filepath.ToSlash(path)
	name := cleanName(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	itemType, parentID, indexNumber, parentIndex := "Movie", current.parentID, 0, 0
	parentNumberDefined := false
	if kind == "audio" {
		itemType = "Audio"
		if current.albumID != "" {
			parentID = current.albumID
		}
		if matches := trackPattern.FindStringSubmatch(name); len(matches) != 0 {
			indexNumber, _ = strconv.Atoi(matches[1])
			name = matches[2]
		}
		if probe.EmbeddedMusic != nil && probe.EmbeddedMusic.Version == media.CurrentMusicMetadataVersion && probe.EmbeddedMusic.Title != "" {
			name = probe.EmbeddedMusic.Title
		}
	} else {
		matches := episodePattern.FindStringSubmatch(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
		if state.library.CollectionType == "tvshows" || (state.library.CollectionType == "mixed" && len(matches) != 0) {
			itemType = "Episode"
			if len(matches) != 0 {
				parentNumberDefined = true
				parentIndex, _ = strconv.Atoi(matches[2])
				indexNumber, _ = strconv.Atoi(matches[3])
				if current.seriesID == "" || current.seasonID == "" || current.seasonNumber != parentIndex {
					// Virtual series/season creation must run through the single-item path.
					return nil, false, nil
				}
				parentID = current.seasonID
			} else if current.seasonID != "" {
				parentID, parentIndex = current.seasonID, current.seasonNumber
				parentNumberDefined = true
			}
		}
	}
	if itemType == "Episode" {
		if _, namedPair := episodeFilePair(path); namedPair {
			return nil, false, nil
		}
	}
	candidates, nfoKind := fileNFOCandidates(path, itemType)
	deferred := state.metadataImport(path, itemType, false)
	deferred.index, deferred.parentIndex, deferred.parentDefined = indexNumber, parentIndex, parentNumberDefined
	writableRecovery := scanIngestVideoLibrary(state.library) && state.store.nfoRecoveryWritable(state.root)
	if writableRecovery && (itemType == "Movie" || itemType == "Episode") && EffectiveLibraryOptions(state.library).EnableLocalMetadata && !deferred.nfo {
		return nil, false, nil
	}
	directoryPath := filepath.Clean(filepath.Dir(path))
	var walkAbsentLease *scannedDirectoryLease
	var nfoProof *scannedNFOProof
	if deferred.nfo && validImageScanPath(path) {
		if lease, absent := state.walkNFOAbsent(directoryPath, candidates); absent {
			walkAbsentLease = lease
			if deferred.directoryIdentity != "" {
				nfoProof = &scannedNFOProof{directory: directoryPath, identity: deferred.directoryIdentity}
			}
		}
	}
	var dirLease *scannedDirectoryLease
	if state.activeDirs != nil {
		dirLease = state.activeDirs[directoryPath]
	}
	pubIO, err := input.primary.preparePublicationIO()
	if err != nil {
		return nil, false, nil
	}
	input.primary.publicationIO = pubIO
	cleanupPubIO := func() {
		_ = closeScanPublicationIO(pubIO)
		input.primary.publicationIO = nil
	}
	var nfoObservation localNFOObservation
	var currentInfo os.FileInfo
	var pathErr error
	var provedAbsentNFO, knownNoDiskSubtitles, knownNoDiskBitmapSubtitles, knownNoDiskImages bool
	var inlineSubDir string
	var inlineSubDirInfo os.FileInfo
	var inlineSubs []preparedInlineSubtitle
	closeInlineSubs := func() {
		for _, sub := range inlineSubs {
			if sub.entry != nil && sub.entry.file != nil {
				_ = sub.entry.file.Close()
				sub.entry.file = nil
			}
		}
		inlineSubs = nil
		inlineSubDir = ""
		inlineSubDirInfo = nil
	}
	if err := input.primary.runPublicationMetadata(pubIO, func(ctx context.Context) error {
		var err error
		switch {
		case deferred.nfo || !EffectiveLibraryOptions(state.library).EnableLocalMetadata:
			nfoObservation.disabled = true
		default:
			nfoObservation, err = state.observeLocalNFO(ctx, candidates, nfoKind)
		}
		if err != nil {
			return err
		}
		if walkAbsentLease != nil || (dirLease != nil && (dirLease.walkSubtitles != nil || dirLease.walkImages != nil)) {
			if dirStat, statErr := state.opened.Lstat(directoryPath); statErr == nil {
				if walkAbsentLease != nil && nfoProof != nil && sameSubtitleDirectoryInfo(walkAbsentLease.info, dirStat) {
					entries := make([]nfoIngestEntry, 0, len(candidates))
					for _, candidate := range candidates {
						entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate)})
					}
					nfoProof.nfo = nfoIngestProof{directory: dirStat, entries: entries}
					provedAbsentNFO = true
				}
				if state.cacheWalkSubtitlesAbsent(directoryPath, dirStat, path) {
					knownNoDiskSubtitles = true
				} else if probe != nil && validMediaSourceRelativePath(path) &&
					dirLease != nil && dirLease.walkSubtitles != nil &&
					sameSubtitleDirectoryInfo(dirLease.walkSubtitles.info, dirStat) {
					subCandidates, overflow := dirLease.walkSubtitles.candidates(path)
					if !overflow && len(subCandidates) > 0 && len(subCandidates) <= maxActiveSubtitles {
						if subRoot, openErr := openRegisteredRoot(state.opened, directoryPath); openErr == nil {
							inspected := make([]preparedInlineSubtitle, 0, len(subCandidates))
							allOK := true
							for _, cand := range subCandidates {
								subEntry, subErr := inspectLocalSubtitle(ctx, subRoot, cand)
								if subErr != nil {
									allOK = false
									break
								}
								subRel := filepath.Join(directoryPath, cand.filename)
								subEntry.source.relativePath = filepath.ToSlash(subRel)
								subEntry.source.rootID = state.root.id
								inspected = append(inspected, preparedInlineSubtitle{
									entry: subEntry,
									path:  subRel,
								})
							}
							_ = subRoot.Close()
							if allOK && len(inspected) == len(subCandidates) {
								sort.Slice(inspected, func(i, j int) bool {
									return inspected[i].entry.source.relativePath < inspected[j].entry.source.relativePath
								})
								inlineSubs = inspected
								inlineSubDir = directoryPath
								inlineSubDirInfo = dirStat
								bitmapSel := dirLease.walkSubtitles.bitmap.selection(path)
								if len(bitmapSel.present) == 0 && !bitmapSel.overflow {
									knownNoDiskBitmapSubtitles = true
								}
							} else {
								for _, sub := range inspected {
									if sub.entry != nil && sub.entry.file != nil {
										_ = sub.entry.file.Close()
									}
								}
							}
						}
					}
				}
				if EffectiveLibraryOptions(state.library).EnableLocalImages && state.cacheWalkImagesAbsent(directoryPath, dirStat, itemType, path, false) {
					knownNoDiskImages = true
				}
			}
		}
		currentInfo, pathErr = state.opened.Lstat(path)
		return ctx.Err()
	}); err != nil {
		closeInlineSubs()
		cleanupPubIO()
		return nil, false, nil
	}
	if pathErr != nil || !currentInfo.Mode().IsRegular() || !sameMediaSourceFile(info, currentInfo) {
		closeInlineSubs()
		cleanupPubIO()
		return nil, false, nil
	}
	if provedAbsentNFO {
		deferred.nfo = false
	}
	local, rejected := state.applyScannedNFO(nfoObservation, nfoKind, localMetadata{}, nil)
	if rejected || local.value != nil {
		// Items with inline or rejected NFO stay on the single-item path.
		closeInlineSubs()
		cleanupPubIO()
		return nil, false, nil
	}
	if nfoProof != nil && nfoKind != "" && deferred.nfo {
		deferred.nfoCheck = scanNFOPending
	}
	if nfoProof != nil && !provedAbsentNFO && nfoObservation.disabled {
		nfoProof.nfo = nfoIngestProof{}
	}
	name, sortName, overview := describeFromLocal(name, local)
	mediaJSON, err := json.Marshal(probe)
	if err != nil {
		closeInlineSubs()
		cleanupPubIO()
		return nil, false, err
	}
	id, err := randomID()
	if err != nil {
		closeInlineSubs()
		cleanupPubIO()
		return nil, false, err
	}
	seek := state.defersVideoSeek(itemType, probe)
	audioTiming := state.defersAudioTiming(itemType, probe)
	dolbyVision := state.pendingDolbyVision(itemType, probe)
	_, hasMusicSource := musicSourceFromProbe(probe)
	deferEmbeddedArtwork := false
	inlineAbsentEmbedded := false
	if itemType == "Audio" && probe != nil && validImageScanPath(path) {
		options := EffectiveLibraryOptions(state.library)
		if options.EnableLocalImages && options.EnableEmbeddedArtwork {
			if _, enabled := state.store.prober.(embeddedArtworkExtractor); enabled {
				if probeHasAttachedPicture(*probe) {
					if !state.task.job.ForceProbe && state.store.defersLocalMetadata(state.library, state.task.job) {
						deferEmbeddedArtwork = true
					}
				} else if probe.ProbeVersion >= media.CurrentProbeVersion && state.store.defersLocalMetadata(state.library, state.task.job) {
					inlineAbsentEmbedded = true
				}
			}
		}
	}
	if knownNoDiskImages && !deferEmbeddedArtwork {
		deferred.images = false
	}
	return &preparedBatchMedia{
		ready:                      entry,
		pubIO:                      pubIO,
		id:                         id,
		path:                       path,
		relative:                   relative,
		fullPath:                   filepath.Join(state.root.path, path),
		itemType:                   itemType,
		parentID:                   parentID,
		name:                       name,
		sortName:                   sortName,
		overview:                   overview,
		indexNumber:                indexNumber,
		parentIndex:                parentIndex,
		mediaJSON:                  mediaJSON,
		local:                      local,
		deferred:                   deferred,
		nfoProof:                   nfoProof,
		seek:                       seek,
		audioTiming:                audioTiming,
		dolbyVision:                dolbyVision,
		hasMusicSource:             hasMusicSource,
		deferEmbeddedArtwork:       deferEmbeddedArtwork,
		inlineAbsentEmbedded:       inlineAbsentEmbedded,
		knownNoDiskSubtitles:       knownNoDiskSubtitles,
		knownNoDiskBitmapSubtitles: knownNoDiskBitmapSubtitles,
		knownNoDiskImages:          knownNoDiskImages,
		inlineSubtitleDir:          inlineSubDir,
		inlineSubtitleDirInfo:      inlineSubDirInfo,
		inlineSubtitles:            inlineSubs,
	}, true, nil
}

const (
	insertFreshInlineSubtitleSQL = `INSERT INTO item_subtitles
		(item_id, root_id, stream_index, active, relative_path, file_identity, source_hash,
		 file_size, modified_at, change_time_ns, codec, language, title,
		 is_default, is_forced, is_hearing_impaired, mime_type)
		VALUES ($1,$2,$3,true,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)`

	insertFreshBulkItemsSQL = `INSERT INTO items
		(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path,
		 index_number, parent_index_number, media, file_identity, file_size, modified_at,
		 overview, local_metadata, local_metadata_hash, local_metadata_path)
		SELECT u.id, $1, $2, u.parent_id, u.name, u.sort_name, u.item_type, u.full_path, u.relative_path,
		       u.index_number, u.parent_index_number, u.media::jsonb, u.file_identity, u.file_size, u.modified_at,
		       u.overview, NULL::jsonb, u.local_metadata_hash, u.local_metadata_path
		FROM unnest(
			$3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[],
			$10::integer[], $11::integer[], $12::text[], $13::text[], $14::bigint[], $15::timestamptz[],
			$16::text[], $17::text[], $18::text[]
		) AS u(id, parent_id, name, sort_name, item_type, full_path, relative_path,
		       index_number, parent_index_number, media, file_identity, file_size, modified_at,
		       overview, local_metadata_hash, local_metadata_path)`

	syncFreshBulkSortNamesSQL = `WITH words AS MATERIALIZED (
		SELECT sort_remove_words FROM managed_settings WHERE id = 1
	), generated AS MATERIALIZED (
		SELECT u.id, goby_generated_sort_name(u.name, words.sort_remove_words, false) AS sort_name
		FROM unnest($1::text[], $2::text[]) AS u(id, name)
		CROSS JOIN words
	), updated_meta AS (
		UPDATE item_metadata_state ms
		SET automatic = jsonb_set(ms.automatic, '{SortName}', to_jsonb(generated.sort_name)),
			automatic_sort_name_explicit = false,
			revision = ms.revision + CASE WHEN ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name THEN 1 ELSE 0 END,
			updated_at = CASE WHEN ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name THEN clock_timestamp() ELSE ms.updated_at END
		FROM generated
		WHERE ms.item_id = generated.id
		  AND (ms.automatic->>'SortName' IS DISTINCT FROM generated.sort_name OR ms.automatic_sort_name_explicit)
	)
	UPDATE items i
	SET sort_name = generated.sort_name,
		updated_at = clock_timestamp()
	FROM generated
	WHERE i.id = generated.id AND i.sort_name IS DISTINCT FROM generated.sort_name`

	insertFreshBulkLocalMetadataSQL = `INSERT INTO local_metadata_ingest
		(item_id, scan_job_id, directory_identity, source_key, index_number, parent_index_number,
		 parent_number_defined, import_nfo, import_images, enrich_online)
		SELECT i.id, $1, u.directory_identity, ` + metadataIngestSourceKeySQL + `,
		       u.index_number, u.parent_index_number, u.parent_number_defined,
		       u.import_nfo, u.import_images, u.enrich_online
		FROM unnest(
			$2::text[], $3::text[], $4::integer[], $5::integer[], $6::boolean[],
			$7::boolean[], $8::boolean[], $9::boolean[], $10::boolean[]
		) AS u(item_id, directory_identity, index_number, parent_index_number, parent_number_defined,
		       import_nfo, import_images, enrich_online, preserve_nfo)
		JOIN items i ON i.id = u.item_id
		JOIN library_roots r ON r.id = i.root_id AND r.library_id = i.library_id
		ON CONFLICT(item_id) DO UPDATE SET
			scan_job_id = EXCLUDED.scan_job_id,
			directory_identity = EXCLUDED.directory_identity,
			source_key = EXCLUDED.source_key,
			index_number = EXCLUDED.index_number,
			parent_index_number = EXCLUDED.parent_index_number,
			parent_number_defined = EXCLUDED.parent_number_defined,
			import_nfo = EXCLUDED.import_nfo OR local_metadata_ingest.import_nfo,
			import_images = EXCLUDED.import_images,
			enrich_online = EXCLUDED.enrich_online,
			nfo_attempts = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.nfo_attempts ELSE 0 END,
			nfo_retry_at = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.nfo_retry_at ELSE '-infinity' END,
			images_attempts = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.images_attempts ELSE 0 END,
			images_retry_at = CASE WHEN ` + sameMetadataIngestSourceSQL + ` THEN local_metadata_ingest.images_retry_at ELSE '-infinity' END`

	insertFreshBulkVideoSeekSQL = `INSERT INTO video_seek_ingest(item_id, scan_job_id, source_revision, index_version)
		SELECT i.id, $2, ` + MediaOperationSourceRevisionSQL + `, $3
		FROM items i WHERE i.id = ANY($1::text[])
		ON CONFLICT(item_id) DO UPDATE SET
			scan_job_id = EXCLUDED.scan_job_id,
			source_revision = EXCLUDED.source_revision,
			index_version = EXCLUDED.index_version,
			indexes = NULL,
			retry_at = CASE WHEN ` + sameVideoSeekRevisionSQL + ` THEN video_seek_ingest.retry_at ELSE '-infinity' END,
			queued_at = CASE WHEN ` + sameVideoSeekRevisionSQL + ` THEN video_seek_ingest.queued_at ELSE EXCLUDED.queued_at END,
			first_completed_at = CASE WHEN ` + sameVideoSeekRevisionSQL + `
				THEN COALESCE(video_seek_ingest.first_completed_at,
					(SELECT finished_at FROM scan_jobs WHERE id = video_seek_ingest.scan_job_id AND status = 'Completed')) END
		WHERE video_seek_ingest.indexes IS NULL OR (video_seek_ingest.source_revision, video_seek_ingest.index_version)
			IS DISTINCT FROM (EXCLUDED.source_revision, EXCLUDED.index_version)`

	insertFreshBulkInlineSubtitlesSQL = `INSERT INTO item_subtitles
		(item_id, root_id, stream_index, active, relative_path, file_identity, source_hash,
		 file_size, modified_at, change_time_ns, codec, language, title,
		 is_default, is_forced, is_hearing_impaired, mime_type)
		SELECT u.item_id, u.root_id, u.stream_index, true, u.relative_path, u.file_identity, u.source_hash,
		       u.file_size, u.modified_at, u.change_time_ns, u.codec, u.language, u.title,
		       u.is_default, u.is_forced, u.is_hearing_impaired, u.mime_type
		FROM unnest(
			$1::text[], $2::text[], $3::integer[], $4::text[], $5::text[], $6::text[],
			$7::bigint[], $8::timestamptz[], $9::bigint[], $10::text[], $11::text[], $12::text[],
			$13::boolean[], $14::boolean[], $15::boolean[], $16::text[]
		) AS u(item_id, root_id, stream_index, relative_path, file_identity, source_hash,
		       file_size, modified_at, change_time_ns, codec, language, title,
		       is_default, is_forced, is_hearing_impaired, mime_type)`
)

type freshBatchPipelineData struct {
	itemIDs           []string
	parentIDs         []string
	names             []string
	sortNames         []string
	itemTypes         []string
	fullPaths         []string
	relPaths          []string
	indexNums         []int32
	parentIndexNums   []int32
	mediaJSONs        []string
	fileIDs           []string
	fileSizes         []int64
	modTimes          []time.Time
	overviews         []string
	localHashes       []string
	localPaths        []string
	metaItemIDs       []string
	metaDirIDs        []string
	metaIndexes       []int32
	metaParentIndexes []int32
	metaParentDefs    []bool
	metaNFOFlags      []bool
	metaImageFlags    []bool
	metaOnlineFlags   []bool
	metaPreserveFlags []bool
	seekItemIDs       []string
	syncSortIDs       []string
	syncSortNames     []string
	pendingNFOTargets []metadataIngestTarget
	subItemIDs        []string
	subRootIDs        []string
	subRelPaths       []string
	subFileIDs        []string
	subHashes         []string
	subStreamIdx      []int32
	subSizes          []int64
	subChangeNS       []int64
	subModTimes       []time.Time
	subCodecs         []string
	subLangs          []string
	subTitles         []string
	subMIMEs          []string
	subDefault        []bool
	subForced         []bool
	subHI             []bool
	changes           []CatalogChange
}

func (state *scanState) validateFreshBatchAuthorityAndOccupancy(tx pgx.Tx, items []*preparedBatchMedia) (*taskScanRelation, error) {
	relation, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task)
	if err != nil {
		return nil, err
	}
	var publicationProgress *taskScanRelation
	if state.task.job.TaskChildID != "" {
		publicationProgress = &relation
	}
	granted, err := state.readPrimaryScanAuthority(state.task.ctx)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		authority := item.ready.work.input.authority
		if authority == nil || authority.root != state.root || authority.libraryID != state.library.ID ||
			authority.jobID != state.task.job.ID || authority.childID != state.task.job.TaskChildID {
			return nil, ErrTaskScanInactive
		}
		capture := authority.capture
		if capture == nil || capture.closed || capture.status != RootBindingVerified || capture.capture == nil ||
			!capture.row.same(granted) || granted.root != authority.root {
			return nil, ErrRootBindingConflict
		}
	}
	if relation.missing || relation.job.ID != state.task.job.ID || relation.job.LibraryID != state.library.ID ||
		relation.job.Status != "Running" || relation.job.TaskChildID != state.task.job.TaskChildID ||
		relation.job.ForceProbe != state.task.job.ForceProbe {
		return nil, ErrTaskScanInactive
	}
	if relation.job.CancelRequested || relation.child != nil && (!activeTaskRun(relation.child.runState) || relation.child.state != "running") {
		return nil, context.Canceled
	}
	if err := state.store.checkScanOperationRootTx(state.task.ctx, tx, state.task, granted); err != nil {
		return nil, err
	}
	// Batch reserved-path and occupant checks across all items in the batch.
	ancestorSet := make(map[string]struct{}, len(items)*2)
	relatives := make([]string, 0, len(items))
	for _, item := range items {
		relatives = append(relatives, item.relative)
		ancestorSet[item.relative] = struct{}{}
		for parent := item.relative; strings.LastIndexByte(parent, '/') >= 0; {
			parent = parent[:strings.LastIndexByte(parent, '/')]
			ancestorSet[parent] = struct{}{}
		}
	}
	ancestors := make([]string, 0, len(ancestorSet))
	for a := range ancestorSet {
		ancestors = append(ancestors, a)
	}
	var reserved bool
	if err := tx.QueryRow(state.task.ctx, `SELECT EXISTS (
		SELECT 1 FROM theme_reserved_paths WHERE root_id=$1
		  AND ((is_directory AND relative_path=ANY($2::text[])) OR relative_path=ANY($3::text[]))
		UNION ALL
		SELECT 1 FROM extra_reserved_paths WHERE root_id=$1
		  AND ((is_directory AND relative_path=ANY($2::text[])) OR relative_path=ANY($3::text[])))`,
		state.root.id, ancestors, relatives).Scan(&reserved); err != nil {
		return nil, err
	}
	if reserved {
		return nil, errScanBatchFallback
	}
	var occupant string
	err = tx.QueryRow(state.task.ctx, `SELECT id FROM items WHERE root_id=$1 AND relative_path=ANY($2::text[]) LIMIT 1 FOR UPDATE`,
		state.root.id, relatives).Scan(&occupant)
	if err == nil {
		return nil, errScanBatchFallback
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return publicationProgress, nil
}

func freshBatchPipelineable(items []*preparedBatchMedia) bool {
	for _, item := range items {
		if (item.itemType == "Audio" && item.hasMusicSource) || item.inlineAbsentEmbedded ||
			item.deferred.nfoRecovery != nil ||
			(item.deferred.nfoCheck != scanNFOUnchanged && item.deferred.nfoCheck != scanNFOPending) ||
			item.deferred.recheckOnly ||
			item.audioTiming || len(item.dolbyVision) != 0 {
			return false
		}
	}
	return true
}

func (state *scanState) buildFreshBatchPipelineData(items []*preparedBatchMedia, emptySortRemoveWords bool) freshBatchPipelineData {
	n := len(items)
	d := freshBatchPipelineData{
		itemIDs:         make([]string, n),
		parentIDs:       make([]string, n),
		names:           make([]string, n),
		sortNames:       make([]string, n),
		itemTypes:       make([]string, n),
		fullPaths:       make([]string, n),
		relPaths:        make([]string, n),
		indexNums:       make([]int32, n),
		parentIndexNums: make([]int32, n),
		mediaJSONs:      make([]string, n),
		fileIDs:         make([]string, n),
		fileSizes:       make([]int64, n),
		modTimes:        make([]time.Time, n),
		overviews:       make([]string, n),
		localHashes:     make([]string, n),
		localPaths:      make([]string, n),
		changes:         make([]CatalogChange, 0, n),
	}
	for idx, item := range items {
		info := item.ready.work.input.info
		d.itemIDs[idx] = item.id
		d.parentIDs[idx] = item.parentID
		d.names[idx] = item.name
		d.sortNames[idx] = item.sortName
		d.itemTypes[idx] = item.itemType
		d.fullPaths[idx] = item.fullPath
		d.relPaths[idx] = item.relative
		d.indexNums[idx] = int32(item.indexNumber)
		d.parentIndexNums[idx] = int32(item.parentIndex)
		d.mediaJSONs[idx] = string(item.mediaJSON)
		d.fileIDs[idx] = fileIdentity(info)
		d.fileSizes[idx] = info.Size()
		d.modTimes[idx] = catalogModifiedTime(info)
		d.overviews[idx] = item.overview
		d.localHashes[idx] = item.local.hash
		d.localPaths[idx] = item.local.path

		if !(emptySortRemoveWords && item.sortName == strings.ToLower(item.name)) {
			d.syncSortIDs = append(d.syncSortIDs, item.id)
			d.syncSortNames = append(d.syncSortNames, item.name)
		}
		nfoFlag := item.deferred.nfo
		preserveNFO := item.deferred.preserveNFO
		if item.deferred.nfoCheck == scanNFOPending {
			nfoFlag = true
			preserveNFO = false
			d.pendingNFOTargets = append(d.pendingNFOTargets, metadataIngestTarget{id: item.id, parentID: item.parentID, folder: false})
		}
		if nfoFlag || item.deferred.images || item.deferred.online {
			d.metaItemIDs = append(d.metaItemIDs, item.id)
			d.metaDirIDs = append(d.metaDirIDs, item.deferred.directoryIdentity)
			d.metaIndexes = append(d.metaIndexes, int32(item.deferred.index))
			d.metaParentIndexes = append(d.metaParentIndexes, int32(item.deferred.parentIndex))
			d.metaParentDefs = append(d.metaParentDefs, item.deferred.parentDefined)
			d.metaNFOFlags = append(d.metaNFOFlags, nfoFlag)
			d.metaImageFlags = append(d.metaImageFlags, item.deferred.images)
			d.metaOnlineFlags = append(d.metaOnlineFlags, item.deferred.online)
			d.metaPreserveFlags = append(d.metaPreserveFlags, preserveNFO)
		}
		if item.seek {
			d.seekItemIDs = append(d.seekItemIDs, item.id)
		}
		if len(item.inlineSubtitles) > 0 {
			nextIdx := highestEmbeddedStreamIndex(item.ready.work.input.probe)
			queuedSubs := 0
			for _, sub := range item.inlineSubtitles {
				if nextIdx >= maxSubtitleStreamIndex {
					break
				}
				nextIdx++
				src := sub.entry.source
				d.subItemIDs = append(d.subItemIDs, item.id)
				d.subRootIDs = append(d.subRootIDs, src.rootID)
				d.subStreamIdx = append(d.subStreamIdx, int32(nextIdx))
				d.subRelPaths = append(d.subRelPaths, src.relativePath)
				d.subFileIDs = append(d.subFileIDs, src.identity)
				d.subHashes = append(d.subHashes, src.Tag)
				d.subSizes = append(d.subSizes, src.Size)
				d.subModTimes = append(d.subModTimes, src.ModifiedAt)
				d.subChangeNS = append(d.subChangeNS, src.changeTimeNs)
				d.subCodecs = append(d.subCodecs, src.Codec)
				d.subLangs = append(d.subLangs, src.Language)
				d.subTitles = append(d.subTitles, src.Title)
				d.subDefault = append(d.subDefault, src.IsDefault)
				d.subForced = append(d.subForced, src.IsForced)
				d.subHI = append(d.subHI, src.IsHearingImpaired)
				d.subMIMEs = append(d.subMIMEs, src.MIMEType)
				queuedSubs++
			}
			if queuedSubs == len(item.inlineSubtitles) {
				item.inlineSubtitlesPublished = true
			}
		}
		d.changes = append(d.changes, CatalogChange{
			Kind:      CatalogAdded,
			ItemID:    item.id,
			LibraryID: state.library.ID,
			ParentID:  item.parentID,
			IsFolder:  false,
		})
	}
	return d
}

func (state *scanState) execFreshBatchPipeline(tx pgx.Tx, d *freshBatchPipelineData) error {
	batch := &pgx.Batch{}
	batch.Queue(insertFreshBulkItemsSQL,
		state.library.ID, state.root.id,
		d.itemIDs, d.parentIDs, d.names, d.sortNames, d.itemTypes, d.fullPaths, d.relPaths,
		d.indexNums, d.parentIndexNums, d.mediaJSONs, d.fileIDs, d.fileSizes, d.modTimes,
		d.overviews, d.localHashes, d.localPaths)
	execSteps := 0
	if len(d.syncSortIDs) > 0 {
		batch.Queue(syncFreshBulkSortNamesSQL, d.syncSortIDs, d.syncSortNames)
		execSteps++
	}
	if len(d.metaItemIDs) > 0 {
		batch.Queue(insertFreshBulkLocalMetadataSQL,
			state.task.job.ID, d.metaItemIDs, d.metaDirIDs, d.metaIndexes, d.metaParentIndexes,
			d.metaParentDefs, d.metaNFOFlags, d.metaImageFlags, d.metaOnlineFlags, d.metaPreserveFlags)
		execSteps++
	}
	if len(d.seekItemIDs) > 0 {
		batch.Queue(insertFreshBulkVideoSeekSQL, d.seekItemIDs, state.task.job.ID, media.VideoSeekIndexVersion)
		execSteps++
	}
	if len(d.subItemIDs) > 0 {
		batch.Queue(insertFreshBulkInlineSubtitlesSQL,
			d.subItemIDs, d.subRootIDs, d.subStreamIdx, d.subRelPaths, d.subFileIDs, d.subHashes,
			d.subSizes, d.subModTimes, d.subChangeNS, d.subCodecs, d.subLangs, d.subTitles,
			d.subDefault, d.subForced, d.subHI, d.subMIMEs)
		execSteps++
	}
	results := tx.SendBatch(state.task.ctx, batch)
	if _, err := results.Exec(); err != nil {
		_ = results.Close()
		return errScanBatchFallback
	}
	for step := 0; step < execSteps; step++ {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return err
		}
	}
	if err := results.Close(); err != nil {
		return err
	}
	if len(d.pendingNFOTargets) > 0 {
		return recordMetadataIngestVisibilityBatch(state.task.ctx, tx, d.pendingNFOTargets, state.library.ID)
	}
	return nil
}

func (state *scanState) execFreshBatchSequential(tx pgx.Tx, items []*preparedBatchMedia, emptySortRemoveWords bool) ([]CatalogChange, error) {
	changes := make([]CatalogChange, 0, len(items))
	for _, item := range items {
		info := item.ready.work.input.info
		if _, err := tx.Exec(state.task.ctx, `INSERT INTO items
			(id, library_id, root_id, parent_id, name, sort_name, type, path, relative_path,
			 index_number, parent_index_number, media, file_identity, file_size, modified_at,
			 overview, local_metadata, local_metadata_hash, local_metadata_path)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
			item.id, state.library.ID, state.root.id,
			item.parentID, item.name, item.sortName, item.itemType, item.fullPath, item.relative,
			item.indexNumber, item.parentIndex, item.mediaJSON, fileIdentity(info), info.Size(),
			catalogModifiedTime(info), item.overview, []byte(nil), item.local.hash, item.local.path); err != nil {
			return nil, errScanBatchFallback
		}
		if item.itemType == "Audio" && item.hasMusicSource {
			if err := writeScannedMusicSource(state.task.ctx, tx, item.id, item.itemType, item.ready.work.input.probe); err != nil {
				return nil, err
			}
			if err := syncScannedMetadata(state.task.ctx, tx, item.id, scannedMetadataOptions{ForceEntities: true}); err != nil {
				return nil, err
			}
		} else if !(emptySortRemoveWords && item.sortName == strings.ToLower(item.name)) {
			if err := syncFreshOrdinaryNoNFOMetadata(state.task.ctx, tx, item.id, item.name); err != nil {
				return nil, err
			}
		}
		if item.inlineAbsentEmbedded {
			if _, err := tx.Exec(state.task.ctx, `INSERT INTO item_embedded_artwork
				(item_id, source_revision, probe_version, extraction_version, status, failure_code)
				SELECT i.id, `+embeddedArtworkSourceRevisionSQL+`, $2, $3, 'none', ''
				FROM items i WHERE i.id = $1`, item.id, item.ready.work.input.probe.ProbeVersion, media.EmbeddedArtworkVersion); err != nil {
				return nil, err
			}
		}
		if err := state.queueScannedNFOImport(tx, item.id, item.parentID, false, item.deferred); err != nil {
			return nil, err
		}
		if item.seek {
			if err := state.queueVideoSeekIngest(tx, item.id); err != nil {
				return nil, err
			}
		}
		if item.audioTiming && item.ready.work.input.probe != nil {
			if err := state.queueAudioTimingIngest(tx, item.id, item.ready.work.input.probe.ProbeVersion); err != nil {
				return nil, err
			}
		}
		if err := state.queueDolbyVisionVerification(tx, item.id, item.dolbyVision); err != nil {
			return nil, err
		}
		if len(item.inlineSubtitles) > 0 {
			nextIdx := highestEmbeddedStreamIndex(item.ready.work.input.probe)
			insertedSubs := 0
			for _, sub := range item.inlineSubtitles {
				if nextIdx >= maxSubtitleStreamIndex {
					break
				}
				nextIdx++
				src := sub.entry.source
				if _, err := tx.Exec(state.task.ctx, insertFreshInlineSubtitleSQL,
					item.id, src.rootID, nextIdx, src.relativePath, src.identity, src.Tag,
					src.Size, src.ModifiedAt, src.changeTimeNs, src.Codec, src.Language, src.Title,
					src.IsDefault, src.IsForced, src.IsHearingImpaired, src.MIMEType); err != nil {
					return nil, err
				}
				insertedSubs++
			}
			if insertedSubs == len(item.inlineSubtitles) {
				item.inlineSubtitlesPublished = true
			}
		}
		changes = append(changes, CatalogChange{
			Kind:      CatalogAdded,
			ItemID:    item.id,
			LibraryID: state.library.ID,
			ParentID:  item.parentID,
			IsFolder:  false,
		})
	}
	return changes, nil
}

func (state *scanState) publishFreshMediaBatch(items []*preparedBatchMedia) (committed bool, fallback bool, resultErr error) {
	if len(items) < 2 {
		return false, true, errScanBatchFallback
	}
	tx, err := state.store.beginOwnedTx(state.task.ctx)
	if err != nil {
		return false, false, err
	}
	defer func() {
		if !committed {
			rbErr := rollbackSidecarTransaction(tx, resultErr)
			fallback = rbErr == nil && errors.Is(resultErr, errScanBatchFallback)
			resultErr = errors.Join(resultErr, rbErr)
		}
	}()
	publicationProgress, err := state.validateFreshBatchAuthorityAndOccupancy(tx, items)
	if err != nil {
		return false, false, err
	}
	owned, _ := tx.(*ownedTx)
	if owned != nil {
		owned.deferNotificationJournal = true
		defer func() { owned.deferNotificationJournal = false }()
	}
	var emptySortRemoveWords bool
	if err := tx.QueryRow(state.task.ctx, `SELECT cardinality(sort_remove_words) = 0 FROM managed_settings WHERE id = 1`).Scan(&emptySortRemoveWords); err != nil {
		return false, false, err
	}
	var changes []CatalogChange
	if freshBatchPipelineable(items) {
		data := state.buildFreshBatchPipelineData(items, emptySortRemoveWords)
		if err := state.execFreshBatchPipeline(tx, &data); err != nil {
			return false, false, err
		}
		changes = data.changes
	} else {
		changes, err = state.execFreshBatchSequential(tx, items, emptySortRemoveWords)
		if err != nil {
			return false, false, err
		}
	}
	if err := recordCatalogChanges(tx, changes...); err != nil {
		return false, false, err
	}
	if owned != nil {
		owned.deferNotificationJournal = false
		if err := owned.recordNotificationJournal(); err != nil {
			return false, false, err
		}
	}
	candidateProgress := state.task.job
	candidateProgress.Added += len(items)
	progressInItemTx, committedProgress, err := state.writeScannedMediaProgress(tx, publicationProgress, candidateProgress)
	if err != nil {
		return false, false, err
	}
	// Run the final storage and NFO proof across the batch with shared root
	// topology revalidation before commit. Any source/NFO/admission failure rolls
	// back the entire batch cleanly and falls back to individual publication so
	// healthy siblings remain isolated.
	if err := state.task.ctx.Err(); err != nil {
		return false, false, err
	}
	if state.store.closing.Load() {
		return false, false, ErrUnavailable
	}
	if err := state.revalidateBatchProbeStorageWithNFO(tx, items); err != nil {
		if state.task.ctx.Err() != nil {
			return false, false, state.task.ctx.Err()
		}
		if state.store.closing.Load() {
			return false, false, ErrUnavailable
		}
		return false, false, errScanBatchFallback
	}
	if err := state.task.ctx.Err(); err != nil {
		return false, false, err
	}
	if state.store.closing.Load() {
		return false, false, ErrUnavailable
	}
	if err := tx.Commit(state.task.ctx); err != nil {
		return false, false, err
	}
	committed = true
	savedProgress := candidateProgress
	if publicationProgress != nil {
		state.task.job.Scanned, state.task.job.Added, state.task.job.Updated =
			committedProgress.Scanned, committedProgress.Added, committedProgress.Updated
		savedProgress = committedProgress
	} else {
		state.task.job.Added = candidateProgress.Added
	}
	state.task.recordSavedProgress(savedProgress, time.Now())
	if progressInItemTx {
		state.store.notifyScanUpdate()
	}
	return true, false, nil
}

func (window *scanProbeWindow) finishCommittedBatch(items []*preparedBatchMedia) error {
	state := window.state
	var firstErr error
	for _, item := range items {
		work := item.ready.work
		input := work.input
		warnings := state.warnings
		var itemErr error
		if item.itemType == "Audio" {
			state.queueMusicParent(item.parentID)
		}
		if !item.knownNoDiskSubtitles {
			if item.inlineSubtitlesPublished {
				if !item.knownNoDiskBitmapSubtitles {
					itemErr = state.retrySidecarScan(func() error { return state.scanBitmapSubtitlesAttempt(item.id, item.path, input.probe) })
				}
			} else {
				itemErr = state.scanSubtitles(item.id, item.path, input.probe)
			}
		}
		if itemErr == nil && !item.deferred.images && !item.knownNoDiskImages {
			itemErr = state.scanImagesWithKnownAbsence(item.id, item.itemType, item.path, false, true)
		}
		if itemErr == nil && input.probe != nil && !item.inlineAbsentEmbedded && !item.deferEmbeddedArtwork {
			itemErr = state.scanEmbeddedArtwork(item.id, item.itemType, item.path, input.file, *input.probe)
		}
		if itemErr == nil {
			state.recordThemePrimary(item.path, item.id, item.itemType)
			itemErr = state.recordScanSeen(item.id)
		}
		if state.warnings != warnings {
			state.failThemeDirectory(filepath.Dir(item.path))
		}
		if itemErr != nil {
			window.cancel()
		}
		itemErr = errors.Join(itemErr, input.close())
		if work.dir != nil {
			work.dir.pendingFiles--
		}
		if itemErr != nil && firstErr == nil {
			firstErr = itemErr
		} else if itemErr == nil && work.dir != nil {
			if finErr := state.tryFinalizeDirectory(work.dir); finErr != nil && firstErr == nil {
				firstErr = finErr
			}
		}
	}
	if firstErr != nil {
		if state.task.job.TaskChildID != "" {
			firstErr = errors.Join(firstErr, state.store.checkCachedTaskScanProgress(state.task))
		}
		return firstErr
	}
	if state.task.job.TaskChildID != "" {
		return state.store.checkCachedTaskScanProgress(state.task)
	}
	return state.store.maybePersistProgress(state.task)
}

func recordMetadataIngestVisibilityBatch(ctx context.Context, tx pgx.Tx, targets []metadataIngestTarget, libraryID string) error {
	changes := make([]CatalogChange, 0, len(targets)*2)
	parentSeen := make(map[string]struct{}, len(targets))
	parentIDs := make([]string, 0, len(targets))
	for _, target := range targets {
		changes = append(changes, CatalogChange{
			Kind:      CatalogUpdated,
			ItemID:    target.id,
			LibraryID: libraryID,
			ParentID:  target.parentID,
			IsFolder:  target.folder,
		})
		if target.parentID != "" {
			if _, exists := parentSeen[target.parentID]; !exists {
				parentSeen[target.parentID] = struct{}{}
				parentIDs = append(parentIDs, target.parentID)
			}
		}
	}
	if len(parentIDs) > 0 {
		rows, err := tx.Query(ctx, `SELECT id, COALESCE(parent_id, ''), type = 'CollectionFolder'
			FROM items WHERE id = ANY($1::text[]) AND library_id = $2 AND is_folder`, parentIDs, libraryID)
		if err != nil {
			return err
		}
		for rows.Next() {
			parent := CatalogChange{Kind: CatalogUpdated, LibraryID: libraryID, IsFolder: true, ChildrenRemoved: true}
			if err := rows.Scan(&parent.ItemID, &parent.ParentID, &parent.IsCollectionFolder); err != nil {
				rows.Close()
				return err
			}
			changes = append(changes, parent)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return mergeAuxiliaryCatalogChanges(tx, changes, false)
}
