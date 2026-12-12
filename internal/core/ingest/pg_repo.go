package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/kernel/probe"
)

const maxMultiEpisodeSpan = 8

// EpisodeSegmentSlice describes a single episode's [StartMS, EndMS) window
// inside a shared multi-episode physical media asset.
type EpisodeSegmentSlice struct {
	StartMS int64
	EndMS   int64
}

// MultiEpisodeSpan returns the number of episodes covered by parsed.
// Ranges wider than maxMultiEpisodeSpan are clamped back to 1 (single episode)
// to guard against malformed filenames.
func MultiEpisodeSpan(parsed ParsedMedia) int {
	if parsed.Kind != ItemKindEpisode || parsed.EpisodeNumber <= 0 || parsed.EndEpisodeNumber <= parsed.EpisodeNumber {
		return 1
	}
	span := parsed.EndEpisodeNumber - parsed.EpisodeNumber + 1
	if span > maxMultiEpisodeSpan {
		return 1
	}
	return span
}

// ComputeMultiEpisodeSlices partitions durationMS across span episodes.
// When chapters cleanly partition into span valid non-overlapping intervals,
// chapter boundaries are used; otherwise proportional slices are returned
// (or zero ranges when durationMS == 0 or durationMS < span).
func ComputeMultiEpisodeSlices(durationMS int64, chapters []probe.ChapterFacts, span int) []EpisodeSegmentSlice {
	if span <= 1 {
		dur := max(durationMS, int64(0))
		return []EpisodeSegmentSlice{{StartMS: 0, EndMS: dur}}
	}

	if len(chapters) == span {
		valid := true
		for i, ch := range chapters {
			if ch.StartMS < 0 || ch.EndMS <= ch.StartMS {
				valid = false
				break
			}
			if i > 0 && ch.StartMS < chapters[i-1].EndMS {
				valid = false
				break
			}
		}
		if valid {
			out := make([]EpisodeSegmentSlice, span)
			for i, ch := range chapters {
				out[i] = EpisodeSegmentSlice{StartMS: ch.StartMS, EndMS: ch.EndMS}
			}
			return out
		}
	}

	out := make([]EpisodeSegmentSlice, span)
	if durationMS < int64(span) {
		return out
	}
	for i := 0; i < span; i++ {
		out[i] = EpisodeSegmentSlice{
			StartMS: (durationMS * int64(i)) / int64(span),
			EndMS:   (durationMS * int64(i+1)) / int64(span),
		}
	}
	return out
}

// ExpandMultiEpisodeParsed derives a clean per-episode ParsedMedia for ep from
// a multi-episode file's parsed attributes.
func ExpandMultiEpisodeParsed(parsed ParsedMedia, ep int) ParsedMedia {
	cp := parsed
	cp.EpisodeNumber = ep
	cp.EndEpisodeNumber = 0

	if parsed.SeriesCanonicalKey != "" {
		seriesIdentity := strings.TrimPrefix(parsed.SeriesCanonicalKey, "series:")
		cp.CanonicalKey = fmt.Sprintf("episode:%s:s%02de%02d", seriesIdentity, parsed.SeasonNumber, ep)
	} else {
		cp.CanonicalKey = fmt.Sprintf("%s:e%02d", parsed.CanonicalKey, ep)
	}

	genericFirst := parsed.Title == "" ||
		parsed.Title == fmt.Sprintf("Episode %d", parsed.EpisodeNumber) ||
		parsed.Title == fmt.Sprintf("Episode %02d", parsed.EpisodeNumber)
	switch {
	case genericFirst:
		cp.Title = fmt.Sprintf("Episode %02d", ep)
	case ep == parsed.EpisodeNumber:
		cp.Title = parsed.Title
	default:
		cp.Title = fmt.Sprintf("%s (Episode %02d)", parsed.Title, ep)
	}
	cp.SortTitle = makeSortTitle(cp.Title)
	return cp
}

var (
	_ Repository           = (*PGRepository)(nil)
	_ RelocationRepository = (*PGRepository)(nil)
)

// PGRepository implements Repository against the RFC v1.2 PostgreSQL 17 schema
// using standard concurrent MVCC transactions with zero global single-writer lock.
type PGRepository struct {
	pool *pgxpool.Pool
}

