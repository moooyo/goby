package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
)

const (
	// maxAutoMediaAttempts must match the literal `< 5` predicate in
	// media_assets_auto_poster_pending_idx and media_assets_auto_preview_pending_idx
	// (0011_auto_poster_and_preview_clips.sql).
	maxAutoMediaAttempts = 5

	stagePreviewSlugBackground = "background"
)

// Compile-time check that maxAutoMediaAttempts stays locked to the partial index literal 5.
const _ = uint(5-maxAutoMediaAttempts) + uint(maxAutoMediaAttempts-5)

var (
	// ErrAutoMediaNotApplicable indicates the target library kind does not support
	// video frame posters or hover preview clips (e.g. music libraries).
	ErrAutoMediaNotApplicable = errors.New("media: auto media not applicable to library kind")

	// ErrAutoMediaDisabled indicates the requested backfill mode is disabled on the library.
	ErrAutoMediaDisabled = errors.New("media: auto media feature disabled on library")
)

// PendingAutoMediaAsset describes one probed active media_assets row awaiting
// background fallback poster capture or hover preview clip generation.
type PendingAutoMediaAsset struct {
	AssetID         int64
	LibraryID       int64
	LibraryKind     string
	ItemID          int64
	ItemKind        string
	SeriesID        int64
	ParentID        int64
	RelPath         string
	FileSize        int64
	DurationMS      int64
	MediaRevision   int32
	CurrentRevision int32
	Attempts        int
	HasVideoStream  bool
}

