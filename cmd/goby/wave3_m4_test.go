package main

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/jobs/handlers"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

type trackingAssetResolver struct {
	mu           sync.Mutex
	meta         mediaplane.AssetMeta
	backend      storage.Backend
	invalidated  atomic.Int32
	lastInvAsset atomic.Int64
}

func (r *trackingAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if assetID != r.meta.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func (r *trackingAssetResolver) InvalidateAsset(assetID int64) {
	r.lastInvAsset.Store(assetID)
	r.invalidated.Add(1)
}
func (r *trackingAssetResolver) InvalidateLibrary(int64) {}
func (r *trackingAssetResolver) InvalidateAll()          {}

func TestInvalidateAssetAndItemsEmitsAssetOnlyDelta(t *testing.T) {
	ctx := context.Background()
	resolverA := &trackingAssetResolver{
		meta: mediaplane.AssetMeta{
			AssetID:       777,
			LibraryID:     5,
			RelPath:       "movie.mp4",
			Container:     "mp4",
			MediaRevision: 1,
		},
	}

	nodeA, err := NewNode(Config{
		NodeID:       "node-idx-a",
		TicketSecret: "0123456789abcdef0123456789abcdef-idx-broadcast",
		ListenAddr:   "",
		EnableEmby:   false,
	}, Dependencies{
		Blobs:         blob.NewMemoryStore(),
		JobQueue:      jobs.NewPGQueue(pgtest.Open(t)),
		AssetResolver: resolverA,
	})
	if err != nil {
		t.Fatalf("NewNode A: %v", err)
	}
	defer func() { _ = nodeA.Close(ctx) }()

	// Verify handlers.InvalidateAssetAndItems invalidates AssetResolver and emits a typed AssetOnly CatalogDelta.
	var gotDeltas []catalog.CatalogDelta
	handlers.InvalidateAssetAndItems(
		ctx,
		resolverA,
		nodeA.Catalog(),
		catalog.CatalogNotifierFunc(func(_ context.Context, d catalog.CatalogDelta) {
			gotDeltas = append(gotDeltas, d)
		}),
		777,
		5,
		0,
		"probe_media",
	)
	if resolverA.invalidated.Load() != 1 || resolverA.lastInvAsset.Load() != 777 {
		t.Fatalf("assetResolver invalidation count=%d asset=%d, want 1 and 777",
			resolverA.invalidated.Load(), resolverA.lastInvAsset.Load())
	}
	if len(gotDeltas) != 1 || !gotDeltas[0].AssetOnly || !slices.Contains(gotDeltas[0].AssetIDs, int64(777)) {
		t.Fatalf("expected asset-only CatalogDelta for asset 777, got %+v", gotDeltas)
	}
}
