package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	mpcompute "github.com/moooyo/goby/internal/mediaplane/compute"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestFFprobeFallbackJSONParsing(t *testing.T) {
	sample := `{
		"container": "matroska,webm",
		"duration_ms": 7200500,
		"bitrate_bps": 24500000,
		"streams": [
			{
				"stream_index": 0,
				"kind": "video",
				"codec": "hevc",
				"profile": "Main 10",
				"bit_depth": 10,
				"chroma": "4:2:0",
				"width": 3840,
				"height": 2160,
				"color_space": "bt2020nc",
				"color_transfer": "smpte2084",
				"dv_profile": 8
			},
			{
				"stream_index": 1,
				"kind": "audio",
				"codec": "eac3",
				"channels": 6,
				"channel_layout": "5.1(side)",
				"sample_rate": 48000,
				"language": "eng",
				"title": "English 5.1",
				"is_default": true
			},
			{
				"stream_index": 2,
				"kind": "subtitle",
				"codec": "subrip",
				"language": "chi",
				"title": "简体中文",
				"is_forced": true
			}
		],
		"chapters": [
			{"start_ms": 0, "end_ms": 120250, "title": "Opening"}
		]
	}`

	facts, _, err := media.DecodeRustProbeResult([]byte(sample), "mkv")
	if err != nil {
		t.Fatalf("decodeRustProbeResult failed: %v", err)
	}
	if facts.Container != "mkv" || facts.DurationMS != 7200500 || facts.BitrateBPS != 24500000 || facts.ProbeSource != media.ProbeSourceRust {
		t.Fatalf("unexpected container facts: %+v", facts)
	}
	if len(facts.Streams) != 3 {
		t.Fatalf("expected 3 streams, got %d", len(facts.Streams))
	}
	v := facts.Streams[0]
	if v.Kind != probe.KindVideo || v.Codec != "hevc" || v.BitDepth != 10 || v.Chroma != "4:2:0" ||
		v.Width != 3840 || v.Height != 2160 || v.ColorTransfer != "smpte2084" || v.DVProfile != 8 {
		t.Fatalf("unexpected video stream facts: %+v", v)
	}
	a := facts.Streams[1]
	if a.Kind != probe.KindAudio || a.Codec != "eac3" || a.Channels != 6 || a.SampleRate != 48000 || !a.IsDefault {
		t.Fatalf("unexpected audio stream facts: %+v", a)
	}
	s := facts.Streams[2]
	if s.Kind != probe.KindSubtitle || s.Codec != "subrip" || s.Language != "chi" || !s.IsForced {
		t.Fatalf("unexpected subtitle stream facts: %+v", s)
	}
	if len(facts.Chapters) != 1 || facts.Chapters[0].EndMS != 120250 || facts.Chapters[0].Title != "Opening" {
		t.Fatalf("unexpected chapters: %+v", facts.Chapters)
	}
}

type staticVideoAssetResolver struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

func (r *staticVideoAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.meta.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func TestHybridRunnerRemoteDispatchAndHDRPropagation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	secret := strings.Repeat("w", 32)
	workerAuth, err := workerwire.NewAuthenticator([]byte(secret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var (
		capturedMu  sync.Mutex
		capturedHdr workerwire.WindowJobHeader
		remoteCalls atomic.Int32
	)
	fakeWorker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != compute.RemoteWorkerWindowPath {
			http.NotFound(w, r)
			return
		}
		rawSpec := r.Header.Get(compute.HeaderJobSpec)
		if _, err := workerAuth.VerifyRequest(r, compute.JobSpecDigestHex([]byte(rawSpec)), time.Now().UTC()); err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var hdr workerwire.WindowJobHeader
		if err := json.Unmarshal([]byte(rawSpec), &hdr); err != nil {
			http.Error(w, "bad spec", http.StatusBadRequest)
			return
		}
		capturedMu.Lock()
		capturedHdr = hdr
		capturedMu.Unlock()
		remoteCalls.Add(1)

		w.Header().Set("Content-Type", mediaframe.ContentType)
		w.WriteHeader(http.StatusOK)
		mw := mediaframe.NewWriter(w)
		_ = mw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("fake-init-mp4"))
		_ = mw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(hdr.StartSegment)}, []byte("remote-hdr-tonemapped-seg0"))
		_ = mw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
	}))
	defer fakeWorker.Close()

	mediaDir := t.TempDir()
	relPath := "4k_hdr10.mkv"
	if err := os.WriteFile(filepath.Join(mediaDir, relPath), []byte("placeholder-mkv"), 0o644); err != nil {
		t.Fatalf("write placeholder: %v", err)
	}
	posix, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	resolver := &staticVideoAssetResolver{
		backend: posix,
		meta: mediaplane.AssetMeta{
			AssetID:       501,
			LibraryID:     1,
			RelPath:       relPath,
			FileSize:      15,
			Container:     "mkv",
			DurationMS:    8000,
			MediaRevision: 1,
			Video: &mediaplane.VideoTrackMeta{
				Index:         0,
				Codec:         "hevc",
				Profile:       "Main 10",
				BitDepth:      10,
				Chroma:        "4:2:0",
				Width:         3840,
				Height:        2160,
				ColorSpace:    "bt2020nc",
				ColorTransfer: "smpte2084",
				DVProfile:     0,
			},
			AudioTracks: []mediaplane.TrackMeta{
				{Index: 1, Codec: "aac", Channels: 2, Language: "en", IsDefault: true},
			},
		},
	}

	memBus := bus.NewMemoryBus("node-hybrid")
	defer func() { _ = memBus.Close() }()

	node, err := NewNode(Config{
		NodeID:             "node-hybrid",
		TicketSecret:       strings.Repeat("t", 32),
		WorkerSharedSecret: secret,
		InternalURL:        "http://goby.internal:8096",
	}, Dependencies{
		Bus:           memBus,
		AssetResolver: resolver,
		WorkerRepo:    compute.NewMemoryWorkerRepo(),
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	// Register a healthy AMD GPU worker in the node's WorkerRegistry.
	if err := node.workers.RegisterFromWire(ctx, workerwire.RegisterRequest{
		WorkerID:     "amd-gpu-1",
		AdvertiseURL: fakeWorker.URL,
		EncodeSlots:  4,
		FreeSlots:    4,
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Vendor:  ffmpeg.VendorAMD,
			Decode:  []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{"4:2:0"}}},
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{"4:2:0"}}},
			Filters: ffmpeg.FilterCap{ScaleVAAPI: true, VulkanLibplacebo: true},
		},
	}); err != nil {
		t.Fatalf("RegisterFromWire: %v", err)
	}

	tok, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      42,
		AssetID:        501,
		MediaRevision:  1,
		PolicyVersion:  1,
		AllowTranscode: true,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/media/v1/assets/501/transcode/1080p-8m-h264/seg/0.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET transcode seg0: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK from remote worker, got %d: %s", resp.StatusCode, string(body))
	}
	if string(body) != "remote-hdr-tonemapped-seg0" {
		t.Fatalf("unexpected segment payload: %q", string(body))
	}
	if remoteCalls.Load() != 1 {
		t.Fatalf("expected 1 remote worker dispatch, got %d", remoteCalls.Load())
	}

	capturedMu.Lock()
	hdr := capturedHdr
	capturedMu.Unlock()
	if hdr.InputMode != compute.InputModeRangeURL || !strings.HasPrefix(hdr.SourceRangeURL, "http://goby.internal:8096/media/v1/assets/501/direct?ticket=") {
		t.Fatalf("expected signed InternalURL SourceRangeURL, got mode=%q url=%q", hdr.InputMode, hdr.SourceRangeURL)
	}
	if hdr.WindowSpec == nil || hdr.WindowSpec.SourceCodec != "hevc" || hdr.WindowSpec.SourceBitDepth != 10 ||
		hdr.WindowSpec.SourceChroma != "4:2:0" || hdr.WindowSpec.SourceHDR != ffmpeg.HDR10 {
		t.Fatalf("expected full 4K HDR10 source metadata propagated to WindowSpec, got %+v", hdr.WindowSpec)
	}
}

