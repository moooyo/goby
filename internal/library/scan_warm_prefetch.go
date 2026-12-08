package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
const maxWarmPrefetchRootEntries = 65536
const maxForceProbePrefetchFiles = 16384
const maxWarmPrefetchCachedParents = 64

const forceProbePrefetchRootFilesSQL = `WITH pf AS MATERIALIZED (
	SELECT
		(SELECT sort_remove_words FROM managed_settings WHERE id = 1) AS sort_remove_words,
		(SELECT cardinality(sort_remove_words) > 0 FROM managed_settings WHERE id = 1) AS has_sort_remove_words,
		EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) AS has_themes,
		EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) AS has_extras,
		EXISTS(SELECT 1 FROM item_images LIMIT 1) AS has_images,
		EXISTS(SELECT 1 FROM local_metadata_ingest WHERE import_nfo LIMIT 1) AS has_nfo_ingest
)
SELECT i.id, i.root_id, i.relative_path, i.file_identity, i.file_size, i.modified_at, i.media,
	COALESCE(i.parent_id, ''), i.path, i.name, i.type,
	i.sort_name, i.overview, i.index_number, i.parent_index_number,
	i.local_metadata, i.local_metadata_hash, i.local_metadata_path,
	(SELECT jsonb_build_object(
		'Name', ms.automatic->'Name',
		'SortName', ms.automatic->'SortName',
		'Overview', ms.automatic->'Overview',
		'IndexNumber', ms.automatic->'IndexNumber',
		'ParentIndexNumber', ms.automatic->'ParentIndexNumber',
		'ScanSortName', CASE WHEN ms.automatic_sort_name_explicit THEN COALESCE(ms.automatic->>'SortName', '')
			ELSE CASE WHEN pf.has_sort_remove_words THEN goby_generated_sort_name(ms.automatic->>'Name', pf.sort_remove_words) END END)
	 FROM item_metadata_state ms WHERE ms.item_id = i.id),
	(pf.has_images AND EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id)),
	(pf.has_nfo_ingest AND i.type IN ('Episode','Movie') AND EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_nfo)),
	(NOT (pf.has_themes AND EXISTS(SELECT 1 FROM item_theme_resources role WHERE role.resource_item_id = i.id))
	 AND NOT (pf.has_extras AND EXISTS(SELECT 1 FROM item_extra_resources role WHERE role.resource_item_id = i.id)))
FROM items i
CROSS JOIN pf
WHERE i.root_id = $1 AND NOT i.is_folder AND i.relative_path <> ''
LIMIT $2`

type cachedDirLookahead struct {
	info    os.FileInfo
	entries []os.DirEntry
}

type prefetchedImage struct {
	rootID       string
	imageType    string
	imageIndex   int
	relativePath string
	fileIdentity string
	fileSize     int64
	modifiedAt   time.Time
}

type prefetchedSubtitle struct {
	rootID            string
	relativePath      string
	fileIdentity      string
	fileSize          int64
	modifiedAt        time.Time
	changeTimeNs      int64
	codec             string
	language          string
	title             string
	isDefault         bool
	isForced          bool
	isHearingImpaired bool
	mimeType          string
	detached          bool
}

type prefetchedFolder struct {
	id                   string
	relativePath         string
	itemType             string
	path                 string
	indexNumber          int
	localHash            string
	localPath            string
	hasLocalNFO          bool
	hasNFOPair           bool
	hasNFORecoverySource bool
	autoName             string
	autoSortName         string
	autoOverview         string
	sortExplicit         bool
	expectedSortName     string
	hasLocalImages       bool
	imagesPrefetched     bool
	storedImages         []prefetchedImage
	pendingNFO           bool
	pendingImages        bool
	hasActiveThemes      bool
	hasActiveExtras      bool
	hasMusicSource       bool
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
	hasNFOPair               bool
	hasNFORecoverySource     bool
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
	maybeNeedsVideoSeek      bool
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
	imagesPrefetched         bool
	storedImages             []prefetchedImage
	pendingNFO               bool
	pendingImages            bool
	hasOnlineSettled         bool
	hasActiveSubtitles       bool
	hasActiveBitmapSubtitles bool
	subtitlesPrefetched      bool
	storedSubtitles          []prefetchedSubtitle
}

const warmPrefetchFlagsCTE = `WITH prefetch_flags AS MATERIALIZED (
	SELECT
		(SELECT sort_remove_words FROM managed_settings WHERE id = 1) AS sort_remove_words,
		(SELECT cardinality(sort_remove_words) > 0 FROM managed_settings WHERE id = 1) AS has_sort_remove_words,
		ARRAY(SELECT j.id FROM scan_jobs j WHERE j.status = 'Completed' AND NOT EXISTS(
			SELECT 1 FROM task_runs stopped JOIN task_run_children scope ON scope.run_id = stopped.id
			WHERE stopped.task_key = '` + TaskVideoSeekIngestKey + `' AND scope.library_id = j.library_id
			AND stopped.stop_reason = 'administrator' AND scope.state = 'cancelled'
			AND stopped.created_at >= j.finished_at)) AS completed_scan_jobs,
		EXISTS(SELECT 1 FROM local_nfo_recovery_sources LIMIT 1) AS has_nfo_recovery,
		EXISTS(SELECT 1 FROM video_seek_ingest LIMIT 1) AS has_video_seek,
		EXISTS(SELECT 1 FROM item_embedded_artwork LIMIT 1) AS has_embedded_art,
		EXISTS(SELECT 1 FROM item_images LIMIT 1) AS has_images,
		EXISTS(SELECT 1 FROM local_metadata_ingest LIMIT 1) AS has_meta_ingest,
		EXISTS(SELECT 1 FROM item_provider_sources WHERE provider = 'tmdb' LIMIT 1) AS has_tmdb,
		EXISTS(SELECT 1 FROM item_subtitles WHERE active LIMIT 1) AS has_subtitles,
		EXISTS(SELECT 1 FROM item_bitmap_subtitles WHERE active LIMIT 1) AS has_bitmap_subs,
		(EXISTS(SELECT 1 FROM item_theme_resources LIMIT 1) OR EXISTS(SELECT 1 FROM theme_reserved_paths LIMIT 1)) AS has_themes,
		(EXISTS(SELECT 1 FROM item_extra_resources LIMIT 1) OR EXISTS(SELECT 1 FROM extra_reserved_paths LIMIT 1)) AS has_extras
) `

var warmPrefetchFoldersColumns = `i.id, i.relative_path, i.type, i.path, i.index_number,
	i.local_metadata_hash, i.local_metadata_path, i.local_metadata IS NOT NULL,
	COALESCE(i.local_metadata ? 'Pair', false),
	(pf.has_nfo_recovery AND EXISTS(SELECT 1 FROM local_nfo_recovery_sources rs WHERE rs.item_id = i.id AND rs.document_hash = i.local_metadata_hash)),
	COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name),
	COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name),
	COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Overview', i.overview),
	COALESCE(ms.automatic_sort_name_explicit, false),
	CASE WHEN COALESCE(ms.automatic_sort_name_explicit, false)
		THEN COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name)
		WHEN pf.has_sort_remove_words
		THEN goby_generated_sort_name(COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name), pf.sort_remove_words, false)
		ELSE NULL END,
	(pf.has_images AND EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id)),
	(pf.has_meta_ingest AND EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_nfo)),
	(pf.has_meta_ingest AND EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_images)),
	(pf.has_themes AND EXISTS(SELECT 1 FROM item_theme_resources tr WHERE tr.owner_item_id = i.id AND tr.active)),
	(pf.has_extras AND EXISTS(SELECT 1 FROM item_extra_resources er WHERE er.owner_item_id = i.id AND er.active)),
	COALESCE(ms.music_source IS NOT NULL AND ms.music_source <> '{}'::jsonb, false)`

