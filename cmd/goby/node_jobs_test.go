package main

import (
	"context"
	"encoding/json"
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
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

type memEmbeddedSubtitleAndAttachmentStore struct {
	mu          sync.Mutex
	codecs      map[int]string
	blobs       map[int]string
	attachments map[string]catalog.MediaAttachment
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
	if len(planned) != 4 {
		t.Fatalf("expected 4 extractable tracks (skipping bitmap codecs and duplicates), got %d: %+v", len(planned), planned)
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

	// Create a fake ffmpeg binary that records its invocation count and argv,
	// writes native ASS + WebVTT subtitle outputs, and dumps font attachments
	// into its current working directory (cmd.Dir == DumpAttachmentsDir).
	binDir := t.TempDir()
	callLog := filepath.Join(binDir, "calls.log")
	fakeFFmpeg := filepath.Join(binDir, "fake-ffmpeg.sh")
	script := `#!/bin/sh
set -eu
echo "$*" >> "` + callLog + `"
# Dump font attachments + a non-font cover into CWD (DumpAttachmentsDir).
printf 'TTF-FONT-DATA' > "NotoSans-Regular.ttf"
printf 'OTF-FONT-DATA' > "TitleFont.otf"
printf 'WOFF2-FONT-DATA' > "Caption.woff2"
printf 'JPEG-IGNORED' > "cover.jpg"

# Write each output path requested in argv.
for arg in "$@"; do
  case "$arg" in
    *.ass)
      printf '[Script Info]\nScriptType: v4.00+\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\\an8}Styled ASS!\n' > "$arg"
      ;;
    *.vtt)
      printf 'WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nConverted SRT\n' > "$arg"
      ;;
  esac
done
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake ffmpeg: %v", err)
	}

	memBlobs := blob.NewMemoryStore()
	subStore := &memEmbeddedSubtitleAndAttachmentStore{
		codecs: map[int]string{
			2: "ass",
			3: "subrip",
			4: "hdmv_pgs_subtitle",
		},
	}

	node := &Node{
		cfg:    Config{FFmpegBin: fakeFFmpeg},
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

	// Verify FFmpeg was invoked exactly ONCE (single-pass) with -dump_attachment:t before -i.
	rawLog, err := os.ReadFile(callLog)
	if err != nil {
		t.Fatalf("read call log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected single-pass FFmpeg invocation (1 call), got %d:\n%s", len(lines), string(rawLog))
	}
	argvLine := lines[0]
	if !strings.Contains(argvLine, "-dump_attachment:t") || !strings.Contains(argvLine, "-c:s copy") || !strings.Contains(argvLine, "-c:s webvtt") {
		t.Fatalf("unexpected single-pass ffmpeg argv: %q", argvLine)
	}
	if strings.Contains(argvLine, "0:4") {
		t.Fatalf("bitmap PGS stream 0:4 must not be mapped for text extraction: %q", argvLine)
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
	node.registerJobHandlers(resolver, nil, subStore)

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