func TestHybridRunnerFallsBackToLocalWhenNoHealthyWorker(t *testing.T) {
	ctx := context.Background()
	secret := strings.Repeat("k", 32)
	auth, err := workerwire.NewAuthenticator([]byte(secret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	reg := compute.NewWorkerRegistry(compute.NewMemoryWorkerRepo(), nil, time.Minute)
	hybrid := &compute.HybridRunner{
		Remote: &compute.RemoteWorkerRunner{Registry: reg, Auth: auth, CallerID: "test"},
		Local:  &compute.HelperPoolRunner{},
	}

	err = hybrid.RunStreamFrames(ctx, compute.SegmentRequest{
		SessionID: 1, AssetID: 1, MediaRevision: 1, ProfileHash: "720p",
		Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: compute.ModeWindowCMAF,
		SourceRangeURL: "http://example.invalid/direct",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input: "/tmp/local.mkv", VideoStreamIndex: 0, AudioStreamIndex: 1, VideoCodec: "h264", AudioCodec: "aac",
		},
	}, func(int, mediaframe.Header, []byte, bool) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "resident Rust media engine pool is not configured") {
		t.Fatalf("expected fallback to local HelperPoolRunner when no healthy remote worker exists, got: %v", err)
	}
}

type memEmbeddedSubStore struct {
	mu     sync.Mutex
	codecs map[int]string
	blobs  map[int]string
}

func (s *memEmbeddedSubStore) ReplaceExternalSubtitles(context.Context, int64, []media.ExternalSubtitleRecord) error {
	return nil
}

func (s *memEmbeddedSubStore) SetEmbeddedSubtitleBlob(_ context.Context, _ int64, streamIndex int, blobKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blobs == nil {
		s.blobs = make(map[int]string)
	}
	s.blobs[streamIndex] = blobKey
	return nil
}

func TestEmbeddedSubtitleExtractionJobWithRealFFmpeg(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed on local workstation (needed to synthesize MKV fixture)")
	}
	helperBin := strings.TrimSpace(os.Getenv("GOBY_GPU_HELPER_BIN"))
	if helperBin == "" {
		if p, lookErr := exec.LookPath("goby-gpu-helper"); lookErr == nil {
			helperBin = p
		}
	}
	if helperBin == "" {
		t.Skip("goby-gpu-helper not installed; set GOBY_GPU_HELPER_BIN to run real embedded subtitle extraction E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	mediaDir := t.TempDir()
	srtPath := filepath.Join(mediaDir, "in.srt")
	if err := os.WriteFile(srtPath, []byte("1\n00:00:00,500 --> 00:00:01,500\nEmbedded subtitle test!\n"), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	mkvPath := filepath.Join(mediaDir, "movie_with_sub.mkv")
	synth := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:s=320x240:r=24:d=2",
		"-i", srtPath,
		"-c:v", "mpeg4", "-c:s", "srt",
		mkvPath,
	)
	if out, err := synth.CombinedOutput(); err != nil {
		t.Fatalf("synth mkv failed: %v\n%s", err, string(out))
	}

	posix, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posix.Close() }()

	subStore := &memEmbeddedSubStore{
		codecs: map[int]string{
			1: "subrip",
			2: "hdmv_pgs_subtitle", // bitmap subtitle must be skipped cleanly
		},
	}
	memBlobs := blob.NewMemoryStore()
	memQueue := jobs.NewMemoryQueue()
	memBus := bus.NewMemoryBus("node-sub")
	defer func() { _ = memBus.Close() }()

	node, err := NewNode(Config{
		NodeID:       "node-sub",
		TicketSecret: strings.Repeat("x", 32),
		HelperBin:    helperBin,
		WarmPoolSize: 1,
	}, Dependencies{
		Bus:                   memBus,
		Blobs:                 memBlobs,
		JobQueue:              memQueue,
		ExternalSubtitleStore: subStore,
		LibraryTargetResolver: func(context.Context, int64) (ingest.LibraryTarget, error) {
			return ingest.LibraryTarget{LibraryID: 1, Kind: "movie", Backend: posix}, nil
		},
		JobsConfig: jobs.RunnerConfig{
			NodeID:           "node-sub",
			Concurrency:      1,
			LeaseDuration:    10 * time.Second,
			FallbackInterval: 20 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	if _, _, err := memQueue.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSubtitleExtract,
		ResourceKey: "emb:701",
		Payload: ingest.SubtitleExtractPayload{
			LibraryID:             1,
			AssetID:               701,
			RelPath:               "movie_with_sub.mkv",
			MediaRevision:         1,
			EmbeddedStreamIndices: []int{1, 2},
		},
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var blobKey string
	for time.Now().Before(deadline) {
		subStore.mu.Lock()
		blobKey = subStore.blobs[1]
		subStore.mu.Unlock()
		if blobKey != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if blobKey == "" {
		t.Fatal("expected embedded text subtitle stream 1 to be extracted into blob store")
	}

	subStore.mu.Lock()
	pgsKey := subStore.blobs[2]
	subStore.mu.Unlock()
	if pgsKey != "" {
		t.Fatalf("expected bitmap PGS stream 2 to be skipped, got blobKey=%q", pgsKey)
	}

	rc, _, err := memBlobs.Get(ctx, blobKey)
	if err != nil {
		t.Fatalf("open extracted VTT blob: %v", err)
	}
	rawVTT, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !strings.HasPrefix(string(rawVTT), "WEBVTT") || !strings.Contains(string(rawVTT), "Embedded subtitle test!") {
		t.Fatalf("unexpected extracted WebVTT:\n%s", string(rawVTT))
	}
}

type captureComputeRunner struct {
	mu      sync.Mutex
	lastReq compute.SegmentRequest
}

func (r *captureComputeRunner) RunStreamFrames(_ context.Context, req compute.SegmentRequest, emitPart func(int, mediaframe.Header, []byte, bool) error) error {
	r.mu.Lock()
	r.lastReq = req
	r.mu.Unlock()
	if err := emitPart(-1, mediaframe.Header{}, []byte("init"), true); err != nil {
		return err
	}
	return emitPart(req.SegmentIndex, mediaframe.Header{}, []byte("seg"), true)
}

func TestSchedulerTranscodeAdapterSpecDemuxAndBurnSubtitle(t *testing.T) {
	ctx := context.Background()
	memBlobs := blob.NewMemoryStore()
	subKey, _, err := memBlobs.Put(ctx, strings.NewReader("[Script Info]\nTitle: BurnTest\n"))
	if err != nil {
		t.Fatalf("put subtitle blob: %v", err)
	}

	runner := &captureComputeRunner{}
	sched, err := compute.NewScheduler(runner, nil, compute.SchedulerConfig{
		MaxPoolSlots: 2,
		SeekDebounce: -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	adapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Scheduler: sched,
		Blobs:     memBlobs,
	})

	// 1. Widescreen TranscodeSpec + DemuxWindowReader propagates exact dimensions and DemuxRemapped.
	_, err = adapter.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         mediaplane.AssetMeta{AssetID: 801, MediaRevision: 1, DurationMS: 120_000, Video: &mediaplane.VideoTrackMeta{Index: 0, Codec: "hevc", BitDepth: 10}},
		Claims:        ticket.Claims{UserID: 1, SessionID: 11, AssetID: 801},
		ProfileHash:   "1080p-8m-h264-aac-spec1",
		Track:         "muxed",
		AudioTrackIdx: 3,
		SegmentIndex:  0,
		GridMS:        4000,
		Spec: &mediaplane.TranscodeSpec{
			VideoCodec:       "hevc",
			AudioCodec:       "opus",
			TargetWidth:      1920,
			TargetHeight:     800,
			VideoBitrateBPS:  8_000_000,
			AudioChannels:    6,
			TargetBitDepth:   10,
			SelectedAudioIdx: 3,
			BurnSubtitleIdx:  -1,
		},
		DemuxWindowReader: func(context.Context, int64, int64) (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader("fmp4")), 0, nil
		},
		DemuxInputFormat: "mp4",
	})
	if err != nil {
		t.Fatalf("EnsureSegment widescreen spec: %v", err)
	}
	runner.mu.Lock()
	got1 := runner.lastReq
	runner.mu.Unlock()
	if got1.WindowSpec == nil || got1.WindowSpec.TargetWidth != 1920 || got1.WindowSpec.TargetHeight != 800 ||
		got1.WindowSpec.VideoCodec != "hevc" || got1.WindowSpec.AudioCodec != "opus" ||
		got1.WindowSpec.TargetBitDepth != 10 || got1.WindowSpec.AudioChannels != 6 ||
		got1.WindowSpec.AudioStreamIndex != 3 {
		t.Fatalf("expected structured TranscodeSpec applied verbatim, got %+v", got1.WindowSpec)
	}
	if !got1.DemuxRemapped || got1.DemuxInputFormat != "mp4" || got1.DemuxWindowReader == nil {
		t.Fatalf("expected DemuxWindowReader + DemuxRemapped + DemuxInputFormat=mp4, got remapped=%v fmt=%q", got1.DemuxRemapped, got1.DemuxInputFormat)
	}

	// 2. Subtitle burn-in materializes blob to temp file and clears remote/demux bypass.
	_, err = adapter.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode: mediaplane.TranscodeModeWindowCMAF,
		Asset: mediaplane.AssetMeta{
			AssetID:       802,
			MediaRevision: 1,
			DurationMS:    120_000,
			Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", BitDepth: 8},
			Subtitles: []mediaplane.SubtitleMeta{
				{Index: 4, Codec: "ass", BlobKey: subKey},
			},
		},
		Claims:        ticket.Claims{UserID: 1, SessionID: 12, AssetID: 802},
		ProfileHash:   "1080p-8m-h264-aac-burn4",
		Track:         "muxed",
		AudioTrackIdx: 1,
		SegmentIndex:  0,
		GridMS:        4000,
		Spec: &mediaplane.TranscodeSpec{
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  8_000_000,
			AudioChannels:    2,
			TargetBitDepth:   8,
			SelectedAudioIdx: 1,
			BurnSubtitleIdx:  4,
		},
		DemuxWindowReader: func(context.Context, int64, int64) (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader("fmp4")), 0, nil
		},
		DemuxInputFormat: "mp4",
	})
	if err != nil {
		t.Fatalf("EnsureSegment burn subtitle: %v", err)
	}
	runner.mu.Lock()
	got2 := runner.lastReq
	runner.mu.Unlock()
	if got2.WindowSpec == nil || !strings.HasSuffix(got2.WindowSpec.BurnSubtitlePath, subKey+".ass") {
		t.Fatalf("expected materialized .ass BurnSubtitlePath, got %+v", got2.WindowSpec)
	}
	defer func() { _ = os.Remove(got2.WindowSpec.BurnSubtitlePath) }()
	rawSub, err := os.ReadFile(got2.WindowSpec.BurnSubtitlePath)
	if err != nil || !strings.Contains(string(rawSub), "BurnTest") {
		t.Fatalf("expected materialized subtitle file content, err=%v raw=%q", err, string(rawSub))
	}
	if len(got2.WindowSpec.BurnSubtitleData) == 0 || got2.WindowSpec.BurnSubtitleExt != ".ass" || !strings.Contains(string(got2.WindowSpec.BurnSubtitleData), "BurnTest") {
		t.Fatalf("expected inline BurnSubtitleData (.ass) for remote-safe burn-in, got ext=%q len=%d", got2.WindowSpec.BurnSubtitleExt, len(got2.WindowSpec.BurnSubtitleData))
	}
	if got2.DemuxWindowReader == nil || !got2.DemuxRemapped {
		t.Fatalf("expected remote-safe inline burn-in (<=4 MiB) to preserve DemuxWindowReader, got reader=%v remapped=%v", got2.DemuxWindowReader != nil, got2.DemuxRemapped)
	}

	// 3. Interlaced + PreserveHDR (10-bit HDR10 with ToneMapSDR=false) + Bitmap PGS burn-in + non-POSIX SourceRangeURL fallback.
	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("t"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/hdr-pgs.mkv": []byte("stub")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memBackend.Close() }()

	adapterWithRange := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Scheduler:   sched,
		Blobs:       memBlobs,
		InternalURL: "http://127.0.0.1:8096",
		Signer:      signer,
	})

	hdrPgsProfile := playback.EncodeProfileToken(playback.ProfileSpec{
		Label:            "2160p-20m",
		VideoCodec:       "hevc",
		AudioCodec:       "aac",
		TargetWidth:      3840,
		TargetHeight:     1600,
		VideoBitrateBPS:  20_000_000,
		AudioChannels:    6,
		TargetBitDepth:   10,
		ToneMapSDR:       false,
		SelectedAudioIdx: 1,
		BurnSubtitleIdx:  5,
	})
	_, err = adapterWithRange.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode:    mediaplane.TranscodeModeWindowCMAF,
		Backend: memBackend, // non-POSIX backend without DemuxWindowReader
		Asset: mediaplane.AssetMeta{
			AssetID:       803,
			RelPath:       "movies/hdr-pgs.mkv",
			MediaRevision: 1,
			DurationMS:    120_000,
			Video: &mediaplane.VideoTrackMeta{
				Index:         0,
				Codec:         "hevc",
				BitDepth:      10,
				ColorTransfer: "smpte2084",
				Interlaced:    true,
			},
			Subtitles: []mediaplane.SubtitleMeta{
				{Index: 5, Codec: "hdmv_pgs_subtitle"},
			},
		},
		Claims:        ticket.Claims{UserID: 1, SessionID: 13, AssetID: 803},
		ProfileHash:   hdrPgsProfile, // Spec == nil -> statelessly decoded from ProfileHash!
		Track:         "muxed",
		AudioTrackIdx: 1,
		SegmentIndex:  2,
		GridMS:        2000,
	})
	if err != nil {
		t.Fatalf("EnsureSegment hdr+pgs+interlaced: %v", err)
	}
	runner.mu.Lock()
	got3 := runner.lastReq
	runner.mu.Unlock()
	if got3.WindowSpec == nil {
		t.Fatal("expected WindowSpec")
	}
	if !got3.WindowSpec.SourceInterlaced {
		t.Fatalf("expected SourceInterlaced=true, got %+v", got3.WindowSpec)
	}
	if !got3.WindowSpec.PreserveHDR {
		t.Fatalf("expected PreserveHDR=true for 10-bit HDR10 with ToneMapSDR=false, got %+v", got3.WindowSpec)
	}
	if got3.WindowSpec.BurnSubtitleStreamIndex != 5 || got3.WindowSpec.BurnSubtitleCodec != "pgs" || got3.WindowSpec.BurnSubtitlePath != "" {
		t.Fatalf("expected bitmap PGS burn-in stream=5 codec=pgs, got %+v", got3.WindowSpec)
	}
	if got3.DemuxWindowReader != nil {
		t.Fatalf("non-POSIX unindexable asset must NOT fabricate fake OpenRange(0,0) DemuxWindowReader")
	}
	if !strings.HasPrefix(got3.SourceRangeURL, "http://127.0.0.1:8096/media/v1/assets/803/direct?") || got3.WindowSpec.Input != got3.SourceRangeURL {
		t.Fatalf("expected SourceRangeURL fallback, got url=%q input=%q", got3.SourceRangeURL, got3.WindowSpec.Input)
	}

	// 4. Raw Matroska DemuxWindowReader preserves DemuxInputFormat="matroska", DemuxRemapped=false
	//    (original container stream indices), and stays enabled even for bitmap PGS burn-in.
	_, err = adapterWithRange.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode:    mediaplane.TranscodeModeWindowCMAF,
		Backend: memBackend,
		Asset: mediaplane.AssetMeta{
			AssetID:       804,
			RelPath:       "movies/hdr-pgs.mkv",
			Container:     "mkv",
			MediaRevision: 1,
			DurationMS:    120_000,
			Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "hevc", BitDepth: 10},
			Subtitles:     []mediaplane.SubtitleMeta{{Index: 5, Codec: "hdmv_pgs_subtitle"}},
		},
		Claims:        ticket.Claims{UserID: 1, SessionID: 14, AssetID: 804},
		ProfileHash:   hdrPgsProfile,
		Track:         "muxed",
		AudioTrackIdx: 2,
		SegmentIndex:  0,
		GridMS:        4000,
		DemuxWindowReader: func(context.Context, int64, int64) (io.ReadCloser, int64, error) {
			return io.NopCloser(strings.NewReader("mkv-window")), 0, nil
		},
		DemuxInputFormat: "matroska",
	})
	if err != nil {
		t.Fatalf("EnsureSegment raw mkv+pgs: %v", err)
	}
	runner.mu.Lock()
	got4 := runner.lastReq
	runner.mu.Unlock()
	if got4.DemuxWindowReader == nil || got4.DemuxInputFormat != "matroska" || got4.DemuxRemapped {
		t.Fatalf("expected raw matroska DemuxWindowReader with DemuxRemapped=false, got reader=%v fmt=%q remapped=%v",
			got4.DemuxWindowReader != nil, got4.DemuxInputFormat, got4.DemuxRemapped)
	}
}

