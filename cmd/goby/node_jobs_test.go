package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/jobs/handlers"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

type memEmbeddedSubtitleAndAttachmentStore struct {
	mu          sync.Mutex
	codecs      map[int]string
	blobs       map[int]string
	attachments map[string]catalog.MediaAttachment
	chapters    map[int64][]probe.ChapterFacts
}

func (s *memEmbeddedSubtitleAndAttachmentStore) ReplaceSidecarSubtitles(context.Context, int64, int32, string, []media.ExternalSubtitleRecord) (bool, error) {
	return true, nil
}

func (s *memEmbeddedSubtitleAndAttachmentStore) SetEmbeddedSubtitleBlob(_ context.Context, _ int64, streamIndex int, blobKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blobs == nil {
		s.blobs = make(map[int]string)
	}
	s.blobs[streamIndex] = blobKey
	return nil
}

func (s *memEmbeddedSubtitleAndAttachmentStore) SetEmbeddedSubtitleBlobAndCodec(_ context.Context, _ int64, streamIndex int, blobKey, codec string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blobs == nil {
		s.blobs = make(map[int]string)
	}
	if s.codecs == nil {
		s.codecs = make(map[int]string)
	}
	s.blobs[streamIndex] = blobKey
	if codec != "" {
		s.codecs[streamIndex] = codec
	}
	return nil
}

func (s *memEmbeddedSubtitleAndAttachmentStore) UpsertMediaAttachments(_ context.Context, _ int64, attachments []catalog.MediaAttachment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attachments == nil {
		s.attachments = make(map[string]catalog.MediaAttachment)
	}
	for _, att := range attachments {
		s.attachments[att.Filename] = att
	}
	return nil
}

func (s *memEmbeddedSubtitleAndAttachmentStore) ReplaceContainerChapters(_ context.Context, assetID int64, chapters []probe.ChapterFacts) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.chapters == nil {
		s.chapters = make(map[int64][]probe.ChapterFacts)
	}
	cp := make([]probe.ChapterFacts, len(chapters))
	copy(cp, chapters)
	s.chapters[assetID] = cp
	return nil
}

func TestClassifyChapterMarkerKind(t *testing.T) {
	cases := []struct {
		title string
		want  string
	}{
		{"Opening", "intro"},
		{"OP", "intro"},
		{"Intro", "intro"},
		{"Opening Theme", "intro"},
		{"片头曲", "intro"},
		{"Credits", "credits"},
		{"End Credits", "credits"},
		{"ED", "credits"},
		{"Ending Theme", "credits"},
		{"片尾", "credits"},
		{"Chapter 01: Arrival", ""},
	}
	for _, tc := range cases {
		if got := media.ClassifyChapterMarkerKind(tc.title); got != tc.want {
			t.Fatalf("media.ClassifyChapterMarkerKind(%q) = %q, want %q", tc.title, got, tc.want)
		}
	}
}

