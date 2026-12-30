package ingest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestSingleTrackLocalIngestSweeperPersistsHintsWithoutJobs(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	var wakeCount atomic.Int32

	scanner := NewScanner(repo, queue, nil, ScannerConfig{
		Workers:              2,
		BatchSize:            16,
		OnLocalIngestPending: func() { wakeCount.Add(1) },
	})

	backend := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).UnixNano()
	files := map[string]string{
		"Movies/Dune (2021)/Dune (2021).mkv":                 "fake-mkv-dune",
		"Movies/Arrival (2016)/Arrival (2016).mkv":           "fake-mkv-arrival",
		"Movies/Arrival (2016)/Arrival (2016).en.srt":        "1\n00:00:01,000 --> 00:00:02,000\nHi\n",
		"Movies/Arrival (2016)/Arrival (2016).nfo":           "<movie><title>Arrival</title></movie>",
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

	// Pure media files must have empty (NULL in PG) local_ingest_hints.
	for _, rel := range []string{
		"1:Movies/Dune (2021)/Dune (2021).mkv",
		"1:Movies/Blade Runner (1982)/Blade Runner (1982).mkv",
	} {
		a := repo.assetsByLibPath[rel]
		if a == nil || !a.LocalIngestHints.IsEmpty() {
			t.Fatalf("pure media asset %s expected empty local_ingest_hints, got %+v", rel, a)
		}
	}

	// Sidecar-bearing asset persists subtitle + NFO hints for AssetLocalIngestSweeper.
	arrival := repo.assetsByLibPath["1:Movies/Arrival (2016)/Arrival (2016).mkv"]
	if arrival == nil || arrival.LocalIngestHints.IsEmpty() {
		t.Fatalf("expected non-empty local_ingest_hints on Arrival, got %+v", arrival)
	}
	payload := PendingLocalIngestAsset{
		AssetID:       arrival.ID,
		LibraryID:     arrival.LibraryID,
		RelPath:       arrival.RelPath,
		MediaRevision: arrival.MediaRevision,
		ProbeSource:   arrival.ProbeSource,
		Hints:         arrival.LocalIngestHints,
	}.ToPayload()
	if !payload.NeedsProbe ||
		!slices.Equal(payload.SidecarSubtitles, []string{"Movies/Arrival (2016)/Arrival (2016).en.srt"}) ||
		len(payload.SidecarItems) != 1 ||
		!slices.Equal(payload.SidecarItems[0].SidecarMetadata, []string{"Movies/Arrival (2016)/Arrival (2016).nfo"}) {
		t.Fatalf("unexpected sweeper payload from hints: %+v", payload)
	}

	// Only Dune and Blade Runner (no local NFO) should enqueue KindMetadataScrape;
	// Arrival's NFO is handled via local_ingest_hints without any jobs-table local-ingest row.
	recent, err := queue.ListRecent(ctx, 20, "", "")
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	if len(recent) != 2 {
		t.Fatalf("enqueued jobs = %d (%+v), want 2 KindMetadataScrape jobs", len(recent), recent)
	}
	for _, j := range recent {
		if j.Kind != jobs.KindMetadataScrape {
			t.Fatalf("unexpected job kind %q in single-track mode", j.Kind)
		}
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

type fakeLocalIngestSweepRow struct {
	asset          PendingLocalIngestAsset
	localIngestRev int32
	nextRetryAt    time.Time
}

type fakeLocalIngestSweepRepo struct {
	mu      sync.Mutex
	now     time.Time
	rows    []*fakeLocalIngestSweepRow
	retries []time.Duration
}

func (r *fakeLocalIngestSweepRepo) ClaimPendingLocalIngestAssets(_ context.Context, afterID int64, limit int) ([]PendingLocalIngestAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []PendingLocalIngestAsset
	for _, row := range r.rows {
		if row.asset.AssetID <= afterID {
			continue
		}
		if row.localIngestRev >= row.asset.MediaRevision {
			continue
		}
		if row.asset.Attempts >= maxLocalIngestAttempts {
			continue
		}
		if !row.nextRetryAt.IsZero() && row.nextRetryAt.After(r.now) {
			continue
		}
		out = append(out, row.asset)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (r *fakeLocalIngestSweepRepo) MarkLocalIngestRevision(_ context.Context, assetID int64, mediaRevision int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range r.rows {
		if row.asset.AssetID == assetID && row.localIngestRev < mediaRevision {
			row.localIngestRev = mediaRevision
			row.asset.Attempts = 0
			row.nextRetryAt = time.Time{}
		}
	}
	return nil
}

func (r *fakeLocalIngestSweepRepo) RecordLocalIngestFailure(_ context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, row := range r.rows {
		if row.asset.AssetID == assetID && row.asset.MediaRevision == mediaRevision {
			r.retries = append(r.retries, retryAfter)
			if retryAfter < 0 {
				row.asset.Attempts = maxLocalIngestAttempts
				row.nextRetryAt = time.Time{}
				continue
			}
			row.asset.Attempts++
			if row.asset.Attempts < maxLocalIngestAttempts && retryAfter > 0 {
				row.nextRetryAt = r.now.Add(retryAfter)
			} else {
				row.nextRetryAt = time.Time{}
			}
		}
	}
	return nil
}

func TestAssetLocalIngestSweeperPermanentErrorStopsImmediately(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	repo := &fakeLocalIngestSweepRepo{
		now: t0,
		rows: []*fakeLocalIngestSweepRow{
			{asset: PendingLocalIngestAsset{AssetID: 11, LibraryID: 1, RelPath: "escape.mkv", MediaRevision: 1}},
		},
	}

	var calls atomic.Int32
	sweeper := NewAssetLocalIngestSweeper(repo, LocalIngestSweeperConfig{
		BatchSize:   8,
		Concurrency: 1,
		Process: func(_ context.Context, _ PendingLocalIngestAsset) error {
			calls.Add(1)
			return jobs.PermanentError(errors.New("outside media root"))
		},
	})

	if _, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil {
		t.Fatalf("SweepOnce #1: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls after first sweep = %d, want 1", got)
	}
	if len(repo.retries) != 1 || repo.retries[0] != jobs.NoRetry {
		t.Fatalf("recorded retries = %v, want [%v]", repo.retries, jobs.NoRetry)
	}

	repo.mu.Lock()
	repo.now = repo.now.Add(24 * time.Hour)
	repo.mu.Unlock()
	if _, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("permanent error must never retry, got calls=%d", got)
	}
}

func TestAssetLocalIngestSweeperRetryBackoffAndCap(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	repo := &fakeLocalIngestSweepRepo{
		now: t0,
		rows: []*fakeLocalIngestSweepRow{
			{asset: PendingLocalIngestAsset{AssetID: 10, LibraryID: 1, RelPath: "corrupt.mkv", MediaRevision: 1}},
		},
	}

	var calls atomic.Int32
	sweeper := NewAssetLocalIngestSweeper(repo, LocalIngestSweeperConfig{
		BatchSize:   8,
		Concurrency: 1,
		Process: func(_ context.Context, _ PendingLocalIngestAsset) error {
			calls.Add(1)
			return errors.New("corrupt container header")
		},
	})

	wantDelays := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 60 * time.Minute, 0}
	for attempt := 0; attempt < maxLocalIngestAttempts; attempt++ {
		processed, _, _, err := sweeper.SweepOnce(ctx, 0)
		if err != nil || processed != 0 {
			t.Fatalf("attempt %d: SweepOnce = (%d, %v), want (0, nil)", attempt+1, processed, err)
		}
		if got := int(calls.Load()); got != attempt+1 {
			t.Fatalf("attempt %d: calls = %d, want %d", attempt+1, got, attempt+1)
		}
		if delay := repo.retries[attempt]; delay != wantDelays[attempt] {
			t.Fatalf("attempt %d: retry delay = %v, want %v", attempt+1, delay, wantDelays[attempt])
		}
		// Immediately re-sweeping before backoff elapses must NOT retry the corrupt file.
		if _, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil {
			t.Fatalf("backoff check SweepOnce: %v", err)
		}
		if got := int(calls.Load()); got != attempt+1 {
			t.Fatalf("attempt %d: retried before backoff elapsed (calls=%d)", attempt+1, got)
		}
		if wantDelays[attempt] > 0 {
			repo.mu.Lock()
			repo.now = repo.now.Add(wantDelays[attempt])
			repo.mu.Unlock()
		}
	}

	// After 5 attempts, even advancing the clock far into the future must NOT retry.
	repo.mu.Lock()
	repo.now = repo.now.Add(24 * time.Hour)
	repo.mu.Unlock()
	if _, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil {
		t.Fatalf("post-cap SweepOnce: %v", err)
	}
	if got := int(calls.Load()); got != maxLocalIngestAttempts {
		t.Fatalf("post-cap calls = %d, want %d (corrupt file must not loop infinitely)", got, maxLocalIngestAttempts)
	}
}

func TestAssetLocalIngestSweeperPlaybackPressureMidBatchCursorSafety(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
	repo := &fakeLocalIngestSweepRepo{now: t0}
	for id := int64(10); id <= 60; id += 10 {
		repo.rows = append(repo.rows, &fakeLocalIngestSweepRow{
			asset: PendingLocalIngestAsset{AssetID: id, LibraryID: 1, RelPath: "f.mkv", MediaRevision: 1},
		})
	}

	var (
		pressure atomic.Bool
		tripped  atomic.Bool
		mu       sync.Mutex
		seen     []int64
	)
	sweeper := NewAssetLocalIngestSweeper(repo, LocalIngestSweeperConfig{
		BatchSize:        6,
		Concurrency:      2,
		PlaybackPressure: pressure.Load,
		Process: func(_ context.Context, asset PendingLocalIngestAsset) error {
			mu.Lock()
			seen = append(seen, asset.AssetID)
			n := len(seen)
			mu.Unlock()
			// Trigger playback pressure once mid-batch after 2 items begin processing.
			if n >= 2 && tripped.CompareAndSwap(false, true) {
				pressure.Store(true)
			}
			time.Sleep(5 * time.Millisecond)
			return nil
		},
	})

	processed1, next1, more1, err := sweeper.SweepOnce(ctx, 0)
	if err != nil {
		t.Fatalf("SweepOnce #1: %v", err)
	}
	if !more1 {
		t.Fatalf("expected more=true after mid-batch pressure stop, got false (processed=%d next=%d)", processed1, next1)
	}
	if processed1 >= 6 {
		t.Fatalf("expected mid-batch stop before all 6 items, processed=%d", processed1)
	}
	// next1 must never advance past the highest actually-processed AssetID.
	mu.Lock()
	maxSeen1 := slices.Max(seen)
	mu.Unlock()
	if next1 > maxSeen1 {
		t.Fatalf("cursor advanced past processed items: nextAfterID=%d > maxSeen=%d", next1, maxSeen1)
	}

	// Clear pressure and resume strictly from next1: every remaining asset must be processed with zero skips!
	pressure.Store(false)
	processed2, _, _, err := sweeper.SweepOnce(ctx, next1)
	if err != nil {
		t.Fatalf("SweepOnce #2: %v", err)
	}
	if processed1+processed2 != 6 {
		t.Fatalf("total processed = %d + %d = %d, want 6 (some assets were skipped!)", processed1, processed2, processed1+processed2)
	}
	mu.Lock()
	slices.Sort(seen)
	got := slices.Clone(seen)
	mu.Unlock()
	want := []int64{10, 20, 30, 40, 50, 60}
	if !slices.Equal(got, want) {
		t.Fatalf("processed asset IDs = %v, want %v", got, want)
	}
}

func TestDeferMetadataScrapeToSweeperSkipsMetadataScrapeJobs(t *testing.T) {
	ctx := context.Background()
	repo := newMemoryRepo()
	queue := newRecordingJobQueue()
	var metaWakeCount atomic.Int32

	scanner := NewScanner(repo, queue, nil, ScannerConfig{
		Workers:                      2,
		BatchSize:                    16,
		DeferMetadataScrapeToSweeper: true,
		OnMetadataScrapePending:      func() { metaWakeCount.Add(1) },
	})

	backend := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC).UnixNano()
	files := map[string]string{
		"TV/Andor (2022)/Season 01/Andor - S01E01.mkv": "fake-ep1",
		"TV/Andor (2022)/Season 01/Andor - S01E02.mkv": "fake-ep2",
		"TV/Severance (2022)/tvshow.nfo":               "<tvshow><title>Severance</title></tvshow>",
		"TV/Severance (2022)/Season 01/S01E01.mkv":     "fake-sev1",
	}
	for rel, content := range files {
		if err := backend.Put(rel, []byte(content), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", rel, err)
		}
	}

	stats, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindTV,
		Backend:   backend,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	if stats.Upserted != 3 {
		t.Fatalf("Upserted = %d, want 3", stats.Upserted)
	}
	if metaWakeCount.Load() == 0 {
		t.Fatal("expected OnMetadataScrapePending to be invoked")
	}

	// Zero KindMetadataScrape jobs should be enqueued; only Severance's local tvshow.nfo
	// sidecar should enqueue a KindSidecarImport job.
	var metaScrapeJobs, sidecarImportJobs int
	for {
		j, err := queue.ClaimNext(ctx, "w1", []string{jobs.KindMetadataScrape, jobs.KindSidecarImport}, time.Minute)
		if err != nil || j == nil {
			break
		}
		switch j.Kind {
		case jobs.KindMetadataScrape:
			metaScrapeJobs++
		case jobs.KindSidecarImport:
			sidecarImportJobs++
		}
		_ = queue.Complete(ctx, j.ID, "w1")
	}
	if metaScrapeJobs != 0 {
		t.Fatalf("KindMetadataScrape jobs = %d, want 0 when DeferMetadataScrapeToSweeper=true", metaScrapeJobs)
	}
	if sidecarImportJobs != 1 {
		t.Fatalf("KindSidecarImport jobs = %d, want 1 (for tvshow.nfo)", sidecarImportJobs)
	}
}

func TestClaimPendingLocalIngestAssetsUsesLiteralPartialIndexPredicate(t *testing.T) {
	if maxLocalIngestAttempts != 5 {
		t.Fatalf("maxLocalIngestAttempts = %d, want 5 to match partial index", maxLocalIngestAttempts)
	}
	if !strings.Contains(claimPendingLocalIngestAssetsSQL, "ma.local_ingest_attempts < 5") {
		t.Fatalf("expected literal partial-index predicate in SQL:\n%s", claimPendingLocalIngestAssetsSQL)
	}
	if !strings.Contains(claimPendingLocalIngestAssetsSQL, "ma.local_ingest_hints") {
		t.Fatalf("expected claimPendingLocalIngestAssetsSQL to select ma.local_ingest_hints:\n%s", claimPendingLocalIngestAssetsSQL)
	}
	if !strings.Contains(claimPendingLocalIngestAssetsSQL, "ma.file_size") {
		t.Fatalf("expected claimPendingLocalIngestAssetsSQL to select ma.file_size:\n%s", claimPendingLocalIngestAssetsSQL)
	}
	if strings.Contains(claimPendingLocalIngestAssetsSQL, "$3") {
		t.Fatalf("claimPendingLocalIngestAssetsSQL must not parameterize attempts threshold:\n%s", claimPendingLocalIngestAssetsSQL)
	}
	if !strings.Contains(markLocalIngestRevisionSQL, "local_ingest_hints         = NULL") {
		t.Fatalf("expected markLocalIngestRevisionSQL to clear local_ingest_hints:\n%s", markLocalIngestRevisionSQL)
	}

	// Verify PendingLocalIngestAsset.ToPayload forwards FileSize, ProbeSource, and SidecarStamps.
	stamps := map[string]SidecarFileStamp{
		"Dune (2021).en.srt": {Size: 4096, MtimeNS: 123456789},
	}
	p := PendingLocalIngestAsset{
		AssetID:       7,
		LibraryID:     2,
		ItemID:        99,
		RelPath:       "Dune (2021).mkv",
		FileSize:      1_234_567,
		MediaRevision: 3,
		ProbeSource:   probe.SourceRust,
		Hints: AssetLocalIngestHints{
			SidecarSubtitles: []string{"Dune (2021).en.srt"},
			SidecarStamps:    stamps,
		},
	}.ToPayload()
	if p.FileSize != 1_234_567 || p.ProbeSource != probe.SourceRust || p.NeedsProbe ||
		p.SidecarStamps["Dune (2021).en.srt"] != (SidecarFileStamp{Size: 4096, MtimeNS: 123456789}) {
		t.Fatalf("unexpected ToPayload forwarding: %+v", p)
	}
}

func TestBuildProbedPlayableSegmentsOrderingAndReprobe(t *testing.T) {
	// F-P1-11 SQL contract: loadAssetProbeSegmentsSQL must join catalog_orderings.
	if !strings.Contains(loadAssetProbeSegmentsSQL, "FROM catalog_orderings o") ||
		!strings.Contains(loadAssetProbeSegmentsSQL, "FOR UPDATE OF ps") {
		t.Fatalf("loadAssetProbeSegmentsSQL missing catalog_orderings join or FOR UPDATE OF ps:\n%s", loadAssetProbeSegmentsSQL)
	}

	// 1. Multi-episode segments must be ordered by catalog_orderings (group_num, item_num)
	// even when version_id order is inverted (e.g. ep1 created with higher version_id than ep2).
	chapters := []probe.ChapterFacts{
		{StartMS: 0, EndMS: 1_200_000, Title: "Episode 1"},
		{StartMS: 1_200_000, EndMS: 2_600_000, Title: "Episode 2"},
	}
	multiSegs := []probeSegRow{
		{versionID: 100, partIndex: 0, startMS: 0, endMS: 0, hasOrder: true, groupNum: 1, itemNum: 2},
		{versionID: 200, partIndex: 0, startMS: 0, endMS: 0, hasOrder: true, groupNum: 1, itemNum: 1},
	}
	gotMulti := buildProbedPlayableSegments(42, 0, 2_600_000, chapters, multiSegs)
	if len(gotMulti) != 2 {
		t.Fatalf("multi-episode segments = %+v, want 2 rows", gotMulti)
	}
	// Returned rows are sorted by VersionID ASC for lock ordering, so version 100 (ep2) is index 0
	// and version 200 (ep1) is index 1, with ep1 getting [0, 1_200_000] and ep2 getting [1_200_000, 2_600_000].
	if gotMulti[0].VersionID != 100 || gotMulti[0].StartMS != 1_200_000 || gotMulti[0].EndMS != 2_600_000 {
		t.Fatalf("ep2 (version 100) window = [%d, %d], want [1200000, 2600000]", gotMulti[0].StartMS, gotMulti[0].EndMS)
	}
	if gotMulti[1].VersionID != 200 || gotMulti[1].StartMS != 0 || gotMulti[1].EndMS != 1_200_000 {
		t.Fatalf("ep1 (version 200) window = [%d, %d], want [0, 1200000]", gotMulti[1].StartMS, gotMulti[1].EndMS)
	}

	// 2. Reprobe updates existing single-segment full-asset end_ms when duration changes.
	singleReprobe := buildProbedPlayableSegments(42, 100_000, 125_000, nil, []probeSegRow{
		{versionID: 10, partIndex: 0, startMS: 0, endMS: 100_000},
	})
	if len(singleReprobe) != 1 || singleReprobe[0].StartMS != 0 || singleReprobe[0].EndMS != 125_000 {
		t.Fatalf("single-segment reprobe = %+v, want [0, 125000]", singleReprobe)
	}

	// 3. Custom trimmed single-segment window must NOT be overwritten on reprobe.
	customTrimmed := buildProbedPlayableSegments(42, 100_000, 125_000, nil, []probeSegRow{
		{versionID: 10, partIndex: 0, startMS: 5_000, endMS: 95_000},
	})
	if len(customTrimmed) != 0 {
		t.Fatalf("custom trimmed segment overwritten on reprobe: %+v", customTrimmed)
	}

	// 4. Contiguous multi-episode full-asset partition updates on reprobe when duration changes.
	reprobeMulti := buildProbedPlayableSegments(42, 2_600_000, 2_800_000, []probe.ChapterFacts{
		{StartMS: 0, EndMS: 1_300_000},
		{StartMS: 1_300_000, EndMS: 2_800_000},
	}, []probeSegRow{
		{versionID: 100, partIndex: 0, startMS: 1_200_000, endMS: 2_600_000, hasOrder: true, groupNum: 1, itemNum: 2},
		{versionID: 200, partIndex: 0, startMS: 0, endMS: 1_200_000, hasOrder: true, groupNum: 1, itemNum: 1},
	})
	if len(reprobeMulti) != 2 || reprobeMulti[0].StartMS != 1_300_000 || reprobeMulti[0].EndMS != 2_800_000 ||
		reprobeMulti[1].StartMS != 0 || reprobeMulti[1].EndMS != 1_300_000 {
		t.Fatalf("multi-episode reprobe = %+v", reprobeMulti)
	}
}

func TestMarkDeferredMetadataScrapeProtectsSeriesAndSeasonLocalSidecars(t *testing.T) {
	ctx := context.Background()
	repo := &bindingInspectRepo{memoryRepo: newMemoryRepo()}
	queue := newRecordingJobQueue()
	scanner := NewScanner(repo, queue, nil, ScannerConfig{
		Workers:                      2,
		BatchSize:                    16,
		DeferMetadataScrapeToSweeper: true,
	})

	backend := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC).UnixNano()
	for rel, body := range map[string]string{
		"TV/Severance (2022)/tvshow.nfo":                    "<tvshow><title>Severance</title></tvshow>",
		"TV/Severance (2022)/Season 01/season.nfo":          "<season><title>Season 1</title></season>",
		"TV/Severance (2022)/Season 01/S01E01.mkv":          "ep-sev-1",
		"TV/Andor (2022)/Season 01/Andor - S01E01.mkv":      "ep-andor-1",
		"TV/Shogun (2024)/season01-poster.jpg":              "fake-jpg-bytes",
		"TV/Shogun (2024)/Season 01/Shogun - S01E01.mkv":    "ep-shogun-1",
	} {
		if err := backend.Put(rel, []byte(body), t0, ""); err != nil {
			t.Fatalf("Put(%s): %v", rel, err)
		}
	}

	if _, err := scanner.ScanLibrary(ctx, LibraryTarget{
		LibraryID: 1,
		Kind:      LibraryKindTV,
		Backend:   backend,
	}); err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}

	var allAssets []ScannedAsset
	for _, b := range repo.batches {
		allAssets = append(allAssets, b.Assets...)
	}
	if len(allAssets) != 3 {
		t.Fatalf("len(allAssets) = %d, want 3", len(allAssets))
	}

	graph := buildIngestBatchGraph(allAssets)
	markDeferredMetadataScrape(graph.items, allAssets)
	pendingByKey := make(map[string]bool, len(graph.items))
	for _, it := range graph.items {
		pendingByKey[it.CanonicalKey] = it.MetadataScrapePending
	}

	var sevParsed, andorParsed, shogunParsed ParsedMedia
	for _, a := range allAssets {
		switch {
		case strings.Contains(a.RelPath, "Severance"):
			sevParsed = a.Parsed
		case strings.Contains(a.RelPath, "Andor"):
			andorParsed = a.Parsed
		case strings.Contains(a.RelPath, "Shogun"):
			shogunParsed = a.Parsed
		}
	}

	// Severance has local tvshow.nfo and season.nfo -> series & season MUST NOT be pending scrape.
	if pendingByKey[sevParsed.SeriesCanonicalKey] {
		t.Fatalf("Severance series (%s) marked MetadataScrapePending=true despite local tvshow.nfo", sevParsed.SeriesCanonicalKey)
	}
	if pendingByKey[sevParsed.SeasonCanonicalKey] {
		t.Fatalf("Severance season (%s) marked MetadataScrapePending=true despite local season.nfo", sevParsed.SeasonCanonicalKey)
	}

	// Shogun has season01-poster.jpg only -> season protected, series & episode still pending scrape.
	if !pendingByKey[shogunParsed.SeriesCanonicalKey] {
		t.Fatalf("Shogun series (%s) expected MetadataScrapePending=true", shogunParsed.SeriesCanonicalKey)
	}
	if pendingByKey[shogunParsed.SeasonCanonicalKey] {
		t.Fatalf("Shogun season (%s) marked MetadataScrapePending=true despite local season01-poster.jpg", shogunParsed.SeasonCanonicalKey)
	}
	if !pendingByKey[shogunParsed.CanonicalKey] {
		t.Fatalf("Shogun episode (%s) expected MetadataScrapePending=true without episode NFO", shogunParsed.CanonicalKey)
	}

	// Andor has zero local sidecars -> series, season, and episode all pending scrape.
	for _, key := range []string{andorParsed.SeriesCanonicalKey, andorParsed.SeasonCanonicalKey, andorParsed.CanonicalKey} {
		if !pendingByKey[key] {
			t.Fatalf("Andor key %q expected MetadataScrapePending=true", key)
		}
	}
}

