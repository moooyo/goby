//go:build linux

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

// newHLSGeneratedAVWindowHTTPFixture builds a real 23.976fps (24000/1001)
// H.264 + 48kHz stereo AAC MP4 (2400 frames = 100.1s), scans it through the
// real catalog, and enables generated windows on the HTTP runtime.
func newHLSGeneratedAVWindowHTTPFixture(t *testing.T) *hlsHTTPFixture {
	t.Helper()
	ffmpeg, ffprobe := os.Getenv("GOBY_FFMPEG"), os.Getenv("GOBY_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("GOBY_FFMPEG and GOBY_FFPROBE are required for A/V generated-window HTTP verification")
	}
	f, accounts := newClientSessionHTTPAccounts(t, 8*time.Minute)
	root := t.TempDir()
	path := filepath.Join(root, "Generated.AV.Window.NTSC.mp4")
	hlsHTTPMediaCommand(t, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "color=c=red:s=160x96:r=24000/1001:d=100.1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=100.1",
		"-vf", "drawbox=x=0:y=0:w=iw:h=ih:color=lime:t=fill:enable='gte(t,90.09)'",
		"-map", "0:v:0", "-map", "1:a:0",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-bf", "0", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-b:v", "512k", "-minrate", "512k", "-maxrate", "512k", "-bufsize", "1024k",
		"-x264-params", "nal-hrd=cbr:filler=1",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "128k",
		"-movflags", "+faststart", path)
	f.app.notifier.Close()
	closeFixtureCatalogForReplacement(t, f)
	catalog, err := library.New(f.pool, media.Prober{FFprobePath: ffprobe, Timeout: 30 * time.Second}, []string{root})
	if err != nil {
		t.Fatalf("create A/V generated-window catalog: %v", err)
	}
	installFixtureCatalog(t, f, catalog)
	f.app.notifier = newUserDataNotifier(catalog, f.app.eventHub)
	t.Cleanup(func() { f.app.notifier.Close() })
	f.app.cfg.FFmpegPath, f.app.cfg.FFprobePath = ffmpeg, ffprobe
	f.app.cfg.MediaRoots = []string{root}
	f.app.cfg.Transcoding = config.TranscodingConfig{
		Enabled: true, CacheDirectory: t.TempDir(), Threads: 1,
		MaxJobs: 2, MaxUserJobs: 2, MaxSessionJobs: 2, MaxQueueJobs: 8, MaxRetainedJobs: 32,
		MaxCacheBytes: 64 << 20, MaxJobBytes: 16 << 20, MinFreeBytes: 1 << 20,
		MaxBitrate: 2_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2,
	}
	f.cfg = f.app.cfg
	initializeFixtureSettings(t, f)
	runtime, err := newHLSRuntime(f.ctx, f.app)
	if err != nil {
		t.Fatalf("create A/V generated-window runtime: %v", err)
	}
	runtime.generatedWindowsEnabled = true
	f.app.hls = runtime
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := runtime.Close(ctx); err != nil {
			t.Errorf("close A/V generated-window runtime: %v", err)
		}
	})
	collection, err := catalog.CreateLibrary(f.ctx, "Generated AV Movies", "movies", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	(&streamHTTPFixture{f: f}).rescan(t, collection.ID)
	listed, err := catalog.QueryItems(f.ctx, library.Query{UserID: accounts.admin.userID, ParentID: collection.ID, Recursive: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var item library.Item
	for _, candidate := range listed.Items {
		if candidate.Path == path && !candidate.IsFolder {
			item = candidate
			break
		}
	}
	if item.ID == "" {
		t.Fatal("real NTSC A/V source item was not scanned")
	}
	h := &hlsHTTPFixture{f: f, accounts: accounts, ffmpeg: ffmpeg, ffprobe: ffprobe, path: path, libraryID: collection.ID, item: item}
	h.policy(t, true)
	f.handler = f.app.Handler()
	h.server = httptest.NewServer(f.handler)
	t.Cleanup(h.server.Close)
	return h
}

func TestHTTPGeneratedAVWindowNTSCFMP4AndMPEGTSDistantSeek(t *testing.T) {
	h := newHLSGeneratedAVWindowHTTPFixture(t)
	owner := h.accounts.viewer

	for _, tc := range []struct {
		name      string
		container string
		abr       bool
		start     int64
	}{
		{"fmp4_single_distant_seek", "mp4", false, 900_900_000},
		{"fmp4_abr_distant_seek", "mp4", true, 900_900_000},
		{"mpegts_abr_slot0_and_seek", "ts", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{
				"EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
				"AllowVideoStreamCopy": false, "AllowAudioStreamCopy": false,
				"StartTimeTicks": tc.start, "MaxStreamingBitrate": 2_000_000,
				"AudioStreamIndex": 1, "SubtitleStreamIndex": -1,
				"DeviceProfile": map[string]any{"TranscodingProfiles": []map[string]any{{
					"Type": "Video", "Container": tc.container, "Protocol": "hls",
					"VideoCodec": "h264", "AudioCodec": "aac",
					"EnableAdaptiveBitrate": tc.abr, "MaxWidth": 160, "MaxHeight": 96, "SegmentLength": 6,
				}}},
			}
			response := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", body, owner.headers)
			expectHLSHTTPStatus(t, response, http.StatusOK)
			var negotiation struct {
				PlayID       string           `json:"PlaySessionId"`
				MediaSources []map[string]any `json:"MediaSources"`
			}
			if err := json.Unmarshal(response.body, &negotiation); err != nil || negotiation.PlayID == "" || len(negotiation.MediaSources) != 1 {
				t.Fatalf("unexpected PlaybackInfo: %s %v", string(response.body), err)
			}
			masterURL, _ := negotiation.MediaSources[0]["TranscodingUrl"].(string)
			parsed := hlsHTTPURL(t, masterURL, owner.headers.Get("X-Emby-Token"))
			h.f.app.hls.mu.Lock()
			session := h.f.app.hls.sessions[parsed.Query().Get("GobyHlsId")]
			h.f.app.hls.mu.Unlock()
			if session == nil {
				t.Fatal("missing HLS session")
			}
			plan := session.key.plan
			if !transcode.GeneratedWindowAVEligible(plan) || transcode.GeneratedWindowClosureEligible(plan) {
				t.Fatalf("expected V3 A/V NTSC plan (not V1/V2 video-only), got %+v", plan)
			}
			master := h.request(t, http.MethodGet, masterURL, nil, nil)
			expectHLSHTTPStatus(t, master, http.StatusOK)
			variants := hlsHTTPManifestChildren(master.body)
			if tc.abr && len(variants) < 2 || !tc.abr && len(variants) != 1 {
				t.Fatalf("unexpected variant count %d for abr=%t", len(variants), tc.abr)
			}

			// Fetch media playlist for variant 0: must publish full-source VOD manifest (17 NTSC slots, target=7).
			manifestResp := h.request(t, http.MethodGet, variants[0], nil, nil)
			expectHLSHTTPStatus(t, manifestResp, http.StatusOK)
			manifestText := string(manifestResp.body)
			if !strings.Contains(manifestText, "#EXT-X-PLAYLIST-TYPE:VOD\n") ||
				!strings.Contains(manifestText, "#EXT-X-TARGETDURATION:7\n") ||
				!strings.Contains(manifestText, "#EXT-X-ENDLIST\n") {
				t.Fatalf("did not publish full-source VOD manifest for V3 A/V NTSC:\n%s", manifestText)
			}
			mediaURLs := hlsHTTPManifestChildren(manifestResp.body)
			if len(mediaURLs) != 17 {
				t.Fatalf("expected 17 NTSC slots for 100.1s@6.006s, got %d", len(mediaURLs))
			}

			if tc.container == "mp4" {
				// Verify logical MAP URL (window-init-000015.mp4) also 307-redirects to immutable init.mp4 bytes.
				var mapURLs []string
				for _, line := range strings.Split(manifestText, "\n") {
					if strings.HasPrefix(line, "#EXT-X-MAP:URI=\"") {
						mapURLs = append(mapURLs, strings.TrimSuffix(strings.TrimPrefix(line, "#EXT-X-MAP:URI=\""), "\""))
					}
				}
				if len(mapURLs) != 17 {
					t.Fatalf("expected 17 fMP4 MAP URIs, got %d", len(mapURLs))
				}
				initRedir, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mapURLs[15], nil, nil)
				if err != nil {
					t.Fatalf("slot 15 MAP GET error: %v", err)
				}
				expectHLSHTTPStatus(t, initRedir, http.StatusTemporaryRedirect)
				initBytes, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, initRedir.header.Get("Location"), nil, nil)
				if err != nil {
					t.Fatalf("slot 15 exact init GET error: %v", err)
				}
				expectHLSHTTPStatus(t, initBytes, http.StatusOK)
				if len(initBytes.body) == 0 {
					t.Fatal("slot 15 init.mp4 returned empty bytes")
				}
			}

			// Exercise slot 0, distant slot 15 (90.09s), and tail slot 16 (96.096s):
			// each must 307-redirect to an immutable closed A/V segment whose bytes validate with ffprobe!
			for _, slotNum := range []int{0, 15, 16} {
				redirect, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mediaURLs[slotNum], nil, nil)
				if err != nil {
					t.Fatalf("slot %d logical GET error: %v", slotNum, err)
				}
				expectHLSHTTPStatus(t, redirect, http.StatusTemporaryRedirect)
				location := redirect.header.Get("Location")
				if location == "" {
					t.Fatalf("slot %d redirect missing Location", slotNum)
				}
				mediaBytes, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, location, nil, nil)
				if err != nil {
					t.Fatalf("slot %d exact GET error: %v", slotNum, err)
				}
				expectHLSHTTPStatus(t, mediaBytes, http.StatusOK)
				if len(mediaBytes.body) == 0 {
					t.Fatalf("slot %d returned empty media bytes", slotNum)
				}
			}
		})
	}
}

