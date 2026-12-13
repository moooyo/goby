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
	saved, err := catalog.NewPGRepository(c.pool).UpsertManualMarker(ctx, assetID, marker)
	if err != nil {
		return catalog.MediaMarker{}, err
	}
	c.notifyItemUpdated(ctx, itemID, libraryID, "manual_marker")
	return saved, nil
}

func (c *pgMediaCurator) DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error {
	if c == nil || c.pool == nil {
		return errors.New("curator: database pool unavailable")
	}
	if err := catalog.NewPGRepository(c.pool).DeleteMarker(ctx, assetID, kind); err != nil {
		return err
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
	stream, err := catalog.NewPGRepository(c.pool).AddExternalSubtitleStream(ctx, assetID, catalog.MediaStream{
		Codec:     upload.Codec,
		Language:  upload.Language,
		Title:     upload.Title,
		IsDefault: upload.IsDefault,
		IsForced:  upload.IsForced,
		BlobKey:   blobKey,
	})
	if err != nil {
		return catalog.MediaStream{}, err
	}
	c.notifyItemUpdated(ctx, itemID, libraryID, "upload_subtitle")
	return stream, nil
}