func TestFFprobeFallbackFieldOrderInterlaced(t *testing.T) {
	raw := []byte(`{
		"container": "mpegts",
		"duration_ms": 60000,
		"bitrate_bps": 8000000,
		"streams": [
			{"stream_index": 0, "kind": "video", "codec": "h264", "width": 1920, "height": 1080, "interlaced": true},
			{"stream_index": 1, "kind": "video", "codec": "h264", "width": 1920, "height": 1080, "interlaced": false},
			{"stream_index": 2, "kind": "video", "codec": "mpeg2video", "width": 720, "height": 480, "interlaced": true},
			{"stream_index": 3, "kind": "video", "codec": "h264", "width": 1920, "height": 1080, "interlaced": true},
			{"stream_index": 4, "kind": "video", "codec": "h264", "width": 1920, "height": 1080, "interlaced": true},
			{"stream_index": 5, "kind": "audio", "codec": "aac", "channels": 2, "sample_rate": 48000}
		]
	}`)
	facts, _, err := media.DecodeRustProbeResult(raw, "ts")
	if err != nil {
		t.Fatalf("decodeRustProbeResult: %v", err)
	}
	want := []bool{true, false, true, true, true, false}
	if len(facts.Streams) != len(want) {
		t.Fatalf("stream count = %d, want %d", len(facts.Streams), len(want))
	}
	for i, w := range want {
		if facts.Streams[i].Interlaced != w {
			t.Fatalf("stream %d Interlaced = %v, want %v", i, facts.Streams[i].Interlaced, w)
		}
	}
}

