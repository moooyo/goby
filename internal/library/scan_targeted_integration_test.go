//go:build linux

package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func TestTargetedScanValidationAndNormalization(t *testing.T) {
	ctx, _, store, root, _ := libraryIntegrationStore(t, forceProbeVersionedFunc(versionedEpisodePairTestProbe))
	moviesRoot := filepath.Join(root, "movies")
	otherRoot := filepath.Join(root, "other")
	libraryIntegrationFile(t, moviesRoot, "A/A.mp4", "video:a")
	libraryIntegrationFile(t, otherRoot, "B.mp4", "video:b")
	lib := libraryIntegrationCreate(t, ctx, store, "Targeted Validate", "movies", moviesRoot)

	// Invalid inputs must be rejected before creating a scan job.
	tooMany := make([]string, MaxScanTargetPaths+1)
	for i := range tooMany {
		tooMany[i] = filepath.Join(moviesRoot, fmt.Sprintf("M%02d", i))
	}
	for _, invalid := range [][]string{
		{"relative/path"},
		{filepath.Join(moviesRoot, "..", "other")},
		{otherRoot},
		{""},
		tooMany,
	} {
		if _, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: invalid}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for %v, got %v", invalid, err)
		}
	}

	// Overlapping ancestor + descendant paths collapse to the canonical ancestor.
	job, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{
		Paths: []string{
			filepath.Join(moviesRoot, "A", "A.mp4"),
			filepath.Join(moviesRoot, "A") + string(filepath.Separator),
		},
	})
	if err != nil {
		t.Fatalf("valid targeted scan rejected: %v", err)
	}
	want := []string{filepath.Join(moviesRoot, "A")}
	if !slices.Equal(job.TargetPaths, want) {
		t.Fatalf("persisted TargetPaths = %v, want %v", job.TargetPaths, want)
	}
	finished := libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")
	if finished.Error != "" || finished.Added != 1 || !slices.Equal(finished.TargetPaths, want) {
		t.Fatalf("targeted scan failed: %+v", finished)
	}
}

