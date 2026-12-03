package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/primaryio"
)

const maxWarmPrefetchEntries = 4096

type cachedDirLookahead struct {
	info    os.FileInfo
	entries []os.DirEntry
}

type prefetchedFolder struct {
	id               string
	relativePath     string
	itemType         string
	path             string
	indexNumber      int
	localHash        string
	localPath        string
	hasLocalNFO      bool
	autoName         string
	autoSortName     string
	autoOverview     string
	sortExplicit     bool
	expectedSortName string
	hasLocalImages   bool
	pendingNFO       bool
	pendingImages    bool
	hasActiveThemes  bool
	hasActiveExtras  bool
}

type prefetchedFile struct {
	id                       string
	relativePath             string
	identity                 string
	size                     int64
	modified                 *time.Time
	path                     string
	itemType                 string
	indexNumber              int
	parentIndexNumber        int
	localHash                string
	localPath                string
	hasLocalNFO              bool
	probeVersion             int
	fileChangeTimeNs         int64
	musicMetadataVersion     int
	embeddedTitle            string
	embeddedTrack            int
	embeddedDisc             int
	audioDurationExact       bool
	audioDurationReason      string
	hasVideoSeekIndexes      bool
	hasVideoSeekSettled      bool
	hasAttachedPicture       bool
	hasDolbyVision           bool
	hasEmbeddedArtRow        bool
	hasCachedEmbeddedArt     bool
	autoName                 string
	autoSortName             string
	autoOverview             string
	sortExplicit             bool
	expectedSortName         string
	hasLocalImages           bool
	pendingNFO               bool
	pendingImages            bool
	hasOnlineSettled         bool
	hasActiveSubtitles       bool
	hasActiveBitmapSubtitles bool
}

