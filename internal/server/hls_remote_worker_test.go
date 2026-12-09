package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
	"github.com/moooyo/goby/internal/workerproto"
	"github.com/moooyo/goby/internal/workerruntime"
)

type hlsRemoteWorkerTestFixture struct {
	srv       *Server
	signer    *workerproto.Signer
	session   *hlsSession
	principal identity.Principal
	mux       *http.ServeMux
	sourceF   string
}

func newHLSRemoteWorkerTestFixture(
	t *testing.T,
	remoteOpts hlsRemoteWorkerRuntimeOptions,
	pipeOpts hlsPipeFMP4RuntimeOptions,
) *hlsRemoteWorkerTestFixture {
	t.Helper()

	rw, err := newRemoteWorkerRuntimeWithOptions(testWorkerSharedSecret, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("newRemoteWorkerRuntimeWithOptions: %v", err)
	}
	tickets, err := newMediaTicketSigner()
	if err != nil {
		t.Fatalf("newMediaTicketSigner: %v", err)
	}

	if remoteOpts.pollInterval <= 0 {
		remoteOpts.pollInterval = 15 * time.Millisecond
	}
	remoteRT := newHLSRemoteWorkerRuntime(remoteOpts)
	pipeRT := newHLSPipeFMP4Runtime(pipeOpts)

	// Create a real temporary media file so h.verify can return an open *os.File
	// for full hlsPlaylist() execution without touching any external paths.
	mediaDir := t.TempDir()
	sourcePath := filepath.Join(mediaDir, "synthetic-movie.mkv")
	if err := os.WriteFile(sourcePath, []byte("synthetic-source-media-bytes"), 0600); err != nil {
		t.Fatalf("write synthetic media: %v", err)
	}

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
		remoteWorker:   remoteRT,
	}

	s := &Server{
		version: "remote-hls-test-v1",
		cfg: config.Config{
			ListenAddress: ":8096",
			PublicURL:     "http://goby-dataplane.internal:8096",
			FFmpegPath:    "/usr/bin/ffmpeg",
			Transcoding: config.TranscodingConfig{
				Enabled:        true,
				CacheDirectory: t.TempDir(),
			},
		},
		hls:           h,
		remoteWorkers: rw,
		mediaTickets:  tickets,
		streamSlots:   make(chan struct{}, 16),
		subtitleSlots: make(chan struct{}, 16),
	}
	h.server = s

	principal := identity.Principal{
		User:      identity.User{ID: "user-remote-1", Name: "viewer", Policy: json.RawMessage(`{}`)},
		SessionID: "auth-remote-1",
		Client:    identity.Client{DeviceID: "dev-remote-1"},
		PeerIP:    "127.0.0.1",
	}

	tickets.resolveSession = func(_ context.Context, sessionID, userID, _ string) (identity.Principal, error) {
		if sessionID == principal.SessionID && userID == principal.User.ID {
			return principal, nil
		}
		return identity.Principal{}, identity.ErrUnauthorized
	}

	source := library.MediaFile{
		Item: library.Item{
			ID:   "item-remote-42",
			Type: "Movie",
			Path: sourcePath,
			Media: &media.Info{
				Container:     "matroska",
				DurationTicks: 60 * media.TicksPerSecond,
				Streams: []media.Stream{
					{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, CodecType: "audio", Codec: "ac3", Channels: 2, SampleRate: 48000},
				},
			},
		},
		SourceID:  "src-remote-1",
		Container: "mkv",
		ETag:      `"etag-remote-42"`,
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
		SegmentSeconds:   3,
		HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
	}

	scope := transcode.Scope{
		UserID:        principal.User.ID,
		AuthSessionID: principal.SessionID,
		DeviceID:      principal.Client.DeviceID,
		PlaySessionID: "play-remote-1",
		ItemID:        source.Item.ID,
		SourceID:      source.SourceID,
	}

	sessCtx, sessCancel := context.WithCancel(h.ctx)
	session := &hlsSession{
		id:         "remote-sess-1",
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

	h.verify = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan) (*os.File, library.MediaFile, error) {
		f, openErr := os.Open(sourcePath)
		if openErr != nil {
			return nil, library.MediaFile{}, openErr
		}
		return f, source, nil
	}
	h.verifyCached = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan, library.MediaFile) (library.MediaFile, error) {
		return source, nil
	}

	mux := http.NewServeMux()
	s.registerHLSRoutes(mux)

	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := h.Close(closeCtx); err != nil {
			t.Errorf("hlsRuntime.Close: %v", err)
		}
	})

	return &hlsRemoteWorkerTestFixture{
		srv:       s,
		signer:    rw.signer,
		session:   session,
		principal: principal,
		mux:       mux,
		sourceF:   sourcePath,
	}
}

