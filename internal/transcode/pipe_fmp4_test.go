package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/fmp4"
)

type recordingPipeSink struct {
	mu       sync.Mutex
	init     []byte
	frags    []fmp4.StreamFragment
	finished bool
	finishCh chan struct{}
	fragCh   chan struct{}
	err      error
	failInit error
	failFrag error
}

func newRecordingPipeSink() *recordingPipeSink {
	return &recordingPipeSink{
		finishCh: make(chan struct{}),
		fragCh:   make(chan struct{}, 16),
	}
}

func (s *recordingPipeSink) PublishInit(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failInit != nil {
		return s.failInit
	}
	s.init = bytes.Clone(data)
	return nil
}

func (s *recordingPipeSink) PublishFragment(frag fmp4.StreamFragment) error {
	s.mu.Lock()
	if s.failFrag != nil {
		err := s.failFrag
		s.mu.Unlock()
		return err
	}
	s.frags = append(s.frags, frag)
	s.mu.Unlock()
	select {
	case s.fragCh <- struct{}{}:
	default:
	}
	return nil
}

func (s *recordingPipeSink) Finish(err error) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.err = err
	close(s.finishCh)
	s.mu.Unlock()
}

func syntheticPipeAVCC() []byte {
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

func buildSyntheticPipeFMP4Stream(t *testing.T, fragCount int) ([]byte, [][]byte) {
	if t != nil {
		t.Helper()
	}
	initBytes, err := fmp4.BuildInitSegment([]fmp4.TrackConfig{
		{
			TrackID:     1,
			Codec:       fmp4.CodecH264,
			Timescale:   90000,
			Width:       320,
			Height:      180,
			CodecConfig: syntheticPipeAVCC(),
		},
	})
	if err != nil {
		if t != nil {
			t.Fatalf("BuildInitSegment: %v", err)
		}
		panic(err)
	}
	segs := make([][]byte, 0, fragCount)
	for i := range fragCount {
		seg, err := fmp4.BuildMediaSegment(uint32(i+1), []fmp4.SegmentTrack{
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
			if t != nil {
				t.Fatalf("BuildMediaSegment(%d): %v", i+1, err)
			}
			panic(err)
		}
		segs = append(segs, seg)
	}
	return initBytes, segs
}

func containsArgPair(args []string, key, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key && args[i+1] == val {
			return true
		}
	}
	return false
}

func TestBuildPipeFMP4ArgsValidCases(t *testing.T) {
	t.Run("video_and_audio_h264_aac_file", func(t *testing.T) {
		args, err := BuildPipeFMP4Args(PipeFMP4Spec{
			InputPath:        "/media/movie.mkv",
			StartSeconds:     12.5,
			DurationSeconds:  30,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			VideoPreset:      "ultrafast",
			VideoBitrate:     2_500_000,
			Width:            1280,
			Height:           720,
			FrameRate:        24,
			AudioCodec:       "aac",
			AudioBitrate:     128_000,
			AudioChannels:    2,
			AudioSampleRate:  48000,
			SegmentSeconds:   2,
			Threads:          4,
		})
		if err != nil {
			t.Fatalf("BuildPipeFMP4Args: %v", err)
		}

		for _, pair := range [][2]string{
			{"-protocol_whitelist", "file,pipe"},
			{"-ss", "12.500"},
			{"-i", "/media/movie.mkv"},
			{"-t", "30.000"},
			{"-map", "0:0"},
			{"-map", "0:1"},
			{"-c:v", "libx264"},
			{"-preset", "ultrafast"},
			{"-vf", "scale=w=1280:h=720,format=yuv420p"},
			{"-r", "24"},
			{"-g", "48"},
			{"-tag:v", "avc1"},
			{"-c:a", "aac"},
			{"-use_editlist", "0"},
			{"-movflags", "frag_keyframe+empty_moov+default_base_moof+omit_tfhd_offset"},
			{"-f", "mp4"},
		} {
			if !containsArgPair(args, pair[0], pair[1]) {
				t.Errorf("missing %s %s in args: %v", pair[0], pair[1], args)
			}
		}
		if args[len(args)-1] != "pipe:1" {
			t.Errorf("final arg = %q, want pipe:1", args[len(args)-1])
		}
	})

	t.Run("audio_only_adds_frag_duration", func(t *testing.T) {
		args, err := BuildPipeFMP4Args(PipeFMP4Spec{
			InputPath:        "/media/track.flac",
			VideoStreamIndex: -1,
			AudioStreamIndex: 0,
			AudioCodec:       "aac",
			SegmentSeconds:   3,
		})
		if err != nil {
			t.Fatalf("BuildPipeFMP4Args audio-only: %v", err)
		}
		if !slices.Contains(args, "-vn") {
			t.Errorf("expected -vn in audio-only args: %v", args)
		}
		if !containsArgPair(args, "-frag_duration", "3000000") {
			t.Errorf("expected -frag_duration 3000000 in args: %v", args)
		}
	})

	t.Run("lavfi_multi_input", func(t *testing.T) {
		args, err := BuildPipeFMP4Args(PipeFMP4Spec{
			Inputs: []PipeFMP4Input{
				{Format: "lavfi", Source: "testsrc2=size=320x180:rate=24:duration=4"},
				{Format: "lavfi", Source: "sine=frequency=440:sample_rate=48000:duration=4"},
			},
			VideoInputIndex:  0,
			VideoStreamIndex: 0,
			AudioInputIndex:  1,
			AudioStreamIndex: 0,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			SegmentSeconds:   2,
		})
		if err != nil {
			t.Fatalf("BuildPipeFMP4Args lavfi: %v", err)
		}
		if !containsArgPair(args, "-map", "0:0") || !containsArgPair(args, "-map", "1:0") {
			t.Errorf("expected -map 0:0 and -map 1:0: %v", args)
		}
		if !containsArgPair(args, "-f", "lavfi") {
			t.Errorf("expected -f lavfi in args: %v", args)
		}
		foundWhitelist := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-format_whitelist" && strings.Contains(args[i+1], ",lavfi") {
				foundWhitelist = true
			}
		}
		if !foundWhitelist {
			t.Errorf("expected lavfi in -format_whitelist: %v", args)
		}
	})

	t.Run("stream_copy_video_and_audio", func(t *testing.T) {
		args, err := BuildPipeFMP4Args(PipeFMP4Spec{
			InputPath:          "/media/clip.mp4",
			VideoStreamIndex:   0,
			AudioStreamIndex:   1,
			VideoCodec:         "copy",
			AudioCodec:         "copy",
			FragDurationMicros: 2_000_000,
		})
		if err != nil {
			t.Fatalf("BuildPipeFMP4Args copy: %v", err)
		}
		if !containsArgPair(args, "-c:v", "copy") || !containsArgPair(args, "-c:a", "copy") {
			t.Errorf("expected copy codecs in args: %v", args)
		}
		if !containsArgPair(args, "-frag_duration", "2000000") {
			t.Errorf("expected -frag_duration 2000000 in args: %v", args)
		}
	})
}

