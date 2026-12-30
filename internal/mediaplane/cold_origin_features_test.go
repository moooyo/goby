package mediaplane

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type metaOnlyAssetResolver struct {
	t      *testing.T
	assets map[int64]AssetMeta
}

func (r *metaOnlyAssetResolver) ResolveAssetMeta(_ context.Context, assetID int64) (AssetMeta, error) {
	m, ok := r.assets[assetID]
	if !ok {
		return AssetMeta{}, ErrAssetNotFound
	}
	return m, nil
}

func (r *metaOnlyAssetResolver) ResolveAsset(_ context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	r.t.Errorf("unexpected ResolveAsset(%d) backend open on hot-plane blob route", assetID)
	return AssetMeta{}, nil, ErrAssetNotFound
}

func TestPlanLiveSubtitleURL(t *testing.T) {
	svc, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	mkv := AssetMeta{AssetID: 42, Container: "mkv", RelPath: "show/ep01.mkv"}
	mp4 := AssetMeta{AssetID: 43, Container: "mp4", RelPath: "show/ep01.mp4"}

	if got := svc.PlanLiveSubtitleURL(mkv, SubtitleMeta{Index: 3, Codec: "ass"}, "tok"); !strings.Contains(got, "/media/v1/assets/42/sub/3/sub.ass?") {
		t.Fatalf("MKV ASS PlanLiveSubtitleURL = %q, want /sub.ass URL", got)
	}
	if got := svc.PlanLiveSubtitleURL(mkv, SubtitleMeta{Index: 4, Codec: "subrip"}, "tok"); !strings.Contains(got, "/media/v1/assets/42/sub/4/sub.vtt?") {
		t.Fatalf("MKV SubRip PlanLiveSubtitleURL = %q, want /sub.vtt URL", got)
	}
	if got := svc.PlanLiveSubtitleURL(mkv, SubtitleMeta{Index: 5, Codec: "hdmv_pgs_subtitle"}, "tok"); got != "" {
		t.Fatalf("MKV PGS PlanLiveSubtitleURL = %q, want empty", got)
	}
	if got := svc.PlanLiveSubtitleURL(mkv, SubtitleMeta{Index: 3, Codec: "ass", BlobKey: strings.Repeat("a", 64)}, "tok"); got != "" {
		t.Fatalf("extracted ASS PlanLiveSubtitleURL = %q, want empty", got)
	}
	if got := svc.PlanLiveSubtitleURL(mkv, SubtitleMeta{Index: 3, Codec: "ass", IsExternal: true}, "tok"); got != "" {
		t.Fatalf("external ASS PlanLiveSubtitleURL = %q, want empty", got)
	}
	if got := svc.PlanLiveSubtitleURL(mp4, SubtitleMeta{Index: 3, Codec: "ass"}, "tok"); got != "" {
		t.Fatalf("MP4 ASS PlanLiveSubtitleURL = %q, want empty", got)
	}
}

func TestServeSubtitleASSFromBlob(t *testing.T) {
	ctx := context.Background()
	blobs := blob.NewMemoryStore()
	assBody := "[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Hello ASS\n"
	assKey, _, err := blobs.Put(ctx, strings.NewReader(assBody))
	if err != nil {
		t.Fatalf("put ass blob: %v", err)
	}

	resolver := &metaOnlyAssetResolver{
		t: t,
		assets: map[int64]AssetMeta{
			101: {
				AssetID:       101,
				Container:     "mkv",
				RelPath:       "anime.mkv",
				MediaRevision: 1,
				Subtitles: []SubtitleMeta{
					{Index: 2, Codec: "ass", BlobKey: assKey},
				},
			},
		},
	}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       resolver,
		DerivedBlobs: blobs,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	handler := svc.Handler()
	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:        7,
		SessionID:     11,
		AssetID:       101,
		MediaRevision: 1,
		AllowDirect:   true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/sub/2/sub.ass?"+ticket.QueryParam+"="+tok, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET sub.ass = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/x-ssa") {
		t.Fatalf("Content-Type = %q, want text/x-ssa", ct)
	}
	if rec.Body.String() != assBody {
		t.Fatalf("sub.ass body mismatch: got %q", rec.Body.String())
	}
}

