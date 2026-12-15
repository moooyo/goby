package mediaplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestBuildTranscodeRFC6381CodecsMatrix(t *testing.T) {
	cases := []struct {
		vcodec   string
		acodec   string
		w, h     int
		bitDepth int
		hasAudio bool
		want     string
	}{
		// H.264 across all 5 resolution tiers
		{"h264", "", 854, 480, 8, false, "avc1.64001E"},
		{"h264", "", 1280, 720, 8, false, "avc1.64001F"},
		{"h264", "", 1920, 1080, 8, false, "avc1.640028"},
		{"h264", "", 3840, 2160, 8, false, "avc1.640033"},
		{"h264", "", 7680, 4320, 8, false, "avc1.640034"},
		// HEVC 8-bit and 10-bit across tiers
		{"hevc", "", 854, 480, 8, false, "hvc1.1.6.L90.B0"},
		{"hevc", "", 1280, 720, 8, false, "hvc1.1.6.L93.B0"},
		{"h265", "", 1920, 1080, 10, false, "hvc1.2.4.L120.B0"},
		{"hevc", "", 3840, 2160, 10, false, "hvc1.2.4.L150.B0"},
		{"hevc", "aac", 7680, 4320, 10, true, "hvc1.2.4.L153.B0,mp4a.40.2"},
		// AV1 8-bit and 10-bit across tiers
		{"av1", "", 854, 480, 8, false, "av01.0.04M.08"},
		{"av1", "", 1280, 720, 8, false, "av01.0.05M.08"},
		{"av1", "aac", 1920, 1080, 8, true, "av01.0.08M.08,mp4a.40.2"},
		{"av1", "opus", 3840, 2160, 10, true, "av01.0.12M.10,opus"},
		{"av1", "", 7680, 4320, 10, false, "av01.0.13M.10"},
	}
	for _, tc := range cases {
		got := buildTranscodeRFC6381Codecs(tc.vcodec, tc.acodec, tc.w, tc.h, tc.bitDepth, tc.hasAudio)
		if got != tc.want {
			t.Errorf("buildTranscodeRFC6381Codecs(%q,%q,%dx%d,%d,%v) = %q, want %q",
				tc.vcodec, tc.acodec, tc.w, tc.h, tc.bitDepth, tc.hasAudio, got, tc.want)
		}
	}
}

func TestResolveTranscodeMasterMetaLegacyAndToken(t *testing.T) {
	svc := &Service{}
	asset := AssetMeta{
		DurationMS: 60_000,
		FileSize:   30_000_000,
		Video:      &VideoTrackMeta{Width: 1600, Height: 900},
	}

	legacy := resolveTranscodeMasterMeta(svc, "1080p-8m-hevc-10bit-opus", asset)
	if legacy.vcodec != "hevc" || legacy.acodec != "opus" || legacy.bitDepth != 10 ||
		legacy.width != 1920 || legacy.height != 1080 || legacy.bps != 8_000_000 {
		t.Fatalf("unexpected legacy meta: %+v", legacy)
	}

	fallback := resolveTranscodeMasterMeta(svc, "custom-h264", asset)
	if fallback.width != 1600 || fallback.height != 900 || fallback.bps != 4_000_000 {
		t.Fatalf("unexpected fallback meta: %+v", fallback)
	}

	tok := playback.EncodeVideoProfileToken(playback.ProfileSpec{
		Label:           "720p-3m",
		VideoCodec:      "av1",
		TargetWidth:     1280,
		TargetHeight:    720,
		VideoBitrateBPS: 3_000_000,
		TargetBitDepth:  10,
		ToneMapSDR:      true,
		BurnSubtitleIdx: -1,
	})
	decoded := resolveTranscodeMasterMeta(svc, tok, asset)
	if decoded.vcodec != "av1" || decoded.width != 1280 || decoded.height != 720 ||
		decoded.bps != 3_000_000 || decoded.bitDepth != 10 || !decoded.toneMapSDR {
		t.Fatalf("unexpected decoded token meta: %+v", decoded)
	}
}

func TestResolveMasterRelativeURIAndForwardedPrefix(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/custom/mount/hybrid/prof1/master.m3u8", nil)
	req.Header.Set("X-Forwarded-Prefix", "/edge, /ignored")
	got := resolveMasterRelativeURI(req, 42, "/hybrid/prof1/master.m3u8", "/hybrid/", false, "/remux/video/main.m3u8", "remux/video/main.m3u8")
	if got != "/edge/custom/mount/remux/video/main.m3u8" {
		t.Fatalf("got %q, want /edge/custom/mount/remux/video/main.m3u8", got)
	}

	// Fallback marker when profile in path differs from exactSuffix.
	reqFallback := httptest.NewRequest(http.MethodGet, "/proxy/assets/42/transcode/other/master.m3u8", nil)
	gotSibling := resolveMasterRelativeURI(reqFallback, 42, "/prof1/master.m3u8", "/transcode/", true, "/rung2/video/main.m3u8", "transcode/rung2/video/main.m3u8")
	if gotSibling != "/proxy/assets/42/transcode/rung2/video/main.m3u8" {
		t.Fatalf("got %q, want /proxy/assets/42/transcode/rung2/video/main.m3u8", gotSibling)
	}

	// Nil request falls back cleanly.
	if fb := resolveMasterRelativeURI(nil, 42, "/hybrid/p/master.m3u8", "/hybrid/", false, "/remux/video/main.m3u8", "remux/video/main.m3u8"); fb != "/media/v1/assets/42/remux/video/main.m3u8" {
		t.Fatalf("nil fallback = %q", fb)
	}

	if sanitizeForwardedPrefix("/../evil") != "" || sanitizeForwardedPrefix("no-slash") != "" || sanitizeForwardedPrefix("/") != "" {
		t.Fatalf("invalid forwarded prefixes must sanitize to empty string")
	}
}

