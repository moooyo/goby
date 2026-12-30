package media

import (
	"context"
	"errors"
	"io"
	"log/slog"

	"github.com/moooyo/goby/internal/core/catalog"
)

// AssetCacheInvalidator clears cached asset metadata entries upon catalog updates.
type AssetCacheInvalidator interface {
	InvalidateAsset(assetID int64)
	InvalidateLibrary(libraryID int64)
	InvalidateAll()
}

// CatalogSyncConfig configures local in-process catalog and asset cache projection.
type CatalogSyncConfig struct {
	NodeID        string
	Catalog       *catalog.Service
	AssetResolver AssetResolver
	OnProjected   func(catalog.CatalogProjectionBatch)
	OnSearchDelta func(catalog.CatalogDelta)
	Logger        *slog.Logger
}

// CatalogProjector implements catalog.CatalogNotifier by projecting committed
// catalog and asset mutations directly into local caches, SSE notifications,
// and the in-process SearchSyncer without JSON serialization.
type CatalogProjector struct {
	cfg CatalogSyncConfig
}

var _ catalog.CatalogNotifier = (*CatalogProjector)(nil)

// NewCatalogProjector constructs a CatalogProjector from cfg.
func NewCatalogProjector(cfg CatalogSyncConfig) *CatalogProjector {
	return &CatalogProjector{cfg: cfg}
}

// NotifyCatalogChanged projects delta into local catalog/asset caches, notifies
// SSE listeners, and forwards non-asset-only mutations to the search syncer hook.
func (p *CatalogProjector) NotifyCatalogChanged(ctx context.Context, delta catalog.CatalogDelta) {
	if p == nil {
		return
	}
	if p.cfg.Catalog != nil {
		batch := ProjectionBatchFromDelta(delta)
		ApplyCatalogProjection(ctx, p.cfg, batch)
	}
	if !delta.AssetOnly && p.cfg.OnSearchDelta != nil {
		p.cfg.OnSearchDelta(delta)
	}
}

// ProjectionBatchFromDelta builds a typed CatalogProjectionBatch directly from delta.
func ProjectionBatchFromDelta(delta catalog.CatalogDelta) catalog.CatalogProjectionBatch {
	itemIDs := mergeUniquePositiveIDs(delta.ItemIDs, nil)
	deletedItemIDs := mergeUniquePositiveIDs(delta.DeletedItemIDs, nil)
	assetIDs := mergeUniquePositiveIDs(delta.AssetIDs, nil)

	libDelta := catalog.LibraryProjectionDelta{
		LibraryID:      delta.LibraryID,
		Deleted:        delta.Deleted,
		Reindexed:      delta.Reindexed,
		DeletedItemIDs: deletedItemIDs,
		AssetIDs:       assetIDs,
		AssetOnly:      delta.AssetOnly,
		Upserted:       delta.Upserted,
		MarkedMissing:  delta.MarkedMissing,
	}
	if delta.AssetOnly {
		libDelta.InvalidatedItems = itemIDs
	} else if len(itemIDs) > 0 {
		libDelta.UpsertedItemIDs = itemIDs
	} else if delta.LibraryID > 0 && !delta.Deleted && !delta.Reindexed && len(deletedItemIDs) == 0 {
		libDelta.LibraryOnly = true
	}

	return catalog.CatalogProjectionBatch{
		InvalidateAllUsers: delta.InvalidateUsers,
		AssetIDs:           assetIDs,
		AffectedUserIDs:    delta.AffectedUserIDs,
		Reason:             delta.Reason,
		Libraries:          []catalog.LibraryProjectionDelta{libDelta},
	}
}

