package compute

import (
	"bytes"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
)

func TestConsumeMediaFrameStreamZeroReparseAndWindowCap(t *testing.T) {
	var buf bytes.Buffer
	w := mediaframe.NewWriter(&buf)

	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeHeartbeat, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: 0, StartUS: 20_000_000, DurationUS: 250_000}, []byte("S5P0"))
	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: 1, StartUS: 20_250_000, DurationUS: 500_000}, []byte("S5P1"))
	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagFinalPart | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 6, PartIndex: 0, StartUS: 24_000_000, DurationUS: 4_000_000}, []byte("S6P0"))
	_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

	type emitted struct {
		idx   int
		data  string
		final bool
	}
	var got []emitted
	reached, err := ConsumeMediaFrameStream(&buf, 1, func(segIndex int, data []byte, isFinal bool) error {
		got = append(got, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeMediaFrameStream: %v", err)
	}
	if !reached {
		t.Fatal("expected windowReached=true when maxSegments=1")
	}
	if len(got) != 3 || got[0].idx != -1 || got[0].data != "INIT" || got[1].idx != 5 || got[1].final || got[2].idx != 5 || !got[2].final {
		t.Fatalf("unexpected emitted chunks: %+v", got)
	}

	// Verify TypeError frame surfaces structured remote error.
	var errBuf bytes.Buffer
	ew := mediaframe.NewWriter(&errBuf)
	_ = ew.WriteError(3, mediaframe.ErrorPayload{Code: "encode_failed", Message: "vaapi surface lost"})
	_, err = ConsumeMediaFrameStream(&errBuf, 0, func(int, []byte, bool) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "encode_failed") {
		t.Fatalf("expected encode_failed error, got %v", err)
	}
}
