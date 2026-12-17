package mediaplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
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

func TestMasterPlaylistQueryForwarding(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"ticket=abc&foo=bar&start_ms=12000", "ticket=abc&start_ms=12000"},
		{"start_ms=5000&extra=1", "start_ms=5000"},
		{"ticket=xyz&audio_profile=p1", "ticket=xyz"},
		{"foo=bar", ""},
	} {
		if got, err := masterPlaylistQuery(tc.raw); err != nil || got != tc.want {
			t.Fatalf("masterPlaylistQuery(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := masterPlaylistQuery("ticket=abc&start_ms=-1"); err == nil {
		t.Fatal("negative start must be rejected")
	}
}

func TestHLSMasterForwardsResumeToVideoAndAudio(t *testing.T) {
	raw := buildSyntheticAVMP4()
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"film.mp4": raw})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	asset := AssetMeta{
		AssetID: 1, LibraryID: 1, RelPath: "film.mp4", FileSize: int64(len(raw)), Container: "mp4", DurationMS: 8000, MediaRevision: 1,
		Video:       &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
		AudioTracks: []TrackMeta{{Index: 1, Codec: "aac", Channels: 2, IsDefault: true}},
	}
	svc, err := NewService(Config{
		Signer: newTestSigner(t), Transcoder: &mockTranscodeProvider{}, RemuxEngine: newTestRemuxEngine(),
		Assets: &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{asset.AssetID: asset}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	handler := svc.Handler()
	principal := identity.Principal{SessionID: 1, User: identity.User{ID: 1, AllowTranscode: true}}
	for _, plan := range []playback.MediaPlan{
		{Tier: playback.TierCMAFRemux, ProfileHash: "cmaf-remux"},
		{Tier: playback.TierDemuxedHybrid, ProfileHash: playback.EncodeProfileToken(playback.ProfileSpec{
			Label: "hybrid", VideoCodec: "h264", AudioCodec: "aac", TargetWidth: 1280, TargetHeight: 720,
			AudioChannels: 2, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
		})},
		{Tier: playback.TierWindowTranscode, ProfileHash: playback.EncodeVideoProfileToken(playback.ProfileSpec{
			Label: "720p", VideoCodec: "h264", TargetWidth: 1280, TargetHeight: 720, VideoBitrateBPS: 3_000_000, BurnSubtitleIdx: -1,
		})},
	} {
		t.Run(string(plan.Tier), func(t *testing.T) {
			tok, _, err := svc.MintAssetTicket(playback.BuildTicketClaims(principal, asset.AssetID, 1, plan, true, AssetPrefix(asset.AssetID)), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			masterURL := BuildStreamURL(asset.AssetID, plan, tok, 2500)
			master := fetchHLSBody(t, handler, masterURL)
			videoCount, audioCount := 0, 0
			for _, line := range strings.Split(master, "\n") {
				var uri string
				switch {
				case line != "" && line[0] != '#':
					videoCount++
					uri = line
				case strings.HasPrefix(line, "#EXT-X-MEDIA:TYPE=AUDIO,"):
					audioCount++
					uri = hlsURIAttribute(t, line)
				default:
					continue
				}
				child := fetchHLSBody(t, handler, resolveHLSURI(t, masterURL, uri))
				if !strings.Contains(child, "#EXT-X-START:TIME-OFFSET=2.500,PRECISE=YES\n") {
					t.Errorf("resume offset missing from rendition %q", strings.SplitN(uri, "?", 2)[0])
				}
				if strings.Contains(child, "start_ms=") {
					t.Error("resume offset leaked into segment or init URLs")
				}
			}
			if videoCount == 0 || audioCount == 0 {
				t.Fatalf("expected both video and audio renditions, got %d and %d", videoCount, audioCount)
			}
		})
	}
}

func TestAudioOnlyTranscodeHLSUsesAudioRendition(t *testing.T) {
	plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{AssetID: 2, MediaRevision: 1, DurationMS: 8000, Container: "flac",
			AudioStreams: []playback.AudioStream{{Index: 0, Codec: "flac", Channels: 2}}},
		AllowTranscode: true,
		Client:         playback.ClientCapability{Containers: []string{"mp4"}, AudioCodecs: []string{"aac"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"track.flac": []byte("synthetic audio")})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	tc := &mockTranscodeProvider{}
	svc, err := NewService(Config{
		Signer: newTestSigner(t), Transcoder: tc,
		Assets: &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{
			2: {AssetID: 2, LibraryID: 1, RelPath: "track.flac", FileSize: 15, Container: "flac", DurationMS: 8000, MediaRevision: 1,
				AudioTracks: []TrackMeta{{Index: 0, Codec: "flac", Channels: 2, IsDefault: true}}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	handler := svc.Handler()
	principal := identity.Principal{SessionID: 1, User: identity.User{ID: 1, AllowTranscode: true}}
	tok, _, err := svc.MintAssetTicket(playback.BuildTicketClaims(principal, 2, 1, plan, true, AssetPrefix(2)), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	masterURL := BuildStreamURL(2, plan, tok, 4500)
	master := fetchHLSBody(t, handler, masterURL)
	variantPath := hlsURILine(t, master)
	if !strings.Contains(variantPath, "/hybrid/"+plan.AudioProfileHash+"/audio/audio-0/main.m3u8?") ||
		!strings.Contains(master, `CODECS="mp4a.40.2"`) || strings.Contains(master, "RESOLUTION=") || strings.Contains(master, "TYPE=AUDIO") {
		t.Fatal("audio-only master must advertise a single audio variant, without a video or separate audio group")
	}
	playlistURL := resolveHLSURI(t, masterURL, variantPath)
	playlist := fetchHLSBody(t, handler, playlistURL)
	if !strings.Contains(playlist, "#EXT-X-START:TIME-OFFSET=4.500,PRECISE=YES\n") {
		t.Fatal("audio playlist lost the resume offset")
	}
	_, mapTag, found := strings.Cut(playlist, "#EXT-X-MAP:")
	if !found {
		t.Fatal("audio playlist has no initialization segment")
	}
	fetchHLSBody(t, handler, resolveHLSURI(t, playlistURL, hlsURIAttribute(t, mapTag)))
	fetchHLSBody(t, handler, resolveHLSURI(t, playlistURL, hlsURILine(t, playlist)))
	calls := tc.snapshotCalls()
	if len(calls) != 2 || calls[0].SegmentIndex != -1 || calls[1].SegmentIndex != 0 {
		t.Fatalf("expected one init and one media segment request, got %+v", calls)
	}
	for _, req := range calls {
		if req.Mode != TranscodeModeAudioCMAF || req.ProfileHash != plan.AudioProfileHash || req.AudioTrackIdx != 0 {
			t.Fatalf("unexpected audio request: mode=%q profile=%q track=%d", req.Mode, req.ProfileHash, req.AudioTrackIdx)
		}
	}
}

func fetchHLSBody(t *testing.T, handler http.Handler, uri string) string {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, uri, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", strings.SplitN(uri, "?", 2)[0], w.Code, w.Body)
	}
	return w.Body.String()
}

func resolveHLSURI(t *testing.T, parent, child string) string {
	t.Helper()
	base, err := url.Parse(parent)
	if err != nil {
		t.Fatal(err)
	}
	target, err := base.Parse(child)
	if err != nil {
		t.Fatal(err)
	}
	return target.String()
}

func hlsURILine(t *testing.T, playlist string) string {
	t.Helper()
	for _, line := range strings.Split(playlist, "\n") {
		if line != "" && line[0] != '#' {
			return line
		}
	}
	t.Fatal("playlist has no URI line")
	return ""
}

func hlsURIAttribute(t *testing.T, line string) string {
	t.Helper()
	_, tail, found := strings.Cut(line, `URI="`)
	uri, _, closed := strings.Cut(tail, `"`)
	if !found || !closed || uri == "" {
		t.Fatal("playlist is missing an URI attribute")
	}
	return uri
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
			Signer:      signer,
			Assets:      resolver,
			Segments:    segStore,
			RemuxEngine: newTestRemuxEngine(),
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
			Signer:      signer,
			Assets:      resolver,
			Segments:    segStore,
			RemuxEngine: newTestRemuxEngine(),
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
