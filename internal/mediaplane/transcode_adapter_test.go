package mediaplane

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestDefaultAudioBitrateBPS(t *testing.T) {
	cases := []struct {
		codec    string
		channels int
		want     int64
	}{
		{"aac", 0, 192_000},
		{"aac", 1, 192_000},
		{"aac", 2, 192_000},
		{"aac", 3, 256_000},
		{"aac", 4, 256_000},
		{"aac", 5, 384_000},
		{"aac", 6, 384_000},
		{"aac", 8, 512_000},
		{"opus", 0, 128_000},
		{"opus", 1, 128_000},
		{"opus", 2, 128_000},
		{"opus", 4, 192_000},
		{"opus", 6, 256_000},
		{"libopus", 8, 384_000},
	}

	for _, tc := range cases {
		got := DefaultAudioBitrateBPS(tc.codec, tc.channels)
		if got != tc.want {
			t.Errorf("DefaultAudioBitrateBPS(%q, %d) = %d, want %d", tc.codec, tc.channels, got, tc.want)
		}
	}
}

func TestTranscodeAdapterUsesTheDeliveredWindowForFixedGrid(t *testing.T) {
	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{})
	for _, mode := range []string{TranscodeModeWindowCMAF, TranscodeModeAudioCMAF} {
		t.Run(mode, func(t *testing.T) {
			req, err := adapter.BuildSegmentRequest(t.Context(), TranscodeRequest{
				Mode: mode, GridMS: 4000, Asset: AssetMeta{DurationMS: 13_749},
				Claims:       ticket.Claims{SegmentStartMS: 5500, SegmentEndMS: 14_000},
				SegmentIndex: 1, StartMS: 9500, DurationMS: 4249,
			})
			if err != nil {
				t.Fatal(err)
			}
			if req.TotalDurationMS != 8249 {
				t.Fatalf("worker presentation duration = %d, want the clamped 8249 ms window", req.TotalDurationMS)
			}
			if mode == TranscodeModeWindowCMAF && req.WindowSpec.DurationMS != 4249 ||
				mode == TranscodeModeAudioCMAF && req.AudioSpec.DurationMS != 4249 {
				t.Fatal("worker duration must include the complete folded slot")
			}
		})
	}
}