func (f *hlsRemoteWorkerTestFixture) issuePlaylistTicket(t *testing.T) string {
	t.Helper()
	ticket, err := f.srv.mediaTickets.Issue(MediaTicketClaims{
		SessionID:  f.principal.SessionID,
		UserID:     f.principal.User.ID,
		ItemID:     f.session.key.scope.ItemID,
		PathPrefix: "/emby/Videos/" + f.session.key.scope.ItemID + "/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("mediaTickets.Issue: %v", err)
	}
	return ticket
}

func extractRewrittenPlaylistURIs(playlist string) (initURI string, segURIs []string) {
	for _, rawLine := range strings.Split(playlist, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			const needle = `URI="`
			if idx := strings.Index(line, needle); idx >= 0 {
				rest := line[idx+len(needle):]
				if end := strings.IndexByte(rest, '"'); end >= 0 {
					initURI = rest[:end]
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		segURIs = append(segURIs, line)
	}
	return initURI, segURIs
}

func TestHLSRemoteWorkerEndToEndMultiNode(t *testing.T) {
	t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")
	t.Setenv(hlsWorkerSourceBaseURLEnvVar, "http://goby-dataplane.internal:8096")

	fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{})

	initBytes, frags := buildPipeFMP4TestFixtures(t, 2)
	seg0Bytes := frags[0].Bytes
	seg1Bytes := frags[1].Bytes

	workerM3U8 := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:3",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		`#EXT-X-MAP:URI="init.mp4"`,
		"#EXTINF:3.000000,",
		"seg00000.m4s",
		"#EXTINF:3.000000,",
		"seg00001.m4s",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")

	var (
		capturedMu  sync.Mutex
		capturedReq workerproto.JobDispatchRequest
		execCalls   atomic.Int32
	)

	caps := workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
		Encoders:         []string{"h264_vaapi", "libx264"},
		Decoders:         []string{"h264", "hevc"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 2,
	}

	node := startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-hls-gpu-1", caps, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		execCalls.Add(1)
		capturedMu.Lock()
		capturedReq = req
		capturedMu.Unlock()

		// Verify the dispatched TranscodePlan uses hls_fmp4 output mode.
		var plan workerruntime.TranscodePlan
		if err := json.Unmarshal(req.PlanJSON, &plan); err != nil {
			return fmt.Errorf("unmarshal PlanJSON: %w", err)
		}
		if plan.OutputMode != workerruntime.TranscodeOutputModeHLSFMP4 {
			return fmt.Errorf("PlanJSON output_mode = %q, want hls_fmp4", plan.OutputMode)
		}
		if plan.SegmentSeconds != 3 {
			return fmt.Errorf("PlanJSON segment_seconds = %d, want 3", plan.SegmentSeconds)
		}

		if err := os.WriteFile(filepath.Join(artifactDir, "init.mp4"), initBytes, 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(artifactDir, "seg00000.m4s"), seg0Bytes, 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(artifactDir, "seg00001.m4s"), seg1Bytes, 0600); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(artifactDir, "main.m3u8"), []byte(workerM3U8), 0600); err != nil {
			return err
		}
		progress(100)
		return nil
	})

	// 1. Request GET /emby/Videos/{Id}/main.m3u8 authenticated via ?goby_ticket.
	entryTicket := fx.issuePlaylistTicket(t)
	mainURL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&goby_ticket=%s",
		fx.session.key.scope.ItemID,
		fx.session.id,
		fx.session.key.scope.PlaySessionID,
		fx.session.key.scope.SourceID,
		fx.session.key.scope.DeviceID,
		url.QueryEscape(entryTicket),
	)
	mainReq := httptest.NewRequest(http.MethodGet, mainURL, nil)
	mainRec := httptest.NewRecorder()
	fx.mux.ServeHTTP(mainRec, mainReq)

	if mainRec.Code != http.StatusOK {
		t.Fatalf("GET main.m3u8 status = %d, want 200 (body=%s)", mainRec.Code, mainRec.Body.String())
	}
	if ct := mainRec.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Fatalf("main.m3u8 Content-Type = %q, want application/vnd.apple.mpegurl", ct)
	}

	playlistBody := mainRec.Body.String()
	if strings.Contains(strings.ToLower(playlistBody), "api_key") {
		t.Fatalf("rewritten playlist leaked api_key:\n%s", playlistBody)
	}
	if !strings.Contains(playlistBody, "#EXT-X-VERSION:7") {
		t.Fatalf("expected HLS v7 playlist, got:\n%s", playlistBody)
	}

	initURI, segURIs := extractRewrittenPlaylistURIs(playlistBody)
	expectedPrefix := "/emby/Videos/" + fx.session.key.scope.ItemID + "/hls2/" + fx.session.id + "/"
	if !strings.HasPrefix(initURI, expectedPrefix+"init.mp4?") || !strings.Contains(initURI, "goby_ticket=") {
		t.Fatalf("unexpected rewritten init URI: %q", initURI)
	}
	if len(segURIs) != 2 {
		t.Fatalf("expected 2 rewritten segments, got %d: %v", len(segURIs), segURIs)
	}
	if !strings.HasPrefix(segURIs[0], expectedPrefix+"seg00000.m4s?") || !strings.Contains(segURIs[0], "goby_ticket=") {
		t.Fatalf("unexpected rewritten seg0 URI: %q", segURIs[0])
	}
	if !strings.HasPrefix(segURIs[1], expectedPrefix+"seg00001.m4s?") || !strings.Contains(segURIs[1], "goby_ticket=") {
		t.Fatalf("unexpected rewritten seg1 URI: %q", segURIs[1])
	}

	// Verify the worker received a signed SourceURL with scoped ?goby_ticket and ZERO api_key.
	capturedMu.Lock()
	gotReq := capturedReq
	capturedMu.Unlock()
	if strings.Contains(strings.ToLower(gotReq.SourceURL), "api_key") {
		t.Fatalf("worker SourceURL leaked api_key: %q", gotReq.SourceURL)
	}
	parsedSrc, err := url.Parse(gotReq.SourceURL)
	if err != nil {
		t.Fatalf("url.Parse(SourceURL): %v", err)
	}
	if parsedSrc.Path != "/emby/Videos/"+fx.session.key.scope.ItemID+"/stream" {
		t.Fatalf("worker SourceURL path = %q, want /emby/Videos/%s/stream", parsedSrc.Path, fx.session.key.scope.ItemID)
	}
	srcTicket := parsedSrc.Query().Get(MediaTicketQueryParam)
	if srcTicket == "" || srcTicket != gotReq.SourceTicket {
		t.Fatalf("worker SourceURL missing valid goby_ticket: url=%q ticket=%q", gotReq.SourceURL, gotReq.SourceTicket)
	}
	if _, err := fx.srv.mediaTickets.VerifyPath(srcTicket, parsedSrc.Path, time.Now().UTC()); err != nil {
		t.Fatalf("worker source goby_ticket failed verification: %v", err)
	}
	if gotReq.RequiredBackend != workerproto.BackendVAAPI || gotReq.RequiredEncoder != "h264_vaapi" {
		t.Fatalf("worker required capability = (%q, %q), want (vaapi, h264_vaapi)", gotReq.RequiredBackend, gotReq.RequiredEncoder)
	}

	// 2. Request init.mp4 and seg00000.m4s directly using the rewritten URLs.
	initRec := httptest.NewRecorder()
	fx.mux.ServeHTTP(initRec, httptest.NewRequest(http.MethodGet, initURI, nil))
	if initRec.Code != http.StatusOK {
		t.Fatalf("GET init.mp4 status = %d, want 200 (body=%s)", initRec.Code, initRec.Body.String())
	}
	if ct := initRec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("init.mp4 Content-Type = %q, want video/mp4", ct)
	}
	if !bytes.Equal(initRec.Body.Bytes(), initBytes) {
		t.Fatalf("init.mp4 payload mismatch: got %d bytes, want %d", initRec.Body.Len(), len(initBytes))
	}

	seg0Rec := httptest.NewRecorder()
	fx.mux.ServeHTTP(seg0Rec, httptest.NewRequest(http.MethodGet, segURIs[0], nil))
	if seg0Rec.Code != http.StatusOK {
		t.Fatalf("GET seg00000.m4s status = %d, want 200 (body=%s)", seg0Rec.Code, seg0Rec.Body.String())
	}
	if ct := seg0Rec.Header().Get("Content-Type"); ct != "video/iso.segment" {
		t.Fatalf("seg00000.m4s Content-Type = %q, want video/iso.segment", ct)
	}
	if !bytes.Equal(seg0Rec.Body.Bytes(), seg0Bytes) {
		t.Fatalf("seg00000.m4s payload mismatch: got %d bytes, want %d", seg0Rec.Body.Len(), len(seg0Bytes))
	}

	// 3. Repeated request for init.mp4 and seg00000.m4s should serve from per-session RAM cache
	// without re-dispatching or failing even if the remote worker is closed.
	node.httpSrv.Close()
	cachedInitRec := httptest.NewRecorder()
	fx.mux.ServeHTTP(cachedInitRec, httptest.NewRequest(http.MethodGet, initURI, nil))
	if cachedInitRec.Code != http.StatusOK || !bytes.Equal(cachedInitRec.Body.Bytes(), initBytes) {
		t.Fatalf("cached init.mp4 failed after worker closed: status=%d len=%d", cachedInitRec.Code, cachedInitRec.Body.Len())
	}
	cachedSegRec := httptest.NewRecorder()
	fx.mux.ServeHTTP(cachedSegRec, httptest.NewRequest(http.MethodGet, segURIs[0], nil))
	if cachedSegRec.Code != http.StatusOK || !bytes.Equal(cachedSegRec.Body.Bytes(), seg0Bytes) {
		t.Fatalf("cached seg00000.m4s failed after worker closed: status=%d len=%d", cachedSegRec.Code, cachedSegRec.Body.Len())
	}

	if got := execCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 remote worker execution, got %d", got)
	}

	m := fx.srv.hls.remoteWorkerMetrics()
	if m.Dispatched != 1 || m.Active != 1 || m.ArtifactsServed != 4 || m.Fallbacks != 0 || m.Errors != 0 {
		t.Fatalf("unexpected remote worker metrics: %+v", m)
	}
}

