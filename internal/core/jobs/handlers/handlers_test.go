package handlers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

	blobs := blob.NewMemoryStore()
	metaSvc := metadata.NewService(metadata.NewPGRepository(pool), blobs)
	subStore := &stubExtSubStore{}

	var (
		deltaMu sync.Mutex
		deltas  []catalog.CatalogDelta
	)
	var targetCalls atomic.Int32

	deps := Deps{
		NodeID:                "test-node",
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
	}

	err := RunAssetLocalIngest(ctx, deps, ingest.AssetLocalIngestPayload{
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
	})
	if err != nil {
		t.Fatalf("RunAssetLocalIngest: %v", err)
	}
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
	deps := Deps{
		Runner: runner, Blobs: blobs, ExternalSubtitleStore: store,
		Subtitles:      media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blobs}),
		TargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) { return target, nil },
	}
	RegisterAll(deps)
	sweeper := ingest.NewAssetLocalIngestSweeper(repo, ingest.LocalIngestSweeperConfig{
		Process: func(ctx context.Context, asset ingest.PendingLocalIngestAsset) error {
			return RunAssetLocalIngest(ctx, deps, asset.ToPayload())
		},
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

	if n, _, _, err := sweeper.SweepOnce(ctx, 0); err != nil || n != 1 {
		t.Fatalf("SweepOnce initial local ingest = (%d, %v), want (1, nil)", n, err)
	}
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

func TestRunAssetLocalIngestSingleResolve(t *testing.T) {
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

	deps := Deps{
		AssetResolver: resolver,
		Analyzer:      analyzer,
	}

	payload := ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       77,
		ItemID:        501,
		RelPath:       "clip.mkv",
		MediaRevision: 2,
		NeedsProbe:    true,
	}

	// Single-track sweeper path resolves once without post-probe re-resolve.
	if err := RunAssetLocalIngest(ctx, deps, payload); err != nil {
		t.Fatalf("RunAssetLocalIngest: %v", err)
	}
	if got := resolver.calls.Load(); got != 1 {
		t.Fatalf("ResolveAsset calls = %d, want 1", got)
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

	RegisterAll(Deps{
		NodeID:        "test-node",
		Runner:        runner,
		AssetResolver: resolver,
		Analyzer:      analyzer,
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

type stubRecordingSubAndMarkerStore struct {
	chaptersCalls int
	lastChapters  []probe.ChapterFacts
	attachments   []catalog.MediaAttachment
}

func (s *stubRecordingSubAndMarkerStore) ReplaceSidecarSubtitles(context.Context, int64, int32, string, []media.ExternalSubtitleRecord) (bool, error) {
	return false, nil
}

func (s *stubRecordingSubAndMarkerStore) SetEmbeddedSubtitleBlobAndCodec(context.Context, int64, int32, int, string, string) error {
	return nil
}

func (s *stubRecordingSubAndMarkerStore) ReplaceContainerChapters(_ context.Context, _ int64, chapters []probe.ChapterFacts) error {
	s.chaptersCalls++
	s.lastChapters = slices.Clone(chapters)
	return nil
}

func (s *stubRecordingSubAndMarkerStore) UpsertMediaAttachments(_ context.Context, _ int64, atts []catalog.MediaAttachment) error {
	s.attachments = append(s.attachments, atts...)
	return nil
}

type staticMarkerCatalogRepo struct {
	catalog.UnimplementedRepository
	markers []catalog.MediaMarker
}

func (r *staticMarkerCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	return &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 3, Kind: catalog.KindMovie, Title: "Chapters"},
		Markers:     r.markers,
	}, nil
}

func TestHasEmbeddedASSTrack(t *testing.T) {
	if !hasEmbeddedASSTrack(media.AssetMeta{
		Subtitles: []media.SubtitleMeta{
			{Index: 2, Codec: "subrip", IsExternal: false},
			{Index: 3, Codec: "ass", IsExternal: false},
		},
	}, nil) {
		t.Fatal("expected embedded ASS subtitle to be detected")
	}
	if hasEmbeddedASSTrack(media.AssetMeta{
		Subtitles: []media.SubtitleMeta{
			{Index: 2, Codec: "subrip", IsExternal: false},
			{Index: 4, Codec: "ass", IsExternal: true},
		},
	}, nil) {
		t.Fatal("did not expect external ASS or embedded SRT to trigger MKV attachment extraction")
	}
}

func TestRunAssetLocalIngestSkipsFullSubDemuxAndExtractsMKVHeaderFonts(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "film.mkv"), []byte("mkv-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	backend, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()

	// Closed gpupool deterministically produces transient ErrHelperUnavailable
	// whenever any Rust job (full subtitle demux or header-only font extract) runs.
	closedPool := gpupool.New(gpupool.Config{HelperBin: "/nonexistent/goby-cpu-worker", PoolSize: 1})
	_ = closedPool.Close(ctx)
	subPipe := media.NewSubtitlePipeline(media.SubtitlePipelineConfig{
		Blobs:  blob.NewMemoryStore(),
		BGPool: closedPool,
	})
	subStore := &stubRecordingSubAndMarkerStore{}

	// 1. Embedded SRT track in MKV must NOT trigger full-file ExtractEmbeddedSubtitles
	//    during automatic Phase 2 local ingest (even with closed helper pool, succeeds cleanly).
	srtResolver := &countingAssetResolver{
		backend: backend,
		meta: media.AssetMeta{
			AssetID:       90,
			LibraryID:     3,
			ItemID:        500,
			RelPath:       "film.mkv",
			Container:     "mkv",
			MediaRevision: 1,
			ProbeSource:   probe.SourcePending,
		},
	}
	srtAnalyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober: &stubLocalIngestProber{
			facts: probe.AssetFacts{
				Container:   "mkv",
				DurationMS:  600_000,
				ProbeSource: probe.SourceRust,
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264"},
					{Index: 2, Kind: probe.KindSubtitle, Codec: "subrip"},
				},
			},
		},
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{500}},
		AssetResolver: srtResolver,
	})
	if err := RunAssetLocalIngest(ctx, Deps{
		AssetResolver:         srtResolver,
		Analyzer:              srtAnalyzer,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       90,
		ItemID:        500,
		RelPath:       "film.mkv",
		MediaRevision: 1,
		NeedsProbe:    true,
	}); err != nil {
		t.Fatalf("embedded SRT automatic local ingest err = %v, want nil (no full-file demux)", err)
	}

	// 2. MKV with embedded ASS track and embedded attachments triggers header-only
	//    ExtractEmbeddedAttachments; transient helper error propagates so
	//    AssetLocalIngestSweeper backs off and retries.
	assResolver := &countingAssetResolver{
		backend: backend,
		meta: media.AssetMeta{
			AssetID:       91,
			LibraryID:     3,
			ItemID:        501,
			RelPath:       "film.mkv",
			Container:     "mkv",
			MediaRevision: 1,
			ProbeSource:   probe.SourcePending,
		},
	}
	assAnalyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober: &stubLocalIngestProber{
			facts: probe.AssetFacts{
				Container:       "mkv",
				DurationMS:      60_000,
				ProbeSource:     probe.SourceRust,
				AttachmentCount: 1,
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264"},
					{Index: 2, Kind: probe.KindSubtitle, Codec: "ass"},
				},
			},
		},
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{501}},
		AssetResolver: assResolver,
	})
	err = RunAssetLocalIngest(ctx, Deps{
		AssetResolver:         assResolver,
		Analyzer:              assAnalyzer,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       91,
		ItemID:        501,
		RelPath:       "film.mkv",
		MediaRevision: 1,
		NeedsProbe:    true,
	})
	if !errors.Is(err, gpupool.ErrHelperUnavailable) {
		t.Fatalf("MKV ASS header font extraction err = %v, want ErrHelperUnavailable", err)
	}

	// 2b. MKV with embedded ASS track but AttachmentCount == 0 skips reopening the
	//     file for ExtractEmbeddedAttachments completely.
	assNoFontResolver := &countingAssetResolver{
		backend: backend,
		meta: media.AssetMeta{
			AssetID:       92,
			LibraryID:     3,
			ItemID:        502,
			RelPath:       "film.mkv",
			Container:     "mkv",
			MediaRevision: 1,
			ProbeSource:   probe.SourcePending,
		},
	}
	assNoFontAnalyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober: &stubLocalIngestProber{
			facts: probe.AssetFacts{
				Container:       "mkv",
				DurationMS:      60_000,
				ProbeSource:     probe.SourceRust,
				AttachmentCount: 0,
				Streams: []probe.StreamFacts{
					{Index: 0, Kind: probe.KindVideo, Codec: "h264"},
					{Index: 2, Kind: probe.KindSubtitle, Codec: "ass"},
				},
			},
		},
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{502}},
		AssetResolver: assNoFontResolver,
	})
	if err := RunAssetLocalIngest(ctx, Deps{
		AssetResolver:         assNoFontResolver,
		Analyzer:              assNoFontAnalyzer,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       92,
		ItemID:        502,
		RelPath:       "film.mkv",
		MediaRevision: 1,
		NeedsProbe:    true,
	}); err != nil {
		t.Fatalf("MKV ASS without attachments should skip ExtractEmbeddedAttachments, got err = %v", err)
	}

	// 3. Once font attachments are already persisted, retry skips attachment extraction cleanly.
	assResolver2 := &countingAssetResolver{
		backend: backend,
		meta: media.AssetMeta{
			AssetID:       91,
			LibraryID:     3,
			ItemID:        501,
			RelPath:       "film.mkv",
			Container:     "mkv",
			DurationMS:    60_000,
			MediaRevision: 1,
			ProbeSource:   probe.SourceRust,
			Subtitles: []media.SubtitleMeta{
				{Index: 2, Codec: "ass", IsExternal: false},
			},
			Attachments: []media.AttachmentMeta{
				{Filename: "Font.ttf", MimeType: "font/ttf", BlobKey: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
			},
		},
	}
	if err := RunAssetLocalIngest(ctx, Deps{
		AssetResolver:         assResolver2,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       91,
		ItemID:        501,
		RelPath:       "film.mkv",
		MediaRevision: 1,
		NeedsProbe:    false,
	}); err != nil {
		t.Fatalf("already-attached ASS retry err = %v, want nil", err)
	}

	// 4. Deterministic confinement error (storage.ErrOutsideRoot) is wrapped as jobs.ErrPermanent.
	err = RunAssetLocalIngest(ctx, Deps{
		TargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{}, storage.ErrOutsideRoot
		},
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       92,
		RelPath:       "../escape.mkv",
		MediaRevision: 1,
	})
	if !errors.Is(err, jobs.ErrPermanent) {
		t.Fatalf("ErrOutsideRoot err = %v, want jobs.ErrPermanent", err)
	}
}

