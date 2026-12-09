package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/fmp4"
	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func pipeFMP4TestAVCC() []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

func buildPipeFMP4TestFixtures(t *testing.T, segCount int) ([]byte, []fmp4.StreamFragment) {
	t.Helper()
	initBytes, err := fmp4.BuildInitSegment([]fmp4.TrackConfig{
		{
			TrackID:     1,
			Codec:       fmp4.CodecH264,
			Timescale:   90000,
			Width:       320,
			Height:      180,
			CodecConfig: pipeFMP4TestAVCC(),
		},
	})
	if err != nil {
		t.Fatalf("fmp4.BuildInitSegment: %v", err)
	}
	frags := make([]fmp4.StreamFragment, 0, segCount)
	for i := range segCount {
		segBytes, err := fmp4.BuildMediaSegment(uint32(i+1), []fmp4.SegmentTrack{
			{
				TrackID:             1,
				Codec:               fmp4.CodecH264,
				BaseMediaDecodeTime: uint64(i) * 180000,
				Samples: []fmp4.Sample{
					{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(i)}, Duration: 90000, IsSync: true},
					{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x41, byte(i)}, Duration: 90000, IsSync: false},
				},
			},
		})
		if err != nil {
			t.Fatalf("fmp4.BuildMediaSegment(%d): %v", i+1, err)
		}
		frags = append(frags, fmp4.StreamFragment{
			Sequence:        uint32(i + 1),
			BaseDecodeTime:  uint64(i) * 180000,
			DurationTicks:   180000,
			Timescale:       90000,
			DurationSeconds: 2.0,
			Keyframe:        true,
			Bytes:           segBytes,
		})
	}
	return initBytes, frags
}

type fakePipeFMP4Proc struct {
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
	mu        sync.Mutex
	err       error
}

func newFakePipeFMP4Proc(ctx context.Context, run func(context.Context) error) *fakePipeFMP4Proc {
	runCtx, cancel := context.WithCancel(ctx)
	p := &fakePipeFMP4Proc{
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go func() {
		defer close(p.done)
		defer cancel()
		err := run(runCtx)
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
	}()
	return p
}

func (p *fakePipeFMP4Proc) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(true)
		p.cancel()
	})
	<-p.done
	return nil
}

func (p *fakePipeFMP4Proc) Done() <-chan struct{} { return p.done }

func (p *fakePipeFMP4Proc) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func newPipeFMP4TestServer(t *testing.T, opts hlsPipeFMP4RuntimeOptions) (*Server, *hlsSession, identity.Principal, string) {
	t.Helper()
	cacheDir := t.TempDir()
	pipeRT := newHLSPipeFMP4Runtime(opts)

	ctx, cancel := context.WithCancel(context.Background())
	h := &hlsRuntime{
		ctx:            ctx,
		cancel:         cancel,
		sessions:       make(map[string]*hlsSession),
		byKey:          make(map[hlsKey]*hlsSession),
		byScope:        make(map[transcode.Scope]map[string]*hlsSession),
		byPlay:         make(map[hlsPlayKey]map[string]*hlsSession),
		done:           make(chan struct{}),
		probes:         make(chan struct{}, 2),
		slots:          make(chan struct{}, 64),
		nativeIndex:    hlsruntime.NewNativeIndexCache(),
		nativeSegments: hlsruntime.NewNativeSegmentRing(),
		pipeFMP4:       pipeRT,
	}

	s := &Server{
		version:       "pipe-test-v1",
		cfg:           config.Config{FFmpegPath: "/usr/bin/ffmpeg", Transcoding: config.TranscodingConfig{Enabled: true, CacheDirectory: cacheDir}},
		hls:           h,
		streamSlots:   make(chan struct{}, 16),
		subtitleSlots: make(chan struct{}, 16),
	}
	h.server = s

	principal := identity.Principal{
		User:      identity.User{ID: "user-1", Name: "viewer", Policy: json.RawMessage(`{}`)},
		SessionID: "auth-1",
		Client:    identity.Client{DeviceID: "dev-1"},
		PeerIP:    "127.0.0.1",
	}
	source := library.MediaFile{
		Item: library.Item{
			ID:   "item-pipe-1",
			Type: "Movie",
			Path: "/media/synthetic-movie.mkv",
			Media: &media.Info{
				Container:     "matroska",
				DurationTicks: 60 * media.TicksPerSecond,
				Streams: []media.Stream{
					{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, CodecType: "audio", Codec: "ac3", Channels: 2, SampleRate: 48000},
				},
			},
		},
		SourceID:  "src-1",
		Container: "mkv",
		ETag:      `"etag-pipe-1"`,
	}
	plan := transcode.Plan{
		Container:        "mp4",
		VideoCodec:       "h264",
		VideoBitrate:     2_500_000,
		Width:            1280,
		Height:           720,
		FrameRate:        24,
		AudioCodec:       "aac",
		AudioBitrate:     128_000,
		AudioChannels:    2,
		AudioSampleRate:  48000,
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		DurationTicks:    60 * media.TicksPerSecond,
		SegmentSeconds:   2,
		HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
	}
	scope := transcode.Scope{
		UserID:        principal.User.ID,
		AuthSessionID: principal.SessionID,
		DeviceID:      principal.Client.DeviceID,
		PlaySessionID: "play-1",
		ItemID:        source.Item.ID,
		SourceID:      source.SourceID,
	}

	sessCtx, sessCancel := context.WithCancel(h.ctx)
	session := &hlsSession{
		id:         "pipe-sess-1",
		key:        hlsKey{scope: scope, stamp: source.ETag, plan: plan},
		principal:  principal,
		sourceFile: source,
		accessed:   time.Now(),
		lastAsked:  -1,
		ctx:        sessCtx,
		cancel:     sessCancel,
	}
	h.sessions[session.id] = session
	h.byKey[session.key] = session
	h.byScope[scope] = map[string]*hlsSession{session.id: session}
	h.byPlay[hlsPlayKey{authSessionID: scope.AuthSessionID, playSessionID: scope.PlaySessionID}] = map[string]*hlsSession{session.id: session}

	h.verifyCached = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan, library.MediaFile) (library.MediaFile, error) {
		return source, nil
	}

	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := h.Close(closeCtx); err != nil {
			t.Errorf("hlsRuntime.Close: %v", err)
		}
	})

	return s, session, principal, cacheDir
}