// TestNodeJobsFakeBGHelperProcess implements the resident helper IPC protocol
// for extract_subs, build_bif, and probe jobs in unit tests (zero CLI ffmpeg).
func TestNodeJobsFakeBGHelperProcess(t *testing.T) {
	if os.Getenv("GOBY_NODE_JOBS_FAKE_BG") != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	logPath := os.Getenv("GOBY_NODE_JOBS_FAKE_LOG")
	for {
		msg, fds, err := conn.RecvMessage()
		if err != nil {
			os.Exit(0)
		}
		switch msg.Op {
		case helperwire.OpHello:
			for _, f := range fds {
				_ = f.Close()
			}
			_ = conn.Send(helperwire.Message{
				Op:            helperwire.OpReady,
				PID:           os.Getpid(),
				HWBackend:     "software",
				SupportedJobs: []string{"extract_subs", "build_bif", "probe"},
			})
		case helperwire.OpRun:
			var outF *os.File
			for i, role := range msg.FDs {
				if i < len(fds) {
					if role == "out" {
						outF = fds[i]
					} else {
						_ = fds[i].Close()
					}
				}
			}
			if logPath != "" {
				if lf, lerr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); lerr == nil {
					_, _ = fmt.Fprintf(lf, "%s\n", msg.Kind)
					_ = lf.Close()
				}
			}
			var resultJSON json.RawMessage
			switch msg.Kind {
			case helperwire.JobKindExtractSubs:
				var buf bytes.Buffer
				writeSub := func(idx int, codec, body string) {
					buf.WriteByte(media.RustSubRecordKindSubtitle)
					_ = binary.Write(&buf, binary.BigEndian, uint32(idx))
					_ = binary.Write(&buf, binary.BigEndian, uint16(len(codec)))
					buf.WriteString(codec)
					_ = binary.Write(&buf, binary.BigEndian, uint32(len(body)))
					buf.WriteString(body)
				}
				writeAtt := func(idx int, name, mime, body string) {
					buf.WriteByte(media.RustSubRecordKindAttachment)
					_ = binary.Write(&buf, binary.BigEndian, uint32(idx))
					_ = binary.Write(&buf, binary.BigEndian, uint16(len(name)))
					buf.WriteString(name)
					_ = binary.Write(&buf, binary.BigEndian, uint16(len(mime)))
					buf.WriteString(mime)
					_ = binary.Write(&buf, binary.BigEndian, uint32(len(body)))
					buf.WriteString(body)
				}
				writeSub(2, "ass", "[Script Info]\nScriptType: v4.00+\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\\an8}Styled ASS!\n")
				writeSub(3, "webvtt", "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nConverted SRT\n")
				writeAtt(5, "NotoSans-Regular.ttf", "font/ttf", "TTF-FONT-DATA")
				writeAtt(6, "TitleFont.otf", "font/otf", "OTF-FONT-DATA")
				writeAtt(7, "Caption.woff2", "font/woff2", "WOFF2-FONT-DATA")
				if outF != nil {
					_, _ = outF.Write(buf.Bytes())
					_ = outF.Close()
				}
			case helperwire.JobKindBuildBIF:
				var bifBuf bytes.Buffer
				_ = testutil.EncodeBIF(&bifBuf, media.DefaultTrickplayIntervalMS, [][]byte{
					[]byte("\xff\xd8\xff\xe0FRAME1\xff\xd9"),
					[]byte("\xff\xd8\xff\xe0FRAME2\xff\xd9"),
					[]byte("\xff\xd8\xff\xe0FRAME3\xff\xd9"),
				})
				if outF != nil {
					_, _ = outF.Write(bifBuf.Bytes())
					_ = outF.Close()
				}
			case helperwire.JobKindAnalyzeVideo:
				var bifBuf bytes.Buffer
				_ = testutil.EncodeBIF(&bifBuf, media.DefaultTrickplayIntervalMS, [][]byte{
					[]byte("\xff\xd8\xff\xe0FRAME1\xff\xd9"),
					[]byte("\xff\xd8\xff\xe0FRAME2\xff\xd9"),
					[]byte("\xff\xd8\xff\xe0FRAME3\xff\xd9"),
				})
				if outF != nil {
					_, _ = outF.Write(bifBuf.Bytes())
					_ = outF.Close()
				}
				resultJSON = json.RawMessage(`{"bif_frames":3,"bif_interval_ms":10000,"markers":[],"chapters":[{"start_ms":0,"end_ms":60000,"title":"Opening"},{"start_ms":60000,"end_ms":120000,"title":"Act Two"}],"frames_scanned":3,"duration_ms":120000}`)
			case helperwire.JobKindProbe:
				if outF != nil {
					_ = outF.Close()
				}
				resultJSON = json.RawMessage(`{"container":"matroska","duration_ms":120000,"streams":[],"chapters":[{"start_ms":0,"end_ms":60000,"title":"Opening"},{"start_ms":60000,"end_ms":120000,"title":"Act Two"}]}`)
			default:
				if outF != nil {
					_ = outF.Close()
				}
			}
			_ = conn.Send(helperwire.Message{
				Op:     helperwire.OpDone,
				ID:     msg.ID,
				Frames: 1,
				Result: resultJSON,
			})
		case helperwire.OpShutdown:
			os.Exit(0)
		}
	}
}

