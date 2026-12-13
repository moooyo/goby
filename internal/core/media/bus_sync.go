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
	OutboxDriven  bool
	OnProjected   func(catalog.CatalogProjectionBatch)
	EpochResets   *atomic.Int64
	OnEpochReset  func(ctx context.Context) error
	Logger        *slog.Logger
}

// ApplyCatalogProjection applies one committed search_outbox projection batch
// strictly AFTER Tantivy has committed, invalidating DetailCache, AssetCache,
// user playstate overlays, and CQRS library/item shards before notifying local
// WebSocket hubs (skipped on initial cold-start / full-reset catch-ups).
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

		for _, id := range lib.UpsertedItemIDs {
			if id > 0 {
				cfg.Catalog.InvalidateDetail(id)
			}
		}
		for _, id := range lib.DeletedItemIDs {
			if id > 0 {
				cfg.Catalog.InvalidateDetail(id)
			}
		}
		for _, id := range lib.InvalidatedItems {
			if id > 0 {
				cfg.Catalog.InvalidateDetail(id)
			}
		}

		if assetInv != nil && len(lib.AssetIDs) == 0 {
			if lib.LibraryID > 0 {
				assetInv.InvalidateLibrary(lib.LibraryID)
			} else if !lib.AssetOnly {
				assetInv.InvalidateAll()
			}
		}

		if lib.AssetOnly {
			continue
		}

		if lib.LibraryID > 0 {
			if !lib.Reindexed && !lib.LibraryOnly {
				targetIDs := mergeUniquePositiveIDs(lib.UpsertedItemIDs, lib.DeletedItemIDs)
				if len(targetIDs) > 0 {
					if err := cfg.Catalog.RefreshItems(ctx, lib.LibraryID, targetIDs); err != nil && !errors.Is(err, catalog.ErrNotFound) {
						logger.Warn("catalog incremental refresh failed", "node_id", cfg.NodeID, "library_id", lib.LibraryID, "err", err)
					}
					continue
				}
			}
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

	if !batch.InitialCatchUp && cfg.OnProjected != nil {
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

// SubscribeCatalogSync subscribes to bus.TopicEpochReset (and, when not driven
// by PostgreSQL's search_outbox projector, ephemeral bus.TopicCatalogWakeup)
// and returns an unsubscribe function that detaches all subscriptions.
func SubscribeCatalogSync(cfg CatalogSyncConfig) func() {
	if cfg.EventBus == nil || cfg.Catalog == nil {
		return func() {}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	assetInv, _ := cfg.AssetResolver.(AssetCacheInvalidator)

	unsubWakeup := func() {}
	if !cfg.OutboxDriven {
		unsubWakeup = cfg.EventBus.Subscribe(bus.TopicCatalogWakeup, func(evCtx context.Context, ev bus.Event) {
			var payload struct {
				LibraryID       int64   `json:"library_id"`
				Deleted         bool    `json:"deleted"`
				ItemID          int64   `json:"item_id"`
				ItemIDs         []int64 `json:"item_ids"`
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
			assetIDs := mergeUniquePositiveIDs(payload.AssetIDs, []int64{payload.AssetID})

			libDelta := catalog.LibraryProjectionDelta{
				LibraryID: payload.LibraryID,
				Deleted:   payload.Deleted,
				AssetIDs:  assetIDs,
				AssetOnly: payload.AssetOnly,
			}
			if payload.AssetOnly {
				libDelta.InvalidatedItems = itemIDs
			} else if len(itemIDs) > 0 {
				libDelta.UpsertedItemIDs = itemIDs
			} else if payload.LibraryID > 0 && !payload.Deleted {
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
	}

	unsubEpoch := cfg.EventBus.Subscribe(bus.TopicEpochReset, func(evCtx context.Context, ev bus.Event) {
		if cfg.EpochResets != nil {
			cfg.EpochResets.Add(1)
		}
		logger.Warn("event bus epoch reset received; reloading full catalog snapshot and security key rings",
			"node_id", cfg.NodeID,
			"payload", string(ev.Payload),
		)
		cfg.Catalog.Index().InvalidateAllUsers()
		if assetInv != nil {
			assetInv.InvalidateAll()
		}
		if err := cfg.Catalog.RefreshAll(evCtx); err != nil {
			logger.Warn("catalog epoch-reset full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
		if cfg.OnEpochReset != nil {
			if err := cfg.OnEpochReset(evCtx); err != nil {
				logger.Warn("security key ring epoch-reset reload failed", "node_id", cfg.NodeID, "err", err)
			}
		}
	})

	return func() {
		unsubWakeup()
		unsubEpoch()
	}
}