func makePipeArtifactRequest(method, itemID, playlistID, artifact, query string, principal identity.Principal, ticket string) *http.Request {
	target := "/emby/Videos/" + itemID + "/hls2/" + playlistID + "/" + artifact
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(method, target, nil)
	req.SetPathValue("Id", itemID)
	req.SetPathValue("PlaylistId", playlistID)
	req.SetPathValue("Artifact", artifact)
	ctx := context.WithValue(req.Context(), principalKey, principal)
	if ticket != "" {
		ctx = context.WithValue(ctx, mediaTicketAuthContextKey{}, mediaTicketAuthContext{
			token: ticket,
		})
	}
	return req.WithContext(ctx)
}

func TestHLSPipeFMP4EligibilityMatrix(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "")

	validCfg := config.Config{FFmpegPath: "/usr/bin/ffmpeg"}
	basePlan := func() transcode.Plan {
		return transcode.Plan{
			Container:        "mp4",
			VideoCodec:       "h264",
			VideoBitrate:     2_500_000,
			Width:            1280,
			Height:           720,
			FrameRate:        24,
			AudioCodec:       "aac",
			AudioBitrate:     128_000,
			AudioChannels:    2,
			AudioSampleRate:  48000,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationTicks:    60 * media.TicksPerSecond,
			SegmentSeconds:   2,
			HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
		}
	}

	cases := []struct {
		name string
		cfg  config.Config
		plan func() transcode.Plan
		want bool
	}{
		{
			name: "eligible_software_h264_aac",
			cfg:  validCfg,
			plan: basePlan,
			want: true,
		},
		{
			name: "eligible_software_hevc_aac",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCodec = "hevc"
				return p
			},
			want: true,
		},
		{
			name: "eligible_vaapi_fmp4_transcode",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.Hardware = transcode.Hardware{Decode: "vaapi", Encode: "vaapi", Device: "/dev/dri/renderD128"}
				return p
			},
			want: true,
		},
		{
			name: "eligible_copy_video_and_opus_copy_audio",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCodec = "copy"
				p.VideoCopyCodec = "h264"
				p.Width, p.Height, p.FrameRate, p.VideoBitrate = 0, 0, 0, 0
				p.AudioCodec = "copy"
				p.AudioCopyCodec = "opus"
				p.AudioBitrate, p.AudioChannels, p.AudioSampleRate = 0, 0, 0
				return p
			},
			want: true,
		},
		{
			name: "eligible_audio_only_aac",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoStreamIndex = -1
				p.VideoCodec = ""
				p.Width, p.Height, p.FrameRate, p.VideoBitrate = 0, 0, 0, 0
				return p
			},
			want: true,
		},
		{
			name: "ineligible_empty_ffmpeg_path",
			cfg:  config.Config{},
			plan: basePlan,
			want: false,
		},
		{
			name: "ineligible_mpegts_segment_type",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.Container = "ts"
				p.HLS.SegmentType = "mpegts"
				return p
			},
			want: false,
		},
		{
			name: "ineligible_subtitle_burn_in",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "subrip", StreamIndex: 2}
				return p
			},
			want: false,
		},
		{
			name: "ineligible_hls_manifest_subtitles",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.Subtitles = transcode.HLSSubtitlePlan{Count: 1}
				return p
			},
			want: false,
		},
		{
			name: "ineligible_multi_rendition_abr",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.RenditionCount = 2
				return p
			},
			want: false,
		},
		{
			name: "ineligible_hdr_vulkan_tonemap",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoFilters = transcode.VideoFilters{
					Backend:         "vulkan",
					ToneMap:         "hdr10",
					SourceBitDepth:  10,
					SourceTransfer:  "smpte2084",
					SourcePrimaries: "bt2020",
					SourceMatrix:    "bt2020nc",
					SourceRange:     "tv",
				}
				return p
			},
			want: false,
		},
		{
			name: "ineligible_deinterlace",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoFilters = transcode.VideoFilters{Deinterlace: "auto"}
				return p
			},
			want: false,
		},
		{
			name: "ineligible_generated_window",
			cfg:  validCfg,
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.Window = transcode.HLSWindow{EndTicks: 6 * media.TicksPerSecond, StartNumber: 0}
				return p
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hlsPipeFMP4Eligible(tc.cfg, tc.plan()); got != tc.want {
				t.Fatalf("hlsPipeFMP4Eligible(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	// Verify environment toggle values disable pipe fMP4 cleanly.
	for _, disabledVal := range []string{"false", "0", "off", "no", "FALSE", " Off "} {
		t.Run("env_disabled_"+strings.TrimSpace(disabledVal), func(t *testing.T) {
			t.Setenv(hlsPipeFMP4EnvVar, disabledVal)
			if hlsPipeFMP4Eligible(validCfg, basePlan()) {
				t.Fatalf("expected GOBY_HLS_PIPE_FMP4=%q to disable pipe fMP4", disabledVal)
			}
		})
	}
}

func TestHLSPipeFMP4EndToEndHTTPZeroDiskAndTicketPreserved(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	initBytes, frags := buildPipeFMP4TestFixtures(t, 3)
	var starts atomic.Int32
	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		starts.Add(1)
		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			if err := sink.PublishInit(initBytes); err != nil {
				return err
			}
			for _, frag := range frags {
				if err := sink.PublishFragment(frag); err != nil {
					return err
				}
			}
			sink.Finish(nil)
			return nil
		}), nil
	}

	s, session, principal, cacheDir := newPipeFMP4TestServer(t, hlsPipeFMP4RuntimeOptions{starter: starter})
	handler := s.hlsArtifactWithPipeFMP4(false)

	const ticket = "signed-ticket-payload.mac"
	query := "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1&goby_ticket=" + ticket

	// 1. Request main.m3u8 with ticket auth.
	plRec := httptest.NewRecorder()
	plReq := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "main.m3u8", query, principal, ticket)
	handler(plRec, plReq)
	if plRec.Code != http.StatusOK {
		t.Fatalf("main.m3u8 status = %d, want 200 (body=%s)", plRec.Code, plRec.Body.String())
	}
	if ct := plRec.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Fatalf("main.m3u8 Content-Type = %q", ct)
	}
	playlist := plRec.Body.String()
	for _, needle := range []string{
		"#EXTM3U\n",
		"#EXT-X-VERSION:7\n",
		"#EXT-X-MEDIA-SEQUENCE:0\n",
		`/emby/Videos/item-pipe-1/hls2/pipe-sess-1/init.mp4?`,
		`/emby/Videos/item-pipe-1/hls2/pipe-sess-1/seg0.m4s?`,
		"goby_ticket=" + ticket,
	} {
		if !strings.Contains(playlist, needle) {
			t.Fatalf("playlist missing %q:\n%s", needle, playlist)
		}
	}
	if strings.Contains(playlist, "api_key=") {
		t.Fatalf("ticket-authenticated playlist must never leak api_key:\n%s", playlist)
	}

	// Also verify live.m3u8 alias returns 200 without restarting producer.
	liveRec := httptest.NewRecorder()
	liveReq := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "live.m3u8", query, principal, ticket)
	handler(liveRec, liveReq)
	if liveRec.Code != http.StatusOK {
		t.Fatalf("live.m3u8 status = %d, want 200", liveRec.Code)
	}
	if starts.Load() != 1 {
		t.Fatalf("expected 1 pipe producer start, got %d", starts.Load())
	}

	// 2. Request init.mp4 from RAM.
	initRec := httptest.NewRecorder()
	initReq := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "init.mp4", query, principal, ticket)
	handler(initRec, initReq)
	if initRec.Code != http.StatusOK {
		t.Fatalf("init.mp4 status = %d, want 200", initRec.Code)
	}
	if got := initRec.Header().Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("init.mp4 Content-Type = %q, want video/mp4", got)
	}
	if got := initRec.Header().Get("Cache-Control"); got != "private, max-age=60" {
		t.Fatalf("init.mp4 Cache-Control = %q, want private, max-age=60", got)
	}
	if !bytes.Equal(initRec.Body.Bytes(), initBytes) {
		t.Fatalf("init.mp4 payload mismatch: got %d bytes, want %d", initRec.Body.Len(), len(initBytes))
	}
	if boxes := topLevelMP4BoxTypes(t, initRec.Body.Bytes()); len(boxes) != 2 || boxes[0] != "ftyp" || boxes[1] != "moov" {
		t.Fatalf("init.mp4 top-level boxes = %v, want [ftyp moov]", boxes)
	}

	// 3. Request seg0.m4s, seg1.m4s, seg2.m4s (and numeric 0.m4s alias).
	for i, frag := range frags {
		name := fmt.Sprintf("seg%d.m4s", i)
		segRec := httptest.NewRecorder()
		segReq := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, name, query, principal, ticket)
		handler(segRec, segReq)
		if segRec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", name, segRec.Code)
		}
		if got := segRec.Header().Get("Content-Type"); got != "video/iso.segment" {
			t.Fatalf("%s Content-Type = %q, want video/iso.segment", name, got)
		}
		if !bytes.Equal(segRec.Body.Bytes(), frag.Bytes) {
			t.Fatalf("%s payload mismatch", name)
		}
		if boxes := topLevelMP4BoxTypes(t, segRec.Body.Bytes()); len(boxes) != 3 || boxes[0] != "styp" || boxes[1] != "moof" || boxes[2] != "mdat" {
			t.Fatalf("%s boxes = %v, want [styp moof mdat]", name, boxes)
		}
	}

	// Numeric <N>.m4s alias.
	numRec := httptest.NewRecorder()
	numReq := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "1.m4s", query, principal, ticket)
	handler(numRec, numReq)
	if numRec.Code != http.StatusOK || !bytes.Equal(numRec.Body.Bytes(), frags[1].Bytes) {
		t.Fatalf("1.m4s status=%d len=%d, want 200/%d", numRec.Code, numRec.Body.Len(), len(frags[1].Bytes))
	}

	// Request beyond clean EOF returns 404 Not Found.
	eofRec := httptest.NewRecorder()
	eofReq := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "seg99.m4s", query, principal, ticket)
	handler(eofRec, eofReq)
	if eofRec.Code != http.StatusNotFound {
		t.Fatalf("seg99.m4s after EOF status = %d, want 404", eofRec.Code)
	}

	// 4. Verify ZERO temporary files were created in the transcode cache dir.
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("os.ReadDir(%s): %v", cacheDir, err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected ZERO files in transcode cache dir, found %d", len(entries))
	}

	// 5. Verify OpenMetrics export contains all goby_hls_pipe_fmp4_* lines with exact counts.
	metrics := s.renderOpenMetrics()
	expectedBytes := len(initBytes) + len(frags[0].Bytes) + len(frags[1].Bytes) + len(frags[2].Bytes) + len(frags[1].Bytes)
	for _, needle := range []string{
		"goby_hls_pipe_fmp4_sessions_started_total 1\n",
		"goby_hls_pipe_fmp4_sessions_active 1\n",
		"goby_hls_pipe_fmp4_init_served_total 1\n",
		"goby_hls_pipe_fmp4_segments_served_total 4\n",
		"goby_hls_pipe_fmp4_fallbacks_total 0\n",
		fmt.Sprintf("goby_hls_pipe_fmp4_bytes_served_total %d\n", expectedBytes),
	} {
		if !strings.Contains(metrics, needle) {
			t.Fatalf("OpenMetrics missing %q", needle)
		}
	}
}