// NewPGRepository creates a PostgreSQL-backed ingest Repository using pool.
func NewPGRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool}
}

// LoadExistingAssets loads active media_assets (and missing assets with a
// non-empty fingerprint for cross-scan rename relocation) for libraryID keyed
// by rel_path so Scanner can skip unchanged files and match moves in O(1).
func (r *PGRepository) LoadExistingAssets(ctx context.Context, libraryID int64) (map[string]ExistingAsset, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}

	rows, err := r.pool.Query(ctx, `
		SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.media_revision, a.fingerprint, a.status, a.sidecar_digest
		FROM media_assets a
		LEFT JOIN media_versions v ON v.id = a.version_id
		WHERE a.library_id = $1
		  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))`,
		libraryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	existing := make(map[string]ExistingAsset)
	for rows.Next() {
		var a ExistingAsset
		if err := rows.Scan(
			&a.AssetID, &a.ItemID, &a.RelPath, &a.FileSize, &a.MtimeNS,
			&a.MediaRevision, &a.Fingerprint, &a.Status, &a.SidecarDigest,
		); err != nil {
			return nil, err
		}
		existing[a.RelPath] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return existing, nil
}

type versionCacheKey struct {
	itemID int64
	label  string
}

// UpsertBatch commits a batch of scanned assets across catalog_items, catalog_orderings,
// media_versions, media_assets, media_streams, and media_markers in one MVCC transaction.
func (r *PGRepository) UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if len(batch.Assets) == 0 && len(batch.MissingPaths) == 0 {
		return nil, nil
	}

	// Process assets in deterministic canonical order to eliminate cross-transaction
	// row-lock inversion when multiple batches execute concurrently.
	sortedAssets := make([]ScannedAsset, len(batch.Assets))
	copy(sortedAssets, batch.Assets)
	sort.Slice(sortedAssets, func(i, j int) bool {
		if sortedAssets[i].Parsed.CanonicalKey != sortedAssets[j].Parsed.CanonicalKey {
			return sortedAssets[i].Parsed.CanonicalKey < sortedAssets[j].Parsed.CanonicalKey
		}
		return sortedAssets[i].RelPath < sortedAssets[j].RelPath
	})

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Partition into disjoint homogeneous bulk slices (flat movies, single-episode
	// TV assets) and remainder so even mixed libraries and batches containing
	// missing paths or multi-version duplicates execute bulk UNNEST paths.
	flatMovies, tvEpisodes, remainder := partitionBulkAssets(sortedAssets)
	records := make([]UpsertedRecord, 0, len(sortedAssets))

	if len(flatMovies) > 0 {
		recs, err := r.upsertFlatMovieBatchBulk(ctx, tx, libraryID, flatMovies)
		if err != nil {
			return nil, err
		}
		records = append(records, recs...)
	}
	if len(tvEpisodes) > 0 {
		recs, err := r.upsertTVEpisodeBatchBulk(ctx, tx, libraryID, tvEpisodes)
		if err != nil {
			return nil, err
		}
		records = append(records, recs...)
	}

	itemCache := make(map[string]int64, len(remainder))
	versionCache := make(map[versionCacheKey]int64, len(remainder))
	var remainderTouchedContainers []int64

	for _, asset := range remainder {
		label := asset.Parsed.VersionLabel
		if label == "" {
			label = DefaultVersionLabel
		}

		if span := MultiEpisodeSpan(asset.Parsed); span > 1 {
			slices := ComputeMultiEpisodeSlices(asset.Facts.DurationMS, asset.Facts.Chapters, span)
			var sharedAssetID int64
			var mediaRev int32

			for i := 0; i < span; i++ {
				ep := asset.Parsed.EpisodeNumber + i
				epParsed := ExpandMultiEpisodeParsed(asset.Parsed, ep)

				itemID, seriesID, seasonID, err := r.upsertHierarchy(ctx, tx, libraryID, epParsed, itemCache)
				if err != nil {
					return nil, err
				}
				versionID, err := r.ensureMediaVersion(ctx, tx, itemID, label, versionCache)
				if err != nil {
					return nil, err
				}
				if i == 0 {
					sharedAssetID, mediaRev, err = r.upsertMediaAsset(ctx, tx, libraryID, versionID, asset)
					if err != nil {
						return nil, err
					}
					if err := r.replaceMediaStreams(ctx, tx, sharedAssetID, asset); err != nil {
						return nil, err
					}
					if err := r.replaceContainerMarkers(ctx, tx, sharedAssetID, asset); err != nil {
						return nil, err
					}
				}
				if err := r.upsertPlayableSegment(ctx, tx, versionID, 0, sharedAssetID, slices[i].StartMS, slices[i].EndMS); err != nil {
					return nil, err
				}

				records = append(records, UpsertedRecord{
					ItemID:        itemID,
					SeriesID:      seriesID,
					SeasonID:      seasonID,
					VersionID:     versionID,
					AssetID:       sharedAssetID,
					RelPath:       asset.RelPath,
					MediaRevision: mediaRev,
					CanonicalKey:  epParsed.CanonicalKey,
					EpisodeNumber: ep,
				})
			}
			continue
		}

		itemID, seriesID, seasonID, err := r.upsertHierarchy(ctx, tx, libraryID, asset.Parsed, itemCache)
		if err != nil {
			return nil, err
		}

		versionID, err := r.ensureMediaVersion(ctx, tx, itemID, label, versionCache)
		if err != nil {
			return nil, err
		}

		assetID, mediaRev, err := r.upsertMediaAsset(ctx, tx, libraryID, versionID, asset)
		if err != nil {
			return nil, err
		}

		partIdx := max(asset.Parsed.PartIndex, 0)
		durMS := max(asset.Facts.DurationMS, int64(0))
		if err := r.upsertPlayableSegment(ctx, tx, versionID, partIdx, assetID, 0, durMS); err != nil {
			return nil, err
		}

		if err := r.replaceMediaStreams(ctx, tx, assetID, asset); err != nil {
			return nil, err
		}

		if err := r.replaceContainerMarkers(ctx, tx, assetID, asset); err != nil {
			return nil, err
		}

		records = append(records, UpsertedRecord{
			ItemID:        itemID,
			SeriesID:      seriesID,
			SeasonID:      seasonID,
			VersionID:     versionID,
			AssetID:       assetID,
			RelPath:       asset.RelPath,
			MediaRevision: mediaRev,
			CanonicalKey:  asset.Parsed.CanonicalKey,
			EpisodeNumber: asset.Parsed.EpisodeNumber,
		})
	}

	if len(batch.MissingPaths) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE media_assets
			SET status = 'missing', updated_at = now()
			WHERE library_id = $1
			  AND status = 'active'
			  AND rel_path = ANY($2::text[])`,
			libraryID, batch.MissingPaths,
		); err != nil {
			return nil, err
		}
	}

	if len(remainder) > 0 {
		for _, rec := range records[len(flatMovies)+len(tvEpisodes):] {
			if rec.SeriesID > 0 {
				remainderTouchedContainers = append(remainderTouchedContainers, rec.SeriesID)
			}
			if rec.SeasonID > 0 {
				remainderTouchedContainers = append(remainderTouchedContainers, rec.SeasonID)
			}
		}
		if len(remainderTouchedContainers) > 0 {
			if err := r.refreshContainerItemCountsTx(ctx, tx, remainderTouchedContainers); err != nil {
				return nil, err
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return records, nil
}

// MarkMissing transitions active media_assets at relPaths to status='missing'
// without deleting catalog_items or user_item_state watch history.
func (r *PGRepository) MarkMissing(ctx context.Context, libraryID int64, relPaths []string) (int, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("ingest: nil pg pool")
	}
	if len(relPaths) == 0 {
		return 0, nil
	}

	tag, err := r.pool.Exec(ctx, `
		UPDATE media_assets
		SET status = 'missing', updated_at = now()
		WHERE library_id = $1
		  AND status = 'active'
		  AND rel_path = ANY($2::text[])`,
		libraryID, relPaths,
	)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// RelocateAssets updates rel_path and mtime_ns in-place for moved or renamed
// media_assets, preserving asset_id, streams, attachments, markers, and segcache.
func (r *PGRepository) RelocateAssets(ctx context.Context, libraryID int64, moves []RelocateRequest) ([]UpsertedRecord, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if len(moves) == 0 {
		return nil, nil
	}

	sortedMoves := make([]RelocateRequest, len(moves))
	copy(sortedMoves, moves)
	sort.Slice(sortedMoves, func(i, j int) bool {
		return sortedMoves[i].AssetID < sortedMoves[j].AssetID
	})

	assetIDs := make([]int64, len(sortedMoves))
	newPaths := make([]string, len(sortedMoves))
	mtimes := make([]int64, len(sortedMoves))
	for i, m := range sortedMoves {
		assetIDs[i] = m.AssetID
		newPaths[i] = m.NewRelPath
		mtimes[i] = m.MtimeNS
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		UPDATE media_assets AS a
		SET rel_path   = u.new_rel_path,
		    mtime_ns   = u.mtime_ns,
		    status     = 'active',
		    updated_at = now()
		FROM unnest($2::bigint[], $3::text[], $4::bigint[]) AS u(asset_id, new_rel_path, mtime_ns),
		     media_versions AS v
		WHERE a.id = u.asset_id
		  AND a.library_id = $1
		  AND v.id = a.version_id
		RETURNING v.item_id, a.version_id, a.id, a.rel_path, a.media_revision`,
		libraryID, assetIDs, newPaths, mtimes,
	)
	if err != nil {
		return nil, err
	}

	records := make([]UpsertedRecord, 0, len(sortedMoves))
	for rows.Next() {
		var rec UpsertedRecord
		if err := rows.Scan(&rec.ItemID, &rec.VersionID, &rec.AssetID, &rec.RelPath, &rec.MediaRevision); err != nil {
			rows.Close()
			return nil, err
		}
		records = append(records, rec)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return records, nil
}

func (r *PGRepository) upsertHierarchy(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	parsed ParsedMedia,
	itemCache map[string]int64,
) (itemID, seriesID, seasonID int64, err error) {
	scheme := normalizeOrderingScheme(parsed.OrderingScheme)

	switch parsed.Kind {
	case ItemKindEpisode:
		if parsed.SeriesCanonicalKey != "" {
			seriesTitle := parsed.SeriesTitle
			if seriesTitle == "" {
				seriesTitle = parsed.Title
			}
			seriesSort := parsed.SeriesSortTitle
			if seriesSort == "" {
				seriesSort = makeSortTitle(seriesTitle)
			}
			seriesID, err = r.upsertCatalogItem(
				ctx, tx, libraryID, ItemKindSeries,
				parsed.SeriesCanonicalKey, seriesTitle, seriesSort, parsed.ReleaseYear, itemCache,
			)
			if err != nil {
				return 0, 0, 0, err
			}
		}

		if parsed.SeasonCanonicalKey != "" {
			seasonTitle := parsed.SeasonTitle
			if seasonTitle == "" {
				seasonTitle = fmt.Sprintf("Season %d", parsed.SeasonNumber)
			}
			seasonSort := fmt.Sprintf("Season %04d", parsed.SeasonNumber)
			seasonID, err = r.upsertCatalogItem(
				ctx, tx, libraryID, ItemKindSeason,
				parsed.SeasonCanonicalKey, seasonTitle, seasonSort, 0, itemCache,
			)
			if err != nil {
				return 0, 0, 0, err
			}
			var parentPtr, seriesPtr *int64
			if seriesID > 0 {
				parentPtr = &seriesID
				seriesPtr = &seriesID
			}
			if err := r.upsertCatalogOrdering(ctx, tx, seasonID, scheme, parentPtr, seriesPtr, parsed.SeasonNumber, parsed.SeasonNumber); err != nil {
				return 0, 0, 0, err
			}
		}

		epID, err := r.upsertCatalogItem(
			ctx, tx, libraryID, ItemKindEpisode,
			parsed.CanonicalKey, parsed.Title, parsed.SortTitle, parsed.ReleaseYear, itemCache,
		)
		if err != nil {
			return 0, 0, 0, err
		}

		var parentPtr, seriesPtr *int64
		if seasonID > 0 {
			parentPtr = &seasonID
		} else if seriesID > 0 {
			parentPtr = &seriesID
		}
		if seriesID > 0 {
			seriesPtr = &seriesID
		}
		if err := r.upsertCatalogOrdering(ctx, tx, epID, scheme, parentPtr, seriesPtr, parsed.SeasonNumber, parsed.EpisodeNumber); err != nil {
			return 0, 0, 0, err
		}
		if len(parsed.ExternalIDs) > 0 {
			targetID := seriesID
			if targetID <= 0 {
				targetID = epID
			}
			if err := r.upsertItemExternalIDs(ctx, tx, targetID, parsed.ExternalIDs); err != nil {
				return 0, 0, 0, err
			}
		}
		return epID, seriesID, seasonID, nil

	case ItemKindTrack:
		var albumID int64
		if parsed.AlbumCanonicalKey != "" {
			albumTitle := parsed.AlbumTitle
			if albumTitle == "" {
				albumTitle = parsed.Title
			}
			albumSort := parsed.AlbumSortTitle
			if albumSort == "" {
				albumSort = makeSortTitle(albumTitle)
			}
			albumID, err = r.upsertCatalogItem(
				ctx, tx, libraryID, ItemKindAlbum,
				parsed.AlbumCanonicalKey, albumTitle, albumSort, parsed.ReleaseYear, itemCache,
			)
			if err != nil {
				return 0, 0, 0, err
			}
		}

		trackID, err := r.upsertCatalogItem(
			ctx, tx, libraryID, ItemKindTrack,
			parsed.CanonicalKey, parsed.Title, parsed.SortTitle, parsed.ReleaseYear, itemCache,
		)
		if err != nil {
			return 0, 0, 0, err
		}

		if albumID > 0 {
			if err := r.upsertCatalogOrdering(ctx, tx, trackID, scheme, &albumID, &albumID, parsed.DiscNumber, parsed.TrackNumber); err != nil {
				return 0, 0, 0, err
			}
		}
		if len(parsed.ExternalIDs) > 0 {
			if err := r.upsertItemExternalIDs(ctx, tx, trackID, parsed.ExternalIDs); err != nil {
				return 0, 0, 0, err
			}
		}
		return trackID, 0, 0, nil

	default:
		kind := normalizeCatalogKind(parsed.Kind)
		id, err := r.upsertCatalogItem(
			ctx, tx, libraryID, kind,
			parsed.CanonicalKey, parsed.Title, parsed.SortTitle, parsed.ReleaseYear, itemCache,
		)
		if err != nil {
			return 0, 0, 0, err
		}
		if len(parsed.ExternalIDs) > 0 {
			if err := r.upsertItemExternalIDs(ctx, tx, id, parsed.ExternalIDs); err != nil {
				return 0, 0, 0, err
			}
		}
		return id, 0, 0, nil
	}
}

func (r *PGRepository) upsertCatalogItem(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	kind string,
	canonicalKey string,
	title string,
	sortTitle string,
	releaseYear int16,
	cache map[string]int64,
) (int64, error) {
	cacheKey := dbScopedCanonicalKey(libraryID, canonicalKey)
	if id, ok := cache[cacheKey]; ok {
		return id, nil
	}

	if title == "" {
		title = canonicalKey
	}
	if sortTitle == "" {
		sortTitle = makeSortTitle(title)
	}
	var yearPtr *int16
	if releaseYear > 0 {
		y := releaseYear
		yearPtr = &y
	}

	searchText := buildIngestSearchText(title, releaseYear)
	var id int64
	err := tx.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year, search_text)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (library_id, canonical_key) WHERE deleted_at IS NULL DO UPDATE SET
			title        = COALESCE(NULLIF(catalog_items.title, ''), EXCLUDED.title),
			sort_title   = COALESCE(NULLIF(catalog_items.sort_title, ''), EXCLUDED.sort_title),
			release_year = COALESCE(catalog_items.release_year, EXCLUDED.release_year),
			search_text  = CASE WHEN catalog_items.search_text = '' THEN EXCLUDED.search_text ELSE catalog_items.search_text END,
			updated_at   = now()
		RETURNING id`,
		libraryID, kind, canonicalKey, title, sortTitle, yearPtr, searchText,
	).Scan(&id)
	if err != nil {
		return 0, err
	}
	cache[cacheKey] = id
	return id, nil
}

func (r *PGRepository) upsertCatalogOrdering(
	ctx context.Context,
	tx pgx.Tx,
	itemID int64,
	scheme string,
	parentID *int64,
	seriesID *int64,
	groupNum int,
	itemNum int,
) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (item_id, scheme) DO UPDATE SET
			parent_id = EXCLUDED.parent_id,
			series_id = EXCLUDED.series_id,
			group_num = EXCLUDED.group_num,
			item_num  = EXCLUDED.item_num`,
		itemID, scheme, parentID, seriesID, groupNum, itemNum,
	)
	return err
}

