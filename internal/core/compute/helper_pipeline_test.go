package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func consumeMediaFrameInlineParts(
	r io.Reader,
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error,
) (bool, error) {
	return ConsumeMediaFrameArenaParts(r, nil, opts, func(segIndex int, part StreamPart, isFinal bool) error {
		raw, err := part.Bytes()
		if err != nil {
			return err
		}
		return emit(segIndex, part.Header, raw, isFinal)
	})
}

func TestBuildHelperPayloadDefaultsToMediaFrameV1(t *testing.T) {
	winPayload, _, _, err := BuildHelperPayload(SegmentRequest{
		Mode:         ModeWindowCMAF,
		SegmentIndex: 3,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:        "/tmp/movie.mkv",
			VideoCodec:   "h264",
			TargetWidth:  1920,
			TargetHeight: 1080,
		},
	}, "j1", "local_file", "", hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware})
	if err != nil {
		t.Fatalf("BuildHelperPayload(window): %v", err)
	}
	if winPayload.OutputFraming != helperwire.FramingMediaFrameV1 || winPayload.StartSegment != 3 {
		t.Fatalf("window payload = %+v", winPayload)
	}

	fullSched := make([]cmaf.SegmentSpec, 12)
	fullSched[10] = cmaf.SegmentSpec{StartMS: 40_000, EndMS: 43_200}
	fullSched[11] = cmaf.SegmentSpec{StartMS: 43_200, EndMS: 47_900}
	audSchedulePayload, _, _, err := BuildHelperPayload(SegmentRequest{
		Mode:            ModeAudioCMAF,
		SegmentIndex:    10,
		SegmentSchedule: fullSched,
		AudioSpec: &hwspec.AudioTranscodeSpec{
			Input:      "/tmp/movie.mkv",
			AudioCodec: "aac",
		},
	}, "j2", "local_file", "", hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware})
	if err != nil {
		t.Fatalf("BuildHelperPayload(audio schedule): %v", err)
	}
	if audSchedulePayload.OutputFraming != helperwire.FramingMediaFrameV1 {
		t.Fatalf("audio schedule OutputFraming = %q, want %q", audSchedulePayload.OutputFraming, helperwire.FramingMediaFrameV1)
	}
	if audSchedulePayload.StartSegment != 10 || audSchedulePayload.StartMS != 40_000 || len(audSchedulePayload.SegmentSchedule) != 2 || audSchedulePayload.SegmentSchedule[1].EndMS != 47_900 {
		t.Fatalf("audio schedule fields = startSeg:%d startMS:%d schedule:%+v", audSchedulePayload.StartSegment, audSchedulePayload.StartMS, audSchedulePayload.SegmentSchedule)
	}

}