func TestHLSPipeFMP4ConcurrentClientsWakeImmediately(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	initBytes, frags := buildPipeFMP4TestFixtures(t, 2)
	releaseSeg1 := make(chan struct{})

	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			_ = sink.PublishInit(initBytes)
			_ = sink.PublishFragment(frags[0])
			select {
			case <-releaseSeg1:
				_ = sink.PublishFragment(frags[1])
				sink.Finish(nil)
				return nil
			case <-runCtx.Done():
				sink.Finish(runCtx.Err())
				return runCtx.Err()
			}
		}), nil
	}

	s, session, principal, _ := newPipeFMP4TestServer(t, hlsPipeFMP4RuntimeOptions{starter: starter})
	handler := s.hlsArtifactWithPipeFMP4(false)
	query := "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1"

	// Prime session with main.m3u8 (seg0 is already published).
	plRec := httptest.NewRecorder()
	handler(plRec, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "main.m3u8", query, principal, ""))
	if plRec.Code != http.StatusOK {
		t.Fatalf("main.m3u8 status = %d", plRec.Code)
	}

	// Launch 4 concurrent clients waiting on seg1.m4s before it is published.
	const clients = 4
	results := make([]*httptest.ResponseRecorder, clients)
	var wg sync.WaitGroup
	started := make(chan struct{}, clients)
	for i := range clients {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			started <- struct{}{}
			rec := httptest.NewRecorder()
			req := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "seg1.m4s", query, principal, "")
			handler(rec, req)
			results[idx] = rec
		}(i)
	}
	for range clients {
		<-started
	}
	time.Sleep(25 * time.Millisecond)

	// Publish seg1 and verify all clients wake immediately.
	publishAt := time.Now()
	close(releaseSeg1)
	wg.Wait()
	if elapsed := time.Since(publishAt); elapsed > 2*time.Second {
		t.Fatalf("concurrent clients took too long to wake: %v", elapsed)
	}

	for i, rec := range results {
		if rec.Code != http.StatusOK {
			t.Fatalf("client[%d] status = %d, want 200", i, rec.Code)
		}
		if !bytes.Equal(rec.Body.Bytes(), frags[1].Bytes) {
			t.Fatalf("client[%d] seg1 payload mismatch", i)
		}
	}
}