func TestTranscodeAdapterBuildSegmentRequestAudioBitrateScaling(t *testing.T) {
	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{})
	ctx := context.Background()

	t.Run("AudioCMAF scales 6ch AAC to 384kbps and 6ch Opus to 256kbps", func(t *testing.T) {
		aacReq, err := adapter.BuildSegmentRequest(ctx, TranscodeRequest{
			Mode:          TranscodeModeAudioCMAF,
			AudioTrackIdx: 1,
			GridMS:        4000,
			Spec: &TranscodeSpec{
				AudioCodec:    "aac",
				AudioChannels: 6,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(aac 6ch): %v", err)
		}
		if aacReq.AudioSpec == nil || aacReq.AudioSpec.BitrateBPS != 384_000 {
			t.Fatalf("expected 384000 bps for 6ch AAC AudioSpec, got %+v", aacReq.AudioSpec)
		}

		opusReq, err := adapter.BuildSegmentRequest(ctx, TranscodeRequest{
			Mode:          TranscodeModeAudioCMAF,
			AudioTrackIdx: 1,
			GridMS:        4000,
			Spec: &TranscodeSpec{
				AudioCodec:    "opus",
				AudioChannels: 6,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(opus 6ch): %v", err)
		}
		if opusReq.AudioSpec == nil || opusReq.AudioSpec.BitrateBPS != 256_000 {
			t.Fatalf("expected 256000 bps for 6ch Opus AudioSpec, got %+v", opusReq.AudioSpec)
		}
	})

	t.Run("WindowCMAF scales multi-channel audio bitrate and leaves video-only at 0", func(t *testing.T) {
		winReq, err := adapter.BuildSegmentRequest(ctx, TranscodeRequest{
			Mode:          TranscodeModeWindowCMAF,
			Track:         "av",
			AudioTrackIdx: 1,
			GridMS:        4000,
			Spec: &TranscodeSpec{
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				AudioChannels:    8,
				SelectedAudioIdx: 1,
				BurnSubtitleIdx:  -1,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(window 8ch): %v", err)
		}
		if winReq.WindowSpec == nil || winReq.WindowSpec.AudioBitrateBPS != 512_000 {
			t.Fatalf("expected 512000 bps for 8ch AAC WindowSpec, got %+v", winReq.WindowSpec)
		}

		videoOnlyReq, err := adapter.BuildSegmentRequest(ctx, TranscodeRequest{
			Mode:          TranscodeModeWindowCMAF,
			Track:         "video",
			AudioTrackIdx: -1,
			GridMS:        4000,
			Spec: &TranscodeSpec{
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				AudioChannels:    6,
				SelectedAudioIdx: -1,
				BurnSubtitleIdx:  -1,
			},
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest(video-only): %v", err)
		}
		if videoOnlyReq.WindowSpec == nil || videoOnlyReq.WindowSpec.AudioBitrateBPS != 0 {
			t.Fatalf("expected 0 audio bitrate for video-only WindowSpec, got %+v", videoOnlyReq.WindowSpec)
		}
	})

	t.Run("WindowCMAF PreserveHDR distinguishes DoVi P8.1/P7 from DoVi P5", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			dvProfile    int
			dvBLCompatID int
			wantPreserve bool
		}{
			{"DoVi_P8_1", 8, 1, true},
			{"DoVi_P8_unspecified", 8, 0, true},
			{"DoVi_P7", 7, 6, true},
			{"DoVi_P5", 5, 0, false},
		} {
			req, err := adapter.BuildSegmentRequest(ctx, TranscodeRequest{
				Mode:          TranscodeModeWindowCMAF,
				Track:         "video",
				AudioTrackIdx: -1,
				GridMS:        4000,
				Asset: AssetMeta{
					AssetID: 99,
					Video: &VideoTrackMeta{
						Index:         0,
						Codec:         "hevc",
						BitDepth:      10,
						Chroma:        "4:2:0",
						ColorTransfer: "smpte2084",
						DVProfile:     tc.dvProfile,
						DVBLCompatID:  tc.dvBLCompatID,
					},
				},
				Spec: &TranscodeSpec{
					VideoCodec:       "hevc",
					TargetBitDepth:   10,
					ToneMapSDR:       false,
					SelectedAudioIdx: -1,
					BurnSubtitleIdx:  -1,
				},
			})
			if err != nil {
				t.Fatalf("%s: BuildSegmentRequest: %v", tc.name, err)
			}
			if req.WindowSpec == nil {
				t.Fatalf("%s: nil WindowSpec", tc.name)
			}
			if req.WindowSpec.DVProfile != tc.dvProfile || req.WindowSpec.DVBLCompatID != tc.dvBLCompatID {
				t.Fatalf("%s: DV=(%d,%d), want (%d,%d)", tc.name, req.WindowSpec.DVProfile, req.WindowSpec.DVBLCompatID, tc.dvProfile, tc.dvBLCompatID)
			}
			if req.WindowSpec.PreserveHDR != tc.wantPreserve {
				t.Fatalf("%s: PreserveHDR = %v, want %v", tc.name, req.WindowSpec.PreserveHDR, tc.wantPreserve)
			}
		}
	})
}

type stubAdapterFrameRunner struct{}

func (stubAdapterFrameRunner) RunStreamFrames(
	ctx context.Context,
	req compute.SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
		return err
	}
	if err := emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg"), true); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestTranscodeAdapterPropagatesIntentRevisionToSegmentRequest(t *testing.T) {
	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{})

	t.Run("window_cmaf_from_ticket_claims", func(t *testing.T) {
		req, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
			Mode:  TranscodeModeWindowCMAF,
			Track: "video",
			Asset: AssetMeta{AssetID: 55, MediaRevision: 2},
			Claims: ticket.Claims{
				SessionID:      10,
				PlaybackID:     777,
				IntentRevision: 4,
			},
			ProfileHash:   "1080p",
			AudioTrackIdx: -1,
			GridMS:        4000,
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest: %v", err)
		}
		if req.SessionID != 777 || req.IntentRevision != 4 {
			t.Fatalf("got SessionID=%d IntentRevision=%d, want 777, 4", req.SessionID, req.IntentRevision)
		}
	})

	t.Run("audio_cmaf_from_ticket_claims", func(t *testing.T) {
		req, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
			Mode:  TranscodeModeAudioCMAF,
			Track: "audio-0",
			Asset: AssetMeta{AssetID: 56, MediaRevision: 1},
			Claims: ticket.Claims{
				PlaybackID:     888,
				IntentRevision: 7,
			},
			ProfileHash:   "audio-aac",
			AudioTrackIdx: 0,
			GridMS:        4000,
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest: %v", err)
		}
		if req.SessionID != 888 || req.IntentRevision != 7 {
			t.Fatalf("got SessionID=%d IntentRevision=%d, want 888, 7", req.SessionID, req.IntentRevision)
		}
	})
}