func TestTranscodeMasterQueryForwarding(t *testing.T) {
	if got := transcodeMasterQuery("ticket=abc&foo=bar&start_ms=12000"); got != "ticket=abc&start_ms=12000" {
		t.Fatalf("got %q, want ticket=abc&start_ms=12000", got)
	}
	if got := transcodeMasterQuery("start_ms=5000&extra=1"); got != "start_ms=5000" {
		t.Fatalf("got %q, want start_ms=5000", got)
	}
	if got := transcodeMasterQuery("ticket=xyz&audio_profile=p1"); got != "ticket=xyz" {
		t.Fatalf("got %q, want ticket=xyz", got)
	}
	if got := transcodeMasterQuery("foo=bar"); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}

type countingAssetMetaResolver struct {
	meta      AssetMeta
	backend   storage.Backend
	metaCalls atomic.Int32
	fullCalls atomic.Int32
}

var (
	_ AssetResolver           = (*countingAssetMetaResolver)(nil)
	_ media.AssetMetaResolver = (*countingAssetMetaResolver)(nil)
	_ storage.BackendOpener   = (*countingAssetMetaResolver)(nil)
)

func (r *countingAssetMetaResolver) ResolveAsset(_ context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	r.fullCalls.Add(1)
	if assetID != r.meta.AssetID {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func (r *countingAssetMetaResolver) ResolveAssetMeta(_ context.Context, assetID int64) (AssetMeta, error) {
	r.metaCalls.Add(1)
	if assetID != r.meta.AssetID {
		return AssetMeta{}, ErrAssetNotFound
	}
	return r.meta, nil
}

func (r *countingAssetMetaResolver) BackendForURI(uri string) (storage.Backend, error) {
	if uri != r.meta.StorageURI {
		return nil, ErrAssetNotFound
	}
	return r.backend, nil
}

type countingPlainAssetResolver struct {
	meta    AssetMeta
	backend storage.Backend
	calls   atomic.Int32
}

func (r *countingPlainAssetResolver) ResolveAsset(_ context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	r.calls.Add(1)
	if assetID != r.meta.AssetID {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func TestNonDirectAssetRequestResolvesAssetMetaOnce(t *testing.T) {
	t.Parallel()

	mp4Bytes := buildMultiGOPSyntheticAVMP4(2, 4, 2048, 512)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/single.mp4": mp4Bytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = mem.Close() }()

	asset := AssetMeta{
		AssetID:       8101,
		LibraryID:     1,
		StorageURI:    "memory://test",
		RelPath:       "movies/single.mp4",
		FileSize:      int64(len(mp4Bytes)),
		Container:     "mp4",
		DurationMS:    8_000,
		MediaRevision: 3,
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
	}

	signer := newTestSigner(t)
	tok, _, err := signer.Sign(ticket.Claims{
		UserID:         1,
		SessionID:      1,
		PlaybackID:     1,
		AssetID:        asset.AssetID,
		MediaRevision:  asset.MediaRevision,
		AllowTranscode: true,
		AllowedPrefix:  "/media/v1/assets/8101/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	routes := []string{
		"/media/v1/assets/8101/remux/master.m3u8?ticket=" + tok,
		"/media/v1/assets/8101/remux/video/main.m3u8?ticket=" + tok,
		"/media/v1/assets/8101/remux/video/init.mp4?ticket=" + tok,
		"/media/v1/assets/8101/remux/video/seg/0.m4s?ticket=" + tok,
		"/media/v1/assets/8101/transcode/720p-3m/main.m3u8?ticket=" + tok,
	}

	t.Run("AssetMetaResolver_and_BackendOpener", func(t *testing.T) {
		resolver := &countingAssetMetaResolver{meta: asset, backend: mem}
		segStore, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		svc, err := NewService(Config{
			Signer:       signer,
			Assets:       resolver,
			Segments:     segStore,
			IndexBuilder: testGoMediaIndexBuilder{},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		h := svc.Handler()

		for _, route := range routes {
			resolver.metaCalls.Store(0)
			resolver.fullCalls.Store(0)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status=%d body=%s", route, rec.Code, rec.Body.String())
			}
			if gotMeta, gotFull := resolver.metaCalls.Load(), resolver.fullCalls.Load(); gotMeta != 1 || gotFull != 0 {
				t.Fatalf("GET %s invoked ResolveAssetMeta=%d ResolveAsset=%d, want 1/0", route, gotMeta, gotFull)
			}
		}
	})

	t.Run("PlainAssetResolver", func(t *testing.T) {
		resolver := &countingPlainAssetResolver{meta: asset, backend: mem}
		segStore, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		svc, err := NewService(Config{
			Signer:       signer,
			Assets:       resolver,
			Segments:     segStore,
			IndexBuilder: testGoMediaIndexBuilder{},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		h := svc.Handler()

		for _, route := range routes {
			resolver.calls.Store(0)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status=%d body=%s", route, rec.Code, rec.Body.String())
			}
			if got := resolver.calls.Load(); got != 1 {
				t.Fatalf("GET %s invoked ResolveAsset=%d, want 1", route, got)
			}
		}
	})
}
