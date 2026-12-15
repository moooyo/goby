package ingest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	_ BatchPathAssetRepository      = (*PGRepository)(nil)
	_ ActiveAssetPageRepository     = (*PGRepository)(nil)
	_ CountRefreshRepository        = (*PGRepository)(nil)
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

const existingAssetSelectPrefixSQL = `
	SELECT a.id, COALESCE(v.item_id, 0), a.rel_path, a.file_size, a.mtime_ns, a.etag,
	       a.media_revision, a.jobs_revision, a.fingerprint, a.status, a.sidecar_digest
	FROM media_assets a
	LEFT JOIN media_versions v ON v.id = a.version_id
	WHERE a.library_id = $1`

const existingAssetOrderLimitSuffixSQL = `
	  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))
	ORDER BY a.rel_path COLLATE "C" ASC
	LIMIT `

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
		rows, err = r.pool.Query(ctx,
			existingAssetSelectPrefixSQL+existingAssetOrderLimitSuffixSQL+`$2`,
			libraryID, fetchLimit,
		)
	case cleanPrefix == "" && after != "":
		rows, err = r.pool.Query(ctx,
			existingAssetSelectPrefixSQL+`
			  AND a.rel_path COLLATE "C" > $2`+existingAssetOrderLimitSuffixSQL+`$3`,
			libraryID, after, fetchLimit,
		)
	case cleanPrefix != "" && after == "":
		rows, err = r.pool.Query(ctx,
			existingAssetSelectPrefixSQL+`
			  AND (
			      a.rel_path COLLATE "C" = $2
			      OR (a.rel_path COLLATE "C" >= $3 AND a.rel_path COLLATE "C" < $4)
			  )`+existingAssetOrderLimitSuffixSQL+`$5`,
			libraryID, cleanPrefix, cleanPrefix+"/", cleanPrefix+"0", fetchLimit,
		)
	default:
		rows, err = r.pool.Query(ctx,
			existingAssetSelectPrefixSQL+`
			  AND (
			      a.rel_path COLLATE "C" = $2
			      OR (a.rel_path COLLATE "C" >= $3 AND a.rel_path COLLATE "C" < $4)
			  )
			  AND a.rel_path COLLATE "C" > $5`+existingAssetOrderLimitSuffixSQL+`$6`,
			libraryID, cleanPrefix, cleanPrefix+"/", cleanPrefix+"0", after, fetchLimit,
		)
	}
	if err != nil {
		return ExistingAssetPage{}, err
	}
	defer rows.Close()
	return scanExistingAssetSlice(rows, limit)
}

