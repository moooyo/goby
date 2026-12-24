package handlers

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestSubtitleExtractHandlerSkipsEmptyPayload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	q := jobs.NewPGQueue(pgtest.Open(t))
	runner := jobs.NewRunner(q, jobs.RunnerConfig{
		NodeID:              "test-node",
		Concurrency:         1,
		FallbackInterval:    10 * time.Millisecond,
		MaintenanceInterval: time.Hour,
		RetryBaseDelay:      time.Millisecond,
	})

	var targetResolverCalls atomic.Int32
	sentinelErr := errors.New("stop-after-target-resolution")

	RegisterAll(Deps{
		NodeID:    "test-node",
		Runner:    runner,
		Blobs:     blob.NewMemoryStore(),
		Subtitles: media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blob.NewMemoryStore()}),
		TargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			if libraryID == 7 {
				targetResolverCalls.Add(1)
			}
			return ingest.LibraryTarget{}, jobs.PermanentError(sentinelErr)
		},
	})

	runner.Start(ctx)
	defer runner.Stop()

	// Payload with no sidecars and no embedded streams must complete
	// immediately without resolving library storage.
	emptyID, inserted, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "asset:10:rev:1",
		Payload: map[string]any{
			"library_id":     7,
			"asset_id":       10,
			"rel_path":       "Empty.mkv",
			"media_revision": 1,
		},
		MaxAttempts: 1,
	})
	if err != nil || !inserted {
		t.Fatalf("enqueue empty subtitle_extract: inserted=%v err=%v", inserted, err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		list, err := q.ListRecent(ctx, 20, jobs.StateDone, jobs.KindSubtitleExtract)
		if err == nil {
			for _, j := range list {
				if j.ID == emptyID {
					if calls := targetResolverCalls.Load(); calls != 0 {
						t.Fatalf("empty payload invoked TargetResolver %d times, want 0", calls)
					}
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d did not reach state %q in time", emptyID, jobs.StateDone)
}

type stubExtSubStore struct {
	mu   sync.Mutex
	subs map[int64][]media.ExternalSubtitleRecord
}

func (s *stubExtSubStore) ReplaceSidecarSubtitles(_ context.Context, assetID int64, _ int32, _ string, subs []media.ExternalSubtitleRecord) (bool, error) {
	s.mu.Lock()
	if s.subs == nil {
		s.subs = make(map[int64][]media.ExternalSubtitleRecord)
	}
	s.subs[assetID] = append([]media.ExternalSubtitleRecord(nil), subs...)
	s.mu.Unlock()
	return true, nil
}

func TestAssetLocalIngestCoalescesSubtitlesAndSidecarNFO(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool := pgtest.Open(t)
	var libID, itemID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('LocalIngestLib', 'movie', 'file:///tmp/local') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title) VALUES ($1, 'movie', 'movie:arrival:2016', 'Arrival', 'arrival') RETURNING id`, libID).Scan(&itemID); err != nil {
		t.Fatalf("insert item: %v", err)
	}

	mem := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC).UnixNano()
	_ = mem.Put("Arrival (2016)/Arrival.mkv", []byte("media-bytes"), t0, "")
	_ = mem.Put("Arrival (2016)/Arrival.en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), t0, "")
	_ = mem.Put("Arrival (2016)/Arrival.nfo", []byte("<movie><title>Arrival Coalesced</title><year>2016</year><plot>First contact.</plot></movie>"), t0, "")

	q := jobs.NewPGQueue(pool)
	runner := jobs.NewRunner(q, jobs.RunnerConfig{
		NodeID:              "test-node",
		Concurrency:         1,
		FallbackInterval:    10 * time.Millisecond,
		MaintenanceInterval: time.Hour,
		RetryBaseDelay:      time.Millisecond,
	})

	blobs := blob.NewMemoryStore()
	metaSvc := metadata.NewService(metadata.NewPGRepository(pool), blobs)
	subStore := &stubExtSubStore{}

	var (
		deltaMu sync.Mutex
		deltas  []catalog.CatalogDelta
	)
	var targetCalls atomic.Int32

	RegisterAll(Deps{
		NodeID:                "test-node",
		Runner:                runner,
		Blobs:                 blobs,
		Metadata:              metaSvc,
		ExternalSubtitleStore: subStore,
		Subtitles:             media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blobs}),
		Notifier: catalog.CatalogNotifierFunc(func(_ context.Context, d catalog.CatalogDelta) {
			deltaMu.Lock()
			deltas = append(deltas, d)
			deltaMu.Unlock()
		}),
		TargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			targetCalls.Add(1)
			return ingest.LibraryTarget{LibraryID: libraryID, Kind: ingest.LibraryKindMovie, Backend: mem}, nil
		},
	})

	runner.Start(ctx)
	defer runner.Stop()

	jobID, inserted, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindAssetLocalIngest,
		ResourceKey: "asset:42:rev:1",
		Payload: ingest.AssetLocalIngestPayload{
			LibraryID:        libID,
			AssetID:          42,
			ItemID:           itemID,
			RelPath:          "Arrival (2016)/Arrival.mkv",
			MediaRevision:    1,
			SidecarSubtitles: []string{"Arrival (2016)/Arrival.en.srt"},
			SidecarItems: []ingest.MetadataImportPayload{{
				LibraryID:         libID,
				ItemID:            itemID,
				CanonicalKey:      "movie:arrival:2016",
				Kind:              ingest.ItemKindMovie,
				RelPath:           "Arrival (2016)/Arrival.mkv",
				SidecarMetadata:   []string{"Arrival (2016)/Arrival.nfo"},
				SidecarHintsKnown: true,
			}},
		},
		MaxAttempts: 1,
	})
	if err != nil || !inserted {
		t.Fatalf("enqueue asset_local_ingest: inserted=%v err=%v", inserted, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, err := q.ListRecent(ctx, 20, jobs.StateDone, jobs.KindAssetLocalIngest)
		if err == nil {
			for _, j := range list {
				if j.ID == jobID {
					if got := targetCalls.Load(); got != 1 {
						t.Fatalf("TargetResolver calls = %d, want 1", got)
					}
					subStore.mu.Lock()
					gotSubs := len(subStore.subs[42])
					subStore.mu.Unlock()
					if gotSubs != 1 {
						t.Fatalf("extracted sidecar subtitles = %d, want 1", gotSubs)
					}
					stored, err := metaSvc.Get(ctx, itemID)
					if err != nil || stored.Canonical.Title != "Arrival Coalesced" {
						t.Fatalf("imported sidecar metadata = (%+v, %v), want Title='Arrival Coalesced'", stored, err)
					}
					deltaMu.Lock()
					gotDeltas := len(deltas)
					deltaMu.Unlock()
					if gotDeltas != 1 {
						t.Fatalf("CatalogDelta notifications = %d, want 1 consolidated notification", gotDeltas)
					}
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %d did not reach state %q in time", jobID, jobs.StateDone)
}

func TestPG17SidecarReconciliationPreservesManualSubtitles(t *testing.T) {
	pool := pgtest.Open(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var libID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', '/media/movies') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}

	const rel, sub = "Film (2024).mkv", "Film (2024).en.default.srt"
	const mediaBytes = "synthetic media"
	mem := storage.NewMemoryBackend()
	defer mem.Close()
	put := func(path, contents string, mtime int64) {
		t.Helper()
		if err := mem.Put(path, []byte(contents), mtime, ""); err != nil {
			t.Fatal(err)
		}
	}
	put(rel, mediaBytes, 1)
	put(sub, "1\n00:00:01,000 --> 00:00:02,000\nFirst\n", 1)
	target := ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: mem}
	q := jobs.NewPGQueue(pool)
	repo := ingest.NewPGRepository(pool)
	scanner := ingest.NewScanner(repo, q, nil, ingest.ScannerConfig{DeferMetadataScrapeToSweeper: true})
	fullScan := func() {
		t.Helper()
		if _, err := scanner.ScanLibrary(ctx, target); err != nil {
			t.Fatal(err)
		}
	}
	deltaScan := func(changed, deleted []string) ingest.ScanStats {
		t.Helper()
		stats, err := scanner.ScanDelta(ctx, ingest.DeltaTarget{
			LibraryID: libID, Kind: target.Kind, Backend: mem, ChangedPaths: changed, DeletedPaths: deleted,
		})
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}
	fullScan()
	var assetID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM media_assets WHERE library_id = $1 AND rel_path = $2`, libID, rel).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	blobs := blob.NewMemoryStore()
	manualKey, _, err := blobs.Put(ctx, strings.NewReader("manual translation"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.NewPGRepository(pool).AddExternalSubtitleStream(ctx, assetID, catalog.MediaStream{
		Codec: "srt", Language: "fr", Title: "Manual", BlobKey: manualKey, IsDefault: true,
	}); err != nil {
		t.Fatal(err)
	}
	store := media.NewPGExternalSubtitleStore(pool)
	runner := jobs.NewRunner(q, jobs.RunnerConfig{NodeID: "subtitle-test", Concurrency: 1, FallbackInterval: 10 * time.Millisecond})
	RegisterAll(Deps{
		Runner: runner, Blobs: blobs, ExternalSubtitleStore: store,
		Subtitles:      media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blobs}),
		TargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) { return target, nil },
	})
	drain := func(kind string, count int) {
		t.Helper()
		runner.Start(ctx)
		defer runner.Stop()
		for ctx.Err() == nil {
			list, err := q.ListRecent(ctx, 10, "", kind)
			if err != nil {
				t.Fatal(err)
			}
			done := 0
			for _, j := range list {
				if j.State == jobs.StateFailed {
					t.Fatalf("%s failed: %s", kind, j.LastError)
				}
				if j.State == jobs.StateDone {
					done++
				}
			}
			if done == count {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d %s jobs", count, kind)
	}
	readStreams := func(wantSidecars, wantEmbedded int) (revision int32, digest, sidecarKey string) {
		t.Helper()
		var raw []byte
		if err := pool.QueryRow(ctx, `SELECT media_revision, sidecar_digest, streams FROM media_assets WHERE id = $1`, assetID).
			Scan(&revision, &digest, &raw); err != nil {
			t.Fatal(err)
		}
		streams, err := pg.DecodeAssetStreams(raw)
		if err != nil {
			t.Fatal(err)
		}
		var manual, sidecars, embedded int
		indices := make(map[int32]bool)
		for _, st := range streams {
			if indices[st.StreamIndex] {
				t.Fatalf("duplicate subtitle stream index: %+v", streams)
			}
			indices[st.StreamIndex] = true
			switch {
			case st.FromSidecar && st.IsExternal && !st.IsDefault && st.BlobKey != "":
				sidecars++
				sidecarKey = st.BlobKey
			case st.IsExternal && !st.FromSidecar && st.IsDefault && st.BlobKey == manualKey && st.Title == "Manual":
				manual++
			case !st.IsExternal && !st.FromSidecar && st.StreamIndex == 2 && st.Codec == "srt":
				embedded++
			}
		}
		if manual != 1 || sidecars != wantSidecars || embedded != wantEmbedded || len(streams) != 1+wantSidecars+wantEmbedded {
			t.Fatalf("unexpected streams: %+v", streams)
		}
		return revision, ingest.SubtitleSidecarDigest(digest), sidecarKey
	}

	drain(jobs.KindAssetLocalIngest, 1)
	rev, oldDigest, oldKey := readStreams(1, 0)
	if updated, _, err := repo.UpdateAssetProbeFacts(ctx, assetID, rev, probe.AssetFacts{
		Container: "mkv", ProbeSource: probe.SourceRust,
		Streams: []probe.StreamFacts{{Index: 2, Kind: probe.KindSubtitle, Codec: "srt"}},
	}); err != nil || !updated {
		t.Fatalf("update probe facts: %v, %v", updated, err)
	}
	readStreams(1, 1)

	put(sub, "1\n00:00:01,000 --> 00:00:02,000\nUpdated\n", 2)
	deltaScan([]string{sub}, nil)
	if updated, err := store.ReplaceSidecarSubtitles(ctx, assetID, rev, oldDigest, nil); err != nil || updated {
		t.Fatalf("outdated subtitle snapshot published: %v, %v", updated, err)
	}
	// An NFO-only change must not supersede the queued subtitle snapshot.
	const nfo = "Film (2024).nfo"
	put(nfo, "<movie><title>Film</title></movie>", 2)
	deltaScan([]string{nfo}, nil)
	drain(jobs.KindSubtitleExtract, 1)
	_, _, rootKey := readStreams(1, 1)
	if rootKey == oldKey {
		t.Fatal("changed sidecar was not published")
	}

	move := func(from, to string, mtime int64) {
		t.Helper()
		if err := mem.Delete(from); err != nil {
			t.Fatal(err)
		}
		put(to, mediaBytes, mtime)
		stats := deltaScan([]string{to}, []string{from})
		if stats.Relocated != 1 || stats.Upserted != 0 || stats.MarkedMissing != 0 {
			t.Fatalf("expected an in-place move: %+v", stats)
		}
		var path string
		var movedRev int32
		if err := pool.QueryRow(ctx, `SELECT rel_path, media_revision FROM media_assets WHERE id = $1`, assetID).Scan(&path, &movedRev); err != nil {
			t.Fatal(err)
		}
		if path != to || movedRev != rev {
			t.Fatalf("move changed identity: path=%q revision=%d, want %q at revision %d", path, movedRev, to, rev)
		}
	}
	// Only notify media paths. Old sidecars must go away in the new directory,
	// and the root media notice must discover them again when it moves back.
	const archive = "Archive/Film (2024).mkv"
	move(rel, archive, 3)
	drain(jobs.KindSubtitleExtract, 2)
	readStreams(0, 1)
	const unrelated = "Unnotified (2024).mkv"
	put(unrelated, "not part of the move", 4)
	move(archive, rel, 4)
	drain(jobs.KindSubtitleExtract, 3)
	if _, _, key := readStreams(1, 1); key != rootKey {
		t.Fatal("move back did not discover the root sidecar")
	}
	if err := mem.Delete(unrelated); err != nil {
		t.Fatal(err)
	}

	if err := mem.Delete(sub); err != nil {
		t.Fatal(err)
	}
	deltaScan(nil, []string{sub})
	drain(jobs.KindSubtitleExtract, 4)
	readStreams(0, 1)

	put(rel, "replaced media", 5)
	fullScan()
	newRev, digest, _ := readStreams(0, 0)
	if newRev != rev+1 {
		t.Fatalf("replacement revision = %d, want %d", newRev, rev+1)
	}
	if updated, err := store.ReplaceSidecarSubtitles(ctx, assetID, rev, digest, []media.ExternalSubtitleRecord{{BlobKey: oldKey}}); err != nil || updated {
		t.Fatalf("outdated media revision published subtitles: %v, %v", updated, err)
	}
}

type countingAssetResolver struct {
	meta    media.AssetMeta
	backend storage.Backend
	calls   atomic.Int64
}

func (r *countingAssetResolver) ResolveAsset(context.Context, int64) (media.AssetMeta, storage.Backend, error) {
	r.calls.Add(1)
	return r.meta, r.backend, nil
}

type stubLocalIngestProber struct {
	facts probe.AssetFacts
}

func (p *stubLocalIngestProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	return p.facts, nil
}

type stubLocalIngestProbeRepo struct {
	itemIDs []int64
}

func (r *stubLocalIngestProbeRepo) UpdateAssetProbeFacts(context.Context, int64, int32, probe.AssetFacts) (bool, []int64, error) {
	return true, r.itemIDs, nil
}

func (r *stubLocalIngestProbeRepo) MarkAssetProbeFailed(context.Context, int64, int32) (bool, error) {
	return true, nil
}

func TestRunAssetLocalIngestSingleResolveAndMarkerDelegation(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	resolver := &countingAssetResolver{
		meta: media.AssetMeta{
			AssetID:       77,
			LibraryID:     3,
			ItemID:        501,
			RelPath:       "clip.mkv",
			MediaRevision: 2,
			ProbeSource:   probe.SourcePending,
		},
		backend: mem,
	}
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober: &stubLocalIngestProber{
			facts: probe.AssetFacts{
				Container:   "mkv",
				DurationMS:  90_000,
				ProbeSource: probe.SourceRust,
				Chapters:    []probe.ChapterFacts{{StartMS: 0, EndMS: 90_000, Title: "Main"}},
			},
		},
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{501}},
		AssetResolver: resolver,
	})

	var markCalls atomic.Int64
	deps := Deps{
		AssetResolver: resolver,
		Analyzer:      analyzer,
		LocalIngestMarker: func(context.Context, int64, int32) error {
			markCalls.Add(1)
			return nil
		},
	}

	payload := ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       77,
		ItemID:        501,
		RelPath:       "clip.mkv",
		MediaRevision: 2,
		NeedsProbe:    true,
	}

	// Standalone job path: resolves once (no post-probe re-resolve) and marks once.
	if err := RunAssetLocalIngest(ctx, deps, payload); err != nil {
		t.Fatalf("RunAssetLocalIngest (job path): %v", err)
	}
	if got := resolver.calls.Load(); got != 1 {
		t.Fatalf("ResolveAsset calls = %d, want 1", got)
	}
	if got := markCalls.Load(); got != 1 {
		t.Fatalf("LocalIngestMarker calls (job path) = %d, want 1", got)
	}

	// Sweeper path (LocalIngestMarker nil because sweeper.processOne marks once): 0 marker calls inside RunAssetLocalIngest.
	sweepDeps := deps
	sweepDeps.LocalIngestMarker = nil
	if err := RunAssetLocalIngest(ctx, sweepDeps, payload); err != nil {
		t.Fatalf("RunAssetLocalIngest (sweeper path): %v", err)
	}
	if got := markCalls.Load(); got != 1 {
		t.Fatalf("LocalIngestMarker calls after sweeper path = %d, want 1", got)
	}
}

