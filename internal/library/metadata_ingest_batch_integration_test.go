//go:build linux

package library

import (
	"context"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"github.com/moooyo/goby/internal/media"
)

func TestLocalMetadataIngestBatchImportsAndFallsBackOnCorruptNFO(t *testing.T) {
	ctx, pool, store, approved, _ := libraryIntegrationStore(t, forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		return forceProbeTestInfo(file)
	}))
	store.deferLocalMetadata = true
	dir := filepath.Join(approved, "batch-movies")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const movieCount = 6
	for i := 0; i < movieCount; i++ {
		sub := filepath.Join(dir, fmt.Sprintf("Movie%02d", i))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		libraryIntegrationFile(t, sub, fmt.Sprintf("Movie%02d.mp4", i), fmt.Sprintf("video:batch-%02d", i))
		nfo := fmt.Sprintf("<movie><title>Batch Title %02d</title><plot>Plot %02d</plot></movie>", i, i)
		if err := os.WriteFile(filepath.Join(sub, fmt.Sprintf("Movie%02d.nfo", i)), []byte(nfo), 0o644); err != nil {
			t.Fatal(err)
		}
		imageScanTestWrite(t, filepath.Join(sub, "poster.png"), color.RGBA{R: uint8(20 + i*20), G: 100, B: 200, A: 255})
	}
	collection := libraryIntegrationCreate(t, ctx, store, "Batch Movies", "movies", dir)
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")

	// Run NFO batch ingest.
	nfoChild, nfoFence := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalMetadataIngestKey)
	var nfoProgress ProviderProgress
	if err := store.ImportLocalScanMetadata(ctx, nfoChild, collection.ID, nfoFence, func(p ProviderProgress) error {
		nfoProgress = p
		return nil
	}); err != nil {
		t.Fatalf("ImportLocalScanMetadata batch failed: %v", err)
	}
	if nfoProgress.Processed != movieCount || nfoProgress.Updated != movieCount {
		t.Fatalf("unexpected NFO batch progress: %+v", nfoProgress)
	}

	// Run Artwork batch ingest.
	artChild, artFence := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalArtworkIngestKey)
	var artProgress ProviderProgress
	if err := store.ImportLocalScanArtwork(ctx, artChild, collection.ID, artFence, func(p ProviderProgress) error {
		artProgress = p
		return nil
	}); err != nil {
		t.Fatalf("ImportLocalScanArtwork batch failed: %v", err)
	}
	if artProgress.Processed != movieCount*2 {
		t.Fatalf("unexpected artwork batch progress: %+v", artProgress)
	}

	// Verify all 6 movies received NFO metadata, posters, and empty queue.
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM local_metadata_ingest`).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected empty local_metadata_ingest queue after batch ingest, got %d", remaining)
	}
	var matchedTitles, imageCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE library_id=$1 AND name LIKE 'Batch Title %'`, collection.ID).Scan(&matchedTitles); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_images im JOIN items i ON i.id=im.item_id WHERE i.library_id=$1 AND i.type='Movie' AND im.image_type='Primary'`, collection.ID).Scan(&imageCount); err != nil {
		t.Fatal(err)
	}
	if matchedTitles != movieCount || imageCount != movieCount {
		t.Fatalf("expected %d titles and %d posters, got titles=%d posters=%d", movieCount, movieCount, matchedTitles, imageCount)
	}

	// Now corrupt one NFO and modify another, rescan, and verify batch falls back so valid siblings still update.
	if err := os.WriteFile(filepath.Join(dir, "Movie02", "Movie02.nfo"), []byte("<movie><title>Broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Movie03", "Movie03.nfo"), []byte("<movie><title>Updated Title 03</title></movie>"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Touch media files so scan re-enqueues them.
	for _, idx := range []int{2, 3} {
		sub := filepath.Join(dir, fmt.Sprintf("Movie%02d", idx))
		libraryIntegrationFile(t, sub, fmt.Sprintf("Movie%02d.mp4", idx), fmt.Sprintf("video:batch-v2-%02d", idx))
	}
	libraryIntegrationScan(t, ctx, store, collection.ID, "Completed")
	if _, err := pool.Exec(ctx, `UPDATE task_runs SET state='completed', finished_at=clock_timestamp() WHERE task_key=$1 AND state='running'`, TaskLocalMetadataIngestKey); err != nil {
		t.Fatal(err)
	}
	nfoChild2, nfoFence2 := metadataIngestTestWorker(t, ctx, pool, collection, TaskLocalMetadataIngestKey)
	_ = store.ImportLocalScanMetadata(ctx, nfoChild2, collection.ID, nfoFence2, func(ProviderProgress) error { return nil })

	var updatedName string
	if err := pool.QueryRow(ctx, `SELECT name FROM items WHERE library_id=$1 AND relative_path='Movie03/Movie03.mp4'`, collection.ID).Scan(&updatedName); err != nil {
		t.Fatal(err)
	}
	if updatedName != "Updated Title 03" {
		t.Fatalf("expected sibling Movie03 to update after batch fallback, got %q", updatedName)
	}
}
