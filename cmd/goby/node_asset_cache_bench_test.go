package main

import (
	"os"
	"path/filepath"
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

func TestConfigLoadNATSReplicas(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		if k == "GOBY_NATS_REPLICAS" {
			return "3"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.NATSReplicas != 3 {
		t.Fatalf("got NATSReplicas=%d, want 3", cfg.NATSReplicas)
	}
}