func TestConsumeHelperOutputMediaFrameChunkedAndCoalesced(t *testing.T) {
	buildStream := func() *bytes.Buffer {
		var buf bytes.Buffer
		w := mediaframe.NewWriter(&buf)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeHeartbeat, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: 0, StartUS: 20_000_000, DurationUS: 250_000}, []byte("S5P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: 1, StartUS: 20_250_000, DurationUS: 500_000}, []byte("S5P1"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagFinalPart | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 6, PartIndex: 0, StartUS: 24_000_000, DurationUS: 4_000_000}, []byte("S6P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
		return &buf
	}

	type emitted struct {
		idx   int
		data  string
		final bool
	}

	// 1. Chunked mode: progressive parts emitted individually, stopping at MaxSegments=1.
	var gotChunked []emitted
	reached, err := consumeMediaFrameInlineParts(buildStream(), MediaFrameConsumeOptions{Chunked: true, MaxSegments: 1}, func(segIndex int, _ mediaframe.Header, data []byte, isFinal bool) error {
		gotChunked = append(gotChunked, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("consumeMediaFrameInlineParts(chunked): %v", err)
	}
	if !reached {
		t.Fatal("expected windowReached=true when MaxSegments=1")
	}
	if len(gotChunked) != 3 || gotChunked[0].idx != -1 || gotChunked[0].data != "INIT" || gotChunked[1].idx != 5 || gotChunked[1].final || gotChunked[2].idx != 5 || !gotChunked[2].final {
		t.Fatalf("unexpected chunked emissions: %+v", gotChunked)
	}

	// 2. Non-chunked mode: parts of segment 5 coalesced into one complete segment.
	var gotCoalesced []emitted
	reached, err = consumeMediaFrameInlineParts(buildStream(), MediaFrameConsumeOptions{Chunked: false}, func(segIndex int, _ mediaframe.Header, data []byte, isFinal bool) error {
		gotCoalesced = append(gotCoalesced, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("consumeMediaFrameInlineParts(coalesced): %v", err)
	}
	if reached {
		t.Fatal("expected windowReached=false when MaxSegments=0")
	}
	if len(gotCoalesced) != 3 || gotCoalesced[1].idx != 5 || gotCoalesced[1].data != "S5P0S5P1" || !gotCoalesced[1].final || gotCoalesced[2].idx != 6 || gotCoalesced[2].data != "S6P0" {
		t.Fatalf("unexpected coalesced emissions: %+v", gotCoalesced)
	}

	// 3. TypeError frame surfaces structured remote error.
	var errBuf bytes.Buffer
	ew := mediaframe.NewWriter(&errBuf)
	_ = ew.WriteError(3, mediaframe.ErrorPayload{Code: "encode_failed", Message: "vaapi surface lost"})
	_, err = consumeMediaFrameInlineParts(&errBuf, MediaFrameConsumeOptions{Chunked: true}, func(int, mediaframe.Header, []byte, bool) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "encode_failed") {
		t.Fatalf("expected encode_failed error, got %v", err)
	}
}

const (
	envComputeCrashHelper = "GO_WANT_COMPUTE_CRASH_HELPER"
	envComputeCrashCount  = "GO_COMPUTE_CRASH_COUNT_FILE"
)

func TestComputeCrashMockHelperSubprocess(t *testing.T) {
	if os.Getenv(envComputeCrashHelper) != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	_ = conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWContextWarm: false,
		SupportedJobs: []string{helperwire.JobKindTranscode},
	})
	countFile := os.Getenv(envComputeCrashCount)
	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op == helperwire.OpShutdown {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			continue
		}
		var outFD *os.File
		for i, role := range msg.FDs {
			if i < len(rxFDs) && role == helperwire.FDRoleOut {
				outFD = rxFDs[i]
			} else if i < len(rxFDs) {
				_ = rxFDs[i].Close()
			}
		}
		var job helperwire.JobStartPayload
		_ = json.Unmarshal(msg.Spec, &job)
		if msg.JobID != job.JobID || msg.StreamKey != job.StreamKey {
			if outFD != nil {
				_ = outFD.Close()
			}
			os.Exit(43)
		}

		if countFile != "" {
			if f, ferr := os.OpenFile(countFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
				_, _ = f.WriteString("1\n")
				_ = f.Close()
			}
		}

		// Busy asset simulates a helper returning JobError{Code: "busy"}.
		if strings.Contains(job.StreamKey, "a777:") {
			if outFD != nil {
				_ = outFD.Close()
			}
			_ = conn.Send(helperwire.Message{Op: helperwire.OpErr, ID: msg.ID, JobID: job.JobID, Code: "busy", Message: "worker slots saturated"})
			continue
		}
		// Poison asset always crashes; transient asset crashes only on first invocation!
		if strings.Contains(job.StreamKey, "a999:") {
			if outFD != nil {
				_ = outFD.Close()
			}
			os.Exit(42)
		}
		if strings.Contains(job.StreamKey, "a888:") {
			raw, _ := os.ReadFile(countFile)
			if strings.Count(string(raw), "\n") == 1 {
				if outFD != nil {
					_ = outFD.Close()
				}
				os.Exit(42)
			}
		}

		if outFD != nil {
			fw := mediaframe.NewWriter(outFD)
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
			_ = fw.WriteFrame(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
				SegIndex:   uint32(job.StartSegment),
				PartIndex:  0,
				StartUS:    int64(job.StartSegment) * 4_000_000,
				DurationUS: 4_000_000,
			}, []byte("SEG-OK"))
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
			_ = outFD.Close()
		}
		_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: msg.ID, JobID: job.JobID, Frames: 1})
	}
}

