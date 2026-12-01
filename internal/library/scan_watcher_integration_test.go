//go:build linux

package library

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func TestLocalDirectoryWatcherDebouncesTargetedScansAndIgnoresTempFiles(t *testing.T) {
	var probedMu sync.Mutex
	probed := make(map[string]int)
	prober := scanProberFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		probedMu.Lock()
		probed[filepath.Base(file.Name())]++
		probedMu.Unlock()
		return scanProbeFixtureInfo(file)
	})
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, prober, []string{approved},
		WithDeferredLocalMetadata(),
		WithLocalDirectoryWatcher(LocalDirectoryWatcherOptions{
			Debounce:   200 * time.Millisecond,
			MaxWatches: 64,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close watched store: %v", err)
		}
	})

	moviesRoot := filepath.Join(approved, "movies")
	dirB := filepath.Join(moviesRoot, "DirB")
	libraryIntegrationFile(t, moviesRoot, "DirA/Existing.mp4", "video:existing")
	if err := os.MkdirAll(dirB, 0700); err != nil {
		t.Fatal(err)
	}
	lib := libraryIntegrationCreate(t, ctx, store, "Watched Movies", "movies", moviesRoot)
	initial := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if initial.Error != "" || initial.Added != 1 {
		t.Fatalf("initial scan = %+v", initial)
	}

	// Wait briefly for the watcher to sync the newly created library's watches.
	time.Sleep(150 * time.Millisecond)

	// Writing ignored temp files must NOT trigger a scan.
	if err := os.WriteFile(filepath.Join(dirB, "Downloading.mp4.part"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, ".hidden.mp4"), []byte("hidden"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(450 * time.Millisecond)
	jobs, err := store.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("ignored temporary files triggered unexpected scan: jobs=%+v", jobs)
	}

	probedMu.Lock()
	probed = make(map[string]int)
	probedMu.Unlock()

	// Write a burst of two new files into DirB within the debounce window.
	file1 := filepath.Join(dirB, "Burst1.mp4")
	file2 := filepath.Join(dirB, "Burst2.mp4")
	if err := os.WriteFile(file1, []byte("video:burst1"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := os.WriteFile(file2, []byte("video:burst2"), 0600); err != nil {
		t.Fatal(err)
	}

	// Wait for the single debounced targeted scan to complete and index both files.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err1 := nfoCatalogItemOptional(ctx, store, admin, lib.ID, file1)
		_, err2 := nfoCatalogItemOptional(ctx, store, admin, lib.ID, file2)
		if err1 == nil && err2 == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("debounced watcher scan did not index burst files: err1=%v err2=%v", err1, err2)
		}
		time.Sleep(50 * time.Millisecond)
	}

	jobs, err = store.ListJobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("expected 1 initial + 1 debounced targeted scan, got %d jobs: %+v", len(jobs), jobs)
	}
	wantTargets := []string{dirB}
	if !slices.Equal(jobs[0].TargetPaths, wantTargets) {
		t.Fatalf("watcher job TargetPaths = %v, want %v", jobs[0].TargetPaths, wantTargets)
	}
	probedMu.Lock()
	probedExisting := probed["Existing.mp4"]
	probedMu.Unlock()
	if probedExisting != 0 {
		t.Fatalf("targeted watcher scan probed untouched DirA file: count=%d", probedExisting)
	}

	// Dynamically create a brand-new nested directory and drop a movie inside it.
	newDir := filepath.Join(moviesRoot, "BrandNew")
	if err := os.MkdirAll(newDir, 0700); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	newFile := filepath.Join(newDir, "Fresh.mp4")
	if err := os.WriteFile(newFile, []byte("video:fresh"), 0600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		if _, err := nfoCatalogItemOptional(ctx, store, admin, lib.ID, newFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher did not index file created inside newly created directory")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLocalDirectoryWatcherFallsBackToFullScanOnWatchLimitOverflow(t *testing.T) {
	prober := forceProbeVersionedFunc(versionedEpisodePairTestProbe)
	ctx, pool, previous, approved, admin := libraryIntegrationStore(t, prober)
	if err := previous.Close(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := New(pool, prober, []string{approved},
		WithLocalDirectoryWatcher(LocalDirectoryWatcherOptions{
			Debounce:   150 * time.Millisecond,
			MaxWatches: 2,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := store.Close(closeCtx); err != nil {
			t.Errorf("close overflow watched store: %v", err)
		}
	})

	moviesRoot := filepath.Join(approved, "movies")
	// 4 directories exceeds MaxWatches=2, triggering automatic full-scan fallback.
	f1 := libraryIntegrationFile(t, moviesRoot, "D1/M1.mp4", "video:1")
	_ = libraryIntegrationFile(t, moviesRoot, "D2/M2.mp4", "video:2")
	f3 := libraryIntegrationFile(t, moviesRoot, "D3/M3.mp4", "video:3")
	lib := libraryIntegrationCreate(t, ctx, store, "Overflow Watch", "movies", moviesRoot)

	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err1 := nfoCatalogItemOptional(ctx, store, admin, lib.ID, f1)
		_, err3 := nfoCatalogItemOptional(ctx, store, admin, lib.ID, f3)
		if err1 == nil && err3 == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("watch-limit overflow did not trigger full-scan fallback: err1=%v err3=%v", err1, err3)
		}
		time.Sleep(50 * time.Millisecond)
	}
	jobs, err := store.ListJobs(ctx)
	if err != nil || len(jobs) == 0 {
		t.Fatalf("expected fallback scan job, got jobs=%+v err=%v", jobs, err)
	}
	if len(jobs[0].TargetPaths) != 0 {
		t.Fatalf("watch-limit overflow fallback should run full scan (empty TargetPaths), got %v", jobs[0].TargetPaths)
	}
}
