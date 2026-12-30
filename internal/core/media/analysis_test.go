package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil/mediafmt"
)

const envWantAnalysisMock = "GO_WANT_MEDIA_ANALYSIS_MOCK"

func TestMediaAnalysisMockHelper(t *testing.T) {
	if os.Getenv(envWantAnalysisMock) != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	_ = conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     "software",
		SupportedJobs: []string{helperwire.JobKindAnalyzeVideo},
	})
	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			os.Exit(0)
		}
		if msg.Op == helperwire.OpShutdown {
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			continue
		}
		var inFD, outFD *os.File
		for i, role := range msg.FDs {
			if i >= len(rxFDs) {
				break
			}
			switch role {
			case helperwire.FDRoleIn:
				inFD = rxFDs[i]
			case helperwire.FDRoleOut:
				outFD = rxFDs[i]
			default:
				_ = rxFDs[i].Close()
			}
		}
		if inFD != nil {
			_, _ = io.ReadAll(inFD)
			_ = inFD.Close()
		}
		if msg.Kind == helperwire.JobKindAnalyzeVideo {
			var spec helperwire.AnalyzeVideoSpec
			_ = json.Unmarshal(msg.Spec, &spec)
			if outFD != nil {
				_ = mediafmt.EncodeBIF(outFD, 10_000, [][]byte{{0xFF, 0xD8, 0x01, 0xFF, 0xD9}})
				_ = outFD.Close()
			}
			var timelineJSON string
			if os.Getenv("GO_WANT_MEDIA_ANALYSIS_INLINE_TIMELINE") == "1" {
				buckets := make([][]uint16, timelineBucketCount)
				for i := range buckets {
					buckets[i] = []uint16{12000, 8000}
				}
				tlRaw, _ := json.Marshal(timelineAnalysis{
					DurationMS: 1_440_000,
					Audio:      []audioWaveform{{StreamIndex: 1, Buckets: buckets}},
					Bitmap:     []bitmapTimeline{},
				})
				timelineJSON = string(tlRaw)
			}
			var markers []DetectedMarker
			if spec.DetectMarkers {
				markers = []DetectedMarker{
					{Kind: "intro", StartMS: 60_000, EndMS: 145_000, Title: "Intro", Confidence: 0.91},
				}
			}
			res, _ := json.Marshal(RustAnalyzeVideoOutput{
				BIFFrames:     1,
				BIFIntervalMS: 10_000,
				Markers:       markers,
				Chapters: []probe.ChapterFacts{
					{StartMS: 0, EndMS: 60_000, Title: "Prologue"},
				},
				FramesScanned: 12,
				DurationMS:    1_440_000,
				TimelineJSON:  timelineJSON,
			})
			_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: msg.ID, Frames: 12, Result: res})
		} else {
			if outFD != nil {
				_ = outFD.Close()
			}
			_ = conn.Send(helperwire.Message{Op: helperwire.OpErr, ID: msg.ID, Code: "unexpected_kind", Message: msg.Kind})
		}
	}
}

type countingProber struct {
	calls atomic.Int64
}

func (c *countingProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	c.calls.Add(1)
	return probe.AssetFacts{}, nil
}

type stubAnalysisResolver struct {
	meta    AssetMeta
	backend storage.Backend
}

func (s *stubAnalysisResolver) ResolveAsset(context.Context, int64) (AssetMeta, storage.Backend, error) {
	return s.meta, s.backend, nil
}

func (s *stubAnalysisResolver) ResolveAssetMeta(context.Context, int64) (AssetMeta, error) {
	return s.meta, nil
}

type stubAnalysisStores struct {
	chapters     []probe.ChapterFacts
	markers      []DetectedMarker
	attachments  []catalog.MediaAttachment
	replaceCalls atomic.Int64
}

func (s *stubAnalysisStores) ReplaceContainerChapters(_ context.Context, _ int64, ch []probe.ChapterFacts) error {
	s.replaceCalls.Add(1)
	s.chapters = append([]probe.ChapterFacts(nil), ch...)
	return nil
}

func (s *stubAnalysisStores) UpsertAutoDetectedMarkers(_ context.Context, _ int64, ms []DetectedMarker) error {
	s.markers = append([]DetectedMarker(nil), ms...)
	return nil
}

