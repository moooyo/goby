package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/mediaplane"
)

func BenchmarkPGStorageCacheBackendForURI(b *testing.B) {
	mediaRoot := b.TempDir()
	libDir := filepath.Join(mediaRoot, "movies", "4k")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		b.Fatalf("MkdirAll: %v", err)
	}

	sc := newPGStorageCache(mediaRoot)
	defer sc.Close()

	// Warm initial lookup.
	if _, err := sc.BackendForURI("movies/4k"); err != nil {
		b.Fatalf("BackendForURI warmup: %v", err)
	}

	b.Run("Sequential", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := sc.BackendForURI("movies/4k"); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := sc.BackendForURI("movies/4k"); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}

func TestPGAssetResolverEpochFenceTTLAndTrueLRU(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	r := newPGAssetResolver(nil, nil)
	r.ttl = 5 * time.Minute
	r.now = func() time.Time { return now }

	// 1. Epoch fence: concurrent invalidation prevents stale writeback.
	_, _, startEpoch, ok := r.getCached(42)
	if ok {
		t.Fatal("expected cold miss for asset 42")
	}
	r.InvalidateAsset(42)
	r.putCachedIfEpoch(42, startEpoch, mediaplane.AssetMeta{AssetID: 42, LibraryID: 1, RelPath: "stale.mkv"}, nil)
	if _, _, _, hit := r.getCached(42); hit {
		t.Fatal("epoch fence failed: stale asset written after InvalidateAsset")
	}

	// Matching epoch writes cleanly.
	_, _, freshEpoch, _ := r.getCached(42)
	r.putCachedIfEpoch(42, freshEpoch, mediaplane.AssetMeta{AssetID: 42, LibraryID: 1, RelPath: "fresh.mkv"}, nil)
	got, _, _, hit := r.getCached(42)
	if !hit || got.RelPath != "fresh.mkv" {
		t.Fatalf("getCached(42) = (%+v, hit=%v), want fresh.mkv", got, hit)
	}

	// 2. TTL expiration evicts aged entries.
	now = now.Add(6 * time.Minute)
	if _, _, _, hit := r.getCached(42); hit {
		t.Fatal("expected TTL expiration after 6m > 5m")
	}

	// 3. True LRU: touching hot asset moves it to front so cold insertions evict oldest untouched entry.
	sh0 := r.shard(100)
	var sameShardIDs []int64
	for id := int64(1); len(sameShardIDs) < assetCachePerShrd+2; id++ {
		if r.shard(id) == sh0 {
			sameShardIDs = append(sameShardIDs, id)
		}
	}
	hotID := sameShardIDs[0]
	coldID := sameShardIDs[1]
	for i := 0; i < assetCachePerShrd; i++ {
		id := sameShardIDs[i]
		r.putCached(id, mediaplane.AssetMeta{AssetID: id, LibraryID: 1}, nil)
	}
	// Touch hotID (oldest inserted) -> moves to front.
	if _, _, _, hit := r.getCached(hotID); !hit {
		t.Fatalf("expected hit on hotID=%d before eviction", hotID)
	}
	// Insert one more entry into the full shard -> must evict coldID, NOT hotID.
	extraID := sameShardIDs[assetCachePerShrd]
	r.putCached(extraID, mediaplane.AssetMeta{AssetID: extraID, LibraryID: 1}, nil)
	if _, _, _, hit := r.getCached(hotID); !hit {
		t.Fatalf("true LRU failed: touched hotID=%d was evicted", hotID)
	}
	if _, _, _, hit := r.getCached(coldID); hit {
		t.Fatalf("true LRU failed: untouched coldID=%d should have been evicted", coldID)
	}
}

func TestConfigValidateForPGHAFailFastAndNATSReplicas(t *testing.T) {
	base := (Config{
		NodeID:             "node-1",
		DatabaseURL:        "postgres://goby:pass@127.0.0.1:5432/goby",
		TicketSecret:       strings.Repeat("k", 32),
		WorkerSharedSecret: strings.Repeat("w", 32),
		InternalURL:        "http://10.0.0.1:8096",
		PeerURLs:           []string{"http://10.0.0.2:8096"},
	}).withDefaults()
	if err := base.ValidateForPG(); err == nil || !strings.Contains(err.Error(), "GOBY_ALLOW_SHARED_FS_BLOBS") {
		t.Fatalf("expected ValidateForPG HA blob fail-fast error, got %v", err)
	}

	withS3 := base
	withS3.S3Endpoint = "http://minio:9000"
	withS3.S3Bucket = "goby-blobs"
	if err := withS3.ValidateForPG(); err != nil {
		t.Fatalf("ValidateForPG with S3 failed: %v", err)
	}

	withSharedFS := base
	withSharedFS.AllowSharedFSBlobs = true
	if err := withSharedFS.ValidateForPG(); err != nil {
		t.Fatalf("ValidateForPG with AllowSharedFSBlobs failed: %v", err)
	}

	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "GOBY_NATS_REPLICAS":
			return "3"
		case "GOBY_ALLOW_SHARED_FS_BLOBS":
			return "true"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.NATSReplicas != 3 || !cfg.AllowSharedFSBlobs {
		t.Fatalf("got NATSReplicas=%d AllowSharedFSBlobs=%v, want (3, true)", cfg.NATSReplicas, cfg.AllowSharedFSBlobs)
	}
}