// AutoMediaSweepRepository claims, completes, backs off, and resets revision-fenced
// auto-poster and auto-preview work without flooding the durable jobs table.
type AutoMediaSweepRepository interface {
	ClaimPendingAutoPosterAssets(ctx context.Context, afterID int64, limit int, waitForScrape bool) ([]PendingAutoMediaAsset, error)
	MarkAutoPosterRevision(ctx context.Context, assetID int64, mediaRevision int32) error
	RecordAutoPosterFailure(ctx context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error

	ClaimPendingAutoPreviewAssets(ctx context.Context, afterID int64, limit int) ([]PendingAutoMediaAsset, error)
	MarkAutoPreviewRevision(ctx context.Context, assetID int64, mediaRevision int32) error
	RecordAutoPreviewFailure(ctx context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error

	ItemBackgroundPreviewState(ctx context.Context, itemID int64) (hasCurated bool, hasGenerated bool, generatedRev int32, err error)
	UpsertGeneratedStagePreview(ctx context.Context, libraryID, itemID int64, blobKey string, size int64, mediaRevision int32, onlyIfAbsent bool) (bool, error)

	ResetLibraryAutoMedia(ctx context.Context, libraryID int64, posters, previews, force bool) (postersReset int, previewsReset int, err error)
}

var _ AutoMediaSweepRepository = (*PGMediaStore)(nil)

const claimPendingAutoPosterAssetsSQL = `
	SELECT
		ma.id,
		ma.library_id,
		l.kind,
		COALESCE(v.item_id, 0),
		COALESCE(v.item_kind, ''),
		COALESCE(v.series_id, 0),
		COALESCE(v.parent_id, 0),
		ma.rel_path,
		ma.file_size,
		ma.duration_ms,
		ma.media_revision,
		ma.auto_poster_revision,
		ma.auto_poster_attempts,
		EXISTS (
			SELECT 1
			FROM jsonb_array_elements(ma.streams) AS s
			WHERE s->>'kind' = 'video'
		) AS has_video
	FROM media_assets ma
	JOIN libraries l ON l.id = ma.library_id
	LEFT JOIN LATERAL (
		SELECT
			ci.id AS item_id,
			ci.kind AS item_kind,
			COALESCE(co.series_id, 0) AS series_id,
			COALESCE(co.parent_id, 0) AS parent_id,
			ci.metadata_scrape_pending,
			ci.metadata_scrape_attempts
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		JOIN catalog_items ci ON ci.id = mv.item_id AND ci.deleted_at IS NULL
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		WHERE ps.asset_id = ma.id
		ORDER BY mv.is_default DESC, ps.part_index ASC, mv.id ASC
		LIMIT 1
	) v ON TRUE
	WHERE ma.status = 'active'
	  AND ma.probe_source = 'rust'
	  AND ma.auto_poster_revision < ma.media_revision
	  AND ma.auto_poster_attempts < 5
	  AND (ma.auto_poster_next_retry_at IS NULL OR ma.auto_poster_next_retry_at <= now())
	  AND l.deleted_at IS NULL
	  AND l.kind <> 'music'
	  AND l.auto_poster_enabled
	  AND (NOT $3::boolean OR v.item_id IS NULL OR NOT v.metadata_scrape_pending OR v.metadata_scrape_attempts >= 5)
	  AND ma.id > $1
	ORDER BY ma.id ASC
	LIMIT $2`

const claimPendingAutoPreviewAssetsSQL = `
	SELECT
		ma.id,
		ma.library_id,
		l.kind,
		COALESCE(v.item_id, 0),
		COALESCE(v.item_kind, ''),
		COALESCE(v.series_id, 0),
		COALESCE(v.parent_id, 0),
		ma.rel_path,
		ma.file_size,
		ma.duration_ms,
		ma.media_revision,
		ma.auto_preview_revision,
		ma.auto_preview_attempts,
		EXISTS (
			SELECT 1
			FROM jsonb_array_elements(ma.streams) AS s
			WHERE s->>'kind' = 'video'
		) AS has_video
	FROM media_assets ma
	JOIN libraries l ON l.id = ma.library_id
	LEFT JOIN LATERAL (
		SELECT
			ci.id AS item_id,
			ci.kind AS item_kind,
			COALESCE(co.series_id, 0) AS series_id,
			COALESCE(co.parent_id, 0) AS parent_id
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		JOIN catalog_items ci ON ci.id = mv.item_id AND ci.deleted_at IS NULL
		LEFT JOIN catalog_orderings co
			ON co.item_id = ci.id AND co.scheme = l.default_ordering_scheme
		WHERE ps.asset_id = ma.id
		ORDER BY mv.is_default DESC, ps.part_index ASC, mv.id ASC
		LIMIT 1
	) v ON TRUE
	WHERE ma.status = 'active'
	  AND ma.probe_source = 'rust'
	  AND ma.auto_preview_revision < ma.media_revision
	  AND ma.auto_preview_attempts < 5
	  AND (ma.auto_preview_next_retry_at IS NULL OR ma.auto_preview_next_retry_at <= now())
	  AND l.deleted_at IS NULL
	  AND l.kind <> 'music'
	  AND l.auto_preview_enabled
	  AND ma.id > $1
	ORDER BY ma.id ASC
	LIMIT $2`

func scanPendingAutoMediaRows(rows pgx.Rows) ([]PendingAutoMediaAsset, error) {
	var out []PendingAutoMediaAsset
	for rows.Next() {
		var a PendingAutoMediaAsset
		if err := rows.Scan(
			&a.AssetID,
			&a.LibraryID,
			&a.LibraryKind,
			&a.ItemID,
			&a.ItemKind,
			&a.SeriesID,
			&a.ParentID,
			&a.RelPath,
			&a.FileSize,
			&a.DurationMS,
			&a.MediaRevision,
			&a.CurrentRevision,
			&a.Attempts,
			&a.HasVideoStream,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ClaimPendingAutoPosterAssets returns the next keyset page of probed active
// assets in auto_poster_enabled libraries needing fallback frame capture.
func (s *PGMediaStore) ClaimPendingAutoPosterAssets(ctx context.Context, afterID int64, limit int, waitForScrape bool) ([]PendingAutoMediaAsset, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("media: nil pg pool")
	}
	if limit <= 0 {
		limit = defaultAutoMediaBatchSize
	}
	rows, err := s.pool.Query(ctx, claimPendingAutoPosterAssetsSQL, afterID, limit, waitForScrape)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingAutoMediaRows(rows)
}

// ClaimPendingAutoPreviewAssets returns the next keyset page of probed active
// assets in auto_preview_enabled libraries needing hover preview clip generation.
func (s *PGMediaStore) ClaimPendingAutoPreviewAssets(ctx context.Context, afterID int64, limit int) ([]PendingAutoMediaAsset, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("media: nil pg pool")
	}
	if limit <= 0 {
		limit = defaultAutoMediaBatchSize
	}
	rows, err := s.pool.Query(ctx, claimPendingAutoPreviewAssetsSQL, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanPendingAutoMediaRows(rows)
}

// MarkAutoPosterRevision advances auto_poster_revision to mediaRevision and resets retry state.
func (s *PGMediaStore) MarkAutoPosterRevision(ctx context.Context, assetID int64, mediaRevision int32) error {
	if s == nil || s.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_assets
		SET auto_poster_revision      = media_revision,
		    auto_poster_attempts      = 0,
		    auto_poster_next_retry_at = NULL,
		    updated_at                = now()
		WHERE id = $1
		  AND media_revision = $2::integer
		  AND auto_poster_revision < media_revision`,
		assetID, mediaRevision,
	)
	return err
}

// RecordAutoPosterFailure increments auto_poster_attempts and sets backoff, or
// permanently halts retries for mediaRevision when retryAfter < 0 (jobs.NoRetry).
func (s *PGMediaStore) RecordAutoPosterFailure(ctx context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error {
	if s == nil || s.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	if retryAfter < 0 {
		_, err := s.pool.Exec(ctx, `
			UPDATE media_assets
			SET auto_poster_attempts      = $3::integer,
			    auto_poster_next_retry_at = NULL,
			    updated_at                = now()
			WHERE id = $1
			  AND media_revision = $2::integer
			  AND auto_poster_revision < media_revision`,
			assetID, mediaRevision, maxAutoMediaAttempts,
		)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_assets
		SET auto_poster_attempts = auto_poster_attempts + 1,
		    auto_poster_next_retry_at = CASE
		        WHEN auto_poster_attempts + 1 >= $3::integer THEN NULL
		        ELSE now() + ($4::double precision * interval '1 second')
		    END,
		    updated_at = now()
		WHERE id = $1
		  AND media_revision = $2::integer
		  AND auto_poster_revision < media_revision`,
		assetID, mediaRevision, maxAutoMediaAttempts, retryAfter.Seconds(),
	)
	return err
}

// MarkAutoPreviewRevision advances auto_preview_revision to mediaRevision and resets retry state.
func (s *PGMediaStore) MarkAutoPreviewRevision(ctx context.Context, assetID int64, mediaRevision int32) error {
	if s == nil || s.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_assets
		SET auto_preview_revision      = media_revision,
		    auto_preview_attempts      = 0,
		    auto_preview_next_retry_at = NULL,
		    updated_at                 = now()
		WHERE id = $1
		  AND media_revision = $2::integer
		  AND auto_preview_revision < media_revision`,
		assetID, mediaRevision,
	)
	return err
}

// RecordAutoPreviewFailure increments auto_preview_attempts and sets backoff, or
// permanently halts retries for mediaRevision when retryAfter < 0 (jobs.NoRetry).
func (s *PGMediaStore) RecordAutoPreviewFailure(ctx context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error {
	if s == nil || s.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	if retryAfter < 0 {
		_, err := s.pool.Exec(ctx, `
			UPDATE media_assets
			SET auto_preview_attempts      = $3::integer,
			    auto_preview_next_retry_at = NULL,
			    updated_at                 = now()
			WHERE id = $1
			  AND media_revision = $2::integer
			  AND auto_preview_revision < media_revision`,
			assetID, mediaRevision, maxAutoMediaAttempts,
		)
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_assets
		SET auto_preview_attempts = auto_preview_attempts + 1,
		    auto_preview_next_retry_at = CASE
		        WHEN auto_preview_attempts + 1 >= $3::integer THEN NULL
		        ELSE now() + ($4::double precision * interval '1 second')
		    END,
		    updated_at = now()
		WHERE id = $1
		  AND media_revision = $2::integer
		  AND auto_preview_revision < media_revision`,
		assetID, mediaRevision, maxAutoMediaAttempts, retryAfter.Seconds(),
	)
	return err
}

// ItemBackgroundPreviewState inspects itemID's persisted stage_previews JSONB
// to report whether a curated or generated "background" clip already exists.
func (s *PGMediaStore) ItemBackgroundPreviewState(ctx context.Context, itemID int64) (hasCurated bool, hasGenerated bool, generatedRev int32, err error) {
	if s == nil || s.pool == nil || itemID <= 0 {
		return false, false, 0, nil
	}
	var raw []byte
	err = s.pool.QueryRow(ctx,
		`SELECT stage_previews FROM catalog_items WHERE id = $1 AND deleted_at IS NULL`,
		itemID,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, 0, nil
		}
		return false, false, 0, err
	}
	var recs []ingest.StagePreviewRecord
	if len(raw) > 2 {
		if uerr := json.Unmarshal(raw, &recs); uerr != nil {
			return false, false, 0, uerr
		}
	}
	for _, rec := range recs {
		if rec.Slug != stagePreviewSlugBackground {
			continue
		}
		if rec.IsGenerated() {
			hasGenerated = true
			generatedRev = rec.MediaRevision
		} else {
			hasCurated = true
		}
	}
	return hasCurated, hasGenerated, generatedRev, nil
}

// UpsertGeneratedStagePreview atomically persists a generated "background" clip
// onto catalog_items.stage_previews while strictly preserving any curated entry
// for the same slug. When onlyIfAbsent is true (used for parent series fallback),
// any existing background entry (curated or generated) prevents modification.
func (s *PGMediaStore) UpsertGeneratedStagePreview(
	ctx context.Context,
	libraryID, itemID int64,
	blobKey string,
	size int64,
	mediaRevision int32,
	onlyIfAbsent bool,
) (bool, error) {
	if s == nil || s.pool == nil {
		return false, errors.New("media: nil pg pool")
	}
	if libraryID <= 0 || itemID <= 0 || blobKey == "" || size <= 0 {
		return false, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("media: begin generated stage preview tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	err = tx.QueryRow(ctx, `
		SELECT stage_previews
		FROM catalog_items
		WHERE id = $1
		  AND library_id = $2
		  AND deleted_at IS NULL
		  AND kind IN ('movie', 'series', 'episode', 'other')
		FOR UPDATE`,
		itemID, libraryID,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	var existing []ingest.StagePreviewRecord
	if len(raw) > 2 {
		if uerr := json.Unmarshal(raw, &existing); uerr != nil {
			return false, uerr
		}
	}

	nextRec := ingest.StagePreviewRecord{
		Slug:          stagePreviewSlugBackground,
		BlobKey:       blobKey,
		Size:          size,
		Source:        ingest.StagePreviewSourceGenerated,
		MediaRevision: mediaRevision,
	}

	next := make([]ingest.StagePreviewRecord, 0, len(existing)+1)
	for _, rec := range existing {
		if rec.Slug == stagePreviewSlugBackground {
			if !rec.IsGenerated() || onlyIfAbsent {
				return false, nil
			}
			continue
		}
		next = append(next, rec)
	}
	next = append(next, nextRec)
	slices.SortFunc(next, func(a, b ingest.StagePreviewRecord) int {
		return strings.Compare(a.Slug, b.Slug)
	})

	if slices.Equal(existing, next) {
		return false, nil
	}

	encoded, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE catalog_items
		SET stage_previews = $3::jsonb,
		    updated_at     = now()
		WHERE id = $1 AND library_id = $2 AND deleted_at IS NULL`,
		itemID, libraryID, string(encoded),
	); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ResetLibraryAutoMedia clears auto_poster and/or auto_preview revision & retry
// state for active probed assets in libraryID so AutoMediaSweeper re-processes
// them. When force is false, only assets whose item is missing artwork/preview
// (or previously failed retries) are reset.
func (s *PGMediaStore) ResetLibraryAutoMedia(
	ctx context.Context,
	libraryID int64,
	posters, previews, force bool,
) (postersReset int, previewsReset int, err error) {
	if s == nil || s.pool == nil {
		return 0, 0, errors.New("media: nil pg pool")
	}
	if libraryID <= 0 {
		return 0, 0, catalog.ErrLibraryNotFound
	}
	var (
		kind               string
		autoPosterEnabled  bool
		autoPreviewEnabled bool
	)
	err = s.pool.QueryRow(ctx, `
		SELECT kind, auto_poster_enabled, auto_preview_enabled
		FROM libraries
		WHERE id = $1 AND deleted_at IS NULL`,
		libraryID,
	).Scan(&kind, &autoPosterEnabled, &autoPreviewEnabled)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, 0, catalog.ErrLibraryNotFound
		}
		return 0, 0, err
	}
	if kind == string(catalog.LibraryKindMusic) {
		return 0, 0, ErrAutoMediaNotApplicable
	}
	if (posters && !autoPosterEnabled) || (previews && !autoPreviewEnabled) {
		return 0, 0, ErrAutoMediaDisabled
	}

	if posters {
		var query string
		if force {
			query = `
				UPDATE media_assets ma
				SET auto_poster_revision      = 0,
				    auto_poster_attempts      = 0,
				    auto_poster_next_retry_at = NULL,
				    updated_at                = now()
				WHERE ma.library_id = $1
				  AND ma.status = 'active'
				  AND ma.probe_source = 'rust'`
		} else {
			query = `
				UPDATE media_assets ma
				SET auto_poster_revision      = 0,
				    auto_poster_attempts      = 0,
				    auto_poster_next_retry_at = NULL,
				    updated_at                = now()
				WHERE ma.library_id = $1
				  AND ma.status = 'active'
				  AND ma.probe_source = 'rust'
				  AND (
				      ma.auto_poster_attempts > 0
				      OR ma.auto_poster_revision < ma.media_revision
				      OR EXISTS (
				          SELECT 1
				          FROM playable_segments ps
				          JOIN media_versions mv ON mv.id = ps.version_id
				          JOIN catalog_items ci ON ci.id = mv.item_id AND ci.deleted_at IS NULL
				          WHERE ps.asset_id = ma.id
				            AND NOT ('artwork' = ANY(ci.locked_fields))
				            AND (COALESCE(ci.artwork->>'poster', '') = '' OR COALESCE(ci.artwork->>'backdrop', '') = '')
				      )
				  )`
		}
		tag, uerr := s.pool.Exec(ctx, query, libraryID)
		if uerr != nil {
			return 0, 0, uerr
		}
		postersReset = int(tag.RowsAffected())
	}

	if previews {
		var query string
		if force {
			query = `
				UPDATE media_assets ma
				SET auto_preview_revision      = 0,
				    auto_preview_attempts      = 0,
				    auto_preview_next_retry_at = NULL,
				    updated_at                 = now()
				WHERE ma.library_id = $1
				  AND ma.status = 'active'
				  AND ma.probe_source = 'rust'`
		} else {
			query = `
				UPDATE media_assets ma
				SET auto_preview_revision      = 0,
				    auto_preview_attempts      = 0,
				    auto_preview_next_retry_at = NULL,
				    updated_at                 = now()
				WHERE ma.library_id = $1
				  AND ma.status = 'active'
				  AND ma.probe_source = 'rust'
				  AND (
				      ma.auto_preview_attempts > 0
				      OR ma.auto_preview_revision < ma.media_revision
				      OR EXISTS (
				          SELECT 1
				          FROM playable_segments ps
				          JOIN media_versions mv ON mv.id = ps.version_id
				          JOIN catalog_items ci ON ci.id = mv.item_id AND ci.deleted_at IS NULL
				          WHERE ps.asset_id = ma.id
				            AND NOT EXISTS (
				                SELECT 1
				                FROM jsonb_array_elements(ci.stage_previews) AS sp
				                WHERE sp->>'slug' = 'background'
				            )
				      )
				  )`
		}
		tag, uerr := s.pool.Exec(ctx, query, libraryID)
		if uerr != nil {
			return postersReset, 0, uerr
		}
		previewsReset = int(tag.RowsAffected())
	}

	return postersReset, previewsReset, nil
}