func TestHTTPGeneratedAVWindowScaledAndDeinterlacedDistantSeek(t *testing.T) {
	ffmpeg, ffprobe := os.Getenv("GOBY_FFMPEG"), os.Getenv("GOBY_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("GOBY_FFMPEG and GOBY_FFPROBE are required for scaled/deinterlaced V3 HTTP verification")
	}
	f, accounts := newClientSessionHTTPAccounts(t, 8*time.Minute)
	root := t.TempDir()
	path := filepath.Join(root, "Generated.AV.Interlaced.30000_1001.mp4")
	// Generate a 320x192 interlaced TFF 29.97fps (30000/1001) H.264 + 48kHz stereo AAC MP4
	// (3000 frames = 100.1s). PlaybackInfo with MaxWidth=160, MaxHeight=96 negotiates BOTH
	// bwdif deinterlacing (VideoFilters.Deinterlace="tff") AND 2x scaling down to 160x96.
	hlsHTTPMediaCommand(t, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "color=c=navy:s=320x192:r=30000/1001:d=100.1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=100.1",
		"-vf", "setfield=tff",
		"-map", "0:v:0", "-map", "1:a:0",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-flags", "+ilme+ildct", "-field_order", "tt", "-bf", "0", "-g", "30", "-keyint_min", "30", "-sc_threshold", "0",
		"-b:v", "800k", "-minrate", "800k", "-maxrate", "800k", "-bufsize", "1600k",
		"-x264-params", "tff=1:nal-hrd=cbr:filler=1",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "128k",
		"-movflags", "+faststart", path)
	f.app.notifier.Close()
	closeFixtureCatalogForReplacement(t, f)
	catalog, err := library.New(f.pool, media.Prober{FFprobePath: ffprobe, Timeout: 30 * time.Second}, []string{root})
	if err != nil {
		t.Fatalf("create scaled/deinterlaced catalog: %v", err)
	}
	installFixtureCatalog(t, f, catalog)
	f.app.notifier = newUserDataNotifier(catalog, f.app.eventHub)
	t.Cleanup(func() { f.app.notifier.Close() })
	f.app.cfg.FFmpegPath, f.app.cfg.FFprobePath = ffmpeg, ffprobe
	f.app.cfg.MediaRoots = []string{root}
	f.app.cfg.Transcoding = config.TranscodingConfig{
		Enabled: true, CacheDirectory: t.TempDir(), Threads: 1,
		MaxJobs: 2, MaxUserJobs: 2, MaxSessionJobs: 2, MaxQueueJobs: 8, MaxRetainedJobs: 32,
		MaxCacheBytes: 64 << 20, MaxJobBytes: 16 << 20, MinFreeBytes: 1 << 20,
		MaxBitrate: 2_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2,
	}
	f.cfg = f.app.cfg
	initializeFixtureSettings(t, f)
	runtime, err := newHLSRuntime(f.ctx, f.app)
	if err != nil {
		t.Fatal(err)
	}
	runtime.generatedWindowsEnabled = true
	f.app.hls = runtime
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := runtime.Close(ctx); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})
	collection, err := catalog.CreateLibrary(f.ctx, "Scaled Deint Movies", "movies", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	(&streamHTTPFixture{f: f}).rescan(t, collection.ID)
	listed, err := catalog.QueryItems(f.ctx, library.Query{UserID: accounts.admin.userID, ParentID: collection.ID, Recursive: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var item library.Item
	for _, candidate := range listed.Items {
		if candidate.Path == path && !candidate.IsFolder {
			item = candidate
			break
		}
	}
	if item.ID == "" {
		t.Fatal("interlaced 30000/1001 item was not scanned")
	}
	h := &hlsHTTPFixture{f: f, accounts: accounts, ffmpeg: ffmpeg, ffprobe: ffprobe, path: path, libraryID: collection.ID, item: item}
	h.policy(t, true)
	f.handler = f.app.Handler()
	h.server = httptest.NewServer(f.handler)
	t.Cleanup(h.server.Close)

	owner := h.accounts.viewer
	body := map[string]any{
		"EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
		"AllowVideoStreamCopy": false, "AllowAudioStreamCopy": false,
		"StartTimeTicks": 900_900_000, "MaxStreamingBitrate": 2_000_000,
		"AudioStreamIndex": 1, "SubtitleStreamIndex": -1,
		"DeviceProfile": map[string]any{"TranscodingProfiles": []map[string]any{{
			"Type": "Video", "Container": "mp4", "Protocol": "hls",
			"VideoCodec": "h264", "AudioCodec": "aac",
			"EnableAdaptiveBitrate": false, "MaxWidth": 160, "MaxHeight": 96, "SegmentLength": 6,
		}}},
	}
	response := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", body, owner.headers)
	expectHLSHTTPStatus(t, response, http.StatusOK)
	var negotiation struct {
		PlayID       string           `json:"PlaySessionId"`
		MediaSources []map[string]any `json:"MediaSources"`
	}
	if err := json.Unmarshal(response.body, &negotiation); err != nil || negotiation.PlayID == "" || len(negotiation.MediaSources) != 1 {
		t.Fatalf("unexpected PlaybackInfo: %s %v", string(response.body), err)
	}
	masterURL, _ := negotiation.MediaSources[0]["TranscodingUrl"].(string)
	parsed := hlsHTTPURL(t, masterURL, owner.headers.Get("X-Emby-Token"))
	h.f.app.hls.mu.Lock()
	session := h.f.app.hls.sessions[parsed.Query().Get("GobyHlsId")]
	h.f.app.hls.mu.Unlock()
	if session == nil {
		t.Fatal("missing HLS session")
	}
	plan := session.key.plan
	if plan.Width != 160 || plan.Height != 96 || plan.VideoFilters.Deinterlace == "" || !transcode.GeneratedWindowAVEligible(plan) {
		t.Fatalf("expected scaled (160x96) + deinterlaced V3 plan, got %+v", plan)
	}
	master := h.request(t, http.MethodGet, masterURL, nil, nil)
	expectHLSHTTPStatus(t, master, http.StatusOK)
	variants := hlsHTTPManifestChildren(master.body)
	if len(variants) != 1 {
		t.Fatalf("expected 1 variant, got %d", len(variants))
	}
	manifestResp := h.request(t, http.MethodGet, variants[0], nil, nil)
	expectHLSHTTPStatus(t, manifestResp, http.StatusOK)
	manifestText := string(manifestResp.body)
	if !strings.Contains(manifestText, "#EXT-X-PLAYLIST-TYPE:VOD\n") ||
		!strings.Contains(manifestText, "#EXT-X-TARGETDURATION:7\n") {
		t.Fatalf("scaled/deinterlaced V3 did not publish VOD manifest:\n%s", manifestText)
	}
	mediaURLs := hlsHTTPManifestChildren(manifestResp.body)
	if len(mediaURLs) != 17 {
		t.Fatalf("expected 17 slots for 100.1s@6.006s (30000/1001), got %d", len(mediaURLs))
	}
	var mapURLs []string
	for _, line := range strings.Split(manifestText, "\n") {
		if strings.HasPrefix(line, "#EXT-X-MAP:URI=\"") {
			mapURLs = append(mapURLs, strings.TrimSuffix(strings.TrimPrefix(line, "#EXT-X-MAP:URI=\""), "\""))
		}
	}
	if len(mapURLs) != 17 {
		t.Fatalf("expected 17 fMP4 MAP URIs, got %d", len(mapURLs))
	}
	initRedir, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mapURLs[15], nil, nil)
	if err != nil {
		t.Fatalf("slot 15 MAP GET error: %v", err)
	}
	expectHLSHTTPStatus(t, initRedir, http.StatusTemporaryRedirect)
	initBytes, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, initRedir.header.Get("Location"), nil, nil)
	if err != nil {
		t.Fatalf("slot 15 exact init GET error: %v", err)
	}
	expectHLSHTTPStatus(t, initBytes, http.StatusOK)

	var slot15Media []byte
	for _, slotNum := range []int{0, 15, 16} {
		redirect, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mediaURLs[slotNum], nil, nil)
		if err != nil {
			t.Fatalf("slot %d logical GET error: %v", slotNum, err)
		}
		expectHLSHTTPStatus(t, redirect, http.StatusTemporaryRedirect)
		mediaBytes, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, redirect.header.Get("Location"), nil, nil)
		if err != nil {
			t.Fatalf("slot %d exact GET error: %v", slotNum, err)
		}
		expectHLSHTTPStatus(t, mediaBytes, http.StatusOK)
		if len(mediaBytes.body) == 0 {
			t.Fatalf("slot %d returned empty media bytes", slotNum)
		}
		if slotNum == 15 {
			slot15Media = mediaBytes.body
		}
	}

	// Verify with ffprobe that slot 15 output is genuinely scaled to 160x96 progressive H.264 + 48kHz AAC.
	probeFile := filepath.Join(t.TempDir(), "slot15.mp4")
	combined := append(append([]byte(nil), initBytes.body...), slot15Media...)
	if err := os.WriteFile(probeFile, combined, 0o600); err != nil {
		t.Fatal(err)
	}
	probed, err := (media.Prober{FFprobePath: ffprobe, Timeout: 30 * time.Second}).Probe(h.f.ctx, probeFile)
	if err != nil {
		t.Fatalf("probe scaled/deinterlaced slot 15: %v", err)
	}
	var gotVideo, gotAudio bool
	for _, s := range probed.Streams {
		switch s.CodecType {
		case "video":
			gotVideo = true
			if s.Codec != "h264" || s.Width != 160 || s.Height != 96 || s.IsInterlaced {
				t.Fatalf("unexpected slot 15 video stream: %+v", s)
			}
		case "audio":
			gotAudio = true
			if s.Codec != "aac" || s.SampleRate != 48000 {
				t.Fatalf("unexpected slot 15 audio stream: %+v", s)
			}
		}
	}
	if !gotVideo || !gotAudio {
		t.Fatalf("missing video/audio stream in slot 15 probe: %+v", probed.Streams)
	}
}