func TestHLSPipeFMP4EvictedSegmentReturns410Gone(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	initBytes, frags := buildPipeFMP4TestFixtures(t, 4)
	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			_ = sink.PublishInit(initBytes)
			for _, frag := range frags {
				_ = sink.PublishFragment(frag)
			}
			sink.Finish(nil)
			return nil
		}), nil
	}

	// Retain only 2 segments so segments 0 and 1 are evicted once 2 and 3 are published.
	s, session, principal, _ := newPipeFMP4TestServer(t, hlsPipeFMP4RuntimeOptions{
		ringOpts: hlsruntime.LiveSegmentRingOptions{MaxSegments: 2},
		starter:  starter,
	})
	handler := s.hlsArtifactWithPipeFMP4(false)
	query := "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1"

	// Trigger producer start via init.mp4 and wait for all 4 fragments to finish.
	initRec := httptest.NewRecorder()
	handler(initRec, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "init.mp4", query, principal, ""))
	if initRec.Code != http.StatusOK {
		t.Fatalf("init.mp4 status = %d", initRec.Code)
	}
	// Wait until seg3 is available (which guarantees seg0 and seg1 have been evicted).
	seg3Rec := httptest.NewRecorder()
	handler(seg3Rec, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "seg3.m4s", query, principal, ""))
	if seg3Rec.Code != http.StatusOK {
		t.Fatalf("seg3.m4s status = %d, want 200", seg3Rec.Code)
	}

	// Request evicted seg0.m4s -> 410 Gone.
	evictedRec := httptest.NewRecorder()
	handler(evictedRec, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "seg0.m4s", query, principal, ""))
	if evictedRec.Code != http.StatusGone {
		t.Fatalf("evicted seg0.m4s status = %d, want 410 Gone (body=%s)", evictedRec.Code, evictedRec.Body.String())
	}
}

