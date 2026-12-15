package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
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

func TestBuildMediaIndexInvalidatesAssetCacheAndEmitsAssetOnlyDelta(t *testing.T) {
	ctx := context.Background()
	mediaDir := t.TempDir()
	mp4Bytes := buildSyntheticAVMP4()
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mp4"), mp4Bytes, 0o644); err != nil {
		t.Fatalf("write movie.mp4: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	blobStore := blob.NewMemoryStore()
	jobQ := jobs.NewPGQueue(pgtest.Open(t))

	meta := mediaplane.AssetMeta{
		AssetID:       777,
		LibraryID:     5,
		RelPath:       "movie.mp4",
		FileSize:      int64(len(mp4Bytes)),
		MtimeNS:       123456,
		Container:     "mp4",
		MediaRevision: 1,
	}
	resolverA := &trackingAssetResolver{meta: meta, backend: backend}

	nodeA, err := NewNode(Config{
		NodeID:       "node-idx-a",
		TicketSecret: "0123456789abcdef0123456789abcdef-idx-broadcast",
		ListenAddr:   "",
		EnableEmby:   false,
	}, Dependencies{
		Blobs:             blobStore,
		JobQueue:          jobQ,
		AssetResolver:     resolverA,
		MediaIndexBuilder: testGoMediaIndexBuilder{},
		JobsConfig: jobs.RunnerConfig{
			Concurrency:      1,
			LeaseDuration:    5 * time.Second,
			FallbackInterval: 10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode A: %v", err)
	}
	defer func() { _ = nodeA.Close(ctx) }()

	if err := nodeA.Start(ctx); err != nil {
		t.Fatalf("nodeA.Start: %v", err)
	}

	if _, _, err := nodeA.Jobs().Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindBuildMediaIndex,
		ResourceKey: "asset:777",
		Payload: ingest.BuildMediaIndexPayload{
			LibraryID:     5,
			AssetID:       777,
			RelPath:       "movie.mp4",
			MediaRevision: 1,
		},
	}); err != nil {
		t.Fatalf("Enqueue build_media_index: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for resolverA.invalidated.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if resolverA.invalidated.Load() == 0 || resolverA.lastInvAsset.Load() != 777 {
		t.Fatalf("node A assetResolver was not invalidated on build_media_index: count=%d asset=%d",
			resolverA.invalidated.Load(), resolverA.lastInvAsset.Load())
	}

	// Verify handlers.InvalidateAssetAndItems emits a typed AssetOnly CatalogDelta.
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
		"build_media_index",
	)
	if len(gotDeltas) != 1 || !gotDeltas[0].AssetOnly || !slices.Contains(gotDeltas[0].AssetIDs, int64(777)) {
		t.Fatalf("expected asset-only CatalogDelta for asset 777, got %+v", gotDeltas)
	}
}
