//go:build linux

package library

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func TestUnnamedAndNamedPlaybackReportsDoNotDeadlock(t *testing.T) {
	ctx, _, store, owner, ids := playSessionFixture(t, 1)
	itemID := ids[0]
	session, err := store.PreparePlayback(ctx, owner, itemID, "", "")
	if err != nil {
		t.Fatal(err)
	}

	const iterations = 16
	var wg sync.WaitGroup
	errCh := make(chan error, 3*iterations)
	pos := int64(30 * media.TicksPerSecond)

	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if _, _, err := store.ReportPlayback(ctx, owner, PlaybackReport{
				Event:         "Progress",
				ItemID:        itemID,
				PositionTicks: &pos,
			}); err != nil {
				errCh <- fmt.Errorf("unnamed progress %d: %w", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if _, _, err := store.ReportPlayback(ctx, owner, PlaybackReport{
				Event:         "Progress",
				PlaySessionID: session.ID,
				ItemID:        itemID,
				PositionTicks: &pos,
			}); err != nil {
				errCh <- fmt.Errorf("named progress %d: %w", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			if _, err := store.PreparePlayback(ctx, owner, itemID, "", session.ID); err != nil {
				errCh <- fmt.Errorf("prepare %d: %w", i, err)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestPruneOnlineCacheHonorsStopFence(t *testing.T) {
	ctx, pool, store, root, _ := libraryIntegrationStore(t, &libraryFixtureProber{})
	lib := libraryIntegrationCreate(t, ctx, store, "Cache Fence", "movies", root)
	itemID := lib.ID + "-movie"
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, library_id, parent_id, name, sort_name, type)
		VALUES ($1, $2, $2, 'Movie', 'movie', 'Movie')`, itemID, lib.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO item_provider_images
		(item_id, image_type, image_index, provider, provider_id, image_id, content, mime_type, width, height, source_hash, fetched_at)
		VALUES ($1, 'Primary', 0, 'tmdb', '42', '/p.jpg', '\x01'::bytea, 'image/jpeg', 100, 150,
		'0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef', now() - interval '60 days')`, itemID); err != nil {
		t.Fatal(err)
	}

	fenceErr := errors.New("task stopped")
	err := store.PruneOnlineCache(ctx, 7, 100, func(OwnedTx) error { return fenceErr }, nil)
	if !errors.Is(err, fenceErr) {
		t.Fatalf("PruneOnlineCache error = %v, want %v", err, fenceErr)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM item_provider_images WHERE item_id = $1`, itemID).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("fenced PruneOnlineCache deleted %d rows despite failed fence", 1-remaining)
	}
}

func TestListEmbeddedTextSubtitleCandidatesAfterPaginatesWithoutStarvation(t *testing.T) {
	prober := forceProbeVersionedFunc(func(_ context.Context, file *os.File) (media.Info, error) {
		stat, err := file.Stat()
		if err != nil {
			return media.Info{}, err
		}
		return media.Info{
			ProbeVersion:     media.CurrentProbeVersion,
			FileChangeTimeNs: media.FileChangeTime(stat),
			Size:             stat.Size(),
			Container:        "matroska",
			DurationTicks:    60 * media.TicksPerSecond,
			Streams: []media.Stream{
				{Index: 0, CodecType: "video", Codec: "h264"},
				{Index: 1, CodecType: "subtitle", Codec: "subrip", Language: "eng"},
			},
		}, nil
	})
	ctx, pool, store, root, _ := libraryIntegrationStore(t, prober)
	moviesRoot := filepath.Join(root, "sub-cursor")
	for i := 0; i < 5; i++ {
		libraryIntegrationFile(t, moviesRoot, fmt.Sprintf("movie-%02d.mkv", i), fmt.Sprintf("mkv-%02d", i))
	}
	lib := libraryIntegrationCreate(t, ctx, store, "Sub Cursor", "movies", moviesRoot)
	job, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")

	// Give items distinct created_at timestamps so newest-first pagination is deterministic.
	rows, err := pool.Query(ctx, `SELECT id FROM items WHERE library_id = $1 AND NOT is_folder ORDER BY id`, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	var itemIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		itemIDs = append(itemIDs, id)
	}
	rows.Close()
	if len(itemIDs) != 5 {
		t.Fatalf("scanned items = %d, want 5", len(itemIDs))
	}
	baseTime := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Microsecond)
	for i, id := range itemIDs {
		if _, err := pool.Exec(ctx, `UPDATE items SET created_at = $2 WHERE id = $1`, id, baseTime.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	var seen []string
	var cursor *SubtitlePreextractCursor
	for pages := 0; pages < 10; pages++ {
		batch, next, err := store.ListEmbeddedTextSubtitleCandidatesAfter(ctx, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, cand := range batch {
			seen = append(seen, cand.ItemID)
		}
		cursor = next
		if cursor == nil {
			break
		}
	}
	if len(seen) != 5 {
		t.Fatalf("paginated subtitle preextract candidates = %d (%v), want 5", len(seen), seen)
	}
}

func TestTargetedReconciliationRefusesCrossRootCascadeDeletion(t *testing.T) {
	ctx, pool, store, root, _ := libraryIntegrationStore(t, forceProbeVersionedFunc(versionedEpisodePairTestProbe))
	rootA := filepath.Join(root, "root-a")
	rootB := filepath.Join(root, "root-b")
	libraryIntegrationFile(t, rootA, "Show/S01/E01.mp4", "video:e01")
	libraryIntegrationFile(t, rootB, "Keep/Keep.mp4", "video:keep")

	lib, err := store.CreateLibrary(ctx, "Cross Root Cascade", "movies", []string{rootA, rootB})
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	libraryIntegrationWaitJob(t, ctx, store, job.ID, "Completed")

	// Find folder in rootA and item in rootB, then artificially reparent the
	// rootB item under the rootA folder to verify targeted reconciliation does
	// not cascade-delete a live cross-root descendant.
	var folderID, rootBItemID string
	if err := pool.QueryRow(ctx, `SELECT id FROM items WHERE library_id = $1 AND relative_path = 'Show' AND is_folder`, lib.ID).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id FROM items WHERE library_id = $1 AND relative_path = 'Keep/Keep.mp4'`, lib.ID).Scan(&rootBItemID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE items SET parent_id = $2 WHERE id = $1`, rootBItemID, folderID); err != nil {
		t.Fatal(err)
	}

	if err := os.RemoveAll(filepath.Join(rootA, "Show")); err != nil {
		t.Fatal(err)
	}
	targeted, err := store.StartScanWithOptions(ctx, lib.ID, ScanOptions{Paths: []string{filepath.Join(rootA, "Show")}})
	if err != nil {
		t.Fatal(err)
	}
	libraryIntegrationWaitJob(t, ctx, store, targeted.ID, "Completed")

	var surviving int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM items WHERE id = $1`, rootBItemID).Scan(&surviving); err != nil {
		t.Fatal(err)
	}
	if surviving != 1 {
		t.Fatalf("targeted reconciliation cascade-deleted live cross-root descendant %s", rootBItemID)
	}
}