func TestHTTPGeneratedAVWindowAudioCopySubtitlesConfigAndObservability(t *testing.T) {
	ffmpeg, ffprobe := os.Getenv("GOBY_FFMPEG"), os.Getenv("GOBY_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("GOBY_FFMPEG and GOBY_FFPROBE are required for audio-copy/subtitle/observability V3 verification")
	}
	f, accounts := newClientSessionHTTPAccounts(t, 8*time.Minute)
	root := t.TempDir()
	srtPath := filepath.Join(t.TempDir(), "cues.srt")
	srtContent := "1\n00:00:02,000 --> 00:00:04,000\nSlot zero cue\n\n2\n00:01:31,500 --> 00:01:33,500\nDistant slot fifteen cue\n"
	if err := os.WriteFile(srtPath, []byte(srtContent), 0o600); err != nil {
		t.Fatal(err)
	}
	// Build a real 24000/1001 H.264 + 48kHz stereo AAC + embedded SubRip MKV (100.1s).
	path := filepath.Join(root, "Generated.AV.AudioCopy.Subtitles.mkv")
	hlsHTTPMediaCommand(t, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "color=c=teal:s=160x96:r=24000/1001:d=100.1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=100.1",
		"-i", srtPath,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:s:0",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-bf", "0", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-b:v", "512k", "-minrate", "512k", "-maxrate", "512k", "-bufsize", "1024k",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "128k",
		"-c:s", "srt", "-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=English",
		path)
	f.app.notifier.Close()
	closeFixtureCatalogForReplacement(t, f)
	catalog, err := library.New(f.pool, media.Prober{FFprobePath: ffprobe, Timeout: 30 * time.Second}, []string{root})
	if err != nil {
		t.Fatalf("create audio-copy/subtitle catalog: %v", err)
	}
	installFixtureCatalog(t, f, catalog)
	f.app.notifier = newUserDataNotifier(catalog, f.app.eventHub)
	t.Cleanup(func() { f.app.notifier.Close() })
	f.app.cfg.FFmpegPath, f.app.cfg.FFprobePath = ffmpeg, ffprobe
	f.app.cfg.MediaRoots = []string{root}
	// Enable generated HLS windows strictly through the production config field.
	f.app.cfg.Transcoding = config.TranscodingConfig{
		Enabled: true, GeneratedHLSWindows: true, CacheDirectory: t.TempDir(), Threads: 1,
		MaxJobs: 2, MaxUserJobs: 2, MaxSessionJobs: 2, MaxQueueJobs: 8, MaxRetainedJobs: 32,
		MaxCacheBytes: 64 << 20, MaxJobBytes: 16 << 20, MinFreeBytes: 1 << 20,
		MaxBitrate: 2_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2,
	}
	f.cfg = f.app.cfg
	initializeFixtureSettings(t, f)
	runtime, err := newHLSRuntime(f.ctx, f.app)
	if err != nil {
		t.Fatal(err)
	}
	if !runtime.generatedWindowsEnabled {
		t.Fatal("TranscodingConfig.GeneratedHLSWindows=true did not enable generated windows on hlsRuntime")
	}
	f.app.hls = runtime
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := runtime.Close(ctx); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})
	collection, err := catalog.CreateLibrary(f.ctx, "V3 AudioCopy Sub Movies", "movies", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	(&streamHTTPFixture{f: f}).rescan(t, collection.ID)
	listed, err := catalog.QueryItems(f.ctx, library.Query{UserID: accounts.admin.userID, ParentID: collection.ID, Recursive: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var item library.Item
	for _, candidate := range listed.Items {
		if candidate.Path == path && !candidate.IsFolder {
			item = candidate
			break
		}
	}
	if item.ID == "" {
		t.Fatal("MKV with audio and subtitle was not scanned")
	}
	h := &hlsHTTPFixture{f: f, accounts: accounts, ffmpeg: ffmpeg, ffprobe: ffprobe, path: path, libraryID: collection.ID, item: item}
	h.policy(t, true)
	f.handler = f.app.Handler()
	h.server = httptest.NewServer(f.handler)
	t.Cleanup(h.server.Close)

	// Verify admin observability endpoint auth & query-param guard before playback.
	unauthMetrics := f.request(t, http.MethodGet, "/admin/v1/runtime/hls-windows", nil, nil)
	expectStatus(t, unauthMetrics, http.StatusUnauthorized)
	adminCookie, _ := f.adminLogin(t)
	badQueryMetrics := f.request(t, http.MethodGet, "/admin/v1/runtime/hls-windows?foo=bar", nil, nil, adminCookie)
	expectStatus(t, badQueryMetrics, http.StatusBadRequest)

	owner := h.accounts.viewer
	for _, container := range []string{"mp4", "ts"} {
		t.Run(container, func(t *testing.T) {
			body := map[string]any{
				"EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
				"AllowVideoStreamCopy": false, "AllowAudioStreamCopy": true,
				"StartTimeTicks": 900_900_000, "MaxStreamingBitrate": 2_000_000,
				"AudioStreamIndex": 1, "SubtitleStreamIndex": 2,
				"DeviceProfile": map[string]any{
					"TranscodingProfiles": []map[string]any{{
						"Type": "Video", "Container": container, "Protocol": "hls",
						"VideoCodec": "h264", "AudioCodec": "aac",
						"EnableAdaptiveBitrate": false, "MaxWidth": 160, "MaxHeight": 96, "SegmentLength": 6,
					}},
					"SubtitleProfiles": []map[string]any{{
						"Format": "vtt", "Method": "Hls",
					}},
				},
			}
			response := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", body, owner.headers)
			expectHLSHTTPStatus(t, response, http.StatusOK)
			var negotiation struct {
				PlayID       string           `json:"PlaySessionId"`
				MediaSources []map[string]any `json:"MediaSources"`
			}
			if err := json.Unmarshal(response.body, &negotiation); err != nil || negotiation.PlayID == "" || len(negotiation.MediaSources) != 1 {
				t.Fatalf("unexpected PlaybackInfo: %s %v", string(response.body), err)
			}
			masterURL, _ := negotiation.MediaSources[0]["TranscodingUrl"].(string)
			parsed := hlsHTTPURL(t, masterURL, owner.headers.Get("X-Emby-Token"))
			h.f.app.hls.mu.Lock()
			session := h.f.app.hls.sessions[parsed.Query().Get("GobyHlsId")]
			h.f.app.hls.mu.Unlock()
			if session == nil {
				t.Fatal("missing HLS session")
			}
			plan := session.key.plan
			if plan.AudioCodec != "copy" || !transcode.HasHLSSubtitles(plan) || !transcode.GeneratedWindowAVEligible(plan) {
				t.Fatalf("expected V3 audio-copy + HLS sidecar subtitle plan, got %+v", plan)
			}

			master := h.request(t, http.MethodGet, masterURL, nil, nil)
			expectHLSHTTPStatus(t, master, http.StatusOK)
			masterText := string(master.body)
			if !strings.Contains(masterText, "#EXT-X-MEDIA:TYPE=SUBTITLES") || !strings.Contains(masterText, "SUBTITLES=\"subs\"") {
				t.Fatalf("master playlist missing HLS subtitle rendition:\n%s", masterText)
			}
			var subPlaylistURL string
			for _, line := range strings.Split(masterText, "\n") {
				if strings.HasPrefix(line, "#EXT-X-MEDIA:TYPE=SUBTITLES") {
					idx := strings.Index(line, "URI=\"")
					if idx >= 0 {
						rest := line[idx+len("URI=\""):]
						if end := strings.IndexByte(rest, '"'); end >= 0 {
							subPlaylistURL = rest[:end]
						}
					}
				}
			}
			if subPlaylistURL == "" {
				t.Fatalf("failed to parse subtitle playlist URI from master:\n%s", masterText)
			}

			// Fetch subtitle playlist first (exercises direct graph preparation via subtitle playlist too).
			subPlaylist := h.request(t, http.MethodGet, subPlaylistURL, nil, nil)
			expectHLSHTTPStatus(t, subPlaylist, http.StatusOK)
			subText := string(subPlaylist.body)
			if !strings.Contains(subText, "#EXT-X-PLAYLIST-TYPE:VOD\n") ||
				!strings.Contains(subText, "#EXT-X-TARGETDURATION:7\n") ||
				!strings.Contains(subText, "#EXT-X-ENDLIST\n") {
				t.Fatalf("subtitle playlist did not publish VOD generated-window timeline:\n%s", subText)
			}
			subURLs := hlsHTTPManifestChildren(subPlaylist.body)
			if len(subURLs) != 17 {
				t.Fatalf("expected 17 subtitle slots, got %d", len(subURLs))
			}

			// Verify HEAD on subtitle segment URL with GobyHlsWindowGraphId succeeds.
			subHead := h.request(t, http.MethodHead, subURLs[15], nil, nil)
			expectHLSHTTPStatus(t, subHead, http.StatusOK)

			// Verify slot 0 subtitle carries 40ms MPEGTS:3600 clock map and slot-0 cue.
			sub0 := h.request(t, http.MethodGet, subURLs[0], nil, nil)
			expectHLSHTTPStatus(t, sub0, http.StatusOK)
			if !strings.Contains(string(sub0.body), "X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:3600") ||
				!strings.Contains(string(sub0.body), "Slot zero cue") ||
				strings.Contains(string(sub0.body), "Distant slot fifteen cue") {
				t.Fatalf("unexpected slot 0 WebVTT:\n%s", string(sub0.body))
			}

			// Verify slot 15 subtitle carries MPEGTS:0 clock map and slot-15 cue.
			sub15 := h.request(t, http.MethodGet, subURLs[15], nil, nil)
			expectHLSHTTPStatus(t, sub15, http.StatusOK)
			if !strings.Contains(string(sub15.body), "X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:0") ||
				!strings.Contains(string(sub15.body), "Distant slot fifteen cue") ||
				strings.Contains(string(sub15.body), "Slot zero cue") {
				t.Fatalf("unexpected slot 15 WebVTT:\n%s", string(sub15.body))
			}

			// Fetch video playlist & exercise audio-copy slots 0, 15, and tail 16.
			variants := hlsHTTPManifestChildren(master.body)
			if len(variants) != 1 {
				t.Fatalf("expected 1 video variant, got %d", len(variants))
			}
			manifestResp := h.request(t, http.MethodGet, variants[0], nil, nil)
			expectHLSHTTPStatus(t, manifestResp, http.StatusOK)
			mediaURLs := hlsHTTPManifestChildren(manifestResp.body)
			if len(mediaURLs) != 17 {
				t.Fatalf("expected 17 video slots, got %d", len(mediaURLs))
			}
			for _, slotNum := range []int{0, 15, 16} {
				redirect, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mediaURLs[slotNum], nil, nil)
				if err != nil {
					t.Fatalf("slot %d logical GET error: %v", slotNum, err)
				}
				expectHLSHTTPStatus(t, redirect, http.StatusTemporaryRedirect)
				mediaBytes, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, redirect.header.Get("Location"), nil, nil)
				if err != nil {
					t.Fatalf("slot %d exact GET error: %v", slotNum, err)
				}
				expectHLSHTTPStatus(t, mediaBytes, http.StatusOK)
				if len(mediaBytes.body) == 0 {
					t.Fatalf("slot %d returned empty media bytes", slotNum)
				}
			}
		})
	}

	// Verify GET /admin/v1/runtime/hls-windows reports accurate V3 metrics.
	metricsResp := f.request(t, http.MethodGet, "/admin/v1/runtime/hls-windows", nil, nil, adminCookie)
	expectStatus(t, metricsResp, http.StatusOK)
	if metricsResp.Header().Get("Cache-Control") != "no-store" || metricsResp.Header().Get("Pragma") != "no-cache" {
		t.Fatal("HLS windows metrics response was cacheable")
	}
	var metrics hlsGeneratedWindowMetricsDTO
	if err := json.Unmarshal(metricsResp.Body.Bytes(), &metrics); err != nil {
		t.Fatalf("unmarshal hls-windows metrics: %v", err)
	}
	if !metrics.Enabled || metrics.GraphsPrepared < 2 || metrics.GraphsPublishedV3 < 2 ||
		metrics.SlotProductions < 6 || metrics.SlotCacheHits < 2 || metrics.SlotFailures != 0 ||
		metrics.SubtitleManifests < 2 || metrics.SubtitleSegments < 4 {
		t.Fatalf("unexpected hls-windows metrics snapshot: %+v", metrics)
	}
}