func (s *stubAnalysisStores) UpsertMediaAttachments(_ context.Context, _ int64, atts []catalog.MediaAttachment) error {
	s.attachments = append(s.attachments, atts...)
	return nil
}

func TestRunMediaAnalysis_SinglePassAnalyzeVideoWithoutRedundantReProbe(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "mock-analysis.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 exec %q -test.run=^TestMediaAnalysisMockHelper$\n",
		envWantAnalysisMock, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mediaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mediaDir, "ep01.mkv"), []byte("FAKE"), 0o600); err != nil {
		t.Fatal(err)
	}
	be, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	pool := gpupool.New(gpupool.Config{
		HelperBin:      wrapper,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	prober := &countingProber{}
	stores := &stubAnalysisStores{}
	resolver := &stubAnalysisResolver{
		meta: AssetMeta{
			AssetID:     42,
			LibraryID:   7,
			RelPath:     "ep01.mkv",
			DurationMS:  1_440_000,
			ProbeSource: probe.SourceRust,
		},
		backend: be,
	}

	an := NewAnalyzer(AnalyzerConfig{
		BGPool:          pool,
		Prober:          prober,
		AssetResolver:   resolver,
		AttachmentStore: stores,
		MarkerStore:     stores,
		AutoMarkerStore: stores,
	})

	err = an.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:    42,
		LibraryID:  7,
		RelPath:    "ep01.mkv",
		IntervalMS: 10_000,
	}, func(context.Context, int64) (ingest.LibraryTarget, error) {
		return ingest.LibraryTarget{LibraryID: 7, Backend: be}, nil
	}, nil)
	if err != nil {
		t.Fatalf("RunMediaAnalysis: %v", err)
	}

	if got := prober.calls.Load(); got != 0 {
		t.Fatalf("expected 0 redundant mediaProber.Probe calls, got %d", got)
	}
	if len(stores.chapters) != 1 || stores.chapters[0].Title != "Prologue" {
		t.Fatalf("unexpected persisted chapters: %+v", stores.chapters)
	}
	if len(stores.markers) != 1 || stores.markers[0].Kind != "intro" {
		t.Fatalf("unexpected persisted markers: %+v", stores.markers)
	}
	if got := pool.Stats().JobsServed; got != 1 {
		t.Fatalf("expected single fused analyze_video job (JobsServed=1), got %d", got)
	}
}

type stubChapterProber struct {
	facts probe.AssetFacts
	calls atomic.Int64
}

func (p *stubChapterProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	p.calls.Add(1)
	return p.facts, nil
}

type stubProbeRepo struct {
	itemIDs []int64
	calls   atomic.Int64
}

func (r *stubProbeRepo) UpdateAssetProbeFacts(_ context.Context, _ int64, _ int32, _ probe.AssetFacts) (bool, []int64, error) {
	r.calls.Add(1)
	return true, r.itemIDs, nil
}

func (r *stubProbeRepo) MarkAssetProbeFailed(context.Context, int64, int32) (bool, error) {
	return true, nil
}

type countingInvalidatorResolver struct {
	meta        AssetMeta
	backend     storage.Backend
	invalidates atomic.Int64
}

func (r *countingInvalidatorResolver) ResolveAsset(context.Context, int64) (AssetMeta, storage.Backend, error) {
	return r.meta, r.backend, nil
}

func (r *countingInvalidatorResolver) InvalidateAsset(int64) {
	r.invalidates.Add(1)
}

func (r *countingInvalidatorResolver) InvalidateLibrary(int64) {}
func (r *countingInvalidatorResolver) InvalidateAll()          {}

