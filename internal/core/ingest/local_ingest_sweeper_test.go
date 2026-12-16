package ingest

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestDeferProbeOnlyToSweeperSkipsJobsForPureMediaFiles(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	var wakeCount atomic.Int32

	scanner := NewScanner(repo, queue, nil, ScannerConfig{
		Workers:                 2,
		BatchSize:               16,
		DeferProbeOnlyToSweeper: true,
		OnLocalIngestPending:    func() { wakeCount.Add(1) },
	})

	backend := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).UnixNano()
	files := map[string]string{
		"Movies/Dune (2021)/Dune (2021).mkv":                 "fake-mkv-dune",
		"Movies/Arrival (2016)/Arrival (2016).mkv":           "fake-mkv-arrival",
		"Movies/Arrival (2016)/Arrival (2016).en.srt":        "1\n00:00:01,000 --> 00:00:02,000\nHi\n",
		"Movies/Blade Runner (1982)/Blade Runner (1982).mkv": "fake-mkv-br",
	}
	for rel, content := range files {
		if err := backend.Put(rel, []byte(content), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", rel, err)
		}
	}

	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      "movie",
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Upserted != 3 {
		t.Fatalf("Upserted = %d, want 3", stats.Upserted)
	}
	if wakeCount.Load() == 0 {
		t.Fatal("expected OnLocalIngestPending to be called after upserts")
	}

	var localIngestJobs int
	for {
		j, err := queue.ClaimNext(ctx, "w1", []string{jobs.KindAssetLocalIngest}, time.Minute)
		if err != nil || j == nil {
			break
		}
		localIngestJobs++
		_ = queue.Complete(ctx, j.ID, "w1")
	}
	// Only Arrival (which has a walk-discovered .srt sidecar) should enqueue a durable
	// KindAssetLocalIngest job; Dune and Blade Runner are swept via media_assets revision!
	if localIngestJobs != 1 {
		t.Fatalf("KindAssetLocalIngest jobs enqueued = %d, want 1 (only sidecar-bearing asset)", localIngestJobs)
	}
}

func TestPG17AssetLocalIngestSweeperKeysetBatchAndRevisionBump(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)

	var libID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('SweepLib', 'movie', '/media/sweep') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	repo := NewPGRepository(pool)

	assets := []ScannedAsset{
		{
			RelPath:  "Dune (2021).mkv",
			FileSize: 1000,
			MtimeNS:  10,
			Parsed:   ParsePath("movie", "Dune (2021).mkv"),
		},
		{
			RelPath:  "Arrival (2016).mkv",
			FileSize: 2000,
			MtimeNS:  20,
			Parsed:   ParsePath("movie", "Arrival (2016).mkv"),
		},
		{
			RelPath:  "Blade Runner (1982).mkv",
			FileSize: 3000,
			MtimeNS:  30,
			Parsed:   ParsePath("movie", "Blade Runner (1982).mkv"),
		},
	}
	recs, err := repo.UpsertBatch(ctx, libID, IngestBatch{Assets: assets, LibraryWasEmpty: true})
	if err != nil || len(recs) != 3 {
		t.Fatalf("UpsertBatch: len=%d err=%v", len(recs), err)
	}

	var processedIDs []int64
	sweeper := NewAssetLocalIngestSweeper(repo, LocalIngestSweeperConfig{
		BatchSize:   2,
		Concurrency: 1,
		Process: func(_ context.Context, asset PendingLocalIngestAsset) error {
			processedIDs = append(processedIDs, asset.AssetID)
			return nil
		},
	})

	p1, next1, more1, err := sweeper.SweepOnce(ctx, 0)
	if err != nil || p1 != 2 || !more1 || next1 <= 0 {
		t.Fatalf("SweepOnce #1 = (%d, %d, %v, %v), want (2, >0, true, nil)", p1, next1, more1, err)
	}
	p2, _, more2, err := sweeper.SweepOnce(ctx, next1)
	if err != nil || p2 != 1 || more2 {
		t.Fatalf("SweepOnce #2 = (%d, %v, %v), want (1, false, nil)", p2, more2, err)
	}
	p3, _, more3, err := sweeper.SweepOnce(ctx, 0)
	if err != nil || p3 != 0 || more3 {
		t.Fatalf("SweepOnce #3 = (%d, %v, %v), want (0, false, nil)", p3, more3, err)
	}
	if len(processedIDs) != 3 {
		t.Fatalf("processedIDs = %v, want 3 unique assets", processedIDs)
	}

	// Re-upserting one modified asset bumps media_revision -> re-enters pending sweep.
	assets[0].MtimeNS = 99
	if _, err := repo.UpsertBatch(ctx, libID, IngestBatch{Assets: assets[:1]}); err != nil {
		t.Fatalf("rescan UpsertBatch: %v", err)
	}
	p4, _, _, err := sweeper.SweepOnce(ctx, 0)
	if err != nil || p4 != 1 {
		t.Fatalf("SweepOnce after rescan = (%d, %v), want (1, nil)", p4, err)
	}
}