func TestHLSPipeFMP4SeekReplacesProducerAndStreamErrorReturns502(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	initBytes, frags := buildPipeFMP4TestFixtures(t, 2)
	var mu sync.Mutex
	var specs []transcode.PipeFMP4Spec
	var firstCanceled atomic.Bool

	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		mu.Lock()
		specs = append(specs, spec)
		callNum := len(specs)
		mu.Unlock()

		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			if callNum == 1 {
				_ = sink.PublishInit(initBytes)
				_ = sink.PublishFragment(frags[0])
				<-runCtx.Done()
				firstCanceled.Store(true)
				sink.Finish(runCtx.Err())
				return runCtx.Err()
			}
			if callNum == 2 {
				_ = sink.PublishInit(initBytes)
				_ = sink.PublishFragment(frags[1])
				sink.Finish(errors.New("simulated encoder crash"))
				return errors.New("simulated encoder crash")
			}
			sink.Finish(nil)
			return nil
		}), nil
	}

	s, session, principal, _ := newPipeFMP4TestServer(t, hlsPipeFMP4RuntimeOptions{starter: starter})
	handler := s.hlsArtifactWithPipeFMP4(false)

	// Start at t=0.
	rec1 := httptest.NewRecorder()
	handler(rec1, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "main.m3u8", "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1&StartTimeTicks=0", principal, ""))
	if rec1.Code != http.StatusOK {
		t.Fatalf("initial main.m3u8 status = %d", rec1.Code)
	}

	// Seek to t=30s -> must close old producer and start fresh ring at StartSeconds=30.
	rec2 := httptest.NewRecorder()
	handler(rec2, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "main.m3u8", "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1&StartTimeTicks=300000000", principal, ""))
	if rec2.Code != http.StatusOK {
		t.Fatalf("seek main.m3u8 status = %d", rec2.Code)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !firstCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !firstCanceled.Load() {
		t.Fatal("expected seek to cancel and close prior pipe producer")
	}

	mu.Lock()
	if len(specs) != 2 || specs[0].StartSeconds != 0 || specs[1].StartSeconds != 30 {
		t.Fatalf("unexpected specs after seek: %+v", specs)
	}
	mu.Unlock()

	// Segment beyond the crashed producer's published fragment -> 502 Bad Gateway.
	errRec := httptest.NewRecorder()
	handler(errRec, makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "seg5.m4s", "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1&StartTimeTicks=300000000", principal, ""))
	if errRec.Code != http.StatusBadGateway {
		t.Fatalf("seg5.m4s after producer failure status = %d, want 502", errRec.Code)
	}
}