type stubStagePreviewStore struct {
	mu      sync.Mutex
	byItem  map[int64][]ingest.StagePreviewRecord
	updates int
}

func (s *stubStagePreviewStore) ListLibraryStagePreviews(_ context.Context, _ int64) (map[int64][]ingest.StagePreviewRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int64][]ingest.StagePreviewRecord, len(s.byItem))
	for k, v := range s.byItem {
		out[k] = append([]ingest.StagePreviewRecord(nil), v...)
	}
	return out, nil
}

func (s *stubStagePreviewStore) UpdateItemStagePreviews(_ context.Context, _, itemID int64, previews []ingest.StagePreviewRecord) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates++
	if s.byItem == nil {
		s.byItem = make(map[int64][]ingest.StagePreviewRecord)
	}
	if len(previews) == 0 {
		delete(s.byItem, itemID)
		return true, nil
	}
	s.byItem[itemID] = append([]ingest.StagePreviewRecord(nil), previews...)
	return true, nil
}

func TestReconcileStagePreviewsIndexesCachesSkipsAndPrunes(t *testing.T) {
	ctx := context.Background()
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		storage.StagePreviewDir + "/101/theme.mp4":  []byte("theme-video-bytes"),
		storage.StagePreviewDir + "/101/theme.mp3":  []byte("theme-audio-bytes"),
		storage.StagePreviewDir + "/101/ignore.txt": []byte("ignored"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	blobs := blob.NewMemoryStore()
	spStore := &stubStagePreviewStore{}
	deps := Deps{Blobs: blobs, StagePreviews: spStore}
	target := ingest.LibraryTarget{LibraryID: 1, Kind: "movie", Backend: mem}

	st1, err := mem.Stat(ctx, storage.StagePreviewDir+"/101/theme.mp4")
	if err != nil {
		t.Fatal(err)
	}
	st2, err := mem.Stat(ctx, storage.StagePreviewDir+"/101/theme.mp3")
	if err != nil {
		t.Fatal(err)
	}
	stats := ingest.ScanStats{
		LibraryID:           1,
		CompleteEnumeration: true,
		StagePreviews: []ingest.DiscoveredStagePreview{
			{ItemID: 101, Slug: "theme-video", RelPath: st1.RelPath, Size: st1.Size, MtimeNS: st1.MtimeNS, MaxBytes: 32 << 20},
			{ItemID: 101, Slug: "theme-audio", RelPath: st2.RelPath, Size: st2.Size, MtimeNS: st2.MtimeNS, MaxBytes: 12 << 20},
		},
	}

	if err := reconcileStagePreviews(ctx, deps, target, stats); err != nil {
		t.Fatalf("reconcileStagePreviews #1: %v", err)
	}
	if spStore.updates != 1 || len(spStore.byItem[101]) != 2 {
		t.Fatalf("after scan #1: updates=%d recs=%+v", spStore.updates, spStore.byItem[101])
	}
	for _, rec := range spStore.byItem[101] {
		if _, err := blobs.Stat(ctx, rec.BlobKey); err != nil {
			t.Fatalf("expected cached blob %s for %s: %v", rec.BlobKey, rec.Slug, err)
		}
	}

	// Unchanged rescan must not re-update PG or touch storage (verify under WithColdOriginDenied!).
	if err := reconcileStagePreviews(storage.WithColdOriginDenied(ctx), deps, target, stats); err != nil {
		t.Fatalf("unchanged reconcileStagePreviews under denied origin: %v", err)
	}
	if spStore.updates != 1 {
		t.Fatalf("unchanged rescan unexpectedly updated PG (updates=%d)", spStore.updates)
	}

	// Complete walk with preview removed prunes catalog_items.stage_previews.
	if err := reconcileStagePreviews(ctx, deps, target, ingest.ScanStats{LibraryID: 1, CompleteEnumeration: true}); err != nil {
		t.Fatalf("prune reconcileStagePreviews: %v", err)
	}
	if len(spStore.byItem) != 0 {
		t.Fatalf("expected pruned stage_previews, got %+v", spStore.byItem)
	}
}

func TestReconcileStagePreviewsPreservesGeneratedAndCuratedWins(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	blobs := blob.NewMemoryStore()
	genKey, _, err := blobs.Put(ctx, strings.NewReader("generated-bg-mp4"))
	if err != nil {
		t.Fatal(err)
	}
	curThemeKey, _, err := blobs.Put(ctx, strings.NewReader("curated-theme-mp4"))
	if err != nil {
		t.Fatal(err)
	}

	spStore := &stubStagePreviewStore{
		byItem: map[int64][]ingest.StagePreviewRecord{
			101: {
				{Slug: "background", BlobKey: genKey, Size: 16, Source: ingest.StagePreviewSourceGenerated, MediaRevision: 1},
				{Slug: "theme-video", BlobKey: curThemeKey, Size: 17},
			},
			102: {
				{Slug: "background", BlobKey: genKey, Size: 16, Source: ingest.StagePreviewSourceGenerated, MediaRevision: 1},
			},
		},
	}
	deps := Deps{Blobs: blobs, StagePreviews: spStore}
	target := ingest.LibraryTarget{LibraryID: 1, Kind: "movie", Backend: mem}

	// 1. Complete walk with zero .goby-previews/ files prunes curated theme-video on 101
	//    while preserving generated background clips on both 101 and 102.
	if err := reconcileStagePreviews(ctx, deps, target, ingest.ScanStats{LibraryID: 1, CompleteEnumeration: true}); err != nil {
		t.Fatalf("reconcileStagePreviews prune curated only: %v", err)
	}
	if len(spStore.byItem[101]) != 1 || spStore.byItem[101][0].Slug != "background" || !spStore.byItem[101][0].IsGenerated() {
		t.Fatalf("item 101 expected only preserved generated background, got %+v", spStore.byItem[101])
	}
	if len(spStore.byItem[102]) != 1 || spStore.byItem[102][0].BlobKey != genKey {
		t.Fatalf("item 102 expected untouched generated background, got %+v", spStore.byItem[102])
	}

	// 2. Adding a curated .goby-previews/101/background.mp4 overrides the generated clip.
	curBGBytes := []byte("curated-override-bg-mp4")
	if err := mem.Put(storage.StagePreviewDir+"/101/background.mp4", curBGBytes, time.Now().UnixNano(), ""); err != nil {
		t.Fatal(err)
	}
	st, err := mem.Stat(ctx, storage.StagePreviewDir+"/101/background.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if err := reconcileStagePreviews(ctx, deps, target, ingest.ScanStats{
		LibraryID:           1,
		CompleteEnumeration: true,
		StagePreviews: []ingest.DiscoveredStagePreview{
			{ItemID: 101, Slug: "background", RelPath: st.RelPath, Size: st.Size, MtimeNS: st.MtimeNS, MaxBytes: 32 << 20},
		},
	}); err != nil {
		t.Fatalf("reconcileStagePreviews curated override: %v", err)
	}
	if len(spStore.byItem[101]) != 1 || spStore.byItem[101][0].IsGenerated() || spStore.byItem[101][0].BlobKey == genKey {
		t.Fatalf("item 101 expected curated background override, got %+v", spStore.byItem[101])
	}
	// Item 102's generated clip remains intact across the full walk.
	if len(spStore.byItem[102]) != 1 || !spStore.byItem[102][0].IsGenerated() {
		t.Fatalf("item 102 generated preview should remain intact, got %+v", spStore.byItem[102])
	}
}

