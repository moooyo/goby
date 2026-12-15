package storage

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestPOSIXBackendLockFreeWarmPathAndIdleRetireRace(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample.bin"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := NewPOSIXBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	b.SetIdleTTL(15 * time.Millisecond)

	ctx := context.Background()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				if _, err := b.Stat(ctx, "sample.bin"); err != nil {
					t.Errorf("Stat: %v", err)
					return
				}
				if i%40 == 0 {
					time.Sleep(20 * time.Millisecond) // allow idle close & lazy reopen cycles
				}
			}
		}()
	}
	wg.Wait()
	if opens := b.RootOpenCount(); opens < 1 {
		t.Fatalf("expected at least 1 lazy open, got %d", opens)
	}
}

func BenchmarkPOSIXBackendParallelStat(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hot.mp4"), []byte("data"), 0o600); err != nil {
		b.Fatal(err)
	}
	be, err := NewPOSIXBackend(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = be.Close() }()
	ctx := context.Background()
	if _, err := be.Stat(ctx, "hot.mp4"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := be.Stat(ctx, "hot.mp4"); err != nil {
				b.Fatalf("Stat: %v", err)
			}
		}
	})
}