func TestHLSPipeFMP4MaxSessionsReturns503AndCloseCancelsCleanly(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	initBytes, frags := buildPipeFMP4TestFixtures(t, 1)
	var activeProducers atomic.Int32

	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		activeProducers.Add(1)
		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			defer activeProducers.Add(-1)
			_ = sink.PublishInit(initBytes)
			_ = sink.PublishFragment(frags[0])
			<-runCtx.Done()
			sink.Finish(runCtx.Err())
			return runCtx.Err()
		}), nil
	}

	goroutinesBefore := runtime.NumGoroutine()
	s, session1, principal, _ := newPipeFMP4TestServer(t, hlsPipeFMP4RuntimeOptions{
		maxSessions:  1,
		idleTTL:      60 * time.Second,
		reapInterval: 50 * time.Millisecond,
		starter:      starter,
	})

	// Register a second distinct HLS session with a different PlaySessionID.
	scope2 := session1.key.scope
	scope2.PlaySessionID = "play-2"
	sess2Ctx, sess2Cancel := context.WithCancel(s.hls.ctx)
	session2 := &hlsSession{
		id:         "pipe-sess-2",
		key:        hlsKey{scope: scope2, stamp: session1.key.stamp, plan: session1.key.plan},
		principal:  principal,
		sourceFile: session1.sourceFile,
		accessed:   time.Now(),
		lastAsked:  -1,
		ctx:        sess2Ctx,
		cancel:     sess2Cancel,
	}
	s.hls.sessions[session2.id] = session2

	handler := s.hlsArtifactWithPipeFMP4(false)

	// Session 1 occupies the single pipe slot.
	rec1 := httptest.NewRecorder()
	handler(rec1, makePipeArtifactRequest(http.MethodGet, session1.key.scope.ItemID, session1.id, "main.m3u8", "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1", principal, ""))
	if rec1.Code != http.StatusOK {
		t.Fatalf("session1 status = %d, want 200", rec1.Code)
	}

	// Session 2 hits maxSessions=1 -> 503 Service Unavailable.
	rec2 := httptest.NewRecorder()
	handler(rec2, makePipeArtifactRequest(http.MethodGet, session2.key.scope.ItemID, session2.id, "main.m3u8", "PlaySessionId=play-2&MediaSourceId=src-1&DeviceId=dev-1", principal, ""))
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("saturated session2 status = %d, want 503", rec2.Code)
	}

	// Closing hlsRuntime cancels and reaps all producers with zero leaks.
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.hls.Close(closeCtx); err != nil {
		t.Fatalf("hlsRuntime.Close: %v", err)
	}
	if got := activeProducers.Load(); got != 0 {
		t.Fatalf("active producers after Close = %d, want 0", got)
	}
	if snap := s.hls.pipeFMP4Metrics(); snap.SessionsActive != 0 {
		t.Fatalf("SessionsActive after Close = %d, want 0", snap.SessionsActive)
	}

	// Allow runtime scheduler a brief settle window and confirm no goroutine leak.
	time.Sleep(25 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > goroutinesBefore+4 {
		t.Fatalf("goroutine count grew from %d to %d after Close", goroutinesBefore, after)
	}
}