func TestHelperPoolRunnerSingleRetryAndPoisonAssetCircuitBreaker(t *testing.T) {
	tmpDir := t.TempDir()
	countFile := filepath.Join(tmpDir, "invocations.log")
	t.Setenv(envComputeCrashHelper, "1")
	t.Setenv(envComputeCrashCount, countFile)

	pool := gpupool.New(gpupool.Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=^TestComputeCrashMockHelperSubprocess$", "--"},
		PoolSize:           2,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      time.Second,
		AcquireWait:        2 * time.Second,
		RespawnBaseBackoff: 10 * time.Millisecond,
		CacheDir:           filepath.Join(tmpDir, "cache"),
		Hardware:           hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer pool.Close(context.Background())

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	runner := &HelperPoolRunner{
		Pool:      pool,
		Hardware:  hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		PoisonTTL: 5 * time.Minute,
		Now:       func() time.Time { return now },
	}

	makeReq := func(assetID int64) SegmentRequest {
		return SegmentRequest{
			SessionID:      1,
			AssetID:        assetID,
			MediaRevision:  1,
			ProfileHash:    "720p-h264",
			Track:          "video",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:        "/tmp/test.mkv",
				VideoCodec:   "h264",
				TargetWidth:  1280,
				TargetHeight: 720,
			},
		}
	}

	// 1. Transient single helper crash on asset 888 transparently retries once and succeeds!
	var gotFrames []mediaframe.Header
	if err := runner.RunStreamFrames(ctx, makeReq(888), func(_ int, hdr mediaframe.Header, _ []byte, _ bool) error {
		gotFrames = append(gotFrames, hdr)
		return nil
	}); err != nil {
		t.Fatalf("transient crash retry failed: %v", err)
	}
	if len(gotFrames) != 2 {
		t.Fatalf("got %d frames after transparent retry, want 2", len(gotFrames))
	}

	// 2. Poison asset 999 crashes twice (attempt 0 + retry attempt 1) -> trips 2-strike breaker!
	if err := runner.RunStreamFrames(ctx, makeReq(999), func(int, mediaframe.Header, []byte, bool) error { return nil }); err == nil {
		t.Fatal("expected error for poison asset 999")
	}
	rawBefore, _ := os.ReadFile(countFile)
	callsBefore := strings.Count(string(rawBefore), "\n")

	// 3. Subsequent call for poison asset 999 is blocked immediately without spawning/crashing any helper!
	err := runner.RunStreamFrames(ctx, makeReq(999), func(int, mediaframe.Header, []byte, bool) error { return nil })
	if !errors.Is(err, ErrUnsupportedInput) || !strings.Contains(err.Error(), "poison-asset circuit breaker") {
		t.Fatalf("poisoned call err = %v, want ErrUnsupportedInput poison-asset circuit breaker", err)
	}
	rawAfter, _ := os.ReadFile(countFile)
	if got := strings.Count(string(rawAfter), "\n"); got != callsBefore {
		t.Fatalf("circuit breaker still dispatched helper: calls=%d want %d", got, callsBefore)
	}
}

func TestHelperPoolRunnerRoutesAudioToDedicatedCPUPool(t *testing.T) {
	videoPool := gpupool.New(gpupool.Config{HelperBin: "/bin/true", PoolSize: 2})
	audioPool := gpupool.New(gpupool.Config{HelperBin: "/bin/true", PoolSize: 2})
	disabledPool := gpupool.New(gpupool.Config{})

	r := &HelperPoolRunner{
		Pool:      videoPool,
		AudioPool: audioPool,
	}
	if got := r.poolForMode(ModeAudioCMAF); got != audioPool {
		t.Fatalf("poolForMode(audio_cmaf) = %p, want audioPool %p", got, audioPool)
	}
	if got := r.poolForMode(ModeWindowCMAF); got != videoPool {
		t.Fatalf("poolForMode(window_cmaf) = %p, want videoPool %p", got, videoPool)
	}

	rFallback := &HelperPoolRunner{
		Pool:      videoPool,
		AudioPool: disabledPool,
	}
	if got := rFallback.poolForMode(ModeAudioCMAF); got != videoPool {
		t.Fatalf("poolForMode(audio_cmaf) with disabled AudioPool = %p, want videoPool %p", got, videoPool)
	}
}