var warmPrefetchFoldersSQL = warmPrefetchFlagsCTE + `SELECT ` + warmPrefetchFoldersColumns + `
	FROM items i
	CROSS JOIN prefetch_flags pf
	LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
	WHERE i.root_id = $1 AND i.parent_id = $2 AND i.is_folder AND i.relative_path NOT LIKE '//%'
	AND ((NOT pf.has_themes AND NOT pf.has_extras) OR ` + database.OrdinaryItemRoleSQL("i") + `)
	ORDER BY i.relative_path
	LIMIT $3`

var warmPrefetchRootFoldersSQL = warmPrefetchFlagsCTE + `SELECT COALESCE(i.parent_id, ''), ` + warmPrefetchFoldersColumns + `
	FROM items i
	CROSS JOIN prefetch_flags pf
	LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
	WHERE i.root_id = $1 AND i.is_folder AND i.relative_path NOT LIKE '//%'
	AND ((NOT pf.has_themes AND NOT pf.has_extras) OR ` + database.OrdinaryItemRoleSQL("i") + `)
	ORDER BY i.relative_path
	LIMIT $2`

const warmPrefetchStreamFactsJoin = ` LEFT JOIN LATERAL (
		SELECT
			COALESCE(bool_or(s->>'CodecType' = 'video'
				AND s->'IsAttachedPicture' IS DISTINCT FROM 'true'::jsonb
				AND s->'IsExternal' IS DISTINCT FROM 'true'::jsonb
				AND COALESCE((s->>'Index')::integer, -1) >= 0
				AND s->>'Codec' IN ('h264', 'hevc')
				AND COALESCE(s->>'PixelFormat', '') <> ''
				AND COALESCE(s->>'TimeBase', '') <> ''), false) AS has_seekable_video,
			COALESCE(bool_or(s->>'CodecType' = 'video' AND s->'IsAttachedPicture' = 'true'::jsonb), false) AS has_attached_picture,
			COALESCE(bool_or(s->>'CodecType' = 'video'
				AND s->'IsExternal' IS DISTINCT FROM 'true'::jsonb
				AND s->'IsAttachedPicture' IS DISTINCT FROM 'true'::jsonb
				AND jsonb_typeof(s->'DolbyVision') = 'object'), false) AS has_dolby_vision
		FROM jsonb_array_elements(CASE WHEN jsonb_typeof(i.media->'Streams') = 'array' THEN i.media->'Streams' ELSE '[]'::jsonb END) s
	) sf ON true `

var warmPrefetchFilesColumns = `i.id, i.relative_path, i.file_identity, i.file_size, i.modified_at,
	i.path, i.type,
	CASE WHEN i.type IN ('Episode', 'Audio') AND ms.automatic IS NOT NULL
		THEN COALESCE((ms.automatic->>'IndexNumber')::integer, 0)
		ELSE i.index_number END,
	CASE WHEN i.type IN ('Episode', 'Audio') AND ms.automatic IS NOT NULL
		THEN COALESCE((ms.automatic->>'ParentIndexNumber')::integer, 0)
		ELSE i.parent_index_number END,
	i.local_metadata_hash, i.local_metadata_path, i.local_metadata IS NOT NULL,
	COALESCE(i.local_metadata ? 'Pair', false),
	(pf.has_nfo_recovery AND EXISTS(SELECT 1 FROM local_nfo_recovery_sources rs WHERE rs.item_id = i.id AND rs.document_hash = i.local_metadata_hash)),
	COALESCE((i.media->>'ProbeVersion')::integer, 0),
	COALESCE((i.media->>'FileChangeTimeNs')::bigint, 0),
	COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN (i.media->'EmbeddedMusic'->>'Version')::integer END, 0),
	COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN i.media->'EmbeddedMusic'->>'Title' END, ''),
	COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN (i.media->'EmbeddedMusic'->>'TrackNumber')::integer END, 0),
	COALESCE(CASE WHEN jsonb_typeof(i.media->'EmbeddedMusic') = 'object' THEN (i.media->'EmbeddedMusic'->>'DiscNumber')::integer END, 0),
	COALESCE((i.media->>'AudioDurationExact')::boolean, false),
	COALESCE(i.media->>'AudioDurationReason', ''),
	COALESCE(i.media->'VideoSeekIndexes', 'null'::jsonb) NOT IN ('null'::jsonb, '[]'::jsonb),
	(vs.item_id IS NOT NULL
		AND (vs.indexes IS NOT NULL OR vs.scan_job_id = ANY(pf.completed_scan_jobs))
		AND vs.source_revision = ` + MediaOperationSourceRevisionSQL + `),
	(COALESCE((i.media->>'FormatStartKnown')::boolean, false)
		AND COALESCE((i.media->>'DurationTicks')::bigint, 0) > 0
		AND COALESCE((i.media->>'DurationTicks')::bigint, 0) <= $4
		AND sf.has_seekable_video),
	sf.has_attached_picture,
	sf.has_dolby_vision,
	(pf.has_embedded_art AND EXISTS(SELECT 1 FROM item_embedded_artwork e WHERE e.item_id = i.id)),
	(pf.has_embedded_art AND EXISTS(SELECT 1 FROM item_embedded_artwork e WHERE e.item_id = i.id
		AND e.extraction_version = $3
		AND e.probe_version = COALESCE((i.media->>'ProbeVersion')::integer, 0)
		AND e.status IN ('ready', 'none')
		AND e.source_revision = ` + embeddedArtworkSourceRevisionSQL + `)),
	COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name),
	COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name),
	COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Overview', i.overview),
	COALESCE(ms.automatic_sort_name_explicit, false),
	CASE WHEN COALESCE(ms.automatic_sort_name_explicit, false)
		THEN COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'SortName', i.sort_name)
		WHEN pf.has_sort_remove_words
		THEN goby_generated_sort_name(COALESCE(COALESCE(CASE WHEN ms.online_type = i.type THEN ms.online_base END, ms.automatic)->>'Name', i.name), pf.sort_remove_words, false)
		ELSE NULL END,
	(pf.has_images AND EXISTS(SELECT 1 FROM item_images im WHERE im.item_id = i.id)),
	CASE WHEN i.type IN ('Episode','Movie') THEN (pf.has_meta_ingest AND EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_nfo)) ELSE false END,
	(pf.has_meta_ingest AND EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.import_images)),
	CASE WHEN i.type IN ('Episode','Movie') THEN
		ms.online_type = i.type
		AND pf.has_tmdb AND EXISTS(SELECT 1 FROM item_provider_sources p WHERE p.item_id = i.id AND p.provider = 'tmdb')
		AND (NOT pf.has_meta_ingest OR NOT EXISTS(SELECT 1 FROM local_metadata_ingest q WHERE q.item_id = i.id AND q.enrich_online))
	ELSE true END,
	(pf.has_subtitles AND EXISTS(SELECT 1 FROM item_subtitles sub WHERE sub.item_id = i.id AND sub.active)),
	(pf.has_bitmap_subs AND EXISTS(SELECT 1 FROM item_bitmap_subtitles bsub WHERE bsub.item_id = i.id AND bsub.active))`