func TestNodeHeartbeatPreservesFavoriteInCQRS(t *testing.T) {
	ctx := context.Background()
	psStore := playstate.NewMemoryStore()
	metaRepo := metadata.NewMemoryRepository()
	catRepo := newMemCatalogStore(psStore, metaRepo)
	itemID, _ := catRepo.SeedMovie(1, "Interstellar", 2014, "Movies/Interstellar (2014).mp4", []byte("stub"))

	node, err := NewNode(Config{
		NodeID:       "node-ps",
		TicketSecret: strings.Repeat("p", 32),
	}, Dependencies{
		CatalogRepo:    catRepo,
		PlaystateStore: psStore,
		MetadataRepo:   metaRepo,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	now := time.Now().UTC()
	if _, err := node.playstate.SetFavorite(ctx, 42, itemID, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	node.playstate.ReportHeartbeat(ctx, playstate.ActiveStream{
		SessionID:  99,
		UserID:     42,
		ItemID:     itemID,
		AssetID:    itemID,
		Tier:       "direct_play",
		PositionMS: 120_000,
	}, now.Add(time.Second))

	detail, err := node.catalog.GetDetail(ctx, catalog.UserAccess{UserID: 42, AllowedLibraries: map[int64]struct{}{1: {}}}, itemID)
	if err != nil {
		t.Fatalf("GetDetail: %v", err)
	}
	if !detail.UserState.Favorite {
		t.Fatal("expected ReportHeartbeat via OnProgressDelta to preserve Favorite=true in CQRS")
	}
	if detail.UserState.PositionMS != 120_000 {
		t.Fatalf("expected PositionMS=120000 in CQRS, got %d", detail.UserState.PositionMS)
	}
}

func TestNodePeerSegmentFetchAndScheduleForwarding(t *testing.T) {
	ctx := context.Background()
	sharedSecret := strings.Repeat("w", 32)
	ticketSecret := strings.Repeat("t", 32)

	// Start two homogeneous nodes behind httptest servers so each has a concrete InternalURL.
	var (
		handlerA http.Handler
		handlerB http.Handler
	)
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handlerA.ServeHTTP(w, r) }))
	defer srvA.Close()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handlerB.ServeHTTP(w, r) }))
	defer srvB.Close()

	nodeA, err := NewNode(Config{
		NodeID:             "peer-a",
		TicketSecret:       ticketSecret,
		WorkerSharedSecret: sharedSecret,
		InternalURL:        srvA.URL,
		PeerURLs:           []string{srvA.URL, srvB.URL},
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewNode A: %v", err)
	}
	defer func() { _ = nodeA.Close(context.Background()) }()
	handlerA = nodeA.primaryHandler

	nodeB, err := NewNode(Config{
		NodeID:             "peer-b",
		TicketSecret:       ticketSecret,
		WorkerSharedSecret: sharedSecret,
		InternalURL:        srvB.URL,
		PeerURLs:           []string{srvA.URL, srvB.URL},
	}, Dependencies{})
	if err != nil {
		t.Fatalf("NewNode B: %v", err)
	}
	defer func() { _ = nodeB.Close(context.Background()) }()
	handlerB = nodeB.primaryHandler

	// Find an assetID consistently owned by node A.
	peerStoreB, ok := nodeB.segments.(*segcache.PeerStore)
	if !ok {
		t.Fatalf("expected nodeB.segments to be wrapped with *segcache.PeerStore")
	}
	var ownedByA int64
	for id := int64(1); id < 200; id++ {
		probeKey := segcache.SegmentKey{AssetID: id, MediaRevision: 1, ProfileHash: "hybrid-aac", Track: "audio-1", Index: 2}
		if peerStoreB.OwnerURL(probeKey) == srvA.URL {
			ownedByA = id
			break
		}
	}
	if ownedByA == 0 {
		t.Fatal("could not find assetID owned by node A")
	}

	key := segcache.SegmentKey{AssetID: ownedByA, MediaRevision: 1, ProfileHash: "hybrid-aac", Track: "audio-1", Index: 2}
	if err := nodeA.segments.Put(ctx, key, []byte("peer-cached-cmaf-segment")); err != nil {
		t.Fatalf("nodeA.segments.Put: %v", err)
	}

	// Unauthenticated request to /internal/v1/segments/... must return 401.
	resp, err := http.Get(srvA.URL + "/internal/v1/segments/1/1/hybrid-aac/audio-1/2")
	if err != nil {
		t.Fatalf("unauth GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 Unauthorized on unauthenticated internal segment endpoint, got %d", resp.StatusCode)
	}

	// Node B fetches via HMAC Peer-Fetch with zero local compute invocations.
	var computeCalls atomic.Int32
	got, err := nodeB.segments.GetOrCompute(ctx, key, func(context.Context) ([]byte, error) {
		computeCalls.Add(1)
		return []byte("should-not-compute"), nil
	})
	if err != nil {
		t.Fatalf("nodeB GetOrCompute: %v", err)
	}
	if string(got) != "peer-cached-cmaf-segment" || computeCalls.Load() != 0 {
		t.Fatalf("expected peer-fetched segment with 0 compute calls, got=%q calls=%d", string(got), computeCalls.Load())
	}

	// Verify schedulerTranscodeAdapter forwards Tier 2 SegmentSchedule verbatim.
	runner := &captureComputeRunner{}
	sched, err := compute.NewScheduler(runner, nil, compute.SchedulerConfig{MaxPoolSlots: 2, SeekDebounce: -1})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()
	adapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: sched})
	schedule := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 3840},
		{StartMS: 3840, EndMS: 8120},
	}
	_, err = adapter.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode:            mediaplane.TranscodeModeAudioCMAF,
		Asset:           mediaplane.AssetMeta{AssetID: 901, MediaRevision: 1, DurationMS: 8120},
		Claims:          ticket.Claims{UserID: 1, SessionID: 21, AssetID: 901},
		ProfileHash:     "hybrid-aac-1",
		Track:           "audio-1",
		AudioTrackIdx:   1,
		SegmentIndex:    1,
		GridMS:          4000,
		StartMS:         3840,
		SegmentSchedule: schedule,
	})
	if err != nil {
		t.Fatalf("EnsureSegment audio schedule: %v", err)
	}
	runner.mu.Lock()
	forwarded := runner.lastReq.SegmentSchedule
	runner.mu.Unlock()
	if len(forwarded) != 2 || forwarded[1].StartMS != 3840 || forwarded[1].EndMS != 8120 {
		t.Fatalf("expected SegmentSchedule forwarded verbatim, got %+v", forwarded)
	}
}

