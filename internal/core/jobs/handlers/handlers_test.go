package handlers

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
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

func (s *stubExtSubStore) ReplaceExternalSubtitles(_ context.Context, assetID int64, subs []media.ExternalSubtitleRecord) error {
	s.mu.Lock()
	if s.subs == nil {
		s.subs = make(map[int64][]media.ExternalSubtitleRecord)
	}
	s.subs[assetID] = append([]media.ExternalSubtitleRecord(nil), subs...)
	s.mu.Unlock()
	return nil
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