func TestTranscodeAdapterObserveCachedSegmentIntentOrdering(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	schedA, err := compute.NewScheduler(stubAdapterFrameRunner{}, cache, compute.SchedulerConfig{
		MaxPoolSlots: 2, LookaheadSegments: 2, IdleTimeout: 30 * time.Second, NodeID: "adapter-node",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = schedA.Close() }()

	adapterA := NewTranscodeAdapter(TranscodeAdapterConfig{Scheduler: schedA})

	if _, err := adapterA.EnsureSegment(ctx, TranscodeRequest{
		Mode:  TranscodeModeWindowCMAF,
		Track: "video",
		Asset: AssetMeta{AssetID: 61, MediaRevision: 1},
		Claims: ticket.Claims{
			PlaybackID:     9123,
			IntentRevision: 1,
		},
		ProfileHash:   "1080p",
		AudioTrackIdx: -1,
		SegmentIndex:  0,
		GridMS:        4000,
	}); err != nil {
		t.Fatalf("adapterA.EnsureSegment(rev=1): %v", err)
	}
	if st := schedA.Stats(); st.ActiveStreams != 1 || st.UsedSlots != 1 {
		t.Fatalf("expected 1 active stream, got %+v", st)
	}

	keyJump := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: 4000},
		AssetID:       61,
		MediaRevision: 1,
		ProfileHash:   "1080p",
		Track:         "video",
		Index:         40,
	}
	adapterA.ObserveCachedSegmentIntent(9123, 2, keyJump, TranscodeModeWindowCMAF, nil)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := schedA.Stats(); st.ActiveStreams == 0 && st.UsedSlots == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := schedA.Stats(); st.ActiveStreams != 0 || st.UsedSlots != 0 {
		t.Fatalf("node-a did not retire rev=1 stream after cached jump rev=2: %+v", st)
	}

	if _, err := adapterA.EnsureSegment(ctx, TranscodeRequest{
		Mode:  TranscodeModeWindowCMAF,
		Track: "video",
		Asset: AssetMeta{AssetID: 61, MediaRevision: 1},
		Claims: ticket.Claims{
			PlaybackID:     9123,
			IntentRevision: 1,
		},
		ProfileHash:   "1080p",
		AudioTrackIdx: -1,
		SegmentIndex:  50,
		GridMS:        4000,
	}); !errors.Is(err, ErrRequestPreempted) {
		t.Fatalf("stale EnsureSegment(rev=1) err = %v, want ErrRequestPreempted", err)
	}
}

type recordingAdapterBatchRunner struct {
	batchSize int
	onRun     func(req compute.SegmentRequest)
}

func (r *recordingAdapterBatchRunner) BatchSize() int { return r.batchSize }

func (r *recordingAdapterBatchRunner) RunStreamFrames(
	_ context.Context,
	req compute.SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	if r.onRun != nil {
		r.onRun(req)
	}
	if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
		return err
	}
	limit := r.batchSize
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
		limit = req.MaxBatchSegments
	}
	for seg := req.SegmentIndex; seg < req.SegmentIndex+limit; seg++ {
		if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg"), true); err != nil {
			return err
		}
	}
	return nil
}