// LoadExistingAssetsByPaths fetches persisted media_assets for an arbitrary
// batch of relative paths in bounded indexed lookups over UNIQUE (library_id, rel_path).
func (r *PGRepository) LoadExistingAssetsByPaths(
	ctx context.Context,
	libraryID int64,
	relPaths []string,
) (map[string]ExistingAsset, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	paths := dedupSortedNonEmptyStrings(relPaths)
	if len(paths) == 0 {
		return nil, nil
	}

	out := make(map[string]ExistingAsset, len(paths))
	for start := 0; start < len(paths); start += maxBulkUnnestRows {
		chunk := paths[start:min(start+maxBulkUnnestRows, len(paths))]
		rows, err := r.pool.Query(ctx,
			existingAssetSelectPrefixSQL+`
			  AND a.rel_path = ANY($2::text[])`,
			libraryID, chunk,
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
			out[a.RelPath] = a
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// LoadActiveAssetsPage streams only (id, rel_path) for active assets in bounded
// keyset pages over media_assets_lib_rel_path_c_idx with zero joins.
func (r *PGRepository) LoadActiveAssetsPage(
	ctx context.Context,
	libraryID int64,
	afterRelPath string,
	limit int,
) (ActiveAssetPage, error) {
	if r == nil || r.pool == nil {
		return ActiveAssetPage{}, errors.New("ingest: nil pg pool")
	}
	if limit <= 0 {
		limit = defaultScanDBPageSize
	}
	fetchLimit := limit + 1
	after := normalizeRelPath(afterRelPath)

	var (
		rows pgx.Rows
		err  error
	)
	if after == "" {
		rows, err = r.pool.Query(ctx, `
			SELECT id, rel_path
			FROM media_assets
			WHERE library_id = $1
			  AND status = 'active'
			ORDER BY rel_path COLLATE "C" ASC
			LIMIT $2`,
			libraryID, fetchLimit,
		)
	} else {
		rows, err = r.pool.Query(ctx, `
			SELECT id, rel_path
			FROM media_assets
			WHERE library_id = $1
			  AND status = 'active'
			  AND rel_path COLLATE "C" > $2
			ORDER BY rel_path COLLATE "C" ASC
			LIMIT $3`,
			libraryID, after, fetchLimit,
		)
	}
	if err != nil {
		return ActiveAssetPage{}, err
	}
	defer rows.Close()

	assets := make([]ActiveAssetRef, 0, min(limit, 256))
	for rows.Next() {
		var ref ActiveAssetRef
		if err := rows.Scan(&ref.AssetID, &ref.RelPath); err != nil {
			return ActiveAssetPage{}, err
		}
		assets = append(assets, ref)
	}
	if err := rows.Err(); err != nil {
		return ActiveAssetPage{}, err
	}
	if len(assets) > limit {
		assets = assets[:limit]
		return ActiveAssetPage{
			Assets:     assets,
			NextCursor: assets[len(assets)-1].RelPath,
			Done:       false,
		}, nil
	}
	return ActiveAssetPage{
		Assets: assets,
		Done:   true,
	}, nil
}

// RefreshLibraryCounts recomputes library_item_counts and container_item_counts
// for libraryID once after scan completion in a single pipelined transaction so
// per-batch ingest transactions never contend on shared library_item_counts rows.
func (r *PGRepository) RefreshLibraryCounts(ctx context.Context, libraryID int64) error {
	if r == nil || r.pool == nil {
		return errors.New("ingest: nil pg pool")
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	pgBatch := &pgx.Batch{}
	pgBatch.Queue(`DELETE FROM library_item_counts WHERE library_id = $1`, libraryID)
	pgBatch.Queue(`
		INSERT INTO library_item_counts (library_id, kind, item_count)
		SELECT library_id, kind, COUNT(*)::int
		FROM catalog_items
		WHERE library_id = $1 AND deleted_at IS NULL
		GROUP BY library_id, kind`,
		libraryID,
	)
	pgBatch.Queue(advisoryLockLibraryContainerCountsSQL, libraryID)
	pgBatch.Queue(refreshLibraryContainerCountsSQL, libraryID)

	if err := execPGXBatchTx(ctx, tx, pgBatch); err != nil {
		return err
	}
	return tx.Commit(ctx)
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
// media_streams, and media_markers in a single MVCC transaction via the bulk UNNEST pipeline.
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

	markJobsSynced := txEnq != nil
	touchSearchInBatch := len(batch.MissingPaths) == 0
	var unstampedItemIDs []int64
	var records []UpsertedRecord
	if len(batch.Assets) > 0 {
		records, err = r.upsertAssetsBulkTx(ctx, tx, libraryID, batch.Assets, markJobsSynced, touchSearchInBatch, &unstampedItemIDs)
		if err != nil {
			return nil, 0, err
		}
	}

	if len(batch.MissingPaths) > 0 {
		_, missingItemIDs, _, err := markMissingAssetsTx(ctx, tx, libraryID, batch.MissingPaths)
		if err != nil {
			return nil, 0, err
		}
		unstampedItemIDs = append(unstampedItemIDs, missingItemIDs...)
	}

	if len(unstampedItemIDs) > 0 {
		if err := pg.TouchSearchUpdatedAtTx(ctx, tx, unstampedItemIDs); err != nil {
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
	slices.SortFunc(sorted, func(a, b JobSyncAck) int { return cmp.Compare(a.AssetID, b.AssetID) })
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

	marked, itemIDs, _, err := markMissingAssetsTx(ctx, tx, libraryID, relPaths)
	if err != nil {
		return 0, err
	}
	if len(itemIDs) > 0 {
		if err := pg.TouchSearchUpdatedAtTx(ctx, tx, itemIDs); err != nil {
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
	slices.SortFunc(sortedMoves, func(a, b RelocateRequest) int { return cmp.Compare(a.AssetID, b.AssetID) })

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

	if len(outboxItemIDs) > 0 {
		if err := pg.TouchSearchUpdatedAtTx(ctx, tx, outboxItemIDs); err != nil {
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
	slices.SortFunc(sorted, func(a, b SidecarDigestUpdate) int { return cmp.Compare(a.AssetID, b.AssetID) })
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

	var updatedID int64
	execErr := tx.QueryRow(ctx, `
		UPDATE media_assets
		SET container    = COALESCE(NULLIF($2, ''), container),
		    duration_ms  = $3,
		    bitrate_bps  = $4,
		    probe_source = $5,
		    updated_at   = now()
		WHERE id = $1
		  AND ($6::integer = 0 OR media_revision = $6::integer)
		  AND status = 'active'
		RETURNING id`,
		assetID, container, durationMS, bitrateBPS, probeSource, mediaRevision,
	).Scan(&updatedID)
	if errors.Is(execErr, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if execErr != nil {
		return false, nil, fmt.Errorf("ingest: update media_assets probe facts: %w", execErr)
	}

	// Pipeline the three read queries (external streams, unprobed segments, affected items)
	// into one pgx.Batch round-trip.
	type segRow struct {
		versionID int64
		partIndex int
	}
	var (
		externalStreams []preservedExternalStream
		segs            []segRow
		itemIDs         []int64
	)
	readBatch := &pgx.Batch{}
	readBatch.Queue(`
		SELECT kind, codec, language, title, is_default, is_forced, blob_key
		FROM media_streams
		WHERE asset_id = $1 AND is_external = TRUE
		ORDER BY stream_index ASC`,
		assetID,
	).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var es preservedExternalStream
			if err := rows.Scan(&es.kind, &es.codec, &es.language, &es.title, &es.isDefault, &es.isForced, &es.blobKey); err != nil {
				return fmt.Errorf("ingest: scan external stream: %w", err)
			}
			externalStreams = append(externalStreams, es)
		}
		return rows.Err()
	})
	if durationMS > 0 {
		readBatch.Queue(`
			SELECT version_id, part_index
			FROM playable_segments
			WHERE asset_id = $1 AND start_ms = 0 AND end_ms = 0
			ORDER BY version_id ASC, part_index ASC`,
			assetID,
		).Query(func(rows pgx.Rows) error {
			for rows.Next() {
				var sr segRow
				if err := rows.Scan(&sr.versionID, &sr.partIndex); err != nil {
					return err
				}
				segs = append(segs, sr)
			}
			return rows.Err()
		})
	}
	readBatch.Queue(`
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
		WHERE item_id > 0
		ORDER BY item_id ASC`,
		assetID,
	).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			itemIDs = append(itemIDs, id)
		}
		return rows.Err()
	})
	if err := tx.SendBatch(ctx, readBatch).Close(); err != nil {
		return false, nil, fmt.Errorf("ingest: load probe context for asset %d: %w", assetID, err)
	}

	// Pipeline all probe write mutations (streams, playable_segments, chapters,
	// search_updated_at) into one pgx.Batch round-trip.
	writeBatch := &pgx.Batch{}
	writeBatch.Queue(`DELETE FROM media_streams WHERE asset_id = $1`, assetID)
	streamCols := buildProbedMediaStreamColumns(assetID, facts.Streams, externalStreams)
	queueBulkMediaStreams(writeBatch, streamCols)

	if len(segs) == 1 {
		writeBatch.Queue(`
			UPDATE playable_segments
			SET end_ms = $3
			WHERE version_id = $1 AND part_index = $2 AND asset_id = $4`,
			segs[0].versionID, segs[0].partIndex, durationMS, assetID,
		)
	} else if len(segs) > 1 {
		epSlices := ComputeMultiEpisodeSlices(durationMS, facts.Chapters, len(segs))
		segVerIDs := make([]int64, len(segs))
		segParts := make([]int, len(segs))
		segStarts := make([]int64, len(segs))
		segEnds := make([]int64, len(segs))
		for i, sr := range segs {
			segVerIDs[i] = sr.versionID
			segParts[i] = sr.partIndex
			segStarts[i] = epSlices[i].StartMS
			segEnds[i] = epSlices[i].EndMS
		}
		writeBatch.Queue(`
			UPDATE playable_segments AS ps
			SET start_ms = u.sms, end_ms = u.ems
			FROM unnest($2::bigint[], $3::integer[], $4::bigint[], $5::bigint[]) AS u(vid, pi, sms, ems)
			WHERE ps.asset_id = $1 AND ps.version_id = u.vid AND ps.part_index = u.pi`,
			assetID, segVerIDs, segParts, segStarts, segEnds,
		)
	}

	if len(facts.Chapters) > 0 {
		writeBatch.Queue(`
			DELETE FROM media_markers
			WHERE asset_id = $1 AND kind = 'chapter' AND source = 'container'`,
			assetID,
		)
		chapCols := buildBulkChapterColumns(
			[]ScannedAsset{{RelPath: "_probed", Facts: facts}},
			map[string]int64{"_probed": assetID},
		)
		queueBulkContainerChapters(writeBatch, chapCols)
	}

	if len(itemIDs) > 0 {
		writeBatch.Queue(`
			UPDATE catalog_items
			SET search_updated_at = now()
			WHERE id = ANY($1::bigint[])`,
			itemIDs,
		)
	}

	if err := execPGXBatchTx(ctx, tx, writeBatch); err != nil {
		return false, nil, fmt.Errorf("ingest: persist probe facts for asset %d: %w", assetID, err)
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
	tag, err := r.pool.Exec(ctx, `
		UPDATE media_assets
		SET probe_source = 'failed', updated_at = now()
		WHERE id = $1
		  AND ($2::integer = 0 OR media_revision = $2::integer)
		  AND probe_source = 'pending'
		  AND status = 'active'`,
		assetID, mediaRevision,
	)
	if err != nil {
		return false, fmt.Errorf("ingest: mark asset %d probe failed: %w", assetID, err)
	}
	return tag.RowsAffected() > 0, nil
}