func TestHLSRemoteWorkerFallbackToLocalPipeFMP4(t *testing.T) {
	initBytes, frags := buildPipeFMP4TestFixtures(t, 2)

	makePipeStarter := func(starts *atomic.Int32) pipeFMP4Starter {
		return func(ctx context.Context, _ string, _ transcode.PipeFMP4Spec, sink transcode.PipeFMP4Sink) (pipeFMP4Process, error) {
			starts.Add(1)
			return newFakePipeFMP4Proc(ctx, func(runCtx context.Context) error {
				_ = sink.PublishInit(initBytes)
				for _, frag := range frags {
					_ = sink.PublishFragment(frag)
				}
				sink.Finish(nil)
				return nil
			}), nil
		}
	}

	t.Run("no matching remote worker falls back cleanly to local pipeFMP4", func(t *testing.T) {
		t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")
		t.Setenv(hlsPipeFMP4EnvVar, "true")

		var pipeStarts atomic.Int32
		fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{
			starter: makePipeStarter(&pipeStarts),
		})
		// Plan requires NVENC, but only a software-only worker is registered.
		fx.session.key.plan.Hardware.Encode = "nvenc"
		startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-cpu-only", workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			Encoders:         []string{"libx264"},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 1,
		}, func(context.Context, workerproto.JobDispatchRequest, string, func(float64)) error {
			t.Error("incompatible worker should never be invoked")
			return nil
		})

		ticket := fx.issuePlaylistTicket(t)
		mainURL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&goby_ticket=%s",
			fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
			fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))
		rec := httptest.NewRecorder()
		fx.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, mainURL, nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("fallback main.m3u8 status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if pipeStarts.Load() != 1 {
			t.Fatalf("expected local pipeFMP4 fallback to start once, got %d", pipeStarts.Load())
		}
		m := fx.srv.hls.remoteWorkerMetrics()
		if m.Dispatched != 0 || m.Fallbacks != 1 {
			t.Fatalf("remote worker metrics = %+v, want Dispatched=0 Fallbacks=1", m)
		}
	})

	t.Run("GOBY_REMOTE_TRANSCODE_OFFLOAD=false disables remote offload and increments fallbacks", func(t *testing.T) {
		t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "false")
		t.Setenv(hlsPipeFMP4EnvVar, "true")

		var pipeStarts atomic.Int32
		fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{
			starter: makePipeStarter(&pipeStarts),
		})
		startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-disabled-check", workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
			Encoders:         []string{"h264_vaapi", "libx264"},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 1,
		}, func(context.Context, workerproto.JobDispatchRequest, string, func(float64)) error {
			t.Error("remote worker must not be invoked when GOBY_REMOTE_TRANSCODE_OFFLOAD=false")
			return nil
		})

		ticket := fx.issuePlaylistTicket(t)
		mainURL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&goby_ticket=%s",
			fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
			fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))
		rec := httptest.NewRecorder()
		fx.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, mainURL, nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("disabled offload main.m3u8 status = %d, want 200", rec.Code)
		}
		if pipeStarts.Load() != 1 {
			t.Fatalf("expected local pipeFMP4 fallback to start once, got %d", pipeStarts.Load())
		}
		m := fx.srv.hls.remoteWorkerMetrics()
		if m.Dispatched != 0 || m.Fallbacks != 1 {
			t.Fatalf("remote worker metrics = %+v, want Dispatched=0 Fallbacks=1", m)
		}
	})

	t.Run("dispatch failure on draining worker falls back transparently to local pipeFMP4", func(t *testing.T) {
		t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")
		t.Setenv(hlsPipeFMP4EnvVar, "true")

		var pipeStarts atomic.Int32
		fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{
			starter: makePipeStarter(&pipeStarts),
		})
		node := startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-draining-1", workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			Encoders:         []string{"libx264"},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 1,
		}, func(context.Context, workerproto.JobDispatchRequest, string, func(float64)) error {
			return nil
		})
		node.server.SetDraining(true)

		ticket := fx.issuePlaylistTicket(t)
		mainURL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&goby_ticket=%s",
			fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
			fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))
		rec := httptest.NewRecorder()
		fx.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, mainURL, nil))

		if rec.Code != http.StatusOK {
			t.Fatalf("draining fallback main.m3u8 status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		if pipeStarts.Load() != 1 {
			t.Fatalf("expected local pipeFMP4 fallback to start once, got %d", pipeStarts.Load())
		}
		m := fx.srv.hls.remoteWorkerMetrics()
		if m.Fallbacks != 1 || m.Errors != 1 || m.Active != 0 {
			t.Fatalf("remote worker metrics after draining fallback = %+v, want Fallbacks=1 Errors=1 Active=0", m)
		}
		if snap := workerSnapshotByID(t, fx.srv, node.id); snap.ReservedEncode != 0 {
			t.Fatalf("ReservedEncode after draining fallback = %d, want 0", snap.ReservedEncode)
		}
	})
}