func TestConsumeMediaFrameStreamTypeSegDoneAndDeduplication(t *testing.T) {
	type emitted struct {
		idx   int
		typ   mediaframe.FrameType
		data  string
		final bool
	}

	t.Run("zero_delay_non_final_parts_finalized_by_TypeSegDone", func(t *testing.T) {
		build := func() *bytes.Buffer {
			var buf bytes.Buffer
			w := mediaframe.NewWriter(&buf)
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 5, PartIndex: 0, StartUS: 20_000_000, DurationUS: 500_000}, []byte("S5P0"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo, SegIndex: 5, PartIndex: 1, StartUS: 20_500_000, DurationUS: 500_000}, []byte("S5P1"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 6, PartIndex: 0, StartUS: 24_000_000, DurationUS: 500_000}, []byte("S6P0"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 6, PartIndex: mediaframe.NoPart}, nil)
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
			return &buf
		}

		// Chunked mode with MaxSegments=1 must emit INIT, S5P0(non-final), S5P1(non-final), TypeSegDone(empty, final), then stop before seg 6.
		var gotChunked []emitted
		reached, err := consumeMediaFrameInlineParts(build(), MediaFrameConsumeOptions{Chunked: true, MaxSegments: 1}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			gotChunked = append(gotChunked, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil || !reached {
			t.Fatalf("chunked MaxSegments=1: reached=%v err=%v", reached, err)
		}
		if len(gotChunked) != 4 ||
			gotChunked[0].idx != -1 ||
			gotChunked[1].idx != 5 || gotChunked[1].data != "S5P0" || gotChunked[1].final ||
			gotChunked[2].idx != 5 || gotChunked[2].data != "S5P1" || gotChunked[2].final ||
			gotChunked[3].idx != 5 || gotChunked[3].typ != mediaframe.TypeSegDone || gotChunked[3].data != "" || !gotChunked[3].final {
			t.Fatalf("unexpected chunked TypeSegDone emissions: %+v", gotChunked)
		}

		// Coalesced mode must flush accumulated parts on TypeSegDone and emit both seg 5 and seg 6 cleanly.
		var gotCoalesced []emitted
		reached, err = consumeMediaFrameInlineParts(build(), MediaFrameConsumeOptions{Chunked: false}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			gotCoalesced = append(gotCoalesced, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil || reached {
			t.Fatalf("coalesced TypeSegDone: reached=%v err=%v", reached, err)
		}
		if len(gotCoalesced) != 3 ||
			gotCoalesced[1].idx != 5 || gotCoalesced[1].data != "S5P0S5P1" || !gotCoalesced[1].final ||
			gotCoalesced[2].idx != 6 || gotCoalesced[2].data != "S6P0" || !gotCoalesced[2].final {
			t.Fatalf("unexpected coalesced TypeSegDone emissions: %+v", gotCoalesced)
		}
	})

	t.Run("legacy_FlagFinalPart_plus_TypeSegDone_does_not_double_complete", func(t *testing.T) {
		var buf bytes.Buffer
		w := mediaframe.NewWriter(&buf)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 5, PartIndex: 0}, []byte("S5P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart | mediaframe.FlagVideo, SegIndex: 5, PartIndex: 1}, []byte("S5P1"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagFinalPart | mediaframe.FlagVideo, SegIndex: 6, PartIndex: 0}, []byte("S6P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 6, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

		var got []emitted
		// MaxSegments=2 proves seg 5 only counted once (otherwise seg 6 would never be read!).
		reached, err := consumeMediaFrameInlineParts(&buf, MediaFrameConsumeOptions{Chunked: true, MaxSegments: 2}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			got = append(got, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil || !reached {
			t.Fatalf("legacy dedup: reached=%v err=%v", reached, err)
		}
		if len(got) != 4 ||
			got[0].idx != -1 ||
			got[1].idx != 5 || got[1].final ||
			got[2].idx != 5 || !got[2].final || got[2].data != "S5P1" ||
			got[3].idx != 6 || !got[3].final || got[3].data != "S6P0" {
			t.Fatalf("unexpected legacy dedup emissions: %+v", got)
		}
	})

	t.Run("defensive_finalization_on_segment_switch_and_EOS_without_TypeSegDone", func(t *testing.T) {
		var buf bytes.Buffer
		w := mediaframe.NewWriter(&buf)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 1, PartIndex: 0}, []byte("S1P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 2, PartIndex: 0}, []byte("S2P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

		var got []emitted
		_, err := consumeMediaFrameInlineParts(&buf, MediaFrameConsumeOptions{Chunked: true, RequireEOS: true}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			got = append(got, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil {
			t.Fatalf("defensive finalization err=%v", err)
		}
		if len(got) != 5 ||
			got[1].idx != 1 || got[1].final ||
			got[2].idx != 1 || got[2].typ != mediaframe.TypeSegDone || !got[2].final ||
			got[3].idx != 2 || got[3].final ||
			got[4].idx != 2 || got[4].typ != mediaframe.TypeSegDone || !got[4].final {
			t.Fatalf("unexpected defensive finalization emissions: %+v", got)
		}

		// RequireEOS must fail with io.ErrUnexpectedEOF on raw EOF before TypeEOS.
		var trunc bytes.Buffer
		tw := mediaframe.NewWriter(&trunc)
		_ = tw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_, err = consumeMediaFrameInlineParts(&trunc, MediaFrameConsumeOptions{Chunked: true, RequireEOS: true}, func(int, mediaframe.Header, []byte, bool) error { return nil })
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("RequireEOS truncated err = %v, want io.ErrUnexpectedEOF", err)
		}
	})
}

func TestHelperPoolRunnerBatchRunnerShortBatchCap(t *testing.T) {
	// 1. Verify BatchRunner contract and default/custom/disabled batch sizes.
	var br BatchRunner = &HelperPoolRunner{}
	if got := br.BatchSize(); got != DefaultRemoteBatchSegments {
		t.Fatalf("default BatchSize() = %d, want %d", got, DefaultRemoteBatchSegments)
	}
	if got := (&HelperPoolRunner{BatchSegments: 2}).BatchSize(); got != 2 {
		t.Fatalf("custom BatchSize() = %d, want 2", got)
	}
	if got := (&HelperPoolRunner{BatchSegments: -1}).BatchSize(); got != DefaultRemoteBatchSegments {
		t.Fatalf("negative BatchSize() = %d, want %d (bounded short-batch mode enforced)", got, DefaultRemoteBatchSegments)
	}
	// Verify SRT and WebVTT burn-in subtitles are pre-converted to ASS.
	srtRaw := []byte("1\n00:00:01,000 --> 00:00:03,500\nHello burn-in\n")
	ephemeralPath, err := WriteEphemeralBurnSubtitle(srtRaw, ".srt")
	if err != nil {
		t.Fatalf("WriteEphemeralBurnSubtitle(srt): %v", err)
	}
	defer os.Remove(ephemeralPath)
	if filepath.Ext(ephemeralPath) != ".ass" {
		t.Fatalf("WriteEphemeralBurnSubtitle(srt) ext = %q, want .ass", filepath.Ext(ephemeralPath))
	}
	assRaw, err := os.ReadFile(ephemeralPath)
	if err != nil {
		t.Fatalf("ReadFile(ephemeral ass): %v", err)
	}
	if !strings.Contains(string(assRaw), "[Script Info]") || !strings.Contains(string(assRaw), "Dialogue: 0,0:00:01.00,0:00:03.50,Default,,0,0,0,,Hello burn-in") {
		t.Fatalf("unexpected pre-converted ASS burn subtitle:\n%s", string(assRaw))
	}

	// 2. Verify HelperPoolRunner stops cleanly after BatchSize() segments on an 8-segment helper stream.
	streamBytes := buildSyntheticCMAFStream(t, false, 0, 8, 4000)
	runner := newFakeHelperPoolRunner(t, streamBytes)
	runner.BatchSegments = 2

	req := SegmentRequest{
		SessionID:      1,
		AssetID:        77,
		MediaRevision:  1,
		ProfileHash:    "720p-h264",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:            "/tmp/fake-short-batch.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
		},
	}

	var emittedSegs []int
	if err := runner.RunStreamFrames(context.Background(), req, func(segIdx int, _ mediaframe.Header, _ []byte, isFinal bool) error {
		if segIdx >= 0 && isFinal {
			emittedSegs = append(emittedSegs, segIdx)
		}
		return nil
	}); err != nil {
		t.Fatalf("RunStreamFrames(BatchSegments=2): %v", err)
	}
	if len(emittedSegs) != 2 || emittedSegs[0] != 0 || emittedSegs[1] != 1 {
		t.Fatalf("short-batch emitted segments = %v, want [0 1]", emittedSegs)
	}

	// 3. Verify req.MaxBatchSegments clamps below BatchSize().
	req.MaxBatchSegments = 1
	emittedSegs = nil
	if err := runner.RunStreamFrames(context.Background(), req, func(segIdx int, _ mediaframe.Header, _ []byte, isFinal bool) error {
		if segIdx >= 0 && isFinal {
			emittedSegs = append(emittedSegs, segIdx)
		}
		return nil
	}); err != nil {
		t.Fatalf("RunStreamFrames(MaxBatchSegments=1): %v", err)
	}
	if len(emittedSegs) != 1 || emittedSegs[0] != 0 {
		t.Fatalf("clamped emitted segments = %v, want [0]", emittedSegs)
	}
}

func TestBuildHelperPayloadSerializesDolbyVisionProfileAndCompatID(t *testing.T) {
	vaapiHW := hwspec.HardwareMatrix{
		Backend:    hwspec.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Decode:     []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
		Encode:     []hwspec.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{hwspec.Chroma420}}},
		Filters:    hwspec.FilterCap{ScaleVAAPI: true, VulkanLibplacebo: true},
	}

	// Profile 8.1 (DVProfile=8, DVBLCompatID=1) with PreserveHDR=true: must serialize
	// both fields and keep hardware decode instead of forcing software decode.
	req81 := SegmentRequest{
		SessionID:      1,
		AssetID:        501,
		MediaRevision:  1,
		ProfileHash:    "2160p-hevc-10bit",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:            "/media/dv81.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "hevc",
			TargetBitDepth:   10,
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     hwspec.Chroma420,
			SourceHDR:        hwspec.HDRDolbyVision,
			DVProfile:        8,
			DVBLCompatID:     1,
			PreserveHDR:      true,
		},
	}
	payload81, _, _, err := BuildHelperPayload(req81, "job-dv81", "fd", "", vaapiHW)
	if err != nil {
		t.Fatalf("BuildHelperPayload(P8.1): %v", err)
	}
	if payload81.DVProfile != 8 || payload81.DVBLCompatID != 1 {
		t.Fatalf("payload81 DV=(%d,%d), want (8,1)", payload81.DVProfile, payload81.DVBLCompatID)
	}
	if payload81.DecodeBackend != hwspec.BackendVAAPI {
		t.Fatalf("P8.1 PreserveHDR DecodeBackend = %q, want %q", payload81.DecodeBackend, hwspec.BackendVAAPI)
	}
	raw, err := json.Marshal(payload81)
	if err != nil {
		t.Fatalf("json.Marshal(payload81): %v", err)
	}
	if !strings.Contains(string(raw), `"dv_profile":8`) || !strings.Contains(string(raw), `"dv_bl_compat_id":1`) {
		t.Fatalf("expected dv_profile and dv_bl_compat_id in JSON payload, got: %s", string(raw))
	}

	// Profile 5 (DVProfile=5, DVBLCompatID=0): must serialize dv_profile=5 and force
	// software decode + Vulkan libplacebo tone-mapping even when PreserveHDR=true.
	req5 := req81
	ws5 := *req81.WindowSpec
	ws5.DVProfile = 5
	ws5.DVBLCompatID = 0
	req5.WindowSpec = &ws5
	payload5, _, _, err := BuildHelperPayload(req5, "job-dv5", "fd", "", vaapiHW)
	if err != nil {
		t.Fatalf("BuildHelperPayload(P5): %v", err)
	}
	if payload5.DVProfile != 5 || payload5.DVBLCompatID != 0 {
		t.Fatalf("payload5 DV=(%d,%d), want (5,0)", payload5.DVProfile, payload5.DVBLCompatID)
	}
	if payload5.DecodeBackend != hwspec.BackendSoftware {
		t.Fatalf("P5 DecodeBackend = %q, want %q", payload5.DecodeBackend, hwspec.BackendSoftware)
	}
}

func TestHelperInputPrefersLocalFDOverRemoteRangeURL(t *testing.T) {
	tmpPath := filepath.Join(t.TempDir(), "local.mkv")
	if err := os.WriteFile(tmpPath, []byte("local-posix-bytes"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	openCalls := 0
	rangeCalls := 0
	req := SegmentRequest{
		Mode: ModeWindowCMAF,
		OpenLocalFile: func(context.Context) (*os.File, error) {
			openCalls++
			return os.Open(tmpPath)
		},
		OpenRemoteRangeURL: func(context.Context) (string, func(), error) {
			rangeCalls++
			return "http://127.0.0.1:18080/range/token", func() {}, nil
		},
	}

	mode, url, ok := resolveHelperInput(req, "pipe:0")
	if !ok || mode != "fd" || url != "" {
		t.Fatalf("resolveHelperInput(both) = (%q, %q, %v), want (\"fd\", \"\", true)", mode, url, ok)
	}

	payload := helperwire.JobStartPayload{
		Mode:             ModeWindowCMAF,
		InputMode:        mode,
		InputURL:         "stale-url",
		VideoStreamIndex: 2,
		AudioStreamIndex: 4,
		StartMS:          8000,
	}
	reader, cleanup, err := openRunnerInput(context.Background(), req, &payload)
	if err != nil {
		t.Fatalf("openRunnerInput(both): %v", err)
	}
	if cleanup == nil {
		t.Fatal("openRunnerInput(both) returned nil cleanup")
	}
	defer cleanup()

	if _, isFile := reader.(*os.File); !isFile {
		t.Fatalf("openRunnerInput(both) reader type = %T, want *os.File", reader)
	}
	if openCalls != 1 || rangeCalls != 0 {
		t.Fatalf("openCalls=%d rangeCalls=%d, want 1, 0", openCalls, rangeCalls)
	}
	if payload.InputMode != "fd" || payload.InputURL != "" {
		t.Fatalf("payload input = (%q, %q), want (\"fd\", \"\")", payload.InputMode, payload.InputURL)
	}
	if payload.VideoStreamIndex != 2 || payload.AudioStreamIndex != 4 || payload.PreRollMS != 0 || payload.InputFormat != "" {
		t.Fatalf("FD input unexpectedly modified stream metadata: %+v", payload)
	}

	// Without OpenLocalFile, OpenRemoteRangeURL is selected cleanly.
	req.OpenLocalFile = nil
	mode, url, ok = resolveHelperInput(req, "pipe:0")
	if !ok || mode != InputModeRangeURL || url != "" {
		t.Fatalf("resolveHelperInput(range-only) = (%q, %q, %v), want (%q, \"\", true)", mode, url, ok, InputModeRangeURL)
	}

	rangePayload := helperwire.JobStartPayload{
		Mode:             ModeWindowCMAF,
		InputMode:        mode,
		VideoStreamIndex: 2,
		AudioStreamIndex: 4,
		StartMS:          8000,
	}
	rangeReader, rangeCleanup, err := openRunnerInput(context.Background(), req, &rangePayload)
	if err != nil {
		t.Fatalf("openRunnerInput(range-only): %v", err)
	}
	defer rangeCleanup()
	if rangeReader != nil || rangeCalls != 1 {
		t.Fatalf("rangeReader=%v rangeCalls=%d, want nil, 1", rangeReader, rangeCalls)
	}
	if rangePayload.InputMode != InputModeRangeURL || rangePayload.InputURL != "http://127.0.0.1:18080/range/token" || rangePayload.InputFormat != "" {
		t.Fatalf("unexpected range payload = %+v", rangePayload)
	}
}

// TestSchedulerHelperRetirementZeroSpuriousErrPoolBusy verifies end-to-end
// under -race that when compute.Scheduler holds valid slot grants (MaxPoolSlots
// == PoolSize) and helpers retire immediately before Checkout (MaxJobsPerHelper
// == 1 with short AcquireWait), zero spurious ErrPoolBusy errors occur without
// any waitBusyBackoff polling loop.
func TestSchedulerHelperRetirementZeroSpuriousErrPoolBusy(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv(envComputeCrashHelper, "1")
	t.Setenv(envComputeCrashCount, filepath.Join(tmpDir, "retire-sched.log"))

	pool := gpupool.New(gpupool.Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=^TestComputeCrashMockHelperSubprocess$", "--"},
		PoolSize:           2,
		MinWarmProcs:       1,
		IdleReapTimeout:    5 * time.Minute,
		MaxJobsPerHelper:   1, // force helper retirement on every completed job
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      2 * time.Second,
		AcquireWait:        15 * time.Millisecond, // deliberately shorter than process respawn
		RespawnBaseBackoff: 5 * time.Millisecond,
		RespawnMaxBackoff:  25 * time.Millisecond,
		CacheDir:           filepath.Join(tmpDir, "cache"),
		Hardware:           hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer cache.Close()

	runner := &HelperPoolRunner{
		Pool:          pool,
		Hardware:      hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		BatchSegments: 1,
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 1,
		QueueTimeout:  5 * time.Second,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	// Run 2 concurrent slot-holding sessions across 4 distinct uncached segments each.
	// Every completed segment retires its helper right before the next Checkout.
	const (
		sessions = 2
		rounds   = 4
	)
	var wg sync.WaitGroup
	errCh := make(chan error, sessions*rounds)
	for sIdx := range sessions {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			sessionID := int64(300 + slot)
			assetID := int64(400 + slot)
			for r := range rounds {
				segIdx := r * 2
				got, ferr := sched.FetchSegment(ctx, SegmentRequest{
					SessionID:      sessionID,
					AssetID:        assetID,
					MediaRevision:  1,
					ProfileHash:    "720p-h264",
					Track:          "video",
					SegmentIndex:   segIdx,
					GridDurationMS: 4000,
					Mode:           ModeWindowCMAF,
					WindowSpec: &hwspec.WindowTranscodeSpec{
						Input:        "/tmp/retire-test.mkv",
						VideoCodec:   "h264",
						TargetWidth:  1280,
						TargetHeight: 720,
					},
				})
				if ferr != nil {
					errCh <- ferr
					return
				}
				if string(got) != "SEG-OK" {
					errCh <- errors.New("unexpected segment payload: " + string(got))
					return
				}
			}
		}(sIdx)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		if errors.Is(err, ErrPoolBusy) {
			t.Fatalf("spurious ErrPoolBusy from Scheduler during helper retirement: %v", err)
		}
		t.Fatalf("FetchSegment failed during helper retirement: %v", err)
	}
	if st := sched.Stats(); st.PoolBusyRejects != 0 {
		t.Fatalf("expected 0 PoolBusyRejects, got %d", st.PoolBusyRejects)
	}
}

func TestHelperPoolRunnerMapsBusyJobErrorToErrPoolBusy(t *testing.T) {
	t.Setenv(envComputeCrashHelper, "1")
	t.Setenv(envComputeCrashCount, filepath.Join(t.TempDir(), "busy.log"))

	pool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestComputeCrashMockHelperSubprocess$", "--"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  2 * time.Second,
		AcquireWait:    2 * time.Second,
		CacheDir:       t.TempDir(),
		Hardware:       hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	runner := &HelperPoolRunner{
		Pool:     pool,
		Hardware: hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	}
	err := runner.RunStreamFrames(context.Background(), SegmentRequest{
		SessionID:       1,
		AssetID:         777,
		MediaRevision:   1,
		ProfileHash:     "720p",
		Track:           "video",
		SegmentIndex:    0,
		GridDurationMS:  4000,
		TotalDurationMS: 16_000,
		Mode:            ModeWindowCMAF,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:        "/tmp/busy-test.mkv",
			VideoCodec:   "h264",
			TargetWidth:  1280,
			TargetHeight: 720,
		},
	}, func(int, mediaframe.Header, []byte, bool) error { return nil })
	if !errors.Is(err, ErrPoolBusy) || !errors.Is(err, gpupool.ErrPoolBusy) {
		t.Fatalf("busy JobError mapped to %v, want ErrPoolBusy and gpupool.ErrPoolBusy", err)
	}
	if st := pool.Stats(); st.Busy != 0 || st.WarmReady != 1 {
		t.Fatalf("handle leaked after busy JobError: stats=%+v", st)
	}
}