func TestEnsureAssetProbedAndAnalyzeChaptersEliminatesRedundantRewritesAndInvalidations(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	chapters := []probe.ChapterFacts{
		{StartMS: 0, EndMS: 60_000, Title: "Opening"},
		{StartMS: 60_000, EndMS: 120_000, Title: "Act 1"},
	}
	prober := &stubChapterProber{
		facts: probe.AssetFacts{
			Container:   "mkv",
			DurationMS:  120_000,
			ProbeSource: probe.SourceRust,
			Chapters:    chapters,
		},
	}
	probeRepo := &stubProbeRepo{itemIDs: []int64{101}}
	stores := &stubAnalysisStores{}
	resolver := &countingInvalidatorResolver{
		meta:    AssetMeta{AssetID: 42, LibraryID: 1, RelPath: "movie.mkv", MediaRevision: 1},
		backend: mem,
	}
	catSvc := catalog.NewService(catalog.UnimplementedRepository{})
	projector := NewCatalogProjector(CatalogSyncConfig{
		NodeID:        "test",
		Catalog:       catSvc,
		AssetResolver: resolver,
	})

	an := NewAnalyzer(AnalyzerConfig{
		Prober:        prober,
		ProbeRepo:     probeRepo,
		AssetResolver: resolver,
		Catalog:       catSvc,
		Notifier:      projector,
		MarkerStore:   stores,
	})

	// 1. EnsureAssetProbedEx persists chapters via UpdateAssetProbeFacts only (no second
	//    replaceContainerChapters call) and invalidates the asset resolver exactly once.
	res, err := an.EnsureAssetProbedEx(ctx, 42, 1, "movie.mkv", 1, mem, time.Second, false)
	if err != nil || !res.Updated {
		t.Fatalf("EnsureAssetProbedEx = (%+v, %v), want Updated=true", res, err)
	}
	if got := probeRepo.calls.Load(); got != 1 {
		t.Fatalf("UpdateAssetProbeFacts calls = %d, want 1", got)
	}
	if got := stores.replaceCalls.Load(); got != 0 {
		t.Fatalf("EnsureAssetProbedEx invoked ReplaceContainerChapters %d times, want 0", got)
	}
	if got := resolver.invalidates.Load(); got != 1 {
		t.Fatalf("InvalidateAsset calls = %d, want 1 (deduplicated via CatalogProjector)", got)
	}

	// 2. AnalyzeChaptersAndMarkers with alreadyProbed=true must not rewrite chapters a 3rd time
	//    and must return updated=false when no auto-detected markers were added.
	updated, err := an.AnalyzeChaptersAndMarkers(ctx, 42, mem, "movie.mkv", res.Facts.DurationMS, res.Facts.Chapters, true, nil)
	if err != nil {
		t.Fatalf("AnalyzeChaptersAndMarkers(alreadyProbed=true): %v", err)
	}
	if updated {
		t.Fatal("AnalyzeChaptersAndMarkers(alreadyProbed=true) returned updated=true with no new markers")
	}
	if got := stores.replaceCalls.Load(); got != 0 {
		t.Fatalf("AnalyzeChaptersAndMarkers(alreadyProbed=true) invoked ReplaceContainerChapters %d times, want 0", got)
	}

	// 3. Standalone AnalyzeChaptersAndMarkers with alreadyProbed=false still writes chapters.
	updated, err = an.AnalyzeChaptersAndMarkers(ctx, 42, mem, "movie.mkv", res.Facts.DurationMS, chapters, false, nil)
	if err != nil || !updated {
		t.Fatalf("AnalyzeChaptersAndMarkers(alreadyProbed=false) = (%v, %v), want (true, nil)", updated, err)
	}
	if got := stores.replaceCalls.Load(); got != 1 {
		t.Fatalf("standalone ReplaceContainerChapters calls = %d, want 1", got)
	}
}

type failingProbeTestRepo struct {
	catalog.UnimplementedRepository
	mu          sync.RWMutex
	probeSource string
	markOK      bool
	detailReads atomic.Int64
}

func (r *failingProbeTestRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailReads.Add(1)
	r.mu.RLock()
	ps := r.probeSource
	r.mu.RUnlock()
	return &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Corrupt"},
		Versions: []catalog.MediaVersion{{
			ID: 10, ItemID: itemID, Label: "default", IsDefault: true,
			Assets: []catalog.MediaAsset{{
				ID: 42, LibraryID: 1, RelPath: "corrupt.mkv", Container: "mkv",
				MediaRevision: 1, Status: "active", ProbeSource: ps,
			}},
		}},
	}, nil
}

func (r *failingProbeTestRepo) UpdateAssetProbeFacts(context.Context, int64, int32, probe.AssetFacts) (bool, []int64, error) {
	return false, nil, nil
}