func TestTargetedScanSkipsFullCleanupAndReconcilesLocalScope(t *testing.T) {
	var probedMu sync.Mutex
	probed := make(map[string]int)
	prober := scanProberFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		probedMu.Lock()
		probed[filepath.Base(file.Name())]++
		probedMu.Unlock()
		return scanProbeFixtureInfo(file)
	})
	ctx, pool, store, root, admin := libraryIntegrationStore(t, prober)
	root1 := filepath.Join(root, "root1")
	root2 := filepath.Join(root, "root2")
	keepPath := libraryIntegrationFile(t, root1, "Keep/Keep.mp4", "video:keep")
	deletedUntargeted := libraryIntegrationFile(t, root1, "Untargeted/Gone.mp4", "video:gone-untargeted")
	otherRootFile := libraryIntegrationFile(t, root2, "Other/Other.mp4", "video:other-root")

	lib, err := store.CreateLibrary(ctx, "Multi Root", "movies", []string{root1, root2})
	if err != nil {
		t.Fatal(err)
	}
	initial := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if initial.Error != "" || initial.Added != 3 {
		t.Fatalf("initial full scan = %+v", initial)
	}

	// Remove files outside the targeted scope and add a new directory inside root1.
	if err := os.Remove(deletedUntargeted); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(otherRootFile); err != nil {
		t.Fatal(err)
	}
	newFilm := libraryIntegrationFile(t, root1, "NewDir/NewFilm.mp4", "video:new-film")

	probedMu.Lock()
	probed = make(map[string]int)
	probedMu.Unlock()

	job, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{
		Paths: []string{filepath.Join(root1, "NewDir")},
	})
	if err != nil {
		t.Fatal(err)
	}
	job = libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")
	if job.Error != "" || job.Added != 1 {
		t.Fatalf("targeted add scan = %+v", job)
	}
	probedMu.Lock()
	probedCopy := make(map[string]int, len(probed))
	for k, v := range probed {
		probedCopy[k] = v
	}
	probedMu.Unlock()
	if len(probedCopy) != 1 || probedCopy["NewFilm.mp4"] != 1 {
		t.Fatalf("targeted scan probed unexpected files: %v", probedCopy)
	}

	// NewFilm exists, while untargeted deletions in root1 and root2 were NOT pruned.
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, newFilm)
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, keepPath)
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, deletedUntargeted)
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, otherRootFile)

	// Now delete NewFilm.mp4 and run a targeted scan on NewDir: local reconciliation
	// removes NewFilm.mp4 while STILL retaining DeletedUntargeted and Other.
	if err := os.Remove(newFilm); err != nil {
		t.Fatal(err)
	}
	delJob, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{
		Paths: []string{filepath.Join(root1, "NewDir")},
	})
	if err != nil {
		t.Fatal(err)
	}
	delJob = libraryIntegrationWaitJob(t, ctx, store, delJob.ID, "Completed")
	if delJob.Error != "" {
		t.Fatalf("targeted local reconcile scan = %+v", delJob)
	}
	var newFilmCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE library_id=$1 AND path=$2`, lib.ID, newFilm).Scan(&newFilmCount); err != nil || newFilmCount != 0 {
		t.Fatalf("locally deleted targeted file was not removed: count=%d err=%v", newFilmCount, err)
	}
	// Untargeted absent files must still be retained.
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, deletedUntargeted)
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, otherRootFile)
}

func TestTargetedScanMaterializesMissingAncestorsForTVAndMusic(t *testing.T) {
	ctx, _, store, root, admin := libraryIntegrationStore(t, forceProbeVersionedFunc(versionedEpisodePairTestProbe))
	tvRoot := filepath.Join(root, "tv")
	epPath := libraryIntegrationFile(t, tvRoot, "Severance/Season 02/Severance.S02E03.mp4", "video:s02e03")
	tvLib := libraryIntegrationCreate(t, ctx, store, "Targeted TV", "tvshows", tvRoot)

	job, err := store.StartScanWithOptions(ctx, tvLib.ID, ScanOptions{Paths: []string{epPath}})
	if err != nil {
		t.Fatal(err)
	}
	job = libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")
	if job.Error != "" || job.Added != 1 {
		t.Fatalf("targeted TV single-file scan failed: %+v", job)
	}
	series := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, filepath.Join(tvRoot, "Severance"))
	season := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, filepath.Join(tvRoot, "Severance", "Season 02"))
	ep := nfoCatalogItem(t, ctx, store, admin, tvLib.ID, epPath)
	if series.Type != "Series" || series.ParentID != tvLib.ID {
		t.Fatalf("unexpected series item: %+v", series)
	}
	if season.Type != "Season" || season.ParentID != series.ID || season.IndexNumber != 2 {
		t.Fatalf("unexpected season item: %+v", season)
	}
	if ep.Type != "Episode" || ep.ParentID != season.ID || ep.ParentIndexNumber != 2 || ep.IndexNumber != 3 {
		t.Fatalf("unexpected episode item: %+v", ep)
	}

	musicRoot := filepath.Join(root, "music")
	trackPath := libraryIntegrationFile(t, musicRoot, "ArtistA/AlbumOne/01 Opening.flac", "audio:opening")
	musicLib := libraryIntegrationCreate(t, ctx, store, "Targeted Music", "music", musicRoot)
	mJob, err := store.StartScanWithOptions(ctx, musicLib.ID, ScanOptions{Paths: []string{trackPath}})
	if err != nil {
		t.Fatal(err)
	}
	mJob = libraryIntegrationWaitJob(t, ctx, store, mJob.ID, "Completed")
	if mJob.Error != "" || mJob.Added != 1 {
		t.Fatalf("targeted music single-file scan failed: %+v", mJob)
	}
	album := nfoCatalogItem(t, ctx, store, admin, musicLib.ID, filepath.Join(musicRoot, "ArtistA", "AlbumOne"))
	track := nfoCatalogItem(t, ctx, store, admin, musicLib.ID, trackPath)
	if album.Type != "MusicAlbum" || track.Type != "Audio" || track.ParentID != album.ID {
		t.Fatalf("unexpected music hierarchy: album=%+v track=%+v", album, track)
	}
}

func TestTargetedScanCoalescesRequestsWhileActiveWithoutBusyError(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	var blockFirst atomic.Bool
	blockFirst.Store(true)
	prober := scanProberFunc(func(ctx context.Context, file *os.File) (media.Info, error) {
		if filepath.Base(file.Name()) == "FilmA.mp4" && blockFirst.CompareAndSwap(true, false) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return media.Info{}, ctx.Err()
			}
		}
		return scanProbeFixtureInfo(file)
	})
	ctx, _, store, root, admin := libraryIntegrationStore(t, prober)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	moviesRoot := filepath.Join(root, "movies")
	filmA := libraryIntegrationFile(t, moviesRoot, "A/FilmA.mp4", "video:a")
	filmB := libraryIntegrationFile(t, moviesRoot, "B/FilmB.mp4", "video:b")
	filmC := libraryIntegrationFile(t, moviesRoot, "C/FilmC.mp4", "video:c")
	lib := libraryIntegrationCreate(t, ctx, store, "Coalesce Targeted", "movies", moviesRoot)

	firstJob, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: []string{filepath.Join(moviesRoot, "A")}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("first targeted scan did not enter probe")
	}

	// Full scan request while active must still return ErrScanAlreadyActive.
	if _, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{}); !errors.Is(err, ErrScanAlreadyActive) {
		t.Fatalf("full scan during active scan = %v, want ErrScanAlreadyActive", err)
	}

	// Targeted requests while active must coalesce instead of returning ErrBusy.
	mergedB, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: []string{filepath.Join(moviesRoot, "B")}})
	if err != nil {
		t.Fatalf("second targeted request failed while active: %v", err)
	}
	mergedC, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: []string{filepath.Join(moviesRoot, "C")}})
	if err != nil {
		t.Fatalf("third targeted request failed while active: %v", err)
	}
	if mergedB.ID != firstJob.ID || mergedC.ID != firstJob.ID {
		t.Fatalf("expected active job ID %q for coalesced requests, got %q and %q", firstJob.ID, mergedB.ID, mergedC.ID)
	}

	releaseOnce.Do(func() { close(release) })
	libraryIntegrationWaitJob(t, ctx, store, firstJob.ID, "Completed")

	// Wait for the coalesced follow-up targeted scan to finish indexing FilmB and FilmC.
	deadline := time.Now().Add(15 * time.Second)
	for {
		_, errB := nfoCatalogItemOptional(ctx, store, admin, lib.ID, filmB)
		_, errC := nfoCatalogItemOptional(ctx, store, admin, lib.ID, filmC)
		if errB == nil && errC == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("coalesced follow-up targeted scan did not index FilmB/FilmC: errB=%v errC=%v", errB, errC)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = nfoCatalogItem(t, ctx, store, admin, lib.ID, filmA)
}

func nfoCatalogItemOptional(ctx context.Context, store *Store, userID, libraryID, path string) (Item, error) {
	result, err := store.QueryItems(ctx, Query{UserID: userID, ParentID: libraryID, Recursive: true, Limit: 100})
	if err != nil {
		return Item{}, err
	}
	for _, item := range result.Items {
		if item.Path == path {
			return item, nil
		}
	}
	return Item{}, ErrNotFound
}

func TestLibraryEditAddedRootSetsTargetedScanPaths(t *testing.T) {
	var probedMu sync.Mutex
	probed := make(map[string]int)
	prober := scanProberFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		probedMu.Lock()
		probed[filepath.Base(file.Name())]++
		probedMu.Unlock()
		return scanProbeFixtureInfo(file)
	})
	ctx, _, store, root, _ := libraryIntegrationStore(t, prober)
	root1 := filepath.Join(root, "movies1")
	root2 := filepath.Join(root, "movies2")
	libraryIntegrationFile(t, root1, "Old.mp4", "video:old")
	libraryIntegrationFile(t, root2, "AddedRootFilm.mp4", "video:added-root")

	lib := libraryIntegrationCreate(t, ctx, store, "Root Add", "movies", root1)
	initial := libraryIntegrationScan(t, ctx, store, lib.ID, "Completed")
	if initial.Error != "" || initial.Added != 1 {
		t.Fatalf("initial scan = %+v", initial)
	}

	editing, err := store.GetLibraryEditing(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	paths := append(append([]string(nil), editing.Library.Paths...), root2)
	updated, err := store.updateLibrary(ctx, nil, lib.ID, LibraryUpdate{Revision: editing.Library.Revision, Paths: &paths})
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.AddedRootScanPaths) != 1 || updated.AddedRootScanPaths[0] != root2 {
		t.Fatalf("AddedRootScanPaths = %v, want [%s]", updated.AddedRootScanPaths, root2)
	}

	probedMu.Lock()
	probed = make(map[string]int)
	probedMu.Unlock()

	job, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: updated.AddedRootScanPaths})
	if err != nil {
		t.Fatal(err)
	}
	job = libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")
	if job.Error != "" || job.Added != 1 {
		t.Fatalf("added-root targeted scan = %+v", job)
	}
	probedMu.Lock()
	defer probedMu.Unlock()
	if probed["AddedRootFilm.mp4"] != 1 || probed["Old.mp4"] != 0 {
		t.Fatalf("added-root scan probed unexpected files: %v", probed)
	}
}
