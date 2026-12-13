package catalog

import (
	"context"
	"fmt"

	"github.com/moooyo/goby/internal/platform/pg"
)

// UpsertManualMarker atomically replaces any existing marker of the same kind
// for assetID with a manually calibrated marker and records an outbox invalidation.
func (r *PGRepository) UpsertManualMarker(ctx context.Context, assetID int64, marker MediaMarker) (MediaMarker, error) {
	if err := r.ensurePool(); err != nil {
		return MediaMarker{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return MediaMarker{}, fmt.Errorf("curator: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		DELETE FROM media_markers
		WHERE asset_id = $1 AND kind = $2
	`, assetID, marker.Kind); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: replace prior marker: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
		VALUES ($1, $2, $3, $4, $5, 'manual')
	`, assetID, marker.Kind, marker.StartMS, marker.EndMS, marker.Title); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: insert manual marker: %w", err)
	}
	if err := pg.RecordAssetInvalidationTx(ctx, tx, assetID); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: record marker outbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: commit marker: %w", err)
	}

	marker.AssetID = assetID
	marker.Source = "manual"
	return marker, nil
}

// DeleteMarker removes all markers of kind for assetID and records an outbox invalidation.
func (r *PGRepository) DeleteMarker(ctx context.Context, assetID int64, kind string) error {
	if err := r.ensurePool(); err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("curator: begin delete marker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		DELETE FROM media_markers
		WHERE asset_id = $1 AND kind = $2
	`, assetID, kind); err != nil {
		return fmt.Errorf("curator: delete marker: %w", err)
	}
	if err := pg.RecordAssetInvalidationTx(ctx, tx, assetID); err != nil {
		return fmt.Errorf("curator: record delete marker outbox: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("curator: commit delete marker: %w", err)
	}
	return nil
}

// AddExternalSubtitleStream allocates the next stream_index for assetID, clears
// prior default subtitle flags when stream.IsDefault is set, inserts the
// external subtitle stream referencing stream.BlobKey, and records an outbox invalidation.
func (r *PGRepository) AddExternalSubtitleStream(ctx context.Context, assetID int64, stream MediaStream) (MediaStream, error) {
	if err := r.ensurePool(); err != nil {
		return MediaStream{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return MediaStream{}, fmt.Errorf("curator: begin subtitle tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var nextIndex int32
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(stream_index), -1) + 1
		FROM media_streams
		WHERE asset_id = $1
	`, assetID).Scan(&nextIndex); err != nil {
		return MediaStream{}, fmt.Errorf("curator: allocate stream_index: %w", err)
	}

	if stream.IsDefault {
		if _, err := tx.Exec(ctx, `
			UPDATE media_streams
			SET is_default = FALSE
			WHERE asset_id = $1 AND kind = 'subtitle'
		`, assetID); err != nil {
			return MediaStream{}, fmt.Errorf("curator: clear default subtitle: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO media_streams (
			asset_id, stream_index, kind, codec, language, title,
			is_default, is_forced, is_external, blob_key
		)
		VALUES ($1, $2, 'subtitle', $3, $4, $5, $6, $7, TRUE, $8)
	`, assetID, nextIndex, stream.Codec, stream.Language, stream.Title, stream.IsDefault, stream.IsForced, stream.BlobKey); err != nil {
		return MediaStream{}, fmt.Errorf("curator: insert external subtitle stream: %w", err)
	}
	if err := pg.RecordAssetInvalidationTx(ctx, tx, assetID); err != nil {
		return MediaStream{}, fmt.Errorf("curator: record external subtitle outbox: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return MediaStream{}, fmt.Errorf("curator: commit external subtitle: %w", err)
	}

	return MediaStream{
		AssetID:     assetID,
		StreamIndex: nextIndex,
		Kind:        "subtitle",
		Codec:       stream.Codec,
		Language:    stream.Language,
		Title:       stream.Title,
		IsDefault:   stream.IsDefault,
		IsForced:    stream.IsForced,
		IsExternal:  true,
		BlobKey:     stream.BlobKey,
	}, nil
}