// prefetchDirectoryCatalog loads lightweight scalar fingerprints for immediate
// child folders and files of parentID in at most two bounded pooled queries so
// warm rescans avoid per-file JSON decoding and per-folder write transactions.
func (state *scanState) prefetchDirectoryCatalog(parentID string, hasSubdirs, hasMedia bool) (map[string]prefetchedFolder, map[string]prefetchedFile) {
	if state.emptyAtStart || state.task.job.ForceProbe || parentID == "" || state.store == nil || state.store.pool == nil {
		return nil, nil
	}
	var folders map[string]prefetchedFolder
	var files map[string]prefetchedFile
	if hasSubdirs {
		rows, err := state.store.pool.Query(state.task.ctx, `SELECT i.id, i.relative_path, i.type, i.path, i.index_number,
			i.local_metadata_hash, i.local_metadata_path, i.local_metadata IS NOT NULL,
			COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name),
			COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name),
			COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Overview', i.overview),
			COALESCE(ms.automatic_sort_name_explicit, false),
			CASE WHEN COALESCE(ms.automatic_sort_name_explicit, false)
				THEN COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name)
				ELSE (SELECT goby_generated_sort_name(COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name), sort_remove_words, false)
					FROM managed_settings WHERE id = 1) END,
			EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id),
			EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_nfo),
			EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_images),
			EXISTS(SELECT 1 FROM item_theme_resources tr WHERE tr.owner_item_id = i.id AND tr.active),
			EXISTS(SELECT 1 FROM item_extra_resources er WHERE er.owner_item_id = i.id AND er.active)
			FROM items i
			LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
			WHERE i.root_id = $1 AND i.parent_id = $2 AND i.is_folder AND i.relative_path NOT LIKE '//%'
			AND `+database.OrdinaryItemRoleSQL("i")+`
			ORDER BY i.relative_path
			LIMIT $3`, state.root.id, parentID, maxWarmPrefetchEntries)
		if err == nil {
			m := make(map[string]prefetchedFolder)
			scanFailed := false
			for rows.Next() {
				var f prefetchedFolder
				if scanErr := rows.Scan(&f.id, &f.relativePath, &f.itemType, &f.path, &f.indexNumber,
					&f.localHash, &f.localPath, &f.hasLocalNFO,
					&f.autoName, &f.autoSortName, &f.autoOverview, &f.sortExplicit, &f.expectedSortName,
					&f.hasLocalImages, &f.pendingNFO, &f.pendingImages, &f.hasActiveThemes, &f.hasActiveExtras); scanErr != nil {
					scanFailed = true
					break
				}
				m[f.relativePath] = f
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil && len(m) > 0 {
				folders = m
			}
		}
	}
	if hasMedia {
		rows, err := state.store.pool.Query(state.task.ctx, `SELECT i.id, i.relative_path, i.file_identity, i.file_size, i.modified_at,
			i.path, i.type,
			CASE WHEN i.type IN ('Episode', 'Audio') AND ms.automatic IS NOT NULL
				THEN COALESCE((ms.automatic->>'IndexNumber')::integer, 0)
				ELSE i.index_number END,
			CASE WHEN i.type IN ('Episode', 'Audio') AND ms.automatic IS NOT NULL
				THEN COALESCE((ms.automatic->>'ParentIndexNumber')::integer, 0)
				ELSE i.parent_index_number END,
			i.local_metadata_hash, i.local_metadata_path, i.local_metadata IS NOT NULL,
			COALESCE((i.media->>'ProbeVersion')::integer, 0),
			COALESCE((i.media->>'FileChangeTimeNs')::bigint, 0),
			COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN (i.media->'EmbeddedMusic'->>'Version')::integer END, 0),
			COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN i.media->'EmbeddedMusic'->>'Title' END, ''),
			COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN (i.media->'EmbeddedMusic'->>'TrackNumber')::integer END, 0),
			COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN (i.media->'EmbeddedMusic'->>'DiscNumber')::integer END, 0),
			COALESCE((i.media->>'AudioDurationExact')::boolean, false),
			COALESCE(i.media->>'AudioDurationReason', ''),
			COALESCE(i.media->'VideoSeekIndexes', 'null'::jsonb) NOT IN ('null'::jsonb, '[]'::jsonb),
			EXISTS(SELECT 1 FROM video_seek_ingest vs WHERE vs.item_id = i.id
				AND vs.index_version = $4
				AND vs.indexes IS NOT NULL
				AND vs.source_revision = `+MediaOperationSourceRevisionSQL+`),
			CASE WHEN jsonb_typeof(i.media->'Streams') = 'array' THEN
				EXISTS(SELECT 1 FROM jsonb_array_elements(i.media->'Streams') s
					WHERE s->>'CodecType' = 'video' AND s->'IsAttachedPicture' = 'true'::jsonb)
			ELSE false END,
			CASE WHEN jsonb_typeof(i.media->'Streams') = 'array' THEN
				EXISTS(SELECT 1 FROM jsonb_array_elements(i.media->'Streams') s
					WHERE s->>'CodecType' = 'video' AND s->'IsExternal' IS DISTINCT FROM 'true'::jsonb
					AND s->'IsAttachedPicture' IS DISTINCT FROM 'true'::jsonb
					AND jsonb_typeof(s->'DolbyVision') = 'object')
			ELSE false END,
			EXISTS(SELECT 1 FROM item_embedded_artwork e WHERE e.item_id = i.id),
			EXISTS(SELECT 1 FROM item_embedded_artwork e WHERE e.item_id = i.id
				AND e.extraction_version = $5
				AND e.probe_version = COALESCE((i.media->>'ProbeVersion')::integer, 0)
				AND e.status IN ('ready', 'none')
				AND e.source_revision = `+embeddedArtworkSourceRevisionSQL+`),
			COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name),
			COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name),
			COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Overview', i.overview),
			COALESCE(ms.automatic_sort_name_explicit, false),
			CASE WHEN COALESCE(ms.automatic_sort_name_explicit, false)
				THEN COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name)
				ELSE (SELECT goby_generated_sort_name(COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name), sort_remove_words, false)
					FROM managed_settings WHERE id = 1) END,
			EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id),
			CASE WHEN i.type IN ('Episode','Movie') THEN EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_nfo) ELSE false END,
			EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_images),
			CASE WHEN i.type IN ('Episode','Movie') THEN
				ms.online_type = i.type
				AND EXISTS(SELECT 1 FROM item_provider_sources p WHERE p.item_id = i.id AND p.provider = 'tmdb')
				AND NOT EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.enrich_online)
			ELSE true END,
			EXISTS(SELECT 1 FROM item_subtitles sub WHERE sub.item_id = i.id AND sub.active),
			EXISTS(SELECT 1 FROM item_bitmap_subtitles bsub WHERE bsub.item_id = i.id AND bsub.active)
			FROM items i
			LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
			WHERE i.root_id = $1 AND i.parent_id = $2 AND NOT i.is_folder
			AND `+database.OrdinaryItemRoleSQL("i")+`
			ORDER BY i.relative_path
			LIMIT $3`, state.root.id, parentID, maxWarmPrefetchEntries, media.VideoSeekIndexVersion, media.EmbeddedArtworkVersion)
		if err == nil {
			m := make(map[string]prefetchedFile)
			scanFailed := false
			for rows.Next() {
				var f prefetchedFile
				if scanErr := rows.Scan(&f.id, &f.relativePath, &f.identity, &f.size, &f.modified,
					&f.path, &f.itemType, &f.indexNumber, &f.parentIndexNumber,
					&f.localHash, &f.localPath, &f.hasLocalNFO,
					&f.probeVersion, &f.fileChangeTimeNs, &f.musicMetadataVersion,
					&f.embeddedTitle, &f.embeddedTrack, &f.embeddedDisc,
					&f.audioDurationExact, &f.audioDurationReason, &f.hasVideoSeekIndexes, &f.hasVideoSeekSettled,
					&f.hasAttachedPicture, &f.hasDolbyVision, &f.hasEmbeddedArtRow, &f.hasCachedEmbeddedArt,
					&f.autoName, &f.autoSortName, &f.autoOverview, &f.sortExplicit, &f.expectedSortName,
					&f.hasLocalImages, &f.pendingNFO, &f.pendingImages, &f.hasOnlineSettled, &f.hasActiveSubtitles, &f.hasActiveBitmapSubtitles); scanErr != nil {
					scanFailed = true
					break
				}
				m[f.relativePath] = f
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil && len(m) > 0 {
				files = m
			}
		}
	}
	return folders, files
}

func (state *scanState) lookupPrefetchedFolder(relative string) (prefetchedFolder, bool) {
	if state.activeDirs == nil || strings.HasPrefix(relative, "//") {
		return prefetchedFolder{}, false
	}
	parentKey := filepath.Clean(filepath.Dir(filepath.FromSlash(relative)))
	parentLease := state.activeDirs[parentKey]
	if parentLease == nil || parentLease.prefetchedFolders == nil {
		return prefetchedFolder{}, false
	}
	folder, ok := parentLease.prefetchedFolders[filepath.ToSlash(relative)]
	return folder, ok
}

func (state *scanState) lookupPrefetchedFile(path string) (prefetchedFile, bool) {
	if state.activeDirs == nil {
		return prefetchedFile{}, false
	}
	dirKey := filepath.Clean(filepath.Dir(path))
	lease := state.activeDirs[dirKey]
	if lease == nil || lease.prefetchedFiles == nil {
		return prefetchedFile{}, false
	}
	file, ok := lease.prefetchedFiles[filepath.ToSlash(path)]
	return file, ok
}

// tryUnchangedFolderFastPath skips the heavy 15-statement folderAttempt write
// transaction when a directory's prefetched catalog snapshot and current
// filesystem state prove no folder metadata, hierarchy, or NFO facts changed.
func (state *scanState) tryUnchangedFolderFastPath(relative, metadataPath, path, name, itemType, parentID string, indexNumber int,
	rejectNFO bool) (string, bool, error) {
	if state.emptyAtStart || state.task.job.ForceProbe || state.recheckLocalMetadata || rejectNFO ||
		metadataPath == "" || strings.HasPrefix(relative, "//") || itemType == "MusicAlbum" || state.walkIO == nil {
		return "", false, nil
	}
	cached, ok := state.lookupPrefetchedFolder(relative)
	if !ok {
		return "", false, nil
	}
	if cached.itemType != itemType || cached.path != path || cached.indexNumber != indexNumber ||
		cached.autoName != name || cached.autoOverview != "" || cached.sortExplicit ||
		cached.autoSortName != cached.expectedSortName ||
		cached.hasLocalNFO || cached.localHash != "" || cached.localPath != "" ||
		cached.pendingNFO || cached.hasActiveThemes || cached.hasActiveExtras {
		return "", false, nil
	}
	dirKey := filepath.Clean(metadataPath)
	lease := state.activeDirs[dirKey]
	if lease == nil || lease.info == nil || media.FileChangeTime(lease.info) <= 0 {
		return "", false, nil
	}
	candidates, nfoKind := folderNFOCandidate(metadataPath, itemType)
	if nfoKind != "" {
		if _, absent := state.walkNFOAbsent(metadataPath, candidates); !absent {
			return "", false, nil
		}
	}
	deferred := state.metadataImport(metadataPath, itemType, true)
	if deferred.online || deferred.recheckOnly {
		return "", false, nil
	}
	// Verify the directory still matches the raw listing captured by walk().
	var dirStat os.FileInfo
	var statErr error
	if err := state.walkIO.Run(state.task.ctx, state.root.id, primaryio.Background, func(ctx context.Context) error {
		fresh, err := state.readPrimaryScanAuthority(ctx)
		if err != nil || !state.walkRow.same(fresh) {
			return errors.Join(err, ErrRootBindingConflict)
		}
		dirStat, statErr = state.opened.Lstat(dirKey)
		return nil
	}); err != nil {
		return "", false, err
	}
	if statErr != nil || !sameSubtitleDirectoryInfo(lease.info, dirStat) {
		return "", false, nil
	}
	knownNoDiskFolderImages := false
	if lease.walkImages != nil && sameSubtitleDirectoryInfo(lease.walkImages.info, dirStat) {
		if state.imageDirectories == nil {
			state.imageDirectories = make(map[string]*imageDirectoryIndex)
		}
		if state.imageDirectories[dirKey] == nil {
			state.imageDirectories[dirKey] = lease.walkImages
		}
		if !lease.walkImages.hasSelectedImages(itemType, metadataPath, true) {
			knownNoDiskFolderImages = true
		}
	}
	// Prove local artwork requires no synchronous or queued work when images are
	// absent both in the catalog and on disk and no prior artwork import is still
	// pending in local_metadata_ingest.
	if deferred.images {
		if !cached.pendingImages && !cached.hasLocalImages && knownNoDiskFolderImages {
			deferred.images = false
		}
	} else if EffectiveLibraryOptions(state.library).EnableLocalImages {
		if cached.hasLocalImages || !knownNoDiskFolderImages {
			return "", false, nil
		}
	}
	if nfoKind != "" {
		deferred.nfo = false
	}
	if deferred.needed() {
		// Lightweight metadata-queue stamp only (3 SQLs instead of 15 SQLs + 3 root opens).
		granted, err := state.readPrimaryScanAuthority(state.task.ctx)
		if err != nil {
			return "", false, err
		}
		tx, err := state.store.beginOwnedTx(state.task.ctx)
		if err != nil {
			return "", false, err
		}
		committed := false
		defer func() {
			if !committed {
				_ = rollbackSidecarTransaction(tx, nil)
			}
		}()
		if _, err := lockScanPublicationProgress(scanProbeAuthorityTx{ctx: state.task.ctx, tx: tx}, state.task); err != nil {
			return "", false, err
		}
		if err := state.store.checkScanOperationRootTx(state.task.ctx, tx, state.task, granted); err != nil {
			return "", false, err
		}
		if err := state.queueMetadataImport(tx, cached.id, deferred); err != nil {
			return "", false, err
		}
		if err := tx.Commit(state.task.ctx); err != nil {
			return "", false, err
		}
		committed = true
	}
	if err := state.recordScanSeen(cached.id); err != nil {
		return "", false, err
	}
	return cached.id, true, nil
}

// matchWarmPrefetchedFile verifies whether a prefetched lightweight file
// fingerprint proves an incoming regular file is unchanged without running
// findStoredFileForRole or unmarshaling media/metadata JSON blobs.
func (state *scanState) matchWarmPrefetchedFile(path, kind string, current hierarchy, info os.FileInfo) (storedFile, *prefetchedFile, bool) {
	if state.emptyAtStart || state.task.job.ForceProbe || state.recheckLocalMetadata {
		return storedFile{}, nil, false
	}
	fp, ok := state.lookupPrefetchedFile(path)
	if !ok {
		return storedFile{}, nil, false
	}
	// Online enrichment only applies to unsettled video items in video-capable
	// libraries. Audio tracks and already-enriched video items retain the warm fast path.
	if state.store.enrichOnlineMetadata && kind != "audio" && scanIngestVideoLibrary(state.library) && !fp.hasOnlineSettled {
		return storedFile{}, nil, false
	}
	relative := filepath.ToSlash(path)
	if !state.scannedIDAvailable(fp.id, relative, scannedRoleOrdinary) {
		return storedFile{}, nil, false
	}
	if fp.size != info.Size() || fp.modified == nil || !fp.modified.Equal(catalogModifiedTime(info)) {
		return storedFile{}, nil, false
	}
	if fp.identity != "" && !samePersistedFileIdentity(info, fp.identity) {
		return storedFile{}, nil, false
	}
	prober := state.scanProber(kind, scannedRoleOrdinary)
	if versioned, ok := prober.(interface{ CacheVersion() int }); ok {
		if fp.probeVersion != versioned.CacheVersion() || fp.fileChangeTimeNs <= 0 || fp.fileChangeTimeNs != media.FileChangeTime(info) {
			return storedFile{}, nil, false
		}
	} else {
		return storedFile{}, nil, false
	}
	if kind == "audio" {
		if versioned, ok := prober.(interface{ MusicMetadataVersion() int }); ok {
			if fp.musicMetadataVersion != versioned.MusicMetadataVersion() {
				return storedFile{}, nil, false
			}
		}
		if fp.hasEmbeddedArtRow && !fp.hasCachedEmbeddedArt {
			return storedFile{}, nil, false
		}
		options := EffectiveLibraryOptions(state.library)
		if options.EnableLocalImages && options.EnableEmbeddedArtwork {
			if _, enabled := state.store.prober.(embeddedArtworkExtractor); enabled &&
				!state.store.defersLocalMetadata(state.library, state.task.job) {
				return storedFile{}, nil, false
			}
		}
	}
	if fp.hasLocalNFO || fp.localHash != "" || fp.localPath != "" || fp.pendingNFO || fp.hasDolbyVision {
		return storedFile{}, nil, false
	}
	// Compute expected item classification & display fields identically to publishScannedMediaAttempt.
	name := cleanName(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
	itemType, parentID, indexNumber, parentIndex := "Movie", current.parentID, 0, 0
	if kind == "audio" {
		itemType = "Audio"
		if current.albumID != "" {
			parentID = current.albumID
		}
		if matches := trackPattern.FindStringSubmatch(name); len(matches) != 0 {
			indexNumber, _ = strconv.Atoi(matches[1])
			name = matches[2]
		}
		if fp.musicMetadataVersion == media.CurrentMusicMetadataVersion {
			if fp.embeddedTitle != "" {
				name = fp.embeddedTitle
			}
			if fp.embeddedTrack > 0 {
				indexNumber = fp.embeddedTrack
			}
			if fp.embeddedDisc > 0 {
				parentIndex = fp.embeddedDisc
			}
		}
	} else {
		matches := episodePattern.FindStringSubmatch(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))
		if state.library.CollectionType == "tvshows" || (state.library.CollectionType == "mixed" && len(matches) != 0) {
			itemType = "Episode"
			if len(matches) != 0 {
				parentIndex, _ = strconv.Atoi(matches[2])
				indexNumber, _ = strconv.Atoi(matches[3])
				if current.seriesID == "" || current.seasonID == "" || current.seasonNumber != parentIndex {
					return storedFile{}, nil, false
				}
				parentID = current.seasonID
			} else if current.seasonID != "" {
				parentID, parentIndex = current.seasonID, current.seasonNumber
			}
		}
	}
	if itemType == "Episode" {
		if _, namedPair := episodeFilePair(path); namedPair {
			return storedFile{}, nil, false
		}
	}
	if state.store.deferVideoSeek && scanIngestVideoLibrary(state.library) &&
		(itemType == "Movie" || itemType == "Episode") && !fp.hasVideoSeekIndexes && !fp.hasVideoSeekSettled {
		return storedFile{}, nil, false
	}
	fullPath := filepath.Join(state.root.path, path)
	if fp.itemType != itemType || fp.path != fullPath || fp.indexNumber != indexNumber || fp.parentIndexNumber != parentIndex ||
		fp.autoName != name || fp.autoOverview != "" || fp.sortExplicit || fp.autoSortName != fp.expectedSortName {
		return storedFile{}, nil, false
	}
	// Require no NFO candidate in the directory's raw listing.
	candidates, nfoKind := fileNFOCandidates(path, itemType)
	if nfoKind != "" {
		if _, absent := state.walkNFOAbsent(filepath.Dir(path), candidates); !absent {
			return storedFile{}, nil, false
		}
	}
	// Claim the matched ID identically to prepareScannedMedia.
	if state.themes != nil {
		claims := state.themes.claimed
		if state.themeLibrary != nil {
			claims = state.themeLibrary.claimed
		}
		key := string(scannedRoleOrdinary) + ":" + state.root.id + ":" + relative
		if previous, exists := claims[fp.id]; exists && previous != key {
			return storedFile{}, nil, false
		}
		claims[fp.id] = key
	}
	stored := storedFile{
		id:                fp.id,
		rootID:            state.root.id,
		relativePath:      fp.relativePath,
		identity:          fp.identity,
		size:              fp.size,
		modified:          fp.modified,
		parentID:          parentID,
		path:              fp.path,
		name:              fp.autoName,
		itemType:          fp.itemType,
		sortName:          fp.autoSortName,
		overview:          fp.autoOverview,
		indexNumber:       fp.indexNumber,
		parentIndexNumber: fp.parentIndexNumber,
		hasLocalImages:    fp.hasLocalImages,
		pendingNFO:        fp.pendingNFO,
		media: &media.Info{
			ProbeVersion:        fp.probeVersion,
			FileChangeTimeNs:    fp.fileChangeTimeNs,
			AudioDurationExact:  fp.audioDurationExact,
			AudioDurationReason: fp.audioDurationReason,
		},
	}
	copied := fp
	return stored, &copied, true
}

// publishWarmPrefetchedFile finishes an unchanged warm-scan file using its
// prefetched scalar fingerprint and cached directory listing, avoiding
// findStoredFileForRole JSON unmarshaling and observeCachedSidecarAbsence
// root-reopen + ReadDir overhead. Returns handled=false to fall back to the
// full single-file path whenever any disk or catalog precondition is unproven.
func (state *scanState) publishWarmPrefetchedFile(path, kind string, current hierarchy, input *scannedMediaInput) (handled bool, resultErr error) {
	fp := input.warmPrefetched
	if fp == nil || input.primary == nil {
		return false, nil
	}
	directoryPath := filepath.Clean(filepath.Dir(path))
	var dirLease *scannedDirectoryLease
	if state.activeDirs != nil {
		dirLease = state.activeDirs[directoryPath]
	}
	if dirLease == nil || dirLease.info == nil {
		return false, nil
	}
	itemType := fp.itemType
	candidates, nfoKind := fileNFOCandidates(path, itemType)
	deferred := state.metadataImport(path, itemType, false)
	deferred.index, deferred.parentIndex = fp.indexNumber, fp.parentIndexNumber
	if itemType == "Episode" && fp.parentIndexNumber > 0 {
		deferred.parentDefined = true
	}
	var walkAbsentLease *scannedDirectoryLease
	var nfoProof *scannedNFOProof
	if deferred.nfo && validImageScanPath(path) {
		if lease, absent := state.walkNFOAbsent(directoryPath, candidates); absent {
			walkAbsentLease = lease
			if deferred.directoryIdentity != "" {
				nfoProof = &scannedNFOProof{directory: directoryPath, identity: deferred.directoryIdentity}
			}
		} else {
			return false, nil
		}
	}
	operation, err := input.primary.preparePublicationIO()
	if err != nil {
		return false, nil
	}
	input.primary.publicationIO = operation
	defer func() {
		resultErr = errors.Join(resultErr, closeScanPublicationIO(operation))
		input.primary.publicationIO = nil
	}()
	var currentInfo os.FileInfo
	var pathErr error
	var provedAbsentNFO, knownNoDiskSubtitles, knownNoDiskImages bool
	dirUnchanged := false
	if err := input.primary.runPublicationMetadata(operation, func(ctx context.Context) error {
		dirStat, statErr := state.opened.Lstat(directoryPath)
		if statErr == nil && sameSubtitleDirectoryInfo(dirLease.info, dirStat) {
			dirUnchanged = true
			if walkAbsentLease != nil && nfoProof != nil {
				entries := make([]nfoIngestEntry, 0, len(candidates))
				for _, candidate := range candidates {
					entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate)})
				}
				nfoProof.nfo = nfoIngestProof{directory: dirStat, entries: entries}
				provedAbsentNFO = true
			}
			if dirLease.walkSubtitles != nil && sameSubtitleDirectoryInfo(dirLease.walkSubtitles.info, dirStat) {
				if state.subtitleDirectories == nil {
					state.subtitleDirectories = make(map[string]*subtitleDirectoryIndex)
				}
				if state.subtitleDirectories[directoryPath] == nil {
					state.subtitleDirectories[directoryPath] = dirLease.walkSubtitles
				}
				subCandidates, subOverflow := dirLease.walkSubtitles.candidates(path)
				bitmapSelection := dirLease.walkSubtitles.bitmap.selection(path)
				if !subOverflow && len(subCandidates) == 0 && !bitmapSelection.overflow && len(bitmapSelection.present) == 0 {
					knownNoDiskSubtitles = true
				}
			}
			if dirLease.walkImages != nil && sameSubtitleDirectoryInfo(dirLease.walkImages.info, dirStat) {
				if state.imageDirectories == nil {
					state.imageDirectories = make(map[string]*imageDirectoryIndex)
				}
				if state.imageDirectories[directoryPath] == nil {
					state.imageDirectories[directoryPath] = dirLease.walkImages
				}
				if !dirLease.walkImages.hasSelectedImages(itemType, path, false) {
					knownNoDiskImages = true
				}
			}
		}
		currentInfo, pathErr = state.opened.Lstat(path)
		return ctx.Err()
	}); err != nil {
		return false, nil
	}
	if !dirUnchanged || pathErr != nil || !currentInfo.Mode().IsRegular() || !sameMediaSourceFile(input.info, currentInfo) {
		return false, nil
	}
	if deferred.nfo && !provedAbsentNFO {
		return false, nil
	}
	if provedAbsentNFO {
		deferred.nfo = false
	}
	options := EffectiveLibraryOptions(state.library)
	_, extractorEnabled := state.store.prober.(embeddedArtworkExtractor)
	needsDeferredEmbeddedArt := itemType == "Audio" && fp.hasAttachedPicture && !fp.hasCachedEmbeddedArt &&
		extractorEnabled && options.EnableLocalImages && options.EnableEmbeddedArtwork
	if deferred.online && fp.hasOnlineSettled {
		deferred.online = false
	}
	if deferred.images && !fp.pendingImages && !fp.hasLocalImages && knownNoDiskImages && !needsDeferredEmbeddedArt {
		deferred.images = false
	}
	seek := state.store.deferVideoSeek && scanIngestVideoLibrary(state.library) &&
		(itemType == "Movie" || itemType == "Episode") && !fp.hasVideoSeekIndexes && !fp.hasVideoSeekSettled
	audioTiming := itemType == "Audio" && state.store.deferAudioTiming &&
		!fp.audioDurationExact && fp.audioDurationReason == "deferred"
	// If disk or catalog has active subtitles, fall back to full path which holds
	// the complete decoded probe needed by scanSubtitles.
	if !knownNoDiskSubtitles || fp.hasActiveSubtitles || fp.hasActiveBitmapSubtitles {
		return false, nil
	}
	// When no deferred work needs to be queued and NFO absence is already proven
	// with no pending NFO row to clear, skip the owned write session completely.
	if nfoKind == "" || (provedAbsentNFO && !fp.pendingNFO && !deferred.needed() && !seek && !audioTiming) {
		nfoProof = nil
	}
	if deferred.needed() || nfoProof != nil || seek || audioTiming {
		noopPair := func(pgx.Tx) error { return nil }
		if err := state.queueCachedIngestWork(input.stored, path, input.primary, deferred, seek, audioTiming, nil, nfoProof, noopPair); err != nil {
			if scanProbeSourceChangedOnly(err) || scanPublicationErrorOnly(err, errScannedNFOChanged) || sidecarAdmissionRetryable(err) {
				return false, nil
			}
			return true, err
		}
	}
	if !deferred.images {
		if !fp.hasLocalImages && knownNoDiskImages {
			if state.task.job.TaskChildID == "" && EffectiveLibraryOptions(state.library).EnableLocalImages {
				if err := state.store.CheckOwnership(state.task.ctx); err != nil {
					return true, err
				}
			}
		} else {
			if err := state.scanImagesWithKnownAbsence(fp.id, itemType, path, false, !fp.hasLocalImages); err != nil {
				return true, err
			}
		}
	}
	if itemType == "Audio" {
		state.queueMusicParent(input.stored.parentID)
	}
	state.recordThemePrimary(path, fp.id, itemType)
	if err := state.recordScanSeen(fp.id); err != nil {
		return true, err
	}
	return true, state.store.maybePersistProgress(state.task)
}
