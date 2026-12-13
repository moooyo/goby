package cmaf_test

import (
	"bytes"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
)

func TestBuildAndUnmarshalRawAudioSegmentTrueHDAndDTS(t *testing.T) {
	mkvData, built := buildFullTrackSyntheticMKV(t)
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	segs := idx.Segments(4000)
	if len(segs) < 2 {
		t.Fatalf("expected >= 2 segments, got %d", len(segs))
	}
	r := bytes.NewReader(mkvData)

	// AudioTracks[1] is non-CMAF TrueHD 7.1 (TrackNumber=3)
	rawTHD, err := idx.BuildRawAudioSegment(r, 1, segs[0])
	if err != nil {
		t.Fatalf("BuildRawAudioSegment(TrueHD): %v", err)
	}
	parsedTHD, err := cmaf.UnmarshalRawAudioSegment(rawTHD)
	if err != nil {
		t.Fatalf("UnmarshalRawAudioSegment(TrueHD): %v", err)
	}
	if parsedTHD.CodecID != cmaf.RawAudioCodecTrueHD || parsedTHD.Channels != 8 || parsedTHD.SampleRate != 48000 {
		t.Fatalf("unexpected TrueHD header: %+v", parsedTHD)
	}
	if len(parsedTHD.Packets) == 0 || parsedTHD.Packets[0].Data[0] != 0xF8 {
		t.Fatalf("unexpected TrueHD packets: count=%d", len(parsedTHD.Packets))
	}

	// AudioTracks[2] is non-CMAF DTS-HD MA 5.1 (TrackNumber=4)
	rawDTS, err := idx.BuildRawAudioSegment(r, 2, segs[1])
	if err != nil {
		t.Fatalf("BuildRawAudioSegment(DTS): %v", err)
	}
	parsedDTS, err := cmaf.UnmarshalRawAudioSegment(rawDTS)
	if err != nil {
		t.Fatalf("UnmarshalRawAudioSegment(DTS): %v", err)
	}
	if parsedDTS.CodecID != cmaf.RawAudioCodecDTS || parsedDTS.Channels != 6 || parsedDTS.SampleRate != 48000 {
		t.Fatalf("unexpected DTS header: %+v", parsedDTS)
	}
	if parsedDTS.BaseDecodeTime == 0 || len(parsedDTS.Packets) == 0 || parsedDTS.Packets[0].Data[0] != 0x7F {
		t.Fatalf("unexpected DTS seg 1 payload: base=%d pkts=%d", parsedDTS.BaseDecodeTime, len(parsedDTS.Packets))
	}
}