func (r *failingProbeTestRepo) MarkAssetProbeFailed(context.Context, int64, int32) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probeSource = probe.SourceFailed
	return r.markOK, nil
}

type itemResolvingAssetResolver struct {
	countingInvalidatorResolver
	itemIDs []int64
}

func (r *itemResolvingAssetResolver) ResolveAssetItemIDs(context.Context, int64) ([]int64, error) {
	return r.itemIDs, nil
}

type errProber struct{ err error }

func (p errProber) Probe(context.Context, storage.Backend, string) (probe.AssetFacts, error) {
	return probe.AssetFacts{}, p.err
}

func TestMarkAssetProbeFailedInvalidatesCatalogDetailCache(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	// 1. Background EnsureAssetProbedEx marking failed MUST invalidate catalog detailCache.
	repo := &failingProbeTestRepo{probeSource: probe.SourcePending, markOK: true}
	catSvc := catalog.NewService(repo)
	access := catalog.UserAccess{UserID: 0, AllLibraries: true}

	warm, err := catSvc.GetDetailStatic(ctx, access, 101)
	if err != nil || warm.Versions[0].Assets[0].ProbeSource != probe.SourcePending {
		t.Fatalf("warm GetDetailStatic = (%+v, %v), want pending", warm, err)
	}

	resolver := &itemResolvingAssetResolver{
		countingInvalidatorResolver: countingInvalidatorResolver{
			meta:    AssetMeta{AssetID: 42, LibraryID: 1, ItemID: 101, RelPath: "corrupt.mkv", MediaRevision: 1},
			backend: mem,
		},
		itemIDs: []int64{101},
	}
	an := NewAnalyzer(AnalyzerConfig{
		Prober:        errProber{err: errors.New("invalid data found")},
		ProbeRepo:     repo,
		AssetResolver: resolver,
		Catalog:       catSvc,
	})

	res, perr := an.EnsureAssetProbedEx(ctx, 42, 1, "corrupt.mkv", 1, mem, time.Second, false)
	if perr == nil || !res.Updated {
		t.Fatalf("EnsureAssetProbedEx = (%+v, %v), want Updated=true with error", res, perr)
	}
	reloaded, err := catSvc.GetDetailStatic(ctx, access, 101)
	if err != nil || reloaded.Versions[0].Assets[0].ProbeSource != probe.SourceFailed {
		t.Fatalf("detailCache was not invalidated after MarkAssetProbeFailed: got %+v err=%v", reloaded, err)
	}

	// 2. OnDemandProbeItem when PG is ALREADY 'failed' (MarkAssetProbeFailed returns 0 rows)
	//    while detailCache still holds stale 'pending' MUST invalidate detailCache and return true.
	repo2 := &failingProbeTestRepo{probeSource: probe.SourcePending, markOK: false}
	catSvc2 := catalog.NewService(repo2)
	staleDetail, err := catSvc2.GetDetailStatic(ctx, access, 101)
	if err != nil || staleDetail.Versions[0].Assets[0].ProbeSource != probe.SourcePending {
		t.Fatalf("warm stale GetDetailStatic = (%+v, %v)", staleDetail, err)
	}
	// Simulate PG already marked failed out-of-band before on-demand probe runs.
	repo2.mu.Lock()
	repo2.probeSource = probe.SourceFailed
	repo2.mu.Unlock()

	an2 := NewAnalyzer(AnalyzerConfig{
		Prober:    errProber{err: errors.New("invalid data found")},
		ProbeRepo: repo2,
		Catalog:   catSvc2,
		TargetResolver: func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: mem}, nil
		},
	})
	if !an2.OnDemandProbeItem(ctx, staleDetail) {
		t.Fatal("OnDemandProbeItem should report true when PG is already non-pending/failed so caller reloads")
	}
	fresh, err := catSvc2.GetDetailStatic(ctx, access, 101)
	if err != nil || fresh.Versions[0].Assets[0].ProbeSource != probe.SourceFailed {
		t.Fatalf("detailCache still stale after 0-row MarkAssetProbeFailed: %+v err=%v", fresh, err)
	}
}

type stubTimelineStore struct {
	bifKey      string
	timelineKey string
	chapters    []probe.ChapterFacts
	markers     []DetectedMarker
}

