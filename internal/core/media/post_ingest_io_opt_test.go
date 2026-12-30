package media

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

type optRangeBackend struct {
	mu    sync.Mutex
	files map[string][]byte
	calls []struct {
		rel    string
		offset int64
		length int64
	}
}

type nopReaderAtCloser struct {
	*bytes.Reader
}

func (nopReaderAtCloser) Close() error { return nil }

func (b *optRangeBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, ok := b.files[relPath]
	if !ok {
		return storage.FileEntry{}, storage.ErrNotFound
	}
	return storage.FileEntry{RelPath: relPath, Size: int64(len(raw)), MtimeNS: 1}, nil
}

func (b *optRangeBackend) OpenRange(_ context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	b.mu.Lock()
	b.calls = append(b.calls, struct {
		rel    string
		offset int64
		length int64
	}{rel: relPath, offset: offset, length: length})
	raw, ok := b.files[relPath]
	b.mu.Unlock()
	if !ok {
		return nil, storage.ErrNotFound
	}
	if offset < 0 || offset >= int64(len(raw)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	end := int64(len(raw))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(raw[offset:end])), nil
}

func (b *optRangeBackend) OpenReaderAt(_ context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	b.mu.Lock()
	raw, ok := b.files[relPath]
	b.mu.Unlock()
	if !ok {
		return nil, 0, storage.ErrNotFound
	}
	return nopReaderAtCloser{bytes.NewReader(raw)}, int64(len(raw)), nil
}

func (b *optRangeBackend) Walk(context.Context, string, string, int) (storage.WalkPage, error) {
	return storage.WalkPage{}, nil
}

func (b *optRangeBackend) Close() error { return nil }

func TestLoopbackRangeProxyServesKnownHeadFromRAM(t *testing.T) {
	payload := make([]byte, 128<<10)
	for i := range payload {
		payload[i] = byte((i*17 + 5) & 0xff)
	}
	head := append([]byte(nil), payload[:64<<10]...)

	be := &optRangeBackend{files: map[string][]byte{"clip.mkv": payload}}
	var proxy LoopbackRangeProxy
	defer func() { _ = proxy.Close() }()

	ctx := storage.WithKnownHead(storage.WithKnownSize(context.Background(), int64(len(payload))), head)
	rawURL, release, err := proxy.RegisterChunked(ctx, be, "clip.mkv", DefaultRemoteRandomSeekChunkBytes)
	if err != nil {
		t.Fatalf("RegisterChunked: %v", err)
	}
	defer release()

	// 1. Request fully inside [0..64 KiB) must issue ZERO upstream OpenRange calls.
	req1, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req1.Header.Set("Range", "bytes=0-65535")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("GET head range: %v", err)
	}
	got1, _ := io.ReadAll(resp1.Body)
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusPartialContent || !bytes.Equal(got1, payload[:65536]) {
		t.Fatalf("head range status=%d len=%d", resp1.StatusCode, len(got1))
	}
	if len(be.calls) != 0 {
		t.Fatalf("expected 0 upstream calls for head-served range, got %+v", be.calls)
	}

	// 2. Request straddling [32 KiB..96 KiB) serves [32..64 KiB) from RAM and
	//    fetches ONLY [64 KiB..96 KiB) from upstream.
	req2, _ := http.NewRequest(http.MethodGet, rawURL, nil)
	req2.Header.Set("Range", "bytes=32768-98303")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET straddling range: %v", err)
	}
	got2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusPartialContent || !bytes.Equal(got2, payload[32768:98304]) {
		t.Fatalf("straddling range status=%d len=%d", resp2.StatusCode, len(got2))
	}
	if len(be.calls) != 1 || be.calls[0].offset != 65536 || be.calls[0].length != 32768 {
		t.Fatalf("expected single upstream tail fetch (off=65536 len=32768), got %+v", be.calls)
	}
}