func TestStagePreviewsHotPlaneOnly(t *testing.T) {
	ctx := context.Background()
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	blobs := &countingStatGetBlobStore{Store: cas}
	clip := []byte("0123456789abcdef-stage-preview-mp4")
	clipKey, _, err := cas.Put(ctx, bytes.NewReader(clip))
	if err != nil {
		t.Fatalf("put stage preview blob: %v", err)
	}

	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		DerivedBlobs: blobs,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	handler := svc.Handler()

	claims := ticket.Claims{UserID: 1, SessionID: 2, PolicyVersion: 1, AuthGen: 1}
	missingKey := strings.Repeat("f", 64)

	// 1. Persisted Size > 0 skips derivedBlobs.Stat entirely (and rejects oversized refs without Stat).
	sourcesNoStat, err := svc.SignedStagePreviews(ctx, 500, []StagePreviewBlobRef{
		{Slug: "theme-video", BlobKey: clipKey, Size: int64(len(clip))},
		{Slug: "background", BlobKey: clipKey, Size: stagePreviewVideoLimit + 1},
	}, claims, time.Hour)
	if err != nil {
		t.Fatalf("SignedStagePreviews(sized): %v", err)
	}
	if len(sourcesNoStat) != 1 || sourcesNoStat[0].Kind != "theme" || sourcesNoStat[0].MIME != "video/mp4" {
		t.Fatalf("expected only valid sized preview, got %+v", sourcesNoStat)
	}
	if blobs.stats.Load() != 0 {
		t.Fatalf("SignedStagePreviews with ref.Size > 0 called Stat %d times, want 0", blobs.stats.Load())
	}

	// 2. When ref.Size <= 0, SignedStagePreviews falls back to Stat and skips missing blobs.
	sources, err := svc.SignedStagePreviews(ctx, 500, []StagePreviewBlobRef{
		{Slug: "theme-video", BlobKey: clipKey, Size: int64(len(clip))},
		{Slug: "trailer", BlobKey: missingKey, Size: 0},
	}, claims, time.Hour)
	if err != nil {
		t.Fatalf("SignedStagePreviews(fallback): %v", err)
	}
	if len(sources) != 1 || sources[0].Kind != "theme" || sources[0].MIME != "video/mp4" {
		t.Fatalf("expected only existing cached preview, got %+v", sources)
	}
	if blobs.stats.Load() != 1 {
		t.Fatalf("SignedStagePreviews fallback Stat calls = %d, want 1", blobs.stats.Load())
	}

	// 3. Full GET succeeds strictly from DerivedBlobs with immutable ETag + Last-Modified from *os.File.
	wantETag := `"` + clipKey + `"`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, sources[0].URL, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), clip) {
		t.Fatalf("GET stage preview full = %d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("ETag") != wantETag ||
		rec.Header().Get("Cache-Control") != cacheControlImmutable ||
		rec.Header().Get("Last-Modified") == "" {
		t.Fatalf("unexpected stage preview headers: %+v", rec.Header())
	}
	getsAfterFull := blobs.gets.Load()

	// 4. Conditional If-None-Match short-circuits 304 BEFORE calling derivedBlobs.Get!
	req304 := httptest.NewRequest(http.MethodGet, sources[0].URL, nil)
	req304.Header.Set("If-None-Match", wantETag)
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified ||
		rec304.Header().Get("ETag") != wantETag ||
		rec304.Header().Get("Cache-Control") != cacheControlImmutable {
		t.Fatalf("GET stage preview 304 = %d headers=%+v", rec304.Code, rec304.Header())
	}
	if blobs.gets.Load() != getsAfterFull {
		t.Fatalf("stage preview 304 called derivedBlobs.Get (%d -> %d), want 0 extra Gets", getsAfterFull, blobs.gets.Load())
	}

	// 5. Range GET returns 206 Partial Content.
	rangeReq := httptest.NewRequest(http.MethodGet, sources[0].URL, nil)
	rangeReq.Header.Set("Range", "bytes=0-9")
	rangeRec := httptest.NewRecorder()
	handler.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Body.String() != "0123456789" {
		t.Fatalf("GET stage preview range = %d body=%q", rangeRec.Code, rangeRec.Body.String())
	}

	// 6. Deleting cached blob yields 404 without attempting any origin fallback.
	if err := cas.Delete(ctx, clipKey); err != nil {
		t.Fatalf("delete blob: %v", err)
	}
	goneRec := httptest.NewRecorder()
	handler.ServeHTTP(goneRec, httptest.NewRequest(http.MethodGet, sources[0].URL, nil))
	if goneRec.Code != http.StatusNotFound {
		t.Fatalf("GET evicted stage preview = %d, want 404", goneRec.Code)
	}
}

type countingSubExtractRemuxEngine struct {
	RemuxEngine
	calls   int
	formats []string
}

func (e *countingSubExtractRemuxEngine) ExtractTextSubtitles(ctx context.Context, input RemuxInput, streamIdx int, format string, startMS, endMS int64) (ExtractTextSubsResult, error) {
	e.calls++
	e.formats = append(e.formats, format)
	return e.RemuxEngine.ExtractTextSubtitles(ctx, input, streamIdx, format, startMS, endMS)
}

func TestEmbeddedASSSubtitleReusesRawASSCacheForVTTAndFontAnalysis(t *testing.T) {
	ctx := context.Background()
	mkvBytes := makeStubMediaBytes("ASS-VTT-DEDUP-", 2048)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep01.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	assBody := "[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,{\\i1}Hello{\\i0} Dedup\n"
	fixture := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       8000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack:       &RemuxVideoTrack{StreamIndex: 0, Codec: "h264", Width: 1280, Height: 720},
			SubtitleTracks:   []RemuxSubtitleTrack{{StreamIndex: 2, Codec: "ass", IsText: true, Language: "eng"}},
			Segments:         []RemuxSegmentEntry{{Index: 0, StartMS: 0, EndMS: 4000}},
		},
		TextSubs: map[int]map[string][]byte{
			2: {"ass": []byte(assBody)},
		},
	}

	asset := AssetMeta{
		AssetID:       707,
		LibraryID:     1,
		RelPath:       "anime/ep01.mkv",
		Container:     "mkv",
		FileSize:      int64(len(mkvBytes)),
		DurationMS:    8000,
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 2, Codec: "ass", Language: "eng"}},
	}

	t.Run("vtt_first_warms_ass_for_fonts", func(t *testing.T) {
		counting := &countingSubExtractRemuxEngine{RemuxEngine: newFixedStubRemuxEngine(fixture)}
		svc, err := NewService(Config{
			Signer:      newTestSigner(t),
			RemuxEngine: counting,
			Assets:      &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{707: asset}},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer svc.Close()

		vttBytes, fmtOut, err := svc.ExtractEmbeddedSubtitle(ctx, 707, 2, "vtt")
		if err != nil || fmtOut != "vtt" {
			t.Fatalf("ExtractEmbeddedSubtitle(vtt) = (%q, %q, %v)", string(vttBytes), fmtOut, err)
		}
		if !strings.Contains(string(vttBytes), "WEBVTT") || !strings.Contains(string(vttBytes), "Hello Dedup") {
			t.Fatalf("unexpected converted VTT:\n%s", string(vttBytes))
		}

		// Subsequent ASS extraction (e.g. fonts.go analyzeSubtitleASS) must hit sub-2-ass without re-scanning MKV.
		assOut, assFmt, err := svc.ExtractEmbeddedSubtitle(ctx, 707, 2, "ass")
		if err != nil || assFmt != "ass" || string(assOut) != assBody {
			t.Fatalf("ExtractEmbeddedSubtitle(ass) = (%q, %q, %v)", string(assOut), assFmt, err)
		}
		if counting.calls != 1 || len(counting.formats) != 1 || counting.formats[0] != "ass" {
			t.Fatalf("ExtractTextSubtitles calls=%d formats=%v, want 1 call with [ass]", counting.calls, counting.formats)
		}
	})

	t.Run("ass_first_reused_by_vtt", func(t *testing.T) {
		counting := &countingSubExtractRemuxEngine{RemuxEngine: newFixedStubRemuxEngine(fixture)}
		svc, err := NewService(Config{
			Signer:      newTestSigner(t),
			RemuxEngine: counting,
			Assets:      &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{707: asset}},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer svc.Close()

		if _, _, err := svc.ExtractEmbeddedSubtitle(ctx, 707, 2, "ass"); err != nil {
			t.Fatalf("ExtractEmbeddedSubtitle(ass): %v", err)
		}
		vttBytes, _, err := svc.ExtractEmbeddedSubtitle(ctx, 707, 2, "vtt")
		if err != nil || !strings.Contains(string(vttBytes), "WEBVTT") || !strings.Contains(string(vttBytes), "Hello Dedup") {
			t.Fatalf("ExtractEmbeddedSubtitle(vtt) = (%q, %v)", string(vttBytes), err)
		}
		if counting.calls != 1 || len(counting.formats) != 1 || counting.formats[0] != "ass" {
			t.Fatalf("ExtractTextSubtitles calls=%d formats=%v, want 1 call with [ass]", counting.calls, counting.formats)
		}
	})
}