func (s *stubTimelineStore) UpsertMediaAttachments(context.Context, int64, []catalog.MediaAttachment) error {
	return nil
}

func (s *stubTimelineStore) AssetAnalysisCurrent(context.Context, int64, int32) (bool, error) {
	return true, nil
}
func (s *stubTimelineStore) StoreTimelineAnalysis(_ context.Context, _ int64, _ int32, key string) (bool, error) {
	s.timelineKey = key
	return true, nil
}
func (s *stubTimelineStore) StoreAnalysisBIF(_ context.Context, _ int64, _ int32, key string) (bool, error) {
	s.bifKey = key
	return true, nil
}
func (s *stubTimelineStore) ReplaceAnalysisChapters(_ context.Context, _ int64, _ int32, ch []probe.ChapterFacts) error {
	s.chapters = append([]probe.ChapterFacts(nil), ch...)
	return nil
}
func (s *stubTimelineStore) StoreAnalysisMarkers(_ context.Context, _ int64, _ int32, m []DetectedMarker) error {
	s.markers = append([]DetectedMarker(nil), m...)
	return nil
}

func TestRunMediaAnalysis_InlineTimelineSkipsSecondFullFilePass(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "mock-analysis-inline.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s=1 GO_WANT_MEDIA_ANALYSIS_INLINE_TIMELINE=1 exec %q -test.run=^TestMediaAnalysisMockHelper$\n",
		envWantAnalysisMock, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mediaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mkv"), []byte("FAKE"), 0o600); err != nil {
		t.Fatal(err)
	}
	be, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	pool := gpupool.New(gpupool.Config{
		HelperBin:      wrapper,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	blobs := blob.NewMemoryStore()
	tlStore := &stubTimelineStore{}
	resolver := &stubAnalysisResolver{
		meta: AssetMeta{
			AssetID:       42,
			LibraryID:     7,
			RelPath:       "movie.mkv",
			MediaRevision: 1,
			FileSize:      4,
			DurationMS:    1_440_000,
			ProbeSource:   probe.SourceRust,
			AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2}},
		},
		backend: be,
	}

	an := NewAnalyzer(AnalyzerConfig{
		BGPool:          pool,
		Blobs:           blobs,
		AssetResolver:   resolver,
		AttachmentStore: tlStore,
	})

	if err := an.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:       42,
		LibraryID:     7,
		RelPath:       "movie.mkv",
		MediaRevision: 1,
		IntervalMS:    10_000,
	}, nil, nil); err != nil {
		t.Fatalf("RunMediaAnalysis: %v", err)
	}

	if tlStore.bifKey == "" || tlStore.timelineKey == "" {
		t.Fatalf("expected both bifKey and timelineKey persisted, got %+v", tlStore)
	}
	// The mock helper only implements analyze_video and rejects analyze_timeline:
	// JobsServed == 1 proves the inline timeline bypassed the second full-file pass.
	if got := pool.Stats().JobsServed; got != 1 {
		t.Fatalf("expected single fused job (JobsServed=1), got %d", got)
	}

	// Movie libraries must skip black-frame auto-marker detection while keeping container chapters.
	movieStore := &stubTimelineStore{}
	resolver.meta.LibraryKind = ingest.LibraryKindMovie
	anMovie := NewAnalyzer(AnalyzerConfig{
		BGPool:          pool,
		Blobs:           blobs,
		AssetResolver:   resolver,
		AttachmentStore: movieStore,
	})
	if err := anMovie.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:       42,
		LibraryID:     7,
		RelPath:       "movie.mkv",
		MediaRevision: 1,
		IntervalMS:    10_000,
	}, nil, nil); err != nil {
		t.Fatalf("RunMediaAnalysis(movie): %v", err)
	}
	if len(movieStore.chapters) != 1 {
		t.Fatalf("expected movie container chapters preserved, got %+v", movieStore.chapters)
	}
	if len(movieStore.markers) != 0 {
		t.Fatalf("expected movie library to skip black-frame auto markers, got %+v", movieStore.markers)
	}

	// TV libraries continue running auto-marker detection.
	tvStore := &stubTimelineStore{}
	resolver.meta.LibraryKind = ingest.LibraryKindTV
	anTV := NewAnalyzer(AnalyzerConfig{
		BGPool:          pool,
		Blobs:           blobs,
		AssetResolver:   resolver,
		AttachmentStore: tvStore,
	})
	if err := anTV.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:       42,
		LibraryID:     7,
		RelPath:       "movie.mkv",
		MediaRevision: 1,
		IntervalMS:    10_000,
	}, nil, nil); err != nil {
		t.Fatalf("RunMediaAnalysis(tv): %v", err)
	}
	if len(tvStore.markers) != 1 || tvStore.markers[0].Kind != "intro" {
		t.Fatalf("expected tv library to detect auto markers, got %+v", tvStore.markers)
	}
}