func TestHLSPipeFMP4IdleReaperClosesExpiredSessions(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	initBytes, frags := buildPipeFMP4TestFixtures(t, 1)
	var closed atomic.Bool

	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			_ = sink.PublishInit(initBytes)
			_ = sink.PublishFragment(frags[0])
			<-runCtx.Done()
			closed.Store(true)
			sink.Finish(runCtx.Err())
			return runCtx.Err()
		}), nil
	}

	rt := newHLSPipeFMP4Runtime(hlsPipeFMP4RuntimeOptions{
		idleTTL:      40 * time.Millisecond,
		reapInterval: 15 * time.Millisecond,
		starter:      starter,
	})
	defer func() { _ = rt.Close(context.Background()) }()

	spec := transcode.PipeFMP4Spec{
		InputPath:        "/media/idle.mkv",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		VideoCodec:       "h264",
		AudioCodec:       "aac",
		SegmentSeconds:   2,
	}
	if _, err := rt.ensureSession(context.Background(), "idle-key", "a1", "p1", "/usr/bin/ffmpeg", spec, 0, true, "sig1", true); err != nil {
		t.Fatalf("ensureSession: %v", err)
	}
	if rt.metrics().SessionsActive != 1 {
		t.Fatalf("SessionsActive = %d, want 1", rt.metrics().SessionsActive)
	}

	deadline := time.Now().Add(2 * time.Second)
	for (!closed.Load() || rt.metrics().SessionsActive != 0) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !closed.Load() || rt.metrics().SessionsActive != 0 {
		t.Fatalf("idle reaper did not close session: closed=%v active=%d", closed.Load(), rt.metrics().SessionsActive)
	}
}

func TestHLSPipeFMP4DeniedAuthorizationNeverStartsProducer(t *testing.T) {
	t.Setenv(hlsPipeFMP4EnvVar, "true")

	var starts atomic.Int32
	starter := func(ctx context.Context, ffmpegPath string, spec transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
		starts.Add(1)
		return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
			<-runCtx.Done()
			return runCtx.Err()
		}), nil
	}

	s, session, principal, _ := newPipeFMP4TestServer(t, hlsPipeFMP4RuntimeOptions{starter: starter})
	s.hls.verifyCached = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan, library.MediaFile) (library.MediaFile, error) {
		return library.MediaFile{}, library.ErrForbidden
	}

	handler := s.hlsArtifactWithPipeFMP4(false)
	rec := httptest.NewRecorder()
	req := makePipeArtifactRequest(http.MethodGet, session.key.scope.ItemID, session.id, "main.m3u8", "PlaySessionId=play-1&MediaSourceId=src-1&DeviceId=dev-1", principal, "")
	handler(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("denied auth status = %d, want 403", rec.Code)
	}
	if starts.Load() != 0 {
		t.Fatalf("pipe producer started despite authorization denial: starts=%d", starts.Load())
	}
}

