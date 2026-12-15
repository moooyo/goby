package mediaplane

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/moooyo/goby/internal/core/playback"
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