type failOnceIngestProber struct{ calls int }

func (p *failOnceIngestProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	p.calls++
	if p.calls == 1 {
		return probe.AssetFacts{}, gpupool.ErrPoolBusy
	}
	return probe.AssetFacts{Container: "mkv", DurationMS: 60_000, ProbeSource: probe.SourceRust}, nil
}

func TestPG17LocalIngestRetriesProbeBeforeCompleting(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.Open(t)
	repo := ingest.NewPGRepository(pool)
	var libID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', '/media/movies') RETURNING id`).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	const rel = "Film (2024).mkv"
	recs, err := repo.UpsertBatch(ctx, libID, ingest.IngestBatch{LibraryWasEmpty: true, Assets: []ingest.ScannedAsset{{
		RelPath: rel, FileSize: 1, MtimeNS: 1, Parsed: ingest.ParsePath(ingest.LibraryKindMovie, rel),
	}}})
	if err != nil || len(recs) != 1 {
		t.Fatalf("seed asset: %+v, %v", recs, err)
	}
	assetID := recs[0].AssetID
	backend := storage.NewMemoryBackend()
	t.Cleanup(func() { _ = backend.Close() })
	resolver := &countingAssetResolver{backend: backend, meta: media.AssetMeta{
		LibraryID: libID, AssetID: assetID, RelPath: rel, MediaRevision: 1, ProbeSource: probe.SourcePending,
	}}
	prober := &failOnceIngestProber{}
	deps := Deps{AssetResolver: resolver, Analyzer: media.NewAnalyzer(media.AnalyzerConfig{
		Prober: prober, ProbeRepo: repo, AssetResolver: resolver,
	})}
	sweeper := ingest.NewAssetLocalIngestSweeper(repo, ingest.LocalIngestSweeperConfig{
		Process: func(ctx context.Context, a ingest.PendingLocalIngestAsset) error {
			return RunAssetLocalIngest(ctx, deps, ingest.AssetLocalIngestPayload{
				AssetID: a.AssetID, MediaRevision: a.MediaRevision, NeedsProbe: true,
			})
		},
	})
	if n, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil || n != 0 {
		t.Fatalf("busy probe completed %d assets, err=%v", n, err)
	}
	var revision int64
	var attempts int
	var source string
	var waiting bool
	if err := pool.QueryRow(ctx, `SELECT local_ingest_revision, local_ingest_attempts, probe_source,
		COALESCE(local_ingest_next_retry_at > now(), false) FROM media_assets WHERE id = $1`, assetID).
		Scan(&revision, &attempts, &source, &waiting); err != nil {
		t.Fatal(err)
	}
	if revision != 0 || attempts != 1 || source != probe.SourcePending || !waiting || prober.calls != 1 {
		t.Fatalf("busy probe: revision=%d attempts=%d source=%q backoff=%v calls=%d", revision, attempts, source, waiting, prober.calls)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_assets SET local_ingest_next_retry_at = now() WHERE id = $1`, assetID); err != nil {
		t.Fatal(err)
	}
	if n, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil || n != 1 {
		t.Fatalf("retry completed %d assets, err=%v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT local_ingest_revision, local_ingest_attempts, probe_source FROM media_assets WHERE id = $1`, assetID).
		Scan(&revision, &attempts, &source); err != nil {
		t.Fatal(err)
	}
	if revision != 1 || attempts != 0 || source != probe.SourceRust || prober.calls != 2 {
		t.Fatalf("successful retry: revision=%d attempts=%d source=%q calls=%d", revision, attempts, source, prober.calls)
	}
}

