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

// CatalogSyncConfig configures event-bus subscriptions that keep the local
// CQRS catalog index and asset metadata cache synchronized across homogeneous nodes.
type CatalogSyncConfig struct {
	NodeID        string
	EventBus      bus.Bus
	Catalog       *catalog.Service
	AssetResolver AssetResolver
	EpochResets   *atomic.Int64
	OnEpochReset  func(ctx context.Context) error
	Logger        *slog.Logger
}

// SubscribeCatalogSync subscribes to bus.TopicCatalogDelta and bus.TopicEpochReset
// and returns an unsubscribe function that detaches both subscriptions.
func SubscribeCatalogSync(cfg CatalogSyncConfig) func() {
	if cfg.EventBus == nil || cfg.Catalog == nil {
		return func() {}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	assetInv, _ := cfg.AssetResolver.(AssetCacheInvalidator)

	unsubDelta := cfg.EventBus.Subscribe(bus.TopicCatalogDelta, func(evCtx context.Context, ev bus.Event) {
		var payload struct {
			LibraryID       int64   `json:"library_id"`
			Deleted         bool    `json:"deleted"`
			ItemID          int64   `json:"item_id"`
			ItemIDs         []int64 `json:"item_ids"`
			AssetID         int64   `json:"asset_id"`
			AssetOnly       bool    `json:"asset_only"`
			AffectedUserIDs []int64 `json:"affected_user_ids"`
			InvalidateUsers bool    `json:"invalidate_users"`
		}
		if len(ev.Payload) > 0 {
			_ = json.Unmarshal(ev.Payload, &payload)
		}
		if payload.InvalidateUsers {
			cfg.Catalog.Index().InvalidateAllUsers()
		} else {
			for _, uid := range payload.AffectedUserIDs {
				if uid > 0 {
					cfg.Catalog.Index().InvalidateUser(uid)
				}
			}
		}
		if payload.Deleted && payload.LibraryID > 0 {
			if assetInv != nil {
				assetInv.InvalidateLibrary(payload.LibraryID)
			}
			cfg.Catalog.RemoveLibrary(payload.LibraryID)
			return
		}
		if payload.ItemID > 0 {
			cfg.Catalog.InvalidateDetail(payload.ItemID)
		}
		for _, id := range payload.ItemIDs {
			if id > 0 {
				cfg.Catalog.InvalidateDetail(id)
			}
		}
		if assetInv != nil {
			if payload.AssetID > 0 {
				assetInv.InvalidateAsset(payload.AssetID)
			} else if payload.LibraryID > 0 {
				assetInv.InvalidateLibrary(payload.LibraryID)
			} else {
				assetInv.InvalidateAll()
			}
		}
		if payload.AssetOnly {
			return
		}
		if payload.LibraryID > 0 {
			targetIDs := payload.ItemIDs
			if len(targetIDs) == 0 && payload.ItemID > 0 {
				targetIDs = []int64{payload.ItemID}
			}
			if len(targetIDs) > 0 {
				if err := cfg.Catalog.RefreshItems(evCtx, payload.LibraryID, targetIDs); err != nil && !errors.Is(err, catalog.ErrNotFound) {
					logger.Warn("catalog incremental refresh failed", "node_id", cfg.NodeID, "library_id", payload.LibraryID, "err", err)
				}
				return
			}
			if err := cfg.Catalog.RefreshLibrary(evCtx, payload.LibraryID); err != nil {
				if errors.Is(err, catalog.ErrNotFound) {
					cfg.Catalog.RemoveLibrary(payload.LibraryID)
				} else {
					logger.Warn("catalog delta refresh failed", "node_id", cfg.NodeID, "library_id", payload.LibraryID, "err", err)
				}
			}
			return
		}
		if err := cfg.Catalog.RefreshAll(evCtx); err != nil {
			logger.Warn("catalog full refresh failed", "node_id", cfg.NodeID, "err", err)
		}
	})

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
		unsubDelta()
		unsubEpoch()
	}
}
