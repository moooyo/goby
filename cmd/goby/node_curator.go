package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
)

type pgMediaCurator struct {
	pool     *pgxpool.Pool
	blobs    blob.Store
	catalog  *catalog.Service
	eventBus bus.Bus
}

func newPGMediaCurator(pool *pgxpool.Pool, blobs blob.Store, cat *catalog.Service, evBus bus.Bus) *pgMediaCurator {
	if pool == nil {
		return nil
	}
	return &pgMediaCurator{
		pool:     pool,
		blobs:    blobs,
		catalog:  cat,
		eventBus: evBus,
	}
}

func (c *pgMediaCurator) notifyItemUpdated(ctx context.Context, itemID, libraryID int64, reason string) {
	if c.catalog != nil {
		c.catalog.InvalidateDetail(itemID)
	}
	if c.eventBus != nil {
		_ = c.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
			"library_id": libraryID,
			"item_id":    itemID,
			"item_ids":   []int64{itemID},
			"reason":     reason,
		})
	}
}

func (c *pgMediaCurator) UpsertManualMarker(
	ctx context.Context,
	itemID, libraryID, assetID int64,
	marker catalog.MediaMarker,
) (catalog.MediaMarker, error) {
	if c == nil || c.pool == nil {
		return catalog.MediaMarker{}, errors.New("curator: database pool unavailable")
	}
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return catalog.MediaMarker{}, fmt.Errorf("curator: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		DELETE FROM media_markers
		WHERE asset_id = $1 AND kind = $2
	`, assetID, marker.Kind); err != nil {
		return catalog.MediaMarker{}, fmt.Errorf("curator: replace prior marker: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
		VALUES ($1, $2, $3, $4, $5, 'manual')
	`, assetID, marker.Kind, marker.StartMS, marker.EndMS, marker.Title); err != nil {
		return catalog.MediaMarker{}, fmt.Errorf("curator: insert manual marker: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return catalog.MediaMarker{}, fmt.Errorf("curator: commit marker: %w", err)
	}

	marker.AssetID = assetID
	marker.Source = "manual"
	c.notifyItemUpdated(ctx, itemID, libraryID, "manual_marker")
	return marker, nil
}

func (c *pgMediaCurator) DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error {
	if c == nil || c.pool == nil {
		return errors.New("curator: database pool unavailable")
	}
	if _, err := c.pool.Exec(ctx, `
		DELETE FROM media_markers
		WHERE asset_id = $1 AND kind = $2
	`, assetID, kind); err != nil {
		return fmt.Errorf("curator: delete marker: %w", err)
	}
	c.notifyItemUpdated(ctx, itemID, libraryID, "delete_marker")
	return nil
}

func (c *pgMediaCurator) AddExternalSubtitle(
	ctx context.Context,
	itemID, libraryID, assetID int64,
	upload apiv1.ExternalSubtitleUpload,
) (catalog.MediaStream, error) {
	if c == nil || c.pool == nil || c.blobs == nil {
		return catalog.MediaStream{}, errors.New("curator: storage unavailable")
	}
	blobKey, _, err := c.blobs.Put(ctx, bytes.NewReader(upload.Data))
	if err != nil {
		return catalog.MediaStream{}, fmt.Errorf("curator: store subtitle blob: %w", err)
	}

	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return catalog.MediaStream{}, fmt.Errorf("curator: begin subtitle tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var nextIndex int32
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(stream_index), -1) + 1
		FROM media_streams
		WHERE asset_id = $1
	`, assetID).Scan(&nextIndex); err != nil {
		return catalog.MediaStream{}, fmt.Errorf("curator: allocate stream_index: %w", err)
	}

	if upload.IsDefault {
		if _, err := tx.Exec(ctx, `
			UPDATE media_streams
			SET is_default = FALSE
			WHERE asset_id = $1 AND kind = 'subtitle'
		`, assetID); err != nil {
			return catalog.MediaStream{}, fmt.Errorf("curator: clear default subtitle: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO media_streams (
			asset_id, stream_index, kind, codec, language, title,
			is_default, is_forced, is_external, blob_key
		)
		VALUES ($1, $2, 'subtitle', $3, $4, $5, $6, $7, TRUE, $8)
	`, assetID, nextIndex, upload.Codec, upload.Language, upload.Title, upload.IsDefault, upload.IsForced, blobKey); err != nil {
		return catalog.MediaStream{}, fmt.Errorf("curator: insert external subtitle stream: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return catalog.MediaStream{}, fmt.Errorf("curator: commit external subtitle: %w", err)
	}

	c.notifyItemUpdated(ctx, itemID, libraryID, "upload_subtitle")
	return catalog.MediaStream{
		AssetID:     assetID,
		StreamIndex: nextIndex,
		Kind:        "subtitle",
		Codec:       upload.Codec,
		Language:    upload.Language,
		Title:       upload.Title,
		IsDefault:   upload.IsDefault,
		IsForced:    upload.IsForced,
		IsExternal:  true,
		BlobKey:     blobKey,
	}, nil
}
