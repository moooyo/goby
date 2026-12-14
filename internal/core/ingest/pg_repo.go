package ingest

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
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
	_ Repository                    = (*PGRepository)(nil)
	_ RelocationRepository          = (*PGRepository)(nil)
	_ ScopedAssetRepository         = (*PGRepository)(nil)
	_ PagedAssetRepository          = (*PGRepository)(nil)
	_ ScanCheckpointRepository      = (*PGRepository)(nil)
	_ JobSyncRepository             = (*PGRepository)(nil)
	_ AtomicJobRepository           = (*PGRepository)(nil)
	_ SidecarDigestRepository       = (*PGRepository)(nil)
	_ AtomicSidecarDigestRepository = (*PGRepository)(nil)
	_ AssetProbeRepository          = (*PGRepository)(nil)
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

func scanExistingAssetSlice(rows pgx.Rows, limit int) (ExistingAssetPage, error) {
	capHint := min(limit, 256)
	if capHint < 0 {
		capHint = 0
	}
	assets := make([]ExistingAsset, 0, capHint)
	for rows.Next() {
		var a ExistingAsset
		if err := rows.Scan(
			&a.AssetID, &a.ItemID, &a.RelPath, &a.FileSize, &a.MtimeNS, &a.ETag,
			&a.MediaRevision, &a.JobsRevision, &a.Fingerprint, &a.Status, &a.SidecarDigest,
		); err != nil {
			return ExistingAssetPage{}, err
		}
		assets = append(assets, a)
	}
	if err := rows.Err(); err != nil {
		return ExistingAssetPage{}, err
	}
	if len(assets) > limit {
		assets = assets[:limit]
		return ExistingAssetPage{
			Assets:     assets,
			NextCursor: assets[len(assets)-1].RelPath,
			Done:       false,
		}, nil
	}
	return ExistingAssetPage{
		Assets: assets,
		Done:   true,
	}, nil
}

// LoadExistingAssetsPage streams persisted media_assets in strict UTF-8 lexical
// order (rel_path COLLATE "C") using keyset pagination over
// media_assets_lib_rel_path_c_idx so large scans hold only one bounded page.
func (r *PGRepository) LoadExistingAssetsPage(
	ctx context.Context,
	libraryID int64,
	prefix, afterRelPath string,
	limit int,
) (ExistingAssetPage, error) {
	if r == nil || r.pool == nil {
		return ExistingAssetPage{}, errors.New("ingest: nil pg pool")
	}
	if limit <= 0 {
		limit = defaultScanDBPageSize
	}
	fetchLimit := limit + 1
	cleanPrefix := normalizeRelPath(prefix)
	after := normalizeRelPath(afterRelPath)

	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case cleanPrefix == "" && after == "":
		rows, err = r.pool.Query(ctx, `
			SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.etag,
			       a.media_revision, a.jobs_revision, a.fingerprint, a.status, a.sidecar_digest
			FROM media_assets a
			LEFT JOIN media_versions v ON v.id = a.version_id
			WHERE a.library_id = $1
			  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))
			ORDER BY a.rel_path COLLATE "C" ASC
			LIMIT $2`,
			libraryID, fetchLimit,
		)
	case cleanPrefix == "" && after != "":
		rows, err = r.pool.Query(ctx, `
			SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.etag,
			       a.media_revision, a.jobs_revision, a.fingerprint, a.status, a.sidecar_digest
			FROM media_assets a
			LEFT JOIN media_versions v ON v.id = a.version_id
			WHERE a.library_id = $1
			  AND a.rel_path COLLATE "C" > $2
			  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))
			ORDER BY a.rel_path COLLATE "C" ASC
			LIMIT $3`,
			libraryID, after, fetchLimit,
		)
	case cleanPrefix != "" && after == "":
		rangeLow := cleanPrefix + "/"
		rangeHigh := cleanPrefix + "0"
		rows, err = r.pool.Query(ctx, `
			SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.etag,
			       a.media_revision, a.jobs_revision, a.fingerprint, a.status, a.sidecar_digest
			FROM media_assets a
			LEFT JOIN media_versions v ON v.id = a.version_id
			WHERE a.library_id = $1
			  AND (
			      a.rel_path COLLATE "C" = $2
			      OR (a.rel_path COLLATE "C" >= $3 AND a.rel_path COLLATE "C" < $4)
			  )
			  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))
			ORDER BY a.rel_path COLLATE "C" ASC
			LIMIT $5`,
			libraryID, cleanPrefix, rangeLow, rangeHigh, fetchLimit,
		)
	default:
		rangeLow := cleanPrefix + "/"
		rangeHigh := cleanPrefix + "0"
		rows, err = r.pool.Query(ctx, `
			SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.etag,
			       a.media_revision, a.jobs_revision, a.fingerprint, a.status, a.sidecar_digest
			FROM media_assets a
			LEFT JOIN media_versions v ON v.id = a.version_id
			WHERE a.library_id = $1
			  AND (
			      a.rel_path COLLATE "C" = $2
			      OR (a.rel_path COLLATE "C" >= $3 AND a.rel_path COLLATE "C" < $4)
			  )
			  AND a.rel_path COLLATE "C" > $5
			  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))
			ORDER BY a.rel_path COLLATE "C" ASC
			LIMIT $6`,
			libraryID, cleanPrefix, rangeLow, rangeHigh, after, fetchLimit,
		)
	}
	if err != nil {
		return ExistingAssetPage{}, err
	}
	defer rows.Close()
	return scanExistingAssetSlice(rows, limit)
}