var warmPrefetchFilesSQL = warmPrefetchFlagsCTE + `SELECT ` + warmPrefetchFilesColumns + `
	FROM items i
	CROSS JOIN prefetch_flags pf
	LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
	LEFT JOIN video_seek_ingest vs ON pf.has_video_seek AND vs.item_id = i.id AND vs.index_version = $2` +
	warmPrefetchStreamFactsJoin + `
	WHERE i.root_id = $1 AND i.parent_id = $5 AND NOT i.is_folder
	AND ((NOT pf.has_themes AND NOT pf.has_extras) OR ` + database.OrdinaryItemRoleSQL("i") + `)
	ORDER BY i.relative_path
	LIMIT $6`

var warmPrefetchRootFilesSQL = warmPrefetchFlagsCTE + `SELECT COALESCE(i.parent_id, ''), ` + warmPrefetchFilesColumns + `
	FROM items i
	CROSS JOIN prefetch_flags pf
	LEFT JOIN item_metadata_state ms ON ms.item_id = i.id
	LEFT JOIN video_seek_ingest vs ON pf.has_video_seek AND vs.item_id = i.id AND vs.index_version = $2` +
	warmPrefetchStreamFactsJoin + `
	WHERE i.root_id = $1 AND NOT i.is_folder
	AND ((NOT pf.has_themes AND NOT pf.has_extras) OR ` + database.OrdinaryItemRoleSQL("i") + `)
	ORDER BY i.relative_path
	LIMIT $5`

const warmPrefetchImagesSQL = `SELECT item_id, COALESCE(root_id, ''), image_type, image_index, relative_path, file_identity, file_size, modified_at
	FROM item_images
	WHERE item_id = ANY($1::text[]) AND image_type = ANY($2::text[])
	ORDER BY item_id, image_type, image_index`

const warmPrefetchSubtitlesSQL = `SELECT item_id, COALESCE(root_id, ''), relative_path, file_identity, file_size, modified_at, change_time_ns,
	codec, language, title, is_default, is_forced, is_hearing_impaired, mime_type, detached
	FROM item_subtitles
	WHERE item_id = ANY($1::text[]) AND active
	ORDER BY item_id, relative_path`

func scanPrefetchedFolder(rows pgx.Rows, parentID *string) (prefetchedFolder, error) {
	var f prefetchedFolder
	var expectedSort *string
	dest := make([]any, 0, 22)
	if parentID != nil {
		dest = append(dest, parentID)
	}
	dest = append(dest,
		&f.id, &f.relativePath, &f.itemType, &f.path, &f.indexNumber,
		&f.localHash, &f.localPath, &f.hasLocalNFO, &f.hasNFOPair, &f.hasNFORecoverySource,
		&f.autoName, &f.autoSortName, &f.autoOverview, &f.sortExplicit, &expectedSort,
		&f.hasLocalImages, &f.pendingNFO, &f.pendingImages, &f.hasActiveThemes, &f.hasActiveExtras, &f.hasMusicSource,
	)
	if err := rows.Scan(dest...); err != nil {
		return prefetchedFolder{}, err
	}
	if expectedSort != nil {
		f.expectedSortName = *expectedSort
	} else {
		f.expectedSortName = strings.ToLower(f.autoName)
	}
	return f, nil
}

func scanPrefetchedFile(rows pgx.Rows, parentID *string) (prefetchedFile, error) {
	var f prefetchedFile
	var expectedSort *string
	dest := make([]any, 0, 41)
	if parentID != nil {
		dest = append(dest, parentID)
	}
	dest = append(dest,
		&f.id, &f.relativePath, &f.identity, &f.size, &f.modified,
		&f.path, &f.itemType, &f.indexNumber, &f.parentIndexNumber,
		&f.localHash, &f.localPath, &f.hasLocalNFO, &f.hasNFOPair, &f.hasNFORecoverySource,
		&f.probeVersion, &f.fileChangeTimeNs, &f.musicMetadataVersion,
		&f.embeddedTitle, &f.embeddedTrack, &f.embeddedDisc,
		&f.audioDurationExact, &f.audioDurationReason, &f.hasVideoSeekIndexes, &f.hasVideoSeekSettled, &f.maybeNeedsVideoSeek,
		&f.hasAttachedPicture, &f.hasDolbyVision, &f.hasEmbeddedArtRow, &f.hasCachedEmbeddedArt,
		&f.autoName, &f.autoSortName, &f.autoOverview, &f.sortExplicit, &expectedSort,
		&f.hasLocalImages, &f.pendingNFO, &f.pendingImages, &f.hasOnlineSettled, &f.hasActiveSubtitles, &f.hasActiveBitmapSubtitles,
	)
	if err := rows.Scan(dest...); err != nil {
		return prefetchedFile{}, err
	}
	if expectedSort != nil {
		f.expectedSortName = *expectedSort
	} else {
		f.expectedSortName = strings.ToLower(f.autoName)
	}
	return f, nil
}

func (state *scanState) queryPrefetchedImages(cachedStmt bool, itemIDs []string) (map[string][]prefetchedImage, bool) {
	var rows pgx.Rows
	var err error
	if cachedStmt {
		rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchImagesSQL, pgx.QueryExecModeCacheStatement, itemIDs, scannedImageTypes)
	} else {
		rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchImagesSQL, itemIDs, scannedImageTypes)
	}
	if err != nil {
		return nil, false
	}
	byItem := make(map[string][]prefetchedImage, len(itemIDs))
	scanFailed := false
	for rows.Next() {
		var itemID string
		var img prefetchedImage
		if scanErr := rows.Scan(&itemID, &img.rootID, &img.imageType, &img.imageIndex,
			&img.relativePath, &img.fileIdentity, &img.fileSize, &img.modifiedAt); scanErr != nil {
			scanFailed = true
			break
		}
		byItem[itemID] = append(byItem[itemID], img)
	}
	rows.Close()
	if scanFailed || rows.Err() != nil {
		return nil, false
	}
	return byItem, true
}

func (state *scanState) queryPrefetchedSubtitles(cachedStmt bool, itemIDs []string) (map[string][]prefetchedSubtitle, bool) {
	var rows pgx.Rows
	var err error
	if cachedStmt {
		rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchSubtitlesSQL, pgx.QueryExecModeCacheStatement, itemIDs)
	} else {
		rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchSubtitlesSQL, itemIDs)
	}
	if err != nil {
		return nil, false
	}
	byItem := make(map[string][]prefetchedSubtitle, len(itemIDs))
	scanFailed := false
	for rows.Next() {
		var itemID string
		var sub prefetchedSubtitle
		if scanErr := rows.Scan(&itemID, &sub.rootID, &sub.relativePath, &sub.fileIdentity,
			&sub.fileSize, &sub.modifiedAt, &sub.changeTimeNs,
			&sub.codec, &sub.language, &sub.title, &sub.isDefault, &sub.isForced, &sub.isHearingImpaired, &sub.mimeType,
			&sub.detached); scanErr != nil {
			scanFailed = true
			break
		}
		byItem[itemID] = append(byItem[itemID], sub)
	}
	rows.Close()
	if scanFailed || rows.Err() != nil {
		return nil, false
	}
	return byItem, true
}