func TestRunMediaAnalysisSkipsProbedVideoLessMKVBeforeOpeningStorage(t *testing.T) {
	pool := gpupool.New(gpupool.Config{
		HelperBin:      writeAnalysisMockWrapper(t, false),
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("start mock pool: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	be := &optRangeBackend{files: map[string][]byte{"concert.mkv": []byte("mkv")}}
	resolver := &stubAnalysisResolver{
		meta: AssetMeta{
			AssetID:       77,
			LibraryID:     3,
			LibraryKind:   ingest.LibraryKindMovie,
			RelPath:       "concert.mkv",
			MediaRevision: 1,
			DurationMS:    300_000,
			ProbeSource:   probe.SourceRust,
			Video:         nil, // Probed container with audio only, zero video tracks.
			AudioTracks:   []TrackMeta{{Index: 0, Codec: "flac", Channels: 2}},
		},
		backend: be,
	}
	an := NewAnalyzer(AnalyzerConfig{
		BGPool:        pool,
		Blobs:         blob.NewMemoryStore(),
		AssetResolver: resolver,
	})
	if err := an.RunMediaAnalysis(context.Background(), AnalysisPayload{
		AssetID:       77,
		LibraryID:     3,
		RelPath:       "concert.mkv",
		MediaRevision: 1,
	}, nil, nil); err != nil {
		t.Fatalf("RunMediaAnalysis(audio-only mkv): %v", err)
	}
	if pool.Stats().JobsServed != 0 {
		t.Fatalf("expected 0 Rust jobs for video-less probed asset, got %d", pool.Stats().JobsServed)
	}
	if len(be.calls) != 0 {
		t.Fatalf("expected 0 storage opens for video-less probed asset, got %+v", be.calls)
	}
}

type countingSidecarSubStore struct {
	listCalls int
	replaced  []ExternalSubtitleRecord
}

func (s *countingSidecarSubStore) ListSidecarSubtitles(context.Context, int64, int32) ([]ExternalSubtitleRecord, error) {
	s.listCalls++
	return nil, nil
}

func (s *countingSidecarSubStore) ReplaceSidecarSubtitles(_ context.Context, _ int64, _ int32, _ string, recs []ExternalSubtitleRecord) (bool, error) {
	s.replaced = recs
	return true, nil
}

func TestIngestSidecarSubtitlesBoundsRangePreSkipsAndSkipsInitialLookup(t *testing.T) {
	const maxSub = 64
	be := &optRangeBackend{
		files: map[string][]byte{
			"ep.en.srt":  []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"),
			"ep.big.srt": bytes.Repeat([]byte("x"), 200),
			"ep.zero.srt": {},
		},
	}
	store := &countingSidecarSubStore{}
	pipe := NewSubtitlePipeline(SubtitlePipelineConfig{Blobs: blob.NewMemoryStore()})

	updated, err := pipe.IngestSidecarSubtitles(context.Background(), be, ingest.SubtitleExtractPayload{
		AssetID:            10,
		MediaRevision:      1,
		RelPath:            "ep.mkv",
		SidecarSubtitles:   []string{"ep.en.srt", "ep.big.srt", "ep.zero.srt"},
		SkipExistingLookup: true,
		SidecarStamps: map[string]ingest.SidecarFileStamp{
			"ep.en.srt":   {Size: 38, MtimeNS: 100},
			"ep.big.srt":  {Size: 200, MtimeNS: 100},
			"ep.zero.srt": {Size: 0, MtimeNS: 100},
		},
	}, store, maxSub)
	if err != nil || !updated {
		t.Fatalf("IngestSidecarSubtitles = (%v, %v)", updated, err)
	}
	if store.listCalls != 0 {
		t.Fatalf("SkipExistingLookup=true still called ListSidecarSubtitles %d times", store.listCalls)
	}
	// Only ep.en.srt should have been opened, and with exact bounded length maxSub+1.
	if len(be.calls) != 1 || be.calls[0].rel != "ep.en.srt" || be.calls[0].length != maxSub+1 {
		t.Fatalf("unexpected OpenRange calls: %+v", be.calls)
	}
	if len(store.replaced) != 1 {
		t.Fatalf("replaced records = %d, want 1", len(store.replaced))
	}
}

func TestPG17StoreMediaAnalysisResultsCoalescedAndIdempotentMarkers(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)

	var libID, itemID, versionID, assetID int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('AnLib', 'tv', '/media/an') RETURNING id`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
		VALUES ($1, 'episode', 'ep:1', 'Ep 1', 'ep 1') RETURNING id`, libID).Scan(&itemID); err != nil {
		t.Fatalf("insert item: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_versions (item_id, label) VALUES ($1, 'default') RETURNING id`, itemID).Scan(&versionID); err != nil {
		t.Fatalf("insert version: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (library_id, rel_path, file_size, mtime_ns, container, duration_ms, media_revision, status, probe_source)
		VALUES ($1, 'ep01.mkv', 4096, 1, 'mkv', 1200000, 1, 'active', 'rust')
		RETURNING id`, libID).Scan(&assetID); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO playable_segments (version_id, asset_id, part_index, start_ms, end_ms) VALUES ($1, $2, 0, 0, 1200000)`, versionID, assetID); err != nil {
		t.Fatalf("insert segment: %v", err)
	}

	store := NewPGMediaStore(pool)
	const bifKey = "1111111111111111111111111111111111111111111111111111111111111111"
	const tlKey = "2222222222222222222222222222222222222222222222222222222222222222"

	updated, itemIDs, err := store.StoreMediaAnalysisResults(ctx, assetID, 1, MediaAnalysisWrite{
		BIFBlobKey:      bifKey,
		Chapters:        []probe.ChapterFacts{{StartMS: 0, EndMS: 60_000, Title: "Opening"}},
		Markers:         []DetectedMarker{{Kind: "credits", StartMS: 1_100_000, EndMS: 1_200_000, Title: "Credits"}},
		TimelineBlobKey: tlKey,
	})
	if err != nil || !updated {
		t.Fatalf("StoreMediaAnalysisResults = (%v, %v, %v)", updated, itemIDs, err)
	}
	if len(itemIDs) != 1 || itemIDs[0] != itemID {
		t.Fatalf("itemIDs = %v, want [%d]", itemIDs, itemID)
	}

	// Verify BIF, chapters+promoted intro, auto credits, and timeline committed together.
	var (
		attsRaw    []byte
		markersRaw []byte
		gotTLRev   int32
		gotTLKey   string
	)
	if err := pool.QueryRow(ctx, `
		SELECT attachments, markers, timeline_analysis_revision, COALESCE(timeline_analysis_blob_key, '')
		FROM media_assets WHERE id = $1`, assetID).Scan(&attsRaw, &markersRaw, &gotTLRev, &gotTLKey); err != nil {
		t.Fatalf("read media_assets: %v", err)
	}
	atts, _ := pg.DecodeAssetAttachments(attsRaw)
	if len(atts) != 1 || atts[0].BlobKey != bifKey {
		t.Fatalf("attachments = %+v, want bifKey", atts)
	}
	markers, _ := pg.DecodeAssetMarkers(markersRaw)
	if len(markers) != 3 {
		t.Fatalf("markers = %+v, want chapter + promoted intro + auto credits (3)", markers)
	}
	if gotTLRev != 1 || gotTLKey != tlKey {
		t.Fatalf("timeline = (%d, %q), want (1, %q)", gotTLRev, gotTLKey, tlKey)
	}

	// Re-applying identical chapters alone must detect no change and return updated=false.
	noOp, _, err := store.StoreMediaAnalysisResults(ctx, assetID, 1, MediaAnalysisWrite{
		Chapters: []probe.ChapterFacts{{StartMS: 0, EndMS: 60_000, Title: "Opening"}},
	})
	if err != nil || noOp {
		t.Fatalf("idempotent chapter-only StoreMediaAnalysisResults = (%v, %v), want (false, nil)", noOp, err)
	}

	// Stale revision must be fenced cleanly.
	stale, _, err := store.StoreMediaAnalysisResults(ctx, assetID, 99, MediaAnalysisWrite{BIFBlobKey: bifKey})
	if err != nil || stale {
		t.Fatalf("stale revision StoreMediaAnalysisResults = (%v, %v), want (false, nil)", stale, err)
	}
}