// LoadScanCursor reads the persisted safe lexical scan checkpoint for libraryID
// from libraries.scan_cursor.
func (r *PGRepository) LoadScanCursor(ctx context.Context, libraryID int64) (string, error) {
	if r == nil || r.pool == nil {
		return "", errors.New("ingest: nil pg pool")
	}
	var cursor string
	err := r.pool.QueryRow(ctx, `
		SELECT scan_cursor
		FROM libraries
		WHERE id = $1 AND deleted_at IS NULL`,
		libraryID,
	).Scan(&cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return cursor, nil
}

// SaveScanCursor persists (or clears when empty) libraries.scan_cursor for libraryID.
func (r *PGRepository) SaveScanCursor(ctx context.Context, libraryID int64, cursor string) error {
	if r == nil || r.pool == nil {
		return errors.New("ingest: nil pg pool")
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE libraries
		SET scan_cursor = $2,
		    updated_at  = now()
		WHERE id = $1 AND deleted_at IS NULL`,
		libraryID, cursor,
	)
	return err
}

// LoadRelocationCandidates resolves cross-directory move/rename candidates in
// bounded batches using the partial (library_id, fingerprint) index.
func (r *PGRepository) LoadRelocationCandidates(ctx context.Context, libraryID int64, keys []FingerprintSizeKey) ([]ExistingAsset, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if len(keys) == 0 {
		return nil, nil
	}

	seen := make(map[fpSizeKey]struct{}, len(keys))
	dedup := make([]FingerprintSizeKey, 0, len(keys))
	for _, k := range keys {
		if k.Fingerprint == "" || k.FileSize < 0 {
			continue
		}
		dk := fpSizeKey{fingerprint: k.Fingerprint, fileSize: k.FileSize}
		if _, dup := seen[dk]; dup {
			continue
		}
		seen[dk] = struct{}{}
		dedup = append(dedup, k)
	}
	if len(dedup) == 0 {
		return nil, nil
	}

	out := make([]ExistingAsset, 0, len(dedup))
	for start := 0; start < len(dedup); start += maxBulkUnnestRows {
		chunk := dedup[start:min(start+maxBulkUnnestRows, len(dedup))]
		fps := make([]string, len(chunk))
		sizes := make([]int64, len(chunk))
		for i, k := range chunk {
			fps[i] = k.Fingerprint
			sizes[i] = k.FileSize
		}
		rows, err := r.pool.Query(ctx, `
			SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.etag,
			       a.media_revision, a.jobs_revision, a.fingerprint, a.status, a.sidecar_digest
			FROM unnest($2::text[], $3::bigint[]) AS u(fp, fs)
			JOIN media_assets a
			  ON a.library_id = $1
			 AND a.fingerprint = u.fp
			 AND a.file_size = u.fs
			LEFT JOIN media_versions v ON v.id = a.version_id
			WHERE a.fingerprint <> ''
			  AND a.status IN ('active', 'missing')`,
			libraryID, fps, sizes,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a ExistingAsset
			if err := rows.Scan(
				&a.AssetID, &a.ItemID, &a.RelPath, &a.FileSize, &a.MtimeNS, &a.ETag,
				&a.MediaRevision, &a.JobsRevision, &a.Fingerprint, &a.Status, &a.SidecarDigest,
			); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, a)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

type versionCacheKey struct {
	itemID int64
	label  string
}

// UpsertBatch commits a batch of scanned assets across catalog_items, catalog_orderings,
// catalog_item_external_ids, media_versions, media_assets, playable_segments,
// media_streams, media_markers, container_item_counts, library_item_counts, and
// search_outbox in a single MVCC transaction via the unified bulk UNNEST pipeline.
func (r *PGRepository) UpsertBatch(ctx context.Context, libraryID int64, batch IngestBatch) ([]UpsertedRecord, error) {
	records, _, err := r.upsertBatchInternal(ctx, libraryID, batch, nil, nil)
	return records, err
}

// UpsertBatchWithQueue atomically commits batch and enqueues the derived
// background jobs inside the same PostgreSQL transaction whenever queue
// implements jobs.TxBatchEnqueuer.
func (r *PGRepository) UpsertBatchWithQueue(
	ctx context.Context,
	libraryID int64,
	batch IngestBatch,
	queue jobs.Queue,
	buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
) ([]UpsertedRecord, int, error) {
	txEnq, ok := queue.(jobs.TxBatchEnqueuer)
	if !ok {
		return nil, 0, errors.New("ingest: queue does not support transactional batch enqueue")
	}
	return r.upsertBatchInternal(ctx, libraryID, batch, txEnq, buildJobs)
}

func (r *PGRepository) upsertBatchInternal(
	ctx context.Context,
	libraryID int64,
	batch IngestBatch,
	txEnq jobs.TxBatchEnqueuer,
	buildJobs func(records []UpsertedRecord) []jobs.EnqueueRequest,
) ([]UpsertedRecord, int, error) {
	if r == nil || r.pool == nil {
		return nil, 0, errors.New("ingest: nil pg pool")
	}
	if len(batch.Assets) == 0 && len(batch.MissingPaths) == 0 {
		return nil, 0, nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	countDeltas := make(map[pg.LibraryCountKey]int)
	affectedItemIDs := make([]int64, 0, len(batch.Assets))

	markJobsSynced := txEnq != nil
	var records []UpsertedRecord
	if len(batch.Assets) > 0 {
		records, err = r.upsertAssetsBulkTx(ctx, tx, libraryID, batch.Assets, markJobsSynced, countDeltas, &affectedItemIDs)
		if err != nil {
			return nil, 0, err
		}
	}

	affectedAssetIDs := make([]int64, 0, len(records)+len(batch.MissingPaths))
	for _, rec := range records {
		if rec.AssetID > 0 {
			affectedAssetIDs = append(affectedAssetIDs, rec.AssetID)
		}
	}
	if len(batch.MissingPaths) > 0 {
		_, missingItemIDs, missingAssetIDs, err := markMissingAssetsTx(ctx, tx, libraryID, batch.MissingPaths)
		if err != nil {
			return nil, 0, err
		}
		affectedItemIDs = append(affectedItemIDs, missingItemIDs...)
		affectedAssetIDs = append(affectedAssetIDs, missingAssetIDs...)
	}

	if err := pg.ApplyLibraryItemCountDeltasTx(ctx, tx, countDeltas); err != nil {
		return nil, 0, err
	}
	if len(affectedItemIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxUpsert,
			LibraryID: libraryID,
			ItemIDs:   affectedItemIDs,
			AssetIDs:  affectedAssetIDs,
		}); err != nil {
			return nil, 0, err
		}
	} else if len(affectedAssetIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxInvalidate,
			LibraryID: libraryID,
			AssetIDs:  affectedAssetIDs,
		}); err != nil {
			return nil, 0, err
		}
	}

	enqueued := 0
	if txEnq != nil && buildJobs != nil {
		pendingJobs := buildJobs(records)
		if len(pendingJobs) > 0 {
			inserted, err := txEnq.EnqueueBatchTx(ctx, tx, pendingJobs)
			if err != nil {
				return nil, 0, err
			}
			enqueued = inserted
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, err
	}
	return records, enqueued, nil
}

// MarkJobsSynced records that derived background jobs have been durably
// registered for each asset revision in acks.
func (r *PGRepository) MarkJobsSynced(ctx context.Context, libraryID int64, acks []JobSyncAck) error {
	if r == nil || r.pool == nil {
		return errors.New("ingest: nil pg pool")
	}
	if len(acks) == 0 {
		return nil
	}
	sorted := make([]JobSyncAck, len(acks))
	copy(sorted, acks)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].AssetID < sorted[j].AssetID
	})
	for start := 0; start < len(sorted); start += maxBulkUnnestRows {
		chunk := sorted[start:min(start+maxBulkUnnestRows, len(sorted))]
		assetIDs := make([]int64, len(chunk))
		revs := make([]int32, len(chunk))
		for i, a := range chunk {
			assetIDs[i] = a.AssetID
			revs[i] = a.MediaRevision
		}
		if _, err := r.pool.Exec(ctx, `
			UPDATE media_assets AS a
			SET jobs_revision = GREATEST(a.jobs_revision, u.rev),
			    updated_at    = now()
			FROM unnest($2::bigint[], $3::integer[]) AS u(asset_id, rev)
			WHERE a.id = u.asset_id AND a.library_id = $1`,
			libraryID, assetIDs, revs,
		); err != nil {
			return err
		}
	}
	return nil
}

func markMissingAssetsTx(ctx context.Context, tx pgx.Tx, libraryID int64, relPaths []string) (int, []int64, []int64, error) {
	if len(relPaths) == 0 {
		return 0, nil, nil, nil
	}
	var (
		totalMarked int
		allItemIDs  []int64
		allAssetIDs []int64
	)
	for start := 0; start < len(relPaths); start += maxBulkUnnestRows {
		chunk := relPaths[start:min(start+maxBulkUnnestRows, len(relPaths))]
		var (
			markedCount int
			itemIDs     []int64
			assetIDs    []int64
		)
		err := tx.QueryRow(ctx, `
			WITH updated AS (
				UPDATE media_assets
				SET status = 'missing', updated_at = now()
				WHERE library_id = $1
				  AND status = 'active'
				  AND rel_path = ANY($2::text[])
				RETURNING id, version_id
			),
			affected AS (
				SELECT mv.item_id
				FROM updated u
				JOIN media_versions mv ON mv.id = u.version_id
				WHERE u.version_id IS NOT NULL
				UNION
				SELECT mv.item_id
				FROM updated u
				JOIN playable_segments ps ON ps.asset_id = u.id
				JOIN media_versions mv ON mv.id = ps.version_id
			)
			SELECT
				(SELECT COUNT(*)::int FROM updated),
				COALESCE(ARRAY(SELECT item_id FROM affected WHERE item_id > 0 ORDER BY item_id ASC), '{}'::bigint[]),
				COALESCE(ARRAY(SELECT id FROM updated WHERE id > 0 ORDER BY id ASC), '{}'::bigint[])`,
			libraryID, chunk,
		).Scan(&markedCount, &itemIDs, &assetIDs)
		if err != nil {
			return 0, nil, nil, err
		}
		totalMarked += markedCount
		allItemIDs = append(allItemIDs, itemIDs...)
		allAssetIDs = append(allAssetIDs, assetIDs...)
	}
	if len(relPaths) > maxBulkUnnestRows {
		allItemIDs = dedupSortedPositiveIDs(allItemIDs)
		allAssetIDs = dedupSortedPositiveIDs(allAssetIDs)
	}
	return totalMarked, allItemIDs, allAssetIDs, nil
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

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	marked, itemIDs, assetIDs, err := markMissingAssetsTx(ctx, tx, libraryID, relPaths)
	if err != nil {
		return 0, err
	}
	if len(itemIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxUpsert,
			LibraryID: libraryID,
			ItemIDs:   itemIDs,
			AssetIDs:  assetIDs,
		}); err != nil {
			return 0, err
		}
	} else if len(assetIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxInvalidate,
			LibraryID: libraryID,
			AssetIDs:  assetIDs,
		}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return marked, nil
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
	etags := make([]string, len(sortedMoves))
	sourceKeys := make([]string, len(sortedMoves))
	for i, m := range sortedMoves {
		assetIDs[i] = m.AssetID
		newPaths[i] = m.NewRelPath
		mtimes[i] = m.MtimeNS
		etags[i] = m.ETag
		sourceKeys[i] = m.SourceKey
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	records := make([]UpsertedRecord, 0, len(sortedMoves))
	var outboxItemIDs []int64
	for start := 0; start < len(sortedMoves); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(sortedMoves))
		rows, err := tx.Query(ctx, `
			WITH prev AS (
				SELECT a.id, a.status AS old_status
				FROM media_assets a
				JOIN unnest($2::bigint[]) AS u(asset_id) ON a.id = u.asset_id
				WHERE a.library_id = $1
				ORDER BY a.id ASC
				FOR UPDATE
			),
			updated AS (
				UPDATE media_assets AS a
				SET rel_path   = u.new_rel_path,
				    mtime_ns   = u.mtime_ns,
				    etag       = u.etag,
				    source_key = COALESCE(NULLIF(u.source_key, ''), a.source_key),
				    status     = 'active',
				    updated_at = now()
				FROM unnest($2::bigint[], $3::text[], $4::bigint[], $5::text[], $6::text[]) AS u(asset_id, new_rel_path, mtime_ns, etag, source_key)
				JOIN prev p ON p.id = u.asset_id
				WHERE a.id = u.asset_id
				  AND a.library_id = $1
				RETURNING a.id AS asset_id, a.version_id, a.rel_path, a.media_revision, (p.old_status <> 'active') AS status_changed
			),
			affected AS (
				SELECT v.item_id, v.id AS version_id, u.asset_id, u.rel_path, u.media_revision, u.status_changed
				FROM updated u
				JOIN media_versions v ON v.id = u.version_id
				UNION
				SELECT v.item_id, v.id AS version_id, u.asset_id, u.rel_path, u.media_revision, u.status_changed
				FROM updated u
				JOIN playable_segments ps ON ps.asset_id = u.asset_id
				JOIN media_versions v ON v.id = ps.version_id
			)
			SELECT item_id, version_id, asset_id, rel_path, media_revision, status_changed
			FROM affected
			ORDER BY asset_id ASC, version_id ASC, item_id ASC`,
			libraryID, assetIDs[start:end], newPaths[start:end], mtimes[start:end], etags[start:end], sourceKeys[start:end],
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				rec           UpsertedRecord
				statusChanged bool
			)
			if err := rows.Scan(&rec.ItemID, &rec.VersionID, &rec.AssetID, &rec.RelPath, &rec.MediaRevision, &statusChanged); err != nil {
				rows.Close()
				return nil, err
			}
			records = append(records, rec)
			if statusChanged && rec.ItemID > 0 {
				outboxItemIDs = append(outboxItemIDs, rec.ItemID)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	relocatedAssetIDs := make([]int64, 0, len(records))
	relocatedItemIDs := make([]int64, 0, len(records))
	for _, rec := range records {
		if rec.AssetID > 0 {
			relocatedAssetIDs = append(relocatedAssetIDs, rec.AssetID)
		}
		if rec.ItemID > 0 {
			relocatedItemIDs = append(relocatedItemIDs, rec.ItemID)
		}
	}
	if len(outboxItemIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxUpsert,
			LibraryID: libraryID,
			ItemIDs:   outboxItemIDs,
			AssetIDs:  relocatedAssetIDs,
		}); err != nil {
			return nil, err
		}
	} else if len(relocatedAssetIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxInvalidate,
			LibraryID: libraryID,
			ItemIDs:   relocatedItemIDs,
			AssetIDs:  relocatedAssetIDs,
		}); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return records, nil
}

// UpdateSidecarDigests persists deterministic sidecar digests for unchanged media
// assets in bounded bulk UNNEST statements so subsequent rescans skip duplicate
// metadata_import / subtitle_extract jobs.
func (r *PGRepository) UpdateSidecarDigests(ctx context.Context, libraryID int64, updates []SidecarDigestUpdate) error {
	if r == nil || r.pool == nil {
		return errors.New("ingest: nil pg pool")
	}
	if len(updates) == 0 {
		return nil
	}
	assetIDs, digests := prepareSidecarDigestColumns(updates)
	for start := 0; start < len(assetIDs); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(assetIDs))
		if _, err := r.pool.Exec(ctx, `
			UPDATE media_assets AS a
			SET sidecar_digest = u.digest,
			    updated_at = now()
			FROM unnest($2::bigint[], $3::text[]) AS u(asset_id, digest)
			WHERE a.id = u.asset_id AND a.library_id = $1`,
			libraryID, assetIDs[start:end], digests[start:end],
		); err != nil {
			return err
		}
	}
	return nil
}

// UpdateSidecarDigestsWithQueue atomically persists sidecar digests and enqueues
// sidecar jobs inside a single PostgreSQL transaction.
func (r *PGRepository) UpdateSidecarDigestsWithQueue(
	ctx context.Context,
	libraryID int64,
	updates []SidecarDigestUpdate,
	queue jobs.Queue,
	reqs []jobs.EnqueueRequest,
) (int, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("ingest: nil pg pool")
	}
	txEnq, ok := queue.(jobs.TxBatchEnqueuer)
	if !ok {
		return 0, errors.New("ingest: queue does not support transactional batch enqueue")
	}
	if len(updates) == 0 && len(reqs) == 0 {
		return 0, nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if len(updates) > 0 {
		assetIDs, digests := prepareSidecarDigestColumns(updates)
		pgBatch := &pgx.Batch{}
		for start := 0; start < len(assetIDs); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(assetIDs))
			pgBatch.Queue(`
				UPDATE media_assets AS a
				SET sidecar_digest = u.digest,
				    updated_at = now()
				FROM unnest($2::bigint[], $3::text[]) AS u(asset_id, digest)
				WHERE a.id = u.asset_id AND a.library_id = $1`,
				libraryID, assetIDs[start:end], digests[start:end],
			)
		}
		if err := execPGXBatchTx(ctx, tx, pgBatch); err != nil {
			return 0, err
		}
	}

	enqueued := 0
	if len(reqs) > 0 {
		inserted, err := txEnq.EnqueueBatchTx(ctx, tx, reqs)
		if err != nil {
			return 0, err
		}
		enqueued = inserted
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return enqueued, nil
}

func prepareSidecarDigestColumns(updates []SidecarDigestUpdate) ([]int64, []string) {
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
	return assetIDs, digests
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
	switch strings.ToLower(strings.TrimSpace(src)) {
	case probe.SourceRust, "rust_probe":
		return probe.SourceRust
	case probe.SourceFailed:
		return probe.SourceFailed
	default:
		return probe.SourcePending
	}
}

// AssetProbeRepository persists Phase 2 / on-demand Rust probe facts back onto
// an existing media_assets row without clobbering newer rescans or external
// sidecar subtitle streams.
type AssetProbeRepository interface {
	UpdateAssetProbeFacts(ctx context.Context, assetID int64, mediaRevision int32, facts probe.AssetFacts) (updated bool, itemIDs []int64, err error)
	MarkAssetProbeFailed(ctx context.Context, assetID int64, mediaRevision int32) (bool, error)
}

type preservedExternalStream struct {
	kind      string
	codec     string
	language  string
	title     string
	isDefault bool
	isForced  bool
	blobKey   string
}

// UpdateAssetProbeFacts atomically persists Rust probe metadata onto media_assets,
// replaces embedded media_streams while preserving and re-indexing external
// sidecar streams, backfills unprobed playable_segments windows (including
// multi-episode chapter splits), and replaces container chapter markers.
func (r *PGRepository) UpdateAssetProbeFacts(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	facts probe.AssetFacts,
) (bool, []int64, error) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return false, nil, nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("ingest: begin probe update tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	probeSource := normalizeProbeSource(facts.ProbeSource)
	if probeSource == probe.SourcePending {
		probeSource = probe.SourceRust
	}
	durationMS := max(facts.DurationMS, int64(0))
	bitrateBPS := max(facts.BitrateBPS, int64(0))
	container := strings.TrimSpace(facts.Container)

	var assetLibraryID int64
	if mediaRevision > 0 {
		execErr := tx.QueryRow(ctx, `
			UPDATE media_assets
			SET container    = COALESCE(NULLIF($2, ''), container),
			    duration_ms  = $3,
			    bitrate_bps  = $4,
			    probe_source = $5,
			    updated_at   = now()
			WHERE id = $1 AND media_revision = $6 AND status = 'active'
			RETURNING library_id`,
			assetID, container, durationMS, bitrateBPS, probeSource, mediaRevision,
		).Scan(&assetLibraryID)
		if errors.Is(execErr, pgx.ErrNoRows) {
			return false, nil, nil
		}
		if execErr != nil {
			return false, nil, fmt.Errorf("ingest: update media_assets probe facts: %w", execErr)
		}
	} else {
		execErr := tx.QueryRow(ctx, `
			UPDATE media_assets
			SET container    = COALESCE(NULLIF($2, ''), container),
			    duration_ms  = $3,
			    bitrate_bps  = $4,
			    probe_source = $5,
			    updated_at   = now()
			WHERE id = $1 AND status = 'active'
			RETURNING library_id`,
			assetID, container, durationMS, bitrateBPS, probeSource,
		).Scan(&assetLibraryID)
		if errors.Is(execErr, pgx.ErrNoRows) {
			return false, nil, nil
		}
		if execErr != nil {
			return false, nil, fmt.Errorf("ingest: update media_assets probe facts: %w", execErr)
		}
	}

	// Preserve any external sidecar subtitle rows before replacing embedded streams
	// so stream_index never collides with Phase 1 external rows numbered from 0.
	extRows, err := tx.Query(ctx, `
		SELECT kind, codec, language, title, is_default, is_forced, blob_key
		FROM media_streams
		WHERE asset_id = $1 AND is_external = TRUE
		ORDER BY stream_index ASC`,
		assetID,
	)
	if err != nil {
		return false, nil, fmt.Errorf("ingest: load external streams for asset %d: %w", assetID, err)
	}
	var externalStreams []preservedExternalStream
	for extRows.Next() {
		var es preservedExternalStream
		if err := extRows.Scan(&es.kind, &es.codec, &es.language, &es.title, &es.isDefault, &es.isForced, &es.blobKey); err != nil {
			extRows.Close()
			return false, nil, fmt.Errorf("ingest: scan external stream: %w", err)
		}
		externalStreams = append(externalStreams, es)
	}
	if err := extRows.Err(); err != nil {
		extRows.Close()
		return false, nil, err
	}
	extRows.Close()

	if _, err := tx.Exec(ctx, `DELETE FROM media_streams WHERE asset_id = $1`, assetID); err != nil {
		return false, nil, fmt.Errorf("ingest: clear media_streams for asset %d: %w", assetID, err)
	}

	streamCols := buildProbedMediaStreamColumns(assetID, facts.Streams, externalStreams)
	if len(streamCols.assetIDs) > 0 {
		if err := r.bulkInsertMediaStreamsTx(ctx, tx, streamCols); err != nil {
			return false, nil, fmt.Errorf("ingest: insert probed streams for asset %d: %w", assetID, err)
		}
	}

	// Backfill playable_segments windows that were created with end_ms = 0 in Phase 1.
	if durationMS > 0 {
		type segRow struct {
			versionID int64
			partIndex int
		}
		segRows, err := tx.Query(ctx, `
			SELECT version_id, part_index
			FROM playable_segments
			WHERE asset_id = $1 AND start_ms = 0 AND end_ms = 0
			ORDER BY version_id ASC, part_index ASC`,
			assetID,
		)
		if err != nil {
			return false, nil, fmt.Errorf("ingest: load unprobed playable_segments: %w", err)
		}
		var segs []segRow
		for segRows.Next() {
			var sr segRow
			if err := segRows.Scan(&sr.versionID, &sr.partIndex); err != nil {
				segRows.Close()
				return false, nil, err
			}
			segs = append(segs, sr)
		}
		if err := segRows.Err(); err != nil {
			segRows.Close()
			return false, nil, err
		}
		segRows.Close()

		if len(segs) == 1 {
			if _, err := tx.Exec(ctx, `
				UPDATE playable_segments
				SET end_ms = $3
				WHERE version_id = $1 AND part_index = $2 AND asset_id = $4`,
				segs[0].versionID, segs[0].partIndex, durationMS, assetID,
			); err != nil {
				return false, nil, fmt.Errorf("ingest: update playable_segments duration: %w", err)
			}
		} else if len(segs) > 1 {
			slices := ComputeMultiEpisodeSlices(durationMS, facts.Chapters, len(segs))
			for i, sr := range segs {
				if _, err := tx.Exec(ctx, `
					UPDATE playable_segments
					SET start_ms = $3, end_ms = $4
					WHERE version_id = $1 AND part_index = $2 AND asset_id = $5`,
					sr.versionID, sr.partIndex, slices[i].StartMS, slices[i].EndMS, assetID,
				); err != nil {
					return false, nil, fmt.Errorf("ingest: update multi-episode playable_segments: %w", err)
				}
			}
		}
	}

	// Persist container chapters when probed.
	if len(facts.Chapters) > 0 {
		chapCols := buildBulkChapterColumns(
			[]ScannedAsset{{RelPath: "_probed", Facts: facts}},
			map[string]int64{"_probed": assetID},
		)
		if err := r.replaceContainerMarkersBulkTx(ctx, tx, []int64{assetID}, chapCols); err != nil {
			return false, nil, fmt.Errorf("ingest: replace probed chapters for asset %d: %w", assetID, err)
		}
	}

	// Collect affected catalog_item IDs for DetailCache invalidation.
	idRows, err := tx.Query(ctx, `
		SELECT DISTINCT item_id FROM (
			SELECT mv.item_id
			FROM media_assets ma
			JOIN media_versions mv ON mv.id = ma.version_id
			WHERE ma.id = $1
			UNION
			SELECT mv.item_id
			FROM playable_segments ps
			JOIN media_versions mv ON mv.id = ps.version_id
			WHERE ps.asset_id = $1
		) affected
		WHERE item_id > 0`,
		assetID,
	)
	if err != nil {
		return false, nil, fmt.Errorf("ingest: query affected items for asset %d: %w", assetID, err)
	}
	var itemIDs []int64
	for idRows.Next() {
		var id int64
		if err := idRows.Scan(&id); err != nil {
			idRows.Close()
			return false, nil, err
		}
		itemIDs = append(itemIDs, id)
	}
	if err := idRows.Err(); err != nil {
		idRows.Close()
		return false, nil, err
	}
	idRows.Close()

	if len(itemIDs) > 0 {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxUpsert,
			LibraryID: assetLibraryID,
			ItemIDs:   itemIDs,
			AssetIDs:  []int64{assetID},
		}); err != nil {
			return false, nil, fmt.Errorf("ingest: record search outbox for probe facts: %w", err)
		}
	} else {
		if err := pg.RecordCatalogOutboxTx(ctx, tx, pg.CatalogOutboxRecord{
			Op:        pg.SearchOutboxInvalidate,
			LibraryID: assetLibraryID,
			AssetIDs:  []int64{assetID},
		}); err != nil {
			return false, nil, fmt.Errorf("ingest: record asset invalidation outbox for probe facts: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, nil, fmt.Errorf("ingest: commit probe update tx: %w", err)
	}
	return true, itemIDs, nil
}

// MarkAssetProbeFailed marks an active media asset as probe_source='failed'
// after a deterministic probe error so on-demand playback does not repeatedly
// re-probe corrupt files.
func (r *PGRepository) MarkAssetProbeFailed(ctx context.Context, assetID int64, mediaRevision int32) (bool, error) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return false, nil
	}
	var (
		tagRows int64
		err     error
	)
	if mediaRevision > 0 {
		tag, execErr := r.pool.Exec(ctx, `
			UPDATE media_assets
			SET probe_source = 'failed', updated_at = now()
			WHERE id = $1 AND media_revision = $2 AND probe_source = 'pending' AND status = 'active'`,
			assetID, mediaRevision,
		)
		err = execErr
		tagRows = tag.RowsAffected()
	} else {
		tag, execErr := r.pool.Exec(ctx, `
			UPDATE media_assets
			SET probe_source = 'failed', updated_at = now()
			WHERE id = $1 AND probe_source = 'pending' AND status = 'active'`,
			assetID,
		)
		err = execErr
		tagRows = tag.RowsAffected()
	}
	if err != nil {
		return false, fmt.Errorf("ingest: mark asset %d probe failed: %w", assetID, err)
	}
	return tagRows > 0, nil
}