type countingCatalogNotifier struct {
	calls atomic.Int64
}

func (n *countingCatalogNotifier) NotifyCatalogChanged(_ context.Context, _ catalog.CatalogDelta) {
	n.calls.Add(1)
}

type stubAttachmentProber struct {
	facts probe.AssetFacts
	fonts []ExtractedFont
	calls atomic.Int64
}

func (p *stubAttachmentProber) Probe(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, error) {
	p.calls.Add(1)
	return p.facts, nil
}

func (p *stubAttachmentProber) ProbeWithAttachments(_ context.Context, _ storage.Backend, _ string) (probe.AssetFacts, []ExtractedFont, bool, error) {
	p.calls.Add(1)
	return p.facts, p.fonts, true, nil
}

func writeAnalysisMockWrapper(t *testing.T, inlineTimeline bool) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "mock-analysis.sh")
	inlineEnv := ""
	if inlineTimeline {
		inlineEnv = "GO_WANT_MEDIA_ANALYSIS_INLINE_TIMELINE=1 "
	}
	script := fmt.Sprintf("#!/bin/sh\n%s=1 %sexec %q -test.run=^TestMediaAnalysisMockHelper$\n",
		envWantAnalysisMock, inlineEnv, os.Args[0])
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func TestRunMediaAnalysis_SkipsMusicAndAudioOnlyAssets(t *testing.T) {
	be := storage.NewMemoryBackend()
	defer be.Close()

	wrapper := writeAnalysisMockWrapper(t, false)
	pool := gpupool.New(gpupool.Config{
		HelperBin:      wrapper,
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	cases := []struct {
		name string
		meta AssetMeta
	}{
		{
			name: "music library",
			meta: AssetMeta{
				AssetID:       101,
				LibraryID:     8,
				LibraryKind:   ingest.LibraryKindMusic,
				RelPath:       "album/track01.flac",
				MediaRevision: 1,
				ProbeSource:   probe.SourceRust,
			},
		},
		{
			name: "probed audio-only container in movie library",
			meta: AssetMeta{
				AssetID:       102,
				LibraryID:     9,
				LibraryKind:   ingest.LibraryKindMovie,
				Container:     "m4a",
				RelPath:       "extras/commentary.m4a",
				MediaRevision: 1,
				ProbeSource:   probe.SourceRust,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &stubAnalysisResolver{meta: tc.meta, backend: be}
			an := NewAnalyzer(AnalyzerConfig{
				BGPool:        pool,
				Blobs:         blob.NewMemoryStore(),
				AssetResolver: resolver,
			})
			if err := an.RunMediaAnalysis(context.Background(), AnalysisPayload{
				AssetID:       tc.meta.AssetID,
				LibraryID:     tc.meta.LibraryID,
				RelPath:       tc.meta.RelPath,
				MediaRevision: tc.meta.MediaRevision,
			}, nil, nil); err != nil {
				t.Fatalf("RunMediaAnalysis: %v", err)
			}
		})
	}
	if got := pool.Stats().JobsServed; got != 0 {
		t.Fatalf("expected 0 Rust helper jobs for music/audio-only assets, got %d", got)
	}
}

func TestRunMediaAnalysis_NoSilentTimelineFallbackAndSingleInvalidation(t *testing.T) {
	mediaDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(mediaDir, "film.mkv"), []byte("FAKE"), 0o600); err != nil {
		t.Fatal(err)
	}
	be, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	// Case 1: Empty TimelineJSON must NOT invoke a second full-file analyze_timeline job.
	poolNoTL := gpupool.New(gpupool.Config{
		HelperBin:      writeAnalysisMockWrapper(t, false),
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := poolNoTL.Start(context.Background()); err != nil {
		t.Fatalf("poolNoTL.Start: %v", err)
	}
	defer func() { _ = poolNoTL.Close(context.Background()) }()

	tlStore := &stubTimelineStore{}
	notifier := &countingCatalogNotifier{}
	resolver := &stubAnalysisResolver{
		meta: AssetMeta{
			AssetID:       55,
			LibraryID:     7,
			LibraryKind:   ingest.LibraryKindTV,
			RelPath:       "film.mkv",
			MediaRevision: 1,
			FileSize:      4,
			DurationMS:    1_440_000,
			ProbeSource:   probe.SourceRust,
			AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Channels: 2}},
		},
		backend: be,
	}
	an := NewAnalyzer(AnalyzerConfig{
		BGPool:          poolNoTL,
		Blobs:           blob.NewMemoryStore(),
		AssetResolver:   resolver,
		AttachmentStore: tlStore,
		Notifier:        notifier,
	})
	if err := an.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:       55,
		LibraryID:     7,
		RelPath:       "film.mkv",
		MediaRevision: 1,
	}, nil, nil); err != nil {
		t.Fatalf("RunMediaAnalysis(no inline timeline): %v", err)
	}
	if got := poolNoTL.Stats().JobsServed; got != 1 {
		t.Fatalf("expected 1 job with no full-file timeline fallback, got %d", got)
	}
	if tlStore.timelineKey != "" {
		t.Fatalf("expected empty timelineKey when inline timeline omitted, got %q", tlStore.timelineKey)
	}
	if got := notifier.calls.Load(); got != 1 {
		t.Fatalf("expected 1 consolidated catalog invalidation, got %d", got)
	}

	// Case 2: Inline timeline present must still emit only ONE consolidated invalidation.
	poolWithTL := gpupool.New(gpupool.Config{
		HelperBin:      writeAnalysisMockWrapper(t, true),
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    3 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := poolWithTL.Start(context.Background()); err != nil {
		t.Fatalf("poolWithTL.Start: %v", err)
	}
	defer func() { _ = poolWithTL.Close(context.Background()) }()

	tlStore2 := &stubTimelineStore{}
	notifier2 := &countingCatalogNotifier{}
	an2 := NewAnalyzer(AnalyzerConfig{
		BGPool:          poolWithTL,
		Blobs:           blob.NewMemoryStore(),
		AssetResolver:   resolver,
		AttachmentStore: tlStore2,
		Notifier:        notifier2,
	})
	if err := an2.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:       55,
		LibraryID:     7,
		RelPath:       "film.mkv",
		MediaRevision: 1,
	}, nil, nil); err != nil {
		t.Fatalf("RunMediaAnalysis(with inline timeline): %v", err)
	}
	if tlStore2.bifKey == "" || tlStore2.timelineKey == "" {
		t.Fatalf("expected both bifKey and timelineKey persisted, got %+v", tlStore2)
	}
	if got := notifier2.calls.Load(); got != 1 {
		t.Fatalf("expected 1 consolidated catalog invalidation for BIF+timeline, got %d", got)
	}
}