// ApplyCatalogProjection invalidates caches for committed database changes and
// notifies SSE clients via cfg.OnProjected.
func ApplyCatalogProjection(ctx context.Context, cfg CatalogSyncConfig, batch catalog.CatalogProjectionBatch) {
	if cfg.Catalog == nil || batch.IsEmpty() {
		return
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	assetInv, _ := cfg.AssetResolver.(AssetCacheInvalidator)

	if batch.InvalidateAllUsers || batch.FullReset {
		cfg.Catalog.InvalidateAllUsers()
	} else {
		for _, uid := range batch.AffectedUserIDs {
			if uid > 0 {
				cfg.Catalog.InvalidateUser(uid)
			}
		}
	}

	if batch.FullReset {
		if assetInv != nil {
			assetInv.InvalidateAll()
		}
		if err := cfg.Catalog.RefreshAll(ctx); err != nil {
			logger.Warn("catalog projector full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
		return
	}

	if assetInv != nil {
		for _, aid := range batch.AssetIDs {
			if aid > 0 {
				assetInv.InvalidateAsset(aid)
			}
		}
	}

	for _, lib := range batch.Libraries {
		if lib.Deleted && lib.LibraryID > 0 {
			if assetInv != nil {
				assetInv.InvalidateLibrary(lib.LibraryID)
			}
			cfg.Catalog.RemoveLibrary(lib.LibraryID)
			continue
		}

		if assetInv != nil && len(lib.AssetIDs) == 0 && !isMetadataOnlyItemDelta(batch.Reason, lib) {
			if lib.LibraryID > 0 {
				assetInv.InvalidateLibrary(lib.LibraryID)
			} else if !lib.AssetOnly {
				assetInv.InvalidateAll()
			}
		}

		if lib.AssetOnly {
			if len(lib.InvalidatedItems) > 0 {
				cfg.Catalog.RefreshAssetItems(lib.LibraryID, lib.InvalidatedItems)
			}
			if len(lib.UpsertedItemIDs) > 0 {
				cfg.Catalog.RefreshAssetItems(lib.LibraryID, lib.UpsertedItemIDs)
			}
			if len(lib.DeletedItemIDs) > 0 {
				cfg.Catalog.RefreshAssetItems(lib.LibraryID, lib.DeletedItemIDs)
			}
			continue
		}

		// Item changes are scoped to their library. A missing scope still
		// advances the global generation. Do not first invalidate every home
		// once per item, then repeat the same detail evictions in RefreshItems.
		hasTargets := len(lib.UpsertedItemIDs)+len(lib.DeletedItemIDs)+len(lib.InvalidatedItems) > 0
		if hasTargets && lib.LibraryID > 0 && !lib.Reindexed && !lib.LibraryOnly {
			if err := cfg.Catalog.RefreshItems(ctx, lib.LibraryID, lib.UpsertedItemIDs, lib.DeletedItemIDs, lib.InvalidatedItems); err != nil {
				logger.Warn("catalog incremental refresh failed", "node_id", cfg.NodeID, "library_id", lib.LibraryID, "err", err)
			}
			continue
		}
		if lib.LibraryID > 0 {
			if err := cfg.Catalog.RefreshLibrary(ctx, lib.LibraryID); err != nil {
				if errors.Is(err, catalog.ErrNotFound) {
					cfg.Catalog.RemoveLibrary(lib.LibraryID)
				} else {
					logger.Warn("catalog delta refresh failed", "node_id", cfg.NodeID, "library_id", lib.LibraryID, "err", err)
				}
			}
			continue
		}

		if err := cfg.Catalog.RefreshAll(ctx); err != nil {
			logger.Warn("catalog full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
	}

	if !batch.CacheOnly && !batch.InitialCatchUp && cfg.OnProjected != nil {
		cfg.OnProjected(batch)
	}
}

// isMetadataOnlyItemDelta reports whether lib describes a single-item or
// item-scoped metadata/curation mutation that never modifies fields cached by
// PGAssetResolver (media_assets paths, streams, attachments, or storage_uri).
// Scans, relocations, missing-asset sweeps, library-wide updates, merges/splits,
// and subtitle uploads return false so PGAssetResolver still invalidates.
func isMetadataOnlyItemDelta(reason string, lib catalog.LibraryProjectionDelta) bool {
	if lib.Deleted || lib.Reindexed || lib.LibraryOnly || lib.MarkedMissing > 0 {
		return false
	}
	if len(lib.DeletedItemIDs) > 0 {
		return false
	}
	if lib.AssetOnly {
		// Marker calibrations only touch media_assets.markers, which PGAssetResolver does not cache.
		return reason == "manual_marker" || reason == "delete_marker"
	}
	if len(lib.UpsertedItemIDs) == 0 {
		return false
	}
	switch reason {
	case "scrape", "metadata_scrape", "metadata_edit", "reidentify", "import",
		"sidecar", "manual_update", "unlock", "artwork_upload", "artwork_delete", "auto_poster", "edition", "stage_previews":
		return true
	default:
		return false
	}
}

func mergeUniquePositiveIDs(a, b []int64) []int64 {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(a)+len(b))
	out := make([]int64, 0, len(a)+len(b))
	for _, id := range a {
		if id > 0 {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	for _, id := range b {
		if id > 0 {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	return out
}