func TestNodePeriodicBlobGCScheduler(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	var listed atomic.Int32
	blobStore := blob.NewMemoryStore(blob.WithClock(func() time.Time { return now.Add(-10 * 24 * time.Hour) }))
	orphanKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("aged-orphan-for-periodic-gc")))
	if err != nil {
		t.Fatalf("Put orphan: %v", err)
	}

	cfg := Config{
		NodeID:       "node-blob-gc",
		TicketSecret: "0123456789abcdef0123456789abcdef",
	}

	node, err := NewNode(cfg, Dependencies{
		Now:            func() time.Time { return now },
		Blobs:          blobStore,
		BlobGCInterval: 20 * time.Millisecond,
		JobsConfig: jobs.RunnerConfig{
			NodeID:           cfg.NodeID,
			Concurrency:      1,
			FallbackInterval: 50 * time.Millisecond,
		},
		LiveBlobKeyLister: func(context.Context) (map[string]struct{}, error) {
			listed.Add(1)
			return map[string]struct{}{}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := blobStore.Stat(ctx, orphanKey); errors.Is(err, blob.ErrNotFound) && listed.Load() >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for periodic KindBlobGC to reclaim aged orphan (listed=%d)", listed.Load())
}

type staticRunnerFunc func(ctx context.Context, req compute.SegmentRequest, emit func(segIndex int, data []byte) error) error

func (f staticRunnerFunc) RunStreamFrames(ctx context.Context, req compute.SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return f(ctx, req, func(segIndex int, data []byte) error {
		return emitPart(segIndex, mediaframe.Header{}, data, true)
	})
}

type countingSegCache struct {
	segcache.Store
	mu           sync.Mutex
	puts         map[segcache.SegmentKey]int
	getOrCompute int
}

func (c *countingSegCache) Put(ctx context.Context, key segcache.SegmentKey, data []byte) error {
	c.mu.Lock()
	c.puts[key]++
	c.mu.Unlock()
	return c.Store.Put(ctx, key, data)
}

func (c *countingSegCache) GetOrCompute(ctx context.Context, key segcache.SegmentKey, computeFn func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	c.getOrCompute++
	c.mu.Unlock()
	return c.Store.GetOrCompute(ctx, key, func(cctx context.Context) ([]byte, error) {
		data, err := computeFn(cctx)
		if err == nil && len(data) > 0 {
			c.mu.Lock()
			c.puts[key]++
			c.mu.Unlock()
		}
		return data, err
	})
}

type singleAssetResolver struct {
	asset   mediaplane.AssetMeta
	backend storage.Backend
}

func (r singleAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.asset.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.asset, r.backend, nil
}

func TestProgressiveSlotGovernanceHardwarePropagationAndClusterCodecs(t *testing.T) {
	ctx := context.Background()
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := compute.NewScheduler(
		staticRunnerFunc(func(context.Context, compute.SegmentRequest, func(int, []byte) error) error { return nil }),
		ring,
		compute.SchedulerConfig{
			MaxPoolSlots: 1,
			QueueTimeout: 30 * time.Millisecond,
		},
	)
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	adapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{
		Scheduler: sched,
	})

	// 1. Saturate the single pool slot -> ServeProgressive must return poolBusyError (503).
	release, err := sched.AcquireDirectSlot(ctx)
	if err != nil {
		t.Fatalf("AcquireDirectSlot: %v", err)
	}
	defer release()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/progressive", nil)
	progErr := adapter.ServeProgressive(ctx, rec, req, mediaplane.ProgressiveRequest{
		Asset:       mediaplane.AssetMeta{AssetID: 1, RelPath: "movie.mkv"},
		ProfileHash: "1080p-h264",
		Container:   "mp4",
	})
	if !errors.Is(progErr, compute.ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy when progressive pool saturated, got %v", progErr)
	}
	var pe interface{ PoolExhausted() bool }
	if !errors.As(progErr, &pe) || !pe.PoolExhausted() {
		t.Fatalf("expected ServeProgressive error to implement PoolExhausted() for HTTP 503 mapping, got %T", progErr)
	}

	// 2. Local hardware matrix propagates into ProgressiveSpec.Hardware and FFmpeg args.
	vaapiHW := ffmpeg.HardwareMatrix{
		Backend:    ffmpeg.BackendVAAPI,
		Vendor:     ffmpeg.VendorAMD,
		DevicePath: "/dev/dri/renderD128",
		Decode:     []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
		Filters:    ffmpeg.FilterCap{ScaleVAAPI: true},
	}
	adapter.SetLocalHardware(vaapiHW)
	spec := adapter.BuildProgressiveSpec("/tmp/demo.mkv", "mp4", mediaplane.ProgressiveRequest{
		Asset: mediaplane.AssetMeta{
			AssetID: 1,
			RelPath: "demo.mkv",
			Video:   &mediaplane.VideoTrackMeta{Index: 0, Codec: "hevc", BitDepth: 10, Chroma: ffmpeg.Chroma420},
		},
		AudioTrackIdx: 1,
		ProfileHash:   "1080p-h264",
		Container:     "mp4",
	})
	if spec.Hardware.Backend != ffmpeg.BackendVAAPI || spec.Hardware.DevicePath != "/dev/dri/renderD128" {
		t.Fatalf("expected localHW propagated into ProgressiveSpec.Hardware, got %+v", spec.Hardware)
	}

	// 3. probeServerVideoCodecs unions active remote GPU workers with local encoders
	// even when local ffmpeg binary is unavailable.
	reg := compute.NewWorkerRegistry(compute.NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()
	if err := reg.Heartbeat(ctx, compute.WorkerRecord{
		WorkerID:     "gpu-amd",
		AdvertiseURL: "http://10.0.0.10:8098",
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}, {Codec: "hevc", MaxBitDepth: 10}},
		},
		EncodeSlots: 4,
		FreeSlots:   4,
	}); err != nil {
		t.Fatalf("Heartbeat gpu-amd: %v", err)
	}
	if err := reg.Heartbeat(ctx, compute.WorkerRecord{
		WorkerID:     "gpu-intel",
		AdvertiseURL: "http://10.0.0.11:8098",
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Encode:  []ffmpeg.CodecCap{{Codec: "av1", MaxBitDepth: 10}},
		},
		EncodeSlots: 4,
		FreeSlots:   4,
	}); err != nil {
		t.Fatalf("Heartbeat gpu-intel: %v", err)
	}
	codecs := compute.ProbeServerVideoCodecs(ctx, "/nonexistent-ffmpeg", reg)
	if strings.Join(codecs, ",") != "h264,hevc,av1" {
		t.Fatalf("ProbeServerVideoCodecs = %v, want [h264 hevc av1]", codecs)
	}
	if err := reg.MarkDraining(ctx, "gpu-intel", true); err != nil {
		t.Fatalf("MarkDraining: %v", err)
	}
	codecsAfterDrain := compute.ProbeServerVideoCodecs(ctx, "/nonexistent-ffmpeg", reg)
	if strings.Join(codecsAfterDrain, ",") != "h264,hevc" {
		t.Fatalf("ProbeServerVideoCodecs after drain = %v, want [h264 hevc]", codecsAfterDrain)
	}
}