func TestEnsureAssetProbedEx_PersistsInlineMKVFontsInSingleProbe(t *testing.T) {
	be := storage.NewMemoryBackend()
	defer be.Close()
	blobs := blob.NewMemoryStore()
	stores := &stubAnalysisStores{}
	notifier := &countingCatalogNotifier{}
	prober := &stubAttachmentProber{
		facts: probe.AssetFacts{
			Container:       "mkv",
			DurationMS:      1_440_000,
			AttachmentCount: 1,
			Streams: []probe.StreamFacts{
				{Index: 0, Kind: probe.KindVideo, Codec: "hevc"},
				{Index: 1, Kind: probe.KindSubtitle, Codec: "ass"},
			},
		},
		fonts: []ExtractedFont{
			{StreamIndex: 2, Filename: "NotoSans.ttf", MimeType: "font/ttf", Data: []byte("fake-ttf-bytes")},
		},
	}
	an := NewAnalyzer(AnalyzerConfig{
		Blobs:           blobs,
		Prober:          prober,
		ProbeRepo:       &stubProbeRepo{itemIDs: []int64{301}},
		AttachmentStore: stores,
		Notifier:        notifier,
	})

	res, err := an.EnsureAssetProbedEx(context.Background(), 77, 5, "anime/ep01.mkv", 1, be, time.Second, false)
	if err != nil {
		t.Fatalf("EnsureAssetProbedEx: %v", err)
	}
	if !res.Updated || !res.FontsHandled || !res.FontsPersisted {
		t.Fatalf("unexpected ProbeFlightResult: %+v", res)
	}
	if len(stores.attachments) != 1 || stores.attachments[0].Filename != "NotoSans.ttf" {
		t.Fatalf("expected inline font persisted once, got %+v", stores.attachments)
	}
	if got := prober.calls.Load(); got != 1 {
		t.Fatalf("prober calls = %d, want 1", got)
	}
	if got := notifier.calls.Load(); got != 1 {
		t.Fatalf("notifier calls = %d, want 1", got)
	}
}