func TestTranscodeAdapterPropagatesSeekByTimeWithoutChangingCacheKey(t *testing.T) {
	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{})

	for _, tc := range []struct {
		name       string
		mode       string
		track      string
		audioIdx   int
		seekByTime bool
	}{
		{name: "video_seek_true", mode: TranscodeModeWindowCMAF, track: "video", audioIdx: -1, seekByTime: true},
		{name: "video_seek_false", mode: TranscodeModeWindowCMAF, track: "video", audioIdx: -1, seekByTime: false},
		{name: "audio_seek_true", mode: TranscodeModeAudioCMAF, track: "audio-0", audioIdx: 0, seekByTime: true},
		{name: "audio_seek_false", mode: TranscodeModeAudioCMAF, track: "audio-0", audioIdx: 0, seekByTime: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := TranscodeRequest{
				SeekByTime:    tc.seekByTime,
				Mode:          tc.mode,
				Track:         tc.track,
				Asset:         AssetMeta{AssetID: 71, MediaRevision: 3, DurationMS: 60_000},
				Claims:        ticket.Claims{PlaybackID: 555, IntentRevision: 2},
				ProfileHash:   "1080p",
				AudioTrackIdx: tc.audioIdx,
				SegmentIndex:  4,
				GridMS:        4000,
			}
			got, err := adapter.BuildSegmentRequest(context.Background(), base)
			if err != nil {
				t.Fatalf("BuildSegmentRequest: %v", err)
			}
			if got.SeekByTime != tc.seekByTime {
				t.Fatalf("got SeekByTime=%v, want %v", got.SeekByTime, tc.seekByTime)
			}
			other := base
			other.SeekByTime = !tc.seekByTime
			gotOther, err := adapter.BuildSegmentRequest(context.Background(), other)
			if err != nil {
				t.Fatalf("BuildSegmentRequest(other): %v", err)
			}
			if got.CacheKey(4) != gotOther.CacheKey(4) {
				t.Fatalf("CacheKey changed with SeekByTime: %+v vs %+v", got.CacheKey(4), gotOther.CacheKey(4))
			}
		})
	}
}

func TestTranscodeAdapterSeekByTimeClampsSingleSegmentThenNumberedResumesBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var dispatched []compute.SegmentRequest
	runner := &recordingAdapterBatchRunner{
		batchSize: 4,
		onRun: func(req compute.SegmentRequest) {
			dispatched = append(dispatched, req)
		},
	}
	sched, err := compute.NewScheduler(runner, cache, compute.SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{Scheduler: sched})
	makeReq := func(seg int, seekByTime bool, intentRev int64) TranscodeRequest {
		return TranscodeRequest{
			SeekByTime:    seekByTime,
			Mode:          TranscodeModeWindowCMAF,
			Track:         "video",
			Asset:         AssetMeta{AssetID: 72, MediaRevision: 1, DurationMS: 120_000},
			Claims:        ticket.Claims{PlaybackID: 9901, IntentRevision: intentRev},
			ProfileHash:   "1080p",
			AudioTrackIdx: -1,
			SegmentIndex:  seg,
			GridMS:        4000,
		}
	}

	if _, err := adapter.EnsureSegment(ctx, makeReq(20, true, 1)); err != nil {
		t.Fatalf("EnsureSegment(prime seg=20, SeekByTime=true): %v", err)
	}
	if _, err := adapter.EnsureSegment(ctx, makeReq(0, true, 2)); err != nil {
		t.Fatalf("EnsureSegment(seg=0, SeekByTime=true): %v", err)
	}
	if len(dispatched) != 2 || dispatched[1].SegmentIndex != 0 || dispatched[1].MaxBatchSegments != 1 || !dispatched[1].SeekByTime {
		t.Fatalf("repeated seek dispatch = %+v, want seg=0 MaxBatchSegments=1 SeekByTime=true", dispatched)
	}

	if _, err := adapter.StreamSegmentHandles(ctx, makeReq(1, false, 2), func(mediaframe.Header, *segcache.SegmentHandle) error { return nil }); err != nil {
		t.Fatalf("StreamSegmentHandles(seg=1, SeekByTime=false): %v", err)
	}
	if len(dispatched) != 3 || dispatched[2].SegmentIndex != 1 || dispatched[2].MaxBatchSegments != 0 || dispatched[2].SeekByTime {
		t.Fatalf("numbered dispatch = %+v, want seg=1 MaxBatchSegments=0 SeekByTime=false", dispatched)
	}
}

func TestErrPoolBusyImplementsPoolExhaustedAndRetryAfter(t *testing.T) {
	var pe poolExhaustedError
	if !errors.As(compute.ErrPoolBusy, &pe) || !pe.PoolExhausted() {
		t.Fatalf("compute.ErrPoolBusy must satisfy poolExhaustedError")
	}
	var ra retryAfterError
	if !errors.As(compute.ErrPoolBusy, &ra) || ra.RetryAfterSeconds() != 2 {
		t.Fatalf("compute.ErrPoolBusy must satisfy retryAfterError(2)")
	}
}