func TestBuildPipeFMP4ArgsValidationRejectsInvalidSpecs(t *testing.T) {
	base := func() PipeFMP4Spec {
		return PipeFMP4Spec{
			InputPath:        "/media/test.mp4",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			SegmentSeconds:   2,
		}
	}

	cases := map[string]func(s *PipeFMP4Spec){
		"empty_input":                func(s *PipeFMP4Spec) { s.InputPath = "" },
		"both_input_path_and_inputs": func(s *PipeFMP4Spec) { s.Inputs = []PipeFMP4Input{{Source: "a.mp4"}} },
		"leading_dash_input":         func(s *PipeFMP4Spec) { s.InputPath = "-evil" },
		"newline_in_input":           func(s *PipeFMP4Spec) { s.InputPath = "/media/a\nb.mp4" },
		"forbidden_input_format": func(s *PipeFMP4Spec) {
			s.InputPath = ""
			s.Inputs = []PipeFMP4Input{{Format: "concat", Source: "list.txt"}}
		},
		"negative_start":          func(s *PipeFMP4Spec) { s.StartSeconds = -1 },
		"nan_duration":            func(s *PipeFMP4Spec) { s.DurationSeconds = math.NaN() },
		"both_streams_disabled":   func(s *PipeFMP4Spec) { s.VideoStreamIndex = -1; s.AudioStreamIndex = -1; s.VideoCodec = ""; s.AudioCodec = "" },
		"duplicate_stream_index":  func(s *PipeFMP4Spec) { s.AudioStreamIndex = 0 },
		"unsupported_video_codec": func(s *PipeFMP4Spec) { s.VideoCodec = "vp9" },
		"unsupported_audio_codec": func(s *PipeFMP4Spec) { s.AudioCodec = "mp3" },
		"odd_dimensions":          func(s *PipeFMP4Spec) { s.Width = 641; s.Height = 360 },
		"width_without_height":    func(s *PipeFMP4Spec) { s.Width = 640 },
		"copy_with_video_bitrate": func(s *PipeFMP4Spec) { s.VideoCodec = "copy"; s.VideoBitrate = 1_000_000 },
		"copy_with_audio_rate":    func(s *PipeFMP4Spec) { s.AudioCodec = "copy"; s.AudioSampleRate = 48000 },
		"bad_video_preset":        func(s *PipeFMP4Spec) { s.VideoPreset = "placebo" },
		"bad_sample_rate":         func(s *PipeFMP4Spec) { s.AudioSampleRate = 12345 },
		"segment_seconds_too_big": func(s *PipeFMP4Spec) { s.SegmentSeconds = 11 },
		"threads_too_many":        func(s *PipeFMP4Spec) { s.Threads = 65 },
		"negative_split_cap":      func(s *PipeFMP4Spec) { s.StreamSplit.MaxFragmentBytes = -1 },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := base()
			mutate(&spec)
			if _, err := BuildPipeFMP4Args(spec); !errors.Is(err, ErrInvalidPlan) {
				t.Fatalf("%s: got %v, want ErrInvalidPlan", name, err)
			}
		})
	}
}

