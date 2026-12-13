package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

type memEmbeddedSubtitleAndAttachmentStore struct {
	mu          sync.Mutex
	codecs      map[int]string
	blobs       map[int]string
	attachments map[string]catalog.MediaAttachment
	chapters    map[int64][]probe.ChapterFacts
}

func (s *memEmbeddedSubtitleAndAttachmentStore) ReplaceExternalSubtitles(context.Context, int64, []ExternalSubtitleRecord) error {
	return nil
}

func (s *memEmbeddedSubtitleAndAttachmentStore) GetEmbeddedSubtitleCodecs(_ context.Context, _ int64) (map[int]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[int]string, len(s.codecs))
	for k, v := range s.codecs {
		out[k] = v
	}
	return out, nil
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

func TestPlanEmbeddedSubtitleExtraction(t *testing.T) {
	codecs := map[int]string{
		2: "ass",
		3: "ssa",
		4: "subrip",
		5: "mov_text",
		6: "hdmv_pgs_subtitle",
		7: "dvdsub",
		8: "pgs",
		9: "vobsub",
	}
	planned := planEmbeddedSubtitleExtraction([]int{2, 2, 3, 4, 5, 6, 7, 8, 9}, codecs, "/tmp/subs")
	if len(planned) != 6 {
		t.Fatalf("expected 6 extractable tracks (text + PGS, skipping dvdsub/vobsub/duplicates), got %d: %+v", len(planned), planned)
	}

	if planned[0].StreamIndex != 2 || planned[0].FFmpegCodec != "copy" || planned[0].StoredCodec != "ass" || !strings.HasSuffix(planned[0].OutputPath, ".ass") {
		t.Fatalf("unexpected ASS plan: %+v", planned[0])
	}
	if planned[1].StreamIndex != 3 || planned[1].FFmpegCodec != "copy" || planned[1].StoredCodec != "ssa" || !strings.HasSuffix(planned[1].OutputPath, ".ssa") {
		t.Fatalf("unexpected SSA plan: %+v", planned[1])
	}
	if planned[2].StreamIndex != 4 || planned[2].FFmpegCodec != "webvtt" || planned[2].StoredCodec != "webvtt" || !strings.HasSuffix(planned[2].OutputPath, ".vtt") {
		t.Fatalf("unexpected subrip plan: %+v", planned[2])
	}
	if planned[3].StreamIndex != 5 || planned[3].FFmpegCodec != "webvtt" || planned[3].StoredCodec != "webvtt" || !strings.HasSuffix(planned[3].OutputPath, ".vtt") {
		t.Fatalf("unexpected mov_text plan: %+v", planned[3])
	}
	if planned[4].StreamIndex != 6 || planned[4].FFmpegCodec != "copy" || planned[4].StoredCodec != "pgs" || !strings.HasSuffix(planned[4].OutputPath, ".sup") {
		t.Fatalf("unexpected hdmv_pgs_subtitle plan: %+v", planned[4])
	}
	if planned[5].StreamIndex != 8 || planned[5].FFmpegCodec != "copy" || planned[5].StoredCodec != "pgs" || !strings.HasSuffix(planned[5].OutputPath, ".sup") {
		t.Fatalf("unexpected pgs plan: %+v", planned[5])
	}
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
		if got := classifyChapterMarkerKind(tc.title); got != tc.want {
			t.Fatalf("classifyChapterMarkerKind(%q) = %q, want %q", tc.title, got, tc.want)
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
					buf.WriteByte(rustSubRecordKindSubtitle)
					_ = binary.Write(&buf, binary.BigEndian, uint32(idx))
					_ = binary.Write(&buf, binary.BigEndian, uint16(len(codec)))
					buf.WriteString(codec)
					_ = binary.Write(&buf, binary.BigEndian, uint32(len(body)))
					buf.WriteString(body)
				}
				writeAtt := func(idx int, name, mime, body string) {
					buf.WriteByte(rustSubRecordKindAttachment)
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
				_ = bif.Encode(&bifBuf, defaultTrickplayIntervalMS, [][]byte{
					[]byte("\xff\xd8\xff\xe0FRAME1\xff\xd9"),
					[]byte("\xff\xd8\xff\xe0FRAME2\xff\xd9"),
					[]byte("\xff\xd8\xff\xe0FRAME3\xff\xd9"),
				})
				if outF != nil {
					_, _ = outF.Write(bifBuf.Bytes())
					_ = outF.Close()
				}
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
		Hardware:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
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

	node := &Node{
		bgPool: bgPool,
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		blobs:  memBlobs,
	}

	updated, err := node.extractEmbeddedSubtitles(ctx, posix, ingest.SubtitleExtractPayload{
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

	// Verify font attachments were ingested into BlobStore and upserted into media_attachments.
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

func (s *stubSubtitleItemResolverStore) ReplaceExternalSubtitles(context.Context, int64, []ExternalSubtitleRecord) error {
	return nil
}

func (s *stubSubtitleItemResolverStore) ResolveAssetItemID(_ context.Context, assetID int64) (int64, error) {
	return s.itemIDByAsset[assetID], nil
}

type countingCatalogRepo struct {
	loadShardCalls atomic.Int32
}

func (r *countingCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: "movie"}}, nil
}

func (r *countingCatalogRepo) LoadLibraryShard(_ context.Context, libraryID int64) (catalog.LibraryShardData, error) {
	r.loadShardCalls.Add(1)
	return catalog.LibraryShardData{Library: catalog.LibraryView{ID: libraryID, Name: "Movies", Kind: "movie"}}, nil
}

func (r *countingCatalogRepo) LoadUserState(context.Context, int64) (map[int64]catalog.UserItemSummary, error) {
	return map[int64]catalog.UserItemSummary{}, nil
}

func (r *countingCatalogRepo) GetItemDetail(context.Context, int64) (*catalog.ItemDetail, error) {
	return nil, catalog.ErrNotFound
}

func (r *countingCatalogRepo) QueryLongTail(context.Context, catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *countingCatalogRepo) QueryLibraryFallback(context.Context, catalog.UserAccess, int64, catalog.ItemKind, catalog.SortField, bool, int, int) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

type stubIngestRepoForJobTest struct {
	nextID int64
}

func (r *stubIngestRepoForJobTest) LoadExistingAssets(context.Context, int64) (map[string]ingest.ExistingAsset, error) {
	return map[string]ingest.ExistingAsset{}, nil
}

func (r *stubIngestRepoForJobTest) UpsertBatch(_ context.Context, _ int64, batch ingest.IngestBatch) ([]ingest.UpsertedRecord, error) {
	out := make([]ingest.UpsertedRecord, 0, len(batch.Assets))
	for _, a := range batch.Assets {
		r.nextID++
		out = append(out, ingest.UpsertedRecord{
			ItemID:        r.nextID,
			VersionID:     r.nextID,
			AssetID:       r.nextID,
			RelPath:       a.RelPath,
			MediaRevision: 1,
		})
	}
	return out, nil
}

func (r *stubIngestRepoForJobTest) MarkMissing(context.Context, int64, []string) (int, error) {
	return 0, nil
}

func TestJobHandlersPrefixScanSmallDeltaAndSubtitleDeltaItemID(t *testing.T) {
	ctx := context.Background()
	memBackend := storage.NewMemoryBackend()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).UnixNano()
	_ = memBackend.Put("Scoped/Movie (2024).mp4", []byte("synthetic"), t0, "")
	_ = memBackend.Put("Scoped/Movie (2024).en.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n"), t0, "")
	_ = memBackend.Put("Other/Ignored (2024).mp4", []byte("synthetic"), t0, "")

	evBus := bus.NewMemoryBus("test-node")
	defer func() { _ = evBus.Close() }()

	var (
		mu          sync.Mutex
		deltaEvents []map[string]any
	)
	unsub := evBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		var m map[string]any
		if err := json.Unmarshal(ev.Payload, &m); err == nil {
			mu.Lock()
			deltaEvents = append(deltaEvents, m)
			mu.Unlock()
		}
	})
	defer unsub()

	catRepo := &countingCatalogRepo{}
	catIdx := catalog.NewIndex(catalog.IndexConfig{})
	catSvc := catalog.NewService(catIdx, catRepo)
	q := jobs.NewMemoryQueue()
	runner := jobs.NewRunner(q, evBus, jobs.RunnerConfig{
		NodeID:           "test-worker",
		Concurrency:      1,
		LeaseDuration:    5 * time.Second,
		FallbackInterval: 10 * time.Millisecond,
	})
	ingestRepo := &stubIngestRepoForJobTest{}
	scanner := ingest.NewScanner(ingestRepo, q, evBus, nil, ingest.ScannerConfig{Workers: 2, BatchSize: 16})
	metaSvc := metadata.NewService(metadata.NewMemoryRepository(), blob.NewMemoryStore(), evBus)

	node := &Node{
		cfg:        Config{NodeID: "test-node"},
		logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		blobs:      blob.NewMemoryStore(),
		eventBus:   evBus,
		catalog:    catSvc,
		scanner:    scanner,
		metadata:   metaSvc,
		jobsRunner: runner,
	}

	subStore := &stubSubtitleItemResolverStore{
		itemIDByAsset: map[int64]int64{99: 555},
	}
	resolver := func(_ context.Context, libID int64) (ingest.LibraryTarget, error) {
		return ingest.LibraryTarget{LibraryID: libID, Kind: ingest.LibraryKindMovie, Backend: memBackend}, nil
	}
	node.registerJobHandlers(resolver, nil, subStore, nil)

	runCtx, cancelRunner := context.WithCancel(ctx)
	runner.Start(runCtx)
	defer func() {
		cancelRunner()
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

	// 2. SubtitleExtract resolves item_id via AssetItemIDResolver when absent from payload and publishes it on TopicCatalogDelta.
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
			if _, hasUpserted := ev["upserted"]; hasUpserted {
				foundScanDelta = true
			}
			if ev["reason"] == "subtitle_extract" {
				if aid, ok := ev["asset_id"].(float64); ok {
					switch int64(aid) {
					case 1:
						foundSubDelta1 = true
					case 99:
						foundSubDelta99 = true
					}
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
		t.Fatalf("expected library_scan TopicCatalogDelta event")
	}
	if catRepo.loadShardCalls.Load() != 0 {
		t.Fatalf("small delta scan should not force full RefreshLibrary, got %d LoadLibraryShard calls", catRepo.loadShardCalls.Load())
	}
	if !foundSubDelta1 || !foundSubDelta99 {
		t.Fatalf("expected both subtitle_extract TopicCatalogDelta events (asset 1=%v, asset 99=%v)", foundSubDelta1, foundSubDelta99)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, ev := range deltaEvents {
		if ev["reason"] == "subtitle_extract" {
			aid, _ := ev["asset_id"].(float64)
			gotID, ok := ev["item_id"].(float64)
			if int64(aid) == 1 && (!ok || int64(gotID) != 1) {
				t.Fatalf("subtitle_extract delta for asset 1 missing expected item_id=1: %+v", ev)
			}
			if int64(aid) == 99 && (!ok || int64(gotID) != 555) {
				t.Fatalf("subtitle_extract delta for asset 99 missing expected item_id=555: %+v", ev)
			}
		}
		if up, ok := ev["upserted"].(float64); ok && int(up) != 1 {
			t.Fatalf("prefix scan should only upsert 1 file under Scoped/, got upserted=%v", up)
		}
	}
}

type countingStorageBackend struct {
	storage.Backend
	opens atomic.Int64
}

func (c *countingStorageBackend) OpenReaderAt(ctx context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	c.opens.Add(1)
	return c.Backend.OpenReaderAt(ctx, relPath)
}

type memMediaIndexResolverAndStore struct {
	mu          sync.RWMutex
	assets      map[int64]mediaplane.AssetMeta
	backend     storage.Backend
	invalidated atomic.Int64
}

func (m *memMediaIndexResolverAndStore) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return a, m.backend, nil
}

func (m *memMediaIndexResolverAndStore) SetMediaIndexBlob(_ context.Context, assetID int64, mediaRev int32, blobKey string, indexVersion int16) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.assets[assetID]
	if !ok || a.MediaRevision != mediaRev {
		return nil
	}
	a.IndexBlobKey = blobKey
	a.IndexVersion = indexVersion
	m.assets[assetID] = a
	return nil
}