func TestProbeMediaHandlerRoutesThroughAssetLocalIngest(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	q := jobs.NewPGQueue(pgtest.Open(t))
	runner := jobs.NewRunner(q, jobs.RunnerConfig{
		NodeID:              "test-node",
		Concurrency:         1,
		FallbackInterval:    10 * time.Millisecond,
		MaintenanceInterval: time.Hour,
		RetryBaseDelay:      time.Millisecond,
	})

	mem := storage.NewMemoryBackend()
	defer mem.Close()

	resolver := &countingAssetResolver{
		meta: media.AssetMeta{
			AssetID:       88,
			LibraryID:     4,
			ItemID:        601,
			RelPath:       "probe-me.mkv",
			MediaRevision: 3,
			ProbeSource:   probe.SourcePending,
		},
		backend: mem,
	}
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober: &stubLocalIngestProber{
			facts: probe.AssetFacts{
				Container:   "mkv",
				DurationMS:  120_000,
				ProbeSource: probe.SourceRust,
				Chapters:    []probe.ChapterFacts{{StartMS: 0, EndMS: 120_000, Title: "Chapter 1"}},
			},
		},
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{601}},
		AssetResolver: resolver,
	})

	var markCalls atomic.Int64
	RegisterAll(Deps{
		NodeID:        "test-node",
		Runner:        runner,
		AssetResolver: resolver,
		Analyzer:      analyzer,
		LocalIngestMarker: func(context.Context, int64, int32) error {
			markCalls.Add(1)
			return nil
		},
	})

	runner.Start(ctx)
	defer runner.Stop()

	jobID, inserted, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindProbeMedia,
		ResourceKey: "asset:88:rev:3",
		Payload: ingest.ProbeMediaPayload{
			LibraryID:     4,
			AssetID:       88,
			RelPath:       "probe-me.mkv",
			MediaRevision: 3,
		},
		MaxAttempts: 1,
	})
	if err != nil || !inserted {
		t.Fatalf("enqueue probe_media: inserted=%v err=%v", inserted, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, err := q.ListRecent(ctx, 20, jobs.StateDone, jobs.KindProbeMedia)
		if err == nil {
			for _, j := range list {
				if j.ID == jobID {
					if got := resolver.calls.Load(); got != 1 {
						t.Fatalf("ResolveAsset calls = %d, want 1", got)
					}
					if got := markCalls.Load(); got != 0 {
						t.Fatalf("probe_media must not invoke LocalIngestMarker, got %d calls", got)
					}
					return
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("probe_media job %d did not reach state %q in time", jobID, jobs.StateDone)
}

type failingLocalIngestProber struct{ err error }

func (p failingLocalIngestProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	return probe.AssetFacts{}, p.err
}

type mutableDetailCatalogRepo struct {
	catalog.UnimplementedRepository
	mu          sync.RWMutex
	probeSource string
}

func (r *mutableDetailCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.mu.RLock()
	ps := r.probeSource
	r.mu.RUnlock()
	return &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 3, Kind: catalog.KindMovie, Title: "Broken"},
		Versions: []catalog.MediaVersion{{
			ID: 1, ItemID: itemID, Label: "default", IsDefault: true,
			Assets: []catalog.MediaAsset{{
				ID: 77, LibraryID: 3, RelPath: "broken.mkv", Container: "mkv",
				MediaRevision: 1, Status: "active", ProbeSource: ps,
			}},
		}},
	}, nil
}

func TestRunAssetLocalIngestTerminalProbeFailureInvalidatesCatalogDetail(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	catRepo := &mutableDetailCatalogRepo{probeSource: probe.SourcePending}
	catSvc := catalog.NewService(catRepo)
	access := catalog.UserAccess{UserID: 0, AllLibraries: true}

	warm, err := catSvc.GetDetailStatic(ctx, access, 501)
	if err != nil || warm.Versions[0].Assets[0].ProbeSource != probe.SourcePending {
		t.Fatalf("warm GetDetailStatic = (%+v, %v)", warm, err)
	}

	resolver := &countingAssetResolver{
		meta: media.AssetMeta{
			AssetID:       77,
			LibraryID:     3,
			ItemID:        501,
			RelPath:       "broken.mkv",
			MediaRevision: 1,
			ProbeSource:   probe.SourcePending,
		},
		backend: mem,
	}
	probeRepo := &stubLocalIngestProbeRepo{itemIDs: []int64{501}}
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober:        failingLocalIngestProber{err: errors.New("corrupt header")},
		ProbeRepo:     probeRepo,
		AssetResolver: resolver,
		Catalog:       catSvc,
	})

	// Simulate PG transitioning to 'failed' when MarkAssetProbeFailed runs.
	catRepo.mu.Lock()
	catRepo.probeSource = probe.SourceFailed
	catRepo.mu.Unlock()

	err = RunAssetLocalIngest(ctx, Deps{
		Catalog:       catSvc,
		AssetResolver: resolver,
		Analyzer:      analyzer,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       77,
		ItemID:        501,
		RelPath:       "broken.mkv",
		MediaRevision: 1,
		NeedsProbe:    true,
	})
	if err != nil {
		t.Fatalf("RunAssetLocalIngest terminal probe failure returned err=%v, want nil", err)
	}

	reloaded, err := catSvc.GetDetailStatic(ctx, access, 501)
	if err != nil || reloaded.Versions[0].Assets[0].ProbeSource != probe.SourceFailed {
		t.Fatalf("detailCache still served stale pending after terminal probe failure: %+v err=%v", reloaded, err)
	}
}