func writeNodeJobsFakeBGHelperScript(t *testing.T, logPath string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "fake-bg-helper.sh")
	script := fmt.Sprintf("#!/bin/sh\nGOBY_NODE_JOBS_FAKE_BG=1 GOBY_NODE_JOBS_FAKE_LOG=%q exec %q -test.run=^TestNodeJobsFakeBGHelperProcess$\n", logPath, os.Args[0])
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake bg helper script: %v", err)
	}
	return scriptPath
}

func TestSinglePassEmbeddedSubtitleAndFontExtraction(t *testing.T) {
	ctx := context.Background()

	mediaRoot := t.TempDir()
	mkvRel := "Anime/Episode01.mkv"
	mkvFull := filepath.Join(mediaRoot, filepath.FromSlash(mkvRel))
	if err := os.MkdirAll(filepath.Dir(mkvFull), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(mkvFull, []byte("synthetic-mkv"), 0o644); err != nil {
		t.Fatalf("write mkv: %v", err)
	}

	posix, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	callLog := filepath.Join(t.TempDir(), "calls.log")
	helperScript := writeNodeJobsFakeBGHelperScript(t, callLog)
	bgPool := gpupool.New(gpupool.Config{
		HelperBin: helperScript,
		Lane:      helperwire.LaneBackground,
		PoolSize:  1,
		CacheDir:  t.TempDir(),
		Hardware:  hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := bgPool.Start(ctx); err != nil {
		t.Fatalf("start fake bgPool: %v", err)
	}
	defer func() { _ = bgPool.Close(context.Background()) }()

	memBlobs := blob.NewMemoryStore()
	subStore := &memEmbeddedSubtitleAndAttachmentStore{
		codecs: map[int]string{
			2: "ass",
			3: "subrip",
			4: "hdmv_pgs_subtitle",
		},
	}

	subPipeline := media.NewSubtitlePipeline(media.SubtitlePipelineConfig{
		BGPool: bgPool,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Blobs:  memBlobs,
	})

	updated, err := subPipeline.ExtractEmbeddedSubtitles(ctx, posix, ingest.SubtitleExtractPayload{
		LibraryID:             1,
		AssetID:               42,
		RelPath:               mkvRel,
		EmbeddedStreamIndices: []int{2, 3, 4},
	}, subStore, 8<<20)
	if err != nil {
		t.Fatalf("extractEmbeddedSubtitles failed: %v", err)
	}
	if !updated {
		t.Fatalf("expected updated=true")
	}

	// Verify Rust background helper ran exactly ONCE (single-pass extract_subs).
	rawLog, err := os.ReadFile(callLog)
	if err != nil {
		t.Fatalf("read call log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 1 || lines[0] != helperwire.JobKindExtractSubs {
		t.Fatalf("expected 1 single-pass extract_subs helper call, got %v", lines)
	}

	// Verify ASS was preserved natively with codec "ass".
	assKey := subStore.blobs[2]
	if assKey == "" {
		t.Fatalf("missing extracted ASS blob key for stream 2")
	}
	if gotCodec := subStore.codecs[2]; gotCodec != "ass" {
		t.Fatalf("stream 2 codec = %q, want ass", gotCodec)
	}
	assRC, _, err := memBlobs.Get(ctx, assKey)
	if err != nil {
		t.Fatalf("blobs.Get(ass): %v", err)
	}
	assBytes, _ := io.ReadAll(assRC)
	_ = assRC.Close()
	if !strings.Contains(string(assBytes), "[Script Info]") || !strings.Contains(string(assBytes), `{\an8}Styled ASS!`) {
		t.Fatalf("ASS content not preserved natively: %q", string(assBytes))
	}

	// Verify SRT/subrip was converted to WebVTT and codec updated to "webvtt".
	vttKey := subStore.blobs[3]
	if vttKey == "" {
		t.Fatalf("missing extracted WebVTT blob key for stream 3")
	}
	if gotCodec := subStore.codecs[3]; gotCodec != "webvtt" {
		t.Fatalf("stream 3 codec = %q, want webvtt", gotCodec)
	}
	vttRC, _, err := memBlobs.Get(ctx, vttKey)
	if err != nil {
		t.Fatalf("blobs.Get(vtt): %v", err)
	}
	vttBytes, _ := io.ReadAll(vttRC)
	_ = vttRC.Close()
	if !strings.HasPrefix(string(vttBytes), "WEBVTT") {
		t.Fatalf("expected WEBVTT content, got %q", string(vttBytes))
	}

	// Verify PGS stream 4 was skipped.
	if subStore.blobs[4] != "" {
		t.Fatalf("bitmap PGS stream 4 must not have a text blob key: %q", subStore.blobs[4])
	}

	// Verify font attachments were ingested into BlobStore and upserted into asset attachments.
	if len(subStore.attachments) != 3 {
		t.Fatalf("expected 3 font attachments (ignoring cover.jpg), got %d: %+v", len(subStore.attachments), subStore.attachments)
	}
	for filename, wantMime := range map[string]string{
		"NotoSans-Regular.ttf": "font/ttf",
		"TitleFont.otf":        "font/otf",
		"Caption.woff2":        "font/woff2",
	} {
		att, ok := subStore.attachments[filename]
		if !ok {
			t.Fatalf("missing attachment %q in %+v", filename, subStore.attachments)
		}
		if att.AssetID != 42 || att.MimeType != wantMime || att.BlobKey == "" {
			t.Fatalf("unexpected attachment record for %q: %+v", filename, att)
		}
		rc, _, err := memBlobs.Get(ctx, att.BlobKey)
		if err != nil {
			t.Fatalf("font blob %q missing from BlobStore: %v", filename, err)
		}
		data, _ := io.ReadAll(rc)
		_ = rc.Close()
		if len(data) == 0 {
			t.Fatalf("font blob %q is empty", filename)
		}
	}
	if _, found := subStore.attachments["cover.jpg"]; found {
		t.Fatalf("non-font attachment cover.jpg should not be stored as ASS font")
	}
}

type stubSubtitleItemResolverStore struct {
	itemIDByAsset map[int64]int64
}

func (s *stubSubtitleItemResolverStore) ReplaceSidecarSubtitles(context.Context, int64, int32, string, []media.ExternalSubtitleRecord) (bool, error) {
	return true, nil
}

func (s *stubSubtitleItemResolverStore) ResolveAssetItemID(_ context.Context, assetID int64) (int64, error) {
	return s.itemIDByAsset[assetID], nil
}

type countingCatalogRepo struct {
	catalog.UnimplementedRepository
	listLibrariesCalls atomic.Int32
}

func (r *countingCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	r.listLibrariesCalls.Add(1)
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: "movie"}}, nil
}

func (r *countingCatalogRepo) GetItemDetail(context.Context, int64) (*catalog.ItemDetail, error) {
	return nil, catalog.ErrNotFound
}

type stubIngestRepoForJobTest struct {
	mu      sync.Mutex
	nextID  int64
	pending []ingest.PendingLocalIngestAsset
}

func (r *stubIngestRepoForJobTest) ClaimPendingLocalIngestAssets(_ context.Context, afterID int64, limit int) ([]ingest.PendingLocalIngestAsset, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []ingest.PendingLocalIngestAsset
	for _, p := range r.pending {
		if p.AssetID > afterID {
			out = append(out, p)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (r *stubIngestRepoForJobTest) MarkLocalIngestRevision(_ context.Context, assetID int64, _ int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.pending[:0]
	for _, p := range r.pending {
		if p.AssetID != assetID {
			kept = append(kept, p)
		}
	}
	r.pending = kept
	return nil
}

func (r *stubIngestRepoForJobTest) RecordLocalIngestFailure(context.Context, int64, int32, time.Duration) error {
	return nil
}

func (r *stubIngestRepoForJobTest) HasAnyAssets(context.Context, int64) (bool, error) {
	return false, nil
}

func (r *stubIngestRepoForJobTest) LoadExistingAssetsPage(context.Context, int64, string, string, int) (ingest.ExistingAssetPage, error) {
	return ingest.ExistingAssetPage{Done: true}, nil
}

func (r *stubIngestRepoForJobTest) LoadExistingAssetsByPaths(context.Context, int64, []string) (map[string]ingest.ExistingAsset, error) {
	return nil, nil
}

func (r *stubIngestRepoForJobTest) LoadActiveAssetsPage(context.Context, int64, string, int) (ingest.ActiveAssetPage, error) {
	return ingest.ActiveAssetPage{Done: true}, nil
}

func (r *stubIngestRepoForJobTest) LoadRelocationCandidates(context.Context, int64, []ingest.FingerprintSizeKey) ([]ingest.ExistingAsset, error) {
	return nil, nil
}

func (r *stubIngestRepoForJobTest) RelocateAssets(context.Context, int64, []ingest.RelocateRequest) ([]ingest.UpsertedRecord, error) {
	return nil, nil
}

func (r *stubIngestRepoForJobTest) UpsertBatch(_ context.Context, libraryID int64, batch ingest.IngestBatch) ([]ingest.UpsertedRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]ingest.UpsertedRecord, 0, len(batch.Assets))
	for _, a := range batch.Assets {
		r.nextID++
		rec := ingest.UpsertedRecord{
			ItemID:        r.nextID,
			VersionID:     r.nextID,
			AssetID:       r.nextID,
			RelPath:       a.RelPath,
			MediaRevision: 1,
		}
		out = append(out, rec)
		r.pending = append(r.pending, ingest.PendingLocalIngestAsset{
			AssetID:       rec.AssetID,
			LibraryID:     libraryID,
			ItemID:        rec.ItemID,
			RelPath:       a.RelPath,
			MediaRevision: rec.MediaRevision,
			ProbeSource:   a.Facts.ProbeSource,
			Hints: ingest.AssetLocalIngestHints{
				SidecarSubtitles: a.SidecarSubtitles,
				SubtitleDigest:   ingest.SubtitleSidecarDigest(a.SidecarDigest),
			},
		})
	}
	return out, nil
}

func (r *stubIngestRepoForJobTest) UpsertBatchWithQueue(
	ctx context.Context,
	libraryID int64,
	batch ingest.IngestBatch,
	queue jobs.Queue,
	buildJobs func(records []ingest.UpsertedRecord) []jobs.EnqueueRequest,
) ([]ingest.UpsertedRecord, int, error) {
	recs, err := r.UpsertBatch(ctx, libraryID, batch)
	if err != nil {
		return nil, 0, err
	}
	if queue == nil || buildJobs == nil {
		return recs, 0, nil
	}
	reqs := buildJobs(recs)
	if len(reqs) == 0 {
		return recs, 0, nil
	}
	if be, ok := queue.(jobs.BatchEnqueuer); ok {
		inserted, err := be.EnqueueBatch(ctx, reqs)
		return recs, inserted, err
	}
	inserted := 0
	for _, req := range reqs {
		if _, ok, err := queue.Enqueue(ctx, req); err != nil {
			return recs, inserted, err
		} else if ok {
			inserted++
		}
	}
	return recs, inserted, nil
}

func (r *stubIngestRepoForJobTest) MarkMissing(context.Context, int64, []string) (int, error) {
	return 0, nil
}

func (r *stubIngestRepoForJobTest) UpdateSidecarDigests(context.Context, int64, []ingest.SidecarDigestUpdate) error {
	return nil
}

func (r *stubIngestRepoForJobTest) UpdateSidecarDigestsWithQueue(
	ctx context.Context,
	_ int64,
	_ []ingest.SidecarDigestUpdate,
	queue jobs.Queue,
	reqs []jobs.EnqueueRequest,
) (int, error) {
	if len(reqs) == 0 || queue == nil {
		return 0, nil
	}
	if be, ok := queue.(jobs.BatchEnqueuer); ok {
		return be.EnqueueBatch(ctx, reqs)
	}
	return 0, nil
}

func TestJobHandlersPrefixScanSmallDeltaAndSubtitleDeltaItemID(t *testing.T) {
	ctx := context.Background()
	memBackend := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()
	_ = memBackend.Put("Scoped/Movie (2024).mp4", []byte("synthetic"), t0, "")
	_ = memBackend.Put("Scoped/Movie (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")
	_ = memBackend.Put("Other/Ignored (2024).mp4", []byte("synthetic"), t0, "")

	var (
		mu          sync.Mutex
		deltaEvents []catalog.CatalogDelta
	)
	notifier := catalog.CatalogNotifierFunc(func(_ context.Context, d catalog.CatalogDelta) {
		mu.Lock()
		deltaEvents = append(deltaEvents, d)
		mu.Unlock()
	})

	catRepo := &countingCatalogRepo{}
	catSvc := catalog.NewService(catRepo)
	q := jobs.NewPGQueue(pgtest.Open(t))
	runner := jobs.NewRunner(q, jobs.RunnerConfig{
		NodeID:           "test-worker",
		Concurrency:      1,
		LeaseDuration:    5 * time.Second,
		FallbackInterval: 10 * time.Millisecond,
	})
	ingestRepo := &stubIngestRepoForJobTest{}
	var sweeper *ingest.AssetLocalIngestSweeper
	scanner := ingest.NewScanner(ingestRepo, q, nil, ingest.ScannerConfig{
		Workers:   2,
		BatchSize: 16,
		OnCatalogDelta: func(evCtx context.Context, ev ingest.CatalogDeltaEvent) {
			notifier.NotifyCatalogChanged(evCtx, catalog.CatalogDelta{
				LibraryID:     ev.LibraryID,
				ItemIDs:       ev.ItemIDs,
				Upserted:      ev.Upserted,
				MarkedMissing: ev.MarkedMissing,
			})
		},
		OnJobsEnqueued: runner.Wake,
		OnLocalIngestPending: func() {
			if sweeper != nil {
				sweeper.Wake()
			}
		},
	})
	metaSvc := metadata.NewService(nil, blob.NewMemoryStore())

	blobs := blob.NewMemoryStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	subStore := &stubSubtitleItemResolverStore{
		itemIDByAsset: map[int64]int64{99: 555},
	}
	resolver := func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
		return ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: memBackend}, nil
	}
	handlerDeps := handlers.Deps{
		NodeID:                "test-node",
		Logger:                logger,
		Blobs:                 blobs,
		Notifier:              notifier,
		Catalog:               catSvc,
		Scanner:               scanner,
		Metadata:              metaSvc,
		Runner:                runner,
		TargetResolver:        resolver,
		ExternalSubtitleStore: subStore,
		Subtitles: media.NewSubtitlePipeline(media.SubtitlePipelineConfig{
			Blobs:  blobs,
			Logger: logger,
		}),
	}
	handlers.RegisterAll(handlerDeps)
	sweeper = ingest.NewAssetLocalIngestSweeper(ingestRepo, ingest.LocalIngestSweeperConfig{
		Logger: logger,
		Process: func(sweepCtx context.Context, asset ingest.PendingLocalIngestAsset) error {
			return handlers.RunAssetLocalIngest(sweepCtx, handlerDeps, asset.ToPayload())
		},
	})

	runCtx, cancelRunner := context.WithCancel(ctx)
	runner.Start(runCtx)
	sweeper.Start(runCtx)
	defer func() {
		cancelRunner()
		sweeper.Stop()
		runner.Stop()
	}()

	// 1. Prefix-scoped scan: visits only "Scoped/" (1 item <= 32) and must NOT force RefreshLibrary.
	_, _, err := runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindLibraryScan,
		ResourceKey: "library:1:prefix:Scoped",
		Payload: map[string]any{
			"library_id": 1,
			"prefix":     "Scoped",
		},
	})
	if err != nil {
		t.Fatalf("Enqueue scan: %v", err)
	}

	// 2. SubtitleExtract resolves item_id via AssetItemIDResolver when absent from payload and notifies CatalogNotifier.
	_, _, err = runner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "sub:99",
		Payload: ingest.SubtitleExtractPayload{
			LibraryID:        1,
			AssetID:          99,
			RelPath:          "Scoped/Movie (2024).mp4",
			SidecarSubtitles: []string{"Scoped/Movie (2024).en.srt"},
		},
	})
	if err != nil {
		t.Fatalf("Enqueue subtitle_extract: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	foundScanDelta := false
	foundSubDelta1 := false
	foundSubDelta99 := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, ev := range deltaEvents {
			if ev.Upserted > 0 {
				foundScanDelta = true
			}
			if ev.Reason == "subtitle_extract" && len(ev.AssetIDs) > 0 {
				switch ev.AssetIDs[0] {
				case 1:
					foundSubDelta1 = true
				case 99:
					foundSubDelta99 = true
				}
			}
		}
		mu.Unlock()
		if foundScanDelta && foundSubDelta1 && foundSubDelta99 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if !foundScanDelta {
		t.Fatalf("expected library_scan CatalogDelta notification")
	}
	if catRepo.listLibrariesCalls.Load() != 0 {
		t.Fatalf("small delta scan should not force full RefreshLibrary, got %d ListLibraries calls", catRepo.listLibrariesCalls.Load())
	}
	if !foundSubDelta1 || !foundSubDelta99 {
		t.Fatalf("expected both subtitle_extract CatalogDelta notifications (asset 1=%v, asset 99=%v)", foundSubDelta1, foundSubDelta99)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range deltaEvents {
		if ev.Reason == "subtitle_extract" && len(ev.AssetIDs) > 0 {
			aid := ev.AssetIDs[0]
			var gotID int64
			if len(ev.ItemIDs) > 0 {
				gotID = ev.ItemIDs[0]
			}
			if aid == 1 && gotID != 1 {
				t.Fatalf("subtitle_extract delta for asset 1 missing expected item_id=1: %+v", ev)
			}
			if aid == 99 && gotID != 555 {
				t.Fatalf("subtitle_extract delta for asset 99 missing expected item_id=555: %+v", ev)
			}
		}
		if ev.Upserted > 0 && ev.Upserted != 1 {
			t.Fatalf("prefix scan should only upsert 1 file under Scoped/, got upserted=%v", ev.Upserted)
		}
	}
}

func TestMediaAnalysisJobGeneratesBIFAndChapterMarkers(t *testing.T) {
	ctx := context.Background()

	mediaRoot := t.TempDir()
	relPath := "Movies/TrickplayDemo.mkv"
	fullPath := filepath.Join(mediaRoot, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fullPath, []byte("synthetic-video-payload"), 0o644); err != nil {
		t.Fatalf("write video: %v", err)
	}

	posix, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	helperScript := writeNodeJobsFakeBGHelperScript(t, "")
	blobStore := blob.NewMemoryStore()
	jobQueue := jobs.NewPGQueue(pgtest.Open(t))
	attAndMarkerStore := &memEmbeddedSubtitleAndAttachmentStore{}

	node, err := NewNode(Config{
		NodeID:       "analysis-node",
		TicketSecret: "test-ticket-secret-0123456789abcdef",
		HelperBin:    helperScript,
	}, Dependencies{
		Blobs:                 blobStore,
		JobQueue:              jobQueue,
		ExternalSubtitleStore: attAndMarkerStore,
		LibraryTargetResolver: func(_ context.Context, libraryID int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{
				LibraryID: libraryID,
				Kind:      ingest.LibraryKindMovie,
				Backend:   posix,
			}, nil
		},
		JobsConfig: jobs.RunnerConfig{
			Concurrency:      1,
			LeaseDuration:    5 * time.Second,
			FallbackInterval: 10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.helperRuntime.CPUPool.Start(ctx); err != nil {
		t.Fatalf("node.helperRuntime.CPUPool.Start: %v", err)
	}
	defer func() { _ = node.helperRuntime.CPUPool.Close(context.Background()) }()
	if node.helperRuntime.BGCPUPool != nil {
		if err := node.helperRuntime.BGCPUPool.Start(ctx); err != nil {
			t.Fatalf("node.helperRuntime.BGCPUPool.Start: %v", err)
		}
		defer func() { _ = node.helperRuntime.BGCPUPool.Close(context.Background()) }()
	}

	runCtx, cancel := context.WithCancel(ctx)
	node.jobsRunner.Start(runCtx)
	defer func() {
		cancel()
		node.jobsRunner.Stop()
	}()

	jobID, inserted, err := node.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMediaAnalysis,
		ResourceKey: "asset:88",
		Payload: handlers.MediaAnalysisPayload{
			AssetID:   88,
			LibraryID: 1,
			RelPath:   relPath,
		},
	})
	if err != nil || !inserted || jobID <= 0 {
		t.Fatalf("Enqueue media_analysis: id=%d inserted=%v err=%v", jobID, inserted, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, err := jobQueue.ListRecent(ctx, 10, jobs.StateDone, jobs.KindMediaAnalysis)
		if err == nil && len(list) == 1 && list[0].ID == jobID {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	attAndMarkerStore.mu.Lock()
	att, hasBIF := attAndMarkerStore.attachments[mediaplane.TrickplayBIFFilename]
	chapters := attAndMarkerStore.chapters[88]
	attAndMarkerStore.mu.Unlock()

	if !hasBIF || att.MimeType != mediaplane.ContentTypeBIF || !blob.IsValidKey(att.BlobKey) {
		t.Fatalf("expected persisted trickplay.bif attachment, got has=%v att=%+v", hasBIF, att)
	}

	rc, _, err := blobStore.Get(ctx, att.BlobKey)
	if err != nil {
		t.Fatalf("blobs.Get(bif): %v", err)
	}
	arch, err := bif.Decode(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("bif.Decode: %v", err)
	}
	if arch.IntervalMS != media.DefaultTrickplayIntervalMS || len(arch.Frames) != 3 {
		t.Fatalf("unexpected decoded BIF archive: interval=%d frames=%d", arch.IntervalMS, len(arch.Frames))
	}
	if !strings.Contains(string(arch.Frames[0].Data), "FRAME1") || !strings.Contains(string(arch.Frames[2].Data), "FRAME3") {
		t.Fatalf("unexpected BIF frame payloads: f0=%q f2=%q", arch.Frames[0].Data, arch.Frames[2].Data)
	}

	if len(chapters) != 2 || chapters[0].Title != "Opening" || chapters[0].StartMS != 0 || chapters[0].EndMS != 60_000 ||
		chapters[1].Title != "Act Two" || chapters[1].StartMS != 60_000 || chapters[1].EndMS != 120_000 {
		t.Fatalf("unexpected persisted container chapters: %+v", chapters)
	}
}
