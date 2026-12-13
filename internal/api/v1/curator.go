package apiv1

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
)

// CuratorStore abstracts persistence for admin-only manual marker calibrations
// and external subtitle streams. Satisfied by *catalog.PGRepository.
type CuratorStore interface {
	UpsertManualMarker(ctx context.Context, assetID int64, marker catalog.MediaMarker) (catalog.MediaMarker, error)
	DeleteMarker(ctx context.Context, assetID int64, kind string) error
	AddExternalSubtitleStream(ctx context.Context, assetID int64, stream catalog.MediaStream) (catalog.MediaStream, error)
}

type mediaCurator struct {
	store    CuratorStore
	blobs    blob.Store
	catalog  *catalog.Service
	eventBus bus.Bus
}

var _ MediaCurator = (*mediaCurator)(nil)

// NewMediaCurator constructs a MediaCurator backed by store and blobs,
// invalidating item detail caches and publishing catalog-delta events on change.
// Returns nil when store is nil.
func NewMediaCurator(store CuratorStore, blobs blob.Store, cat *catalog.Service, evBus bus.Bus) MediaCurator {
	if store == nil {
		return nil
	}
	return &mediaCurator{
		store:    store,
		blobs:    blobs,
		catalog:  cat,
		eventBus: evBus,
	}
}

func (c *mediaCurator) notifyItemUpdated(ctx context.Context, itemID, libraryID int64, reason string) {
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

func (c *mediaCurator) UpsertManualMarker(
	ctx context.Context,
	itemID, libraryID, assetID int64,
	marker catalog.MediaMarker,
) (catalog.MediaMarker, error) {
	if c == nil || c.store == nil {
		return catalog.MediaMarker{}, errors.New("curator: store unavailable")
	}
	saved, err := c.store.UpsertManualMarker(ctx, assetID, marker)
	if err != nil {
		return catalog.MediaMarker{}, err
	}
	c.notifyItemUpdated(ctx, itemID, libraryID, "manual_marker")
	return saved, nil
}

func (c *mediaCurator) DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error {
	if c == nil || c.store == nil {
		return errors.New("curator: store unavailable")
	}
	if err := c.store.DeleteMarker(ctx, assetID, kind); err != nil {
		return err
	}
	c.notifyItemUpdated(ctx, itemID, libraryID, "delete_marker")
	return nil
}

func (c *mediaCurator) AddExternalSubtitle(
	ctx context.Context,
	itemID, libraryID, assetID int64,
	upload ExternalSubtitleUpload,
) (catalog.MediaStream, error) {
	if c == nil || c.store == nil || c.blobs == nil {
		return catalog.MediaStream{}, errors.New("curator: storage unavailable")
	}
	blobKey, _, err := c.blobs.Put(ctx, bytes.NewReader(upload.Data))
	if err != nil {
		return catalog.MediaStream{}, fmt.Errorf("curator: store subtitle blob: %w", err)
	}
	stream, err := c.store.AddExternalSubtitleStream(ctx, assetID, catalog.MediaStream{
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