func TestTranscodeAdapterBuildSegmentRequestPOSIXPrefersLocalFDOverRemoteRangeURL(t *testing.T) {
	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "movie.mkv"), []byte("posix-movie"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movie.mkv": []byte("mem-movie")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memBackend.Close() }()

	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{})
	stubRangeURL := func(context.Context) (string, func(), error) {
		return "http://127.0.0.1:18080/range/test", func() {}, nil
	}

	for _, tc := range []struct {
		name     string
		mode     string
		track    string
		audioIdx int
	}{
		{name: "Tier3_window_cmaf", mode: TranscodeModeWindowCMAF, track: "video", audioIdx: -1},
		{name: "Tier2_audio_cmaf", mode: TranscodeModeAudioCMAF, track: "audio-0", audioIdx: 0},
	} {
		t.Run(tc.name+"_POSIX", func(t *testing.T) {
			segReq, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
				Mode:               tc.mode,
				Track:              tc.track,
				AudioTrackIdx:      tc.audioIdx,
				GridMS:             4000,
				Asset:              AssetMeta{AssetID: 91, RelPath: "movie.mkv", DurationMS: 16_000},
				Backend:            posixBackend,
				OpenRemoteRangeURL: stubRangeURL,
			})
			if err != nil {
				t.Fatalf("BuildSegmentRequest(posix): %v", err)
			}
			if segReq.OpenLocalFile == nil {
				t.Fatal("expected non-nil OpenLocalFile for POSIX backend")
			}
			f, err := segReq.OpenLocalFile(context.Background())
			if err != nil {
				t.Fatalf("OpenLocalFile: %v", err)
			}
			_ = f.Close()
			if segReq.OpenRemoteRangeURL != nil {
				t.Fatal("POSIX BuildSegmentRequest unexpectedly attached OpenRemoteRangeURL")
			}
			if tc.mode == TranscodeModeWindowCMAF && segReq.WindowSpec.Input != "" {
				t.Fatalf("POSIX WindowSpec.Input = %q, want empty", segReq.WindowSpec.Input)
			}
			if tc.mode == TranscodeModeAudioCMAF && segReq.AudioSpec.Input != "" {
				t.Fatalf("POSIX AudioSpec.Input = %q, want empty", segReq.AudioSpec.Input)
			}
		})

		t.Run(tc.name+"_NonPOSIX", func(t *testing.T) {
			segReq, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
				Mode:               tc.mode,
				Track:              tc.track,
				AudioTrackIdx:      tc.audioIdx,
				GridMS:             4000,
				Asset:              AssetMeta{AssetID: 92, RelPath: "movie.mkv", DurationMS: 16_000},
				Backend:            memBackend,
				OpenRemoteRangeURL: stubRangeURL,
			})
			if err != nil {
				t.Fatalf("BuildSegmentRequest(mem): %v", err)
			}
			if segReq.OpenLocalFile != nil {
				t.Fatal("expected nil OpenLocalFile for MemoryBackend")
			}
			if segReq.OpenRemoteRangeURL == nil {
				t.Fatal("non-POSIX BuildSegmentRequest missing OpenRemoteRangeURL")
			}
			if tc.mode == TranscodeModeWindowCMAF && segReq.WindowSpec.Input != "" {
				t.Fatalf("non-POSIX WindowSpec.Input = %q, want empty", segReq.WindowSpec.Input)
			}
			if tc.mode == TranscodeModeAudioCMAF && segReq.AudioSpec.Input != "" {
				t.Fatalf("non-POSIX AudioSpec.Input = %q, want empty", segReq.AudioSpec.Input)
			}
		})
	}
}