func TestSchedulerTranscodeAdapterZeroDoublePutEndToEnd(t *testing.T) {
	ring, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	segStore := &countingSegCache{
		Store: ring,
		puts:  make(map[segcache.SegmentKey]int),
	}

	runner := staticRunnerFunc(func(_ context.Context, req compute.SegmentRequest, emit func(int, []byte) error) error {
		if err := emit(-1, []byte("init-"+req.Mode)); err != nil {
			return err
		}
		return emit(0, []byte("seg0-"+req.Mode))
	})
	sched, err := compute.NewScheduler(runner, segStore, compute.SchedulerConfig{
		MaxPoolSlots: 2,
		SeekDebounce: -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	adapter := mpcompute.NewAdapter(mpcompute.AdapterConfig{Scheduler: sched})
	if !adapter.CachesSegments() {
		t.Fatalf("expected schedulerTranscodeAdapter.CachesSegments() == true")
	}

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/sample.ts": []byte("mpegts-bytes"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memBackend.Close() }()

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:   signer,
		Segments: segStore,
		Assets: singleAssetResolver{
			asset: mediaplane.AssetMeta{
				AssetID:       777,
				LibraryID:     1,
				RelPath:       "movies/sample.ts",
				FileSize:      12,
				Container:     "mpegts",
				DurationMS:    12000,
				MediaRevision: 1,
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "dts", Channels: 6}},
			},
			backend: memBackend,
		},
		Transcoder:     adapter,
		GridDurationMS: 4000,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	tok, _, err := mpSvc.MintAssetTicket(ticket.Claims{
		UserID:         1,
		SessionID:      303,
		AssetID:        777,
		MediaRevision:  1,
		AllowTranscode: true,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}
	h := mpSvc.Handler()

	paths := []string{
		"/media/v1/assets/777/transcode/1080p-h264/init.mp4?ticket=" + tok,
		"/media/v1/assets/777/transcode/1080p-h264/seg/0.m4s?ticket=" + tok,
		"/media/v1/assets/777/hybrid/hybrid-aac/audio/audio-1/init.mp4?ticket=" + tok,
		"/media/v1/assets/777/hybrid/hybrid-aac/audio/audio-1/seg/0.m4s?ticket=" + tok,
	}
	for _, p := range paths {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", p, rec.Code, rec.Body.String())
		}
	}

	segStore.mu.Lock()
	goc := segStore.getOrCompute
	putsCopy := make(map[segcache.SegmentKey]int, len(segStore.puts))
	for k, v := range segStore.puts {
		putsCopy[k] = v
	}
	segStore.mu.Unlock()

	if goc != 0 {
		t.Fatalf("expected 0 GetOrCompute calls for schedulerTranscodeAdapter, got %d", goc)
	}
	for _, key := range []segcache.SegmentKey{
		{AssetID: 777, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: -1},
		{AssetID: 777, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: 0},
		{AssetID: 777, MediaRevision: 1, ProfileHash: "hybrid-aac", Track: "audio-1", Index: -1},
		{AssetID: 777, MediaRevision: 1, ProfileHash: "hybrid-aac", Track: "audio-1", Index: 0},
	} {
		if putsCopy[key] != 1 {
			t.Fatalf("expected exactly 1 segcache.Put for %+v (zero double S3 Put), got %d", key, putsCopy[key])
		}
	}
}


