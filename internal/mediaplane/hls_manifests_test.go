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
	trustedSvc := &Service{trustedProxies: parseTrustedProxyPrefixes([]string{"192.0.2.0/24"})}
	untrustedSvc := &Service{}

	req := httptest.NewRequest(http.MethodGet, "/custom/mount/hybrid/prof1/master.m3u8", nil)
	req.Header.Set("X-Forwarded-Prefix", "/edge, /ignored")
	got := trustedSvc.resolveMasterRelativeURI(req, 42, "/hybrid/prof1/master.m3u8", "/hybrid/", false, "/remux/video/main.m3u8", "remux/video/main.m3u8")
	if got != "/edge/custom/mount/remux/video/main.m3u8" {
		t.Fatalf("trusted got %q, want /edge/custom/mount/remux/video/main.m3u8", got)
	}
	// Untrusted peer (no TrustedProxies configured) MUST ignore spoofed X-Forwarded-Prefix.
	gotUntrusted := untrustedSvc.resolveMasterRelativeURI(req, 42, "/hybrid/prof1/master.m3u8", "/hybrid/", false, "/remux/video/main.m3u8", "remux/video/main.m3u8")
	if gotUntrusted != "/custom/mount/remux/video/main.m3u8" {
		t.Fatalf("untrusted got %q, want /custom/mount/remux/video/main.m3u8", gotUntrusted)
	}
	// RemoteAddr outside TrustedProxies MUST also ignore X-Forwarded-Prefix.
	reqOtherPeer := httptest.NewRequest(http.MethodGet, "/custom/mount/hybrid/prof1/master.m3u8", nil)
	reqOtherPeer.RemoteAddr = "198.51.100.9:5555"
	reqOtherPeer.Header.Set("X-Forwarded-Prefix", "/spoof")
	if gotOther := trustedSvc.resolveMasterRelativeURI(reqOtherPeer, 42, "/hybrid/prof1/master.m3u8", "/hybrid/", false, "/remux/video/main.m3u8", "remux/video/main.m3u8"); gotOther != "/custom/mount/remux/video/main.m3u8" {
		t.Fatalf("non-matching peer got %q, want /custom/mount/remux/video/main.m3u8", gotOther)
	}

	// Fallback marker when profile in path differs from exactSuffix.
	reqFallback := httptest.NewRequest(http.MethodGet, "/proxy/assets/42/transcode/other/master.m3u8", nil)
	gotSibling := trustedSvc.resolveMasterRelativeURI(reqFallback, 42, "/prof1/master.m3u8", "/transcode/", true, "/rung2/video/main.m3u8", "transcode/rung2/video/main.m3u8")
	if gotSibling != "/proxy/assets/42/transcode/rung2/video/main.m3u8" {
		t.Fatalf("got %q, want /proxy/assets/42/transcode/rung2/video/main.m3u8", gotSibling)
	}

	// Nil request falls back cleanly.
	if fb := trustedSvc.resolveMasterRelativeURI(nil, 42, "/hybrid/p/master.m3u8", "/hybrid/", false, "/remux/video/main.m3u8", "remux/video/main.m3u8"); fb != "/media/v1/assets/42/remux/video/main.m3u8" {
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

func TestHybridMasterPreservesPerTrackChannelsAndRoutesCopyCompatibleToRemux(t *testing.T) {
	mkvBytes := makeStubMediaBytes("HYBRID-MULTI-AUDIO-", 4096)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/multi.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	fixture := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       16_000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack:       &RemuxVideoTrack{StreamIndex: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			AudioTracks: []RemuxAudioTrack{
				{StreamIndex: 1, Codec: "truehd", Channels: 6, SampleRate: 48000, Language: "eng", CMAFMuxable: false},
				{StreamIndex: 2, Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", CMAFMuxable: true, CodecConfig: []byte{0x11, 0x90}},
				{StreamIndex: 3, Codec: "dts", Channels: 2, SampleRate: 48000, Language: "jpn", CMAFMuxable: false},
			},
			Segments: []RemuxSegmentEntry{{Index: 0, StartMS: 0, EndMS: 4000}},
		},
	}

	asset := AssetMeta{
		AssetID:       930,
		LibraryID:     1,
		RelPath:       "movies/multi.mkv",
		Container:     "mkv",
		FileSize:      int64(len(mkvBytes)),
		DurationMS:    16_000,
		MediaRevision: 1,
		Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
		AudioTracks: []TrackMeta{
			{Index: 1, Codec: "truehd", Channels: 6, Language: "eng", Title: "Main 5.1", IsDefault: true},
			{Index: 2, Codec: "aac", Channels: 2, Language: "eng", Title: "Commentary AAC"},
			{Index: 3, Codec: "dts", Channels: 2, Language: "jpn", Title: "Commentary DTS"},
		},
	}
	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		RemuxEngine: newFixedStubRemuxEngine(fixture),
		Assets:      &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{930: asset}},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	profile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label: "hybrid", VideoCodec: "hevc", AudioCodec: "aac",
		TargetWidth: 3840, TargetHeight: 2160, AudioChannels: 6, TargetBitDepth: 10,
		SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/930/hybrid/"+profile+"/master.m3u8?ticket=tok", nil)
	rec := httptest.NewRecorder()
	if err := svc.ServeHybridMaster(context.Background(), rec, req, 930, profile, "ticket=tok"); err != nil {
		t.Fatalf("ServeHybridMaster: %v", err)
	}
	body := rec.Body.String()

	// Track 1 (5.1 TrueHD): 6ch transcode on primary hybrid profile, DEFAULT=YES.
	if !strings.Contains(body, `NAME="Main 5.1",LANGUAGE="eng",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="6",URI="audio/audio-1/main.m3u8?ticket=tok"`) {
		t.Fatalf("expected 6ch TrueHD track 1 on primary hybrid profile:\n%s", body)
	}
	// Track 2 (2.0 AAC commentary): copy-compatible -> routed to Tier-1 remux with CHANNELS="2"!
	if !strings.Contains(body, `NAME="Commentary AAC",LANGUAGE="eng",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2",URI="/media/v1/assets/930/remux/audio-2/main.m3u8?ticket=tok"`) {
		t.Fatalf("expected copy-compatible 2.0 AAC track 2 routed to Tier-1 remux:\n%s", body)
	}
	// Track 3 (2.0 DTS commentary): transcoded with per-track 2ch compact audio token (never upmixed to 6ch)!
	wantTrack3Tok := playback.EncodeAudioProfileToken("aac", 2, 3)
	wantTrack3Line := `NAME="Commentary DTS",LANGUAGE="jpn",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2",URI="/media/v1/assets/930/hybrid/` + wantTrack3Tok + `/audio/audio-3/main.m3u8?ticket=tok"`
	if !strings.Contains(body, wantTrack3Line) {
		t.Fatalf("expected 2.0 DTS track 3 with per-track 2ch token %q:\n%s", wantTrack3Tok, body)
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

type countingBuildIndexRemuxEngine struct {
	RemuxEngine
	buildIndexCalls atomic.Int32
}

func (e *countingBuildIndexRemuxEngine) BuildIndex(ctx context.Context, input RemuxInput, gridMS int64, videoIdx int, audioIdxs []int) (*RemuxIndex, error) {
	e.buildIndexCalls.Add(1)
	return e.RemuxEngine.BuildIndex(ctx, input, gridMS, videoIdx, audioIdxs)
}

func TestTranscodeMasterSkipsBuildIndexWhenNoAudioTrackCopyEligible(t *testing.T) {
	mkvBytes := makeStubMediaBytes("TIER3-NO-COPY-", 2048)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/tier3.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	fixture := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       16_000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack:       &RemuxVideoTrack{StreamIndex: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			AudioTracks: []RemuxAudioTrack{
				{StreamIndex: 1, Codec: "dts", Channels: 6, SampleRate: 48000, Language: "eng", CMAFMuxable: false},
				{StreamIndex: 2, Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", CMAFMuxable: true, CodecConfig: []byte{0x11, 0x90}},
			},
			Segments: []RemuxSegmentEntry{{Index: 0, StartMS: 0, EndMS: 4000}},
		},
	}

	profile := playback.EncodeVideoProfileToken(playback.ProfileSpec{
		Label: "1080p-4m", VideoCodec: "h264", AudioCodec: "aac",
		TargetWidth: 1920, TargetHeight: 1080, VideoBitrateBPS: 4_000_000,
		AudioChannels: 2, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})
	audioProfile := playback.EncodeAudioProfileToken("aac", 2, 1)

	t.Run("all_audio_requires_transcode_skips_BuildIndex", func(t *testing.T) {
		counting := &countingBuildIndexRemuxEngine{RemuxEngine: newFixedStubRemuxEngine(fixture)}
		asset := AssetMeta{
			AssetID:       9401,
			LibraryID:     1,
			RelPath:       "movies/tier3.mkv",
			Container:     "mkv",
			FileSize:      int64(len(mkvBytes)),
			DurationMS:    16_000,
			MediaRevision: 1,
			Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			AudioTracks: []TrackMeta{
				{Index: 1, Codec: "dts", Channels: 6, Language: "eng", IsDefault: true},
				{Index: 2, Codec: "aac", Channels: 6, Language: "eng"}, // exceeds 2ch target -> not copy-eligible
			},
		}
		svc, err := NewService(Config{
			Signer:      newTestSigner(t),
			RemuxEngine: counting,
			Assets:      &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{9401: asset}},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer svc.Close()

		ctx := WithTicketClaims(context.Background(), ticket.Claims{
			AssetID:        9401,
			MediaRevision:  1,
			AllowTranscode: true,
			AudioProfile:   audioProfile,
			AudioMode:      string(playback.TrackActionTranscode),
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/9401/transcode/"+profile+"/master.m3u8?ticket=tok", nil)
		if err := svc.ServeTranscodeMaster(ctx, rec, req, 9401, profile, "ticket=tok"); err != nil {
			t.Fatalf("ServeTranscodeMaster: %v", err)
		}
		if got := counting.buildIndexCalls.Load(); got != 0 {
			t.Fatalf("BuildIndex called %d times when no audio track is copy-eligible, want 0", got)
		}
		if !strings.Contains(rec.Body.String(), "/hybrid/") {
			t.Fatalf("expected transcoded audio renditions in master.m3u8:\n%s", rec.Body.String())
		}
	})

	t.Run("copy_eligible_track_loads_index_once", func(t *testing.T) {
		counting := &countingBuildIndexRemuxEngine{RemuxEngine: newFixedStubRemuxEngine(fixture)}
		asset := AssetMeta{
			AssetID:       9402,
			LibraryID:     1,
			RelPath:       "movies/tier3.mkv",
			Container:     "mkv",
			FileSize:      int64(len(mkvBytes)),
			DurationMS:    16_000,
			MediaRevision: 1,
			Video:         &VideoTrackMeta{Index: 0, Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			AudioTracks: []TrackMeta{
				{Index: 1, Codec: "dts", Channels: 6, Language: "eng", IsDefault: true},
				{Index: 2, Codec: "aac", Channels: 2, Language: "eng"}, // copy-eligible!
			},
		}
		svc, err := NewService(Config{
			Signer:      newTestSigner(t),
			RemuxEngine: counting,
			Assets:      &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{9402: asset}},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer svc.Close()

		ctx := WithTicketClaims(context.Background(), ticket.Claims{
			AssetID:        9402,
			MediaRevision:  1,
			AllowTranscode: true,
			AudioProfile:   audioProfile,
			AudioMode:      string(playback.TrackActionTranscode),
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/9402/transcode/"+profile+"/master.m3u8?ticket=tok", nil)
		if err := svc.ServeTranscodeMaster(ctx, rec, req, 9402, profile, "ticket=tok"); err != nil {
			t.Fatalf("ServeTranscodeMaster: %v", err)
		}
		if got := counting.buildIndexCalls.Load(); got != 1 {
			t.Fatalf("BuildIndex called %d times with copy-eligible track, want 1", got)
		}
		if !strings.Contains(rec.Body.String(), "/remux/audio-2/main.m3u8") {
			t.Fatalf("expected copy-eligible track 2 routed to /remux/audio-2/main.m3u8:\n%s", rec.Body.String())
		}
	})
}