func (m *memMediaIndexResolverAndStore) InvalidateAsset(_ int64) {
	m.invalidated.Add(1)
}

func (m *memMediaIndexResolverAndStore) liveKeys() map[string]struct{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]struct{})
	for _, a := range m.assets {
		if a.IndexBlobKey != "" {
			out[a.IndexBlobKey] = struct{}{}
		}
	}
	return out
}

func TestBuildMediaIndexJobOnMissSelfHealBlobGCAndColdNode(t *testing.T) {
	ctx := context.Background()
	mp4Bytes := buildSyntheticAVMP4()

	memBackend := storage.NewMemoryBackend()
	if err := memBackend.Put("Movies/Demo.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memBackend.Put: %v", err)
	}
	counting := &countingStorageBackend{Backend: memBackend}

	const assetID int64 = 77
	resolverStore := &memMediaIndexResolverAndStore{
		backend: counting,
		assets: map[int64]mediaplane.AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        700,
				LibraryID:     1,
				RelPath:       "Movies/Demo.mp4",
				FileSize:      int64(len(mp4Bytes)),
				MtimeNS:       1735689600_000000000,
				Container:     "mp4",
				DurationMS:    4000,
				MediaRevision: 1,
				Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
			},
		},
	}

	blobStore := blob.NewMemoryStore()
	evBus := bus.NewMemoryBus("node-1")
	defer func() { _ = evBus.Close() }()
	jobQueue := jobs.NewMemoryQueue()

	now := time.Now().UTC()
	nowMu := sync.Mutex{}
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	baseCfg := Config{
		NodeID:       "node-1",
		TicketSecret: "test-ticket-secret-0123456789abcdef",
		MetricsToken: "metrics-secret",
	}

	node1, err := NewNode(baseCfg, Dependencies{
		Now:             nowFn,
		Bus:             evBus,
		Blobs:           blobStore,
		JobQueue:        jobQueue,
		AssetResolver:     resolverStore,
		MediaIndexStore:   resolverStore,
		MediaIndexBuilder: testGoMediaIndexBuilder{},
		LiveBlobKeyLister: func(_ context.Context) (map[string]struct{}, error) {
			return resolverStore.liveKeys(), nil
		},
		JobsConfig: jobs.RunnerConfig{
			Concurrency:      1,
			LeaseDuration:    5 * time.Second,
			FallbackInterval: 10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode(node1): %v", err)
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	node1.jobsRunner.Start(runCtx)
	defer func() {
		cancelRun()
		node1.jobsRunner.Stop()
	}()

	// 1. Cold playback on node1 misses L2 (empty IndexBlobKey), opens storage once,
	// and fires OnIndexMiss -> enqueues KindBuildMediaIndex -> populates BlobStore + MediaIndexStore.
	rec := httptest.NewRecorder()
	if err := node1.MediaPlane().ServeRemuxMaster(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/master.m3u8", nil), assetID, ""); err != nil {
		t.Fatalf("node1 ServeRemuxMaster: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("node1 master status = %d, want 200", rec.Code)
	}

	var persistedKey string
	var persistedVer int16
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resolverStore.mu.RLock()
		persistedKey = resolverStore.assets[assetID].IndexBlobKey
		persistedVer = resolverStore.assets[assetID].IndexVersion
		resolverStore.mu.RUnlock()
		if persistedKey != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if persistedKey == "" || persistedVer != int16(cmaf.IndexFormatVersion) {
		t.Fatalf("expected build_media_index job to persist index_blob_key & version=%d, got key=%q ver=%d",
			cmaf.IndexFormatVersion, persistedKey, persistedVer)
	}
	if resolverStore.invalidated.Load() == 0 {
		t.Fatal("expected build_media_index job to invalidate local asset resolver cache")
	}

	// Verify stored blob decodes cleanly with prebuilt inits.
	rc, _, err := blobStore.Get(ctx, persistedKey)
	if err != nil {
		t.Fatalf("blobs.Get(%s): %v", persistedKey, err)
	}
	rawBlob, _ := io.ReadAll(rc)
	_ = rc.Close()
	decodedIdx, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(rawBlob, int64(len(mp4Bytes)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex: %v", err)
	}
	if decodedIdx.VideoTrack == nil || prebuilt == nil || len(prebuilt.Video) == 0 || len(prebuilt.Audios) != 1 {
		t.Fatalf("unexpected decoded index/prebuilt inits: video=%v prebuilt=%+v", decodedIdx.VideoTrack != nil, prebuilt)
	}

	// 2. Verify Blob GC protects live index_blob_key while sweeping orphan blobs.
	orphanKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("orphan-blob")))
	if err != nil {
		t.Fatalf("blobs.Put(orphan): %v", err)
	}
	nowMu.Lock()
	now = now.Add(48 * time.Hour)
	nowMu.Unlock()
	if _, _, err := node1.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindBlobGC,
		ResourceKey: "gc-test",
		Payload:     map[string]any{"grace_period_seconds": 60},
	}); err != nil {
		t.Fatalf("Enqueue blob_gc: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := blobStore.Stat(ctx, orphanKey); err != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := blobStore.Stat(ctx, orphanKey); err == nil {
		t.Fatal("expected orphan blob to be swept by blob_gc")
	}
	if _, err := blobStore.Stat(ctx, persistedKey); err != nil {
		t.Fatalf("live index_blob_key was unexpectedly deleted by blob_gc: %v", err)
	}

	// 3. Spin up a brand-new cold Node2 (empty L1 cache) sharing BlobStore + resolverStore.
	// Reset storage open counter and verify master.m3u8, main.m3u8, and init.mp4 require 0 source opens!
	counting.opens.Store(0)
	node2Cfg := baseCfg
	node2Cfg.NodeID = "node-2"
	node2, err := NewNode(node2Cfg, Dependencies{
		Now:           nowFn,
		Bus:           evBus,
		Blobs:         blobStore,
		AssetResolver: resolverStore,
	})
	if err != nil {
		t.Fatalf("NewNode(node2): %v", err)
	}

	for _, fn := range []func(*httptest.ResponseRecorder) error{
		func(w *httptest.ResponseRecorder) error {
			return node2.MediaPlane().ServeRemuxMaster(ctx, w, httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/master.m3u8", nil), assetID, "")
		},
		func(w *httptest.ResponseRecorder) error {
			return node2.MediaPlane().ServeRemuxPlaylist(ctx, w, httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/main.m3u8", nil), assetID, "video", "")
		},
		func(w *httptest.ResponseRecorder) error {
			return node2.MediaPlane().ServeRemuxInit(ctx, w, httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/init.mp4", nil), assetID, "video")
		},
		func(w *httptest.ResponseRecorder) error {
			return node2.MediaPlane().ServeRemuxInit(ctx, w, httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/audio-1/init.mp4", nil), assetID, "audio-1")
		},
	} {
		w := httptest.NewRecorder()
		if err := fn(w); err != nil {
			t.Fatalf("cold node2 remux serve error: %v", err)
		}
		if w.Code != http.StatusOK || w.Body.Len() == 0 {
			t.Fatalf("cold node2 unexpected response: code=%d len=%d", w.Code, w.Body.Len())
		}
	}
	if opens := counting.opens.Load(); opens != 0 {
		t.Fatalf("cold node2 should perform 0 source storage OpenReaderAt calls, got %d", opens)
	}

	// 4. Verify OpenMetrics /admin/v1/metrics exports goby_index_blob_* counters.
	mReq := httptest.NewRequest(http.MethodGet, "/admin/v1/metrics", nil)
	mReq.Header.Set("Authorization", "Bearer metrics-secret")
	mRec := httptest.NewRecorder()
	node2.Handler().ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/v1/metrics status = %d, want 200", mRec.Code)
	}
	metricsBody := mRec.Body.String()
	for _, want := range []string{
		"goby_index_blob_hits_total 1",
		"goby_index_blob_misses_total 0",
		"goby_index_blob_corrupt_total 0",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, metricsBody)
		}
	}
}

func TestMetadataExportJobStreamsIntoBlobStoreAndUpdatesJobPayload(t *testing.T) {
	ctx := context.Background()
	metaRepo := metadata.NewMemoryRepository()
	const libID int64 = 7
	for i := int64(1); i <= 5; i++ {
		metaRepo.SetItemLibrary(i*10, libID)
		if _, err := metaRepo.Save(ctx, i*10, metacodec.CanonicalMetadata{
			Format:      metacodec.FormatTag,
			Version:     metacodec.FormatVersion,
			Kind:        metacodec.KindMovie,
			Title:       fmt.Sprintf("Exported Movie %d", i),
			ReleaseYear: 2024,
		}, nil); err != nil {
			t.Fatalf("metaRepo.Save(%d): %v", i, err)
		}
	}

	blobStore := blob.NewMemoryStore()
	evBus := bus.NewMemoryBus("export-node")
	defer func() { _ = evBus.Close() }()
	jobQueue := jobs.NewMemoryQueue()

	node, err := NewNode(Config{
		NodeID:       "export-node",
		TicketSecret: "test-ticket-secret-0123456789abcdef",
	}, Dependencies{
		Bus:          evBus,
		Blobs:        blobStore,
		MetadataRepo: metaRepo,
		JobQueue:     jobQueue,
		JobsConfig: jobs.RunnerConfig{
			Concurrency:      1,
			LeaseDuration:    5 * time.Second,
			FallbackInterval: 10 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	node.jobsRunner.Start(runCtx)
	defer func() {
		cancel()
		node.jobsRunner.Stop()
	}()

	jobID, inserted, err := node.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMetadataExport,
		ResourceKey: "library:7:codec:goby",
		Payload:     MetadataExportPayload{LibraryID: libID, Codec: "goby"},
	})
	if err != nil || !inserted || jobID <= 0 {
		t.Fatalf("Enqueue metadata_export: id=%d inserted=%v err=%v", jobID, inserted, err)
	}

	var doneJob *jobs.Job
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		list, err := jobQueue.ListRecent(ctx, 10, jobs.StateDone, jobs.KindMetadataExport)
		if err == nil && len(list) == 1 && list[0].ID == jobID {
			j := list[0]
			doneJob = &j
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if doneJob == nil {
		t.Fatal("timed out waiting for metadata_export job to complete")
	}

	var resPayload MetadataExportPayload
	if err := json.Unmarshal(doneJob.Payload, &resPayload); err != nil {
		t.Fatalf("unmarshal completed job payload: %v", err)
	}
	if !blob.IsValidKey(resPayload.BlobKey) || resPayload.SizeBytes <= 0 || resPayload.Codec != "goby" {
		t.Fatalf("unexpected completed export payload: %+v", resPayload)
	}

	// Verify the stored blob is a valid .tar.gz containing manifest.json + 5 item docs.
	rc, size, err := blobStore.Get(ctx, resPayload.BlobKey)
	if err != nil {
		t.Fatalf("blobs.Get(%s): %v", resPayload.BlobKey, err)
	}
	defer func() { _ = rc.Close() }()
	if size != resPayload.SizeBytes {
		t.Fatalf("blob size = %d, payload size = %d", size, resPayload.SizeBytes)
	}

	gzr, err := gzip.NewReader(rc)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	entries := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar entry %q: %v", hdr.Name, err)
		}
		entries[hdr.Name] = data
	}
	if len(entries) != 6 {
		t.Fatalf("archive entry count = %d, want 6 (manifest + 5 items)", len(entries))
	}
	var manifest metadata.ArchiveManifest
	if err := json.Unmarshal(entries["manifest.json"], &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if manifest.ItemCount != 5 || manifest.LibraryID != libID || manifest.Codec != "goby" {
		t.Fatalf("unexpected archive manifest: %+v", manifest)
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
	evBus := bus.NewMemoryBus("analysis-node")
	defer func() { _ = evBus.Close() }()
	jobQueue := jobs.NewMemoryQueue()
	attAndMarkerStore := &memEmbeddedSubtitleAndAttachmentStore{}

	node, err := NewNode(Config{
		NodeID:       "analysis-node",
		TicketSecret: "test-ticket-secret-0123456789abcdef",
		HelperBin:    helperScript,
	}, Dependencies{
		Bus:                   evBus,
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
	if err := node.bgPool.Start(ctx); err != nil {
		t.Fatalf("node.bgPool.Start: %v", err)
	}
	defer func() { _ = node.bgPool.Close(context.Background()) }()

	runCtx, cancel := context.WithCancel(ctx)
	node.jobsRunner.Start(runCtx)
	defer func() {
		cancel()
		node.jobsRunner.Stop()
	}()

	jobID, inserted, err := node.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMediaAnalysis,
		ResourceKey: "asset:88",
		Payload: MediaAnalysisPayload{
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
	if arch.IntervalMS != defaultTrickplayIntervalMS || len(arch.Frames) != 3 {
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