func TestHLSRemoteWorkerSeekReplacesLeaseBeforeDispatch(t *testing.T) {
	t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")

	fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{})
	initBytes, frags := buildPipeFMP4TestFixtures(t, 1)

	var (
		mu             sync.Mutex
		dispatchedPlan []workerruntime.TranscodePlan
		leaseIDs       []string
	)

	node := startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-seek-1", workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendSoftware},
		Encoders:         []string{"libx264"},
		MaxEncodeSlots:   1, // Single slot proves old lease is released before new dispatch.
		MaxAnalysisSlots: 1,
	}, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		var plan workerruntime.TranscodePlan
		if err := json.Unmarshal(req.PlanJSON, &plan); err != nil {
			return err
		}
		mu.Lock()
		dispatchedPlan = append(dispatchedPlan, plan)
		leaseIDs = append(leaseIDs, req.LeaseID)
		mu.Unlock()

		m3u8 := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:3.000000,\nseg00000.m4s\n#EXT-X-ENDLIST\n"
		_ = os.WriteFile(filepath.Join(artifactDir, "init.mp4"), initBytes, 0600)
		_ = os.WriteFile(filepath.Join(artifactDir, "seg00000.m4s"), frags[0].Bytes, 0600)
		_ = os.WriteFile(filepath.Join(artifactDir, "main.m3u8"), []byte(m3u8), 0600)
		progress(100)
		return nil
	})

	ticket := fx.issuePlaylistTicket(t)
	req1URL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&StartTimeTicks=0&goby_ticket=%s",
		fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
		fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))
	rec1 := httptest.NewRecorder()
	fx.mux.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, req1URL, nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("initial main.m3u8 status = %d, want 200", rec1.Code)
	}

	req2URL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&StartTimeTicks=300000000&goby_ticket=%s",
		fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
		fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))
	rec2 := httptest.NewRecorder()
	fx.mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, req2URL, nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("seek main.m3u8 status = %d, want 200 (body=%s)", rec2.Code, rec2.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dispatchedPlan) != 2 || dispatchedPlan[0].StartSeconds != 0 || dispatchedPlan[1].StartSeconds != 30 {
		t.Fatalf("unexpected dispatched plans after seek: %+v", dispatchedPlan)
	}

	// Verify old lease was deleted on the remote worker.
	client, err := workerproto.NewClientWithOptions(fx.signer, workerproto.ClientOptions{})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	snap := workerSnapshotByID(t, fx.srv, node.id)
	_, pollErr := client.PollJob(context.Background(), snap, leaseIDs[0])
	var httpErr *workerproto.HTTPError
	if !errors.As(pollErr, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("PollJob(old lease) = %v, want HTTP 404 after seek replacement", pollErr)
	}
}

