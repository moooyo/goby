package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/platform/storage"
)

func BenchmarkPGStorageCacheBackendForURI(b *testing.B) {
	mediaRoot := b.TempDir()
	libDir := filepath.Join(mediaRoot, "movies", "4k")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		b.Fatalf("MkdirAll: %v", err)
	}

	sc := storage.NewConfinedCache(mediaRoot)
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
