package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/moooyo/goby/internal/platform/pg"
)

// UpsertManualMarker atomically replaces any existing marker of the same kind
// for assetID in media_assets.markers JSONB with a manually calibrated marker.
func (r *PGRepository) UpsertManualMarker(ctx context.Context, assetID int64, marker MediaMarker) (MediaMarker, error) {
	if err := r.ensurePool(); err != nil {
		return MediaMarker{}, err
	}
	entry := pg.AssetMarkerJSON{
		Kind:    marker.Kind,
		StartMS: marker.StartMS,
		EndMS:   marker.EndMS,
		Title:   marker.Title,
		Source:  "manual",
	}
	if err := pg.ValidateAssetMarker(entry); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: validate manual marker: %w", err)
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return MediaMarker{}, fmt.Errorf("curator: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT markers FROM media_assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&raw); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: load asset markers: %w", err)
	}
	existing, err := pg.DecodeAssetMarkers(raw)
	if err != nil {
		return MediaMarker{}, fmt.Errorf("curator: decode asset markers: %w", err)
	}
	next := make([]pg.AssetMarkerJSON, 0, len(existing)+1)
	for _, m := range existing {
		if m.Kind == marker.Kind {
			continue
		}
		next = append(next, m)
	}
	next = append(next, entry)
	encoded, err := pg.EncodeAssetMarkers(next)
	if err != nil {
		return MediaMarker{}, fmt.Errorf("curator: encode manual marker: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET markers = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: update manual marker: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return MediaMarker{}, fmt.Errorf("curator: commit marker: %w", err)
	}

	marker.AssetID = assetID
	marker.Source = "manual"
	return marker, nil
}

// DeleteMarker removes all markers of kind for assetID from media_assets.markers JSONB.
func (r *PGRepository) DeleteMarker(ctx context.Context, assetID int64, kind string) error {
	if err := r.ensurePool(); err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("curator: begin delete marker tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT markers FROM media_assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("curator: load asset markers: %w", err)
	}
	existing, err := pg.DecodeAssetMarkers(raw)
	if err != nil {
		return fmt.Errorf("curator: decode asset markers: %w", err)
	}
	next := make([]pg.AssetMarkerJSON, 0, len(existing))
	changed := false
	for _, m := range existing {
		if m.Kind == kind {
			changed = true
			continue
		}
		next = append(next, m)
	}
	if changed {
		encoded, err := pg.EncodeAssetMarkers(next)
		if err != nil {
			return fmt.Errorf("curator: encode markers: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE media_assets SET markers = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
			return fmt.Errorf("curator: delete marker: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("curator: commit delete marker: %w", err)
	}
	return nil
}

// AddExternalSubtitleStream allocates the next stream_index for assetID, clears
// prior default subtitle flags when stream.IsDefault is set, and appends the
// external subtitle stream referencing stream.BlobKey into media_assets.streams JSONB.
func (r *PGRepository) AddExternalSubtitleStream(ctx context.Context, assetID int64, stream MediaStream) (MediaStream, error) {
	if err := r.ensurePool(); err != nil {
		return MediaStream{}, err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return MediaStream{}, fmt.Errorf("curator: begin subtitle tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT streams FROM media_assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&raw); err != nil {
		return MediaStream{}, fmt.Errorf("curator: load asset streams: %w", err)
	}
	existing, err := pg.DecodeAssetStreams(raw)
	if err != nil {
		return MediaStream{}, fmt.Errorf("curator: decode asset streams: %w", err)
	}

	var maxIdx int32 = -1
	for i := range existing {
		if existing[i].StreamIndex > maxIdx {
			maxIdx = existing[i].StreamIndex
		}
		if stream.IsDefault && existing[i].Kind == "subtitle" {
			existing[i].IsDefault = false
		}
	}
	nextIndex := maxIdx + 1
	existing = append(existing, pg.AssetStreamJSON{
		StreamIndex: nextIndex,
		Kind:        "subtitle",
		Codec:       stream.Codec,
		Language:    stream.Language,
		Title:       stream.Title,
		IsDefault:   stream.IsDefault,
		IsForced:    stream.IsForced,
		IsExternal:  true,
		BlobKey:     stream.BlobKey,
	})
	encoded, err := pg.EncodeAssetStreams(existing)
	if err != nil {
		return MediaStream{}, fmt.Errorf("curator: encode external subtitle stream: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET streams = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return MediaStream{}, fmt.Errorf("curator: insert external subtitle stream: %w", err)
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