func TestHLSRemoteWorkerCancelRetireAndCloseReleaseSlots(t *testing.T) {
	t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")

	fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{})

	jobStarted := make(chan struct{})
	jobCanceled := make(chan struct{})

	node := startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-cancel-close-1", workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendSoftware},
		Encoders:         []string{"libx264"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 1,
	}, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		progress(25)
		close(jobStarted)
		<-ctx.Done()
		close(jobCanceled)
		return ctx.Err()
	})

	ticket := fx.issuePlaylistTicket(t)
	mainURL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&goby_ticket=%s",
		fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
		fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))

	doneReq := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		fx.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, mainURL, nil))
		doneReq <- rec
	}()

	select {
	case <-jobStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for remote worker job to start")
	}

	if enc, _ := node.server.ActiveSlots(); enc != 1 {
		t.Fatalf("worker ActiveSlots in-flight = %d, want 1", enc)
	}

	// Closing hlsRuntime must retire the session, cancel & delete the remote lease,
	// and return both worker active encode slots and registry reserved slots to 0.
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelClose()
	if err := fx.srv.hls.Close(closeCtx); err != nil {
		t.Fatalf("hlsRuntime.Close: %v", err)
	}

	select {
	case <-jobCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("remote worker executor did not observe cancellation on Close")
	}

	<-doneReq

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		enc, ana := node.server.ActiveSlots()
		snap := workerSnapshotByID(t, fx.srv, node.id)
		if enc == 0 && ana == 0 && snap.ReservedEncode == 0 && snap.ReservedAnalysis == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if enc, ana := node.server.ActiveSlots(); enc != 0 || ana != 0 {
		t.Fatalf("worker ActiveSlots after Close = (%d, %d), want (0, 0)", enc, ana)
	}
	if snap := workerSnapshotByID(t, fx.srv, node.id); snap.ReservedEncode != 0 || snap.ReservedAnalysis != 0 {
		t.Fatalf("registry Reserved slots after Close = (%d, %d), want (0, 0)", snap.ReservedEncode, snap.ReservedAnalysis)
	}
	if m := fx.srv.hls.remoteWorkerMetrics(); m.Active != 0 {
		t.Fatalf("remoteWorkerMetrics().Active after Close = %d, want 0", m.Active)
	}
}