func TestPumpPipeFMP4StreamSyntheticAndRecordedFixture(t *testing.T) {
	t.Run("synthetic_three_fragments", func(t *testing.T) {
		initBytes, segs := buildSyntheticPipeFMP4Stream(t, 3)
		var buf bytes.Buffer
		buf.Write(initBytes)
		for _, seg := range segs {
			buf.Write(seg)
		}

		sink := newRecordingPipeSink()
		if err := pumpPipeFMP4Stream(&buf, fmp4.StreamSplitOptions{}, sink); err != nil {
			t.Fatalf("pumpPipeFMP4Stream: %v", err)
		}
		if !bytes.Equal(sink.init, initBytes) {
			t.Fatalf("init bytes mismatch")
		}
		if len(sink.frags) != 3 {
			t.Fatalf("got %d fragments, want 3", len(sink.frags))
		}
		for i, frag := range sink.frags {
			if frag.Sequence != uint32(i+1) || !frag.Keyframe || frag.DurationSeconds != 2.0 {
				t.Errorf("frag[%d] unexpected metadata: %+v", i, frag)
			}
			if !bytes.Equal(frag.Bytes, segs[i]) {
				t.Errorf("frag[%d] bytes mismatch", i)
			}
		}
	})

	t.Run("recorded_real_ffmpeg_first_fragment", func(t *testing.T) {
		data, _ := progressiveVideoRealFixture(t)
		sink := newRecordingPipeSink()
		if err := pumpPipeFMP4Stream(bytes.NewReader(data), fmp4.StreamSplitOptions{}, sink); err != nil {
			t.Fatalf("pumpPipeFMP4Stream on recorded FFmpeg fixture: %v", err)
		}
		if len(sink.init) == 0 {
			t.Fatal("expected non-empty init from recorded FFmpeg fixture")
		}
		if len(sink.frags) != 1 {
			t.Fatalf("got %d fragments, want 1", len(sink.frags))
		}
		if sink.frags[0].Timescale == 0 || sink.frags[0].DurationTicks == 0 || sink.frags[0].DurationSeconds <= 0 {
			t.Fatalf("unexpected fragment timing from recorded fixture: %+v", sink.frags[0])
		}
	})

	t.Run("empty_stream_returns_malformed", func(t *testing.T) {
		sink := newRecordingPipeSink()
		if err := pumpPipeFMP4Stream(bytes.NewReader(nil), fmp4.StreamSplitOptions{}, sink); !errors.Is(err, fmp4.ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("sink_error_stops_pump", func(t *testing.T) {
		initBytes, segs := buildSyntheticPipeFMP4Stream(t, 2)
		var buf bytes.Buffer
		buf.Write(initBytes)
		buf.Write(segs[0])
		buf.Write(segs[1])

		boom := errors.New("sink full")
		sink := newRecordingPipeSink()
		sink.failFrag = boom
		if err := pumpPipeFMP4Stream(&buf, fmp4.StreamSplitOptions{}, sink); !errors.Is(err, boom) {
			t.Fatalf("got %v, want %v", err, boom)
		}
	})
}

func TestStartPipeFMP4InputValidation(t *testing.T) {
	validSpec := PipeFMP4Spec{
		InputPath:        "/media/test.mp4",
		VideoStreamIndex: 0,
		AudioStreamIndex: -1,
		VideoCodec:       "h264",
	}
	sink := newRecordingPipeSink()

	if _, err := StartPipeFMP4(context.Background(), "", validSpec, sink); !errors.Is(err, ErrStart) {
		t.Fatalf("empty executable: got %v, want ErrStart", err)
	}
	if _, err := StartPipeFMP4(context.Background(), "/bin/ffmpeg\n", validSpec, sink); !errors.Is(err, ErrStart) {
		t.Fatalf("newline executable: got %v, want ErrStart", err)
	}
	if _, err := StartPipeFMP4(context.Background(), "/bin/ffmpeg", validSpec, nil); !errors.Is(err, ErrInvalidPlan) {
		t.Fatalf("nil sink: got %v, want ErrInvalidPlan", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := StartPipeFMP4(canceledCtx, "/bin/ffmpeg", validSpec, sink); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx: got %v, want context.Canceled", err)
	}
}

// TestPipeFMP4HelperProcess is invoked as a subprocess by TestPipeFMP4ProcessLifecycleAndReaping.
func TestPipeFMP4HelperProcess(t *testing.T) {
	if os.Getenv("GOBY_TEST_PIPE_FMP4_HELPER") != "1" {
		return
	}
	mode := os.Getenv("GOBY_TEST_PIPE_FMP4_MODE")
	switch mode {
	case "emit_valid":
		initBytes, segs := buildSyntheticPipeFMP4Stream(nil, 3)
		_, _ = os.Stderr.WriteString("helper diagnostic stderr line\n")
		_, _ = os.Stdout.Write(initBytes)
		for _, seg := range segs {
			_, _ = os.Stdout.Write(seg)
		}
		os.Exit(0)
	case "fail_stderr":
		// Emit > 64 KiB of stderr followed by a sentinel marker, then exit non-zero.
		_, _ = os.Stderr.Write(bytes.Repeat([]byte("A"), maxPipeStderrTailBytes+4096))
		_, _ = os.Stderr.WriteString("SENTINEL_STDERR_FAILURE")
		os.Exit(1)
	case "hang_after_one":
		initBytes, segs := buildSyntheticPipeFMP4Stream(nil, 1)
		_, _ = os.Stdout.Write(initBytes)
		_, _ = os.Stdout.Write(segs[0])
		time.Sleep(60 * time.Second)
		os.Exit(0)
	default:
		os.Exit(2)
	}
}

func TestPipeFMP4ProcessLifecycleAndReaping(t *testing.T) {
	helperArgs := []string{"-test.run=^TestPipeFMP4HelperProcess$"}

	t.Run("clean_exit", func(t *testing.T) {
		t.Setenv("GOBY_TEST_PIPE_FMP4_HELPER", "1")
		t.Setenv("GOBY_TEST_PIPE_FMP4_MODE", "emit_valid")

		sink := newRecordingPipeSink()
		sess, err := startPipeFMP4Process(context.Background(), os.Args[0], helperArgs, fmp4.StreamSplitOptions{}, sink)
		if err != nil {
			t.Fatalf("startPipeFMP4Process: %v", err)
		}
		if err := sess.Wait(); err != nil {
			t.Fatalf("Wait: %v (stderr=%q)", err, sess.Stderr())
		}
		<-sink.finishCh
		if sink.err != nil {
			t.Fatalf("sink.err = %v, want nil", sink.err)
		}
		if len(sink.init) == 0 || len(sink.frags) != 3 {
			t.Fatalf("unexpected sink state: init=%d frags=%d", len(sink.init), len(sink.frags))
		}
		if !strings.Contains(sess.Stderr(), "helper diagnostic stderr line") {
			t.Fatalf("missing stderr diagnostic: %q", sess.Stderr())
		}
	})

	t.Run("nonzero_exit_bounds_stderr", func(t *testing.T) {
		t.Setenv("GOBY_TEST_PIPE_FMP4_HELPER", "1")
		t.Setenv("GOBY_TEST_PIPE_FMP4_MODE", "fail_stderr")

		sink := newRecordingPipeSink()
		sess, err := startPipeFMP4Process(context.Background(), os.Args[0], helperArgs, fmp4.StreamSplitOptions{}, sink)
		if err != nil {
			t.Fatalf("startPipeFMP4Process: %v", err)
		}
		waitErr := sess.Wait()
		if !errors.Is(waitErr, ErrProcess) {
			t.Fatalf("Wait = %v, want ErrProcess", waitErr)
		}
		if !strings.Contains(waitErr.Error(), "SENTINEL_STDERR_FAILURE") {
			t.Fatalf("Wait error missing stderr sentinel: %v", waitErr)
		}
		if len(sess.Stderr()) != maxPipeStderrTailBytes {
			t.Fatalf("stderr tail length = %d, want bounded %d", len(sess.Stderr()), maxPipeStderrTailBytes)
		}
		<-sink.finishCh
		if !errors.Is(sink.err, ErrProcess) {
			t.Fatalf("sink.err = %v, want ErrProcess", sink.err)
		}
	})

	t.Run("close_terminates_and_reaps", func(t *testing.T) {
		t.Setenv("GOBY_TEST_PIPE_FMP4_HELPER", "1")
		t.Setenv("GOBY_TEST_PIPE_FMP4_MODE", "hang_after_one")

		sink := newRecordingPipeSink()
		sess, err := startPipeFMP4Process(context.Background(), os.Args[0], helperArgs, fmp4.StreamSplitOptions{}, sink)
		if err != nil {
			t.Fatalf("startPipeFMP4Process: %v", err)
		}

		select {
		case <-sink.fragCh:
		case <-time.After(5 * time.Second):
			_ = sess.Close()
			t.Fatal("timed out waiting for first fragment")
		}

		start := time.Now()
		if err := sess.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("Close took too long: %v", time.Since(start))
		}
		// Idempotent second Close.
		if err := sess.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		<-sink.finishCh
		if !errors.Is(sink.err, context.Canceled) {
			t.Fatalf("sink.err after Close = %v, want context.Canceled", sink.err)
		}
	})

	t.Run("context_cancel_terminates_and_reaps", func(t *testing.T) {
		t.Setenv("GOBY_TEST_PIPE_FMP4_HELPER", "1")
		t.Setenv("GOBY_TEST_PIPE_FMP4_MODE", "hang_after_one")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		sink := newRecordingPipeSink()
		sess, err := startPipeFMP4Process(ctx, os.Args[0], helperArgs, fmp4.StreamSplitOptions{}, sink)
		if err != nil {
			t.Fatalf("startPipeFMP4Process: %v", err)
		}

		select {
		case <-sink.fragCh:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("timed out waiting for first fragment")
		}

		cancel()
		if err := sess.Wait(); !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait after cancel = %v, want context.Canceled", err)
		}
		<-sink.finishCh
		if !errors.Is(sink.err, context.Canceled) {
			t.Fatalf("sink.err after cancel = %v, want context.Canceled", sink.err)
		}
	})
}