func (r *PGRepository) ensureMediaVersion(
	ctx context.Context,
	tx pgx.Tx,
	itemID int64,
	label string,
	cache map[versionCacheKey]int64,
) (int64, error) {
	key := versionCacheKey{itemID: itemID, label: label}
	if id, ok := cache[key]; ok {
		return id, nil
	}

	var existingID int64
	err := tx.QueryRow(ctx, `
		SELECT id
		FROM media_versions
		WHERE item_id = $1 AND label = $2
		ORDER BY id ASC
		LIMIT 1`,
		itemID, label,
	).Scan(&existingID)
	if err == nil {
		cache[key] = existingID
		return existingID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}

	var hasExisting bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM media_versions WHERE item_id = $1)`,
		itemID,
	).Scan(&hasExisting); err != nil {
		return 0, err
	}

	var newID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO media_versions (item_id, label, is_default)
		VALUES ($1, $2, $3)
		ON CONFLICT (item_id, label) DO UPDATE SET label = EXCLUDED.label
		RETURNING id`,
		itemID, label, !hasExisting,
	).Scan(&newID)
	if err != nil {
		return 0, err
	}
	cache[key] = newID
	return newID, nil
}

// UpdateSidecarDigests persists deterministic sidecar digests for unchanged media
// assets in a single bulk UNNEST statement so subsequent rescans skip duplicate
// metadata_import / subtitle_extract jobs.
func (r *PGRepository) UpdateSidecarDigests(ctx context.Context, libraryID int64, updates []SidecarDigestUpdate) error {
	if r == nil || r.pool == nil {
		return errors.New("ingest: nil pg pool")
	}
	if len(updates) == 0 {
		return nil
	}
	sorted := make([]SidecarDigestUpdate, len(updates))
	copy(sorted, updates)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].AssetID < sorted[j].AssetID
	})
	assetIDs := make([]int64, len(sorted))
	digests := make([]string, len(sorted))
	for i, u := range sorted {
		assetIDs[i] = u.AssetID
		digests[i] = u.SidecarDigest
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE media_assets AS a
		SET sidecar_digest = u.digest,
		    updated_at = now()
		FROM unnest($2::bigint[], $3::text[]) AS u(asset_id, digest)
		WHERE a.id = u.asset_id AND a.library_id = $1`,
		libraryID, assetIDs, digests,
	)
	return err
}

var _ SidecarDigestRepository = (*PGRepository)(nil)

func (r *PGRepository) upsertMediaAsset(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	versionID int64,
	asset ScannedAsset,
) (int64, int32, error) {
	fileSize := max(asset.FileSize, int64(0))
	durationMS := max(asset.Facts.DurationMS, int64(0))
	bitrateBPS := max(asset.Facts.BitrateBPS, int64(0))
	mediaRev := asset.MediaRevision
	if mediaRev < 1 {
		mediaRev = 1
	}
	probeSource := normalizeProbeSource(asset.Facts.ProbeSource)
	container := asset.Facts.Container
	if container == "" {
		container = ContainerHint(asset.RelPath)
	}

	var assetID int64
	var persistedRev int32
	err := tx.QueryRow(ctx, `
		INSERT INTO media_assets (
			version_id, part_index, library_id, rel_path,
			file_size, mtime_ns, fingerprint, container,
			duration_ms, bitrate_bps, media_revision, status, probe_source, sidecar_digest, updated_at
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10, $11, 'active', $12, $13, now()
		)
		ON CONFLICT (library_id, rel_path) DO UPDATE SET
			version_id     = EXCLUDED.version_id,
			part_index     = EXCLUDED.part_index,
			file_size      = EXCLUDED.file_size,
			mtime_ns       = EXCLUDED.mtime_ns,
			fingerprint    = EXCLUDED.fingerprint,
			container      = EXCLUDED.container,
			duration_ms    = EXCLUDED.duration_ms,
			bitrate_bps    = EXCLUDED.bitrate_bps,
			media_revision = GREATEST(media_assets.media_revision + 1, EXCLUDED.media_revision),
			index_blob_key = '',
			index_version  = 0,
			status         = 'active',
			probe_source   = EXCLUDED.probe_source,
			sidecar_digest = EXCLUDED.sidecar_digest,
			updated_at     = now()
		RETURNING id, media_revision`,
		versionID, asset.Parsed.PartIndex, libraryID, asset.RelPath,
		fileSize, asset.MtimeNS, asset.Fingerprint, container,
		durationMS, bitrateBPS, mediaRev, probeSource, asset.SidecarDigest,
	).Scan(&assetID, &persistedRev)
	if err != nil {
		return 0, 0, err
	}
	return assetID, persistedRev, nil
}

func (r *PGRepository) upsertPlayableSegment(
	ctx context.Context,
	tx pgx.Tx,
	versionID int64,
	partIndex int,
	assetID int64,
	startMS int64,
	endMS int64,
) error {
	partIndex = max(partIndex, 0)
	startMS = max(startMS, int64(0))
	if endMS < 0 || (endMS > 0 && endMS <= startMS) {
		endMS = 0
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (version_id, part_index) DO UPDATE SET
			asset_id = EXCLUDED.asset_id,
			start_ms = EXCLUDED.start_ms,
			end_ms   = EXCLUDED.end_ms`,
		versionID, partIndex, assetID, startMS, endMS,
	)
	return err
}

