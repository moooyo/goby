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
	_ Repository                     = (*PGRepository)(nil)
	_ AssetProbeRepository           = (*PGRepository)(nil)
	_ AssetToucher                   = (*PGRepository)(nil)
	_ ActiveAssetCounter             = (*PGRepository)(nil)
	_ AssetPrimaryItemResolver       = (*PGRepository)(nil)
	_ ContainerSidecarDigestStore    = (*PGRepository)(nil)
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

func (r *PGRepository) runTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func scanExistingAssetBareRow(rows pgx.Rows, dst *ExistingAsset) error {
	return rows.Scan(
		&dst.AssetID, &dst.SourceKey,
		&dst.RelPath, &dst.FileSize, &dst.MtimeNS, &dst.ETag,
		&dst.MediaRevision, &dst.LocalIngestRevision, &dst.Fingerprint, &dst.Status, &dst.ProbeSource, &dst.SidecarDigest,
	)
}

func scanExistingAssetJoinedRow(rows pgx.Rows, dst *ExistingAsset) error {
	return rows.Scan(
		&dst.AssetID, &dst.ItemID, &dst.VersionID, &dst.PartIndex, &dst.SourceKey,
		&dst.RelPath, &dst.FileSize, &dst.MtimeNS, &dst.ETag,
		&dst.MediaRevision, &dst.LocalIngestRevision, &dst.Fingerprint, &dst.Status, &dst.ProbeSource, &dst.SidecarDigest,
	)
}