func TestRunAssetLocalIngestSkipsRedundantStep3ChaptersWhenAlreadyProbed(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	resolver := &countingAssetResolver{
		backend: mem,
		meta: media.AssetMeta{
			AssetID:       95,
			LibraryID:     3,
			ItemID:        505,
			RelPath:       "syncprobed.mkv",
			DurationMS:    120_000,
			MediaRevision: 1,
			ProbeSource:   probe.SourceRust,
		},
	}
	prober := &failOnceIngestProber{}
	subStore := &stubRecordingSubAndMarkerStore{}
	catSvc := catalog.NewService(&staticMarkerCatalogRepo{
		markers: []catalog.MediaMarker{
			{AssetID: 95, Kind: "chapter", StartMS: 0, EndMS: 90_000, Title: "Opening", Source: "container"},
			{AssetID: 95, Kind: "intro", StartMS: 0, EndMS: 90_000, Title: "Opening", Source: "container"},
			{AssetID: 95, Kind: "chapter", StartMS: 90_000, EndMS: 120_000, Title: "Main", Source: "container"},
		},
	})
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober:        prober,
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{505}},
		AssetResolver: resolver,
	})

	if err := RunAssetLocalIngest(ctx, Deps{
		Catalog:               catSvc,
		AssetResolver:         resolver,
		Analyzer:              analyzer,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       95,
		ItemID:        505,
		RelPath:       "syncprobed.mkv",
		MediaRevision: 1,
		NeedsProbe:    false,
	}); err != nil {
		t.Fatalf("RunAssetLocalIngest(NeedsProbe=false): %v", err)
	}
	if prober.calls != 0 {
		t.Fatalf("prober.calls = %d, want 0 (already-probed asset must not re-probe)", prober.calls)
	}
	if subStore.chaptersCalls != 0 {
		t.Fatalf("chaptersCalls = %d, want 0 (chapters were already promoted at probe/upsert time)", subStore.chaptersCalls)
	}
}