// prefetchRootCatalog loads all lightweight folder, file, image, and subtitle
// fingerprints for a bounded root in at most 4 pooled queries so warm rescans
// of multi-folder movie and TV libraries avoid O(directories) prefetch round-trips.
// Roots exceeding maxWarmPrefetchEntries folders or files fall back cleanly to
// per-parent prefetchDirectoryCatalog queries.
func (state *scanState) prefetchRootCatalog() {
	state.rootPrefetchAttempted = true
	if state.emptyAtStart || state.store == nil || state.store.pool == nil {
		return
	}
	cachedStmt := usePoolCachedStatement(state.store.pool)
	var imageItemIDs []string
	var subtitleItemIDs []string

	// 1. Prefetch all folders for this root if within maxWarmPrefetchRootEntries.
	// Even during ForceProbe=true, plain unchanged non-MusicAlbum directories have
	// no media probe to invalidate and can reuse prefetched folder fingerprints.
	{
		var rows pgx.Rows
		var err error
		if cachedStmt {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchRootFoldersSQL, pgx.QueryExecModeCacheStatement,
				state.root.id, maxWarmPrefetchRootEntries+1)
		} else {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchRootFoldersSQL,
				state.root.id, maxWarmPrefetchRootEntries+1)
		}
		if err == nil {
			byParent := make(map[string]map[string]prefetchedFolder)
			var folderImageIDs []string
			count := 0
			scanFailed := false
			for rows.Next() {
				count++
				if count > maxWarmPrefetchRootEntries {
					break
				}
				var parentID string
				f, scanErr := scanPrefetchedFolder(rows, &parentID)
				if scanErr != nil {
					scanFailed = true
					break
				}
				if f.hasLocalImages && !f.pendingImages {
					folderImageIDs = append(folderImageIDs, f.id)
				}
				children := byParent[parentID]
				if children == nil {
					children = make(map[string]prefetchedFolder)
					byParent[parentID] = children
				}
				children[f.relativePath] = f
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil && count <= maxWarmPrefetchRootEntries {
				state.prefetchedFoldersByParent = byParent
				state.rootFoldersPrefetched = true
				imageItemIDs = append(imageItemIDs, folderImageIDs...)
			}
		}
	}

	// 2. Prefetch all files for this root if within maxWarmPrefetchRootEntries.
	if !state.task.job.ForceProbe {
		var rows pgx.Rows
		var err error
		if cachedStmt {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchRootFilesSQL, pgx.QueryExecModeCacheStatement,
				state.root.id, media.VideoSeekIndexVersion, media.EmbeddedArtworkVersion, media.MaxVideoSeekDurationTicks, maxWarmPrefetchRootEntries+1)
		} else {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchRootFilesSQL,
				state.root.id, media.VideoSeekIndexVersion, media.EmbeddedArtworkVersion, media.MaxVideoSeekDurationTicks, maxWarmPrefetchRootEntries+1)
		}
		if err == nil {
			byParent := make(map[string]map[string]prefetchedFile)
			var fileImageIDs []string
			var fileSubIDs []string
			count := 0
			scanFailed := false
			for rows.Next() {
				count++
				if count > maxWarmPrefetchRootEntries {
					break
				}
				var parentID string
				f, scanErr := scanPrefetchedFile(rows, &parentID)
				if scanErr != nil {
					scanFailed = true
					break
				}
				if f.hasLocalImages && !f.pendingImages {
					fileImageIDs = append(fileImageIDs, f.id)
				}
				if f.hasActiveSubtitles && !f.hasActiveBitmapSubtitles {
					fileSubIDs = append(fileSubIDs, f.id)
				}
				children := byParent[parentID]
				if children == nil {
					children = make(map[string]prefetchedFile)
					byParent[parentID] = children
				}
				children[f.relativePath] = f
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil && count <= maxWarmPrefetchRootEntries {
				state.prefetchedFilesByParent = byParent
				state.rootFilesPrefetched = true
				imageItemIDs = append(imageItemIDs, fileImageIDs...)
				subtitleItemIDs = append(subtitleItemIDs, fileSubIDs...)
			}
		}
	} else {
		// ForceProbe=true still re-probes every file, so prefetch ordinary storedFile
		// snapshots once per root (bounded by maxForceProbePrefetchFiles) to avoid
		// O(N) per-file findStoredFileForRole round-trips before probing.
		var rows pgx.Rows
		var err error
		if cachedStmt {
			rows, err = state.store.pool.Query(state.task.ctx, forceProbePrefetchRootFilesSQL, pgx.QueryExecModeCacheStatement,
				state.root.id, maxForceProbePrefetchFiles+1)
		} else {
			rows, err = state.store.pool.Query(state.task.ctx, forceProbePrefetchRootFilesSQL,
				state.root.id, maxForceProbePrefetchFiles+1)
		}
		if err == nil {
			byRel := make(map[string]storedFile)
			count := 0
			scanFailed := false
			for rows.Next() {
				count++
				if count > maxForceProbePrefetchFiles {
					break
				}
				stored, scanErr := readStoredFile(scannedRoleRow{row: rows})
				if errors.Is(scanErr, errScannedMediaRoleConflict) {
					// Leave non-ordinary rows uncached so findStoredFileForRole enforces
					// exact role conflict rejection on disk encounter.
					continue
				}
				if scanErr != nil {
					scanFailed = true
					break
				}
				byRel[stored.relativePath] = stored
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil && count <= maxForceProbePrefetchFiles {
				state.prefetchedForceProbeFiles = byRel
				state.rootForceProbeFilesPrefetched = true
			}
		}
	}

	// 3. Batch-prefetch local image descriptors for all root-prefetched items.
	if len(imageItemIDs) > 0 && EffectiveLibraryOptions(state.library).EnableLocalImages {
		if byItem, ok := state.queryPrefetchedImages(cachedStmt, imageItemIDs); ok {
			if state.rootFoldersPrefetched {
				for _, folders := range state.prefetchedFoldersByParent {
					for k, f := range folders {
						if f.hasLocalImages && !f.pendingImages {
							f.imagesPrefetched = true
							f.storedImages = byItem[f.id]
							folders[k] = f
						}
					}
				}
			}
			if state.rootFilesPrefetched {
				for _, files := range state.prefetchedFilesByParent {
					for k, f := range files {
						if f.hasLocalImages && !f.pendingImages {
							f.imagesPrefetched = true
							f.storedImages = byItem[f.id]
							files[k] = f
						}
					}
				}
			}
		}
	}

	// 4. Batch-prefetch active text subtitle descriptors for all root-prefetched files.
	if state.rootFilesPrefetched && len(subtitleItemIDs) > 0 {
		if byItem, ok := state.queryPrefetchedSubtitles(cachedStmt, subtitleItemIDs); ok {
			for _, files := range state.prefetchedFilesByParent {
				for k, f := range files {
					if f.hasActiveSubtitles && !f.hasActiveBitmapSubtitles {
						f.subtitlesPrefetched = true
						f.storedSubtitles = byItem[f.id]
						files[k] = f
					}
				}
			}
		}
	}
}