func (r *PGRepository) replaceMediaStreams(ctx context.Context, tx pgx.Tx, assetID int64, asset ScannedAsset) error {
	if _, err := tx.Exec(ctx, `DELETE FROM media_streams WHERE asset_id = $1`, assetID); err != nil {
		return err
	}
	if len(asset.Facts.Streams) == 0 && len(asset.SidecarSubtitles) == 0 {
		return nil
	}

	pgBatch := &pgx.Batch{}
	maxIdx := -1

	const insertStreamSQL = `
		INSERT INTO media_streams (
			asset_id, stream_index, kind, codec, profile, bit_depth, chroma,
			width, height, is_interlaced, color_space, color_transfer, dv_profile,
			channels, channel_layout, sample_rate, language, title,
			is_default, is_forced, is_external, blob_key
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7,
			$8, $9, $10, $11, $12, $13,
			$14, $15, $16, $17, $18,
			$19, $20, $21, $22
		)
		ON CONFLICT (asset_id, stream_index) DO UPDATE SET
			kind           = EXCLUDED.kind,
			codec          = EXCLUDED.codec,
			profile        = EXCLUDED.profile,
			bit_depth      = EXCLUDED.bit_depth,
			chroma         = EXCLUDED.chroma,
			width          = EXCLUDED.width,
			height         = EXCLUDED.height,
			is_interlaced  = EXCLUDED.is_interlaced,
			color_space    = EXCLUDED.color_space,
			color_transfer = EXCLUDED.color_transfer,
			dv_profile     = EXCLUDED.dv_profile,
			channels       = EXCLUDED.channels,
			channel_layout = EXCLUDED.channel_layout,
			sample_rate    = EXCLUDED.sample_rate,
			language       = EXCLUDED.language,
			title          = EXCLUDED.title,
			is_default     = EXCLUDED.is_default,
			is_forced      = EXCLUDED.is_forced,
			is_external    = EXCLUDED.is_external,
			blob_key       = EXCLUDED.blob_key`

	for i, st := range asset.Facts.Streams {
		if st.Kind != "video" && st.Kind != "audio" && st.Kind != "subtitle" {
			continue
		}
		idx := st.Index
		if idx < 0 {
			idx = i
		}
		if idx > maxIdx {
			maxIdx = idx
		}
		codec := st.Codec
		if codec == "" {
			codec = "unknown"
		}
		pgBatch.Queue(insertStreamSQL,
			assetID, idx, st.Kind, codec, st.Profile, int16(st.BitDepth), st.Chroma,
			st.Width, st.Height, st.Interlaced, st.ColorSpace, st.ColorTransfer, int16(st.DVProfile),
			int16(st.Channels), st.ChannelLayout, st.SampleRate, st.Language, st.Title,
			st.IsDefault, st.IsForced, false, "",
		)
	}

	nextExternalIdx := maxIdx + 1
	for _, subPath := range asset.SidecarSubtitles {
		info, ok := ParseSubtitleSidecar(asset.RelPath, subPath)
		if !ok {
			continue
		}
		pgBatch.Queue(insertStreamSQL,
			assetID, nextExternalIdx, "subtitle", info.Codec, "", int16(0), "",
			0, 0, false, "", "", int16(0),
			int16(0), "", 0, info.Language, info.Title,
			info.IsDefault, info.IsForced, true, "",
		)
		nextExternalIdx++
	}

	if pgBatch.Len() == 0 {
		return nil
	}
	br := tx.SendBatch(ctx, pgBatch)
	for i := 0; i < pgBatch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	return br.Close()
}