type failingStatBackend struct {
	storage.Backend
	statErr error
}

func (b *failingStatBackend) Stat(_ context.Context, _ string) (storage.FileEntry, error) {
	return storage.FileEntry{}, b.statErr
}

func TestLibraryScanClassifiesPermanentStorageErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "Movies", "movie", "/media/movies")
	q := jobs.NewPGQueue(pool)
	runner := jobs.NewRunner(q, jobs.RunnerConfig{
		NodeID:              "test-node",
		Concurrency:         1,
		FallbackInterval:    10 * time.Millisecond,
		MaintenanceInterval: time.Hour,
		RetryBaseDelay:      time.Millisecond,
	})

	scanner := ingest.NewScanner(ingest.NewPGRepository(pool), q, nil, ingest.ScannerConfig{})
	errBackend := &failingStatBackend{
		Backend: storage.NewMemoryBackend(),
		statErr: storage.ErrOutsideRoot,
	}
	defer func() { _ = errBackend.Close() }()

	var resolverCalls atomic.Int32
	RegisterAll(Deps{
		NodeID:  "test-node",
		Runner:  runner,
		Scanner: scanner,
		TargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			resolverCalls.Add(1)
			if libraryID == 99 {
				return ingest.LibraryTarget{}, storage.ErrOutsideRoot
			}
			return ingest.LibraryTarget{
				LibraryID: libraryID,
				Kind:      ingest.LibraryKindMovie,
				Backend:   errBackend,
			}, nil
		},
	})

	runner.Start(ctx)
	defer runner.Stop()

	// 1. TargetResolver permanent confinement error fails immediately without retries.
	id1, _, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindLibraryScan,
		ResourceKey: "scan:perm-target",
		MaxAttempts: 5,
		Payload:     map[string]any{"library_id": 99},
	})
	if err != nil {
		t.Fatalf("enqueue target err scan: %v", err)
	}
	// 2. ScanDelta permanent storage error fails immediately without retries.
	id2, _, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindLibraryScan,
		ResourceKey: "scan:perm-delta",
		MaxAttempts: 5,
		Payload: map[string]any{
			"library_id":    1,
			"changed_paths": []string{"escape-link.mkv"},
		},
	})
	if err != nil {
		t.Fatalf("enqueue delta err scan: %v", err)
	}

	waitFailed := func(id int64) jobs.Job {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			list, lErr := q.ListRecent(ctx, 20, jobs.StateFailed, jobs.KindLibraryScan)
			if lErr != nil {
				t.Fatalf("q.ListRecent: %v", lErr)
			}
			for _, j := range list {
				if j.ID == id {
					return j
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		list, _ := q.ListRecent(ctx, 20, "", jobs.KindLibraryScan)
		t.Fatalf("job %d did not fail immediately; recent=%+v", id, list)
		return jobs.Job{}
	}

	j1 := waitFailed(id1)
	if j1.Attempts != 1 {
		t.Fatalf("target ErrOutsideRoot attempts = %d, want 1", j1.Attempts)
	}
	j2 := waitFailed(id2)
	if j2.Attempts != 1 {
		t.Fatalf("ScanDelta ErrOutsideRoot attempts = %d, want 1", j2.Attempts)
	}
	if got := resolverCalls.Load(); got != 2 {
		t.Fatalf("TargetResolver calls = %d, want 2 (no retries)", got)
	}
}

type inlineAttachmentTestProber struct {
	facts probe.AssetFacts
	fonts []media.ExtractedFont
	calls int
}

func (p *inlineAttachmentTestProber) Probe(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	p.calls++
	return p.facts, nil
}

func (p *inlineAttachmentTestProber) ProbeWithAttachments(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, []media.ExtractedFont, bool, error) {
	p.calls++
	return p.facts, p.fonts, true, nil
}

func TestRunAssetLocalIngest_AlreadyProbedChapterlessASSDoesNotReprobe(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	resolver := &countingAssetResolver{
		backend: mem,
		meta: media.AssetMeta{
			AssetID:       96,
			LibraryID:     3,
			ItemID:        506,
			RelPath:       "chapterless-ass.mkv",
			Container:     "mkv",
			DurationMS:    120_000,
			MediaRevision: 1,
			ProbeSource:   probe.SourceRust,
			Subtitles: []media.SubtitleMeta{
				{Index: 2, Codec: "ass", IsExternal: false},
			},
		},
	}
	prober := &failOnceIngestProber{}
	subStore := &stubRecordingSubAndMarkerStore{}
	// Catalog returns 0 chapters (the MKV truly has no chapters).
	catSvc := catalog.NewService(&staticMarkerCatalogRepo{markers: nil})
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Prober:        prober,
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{506}},
		AssetResolver: resolver,
	})
	// Use a SubtitlePipeline with no helper pool: if Step 2 attempted
	// ExtractEmbeddedAttachments it would still hit storage or pipeline, so also
	// verify storage is never touched under WithColdOriginDenied.
	subPipe := media.NewSubtitlePipeline(media.SubtitlePipelineConfig{
		Blobs: blob.NewMemoryStore(),
	})

	if err := RunAssetLocalIngest(storage.WithColdOriginDenied(ctx), Deps{
		Catalog:               catSvc,
		AssetResolver:         resolver,
		Analyzer:              analyzer,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       96,
		ItemID:        506,
		RelPath:       "chapterless-ass.mkv",
		MediaRevision: 1,
		NeedsProbe:    false,
	}); err != nil {
		t.Fatalf("RunAssetLocalIngest(already probed chapterless ASS): %v", err)
	}
	if prober.calls != 0 {
		t.Fatalf("prober.calls = %d, want 0 (already-probed chapterless asset must never re-probe)", prober.calls)
	}
	if subStore.chaptersCalls != 0 {
		t.Fatalf("chaptersCalls = %d, want 0", subStore.chaptersCalls)
	}
}

