//go:build linux

package library

import (
	"context"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func TestWarmScanSkipsUnchangedLocalNFOAndArtworkAndDetectsEdits(t *testing.T) {
	var probes atomic.Int64
	ctx, pool, store, approved, _ := libraryIntegrationStore(t, forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		probes.Add(1)
		return forceProbeTestInfo(file)
	}))
	store.deferLocalMetadata = true

	moviesDir := filepath.Join(approved, "warm-movies")
	if err := os.MkdirAll(moviesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const count = 4
	for i := 0; i < count; i++ {
		sub := filepath.Join(moviesDir, fmt.Sprintf("Movie%02d", i))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		libraryIntegrationFile(t, sub, fmt.Sprintf("Movie%02d.mp4", i), fmt.Sprintf("video:warm-%02d", i))
		nfo := fmt.Sprintf("<movie><title>Warm Title %02d</title><plot>Plot %02d</plot></movie>", i, i)
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("Movie%02d.nfo", i)), []byte(nfo), 0o644); err != nil {
			t.Fatal(err)
		}
		imageScanTestWrite(t, filepath.Join(sub, "poster.png"), color.RGBA{R: uint8(40 + i*30), G: 90, B: 180, A: 255})
	}

	collection := libraryIntegrationCreate(t, ctx, store, "Warm Movies", "movies", moviesDir)
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")

	// Complete initial local NFO and artwork ingest.
	nfoChild, nfoFence := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalMetadataIngestKey)
	if err := store.ImportLocalScanMetadata(ctx, nfoChild, collection.ID, nfoFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("initial NFO import failed: %v", err)
	}
	artChild, artFence := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild, collection.ID, artFence, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("initial artwork import failed: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_runs SET state='completed', finished_at=clock_timestamp() WHERE state='running'`); err != nil {
		t.Fatal(err)
	}
	if probes.Load() != count {
		t.Fatalf("expected %d initial probes, got %d", count, probes.Load())
	}

	// 1. Warm no-op scan must NOT re-probe and must enqueue ZERO rows in local_metadata_ingest.
	probesBefore := probes.Load()
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")
	if probes.Load() != probesBefore {
		t.Fatalf("warm no-op scan re-probed %d files", probes.Load()-probesBefore)
	}
	var pendingTotal int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_metadata_ingest`).Scan(&pendingTotal); err != nil {
		t.Fatal(err)
	}
	if pendingTotal != 0 {
		t.Fatalf("expected 0 local_metadata_ingest rows after warm no-op scan, got %d", pendingTotal)
	}

	// 2. Editing one movie's NFO must be detected and re-queued without touching unchanged siblings.
	nfoPath := filepath.Join(moviesDir, "Movie01", "Movie01.nfo")
	if err := os.WriteFile(nfoPath, []byte("<movie><title>Warm Title 01 Edited</title><plot>Updated</plot></movie>"), 0o644); err != nil {
		t.Fatal(err)
	}
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")
	var pendingNFO, pendingArt int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE import_nfo), count(*) FILTER (WHERE import_images) FROM local_metadata_ingest`).
		Scan(&pendingNFO, &pendingArt); err != nil {
		t.Fatal(err)
	}
	if pendingNFO != 1 {
		t.Fatalf("expected exactly 1 pending NFO row after editing Movie01.nfo, got nfo=%d art=%d", pendingNFO, pendingArt)
	}
	nfoChild2, nfoFence2 := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalMetadataIngestKey)
	if err := store.ImportLocalScanMetadata(ctx, nfoChild2, collection.ID, nfoFence2, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("edited NFO import failed: %v", err)
	}
	var updatedTitle string
	if err := pool.QueryRow(ctx, `SELECT name FROM items WHERE library_id=$1 AND relative_path='Movie01/Movie01.mp4'`, collection.ID).Scan(&updatedTitle); err != nil {
		t.Fatal(err)
	}
	if updatedTitle != "Warm Title 01 Edited" {
		t.Fatalf("expected edited NFO title, got %q", updatedTitle)
	}

	// 3. Replacing one movie's poster (with different mtime/bytes) must be detected and re-queued.
	posterPath := filepath.Join(moviesDir, "Movie02", "poster.png")
	var oldHash string
	if err := pool.QueryRow(ctx, `SELECT im.source_hash FROM item_images im JOIN items i ON i.id=im.item_id WHERE i.library_id=$1 AND i.relative_path='Movie02/Movie02.mp4' AND im.image_type='Primary'`, collection.ID).Scan(&oldHash); err != nil {
		t.Fatal(err)
	}
	imageScanTestWrite(t, posterPath, color.RGBA{R: 250, G: 10, B: 10, A: 255})
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(posterPath, future, future); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_runs SET state='completed', finished_at=clock_timestamp() WHERE state='running'`); err != nil {
		t.Fatal(err)
	}
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE import_images) FROM local_metadata_ingest`).Scan(&pendingArt); err != nil {
		t.Fatal(err)
	}
	if pendingArt == 0 {
		t.Fatalf("expected modified poster.png to enqueue import_images, got 0")
	}
	artChild2, artFence2 := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild2, collection.ID, artFence2, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("edited artwork import failed: %v", err)
	}
	var newHash string
	if err := pool.QueryRow(ctx, `SELECT im.source_hash FROM item_images im JOIN items i ON i.id=im.item_id WHERE i.library_id=$1 AND i.relative_path='Movie02/Movie02.mp4' AND im.image_type='Primary'`, collection.ID).Scan(&newHash); err != nil {
		t.Fatal(err)
	}
	if newHash == oldHash {
		t.Fatalf("expected poster hash to change after artwork update, stayed %q", oldHash)
	}

	// 4. Deleting one movie's poster must be detected and remove its item_images row.
	if err := os.Remove(posterPath); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE task_runs SET state='completed', finished_at=clock_timestamp() WHERE state='running'`); err != nil {
		t.Fatal(err)
	}
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")
	artChild3, artFence3 := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalArtworkIngestKey)
	if err := store.ImportLocalScanArtwork(ctx, artChild3, collection.ID, artFence3, func(ProviderProgress) error { return nil }); err != nil {
		t.Fatalf("deleted artwork import failed: %v", err)
	}
	var remainingPosters int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_images im JOIN items i ON i.id=im.item_id WHERE i.library_id=$1 AND i.relative_path='Movie02/Movie02.mp4' AND im.image_type='Primary'`, collection.ID).Scan(&remainingPosters); err != nil {
		t.Fatal(err)
	}
	if remainingPosters != 0 {
		t.Fatalf("expected deleted poster row to be removed, got %d", remainingPosters)
	}
}