// prefetchDirectoryCatalog loads lightweight scalar fingerprints for immediate
// child folders and files of parentID in bounded pooled queries so warm rescans
// avoid per-file JSON decoding, per-folder write transactions, and redundant
// artwork/subtitle re-queueing. When prefetchRootCatalog already loaded the full
// root snapshot, lookups complete in memory without querying PostgreSQL.
func (state *scanState) prefetchDirectoryCatalog(parentID string, hasSubdirs, hasMedia bool) (map[string]prefetchedFolder, map[string]prefetchedFile) {
	if state.emptyAtStart || parentID == "" || state.store == nil || state.store.pool == nil {
		return nil, nil
	}
	var folders map[string]prefetchedFolder
	var files map[string]prefetchedFile
	needFolders := hasSubdirs
	needFiles := hasMedia && !state.task.job.ForceProbe
	if needFolders {
		if state.rootFoldersPrefetched {
			folders = state.prefetchedFoldersByParent[parentID]
			needFolders = false
		} else if state.prefetchedFoldersByParent != nil {
			if cached, ok := state.prefetchedFoldersByParent[parentID]; ok {
				folders = cached
				needFolders = false
			}
		}
	}
	if needFiles {
		if state.rootFilesPrefetched {
			files = state.prefetchedFilesByParent[parentID]
			needFiles = false
		} else if state.prefetchedFilesByParent != nil {
			if cached, ok := state.prefetchedFilesByParent[parentID]; ok {
				files = cached
				needFiles = false
			}
		}
	}
	if !needFolders && !needFiles {
		return folders, files
	}
	cachedStmt := usePoolCachedStatement(state.store.pool)
	var imageItemIDs []string
	var subtitleItemIDs []string
	if needFolders {
		var rows pgx.Rows
		var err error
		if cachedStmt {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchFoldersSQL, pgx.QueryExecModeCacheStatement, state.root.id, parentID, maxWarmPrefetchEntries)
		} else {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchFoldersSQL, state.root.id, parentID, maxWarmPrefetchEntries)
		}
		if err == nil {
			m := make(map[string]prefetchedFolder)
			scanFailed := false
			for rows.Next() {
				f, scanErr := scanPrefetchedFolder(rows, nil)
				if scanErr != nil {
					scanFailed = true
					break
				}
				if f.hasLocalImages && !f.pendingImages {
					imageItemIDs = append(imageItemIDs, f.id)
				}
				m[f.relativePath] = f
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil {
				if len(m) > 0 {
					folders = m
				}
				if state.prefetchedFoldersByParent == nil {
					state.prefetchedFoldersByParent = make(map[string]map[string]prefetchedFolder)
				} else if len(state.prefetchedFoldersByParent) >= maxWarmPrefetchCachedParents {
					clear(state.prefetchedFoldersByParent)
				}
				state.prefetchedFoldersByParent[parentID] = folders
			}
		}
	}
	if needFiles {
		var rows pgx.Rows
		var err error
		if cachedStmt {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchFilesSQL, pgx.QueryExecModeCacheStatement,
				state.root.id, media.VideoSeekIndexVersion, media.EmbeddedArtworkVersion, media.MaxVideoSeekDurationTicks, parentID, maxWarmPrefetchEntries)
		} else {
			rows, err = state.store.pool.Query(state.task.ctx, warmPrefetchFilesSQL,
				state.root.id, media.VideoSeekIndexVersion, media.EmbeddedArtworkVersion, media.MaxVideoSeekDurationTicks, parentID, maxWarmPrefetchEntries)
		}
		if err == nil {
			m := make(map[string]prefetchedFile)
			scanFailed := false
			for rows.Next() {
				f, scanErr := scanPrefetchedFile(rows, nil)
				if scanErr != nil {
					scanFailed = true
					break
				}
				if f.hasLocalImages && !f.pendingImages {
					imageItemIDs = append(imageItemIDs, f.id)
				}
				if f.hasActiveSubtitles && !f.hasActiveBitmapSubtitles {
					subtitleItemIDs = append(subtitleItemIDs, f.id)
				}
				m[f.relativePath] = f
			}
			rows.Close()
			if !scanFailed && rows.Err() == nil {
				if len(m) > 0 {
					files = m
				}
				if state.prefetchedFilesByParent == nil {
					state.prefetchedFilesByParent = make(map[string]map[string]prefetchedFile)
				} else if len(state.prefetchedFilesByParent) >= maxWarmPrefetchCachedParents {
					clear(state.prefetchedFilesByParent)
				}
				state.prefetchedFilesByParent[parentID] = files
			}
		}
	}
	if len(imageItemIDs) > 0 && EffectiveLibraryOptions(state.library).EnableLocalImages {
		if byItem, ok := state.queryPrefetchedImages(cachedStmt, imageItemIDs); ok {
			if needFolders {
				for k, f := range folders {
					if f.hasLocalImages && !f.pendingImages {
						f.imagesPrefetched = true
						f.storedImages = byItem[f.id]
						folders[k] = f
					}
				}
			}
			if needFiles {
				for k, f := range files {
					if f.hasLocalImages && !f.pendingImages {
						f.imagesPrefetched = true
						f.storedImages = byItem[f.id]
						files[k] = f
					}
				}
			}
		}
	}
	if len(subtitleItemIDs) > 0 {
		if byItem, ok := state.queryPrefetchedSubtitles(cachedStmt, subtitleItemIDs); ok {
			for k, f := range files {
				if f.hasActiveSubtitles && !f.hasActiveBitmapSubtitles {
					f.subtitlesPrefetched = true
					f.storedSubtitles = byItem[f.id]
					files[k] = f
				}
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

// walkSelectedNFOCandidate returns the highest-priority candidate in candidates
// whose basename exists in the cached directory listing, or "" if none exists.
func (state *scanState) walkSelectedNFOCandidate(directory string, candidates []string) (string, bool) {
	if len(candidates) == 0 || state.activeDirs == nil {
		return "", false
	}
	lease := state.activeDirs[filepath.Clean(directory)]
	if lease == nil || lease.info == nil || media.FileChangeTime(lease.info) <= 0 {
		return "", false
	}
	for _, candidate := range candidates {
		if _, exists := lease.nfoNames[filepath.Base(candidate)]; exists {
			return candidate, true
		}
	}
	return "", true
}

// verifyWarmLocalNFOUnchanged proves inside an active storage I/O phase that
// the highest-priority local NFO candidate on disk is still expectedPath and
// its exact raw bytes still match expectedHash without any directory mutation.
func (state *scanState) verifyWarmLocalNFOUnchanged(ctx context.Context, dirKey string, dirStat os.FileInfo,
	candidates []string, expectedPath, expectedHash string) (bool, nfoIngestProof) {
	if expectedPath == "" || expectedHash == "" || len(candidates) == 0 || dirStat == nil {
		return false, nfoIngestProof{}
	}
	selected, ok := state.walkSelectedNFOCandidate(dirKey, candidates)
	if !ok || selected == "" || filepath.ToSlash(selected) != expectedPath {
		return false, nfoIngestProof{}
	}
	before, err := state.opened.Lstat(selected)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxLocalNFOBytes || media.FileChangeTime(before) <= 0 {
		return false, nfoIngestProof{}
	}
	data, found, invalid, err := readLocalNFO(ctx, state.opened, selected)
	if err != nil || invalid || !found {
		return false, nfoIngestProof{}
	}
	after, err := state.opened.Lstat(selected)
	if err != nil || !sameLocalNFOFile(before, after) {
		return false, nfoIngestProof{}
	}
	afterDir, err := state.opened.Lstat(dirKey)
	if err != nil || !sameSubtitleDirectoryInfo(dirStat, afterDir) {
		return false, nfoIngestProof{}
	}
	digest := sha256.Sum256(data)
	if hex.EncodeToString(digest[:]) != expectedHash {
		return false, nfoIngestProof{}
	}
	entries := make([]nfoIngestEntry, 0, len(candidates))
	for _, candidate := range candidates {
		if filepath.ToSlash(candidate) == expectedPath {
			entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate), info: after})
			break
		}
		entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate)})
	}
	return true, nfoIngestProof{directory: afterDir, entries: entries}
}