func (r *PGRepository) replaceContainerMarkers(ctx context.Context, tx pgx.Tx, assetID int64, asset ScannedAsset) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM media_markers
		WHERE asset_id = $1 AND kind = 'chapter' AND source = 'container'`,
		assetID,
	); err != nil {
		return err
	}
	if len(asset.Facts.Chapters) == 0 {
		return nil
	}

	pgBatch := &pgx.Batch{}
	for _, ch := range asset.Facts.Chapters {
		startMS := max(ch.StartMS, int64(0))
		endMS := max(ch.EndMS, startMS)
		pgBatch.Queue(`
			INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
			VALUES ($1, 'chapter', $2, $3, $4, 'container')
			ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
				end_ms = EXCLUDED.end_ms,
				title  = EXCLUDED.title,
				source = EXCLUDED.source`,
			assetID, startMS, endMS, ch.Title,
		)
	}

	br := tx.SendBatch(ctx, pgBatch)
	for i := 0; i < pgBatch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	return br.Close()
}

func normalizeExternalIDs(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	norm := make(map[string]string, len(raw))
	for k, v := range raw {
		provider := strings.ToLower(strings.TrimSpace(k))
		extID := strings.TrimSpace(v)
		if provider == "" || extID == "" {
			continue
		}
		if provider == "imdb" {
			extID = strings.ToLower(extID)
		}
		norm[provider] = extID
	}
	if len(norm) == 0 {
		return nil
	}
	return norm
}

// upsertItemExternalIDs persists Stage-1 filename/directory provider IDs into
// both catalog_item_external_ids and catalog_metadata.external_ids JSONB (using
// text-cast JSON for pgx SimpleProtocol compatibility).
func (r *PGRepository) upsertItemExternalIDs(
	ctx context.Context,
	tx pgx.Tx,
	itemID int64,
	externalIDs map[string]string,
) error {
	if itemID <= 0 {
		return nil
	}
	norm := normalizeExternalIDs(externalIDs)
	if len(norm) == 0 {
		return nil
	}

	providers := make([]string, 0, len(norm))
	for p := range norm {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	extIDs := make([]string, len(providers))
	for i, p := range providers {
		extIDs[i] = norm[p]
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		SELECT $1, p, e
		FROM unnest($2::text[], $3::text[]) AS u(p, e)
		ON CONFLICT (item_id, provider) DO UPDATE SET
			ext_id = EXCLUDED.ext_id`,
		itemID, providers, extIDs,
	); err != nil {
		return err
	}

	extJSON, err := json.Marshal(norm)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO catalog_metadata (item_id, external_ids, updated_at)
		VALUES ($1, $2::jsonb, now())
		ON CONFLICT (item_id) DO UPDATE SET
			external_ids = COALESCE(catalog_metadata.external_ids, '{}'::jsonb) || EXCLUDED.external_ids,
			updated_at   = now()`,
		itemID, string(extJSON),
	)
	return err
}

func dbScopedCanonicalKey(libraryID int64, canonicalKey string) string {
	return fmt.Sprintf("lib:%d:%s", libraryID, canonicalKey)
}

func normalizeOrderingScheme(scheme string) string {
	switch scheme {
	case "aired", "dvd", "absolute", "custom":
		return scheme
	default:
		return DefaultOrderingScheme
	}
}

func normalizeCatalogKind(kind string) string {
	switch kind {
	case ItemKindMovie, ItemKindSeries, ItemKindSeason, ItemKindEpisode, ItemKindAlbum, ItemKindTrack, ItemKindOther:
		return kind
	default:
		return ItemKindOther
	}
}

func normalizeProbeSource(src string) string {
	if src == "ffprobe" {
		return "ffprobe"
	}
	return "native"
}
