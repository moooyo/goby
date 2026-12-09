package main

import (
	"context"
	"encoding/json"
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

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestFFprobeFallbackJSONParsing(t *testing.T) {
	sample := `{
		"format": {
			"format_name": "matroska,webm",
			"duration": "7200.500",
			"bit_rate": "24500000"
		},
		"streams": [
			{
				"index": 0,
				"codec_type": "video",
				"codec_name": "hevc",
				"profile": "Main 10",
				"pix_fmt": "yuv420p10le",
				"width": 3840,
				"height": 2160,
				"color_space": "bt2020nc",
				"color_transfer": "smpte2084",
				"side_data_list": [
					{"side_data_type": "DOVI configuration record", "dv_profile": 8}
				]
			},
			{
				"index": 1,
				"codec_type": "audio",
				"codec_name": "eac3",
				"channels": 6,
				"channel_layout": "5.1(side)",
				"sample_rate": "48000",
				"tags": {"language": "eng", "title": "English 5.1"},
				"disposition": {"default": 1, "forced": 0}
			},
			{
				"index": 2,
				"codec_type": "subtitle",
				"codec_name": "subrip",
				"tags": {"language": "chi", "title": "简体中文"},
				"disposition": {"default": 0, "forced": 1}
			}
		],
		"chapters": [
			{"start_time": "0.000", "end_time": "120.250", "tags": {"title": "Opening"}}
		]
	}`

	facts, err := parseFFprobeJSON([]byte(sample), "mkv")
	if err != nil {
		t.Fatalf("parseFFprobeJSON failed: %v", err)
	}
	if facts.Container != "mkv" || facts.DurationMS != 7200500 || facts.BitrateBPS != 24500000 || facts.ProbeSource != "ffprobe" {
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

		w.WriteHeader(http.StatusOK)
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{Index: -1, Data: []byte("fake-init-mp4")})
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{Index: int32(hdr.StartSegment), Data: []byte("remote-hdr-tonemapped-seg0")})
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
		UserID:        1,
		SessionID:     42,
		AssetID:       501,
		MediaRevision: 1,
		PolicyVersion: 1,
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
		Local:  &compute.LocalFFmpegRunner{FFmpegBin: "/nonexistent-ffmpeg-for-fallback-check"},
	}

	err = hybrid.RunStream(ctx, compute.SegmentRequest{
		SessionID: 1, AssetID: 1, MediaRevision: 1, ProfileHash: "720p",
		Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: compute.ModeWindowCMAF,
		SourceRangeURL: "http://example.invalid/direct",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input: "/tmp/local.mkv", VideoStreamIndex: 0, AudioStreamIndex: 1, VideoCodec: "h264", AudioCodec: "aac",
		},
	}, func(int, []byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "nonexistent-ffmpeg-for-fallback-check") {
		t.Fatalf("expected fallback to LocalFFmpegRunner when no healthy remote worker exists, got: %v", err)
	}
}

type memEmbeddedSubStore struct {
	mu     sync.Mutex
	codecs map[int]string
	blobs  map[int]string
}

func (s *memEmbeddedSubStore) ReplaceExternalSubtitles(context.Context, int64, []ExternalSubtitleRecord) error {
	return nil
}

func (s *memEmbeddedSubStore) GetEmbeddedSubtitleCodecs(context.Context, int64) (map[int]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[int]string, len(s.codecs))
	for k, v := range s.codecs {
		cp[k] = v
	}
	return cp, nil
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
		t.Skip("ffmpeg not installed on local workstation")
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
		FFmpegBin:    ffmpegBin,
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