// verifyWarmLocalImagesUnchanged proves inside an active storage I/O phase that
// every local artwork candidate selected by the directory listing matches the
// prefetched item_images rows 1-to-1 in type, index, path, root, inode, size,
// and mtime. Sibling items sharing an artwork file reuse one cached Lstat per
// directory lease.
func (state *scanState) verifyWarmLocalImagesUnchanged(dirKey string, dirStat os.FileInfo,
	itemType, mediaPath string, isFolder bool, stored []prefetchedImage) bool {
	if state == nil || dirStat == nil || state.activeDirs == nil {
		return false
	}
	cleanKey := filepath.Clean(dirKey)
	lease := state.activeDirs[cleanKey]
	if lease == nil || lease.walkImages == nil || !sameSubtitleDirectoryInfo(lease.walkImages.info, dirStat) {
		return false
	}
	selected := lease.walkImages.selectedNames(itemType, mediaPath, isFolder)
	expectedCount := 0
	for _, imageType := range scannedImageTypes {
		expectedCount += len(selected[imageType])
	}
	if expectedCount != len(stored) {
		return false
	}
	if expectedCount == 0 {
		return true
	}
	expected := make(map[string]prefetchedImage, len(stored))
	for _, img := range stored {
		if img.rootID != state.root.id {
			return false
		}
		key := img.imageType + ":" + strconv.Itoa(img.imageIndex)
		expected[key] = img
	}
	if len(expected) != len(stored) {
		return false
	}
	if lease.verifiedImageInfo == nil {
		lease.verifiedImageInfo = make(map[string]os.FileInfo, 4)
	}
	for _, imageType := range scannedImageTypes {
		for index, filename := range selected[imageType] {
			relPath := filepath.ToSlash(filepath.Join(cleanKey, filename))
			row, found := expected[imageType+":"+strconv.Itoa(index)]
			if !found || row.relativePath != relPath {
				return false
			}
			fileInfo, cached := lease.verifiedImageInfo[relPath]
			if !cached {
				info, err := state.opened.Lstat(filepath.FromSlash(relPath))
				if err != nil || !info.Mode().IsRegular() || info.Size() > maxLocalImageBytes {
					return false
				}
				lease.verifiedImageInfo[relPath] = info
				fileInfo = info
			}
			if fileInfo.Size() != row.fileSize ||
				!catalogModifiedTime(fileInfo).Equal(row.modifiedAt) ||
				!samePersistedFileIdentity(fileInfo, row.fileIdentity) {
				return false
			}
		}
	}
	return true
}

// verifyWarmLocalSubtitlesUnchanged proves inside an active storage I/O phase
// that every text subtitle candidate selected by the directory listing matches
// the prefetched active item_subtitles rows 1-to-1 in path, root, identity,
// size, mtime, and ctime (and that no bitmap or detached subtitle is present).
func (state *scanState) verifyWarmLocalSubtitlesUnchanged(dirKey string, dirStat os.FileInfo,
	mediaPath string, stored []prefetchedSubtitle) bool {
	if state == nil || dirStat == nil || state.activeDirs == nil || len(stored) == 0 {
		return false
	}
	cleanKey := filepath.Clean(dirKey)
	lease := state.activeDirs[cleanKey]
	if lease == nil || lease.walkSubtitles == nil || !sameSubtitleDirectoryInfo(lease.walkSubtitles.info, dirStat) {
		return false
	}
	subCandidates, subOverflow := lease.walkSubtitles.candidates(mediaPath)
	bitmapSelection := lease.walkSubtitles.bitmap.selection(mediaPath)
	if subOverflow || bitmapSelection.overflow || len(bitmapSelection.present) != 0 || len(subCandidates) != len(stored) {
		return false
	}
	expected := make(map[string]prefetchedSubtitle, len(stored))
	for _, sub := range stored {
		if sub.detached || sub.rootID != state.root.id || sub.changeTimeNs <= 0 || sub.relativePath == "" {
			return false
		}
		expected[sub.relativePath] = sub
	}
	if len(expected) != len(stored) {
		return false
	}
	for _, cand := range subCandidates {
		relPath := filepath.ToSlash(filepath.Join(cleanKey, cand.filename))
		row, found := expected[relPath]
		if !found {
			return false
		}
		fileInfo, err := state.opened.Lstat(filepath.FromSlash(relPath))
		if err != nil || !fileInfo.Mode().IsRegular() || fileInfo.Size() <= 0 || fileInfo.Size() > maxOwnedSubtitleBytes {
			return false
		}
		if fileInfo.Size() != row.fileSize ||
			!catalogModifiedTime(fileInfo).Equal(row.modifiedAt) ||
			!samePersistedFileIdentity(fileInfo, row.fileIdentity) ||
			media.FileChangeTime(fileInfo) != row.changeTimeNs ||
			row.codec != cand.info.Codec ||
			row.language != cand.info.Language ||
			row.title != cand.info.Title ||
			row.isDefault != cand.info.IsDefault ||
			row.isForced != cand.info.IsForced ||
			row.isHearingImpaired != cand.info.IsHearingImpaired ||
			row.mimeType != cand.info.MIMEType {
			return false
		}
	}
	return true
}