func TestTranscodeAdapterBurnSubtitleFailureDoesNotPoisonSegcache(t *testing.T) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runnerCalls := 0
	runner := &recordingAdapterBatchRunner{
		batchSize: 1,
		onRun: func(_ compute.SegmentRequest) {
			runnerCalls++
		},
	}
	sched, err := compute.NewScheduler(runner, cache, compute.SchedulerConfig{
		MaxPoolSlots:  1,
		BatchSegments: 1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{
		Scheduler:    sched,
		DerivedBlobs: blob.NewMemoryStore(), // empty store: subtitle blob is missing!
		BurnSubDir:   t.TempDir(),
	})

	missingBlobKey := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	req := TranscodeRequest{
		Mode:        TranscodeModeWindowCMAF,
		Track:       "video",
		ProfileHash: "1080p-burn-s2",
		GridMS:      4000,
		Asset: AssetMeta{
			AssetID:       777,
			MediaRevision: 1,
			DurationMS:    60_000,
			Subtitles: []SubtitleMeta{
				{Index: 2, Codec: "ass", BlobKey: missingBlobKey},
			},
		},
		Claims: ticket.Claims{PlaybackID: 1, IntentRevision: 1},
		Spec: &TranscodeSpec{
			VideoCodec:       "h264",
			TargetWidth:      1920,
			TargetHeight:     1080,
			VideoBitrateBPS:  4_000_000,
			SelectedAudioIdx: -1,
			BurnSubtitleIdx:  2,
		},
	}

	if _, err := adapter.BuildSegmentRequest(ctx, req); err == nil {
		t.Fatal("BuildSegmentRequest succeeded despite missing burn subtitle blob; would poison segcache with clean video")
	}
	if _, err := adapter.EnsureSegment(ctx, req); err == nil {
		t.Fatal("EnsureSegment succeeded despite missing burn subtitle blob")
	}
	if runnerCalls != 0 {
		t.Fatalf("transcode runner invoked %d times on burn-subtitle failure, want 0", runnerCalls)
	}
	segKey := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: 4000},
		AssetID:       777,
		MediaRevision: 1,
		ProfileHash:   "1080p-burn-s2",
		Track:         "video",
		Index:         0,
	}
	if cache.Resident(segKey) {
		t.Fatal("segcache was poisoned with clean video under burn-in ProfileHash")
	}
}

func TestTranscodeAdapterPOSIXSkipsRedundantStatWhenFileSizeKnown(t *testing.T) {
	tmpDir := t.TempDir()
	posixBackend, err := storage.NewPOSIXBackend(tmpDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	adapter := NewTranscodeAdapter(TranscodeAdapterConfig{})

	// 1. With FileSize > 0, BuildSegmentRequest does NOT call posix.Stat before Scheduler coalescing;
	//    missing-file validation is deferred to OpenLocalFile on actual worker launch.
	segReq, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
		Mode:          TranscodeModeWindowCMAF,
		Track:         "video",
		AudioTrackIdx: -1,
		GridMS:        4000,
		Asset:         AssetMeta{AssetID: 95, RelPath: "missing.mkv", FileSize: 1024, DurationMS: 16_000},
		Backend:       posixBackend,
	})
	if err != nil {
		t.Fatalf("BuildSegmentRequest with FileSize>0 unexpectedly failed: %v", err)
	}
	if segReq.OpenLocalFile == nil {
		t.Fatal("expected non-nil OpenLocalFile")
	}
	if f, openErr := segReq.OpenLocalFile(context.Background()); !errors.Is(openErr, storage.ErrNotFound) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("OpenLocalFile(missing.mkv) err = %v, want storage.ErrNotFound", openErr)
	}

	// 2. Path traversal is still rejected immediately in-memory without touching disk.
	if _, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
		Mode:          TranscodeModeWindowCMAF,
		Track:         "video",
		AudioTrackIdx: -1,
		GridMS:        4000,
		Asset:         AssetMeta{AssetID: 96, RelPath: "../escape.mkv", FileSize: 1024, DurationMS: 16_000},
		Backend:       posixBackend,
	}); !errors.Is(err, storage.ErrInvalidPath) {
		t.Fatalf("BuildSegmentRequest(traversal) err = %v, want storage.ErrInvalidPath", err)
	}

	// 3. When FileSize == 0, legacy Stat fallback still validates existence eagerly.
	if _, err := adapter.BuildSegmentRequest(context.Background(), TranscodeRequest{
		Mode:          TranscodeModeWindowCMAF,
		Track:         "video",
		AudioTrackIdx: -1,
		GridMS:        4000,
		Asset:         AssetMeta{AssetID: 97, RelPath: "missing.mkv", FileSize: 0, DurationMS: 16_000},
		Backend:       posixBackend,
	}); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("BuildSegmentRequest(FileSize=0, missing) err = %v, want storage.ErrNotFound", err)
	}
}