func TestSyncProbeChapterPromotionAndContainerMarkerStripping(t *testing.T) {
	encoded, err := encodeScannedAssetChapters(&ScannedAsset{
		Facts: probe.AssetFacts{
			Chapters: []probe.ChapterFacts{
				{StartMS: 0, EndMS: 90_000, Title: "Opening"},
				{StartMS: 90_000, EndMS: 1_200_000, Title: "Main"},
				{StartMS: 1_200_000, EndMS: 1_300_000, Title: "End Credits"},
			},
		},
	})
	if err != nil {
		t.Fatalf("encodeScannedAssetChapters: %v", err)
	}
	decoded, err := pg.DecodeAssetMarkers([]byte(encoded))
	if err != nil {
		t.Fatalf("DecodeAssetMarkers: %v", err)
	}
	var sawIntro, sawCredits bool
	for _, m := range decoded {
		if m.Kind == "intro" && m.Source == "container" && m.StartMS == 0 && m.EndMS == 90_000 {
			sawIntro = true
		}
		if m.Kind == "credits" && m.Source == "container" && m.StartMS == 1_200_000 && m.EndMS == 1_300_000 {
			sawCredits = true
		}
	}
	if !sawIntro || !sawCredits {
		t.Fatalf("encodeScannedAssetChapters did not promote Opening/End Credits: %+v", decoded)
	}

	if !hasContainerMarkers(decoded) {
		t.Fatal("hasContainerMarkers expected true for promoted container markers")
	}
	if hasContainerMarkers([]pg.AssetMarkerJSON{{Kind: "intro", Source: "manual"}}) {
		t.Fatal("hasContainerMarkers expected false for manual-only markers")
	}

	// Verify bulkUpsertMediaAssetsSQL strips ALL source='container' markers (not only kind='chapter').
	if strings.Contains(bulkUpsertMediaAssetsSQL, "old_t.m->>'kind' = 'chapter' AND COALESCE(old_t.m->>'source', 'auto') = 'container'") {
		t.Fatalf("bulkUpsertMediaAssetsSQL must strip all source='container' markers, not only kind='chapter'")
	}
	if !strings.Contains(bulkUpsertMediaAssetsSQL, "WHERE COALESCE(old_t.m->>'source', 'auto') <> 'container'") {
		t.Fatalf("bulkUpsertMediaAssetsSQL missing full source='container' strip predicate")
	}
}