type recordingRelPathProber struct {
	mu    sync.Mutex
	paths []string
}

func (p *recordingRelPathProber) Probe(_ context.Context, _ storage.Backend, relPath string) (probe.AssetFacts, error) {
	p.mu.Lock()
	p.paths = append(p.paths, relPath)
	p.mu.Unlock()
	return probe.AssetFacts{
		Container:   "mp4",
		DurationMS:  120_000,
		ProbeSource: probe.SourceRust,
	}, nil
}

func TestOnDemandProbeItemForTargetScopesProbing(t *testing.T) {
	ctx := context.Background()
	mem := storage.NewMemoryBackend()
	defer mem.Close()

	makeDetail := func() *catalog.ItemDetail {
		return &catalog.ItemDetail{
			ItemSummary: catalog.ItemSummary{ID: 500, LibraryID: 1, Kind: catalog.KindMovie, Title: "Multi-Version"},
			Versions: []catalog.MediaVersion{
				{
					ID: 10, ItemID: 500, Label: "4K", IsDefault: true,
					Assets: []catalog.MediaAsset{
						{ID: 101, VersionID: 10, RelPath: "v4k-part1.mp4", MediaRevision: 1, Status: "active", ProbeSource: probe.SourcePending},
						{ID: 102, VersionID: 10, RelPath: "v4k-part2.mp4", MediaRevision: 1, Status: "active", ProbeSource: probe.SourcePending},
					},
				},
				{
					ID: 20, ItemID: 500, Label: "1080p",
					Assets: []catalog.MediaAsset{
						{ID: 201, VersionID: 20, RelPath: "v1080p.mp4", MediaRevision: 1, Status: "active", ProbeSource: probe.SourcePending},
					},
				},
			},
		}
	}

	t.Run("target_single_asset_id", func(t *testing.T) {
		prober := &recordingRelPathProber{}
		an := NewAnalyzer(AnalyzerConfig{
			Prober:    prober,
			ProbeRepo: &stubProbeRepo{itemIDs: []int64{500}},
			TargetResolver: func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
				return ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: mem}, nil
			},
		})
		if !an.OnDemandProbeItemForTarget(ctx, makeDetail(), 10, 102) {
			t.Fatal("expected OnDemandProbeItemForTarget to probe asset 102")
		}
		if len(prober.paths) != 1 || prober.paths[0] != "v4k-part2.mp4" {
			t.Fatalf("probed paths = %v, want [v4k-part2.mp4]", prober.paths)
		}
	})

	t.Run("target_single_version_id", func(t *testing.T) {
		prober := &recordingRelPathProber{}
		an := NewAnalyzer(AnalyzerConfig{
			Prober:    prober,
			ProbeRepo: &stubProbeRepo{itemIDs: []int64{500}},
			TargetResolver: func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
				return ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: mem}, nil
			},
		})
		if !an.OnDemandProbeItemForTarget(ctx, makeDetail(), 20, 0) {
			t.Fatal("expected OnDemandProbeItemForTarget to probe version 20")
		}
		if len(prober.paths) != 1 || prober.paths[0] != "v1080p.mp4" {
			t.Fatalf("probed paths = %v, want [v1080p.mp4]", prober.paths)
		}
	})
}