func TestRunAssetLocalIngest_PersistsInlineProbeFontsWithoutSecondOpen(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()
	blobs := blob.NewMemoryStore()

	resolver := &countingAssetResolver{
		backend: mem,
		meta: media.AssetMeta{
			AssetID:       97,
			LibraryID:     3,
			ItemID:        507,
			RelPath:       "anime-with-fonts.mkv",
			MediaRevision: 1,
			ProbeSource:   probe.SourcePending,
		},
	}
	prober := &inlineAttachmentTestProber{
		facts: probe.AssetFacts{
			Container:       "mkv",
			DurationMS:      1_440_000,
			AttachmentCount: 1,
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "hevc"},
				{Index: 1, Kind: probe.KindSubtitle, Codec: "ass"},
			},
		},
		fonts: []media.ExtractedFont{
			{StreamIndex: 2, Filename: "SubFont.otf", MimeType: "font/otf", Data: []byte("otf-font-payload")},
		},
	}
	subStore := &stubRecordingSubAndMarkerStore{}
	// Deliberately omit AttachmentStore on Analyzer so Step 2 exercises
	// Subtitles.PersistExtractedFonts directly without opening storage again.
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Blobs:         blobs,
		Prober:        prober,
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{507}},
		AssetResolver: resolver,
	})
	subPipe := media.NewSubtitlePipeline(media.SubtitlePipelineConfig{
		Blobs: blobs,
	})

	if err := RunAssetLocalIngest(ctx, Deps{
		AssetResolver:         resolver,
		Analyzer:              analyzer,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:     3,
		AssetID:       97,
		ItemID:        507,
		RelPath:       "anime-with-fonts.mkv",
		MediaRevision: 1,
		NeedsProbe:    true,
	}); err != nil {
		t.Fatalf("RunAssetLocalIngest(inline probe fonts): %v", err)
	}
	if prober.calls != 1 {
		t.Fatalf("prober.calls = %d, want 1", prober.calls)
	}
	if len(subStore.attachments) != 1 || subStore.attachments[0].Filename != "SubFont.otf" {
		t.Fatalf("expected inline probe font persisted via PersistExtractedFonts, got %+v", subStore.attachments)
	}
}