func scanExistingAssetSlice(rows pgx.Rows, limit int) (ExistingAssetPage, error) {
	capHint := min(limit, 256)
	if capHint < 0 {
		capHint = 0
	}
	assets := make([]ExistingAsset, 0, capHint)
	for rows.Next() {
		var a ExistingAsset
		if err := scanExistingAssetBareRow(rows, &a); err != nil {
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

const existingAssetBareColumnsSQL = `a.id, a.source_key,
	       a.rel_path, a.file_size, a.mtime_ns, a.etag,
	       a.media_revision, a.local_ingest_revision, a.fingerprint, a.status, a.probe_source, a.sidecar_digest`

const existingAssetJoinedColumnsSQL = `a.id, COALESCE(v.item_id, 0), COALESCE(ps0.version_id, 0), COALESCE(ps0.part_index, 0), a.source_key,
	       a.rel_path, a.file_size, a.mtime_ns, a.etag,
	       a.media_revision, a.local_ingest_revision, a.fingerprint, a.status, a.probe_source, a.sidecar_digest`

const existingAssetVersionJoinSQL = `
	LEFT JOIN LATERAL (
		SELECT ps.version_id, ps.part_index
		FROM playable_segments ps
		WHERE ps.asset_id = a.id
		ORDER BY ps.version_id ASC, ps.part_index ASC
		LIMIT 1
	) ps0 ON TRUE
	LEFT JOIN media_versions v ON v.id = ps0.version_id`

const existingAssetBareSelectPrefixSQL = `
	SELECT ` + existingAssetBareColumnsSQL + `
	FROM media_assets a
	WHERE a.library_id = $1`

const existingAssetOrderLimitSuffixSQL = `
	  AND (a.status = 'active' OR (a.status = 'missing' AND a.fingerprint <> ''))
	ORDER BY a.rel_path COLLATE "C" ASC
	LIMIT `

// HasAnyAssets reports whether media_assets contains any row for libraryID,
// regardless of status or fingerprint (including status='missing' rows with
// empty fingerprints).
func (r *PGRepository) HasAnyAssets(ctx context.Context, libraryID int64) (bool, error) {
	if r == nil || r.pool == nil {
		return false, errors.New("ingest: nil pg pool")
	}
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_assets WHERE library_id = $1)`, libraryID).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// CountActiveAssets returns the number of status='active' media_assets rows
// for libraryID via an index-only scan on media_assets_lib_status_idx.
func (r *PGRepository) CountActiveAssets(ctx context.Context, libraryID int64) (int64, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("ingest: nil pg pool")
	}
	var count int64
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM media_assets WHERE library_id = $1 AND status = 'active'`, libraryID).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// ResolveAssetPrimaryItemIDs resolves primary catalog_items.id values for a
// batch of media_assets.id values in one lateral join query.
func (r *PGRepository) ResolveAssetPrimaryItemIDs(ctx context.Context, assetIDs []int64) (map[int64]int64, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	ids := dedupSortedPositiveIDs(assetIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	out := make(map[int64]int64, len(ids))
	for start := 0; start < len(ids); start += maxBulkUnnestRows {
		chunk := ids[start:min(start+maxBulkUnnestRows, len(ids))]
		rows, err := r.pool.Query(ctx, `
			SELECT u.asset_id, COALESCE(v.item_id, 0)
			FROM unnest($1::bigint[]) AS u(asset_id)
			LEFT JOIN LATERAL (
				SELECT ps.version_id
				FROM playable_segments ps
				WHERE ps.asset_id = u.asset_id
				ORDER BY ps.version_id ASC, ps.part_index ASC
				LIMIT 1
			) ps0 ON TRUE
			LEFT JOIN media_versions v ON v.id = ps0.version_id`,
			chunk,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var aid, iid int64
			if err := rows.Scan(&aid, &iid); err != nil {
				rows.Close()
				return nil, err
			}
			if iid > 0 {
				out[aid] = iid
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// LoadExistingAssetsPage streams persisted media_assets in strict UTF-8 lexical
// order (rel_path COLLATE "C") using keyset pagination over
// media_assets_lib_rel_path_c_idx with zero joins so large scans hold only one bounded page.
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
			existingAssetBareSelectPrefixSQL+existingAssetOrderLimitSuffixSQL+`$2`,
			libraryID, fetchLimit,
		)
	case cleanPrefix == "" && after != "":
		rows, err = r.pool.Query(ctx,
			existingAssetBareSelectPrefixSQL+`
			  AND a.rel_path COLLATE "C" > $2`+existingAssetOrderLimitSuffixSQL+`$3`,
			libraryID, after, fetchLimit,
		)
	case cleanPrefix != "" && after == "":
		rows, err = r.pool.Query(ctx,
			existingAssetBareSelectPrefixSQL+`
			  AND (
			      a.rel_path COLLATE "C" = $2
			      OR (a.rel_path COLLATE "C" >= $3 AND a.rel_path COLLATE "C" < $4)
			  )`+existingAssetOrderLimitSuffixSQL+`$5`,
			libraryID, cleanPrefix, cleanPrefix+"/", cleanPrefix+"0", fetchLimit,
		)
	default:
		rows, err = r.pool.Query(ctx,
			existingAssetBareSelectPrefixSQL+`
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
// batch of relative paths in bounded join-free indexed lookups over UNIQUE (library_id, rel_path).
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
			existingAssetBareSelectPrefixSQL+`
			  AND a.rel_path = ANY($2::text[])`,
			libraryID, chunk,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a ExistingAsset
			if err := scanExistingAssetBareRow(rows, &a); err != nil {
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
			SELECT `+existingAssetJoinedColumnsSQL+`
			FROM unnest($2::text[], $3::bigint[]) AS u(fp, fs)
			JOIN media_assets a
			  ON a.library_id = $1
			 AND a.fingerprint = u.fp
			 AND a.file_size = u.fs`+existingAssetVersionJoinSQL+`
			WHERE a.fingerprint <> ''
			  AND a.status IN ('active', 'missing')`,
			libraryID, fps, sizes,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a ExistingAsset
			if err := scanExistingAssetJoinedRow(rows, &a); err != nil {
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
// catalog_item_external_ids, media_versions, media_assets (including inline streams and
// chapter markers JSONB), and playable_segments in a single MVCC transaction via the bulk
// UNNEST pipeline.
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

	var (
		records  []UpsertedRecord
		enqueued int
	)
	err := r.runTx(ctx, func(tx pgx.Tx) error {
		touchSearchInBatch := len(batch.MissingPaths) == 0
		var unstampedItemIDs []int64
		if len(batch.Assets) > 0 {
			var err error
			records, err = r.upsertAssetsBulkTx(ctx, tx, libraryID, batch.Assets, batch.LibraryWasEmpty, batch.DeferMetadataScrape, touchSearchInBatch, &unstampedItemIDs)
			if err != nil {
				return err
			}
		}

		if len(batch.MissingPaths) > 0 {
			_, missingItemIDs, err := markMissingAssetsTx(ctx, tx, libraryID, batch.MissingPaths)
			if err != nil {
				return err
			}
			unstampedItemIDs = append(unstampedItemIDs, missingItemIDs...)
		}

		if len(unstampedItemIDs) > 0 {
			if err := pg.TouchSearchUpdatedAtTx(ctx, tx, unstampedItemIDs); err != nil {
				return err
			}
		}

		if txEnq != nil && buildJobs != nil {
			hook, _ := ctx.Value(containerDigestTxHookKey{}).(*containerDigestTxHook)
			if hook != nil {
				hook.filter = func(digests map[string]string) (map[string]bool, error) {
					return filterAndUpdateContainerSidecarDigestsTx(ctx, tx, libraryID, digests)
				}
			}
			pendingJobs := buildJobs(records)
			if hook != nil && hook.err != nil {
				return hook.err
			}
			if len(pendingJobs) > 0 {
				inserted, err := txEnq.EnqueueBatchTx(ctx, tx, pendingJobs)
				if err != nil {
					return err
				}
				enqueued = inserted
			}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return records, enqueued, nil
}

func markMissingAssetsTx(ctx context.Context, tx pgx.Tx, libraryID int64, relPaths []string) (int, []int64, error) {
	if len(relPaths) == 0 {
		return 0, nil, nil
	}
	var (
		totalMarked int
		allItemIDs  []int64
	)
	for start := 0; start < len(relPaths); start += maxBulkUnnestRows {
		chunk := relPaths[start:min(start+maxBulkUnnestRows, len(relPaths))]
		var (
			markedCount int
			itemIDs     []int64
			versionIDs  []int64
		)
		err := tx.QueryRow(ctx, `
			WITH updated AS (
				UPDATE media_assets
				SET status = 'missing', updated_at = now()
				WHERE library_id = $1
				  AND status = 'active'
				  AND rel_path = ANY($2::text[])
				RETURNING id
			),
			affected AS (
				SELECT DISTINCT mv.item_id, ps.version_id
				FROM updated u
				JOIN playable_segments ps ON ps.asset_id = u.id
				JOIN media_versions mv ON mv.id = ps.version_id
			)
			SELECT
				(SELECT COUNT(*)::int FROM updated),
				COALESCE(ARRAY(SELECT DISTINCT item_id FROM affected WHERE item_id > 0 ORDER BY item_id ASC), '{}'::bigint[]),
				COALESCE(ARRAY(SELECT DISTINCT version_id FROM affected WHERE version_id > 0 ORDER BY version_id ASC), '{}'::bigint[])`,
			libraryID, chunk,
		).Scan(&markedCount, &itemIDs, &versionIDs)
		if err != nil {
			return 0, nil, err
		}
		if len(versionIDs) > 0 {
			if err := pg.RefreshVersionSummariesTx(ctx, tx, versionIDs); err != nil {
				return 0, nil, err
			}
		}
		totalMarked += markedCount
		allItemIDs = append(allItemIDs, itemIDs...)
	}
	if len(relPaths) > maxBulkUnnestRows {
		allItemIDs = dedupSortedPositiveIDs(allItemIDs)
	}
	return totalMarked, allItemIDs, nil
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

	var marked int
	err := r.runTx(ctx, func(tx pgx.Tx) error {
		var (
			itemIDs []int64
			err     error
		)
		marked, itemIDs, err = markMissingAssetsTx(ctx, tx, libraryID, relPaths)
		if err != nil {
			return err
		}
		if len(itemIDs) > 0 {
			return pg.TouchSearchUpdatedAtTx(ctx, tx, itemIDs)
		}
		return nil
	})
	if err != nil {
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

	records := make([]UpsertedRecord, 0, len(sortedMoves))
	err := r.runTx(ctx, func(tx pgx.Tx) error {
		var outboxItemIDs []int64
		var restoredVersionIDs []int64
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
					RETURNING a.id AS asset_id, a.rel_path, a.media_revision, (p.old_status <> 'active') AS status_changed
				),
				affected AS (
					SELECT DISTINCT v.item_id, v.id AS version_id, u.asset_id, u.rel_path, u.media_revision, u.status_changed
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
				return err
			}
			for rows.Next() {
				var (
					rec           UpsertedRecord
					statusChanged bool
				)
				if err := rows.Scan(&rec.ItemID, &rec.VersionID, &rec.AssetID, &rec.RelPath, &rec.MediaRevision, &statusChanged); err != nil {
					rows.Close()
					return err
				}
				records = append(records, rec)
				if statusChanged {
					if rec.ItemID > 0 {
						outboxItemIDs = append(outboxItemIDs, rec.ItemID)
					}
					if rec.VersionID > 0 {
						restoredVersionIDs = append(restoredVersionIDs, rec.VersionID)
					}
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}

		if len(restoredVersionIDs) > 0 {
			if err := pg.RefreshVersionSummariesTx(ctx, tx, restoredVersionIDs); err != nil {
				return err
			}
		}
		if len(outboxItemIDs) > 0 {
			return pg.TouchSearchUpdatedAtTx(ctx, tx, outboxItemIDs)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}

// TouchAssets updates mtime_ns, etag, and status='active' in-place for existing
// probed media_assets whose path, file_size, and content fingerprint all match,
// preserving probe_source, streams, markers, media_revision, and local_ingest_revision.
// Returned records correspond only to assets whose status transitioned from
// non-active (e.g. missing) back to active.
func (r *PGRepository) TouchAssets(ctx context.Context, libraryID int64, touches []TouchRequest) ([]UpsertedRecord, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if len(touches) == 0 {
		return nil, nil
	}

	sorted := make([]TouchRequest, len(touches))
	copy(sorted, touches)
	slices.SortFunc(sorted, func(a, b TouchRequest) int { return cmp.Compare(a.AssetID, b.AssetID) })

	assetIDs := make([]int64, len(sorted))
	mtimes := make([]int64, len(sorted))
	etags := make([]string, len(sorted))
	for i, t := range sorted {
		assetIDs[i] = t.AssetID
		mtimes[i] = t.MtimeNS
		etags[i] = t.ETag
	}

	var restored []UpsertedRecord
	err := r.runTx(ctx, func(tx pgx.Tx) error {
		var outboxItemIDs []int64
		var restoredVersionIDs []int64
		for start := 0; start < len(sorted); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(sorted))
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
					SET mtime_ns   = u.mtime_ns,
					    etag       = u.etag,
					    status     = 'active',
					    updated_at = now()
					FROM unnest($2::bigint[], $3::bigint[], $4::text[]) AS u(asset_id, mtime_ns, etag)
					JOIN prev p ON p.id = u.asset_id
					WHERE a.id = u.asset_id
					  AND a.library_id = $1
					RETURNING a.id AS asset_id, a.rel_path, a.media_revision, (p.old_status <> 'active') AS status_changed
				),
				affected AS (
					SELECT DISTINCT v.item_id, v.id AS version_id, u.asset_id, u.rel_path, u.media_revision
					FROM updated u
					JOIN playable_segments ps ON ps.asset_id = u.asset_id
					JOIN media_versions v ON v.id = ps.version_id
					WHERE u.status_changed
				)
				SELECT item_id, version_id, asset_id, rel_path, media_revision
				FROM affected
				ORDER BY asset_id ASC, version_id ASC, item_id ASC`,
				libraryID, assetIDs[start:end], mtimes[start:end], etags[start:end],
			)
			if err != nil {
				return err
			}
			for rows.Next() {
				var rec UpsertedRecord
				if err := rows.Scan(&rec.ItemID, &rec.VersionID, &rec.AssetID, &rec.RelPath, &rec.MediaRevision); err != nil {
					rows.Close()
					return err
				}
				restored = append(restored, rec)
				if rec.ItemID > 0 {
					outboxItemIDs = append(outboxItemIDs, rec.ItemID)
				}
				if rec.VersionID > 0 {
					restoredVersionIDs = append(restoredVersionIDs, rec.VersionID)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}

		if len(restoredVersionIDs) > 0 {
			if err := pg.RefreshVersionSummariesTx(ctx, tx, restoredVersionIDs); err != nil {
				return err
			}
		}
		if len(outboxItemIDs) > 0 {
			return pg.TouchSearchUpdatedAtTx(ctx, tx, outboxItemIDs)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return restored, nil
}

const filterAndUpdateContainerSidecarDigestsSQL = `
	UPDATE catalog_items AS ci
	SET sidecar_digest = u.digest,
	    updated_at     = now()
	FROM unnest($2::text[], $3::text[]) AS u(canonical_key, digest)
	WHERE ci.library_id = $1
	  AND ci.deleted_at IS NULL
	  AND ci.canonical_key = u.canonical_key
	  AND ci.sidecar_digest IS DISTINCT FROM u.digest
	RETURNING ci.canonical_key`

func filterAndUpdateContainerSidecarDigestsQuery(
	ctx context.Context,
	queryFn func(ctx context.Context, sql string, args ...any) (pgx.Rows, error),
	libraryID int64,
	digestsByCanonicalKey map[string]string,
) (map[string]bool, error) {
	if len(digestsByCanonicalKey) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(digestsByCanonicalKey))
	for k := range digestsByCanonicalKey {
		if k != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	slices.Sort(keys)
	digests := make([]string, len(keys))
	for i, k := range keys {
		digests[i] = digestsByCanonicalKey[k]
	}

	changed := make(map[string]bool, len(keys))
	for start := 0; start < len(keys); start += maxBulkUnnestRows {
		end := min(start+maxBulkUnnestRows, len(keys))
		rows, err := queryFn(ctx, filterAndUpdateContainerSidecarDigestsSQL, libraryID, keys[start:end], digests[start:end])
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var ck string
			if err := rows.Scan(&ck); err != nil {
				rows.Close()
				return nil, err
			}
			changed[ck] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return changed, nil
}

func filterAndUpdateContainerSidecarDigestsTx(
	ctx context.Context,
	tx pgx.Tx,
	libraryID int64,
	digestsByCanonicalKey map[string]string,
) (map[string]bool, error) {
	return filterAndUpdateContainerSidecarDigestsQuery(ctx, tx.Query, libraryID, digestsByCanonicalKey)
}

// FilterAndUpdateContainerSidecarDigests updates catalog_items.sidecar_digest
// in one bulk statement for container items (series, season) whose sidecar
// digest changed and returns only the canonical keys that actually changed.
func (r *PGRepository) FilterAndUpdateContainerSidecarDigests(
	ctx context.Context,
	libraryID int64,
	digestsByCanonicalKey map[string]string,
) (map[string]bool, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	return filterAndUpdateContainerSidecarDigestsQuery(ctx, r.pool.Query, libraryID, digestsByCanonicalKey)
}

// UpdateSidecarDigests persists deterministic sidecar digests for unchanged media
// assets in bounded bulk UNNEST statements so subsequent rescans skip duplicate
// metadata_import / subtitle_extract jobs.
func (r *PGRepository) UpdateSidecarDigests(ctx context.Context, libraryID int64, updates []SidecarDigestUpdate) error {
	_, err := r.updateSidecarDigestsInternal(ctx, libraryID, updates, nil, nil)
	return err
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
	txEnq, ok := queue.(jobs.TxBatchEnqueuer)
	if !ok {
		return 0, errors.New("ingest: queue does not support transactional batch enqueue")
	}
	return r.updateSidecarDigestsInternal(ctx, libraryID, updates, txEnq, reqs)
}

func (r *PGRepository) updateSidecarDigestsInternal(
	ctx context.Context,
	libraryID int64,
	updates []SidecarDigestUpdate,
	txEnq jobs.TxBatchEnqueuer,
	reqs []jobs.EnqueueRequest,
) (int, error) {
	if r == nil || r.pool == nil {
		return 0, errors.New("ingest: nil pg pool")
	}
	if len(updates) == 0 && len(reqs) == 0 {
		return 0, nil
	}

	var assetIDs []int64
	var digests []string
	if len(updates) > 0 {
		assetIDs, digests = prepareSidecarDigestColumns(updates)
	}

	if txEnq == nil {
		for start := 0; start < len(assetIDs); start += maxBulkUnnestRows {
			end := min(start+maxBulkUnnestRows, len(assetIDs))
			if _, err := r.pool.Exec(ctx, bulkUpdateSidecarDigestsSQL, libraryID, assetIDs[start:end], digests[start:end]); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}

	enqueued := 0
	err := r.runTx(ctx, func(tx pgx.Tx) error {
		if len(assetIDs) > 0 {
			pgBatch := &pgx.Batch{}
			queueBulkSidecarDigests(pgBatch, libraryID, assetIDs, digests)
			if err := execPGXBatchTx(ctx, tx, pgBatch); err != nil {
				return err
			}
		}
		if len(reqs) > 0 {
			inserted, err := txEnq.EnqueueBatchTx(ctx, tx, reqs)
			if err != nil {
				return err
			}
			enqueued = inserted
		}
		return nil
	})
	if err != nil {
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
	kind         string
	codec        string
	language     string
	title        string
	isDefault    bool
	isForced     bool
	fromSidecar  bool
	blobKey      string
	sidecarStamp string
}

type probeSegRow struct {
	versionID int64
	itemID    int64
	partIndex int
	startMS   int64
	endMS     int64
	hasOrder  bool
	groupNum  int
	itemNum   int
}

const loadAssetProbeSegmentsSQL = `
	SELECT
		ps.version_id,
		COALESCE(mv.item_id, 0),
		ps.part_index,
		ps.start_ms,
		ps.end_ms,
		(co.item_id IS NOT NULL) AS has_order,
		COALESCE(co.group_num, 0),
		COALESCE(co.item_num, 0)
	FROM playable_segments ps
	JOIN media_versions mv ON mv.id = ps.version_id
	LEFT JOIN catalog_items ci ON ci.id = mv.item_id
	LEFT JOIN libraries l ON l.id = ci.library_id
	LEFT JOIN LATERAL (
		SELECT o.item_id, o.group_num, o.item_num
		FROM catalog_orderings o
		WHERE o.item_id = mv.item_id
		ORDER BY (o.scheme = l.default_ordering_scheme) DESC, (o.scheme = 'aired') DESC, o.scheme ASC
		LIMIT 1
	) co ON TRUE
	WHERE ps.asset_id = $1
	ORDER BY ps.version_id ASC, ps.part_index ASC
	FOR UPDATE OF ps`

func compareProbeSegOrder(a, b probeSegRow) int {
	if a.hasOrder != b.hasOrder {
		if a.hasOrder {
			return -1
		}
		return 1
	}
	return cmp.Or(
		cmp.Compare(a.groupNum, b.groupNum),
		cmp.Compare(a.itemNum, b.itemNum),
		cmp.Compare(a.versionID, b.versionID),
		cmp.Compare(a.partIndex, b.partIndex),
	)
}

// buildProbedPlayableSegments computes updated playable_segments windows for an
// asset after probing or reprobing. Multi-episode segments are ordered by
// catalog_orderings.(group_num, item_num) ASC rather than version_id ASC;
// existing single-segment / non-custom full-asset windows update end_ms on
// reprobe while custom trimmed ranges are preserved.
func buildProbedPlayableSegments(
	assetID, prevDurationMS, durationMS int64,
	chapters []probe.ChapterFacts,
	segs []probeSegRow,
) []bulkPlayableSegment {
	if durationMS <= 0 || len(segs) == 0 {
		return nil
	}
	if len(segs) == 1 {
		s := segs[0]
		isFullAsset := s.startMS == 0 && (s.endMS == 0 || prevDurationMS <= 0 || s.endMS == prevDurationMS)
		if !isFullAsset || s.endMS == durationMS {
			return nil
		}
		return []bulkPlayableSegment{{
			VersionID: s.versionID,
			PartIndex: s.partIndex,
			AssetID:   assetID,
			StartMS:   0,
			EndMS:     durationMS,
		}}
	}

	ordered := slices.Clone(segs)
	slices.SortFunc(ordered, compareProbeSegOrder)

	allUnprobed := true
	allContiguousFull := prevDurationMS > 0 && ordered[0].startMS == 0 && ordered[len(ordered)-1].endMS == prevDurationMS
	for i, sr := range ordered {
		if sr.startMS != 0 || sr.endMS != 0 {
			allUnprobed = false
		}
		if sr.endMS <= sr.startMS {
			allContiguousFull = false
		} else if i > 0 && sr.startMS != ordered[i-1].endMS {
			allContiguousFull = false
		}
	}

	var targets []probeSegRow
	switch {
	case allUnprobed || (allContiguousFull && durationMS != prevDurationMS):
		targets = ordered
	default:
		for _, sr := range ordered {
			if sr.startMS == 0 && sr.endMS == 0 {
				targets = append(targets, sr)
			}
		}
	}
	if len(targets) == 0 {
		return nil
	}

	epSlices := ComputeMultiEpisodeSlices(durationMS, chapters, len(targets))
	bulkSegs := make([]bulkPlayableSegment, 0, len(targets))
	for i, sr := range targets {
		if sr.startMS == epSlices[i].StartMS && sr.endMS == epSlices[i].EndMS {
			continue
		}
		bulkSegs = append(bulkSegs, bulkPlayableSegment{
			VersionID: sr.versionID,
			PartIndex: sr.partIndex,
			AssetID:   assetID,
			StartMS:   epSlices[i].StartMS,
			EndMS:     epSlices[i].EndMS,
		})
	}
	slices.SortFunc(bulkSegs, func(a, b bulkPlayableSegment) int {
		return cmp.Or(cmp.Compare(a.VersionID, b.VersionID), cmp.Compare(a.PartIndex, b.PartIndex))
	})
	return bulkSegs
}

// UpdateAssetProbeFacts atomically persists Rust probe metadata onto media_assets,
// replaces embedded streams in media_assets.streams JSONB while preserving and
// re-indexing all external streams, updates unprobed or non-custom full-asset
// playable_segments windows (including multi-episode chapter splits ordered by
// catalog_orderings.item_num ASC), and merges container chapter markers into
// media_assets.markers JSONB while preserving manual markers.
// ProbeAttachment describes an attachment (e.g. inline-extracted MKV font)
// persisted atomically alongside probe facts inside UpdateAssetProbeFactsWithOptions.
type ProbeAttachment struct {
	Filename string
	MimeType string
	BlobKey  string
}

// ProbePersistOptions configures optional atomic writes coalesced into
// UpdateAssetProbeFactsWithOptions so probe, inline fonts, and
// local_ingest_revision advance in one PostgreSQL transaction and one row UPDATE.
type ProbePersistOptions struct {
	Attachments             []ProbeAttachment
	MarkLocalIngestRevision bool
}

// UpdateAssetProbeFacts updates media_assets technical probe fields, replaces
// internal embedded streams while preserving external sidecar streams, refreshes
// playable_segments/media_versions summaries, and merges container chapters into
// media_assets.markers JSONB while preserving manual markers.
func (r *PGRepository) UpdateAssetProbeFacts(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	facts probe.AssetFacts,
) (bool, []int64, error) {
	return r.UpdateAssetProbeFactsWithOptions(ctx, assetID, mediaRevision, facts, ProbePersistOptions{})
}

// UpdateAssetProbeFactsWithOptions persists probe facts and optionally coalesces
// inline-extracted attachments and local_ingest_revision completion into the
// same single media_assets UPDATE transaction.
func (r *PGRepository) UpdateAssetProbeFactsWithOptions(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	facts probe.AssetFacts,
	opts ProbePersistOptions,
) (bool, []int64, error) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return false, nil, nil
	}

	probeSource := normalizeProbeSource(facts.ProbeSource)
	if probeSource == probe.SourcePending {
		probeSource = probe.SourceRust
	}
	durationMS := max(facts.DurationMS, int64(0))
	bitrateBPS := max(facts.BitrateBPS, int64(0))
	container := strings.TrimSpace(facts.Container)

	var (
		updated bool
		itemIDs []int64
	)
	err := r.runTx(ctx, func(tx pgx.Tx) error {
		var (
			prevDurationMS         int64
			existingStreamsRaw     []byte
			existingMarkersRaw     []byte
			existingAttachmentsRaw []byte
		)
		execErr := tx.QueryRow(ctx, `
			SELECT duration_ms, streams, markers, attachments
			FROM media_assets
			WHERE id = $1
			  AND ($2::integer = 0 OR media_revision = $2::integer)
			  AND status = 'active'
			FOR UPDATE`,
			assetID, mediaRevision,
		).Scan(&prevDurationMS, &existingStreamsRaw, &existingMarkersRaw, &existingAttachmentsRaw)
		if errors.Is(execErr, pgx.ErrNoRows) {
			return nil
		}
		if execErr != nil {
			return fmt.Errorf("ingest: lock media_assets for probe facts: %w", execErr)
		}

		existingStreams, err := pg.DecodeAssetStreams(existingStreamsRaw)
		if err != nil {
			return err
		}
		var externalStreams []preservedExternalStream
		for _, st := range existingStreams {
			if !st.IsExternal {
				continue
			}
			externalStreams = append(externalStreams, preservedExternalStream{
				kind:         st.Kind,
				codec:        st.Codec,
				language:     st.Language,
				title:        st.Title,
				isDefault:    st.IsDefault,
				isForced:     st.IsForced,
				fromSidecar:  st.FromSidecar,
				blobKey:      st.BlobKey,
				sidecarStamp: st.SidecarStamp,
			})
		}
		probedStreamRows := buildProbedMediaStreamRows(assetID, facts.Streams, externalStreams)
		nextStreamsJSON, err := pg.EncodeAssetStreams(bulkStreamRowsToJSON(probedStreamRows))
		if err != nil {
			return err
		}

		var nextMarkersJSON string
		existingMarkers, err := pg.DecodeAssetMarkers(existingMarkersRaw)
		if err != nil {
			return err
		}
		if len(facts.Chapters) > 0 || hasContainerMarkers(existingMarkers) {
			incoming := buildPromotedContainerChapterMarkers(facts.Chapters)
			merged := pg.MergeContainerMarkers(existingMarkers, incoming)
			if !slices.Equal(existingMarkers, merged) {
				enc, err := pg.EncodeAssetMarkers(merged)
				if err != nil {
					return err
				}
				nextMarkersJSON = enc
			}
		}

		var nextAttachmentsJSON string
		if len(opts.Attachments) > 0 {
			existingAtts, err := pg.DecodeAssetAttachments(existingAttachmentsRaw)
			if err != nil {
				return err
			}
			added := false
			for _, att := range opts.Attachments {
				fn := strings.TrimSpace(att.Filename)
				bk := strings.TrimSpace(att.BlobKey)
				if fn == "" || bk == "" {
					continue
				}
				mt := strings.TrimSpace(att.MimeType)
				if mt == "" {
					mt = "application/octet-stream"
				}
				existingAtts = append(existingAtts, pg.AssetAttachmentJSON{
					Filename: fn,
					MimeType: mt,
					BlobKey:  bk,
				})
				added = true
			}
			if added {
				enc, err := pg.EncodeAssetAttachments(existingAtts)
				if err != nil {
					return err
				}
				nextAttachmentsJSON = enc
			}
		}

		// Load segment bindings (with mv.item_id folded in) in a single query when
		// durationMS > 0, deriving distinct sorted itemIDs in Go to avoid a second scan.
		var segs []probeSegRow
		if durationMS > 0 {
			rows, qErr := tx.Query(ctx, loadAssetProbeSegmentsSQL, assetID)
			if qErr != nil {
				return fmt.Errorf("ingest: load probe context for asset %d: %w", assetID, qErr)
			}
			for rows.Next() {
				var sr probeSegRow
				if err := rows.Scan(&sr.versionID, &sr.itemID, &sr.partIndex, &sr.startMS, &sr.endMS, &sr.hasOrder, &sr.groupNum, &sr.itemNum); err != nil {
					rows.Close()
					return fmt.Errorf("ingest: load probe context for asset %d: %w", assetID, err)
				}
				segs = append(segs, sr)
				if sr.itemID > 0 {
					itemIDs = append(itemIDs, sr.itemID)
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("ingest: load probe context for asset %d: %w", assetID, err)
			}
			if len(itemIDs) > 1 {
				slices.Sort(itemIDs)
				itemIDs = slices.Compact(itemIDs)
			}
		} else {
			rows, qErr := tx.Query(ctx, `
				SELECT DISTINCT mv.item_id
				FROM playable_segments ps
				JOIN media_versions mv ON mv.id = ps.version_id
				WHERE ps.asset_id = $1 AND mv.item_id > 0
				ORDER BY mv.item_id ASC`,
				assetID,
			)
			if qErr != nil {
				return fmt.Errorf("ingest: load probe items for asset %d: %w", assetID, qErr)
			}
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return fmt.Errorf("ingest: load probe items for asset %d: %w", assetID, err)
				}
				itemIDs = append(itemIDs, id)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("ingest: load probe items for asset %d: %w", assetID, err)
			}
		}

		// Pipeline all probe write mutations into one pgx.Batch round-trip:
		// single media_assets UPDATE (facts + streams + markers + optional fonts +
		// optional local_ingest_revision) -> playable_segments -> version summaries.
		// SearchSync is intentionally NOT touched here: search.Document carries no
		// technical probe facts (container/duration/bitrate/streams/markers).
		singleAsset := []int64{assetID}
		writeBatch := &pgx.Batch{}
		writeBatch.Queue(`
			UPDATE media_assets
			SET container                  = COALESCE(NULLIF($2, ''), container),
			    duration_ms                = $3,
			    bitrate_bps                = $4,
			    probe_source               = $5,
			    streams                    = $6::jsonb,
			    markers                    = COALESCE(NULLIF($7::text, '')::jsonb, markers),
			    attachments                = COALESCE(NULLIF($8::text, '')::jsonb, attachments),
			    local_ingest_revision      = CASE WHEN $9::boolean AND local_ingest_revision < media_revision THEN media_revision ELSE local_ingest_revision END,
			    local_ingest_attempts      = CASE WHEN $9::boolean THEN 0 ELSE local_ingest_attempts END,
			    local_ingest_next_retry_at = CASE WHEN $9::boolean THEN NULL ELSE local_ingest_next_retry_at END,
			    local_ingest_hints         = CASE WHEN $9::boolean THEN NULL ELSE local_ingest_hints END,
			    updated_at                 = now()
			WHERE id = $1`,
			assetID, container, durationMS, bitrateBPS, probeSource, nextStreamsJSON, nextMarkersJSON, nextAttachmentsJSON, opts.MarkLocalIngestRevision,
		)
		if bulkSegs := buildProbedPlayableSegments(assetID, prevDurationMS, durationMS, facts.Chapters, segs); len(bulkSegs) > 0 {
			queuePlayableSegmentRows(writeBatch, bulkSegs)
		}

		pg.QueueRefreshVersionSummariesByAssetIDs(writeBatch, singleAsset)

		if err := execPGXBatchTx(ctx, tx, writeBatch); err != nil {
			return fmt.Errorf("ingest: persist probe facts for asset %d: %w", assetID, err)
		}
		updated = true
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return updated, itemIDs, nil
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

// ClassifyChapterMarkerKind maps common multilingual chapter titles to "intro"
// or "credits" marker kinds, or "" when the chapter is a regular scene marker.
func ClassifyChapterMarkerKind(title string) string {
	norm := strings.ToLower(strings.TrimSpace(title))
	if norm == "" {
		return ""
	}
	switch norm {
	case "intro", "opening", "op", "opening credits", "opening theme", "title sequence", "片头", "片头曲":
		return "intro"
	case "credits", "end credits", "ending", "ed", "outro", "closing", "closing credits", "ending theme", "片尾", "片尾曲":
		return "credits"
	}
	if strings.HasPrefix(norm, "opening ") || strings.HasPrefix(norm, "op ") || strings.Contains(norm, "opening theme") {
		return "intro"
	}
	if strings.HasPrefix(norm, "ending ") || strings.HasPrefix(norm, "end credits") || strings.Contains(norm, "closing credits") {
		return "credits"
	}
	return ""
}

func hasContainerMarkers(markers []pg.AssetMarkerJSON) bool {
	for _, m := range markers {
		if m.Source == "container" {
			return true
		}
	}
	return false
}

func buildPromotedContainerChapterMarkers(chapters []probe.ChapterFacts) []pg.AssetMarkerJSON {
	if len(chapters) == 0 {
		return nil
	}
	out := make([]pg.AssetMarkerJSON, 0, len(chapters)+2)
	for _, ch := range chapters {
		startMS := max(ch.StartMS, int64(0))
		endMS := max(ch.EndMS, startMS)
		title := strings.TrimSpace(ch.Title)
		out = append(out, pg.AssetMarkerJSON{
			Kind:    "chapter",
			StartMS: startMS,
			EndMS:   endMS,
			Title:   title,
			Source:  "container",
		})
		if promotedKind := ClassifyChapterMarkerKind(title); promotedKind != "" && endMS > startMS {
			out = append(out, pg.AssetMarkerJSON{
				Kind:    promotedKind,
				StartMS: startMS,
				EndMS:   endMS,
				Title:   title,
				Source:  "container",
			})
		}
	}
	return out
}
