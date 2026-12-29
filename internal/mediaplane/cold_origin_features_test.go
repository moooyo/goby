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
	blobs := blob.NewMemoryStore()
	clip := []byte("0123456789abcdef-stage-preview-mp4")
	clipKey, _, err := blobs.Put(ctx, bytes.NewReader(clip))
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
	handler := svc.Handler()

	claims := ticket.Claims{UserID: 1, SessionID: 2, PolicyVersion: 1, AuthGen: 1}
	missingKey := strings.Repeat("f", 64)
	sources, err := svc.SignedStagePreviews(ctx, 500, []StagePreviewBlobRef{
		{Slug: "theme-video", BlobKey: clipKey, Size: int64(len(clip))},
		{Slug: "trailer", BlobKey: missingKey, Size: 100},
	}, claims, time.Hour)
	if err != nil {
		t.Fatalf("SignedStagePreviews: %v", err)
	}
	if len(sources) != 1 || sources[0].Kind != "theme" || sources[0].MIME != "video/mp4" {
		t.Fatalf("expected only existing cached preview, got %+v", sources)
	}

	// Full GET succeeds strictly from DerivedBlobs (no AssetResolver configured!).
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, sources[0].URL, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), clip) {
		t.Fatalf("GET stage preview full = %d body=%q", rec.Code, rec.Body.String())
	}

	// Range GET returns 206 Partial Content.
	rangeReq := httptest.NewRequest(http.MethodGet, sources[0].URL, nil)
	rangeReq.Header.Set("Range", "bytes=0-9")
	rangeRec := httptest.NewRecorder()
	handler.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Body.String() != "0123456789" {
		t.Fatalf("GET stage preview range = %d body=%q", rangeRec.Code, rangeRec.Body.String())
	}

	// Deleting cached blob yields 404 without attempting any origin fallback.
	if err := blobs.Delete(ctx, clipKey); err != nil {
		t.Fatalf("delete blob: %v", err)
	}
	goneRec := httptest.NewRecorder()
	handler.ServeHTTP(goneRec, httptest.NewRequest(http.MethodGet, sources[0].URL, nil))
	if goneRec.Code != http.StatusNotFound {
		t.Fatalf("GET evicted stage preview = %d, want 404", goneRec.Code)
	}
}