func TestHLSRemoteWorkerIdleReaperCleansUpLease(t *testing.T) {
	t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")

	fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{
		idleTTL:      40 * time.Millisecond,
		reapInterval: 15 * time.Millisecond,
		pollInterval: 10 * time.Millisecond,
	}, hlsPipeFMP4RuntimeOptions{})

	var leaseIDMu sync.Mutex
	var capturedLeaseID string

	node := startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-idle-reap-1", workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendSoftware},
		Encoders:         []string{"libx264"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 1,
	}, func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
		leaseIDMu.Lock()
		capturedLeaseID = req.LeaseID
		leaseIDMu.Unlock()
		m3u8 := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:3.000000,\nseg00000.m4s\n#EXT-X-ENDLIST\n"
		_ = os.WriteFile(filepath.Join(artifactDir, "main.m3u8"), []byte(m3u8), 0600)
		progress(100)
		return nil
	})

	ticket := fx.issuePlaylistTicket(t)
	mainURL := fmt.Sprintf("/emby/Videos/%s/main.m3u8?GobyHlsId=%s&PlaySessionId=%s&MediaSourceId=%s&DeviceId=%s&goby_ticket=%s",
		fx.session.key.scope.ItemID, fx.session.id, fx.session.key.scope.PlaySessionID,
		fx.session.key.scope.SourceID, fx.session.key.scope.DeviceID, url.QueryEscape(ticket))
	rec := httptest.NewRecorder()
	fx.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, mainURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("main.m3u8 status = %d, want 200", rec.Code)
	}

	deadline := time.Now().Add(2 * time.Second)
	for fx.srv.hls.remoteWorkerMetrics().Active != 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if got := fx.srv.hls.remoteWorkerMetrics().Active; got != 0 {
		t.Fatalf("Active after idle TTL = %d, want 0", got)
	}

	leaseIDMu.Lock()
	lid := capturedLeaseID
	leaseIDMu.Unlock()

	client, err := workerproto.NewClientWithOptions(fx.signer, workerproto.ClientOptions{})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	_, pollErr := client.PollJob(context.Background(), workerSnapshotByID(t, fx.srv, node.id), lid)
	var httpErr *workerproto.HTTPError
	if !errors.As(pollErr, &httpErr) || httpErr.StatusCode != http.StatusNotFound {
		t.Fatalf("PollJob after idle reap = %v, want HTTP 404", pollErr)
	}
}

