package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestRealRustHelperFontSubsetEndToEnd(t *testing.T) {
	helperBin := compute.ResolveLocalHelperBin(firstNonEmpty(
		strings.TrimSpace(os.Getenv("GOBY_MEDIA_WORKER_BIN")),
		strings.TrimSpace(os.Getenv("GOBY_HELPER_BIN")),
	))
	if helperBin == "" {
		t.Skip("goby-media-worker not found; skipping real Rust font subset E2E")
	}
	if _, err := os.Stat(helperBin); err != nil {
		t.Skipf("helper binary %q unavailable: %v", helperBin, err)
	}

	fontCandidates := []string{
		strings.TrimSpace(os.Getenv("GOBY_TEST_TTF")),
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
		"/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
	}
	var fontPath string
	for _, p := range fontCandidates {
		if _, err := os.Stat(p); err == nil {
			fontPath = p
			break
		}
	}
	if fontPath == "" {
		t.Skip("no system TTF font available for real HarfBuzz subset E2E")
	}
	rawFont, err := os.ReadFile(fontPath)
	if err != nil {
		t.Fatalf("read system font %q: %v", fontPath, err)
	}

	ctx := context.Background()
	bgPool := gpupool.New(gpupool.Config{
		HelperBin:      helperBin,
		HelperArgs:     []string{"--profile", "font"},
		Lane:           helperwire.LaneBackground,
		PoolSize:       1,
		StartupTimeout: 10 * time.Second,
	})
	if err := bgPool.Start(ctx); err != nil {
		t.Fatalf("bgPool.Start: %v", err)
	}
	defer func() { _ = bgPool.Close(ctx) }()

	store := blob.NewMemoryStore()
	fontKey, _, err := store.Put(ctx, bytes.NewReader(rawFont))
	if err != nil {
		t.Fatalf("store font: %v", err)
	}
	assScript := "[V4+ Styles]\nFormat: Name, Fontname\nStyle: Default,DejaVu Sans\n[Events]\nFormat: Style, Text\nDialogue: Default,Hello Goby ASS Subsetting 2026!\n"
	assKey, _, err := store.Put(ctx, strings.NewReader(assScript))
	if err != nil {
		t.Fatalf("store ass: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep1.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	asset := mediaplane.AssetMeta{
		AssetID:       99,
		RelPath:       "anime/ep1.mkv",
		MediaRevision: 1,
		Subtitles:     []mediaplane.SubtitleMeta{{Index: 2, Codec: "ass", Language: "en", BlobKey: assKey}},
		Attachments:   []mediaplane.AttachmentMeta{{Filename: "DejaVuSans.ttf", MimeType: "font/ttf", BlobKey: fontKey}},
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Blobs:  store,
		Assets: &staticFontE2EAssetResolver{asset: asset, backend: memBackend},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	mpSvc.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
		var out bytes.Buffer
		rawRes, rerr := bgPool.RunJobWithFDs(rctx, helperwire.JobKindSubsetFont, map[string]any{
			"job_id":        "e2e-font-subset",
			"face_index":    faceIndex,
			"codepoints":    codepoints,
			"output_format": outputFormat,
		}, nil, bytes.NewReader(src), true, func(r io.Reader) (bool, error) {
			_, cerr := io.Copy(&out, r)
			return false, cerr
		})
		if rerr != nil {
			return nil, "", rerr
		}
		var meta struct {
			ContentType string `json:"content_type"`
		}
		_ = json.Unmarshal(rawRes, &meta)
		return out.Bytes(), meta.ContentType, nil
	})

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       99,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/99/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	urls := mpSvc.PlanSubtitleFontURLs(ctx, asset, asset.Subtitles[0], tok)
	if len(urls) != 1 {
		t.Fatalf("PlanSubtitleFontURLs = %v, want 1", urls)
	}

	h := mpSvc.Handler()
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold GET status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Goby-Font-Subset") != "miss" {
		t.Fatalf("X-Goby-Font-Subset = %q, want miss", rec1.Header().Get("X-Goby-Font-Subset"))
	}
	if rec1.Header().Get("Content-Type") != "font/woff2" {
		t.Fatalf("Content-Type = %q, want font/woff2", rec1.Header().Get("Content-Type"))
	}
	subBytes := rec1.Body.Bytes()
	if len(subBytes) < 4 || !bytes.Equal(subBytes[:4], []byte("wOF2")) {
		t.Fatalf("expected WOFF2 magic header, got %x", subBytes[:min(len(subBytes), 8)])
	}
	if len(subBytes)*4 >= len(rawFont) {
		t.Fatalf("expected >75%% font reduction: raw=%d subset=%d", len(rawFont), len(subBytes))
	}
	t.Logf("Real HarfBuzz + WOFF2 subset: %s %d bytes -> %d bytes (%.1f%% smaller)",
		fontPath, len(rawFont), len(subBytes), 100.0*(1.0-float64(len(subBytes))/float64(len(rawFont))))

	// Second request hits L1 cache immediately.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Goby-Font-Subset") != "hit" || !bytes.Equal(rec2.Body.Bytes(), subBytes) {
		t.Fatalf("warm GET failed: code=%d header=%q len=%d", rec2.Code, rec2.Header().Get("X-Goby-Font-Subset"), rec2.Body.Len())
	}
}

type staticFontE2EAssetResolver struct {
	asset   mediaplane.AssetMeta
	backend storage.Backend
}

func (r *staticFontE2EAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.asset.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.asset, r.backend, nil
}