type knownSizeCapturingProber struct {
	calls    int
	gotSize  int64
	hasSize  bool
	facts    probe.AssetFacts
}

func (p *knownSizeCapturingProber) Probe(ctx context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	p.calls++
	p.gotSize, p.hasSize = storage.KnownSizeFromContext(ctx)
	return p.facts, nil
}

type countingDeltaNotifier struct {
	calls atomic.Int32
}

func (n *countingDeltaNotifier) NotifyCatalogChanged(_ context.Context, _ catalog.CatalogDelta) {
	n.calls.Add(1)
}

func TestRunAssetLocalIngest_SkipsResolvePassesKnownSizeAndCoalescesInvalidation(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()
	_ = mem.Put("Show/Season 01/S01E01.en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), 100, "")

	resolver := &countingAssetResolver{
		backend: mem,
		meta: media.AssetMeta{
			AssetID:       98,
			LibraryID:     4,
			ItemID:        508,
			RelPath:       "Show/Season 01/S01E01.mp4",
			FileSize:      12345678,
			MediaRevision: 1,
			ProbeSource:   probe.SourcePending,
		},
	}
	prober := &knownSizeCapturingProber{
		facts: probe.AssetFacts{
			Container:   "mp4",
			DurationMS:  60_000,
			ProbeSource: probe.SourceRust,
		},
	}
	notifier := &countingDeltaNotifier{}
	subStore := &stubRecordingSubAndMarkerStore{}
	blobs := blob.NewMemoryStore()
	analyzer := media.NewAnalyzer(media.AnalyzerConfig{
		Blobs:         blobs,
		Prober:        prober,
		ProbeRepo:     &stubLocalIngestProbeRepo{itemIDs: []int64{508}},
		AssetResolver: resolver,
		Notifier:      notifier,
	})
	subPipe := media.NewSubtitlePipeline(media.SubtitlePipelineConfig{Blobs: blobs})

	err := RunAssetLocalIngest(ctx, Deps{
		AssetResolver: resolver,
		TargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: libraryID, Kind: ingest.LibraryKindTV, Backend: mem}, nil
		},
		Notifier:              notifier,
		Analyzer:              analyzer,
		Subtitles:             subPipe,
		ExternalSubtitleStore: subStore,
	}, ingest.AssetLocalIngestPayload{
		LibraryID:        4,
		AssetID:          98,
		ItemID:           508,
		RelPath:          "Show/Season 01/S01E01.mp4",
		FileSize:         12345678,
		MediaRevision:    1,
		ProbeSource:      probe.SourcePending,
		NeedsProbe:       true,
		SidecarSubtitles: []string{"Show/Season 01/S01E01.en.srt"},
		SidecarStamps: map[string]ingest.SidecarFileStamp{
			"Show/Season 01/S01E01.en.srt": {Size: 38, MtimeNS: 100},
		},
		SubtitleDigest: "sub-digest-1",
	})
	if err != nil {
		t.Fatalf("RunAssetLocalIngest: %v", err)
	}
	if got := resolver.calls.Load(); got != 0 {
		t.Fatalf("ResolveAsset calls = %d, want 0 when payload carries ProbeSource + FileSize and TargetResolver is set", got)
	}
	if !prober.hasSize || prober.gotSize != 12345678 {
		t.Fatalf("prober known size = (%d, %v), want (12345678, true)", prober.gotSize, prober.hasSize)
	}
	if got := notifier.calls.Load(); got != 1 {
		t.Fatalf("NotifyCatalogChanged calls = %d, want 1 (coalesced probe + sidecar subtitle invalidation)", got)
	}
}