func TestHLSRemoteWorkerEligibilityMatrix(t *testing.T) {
	t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")

	fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{})
	startTestRemoteWorkerNode(t, fx.srv, fx.signer, "worker-elig-1", workerproto.HardwareCapabilities{
		Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
		Encoders:         []string{"h264_vaapi", "libx264"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 1,
	}, func(context.Context, workerproto.JobDispatchRequest, string, func(float64)) error {
		return nil
	})

	basePlan := func() transcode.Plan {
		return transcode.Plan{
			Container:        "mp4",
			VideoCodec:       "h264",
			VideoBitrate:     2_500_000,
			Width:            1280,
			Height:           720,
			AudioCodec:       "aac",
			AudioBitrate:     128_000,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationTicks:    60 * media.TicksPerSecond,
			SegmentSeconds:   3,
			HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
		}
	}

	cases := []struct {
		name string
		plan func() transcode.Plan
		want bool
	}{
		{name: "eligible_h264_aac_fmp4", plan: basePlan, want: true},
		{
			name: "eligible_vaapi_h264",
			plan: func() transcode.Plan {
				p := basePlan()
				p.Hardware.Encode = "vaapi"
				return p
			},
			want: true,
		},
		{
			name: "ineligible_copy_remux_plan",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCodec = "copy"
				p.AudioCodec = "copy"
				return p
			},
			want: false,
		},
		{
			name: "ineligible_nvenc_unavailable",
			plan: func() transcode.Plan {
				p := basePlan()
				p.Hardware.Encode = "nvenc"
				return p
			},
			want: false,
		},
		{
			name: "ineligible_multi_rendition_abr",
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.RenditionCount = 2
				return p
			},
			want: false,
		},
		{
			name: "ineligible_burned_in_subtitles",
			plan: func() transcode.Plan {
				p := basePlan()
				p.Subtitle = transcode.SubtitlePlan{Mode: "burn", Codec: "subrip", StreamIndex: 2}
				return p
			},
			want: false,
		},
		{
			name: "ineligible_generated_window",
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.Window = transcode.HLSWindow{EndTicks: 6 * media.TicksPerSecond}
				return p
			},
			want: false,
		},
		{
			name: "ineligible_mpegts",
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.SegmentType = "mpegts"
				return p
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hlsRemoteWorkerEligible(fx.srv, tc.plan()); got != tc.want {
				t.Fatalf("hlsRemoteWorkerEligible(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestHLSRemoteWorkerRenderOpenMetrics(t *testing.T) {
	t.Setenv(hlsRemoteTranscodeOffloadEnvVar, "true")

	fx := newHLSRemoteWorkerTestFixture(t, hlsRemoteWorkerRuntimeOptions{}, hlsPipeFMP4RuntimeOptions{})
	fx.srv.hls.remoteWorker.dispatched.Store(7)
	fx.srv.hls.remoteWorker.active.Store(2)
	fx.srv.hls.remoteWorker.artifactsServed.Store(42)
	fx.srv.hls.remoteWorker.fallbacks.Store(3)
	fx.srv.hls.remoteWorker.errors.Store(1)

	// Verify real workerruntime.Server logger silence helper compiles cleanly with slog.
	_ = slog.New(slog.NewTextHandler(io.Discard, nil))

	metricsText := fx.srv.renderOpenMetrics()
	wantLines := []string{
		"goby_hls_remote_worker_dispatched_total 7",
		"goby_hls_remote_worker_active 2",
		"goby_hls_remote_worker_artifacts_served_total 42",
		"goby_hls_remote_worker_fallbacks_total 3",
		"goby_hls_remote_worker_errors_total 1",
	}
	for _, line := range wantLines {
		if !strings.Contains(metricsText, line) {
			t.Errorf("renderOpenMetrics() missing expected line %q", line)
		}
	}
}
