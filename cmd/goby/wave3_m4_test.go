package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/cluster"
	"github.com/moooyo/goby/internal/platform/storage"
)

type fakeClusterLeaseStore struct {
	mu     sync.Mutex
	leases map[string]cluster.PeerLease
}

func newFakeClusterLeaseStore() *fakeClusterLeaseStore {
	return &fakeClusterLeaseStore{leases: make(map[string]cluster.PeerLease)}
}

func (s *fakeClusterLeaseStore) UpsertLease(_ context.Context, nodeID, internalURL string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	s.leases[nodeID] = cluster.PeerLease{
		NodeID:          nodeID,
		InternalURL:     cluster.NormalizePeerURL(internalURL),
		LastHeartbeatAt: now,
		LeaseUntil:      now.Add(ttl),
	}
	return nil
}

func (s *fakeClusterLeaseStore) ListActivePeers(_ context.Context) ([]cluster.PeerLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	out := make([]cluster.PeerLease, 0, len(s.leases))
	for _, l := range s.leases {
		if l.LeaseUntil.After(now) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (s *fakeClusterLeaseStore) DeleteLease(_ context.Context, nodeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, nodeID)
	return nil
}

func TestDynamicServerVideoCodecsReflectsLateWorkerRegistration(t *testing.T) {
	ctx := context.Background()
	evBus := bus.NewMemoryBus("codec-test")
	defer func() { _ = evBus.Close() }()

	workerRepo := compute.NewMemoryWorkerRepo()
	cfg := Config{
		NodeID:             "node-codecs",
		FFmpegBin:          "/nonexistent-ffmpeg-binary",
		TicketSecret:       "0123456789abcdef0123456789abcdef-codecs",
		WorkerSharedSecret: "0123456789abcdef0123456789abcdef-worker",
		ListenAddr:         "",
		EnableEmby:         false,
		EnablePlex:         false,
	}

	node, err := NewNode(cfg, Dependencies{
		Bus:        evBus,
		WorkerRepo: workerRepo,
		LocalHardware: &ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendSoftware,
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	// Startup with no local ffmpeg and no workers -> empty codec list (nil).
	if got := node.codecProvider.Codecs(); len(got) != 0 {
		t.Fatalf("initial dynamic codecs = %v, want empty", got)
	}

	// Register a GPU worker AFTER node startup (simulating goby-worker starting after goby).
	if err := node.workers.Heartbeat(ctx, compute.WorkerRecord{
		WorkerID:     "gpu-late-1",
		AdvertiseURL: "http://gpu-late-1:8098",
		EncodeSlots:  4,
		FreeSlots:    4,
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Encode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8},
				{Codec: "hevc", MaxBitDepth: 10},
				{Codec: "av1", MaxBitDepth: 10},
			},
		},
	}); err != nil {
		t.Fatalf("workers.Heartbeat: %v", err)
	}

	// Dynamic provider must reflect newly registered GPU worker codecs immediately without restart!
	want := []string{"h264", "hevc", "av1"}
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Equal(node.codecProvider.Codecs(), want) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := node.codecProvider.Codecs(); !slices.Equal(got, want) {
		t.Fatalf("dynamic codecs after late worker join = %v, want %v", got, want)
	}

	// Drain the GPU worker: dynamic provider must drop its codecs immediately.
	if err := node.workers.MarkDraining(ctx, "gpu-late-1", true); err != nil {
		t.Fatalf("MarkDraining: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for len(node.codecProvider.Codecs()) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := node.codecProvider.Codecs(); len(got) != 0 {
		t.Fatalf("dynamic codecs after worker drain = %v, want empty", got)
	}
}

func TestPGAssetResolverBoundedEvictionUnderRepeatedInvalidateInsert(t *testing.T) {
	r := newPGAssetResolver(nil, nil)

	// Pick IDs that hash into the same shard to stress one shard past assetCachePerShrd.
	targetShard := r.shard(1)
	var sameShardIDs []int64
	for id := int64(1); len(sameShardIDs) < assetCachePerShrd*4; id++ {
		if r.shard(id) == targetShard {
			sameShardIDs = append(sameShardIDs, id)
		}
	}

	// Repeatedly insert + invalidate individual assets and whole libraries.
	for round := 0; round < 5; round++ {
		for idx, id := range sameShardIDs {
			r.putCached(id, mediaplane.AssetMeta{
				AssetID:   id,
				LibraryID: int64(1 + (idx % 3)),
			}, nil)
			if idx%2 == 0 {
				r.InvalidateAsset(id)
			}
		}
		r.InvalidateLibrary(2)

		targetShard.mu.RLock()
		itemsLen := len(targetShard.items)
		orderLen := targetShard.order.Len()
		targetShard.mu.RUnlock()

		if itemsLen != orderLen {
			t.Fatalf("round %d: shard items (%d) != order.Len (%d) — eviction list leaked dead IDs", round, itemsLen, orderLen)
		}
		if itemsLen > assetCachePerShrd {
			t.Fatalf("round %d: shard items (%d) exceeded cap %d", round, itemsLen, assetCachePerShrd)
		}
	}

	// Fill shard past capacity without invalidating and verify strict cap enforcement.
	for _, id := range sameShardIDs {
		r.putCached(id, mediaplane.AssetMeta{AssetID: id, LibraryID: 9}, nil)
	}
	targetShard.mu.RLock()
	itemsLen := len(targetShard.items)
	orderLen := targetShard.order.Len()
	targetShard.mu.RUnlock()
	if itemsLen != assetCachePerShrd || orderLen != assetCachePerShrd {
		t.Fatalf("after saturation: items=%d order=%d, want %d/%d", itemsLen, orderLen, assetCachePerShrd, assetCachePerShrd)
	}

	r.InvalidateAll()
	targetShard.mu.RLock()
	if len(targetShard.items) != 0 || targetShard.order.Len() != 0 {
		targetShard.mu.RUnlock()
		t.Fatalf("InvalidateAll did not clear shard cleanly")
	}
	targetShard.mu.RUnlock()
}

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

func TestBuildMediaIndexBroadcastsCatalogDeltaToPeerAssetCache(t *testing.T) {
	ctx := context.Background()
	mediaDir := t.TempDir()
	mp4Bytes := buildSyntheticMP4(t)
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mp4"), mp4Bytes, 0o644); err != nil {
		t.Fatalf("write movie.mp4: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	sharedBus := bus.NewMemoryBus("cluster")
	defer func() { _ = sharedBus.Close() }()
	blobStore := blob.NewMemoryStore()
	jobQ := jobs.NewMemoryQueue()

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
	resolverB := &trackingAssetResolver{meta: meta, backend: backend}

	var deltaPayloads []map[string]any
	var deltaMu sync.Mutex
	unsub := sharedBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		var m map[string]any
		if json.Unmarshal(ev.Payload, &m) == nil {
			deltaMu.Lock()
			deltaPayloads = append(deltaPayloads, m)
			deltaMu.Unlock()
		}
	})
	defer unsub()

	baseCfg := Config{
		TicketSecret: "0123456789abcdef0123456789abcdef-idx-broadcast",
		ListenAddr:   "",
		EnableEmby:   false,
		EnablePlex:   false,
	}

	cfgA := baseCfg
	cfgA.NodeID = "node-idx-a"
	nodeA, err := NewNode(cfgA, Dependencies{
		Bus:           sharedBus,
		Blobs:         blobStore,
		JobQueue:      jobQ,
		AssetResolver: resolverA,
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

	cfgB := baseCfg
	cfgB.NodeID = "node-idx-b"
	nodeB, err := NewNode(cfgB, Dependencies{
		Bus:           sharedBus,
		Blobs:         blobStore,
		AssetResolver: resolverB,
	})
	if err != nil {
		t.Fatalf("NewNode B: %v", err)
	}
	defer func() { _ = nodeB.Close(ctx) }()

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
	for resolverB.invalidated.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if resolverB.invalidated.Load() == 0 || resolverB.lastInvAsset.Load() != 777 {
		t.Fatalf("peer node B assetResolver was not invalidated on build_media_index: count=%d asset=%d",
			resolverB.invalidated.Load(), resolverB.lastInvAsset.Load())
	}

	deltaMu.Lock()
	gotEvents := len(deltaPayloads)
	var sawAssetOnly bool
	for _, ev := range deltaPayloads {
		if v, ok := ev["asset_only"].(bool); ok && v {
			sawAssetOnly = true
		}
	}
	deltaMu.Unlock()
	if gotEvents == 0 || !sawAssetOnly {
		t.Fatalf("expected TopicCatalogDelta with asset_only=true, got %+v", deltaPayloads)
	}
}

func TestNodeDynamicClusterLeaseDiscoveryWithoutStaticPeerURLs(t *testing.T) {
	ctx := context.Background()
	leaseStore := newFakeClusterLeaseStore()

	baseCfg := Config{
		TicketSecret:       "0123456789abcdef0123456789abcdef-lease-ticket",
		WorkerSharedSecret: "0123456789abcdef0123456789abcdef-lease-worker",
		ListenAddr:         "",
		EnableEmby:         false,
		EnablePlex:         false,
		PeerURLs:           nil, // intentionally empty: pure dynamic discovery!
	}

	cfgA := baseCfg
	cfgA.NodeID = "replica-a"
	cfgA.InternalURL = "http://replica-a:8096"
	nodeA, err := NewNode(cfgA, Dependencies{ClusterLeaseStore: leaseStore})
	if err != nil {
		t.Fatalf("NewNode A: %v", err)
	}
	defer func() { _ = nodeA.Close(ctx) }()

	cfgB := baseCfg
	cfgB.NodeID = "replica-b"
	cfgB.InternalURL = "http://replica-b:8096"
	nodeB, err := NewNode(cfgB, Dependencies{ClusterLeaseStore: leaseStore})
	if err != nil {
		t.Fatalf("NewNode B: %v", err)
	}

	if err := nodeA.Start(ctx); err != nil {
		t.Fatalf("nodeA.Start: %v", err)
	}
	if err := nodeB.Start(ctx); err != nil {
		t.Fatalf("nodeB.Start: %v", err)
	}

	// Node B's Start SyncOnce must already see both replica-a and replica-b!
	wantBoth := []string{"http://replica-a:8096", "http://replica-b:8096"}
	if got := nodeB.ComputeRing().Peers(); !slices.Equal(got, wantBoth) {
		t.Fatalf("nodeB ring peers = %v, want %v", got, wantBoth)
	}
	if err := nodeA.leaseManager.SyncOnce(ctx); err != nil {
		t.Fatalf("nodeA SyncOnce: %v", err)
	}
	if got := nodeA.ComputeRing().Peers(); !slices.Equal(got, wantBoth) {
		t.Fatalf("nodeA ring peers = %v, want %v", got, wantBoth)
	}

	// Closing nodeB removes its lease row cleanly.
	if err := nodeB.Close(ctx); err != nil {
		t.Fatalf("nodeB.Close: %v", err)
	}
	if err := nodeA.leaseManager.SyncOnce(ctx); err != nil {
		t.Fatalf("nodeA SyncOnce after nodeB close: %v", err)
	}
	wantOnlyA := []string{"http://replica-a:8096"}
	if got := nodeA.ComputeRing().Peers(); !slices.Equal(got, wantOnlyA) {
		t.Fatalf("nodeA ring peers after nodeB close = %v, want %v", got, wantOnlyA)
	}
}
