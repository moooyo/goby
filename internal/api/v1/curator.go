package apiv1

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/blob"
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
	notifier catalog.CatalogNotifier
}

var _ MediaCurator = (*mediaCurator)(nil)

// NewMediaCurator constructs a MediaCurator backed by store and blobs,
// invalidating item detail caches and notifying catalog listeners on change.
// Returns nil when store is nil.
func NewMediaCurator(store CuratorStore, blobs blob.Store, cat *catalog.Service, notifier catalog.CatalogNotifier) MediaCurator {
	if store == nil {
		return nil
	}
	return &mediaCurator{
		store:    store,
		blobs:    blobs,
		catalog:  cat,
		notifier: notifier,
	}
}

func (c *mediaCurator) notifyItemUpdated(ctx context.Context, itemID, libraryID, assetID int64, reason string) {
	if c.catalog != nil {
		c.catalog.RefreshAssetItems(libraryID, []int64{itemID})
	}
	if c.notifier != nil {
		delta := catalog.CatalogDelta{
			LibraryID: libraryID,
			ItemIDs:   []int64{itemID},
			AssetOnly: true,
			Reason:    reason,
		}
		if assetID > 0 {
			delta.AssetIDs = []int64{assetID}
		}
		c.notifier.NotifyCatalogChanged(ctx, delta)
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
	c.notifyItemUpdated(ctx, itemID, libraryID, 0, "manual_marker")
	return saved, nil
}

func (c *mediaCurator) DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error {
	if c == nil || c.store == nil {
		return errors.New("curator: store unavailable")
	}
	if err := c.store.DeleteMarker(ctx, assetID, kind); err != nil {
		return err
	}
	c.notifyItemUpdated(ctx, itemID, libraryID, 0, "delete_marker")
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
	c.notifyItemUpdated(ctx, itemID, libraryID, assetID, "upload_subtitle")
	return stream, nil
}