// tryUnchangedFolderFastPath skips the heavy 15-statement folderAttempt write
// transaction when a directory's prefetched catalog snapshot and current
// filesystem state prove no folder metadata, hierarchy, NFO, or artwork facts changed.
func (state *scanState) tryUnchangedFolderFastPath(relative, metadataPath, path, name, itemType, parentID string, indexNumber int,
	rejectNFO bool) (string, bool, error) {
	if state.emptyAtStart || state.recheckLocalMetadata || rejectNFO ||
		metadataPath == "" || strings.HasPrefix(relative, "//") || state.walkIO == nil {
		return "", false, nil
	}
	// ForceProbe refreshes media files (and MusicAlbum metadata aggregations);
	// plain unchanged non-MusicAlbum directories with no local NFO or artwork
	// have no media probe to invalidate.
	if state.task.job.ForceProbe && itemType == "MusicAlbum" {
		return "", false, nil
	}
	cached, ok := state.lookupPrefetchedFolder(relative)
	if !ok {
		return "", false, nil
	}
	// Unsettled MusicAlbum folders fall through to folderAttempt so incomplete
	// prior scans still enqueue an album refresh; settled unchanged albums skip it.
	if itemType == "MusicAlbum" && !cached.hasMusicSource {
		return "", false, nil
	}
	options := EffectiveLibraryOptions(state.library)
	hasExistingNFO := cached.hasLocalNFO && cached.localHash != "" && cached.localPath != ""
	if state.task.job.ForceProbe && (hasExistingNFO || cached.hasLocalImages || cached.pendingNFO || cached.pendingImages) {
		return "", false, nil
	}
	if hasExistingNFO {
		if !options.EnableLocalMetadata || cached.hasNFOPair || cached.pendingNFO {
			return "", false, nil
		}
		if scanIngestVideoLibrary(state.library) && state.store.nfoRecoveryWritable(state.root) && !cached.hasNFORecoverySource {
			return "", false, nil
		}
		if cached.itemType != itemType || cached.path != path || cached.indexNumber != indexNumber ||
			cached.autoSortName != cached.expectedSortName ||
			cached.hasActiveThemes || cached.hasActiveExtras {
			return "", false, nil
		}
	} else {
		if cached.itemType != itemType || cached.path != path || cached.indexNumber != indexNumber ||
			cached.autoName != name || cached.autoOverview != "" || cached.sortExplicit ||
			cached.autoSortName != cached.expectedSortName ||
			cached.hasLocalNFO || cached.localHash != "" || cached.localPath != "" ||
			cached.pendingNFO || cached.hasActiveThemes || cached.hasActiveExtras {
			return "", false, nil
		}
	}
	dirKey := filepath.Clean(metadataPath)
	lease := state.activeDirs[dirKey]
	if lease == nil || lease.info == nil || media.FileChangeTime(lease.info) <= 0 {
		return "", false, nil
	}
	candidates, nfoKind := folderNFOCandidate(metadataPath, itemType)
	if nfoKind != "" {
		if hasExistingNFO {
			selected, ok := state.walkSelectedNFOCandidate(metadataPath, candidates)
			if !ok || filepath.ToSlash(selected) != cached.localPath {
				return "", false, nil
			}
		} else if _, absent := state.walkNFOAbsent(metadataPath, candidates); !absent {
			return "", false, nil
		}
	} else if hasExistingNFO {
		return "", false, nil
	}
	deferred := state.metadataImport(metadataPath, itemType, true)
	if deferred.online || deferred.recheckOnly {
		return "", false, nil
	}
	// Verify the directory still matches the raw listing captured by walk(),
	// along with any existing local NFO bytes and local artwork descriptors.
	var dirStat os.FileInfo
	var statErr error
	nfoVerified := !hasExistingNFO
	imagesVerified := false
	var folderNFOProof nfoIngestProof
	if err := state.walkIO.Run(state.task.ctx, state.root.id, primaryio.Background, func(ctx context.Context) error {
		fresh, err := state.readPrimaryScanAuthority(ctx)
		if err != nil || !state.walkRow.same(fresh) {
			return errors.Join(err, ErrRootBindingConflict)
		}
		dirStat, statErr = state.opened.Lstat(dirKey)
		if statErr != nil || !sameSubtitleDirectoryInfo(lease.info, dirStat) {
			return nil
		}
		if hasExistingNFO {
			nfoVerified, folderNFOProof = state.verifyWarmLocalNFOUnchanged(ctx, dirKey, dirStat, candidates, cached.localPath, cached.localHash)
		} else if nfoVerified && len(candidates) > 0 {
			entries := make([]nfoIngestEntry, 0, len(candidates))
			for _, candidate := range candidates {
				entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate)})
			}
			folderNFOProof = nfoIngestProof{directory: dirStat, entries: entries}
		}
		if nfoVerified && options.EnableLocalImages && !cached.pendingImages {
			if !cached.hasLocalImages {
				imagesVerified = state.cacheWalkImagesAbsent(dirKey, dirStat, itemType, metadataPath, true)
			} else if cached.imagesPrefetched {
				imagesVerified = state.verifyWarmLocalImagesUnchanged(dirKey, dirStat, itemType, metadataPath, true, cached.storedImages)
			}
		}
		return nil
	}); err != nil {
		return "", false, err
	}
	if statErr != nil || !sameSubtitleDirectoryInfo(lease.info, dirStat) || !nfoVerified {
		return "", false, nil
	}
	// Prove local artwork requires no synchronous or queued work when images are
	// proven unchanged (absent or 1-to-1 matched on disk) and no prior artwork
	// import is still pending in local_metadata_ingest.
	if deferred.images {
		if !cached.pendingImages && imagesVerified {
			deferred.images = false
		}
	} else if options.EnableLocalImages {
		if cached.hasLocalImages || !imagesVerified {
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
		if len(folderNFOProof.entries) > 0 {
			owned, ok := tx.(*ownedTx)
			if !ok || owned.ctx == nil {
				return "", false, nil
			}
			deadline, ok := owned.ctx.Deadline()
			if !ok {
				return "", false, nil
			}
			proofCtx, cancel := context.WithDeadline(state.task.ctx, deadline.Add(-scanReconciliationRollbackSpace))
			proofErr := state.walkIO.RunImmediate(proofCtx, state.root.id, primaryio.Background, func(work context.Context) error {
				return folderNFOProof.verify(work, func() (*os.Root, error) {
					return state.opened.OpenRoot(".")
				}, dirKey)
			})
			cancel()
			if proofErr != nil {
				if fatal := localNFOFatalReadError(state.task.ctx, proofErr); fatal != nil {
					return "", false, fatal
				}
				return "", false, nil
			}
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
	options := EffectiveLibraryOptions(state.library)
	if kind == "audio" {
		if versioned, ok := prober.(interface{ MusicMetadataVersion() int }); ok {
			if fp.musicMetadataVersion != versioned.MusicMetadataVersion() {
				return storedFile{}, nil, false
			}
		}
		if fp.hasEmbeddedArtRow && !fp.hasCachedEmbeddedArt {
			return storedFile{}, nil, false
		}
		if options.EnableLocalImages && options.EnableEmbeddedArtwork {
			if _, enabled := state.store.prober.(embeddedArtworkExtractor); enabled &&
				!state.store.defersLocalMetadata(state.library, state.task.job) {
				return storedFile{}, nil, false
			}
		}
	}
	if fp.pendingNFO || fp.hasDolbyVision || fp.hasNFOPair {
		return storedFile{}, nil, false
	}
	hasExistingNFO := fp.hasLocalNFO && fp.localHash != "" && fp.localPath != ""
	if hasExistingNFO {
		if !options.EnableLocalMetadata {
			return storedFile{}, nil, false
		}
		if scanIngestVideoLibrary(state.library) && state.store.nfoRecoveryWritable(state.root) && !fp.hasNFORecoverySource {
			return storedFile{}, nil, false
		}
	} else if fp.hasLocalNFO || fp.localHash != "" || fp.localPath != "" {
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
		(itemType == "Movie" || itemType == "Episode") && fp.maybeNeedsVideoSeek && !fp.hasVideoSeekIndexes && !fp.hasVideoSeekSettled {
		return storedFile{}, nil, false
	}
	fullPath := filepath.Join(state.root.path, path)
	if fp.itemType != itemType || fp.path != fullPath || fp.autoSortName != fp.expectedSortName {
		return storedFile{}, nil, false
	}
	if !hasExistingNFO {
		if fp.indexNumber != indexNumber || fp.parentIndexNumber != parentIndex ||
			fp.autoName != name || fp.autoOverview != "" || fp.sortExplicit {
			return storedFile{}, nil, false
		}
	}
	// Pre-filter NFO candidate membership against the walker's raw directory listing.
	candidates, nfoKind := fileNFOCandidates(path, itemType)
	if nfoKind != "" {
		if hasExistingNFO {
			selected, ok := state.walkSelectedNFOCandidate(filepath.Dir(path), candidates)
			if !ok || filepath.ToSlash(selected) != fp.localPath {
				return storedFile{}, nil, false
			}
		} else if _, absent := state.walkNFOAbsent(filepath.Dir(path), candidates); !absent {
			return storedFile{}, nil, false
		}
	} else if hasExistingNFO {
		return storedFile{}, nil, false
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
// findStoredFileForRole JSON unmarshaling, observeCachedSidecarAbsence
// root-reopen + ReadDir overhead, and redundant local NFO/artwork re-queueing.
// Returns handled=false to fall back to the full single-file path whenever any
// disk or catalog precondition is unproven.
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
	options := EffectiveLibraryOptions(state.library)
	hasExistingNFO := fp.hasLocalNFO && fp.localHash != "" && fp.localPath != ""
	candidates, nfoKind := fileNFOCandidates(path, itemType)
	deferred := state.metadataImport(path, itemType, false)
	deferred.index, deferred.parentIndex = fp.indexNumber, fp.parentIndexNumber
	if itemType == "Episode" && fp.parentIndexNumber > 0 {
		deferred.parentDefined = true
	}
	var walkAbsentLease *scannedDirectoryLease
	var nfoProof *scannedNFOProof
	if deferred.nfo && validImageScanPath(path) {
		if hasExistingNFO {
			selected, ok := state.walkSelectedNFOCandidate(directoryPath, candidates)
			if !ok || filepath.ToSlash(selected) != fp.localPath {
				return false, nil
			}
		} else if lease, absent := state.walkNFOAbsent(directoryPath, candidates); absent {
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
	var provedAbsentNFO, provedUnchangedNFO, knownNoDiskSubtitles, verifiedStoredSubtitles, knownNoDiskImages, verifiedStoredImages bool
	dirUnchanged := false
	if err := input.primary.runPublicationMetadata(operation, func(ctx context.Context) error {
		dirStat, statErr := state.opened.Lstat(directoryPath)
		if statErr == nil && sameSubtitleDirectoryInfo(dirLease.info, dirStat) {
			dirUnchanged = true
			if hasExistingNFO {
				var existingProof nfoIngestProof
				provedUnchangedNFO, existingProof = state.verifyWarmLocalNFOUnchanged(ctx, directoryPath, dirStat, candidates, fp.localPath, fp.localHash)
				if provedUnchangedNFO && deferred.directoryIdentity != "" {
					nfoProof = &scannedNFOProof{directory: directoryPath, identity: deferred.directoryIdentity, nfo: existingProof}
				}
			} else if walkAbsentLease != nil && nfoProof != nil {
				entries := make([]nfoIngestEntry, 0, len(candidates))
				for _, candidate := range candidates {
					entries = append(entries, nfoIngestEntry{name: filepath.Base(candidate)})
				}
				nfoProof.nfo = nfoIngestProof{directory: dirStat, entries: entries}
				provedAbsentNFO = true
			}
			if !fp.hasActiveBitmapSubtitles {
				if !fp.hasActiveSubtitles {
					knownNoDiskSubtitles = state.cacheWalkSubtitlesAbsent(directoryPath, dirStat, path)
				} else if fp.subtitlesPrefetched {
					verifiedStoredSubtitles = state.verifyWarmLocalSubtitlesUnchanged(directoryPath, dirStat, path, fp.storedSubtitles)
				}
			}
			if options.EnableLocalImages && !fp.pendingImages {
				if !fp.hasLocalImages {
					knownNoDiskImages = state.cacheWalkImagesAbsent(directoryPath, dirStat, itemType, path, false)
				} else if fp.imagesPrefetched {
					verifiedStoredImages = state.verifyWarmLocalImagesUnchanged(directoryPath, dirStat, itemType, path, false, fp.storedImages)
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
	if hasExistingNFO && !provedUnchangedNFO {
		return false, nil
	}
	if deferred.nfo && !provedAbsentNFO && !provedUnchangedNFO {
		return false, nil
	}
	if provedAbsentNFO || provedUnchangedNFO {
		deferred.nfo = false
	}
	_, extractorEnabled := state.store.prober.(embeddedArtworkExtractor)
	needsDeferredEmbeddedArt := itemType == "Audio" && fp.hasAttachedPicture && !fp.hasCachedEmbeddedArt &&
		extractorEnabled && options.EnableLocalImages && options.EnableEmbeddedArtwork
	if deferred.online && fp.hasOnlineSettled {
		deferred.online = false
	}
	imagesProvenUnchanged := !fp.pendingImages && !needsDeferredEmbeddedArt &&
		((!fp.hasLocalImages && knownNoDiskImages) || (deferred.images && fp.hasLocalImages && verifiedStoredImages))
	if deferred.images && imagesProvenUnchanged {
		deferred.images = false
	}
	seek := state.store.deferVideoSeek && scanIngestVideoLibrary(state.library) &&
		(itemType == "Movie" || itemType == "Episode") && fp.maybeNeedsVideoSeek && !fp.hasVideoSeekIndexes && !fp.hasVideoSeekSettled
	audioTiming := itemType == "Audio" && state.store.deferAudioTiming &&
		!fp.audioDurationExact && fp.audioDurationReason == "deferred"
	// If disk or catalog subtitles are not proven unchanged (or bitmap/detached
	// subtitles exist), fall back to the full path which holds the decoded probe.
	subtitlesProvenUnchanged := (!fp.hasActiveSubtitles && !fp.hasActiveBitmapSubtitles && knownNoDiskSubtitles) ||
		(!fp.hasActiveBitmapSubtitles && fp.hasActiveSubtitles && verifiedStoredSubtitles)
	if !subtitlesProvenUnchanged {
		return false, nil
	}
	// When no deferred work needs to be queued and NFO state is already proven
	// with no pending NFO row to clear, skip the owned write session completely.
	if nfoKind == "" || ((provedAbsentNFO || provedUnchangedNFO) && !fp.pendingNFO && !deferred.needed() && !seek && !audioTiming) {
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
		if imagesProvenUnchanged {
			if state.task.job.TaskChildID == "" && options.EnableLocalImages && !state.store.defersLocalMetadata(state.library, state.task.job) {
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
	// Unchanged warm audio tracks do not mark their album dirty; album refreshes
	// are driven only by actual track additions, updates, moves, or deletions.
	state.recordThemePrimary(path, fp.id, itemType)
	if err := state.recordScanSeen(fp.id); err != nil {
		return true, err
	}
	return true, state.store.maybePersistProgress(state.task)
}
