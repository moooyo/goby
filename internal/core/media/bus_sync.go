package media

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/platform/bus"
)

// AssetCacheInvalidator clears cached asset metadata entries upon catalog updates.
type AssetCacheInvalidator interface {
	InvalidateAsset(assetID int64)
	InvalidateLibrary(libraryID int64)
	InvalidateAll()
}

// CatalogSyncConfig configures local catalog/asset cache projection and
// epoch-reset reconciliation across homogeneous nodes.
type CatalogSyncConfig struct {
	NodeID        string
	EventBus      bus.Bus
	Catalog       *catalog.Service
	AssetResolver AssetResolver
	OnProjected   func(catalog.CatalogProjectionBatch)
	EpochResets   *atomic.Int64
	OnEpochReset  func(ctx context.Context) error
	Logger        *slog.Logger
}

// ApplyCatalogProjection invalidates caches for committed database changes.
// Only the search-visible consumer notifies clients after Tantivy commits.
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
		cfg.Catalog.Index().InvalidateAllUsers()
	} else {
		for _, uid := range batch.AffectedUserIDs {
			if uid > 0 {
				cfg.Catalog.Index().InvalidateUser(uid)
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

		if assetInv != nil && len(lib.AssetIDs) == 0 {
			if lib.LibraryID > 0 {
				assetInv.InvalidateLibrary(lib.LibraryID)
			} else if !lib.AssetOnly {
				assetInv.InvalidateAll()
			}
		}

		// Item changes are scoped to their library. A missing scope still
		// advances the global generation. Do not first invalidate every home
		// once per item, then repeat the same detail evictions in RefreshItems.
		hasTargets := len(lib.UpsertedItemIDs)+len(lib.DeletedItemIDs)+len(lib.InvalidatedItems) > 0
		if hasTargets && (lib.LibraryID > 0 || lib.AssetOnly) && !lib.Reindexed && !lib.LibraryOnly {
			if err := cfg.Catalog.RefreshItems(ctx, lib.LibraryID, lib.UpsertedItemIDs, lib.DeletedItemIDs, lib.InvalidatedItems); err != nil {
				logger.Warn("catalog incremental refresh failed", "node_id", cfg.NodeID, "library_id", lib.LibraryID, "err", err)
			}
			continue
		}
		if lib.AssetOnly {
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

// SubscribeCatalogSync subscribes to in-process bus.TopicCatalogWakeup to
// invalidate local catalog/detail/home/asset caches and notify SSE clients.
func SubscribeCatalogSync(cfg CatalogSyncConfig) func() {
	if cfg.EventBus == nil || cfg.Catalog == nil {
		return func() {}
	}

	unsubWakeup := cfg.EventBus.Subscribe(bus.TopicCatalogWakeup, func(evCtx context.Context, ev bus.Event) {
		var payload struct {
			LibraryID       int64   `json:"library_id"`
			Deleted         bool    `json:"deleted"`
			Reindexed       bool    `json:"reindexed"`
			ItemID          int64   `json:"item_id"`
			ItemIDs         []int64 `json:"item_ids"`
			DeletedItemIDs  []int64 `json:"deleted_item_ids"`
			AssetID         int64   `json:"asset_id"`
			AssetIDs        []int64 `json:"asset_ids"`
			AssetOnly       bool    `json:"asset_only"`
			AffectedUserIDs []int64 `json:"affected_user_ids"`
			InvalidateUsers bool    `json:"invalidate_users"`
			Reason          string  `json:"reason"`
		}
		if len(ev.Payload) > 0 {
			_ = json.Unmarshal(ev.Payload, &payload)
		}
		itemIDs := mergeUniquePositiveIDs(payload.ItemIDs, []int64{payload.ItemID})
		deletedItemIDs := mergeUniquePositiveIDs(payload.DeletedItemIDs, nil)
		assetIDs := mergeUniquePositiveIDs(payload.AssetIDs, []int64{payload.AssetID})

		libDelta := catalog.LibraryProjectionDelta{
			LibraryID:      payload.LibraryID,
			Deleted:        payload.Deleted,
			Reindexed:      payload.Reindexed,
			DeletedItemIDs: deletedItemIDs,
			AssetIDs:       assetIDs,
			AssetOnly:      payload.AssetOnly,
		}
		if payload.AssetOnly {
			libDelta.InvalidatedItems = itemIDs
		} else if len(itemIDs) > 0 {
			libDelta.UpsertedItemIDs = itemIDs
		} else if payload.LibraryID > 0 && !payload.Deleted && !payload.Reindexed && len(deletedItemIDs) == 0 {
			libDelta.LibraryOnly = true
		}

		batch := catalog.CatalogProjectionBatch{
			InvalidateAllUsers: payload.InvalidateUsers,
			AssetIDs:           assetIDs,
			AffectedUserIDs:    payload.AffectedUserIDs,
			Reason:             payload.Reason,
			Libraries:          []catalog.LibraryProjectionDelta{libDelta},
		}
		ApplyCatalogProjection(evCtx, cfg, batch)
	})

	return func() {
		unsubWakeup()
	}
}
