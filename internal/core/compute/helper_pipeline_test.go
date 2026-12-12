package compute

import (
	"bytes"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
)

func TestBuildHelperPayloadDefaultsToMediaFrameV1(t *testing.T) {
	winPayload, _, _, err := BuildHelperPayload(HelperPayloadInput{
		JobID:        "j1",
		Mode:         ModeWindowCMAF,
		InputMode:    "local_file",
		StartSegment: 3,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:        "/tmp/movie.mkv",
			VideoCodec:   "h264",
			TargetWidth:  1920,
			TargetHeight: 1080,
		},
	}, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware})
	if err != nil {
		t.Fatalf("BuildHelperPayload(window): %v", err)
	}
	if winPayload.OutputFraming != helperwire.FramingMediaFrameV1 || winPayload.StartSegment != 3 {
		t.Fatalf("window payload = %+v", winPayload)
	}

	audSchedulePayload, _, _, err := BuildHelperPayload(HelperPayloadInput{
		JobID:            "j2",
		Mode:             ModeAudioCMAF,
		InputMode:        "local_file",
		StartSegment:     10,
		UseAudioSchedule: true,
		AudioSchedule: []cmaf.SegmentSpec{
			{StartMS: 40_000, EndMS: 43_200},
			{StartMS: 43_200, EndMS: 47_900},
		},
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			Input:      "/tmp/movie.mkv",
			AudioCodec: "aac",
		},
	}, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware})
	if err != nil {
		t.Fatalf("BuildHelperPayload(audio schedule): %v", err)
	}
	if audSchedulePayload.OutputFraming != helperwire.FramingMediaFrameV1 {
		t.Fatalf("audio schedule OutputFraming = %q, want %q", audSchedulePayload.OutputFraming, helperwire.FramingMediaFrameV1)
	}
	if audSchedulePayload.StartSegment != 10 || len(audSchedulePayload.SegmentSchedule) != 2 || audSchedulePayload.SegmentSchedule[1].EndMS != 47_900 {
		t.Fatalf("audio schedule fields = startSeg:%d schedule:%+v", audSchedulePayload.StartSegment, audSchedulePayload.SegmentSchedule)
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
	reached, err := ConsumeMediaFrameStream(buildStream(), MediaFrameConsumeOptions{Chunked: true, MaxSegments: 1}, func(segIndex int, data []byte, isFinal bool) error {
		gotChunked = append(gotChunked, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeMediaFrameStream(chunked): %v", err)
	}
	if !reached {
		t.Fatal("expected windowReached=true when MaxSegments=1")
	}
	if len(gotChunked) != 3 || gotChunked[0].idx != -1 || gotChunked[0].data != "INIT" || gotChunked[1].idx != 5 || gotChunked[1].final || gotChunked[2].idx != 5 || !gotChunked[2].final {
		t.Fatalf("unexpected chunked emissions: %+v", gotChunked)
	}

	// 2. Non-chunked mode: parts of segment 5 coalesced into one complete segment.
	var gotCoalesced []emitted
	reached, err = ConsumeMediaFrameStream(buildStream(), MediaFrameConsumeOptions{Chunked: false}, func(segIndex int, data []byte, isFinal bool) error {
		gotCoalesced = append(gotCoalesced, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeMediaFrameStream(coalesced): %v", err)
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
	_, err = ConsumeMediaFrameStream(&errBuf, MediaFrameConsumeOptions{Chunked: true}, func(int, []byte, bool) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "encode_failed") {
		t.Fatalf("expected encode_failed error, got %v", err)
	}
}