type countingRefreshCatalogRepo struct {
	catalog.UnimplementedRepository
	listLibCalls atomic.Int32
}

func (r *countingRefreshCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	r.listLibCalls.Add(1)
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}}, nil
}

func TestApplyLibraryScanCatalogRefreshAvoidsDuplicateRefreshWithNotifier(t *testing.T) {
	ctx := context.Background()
	noopNotifier := catalog.CatalogNotifierFunc(func(context.Context, catalog.CatalogDelta) {})

	// 1. With Notifier wired, large scans and missing-asset sweeps are already
	//    refreshed by CatalogProjector, so KindLibraryScan must not call RefreshLibrary again.
	repoWithNotifier := &countingRefreshCatalogRepo{}
	svcWithNotifier := catalog.NewService(repoWithNotifier)
	depsWithNotifier := Deps{Catalog: svcWithNotifier, Notifier: noopNotifier}

	applyLibraryScanCatalogRefresh(ctx, depsWithNotifier, 1, false, ingest.ScanStats{Upserted: 50})
	applyLibraryScanCatalogRefresh(ctx, depsWithNotifier, 1, false, ingest.ScanStats{MarkedMissing: 3})
	applyLibraryScanCatalogRefresh(ctx, depsWithNotifier, 1, true, ingest.ScanStats{Upserted: 50})
	applyLibraryScanCatalogRefresh(ctx, depsWithNotifier, 1, false, ingest.ScanStats{Upserted: 2, ItemIDs: []int64{10, 11}})
	if got := repoWithNotifier.listLibCalls.Load(); got != 0 {
		t.Fatalf("with Notifier: unexpected duplicate RefreshLibrary calls = %d, want 0", got)
	}

	// Explicit Force scan with no scanner delta or only an item-scoped delta still refreshes once.
	applyLibraryScanCatalogRefresh(ctx, depsWithNotifier, 1, true, ingest.ScanStats{})
	applyLibraryScanCatalogRefresh(ctx, depsWithNotifier, 1, true, ingest.ScanStats{Upserted: 1, ItemIDs: []int64{10}})
	if got := repoWithNotifier.listLibCalls.Load(); got != 2 {
		t.Fatalf("with Notifier + Force fallback: RefreshLibrary calls = %d, want 2", got)
	}

	// 2. Without Notifier, KindLibraryScan handles RefreshLibrary / RefreshItems itself.
	repoNoNotifier := &countingRefreshCatalogRepo{}
	svcNoNotifier := catalog.NewService(repoNoNotifier)
	depsNoNotifier := Deps{Catalog: svcNoNotifier}

	applyLibraryScanCatalogRefresh(ctx, depsNoNotifier, 1, false, ingest.ScanStats{Upserted: 50})
	applyLibraryScanCatalogRefresh(ctx, depsNoNotifier, 1, false, ingest.ScanStats{MarkedMissing: 1})
	applyLibraryScanCatalogRefresh(ctx, depsNoNotifier, 1, false, ingest.ScanStats{Upserted: 2, ItemIDs: []int64{10, 11}})
	if got := repoNoNotifier.listLibCalls.Load(); got != 2 {
		t.Fatalf("without Notifier: RefreshLibrary calls = %d, want 2 (large + missing, not small delta)", got)
	}
}
