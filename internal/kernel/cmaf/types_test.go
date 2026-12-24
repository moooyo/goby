package cmaf_test

import (
	"errors"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func TestMultiAudioIndexBinaryRoundTripAndSegments(t *testing.T) {
	orig := &cmaf.MultiAudioIndex{
		Container:     "mkv",
		DurationMS:    12_000,
		OriginMS:      0,
		FileSize:      10_000_000,
		VideoTrackIdx: 0,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90_000,
			Width:       1920,
			Height:      1080,
			CodecConfig: []byte{0x01, 0x64, 0x00, 0x28},
		},
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				CodecID:             "A_AAC",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     1,
					Codec:       cmaf.CodecAAC,
					Timescale:   48_000,
					SampleRate:  48_000,
					Channels:    2,
					CodecConfig: []byte{0x11, 0x90},
				},
			},
			{
				ContainerTrackIndex: 2,
				CodecID:             "A_TRUEHD",
				CMAFMuxable:         false,
				RawAudioCodecID:     cmaf.RawAudioCodecTrueHD,
				Config: cmaf.TrackConfig{
					TrackID:    1,
					Codec:      cmaf.CodecTrueHD,
					Timescale:  48_000,
					SampleRate: 48_000,
					Channels:   8,
				},
			},
		},
		SubtitleTracks: []cmaf.SubtitleTrack{
			{ContainerTrackIndex: 3, CodecID: "srt", Language: "eng", Text: true},
			{ContainerTrackIndex: 4, CodecID: "hdmv_pgs_subtitle", Language: "eng"},
		},
		SegmentSpecs: []cmaf.SegmentSpec{
			{StartMS: 0, EndMS: 4000, ByteOffset: 4096},
			{StartMS: 4000, EndMS: 8000, ByteOffset: 3_000_000},
			{StartMS: 8000, EndMS: 12000, ByteOffset: 6_500_000},
		},
	}

	raw, err := orig.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	var decoded cmaf.MultiAudioIndex
	if err := decoded.UnmarshalBinary(raw); err != nil {
		t.Fatalf("UnmarshalBinary: %v", err)
	}
	if decoded.Container != orig.Container || decoded.DurationMS != orig.DurationMS || decoded.SourceFileSize() != orig.FileSize {
		t.Fatalf("decoded metadata mismatch: %+v", decoded)
	}
	if len(decoded.Segments(4000)) != 3 || decoded.MemoryBytes() <= 0 {
		t.Fatalf("unexpected segments=%d mem=%d", len(decoded.Segments(4000)), decoded.MemoryBytes())
	}
	off, length, ok := decoded.SegmentByteRange(decoded.SegmentSpecs[1])
	if !ok || off != 3_000_000 || length != 3_500_000 {
		t.Fatalf("SegmentByteRange(1) = (%d, %d, %v), want (3000000, 3500000, true)", off, length, ok)
	}
	if !decoded.SubtitleTracks[0].IsText() || decoded.SubtitleTracks[0].NormalizedCodec() != "srt" {
		t.Fatalf("unexpected text subtitle track: %+v", decoded.SubtitleTracks[0])
	}
	if decoded.SubtitleTracks[1].IsText() || decoded.SubtitleTracks[1].NormalizedCodec() != "pgs" {
		t.Fatalf("unexpected PGS subtitle track: %+v", decoded.SubtitleTracks[1])
	}
}

func TestCodecStringAndErrors(t *testing.T) {
	if cs, err := cmaf.CodecString(cmaf.TrackConfig{Codec: cmaf.CodecH264, CodecConfig: []byte{1, 0x64, 0x00, 0x28}}); err != nil || cs != "avc1.640028" {
		t.Fatalf("H264 CodecString = (%q, %v)", cs, err)
	}
	if cs, err := cmaf.CodecString(cmaf.TrackConfig{Codec: cmaf.CodecAAC, CodecConfig: []byte{0x11, 0x90}}); err != nil || cs != "mp4a.40.2" {
		t.Fatalf("AAC CodecString = (%q, %v)", cs, err)
	}
	if cs, err := cmaf.CodecString(cmaf.TrackConfig{Codec: cmaf.CodecOpus}); err != nil || cs != "Opus" {
		t.Fatalf("Opus CodecString = (%q, %v)", cs, err)
	}
	if cs, err := cmaf.CodecString(cmaf.TrackConfig{Codec: cmaf.CodecAC3}); err != nil || cs != "ac-3" {
		t.Fatalf("AC3 CodecString = (%q, %v)", cs, err)
	}

	fb := cmaf.ErrFallback{Reason: "test_reason"}
	if !errors.Is(fb, cmaf.ErrUnsupported) {
		t.Fatal("ErrFallback must match ErrUnsupported")
	}
	ov := cmaf.ErrOversizedSample{TrackID: 1, BoxType: "mdat"}
	if !errors.Is(ov, cmaf.ErrSampleTooLarge) || !errors.Is(ov, cmaf.ErrUnsupported) {
		t.Fatal("ErrOversizedSample must match ErrSampleTooLarge and ErrUnsupported")
	}
}

func TestMultiAudioIndexSegmentByteRangeBinarySearch(t *testing.T) {
	const count = 2000
	specs := make([]cmaf.SegmentSpec, count)
	kfs := make([]cmaf.Keyframe, count)
	for i := range count {
		startMS := int64(i) * 4000
		off := int64(4096) + int64(i)*1_000_000
		specs[i] = cmaf.SegmentSpec{StartMS: startMS, EndMS: startMS + 4000, ByteOffset: off}
		kfs[i] = cmaf.Keyframe{SampleIndex: i * 96, TimeMS: startMS, Offset: off}
	}
	fileSize := int64(4096) + int64(count)*1_000_000 + 500_000

	// 1. SegmentSpecs binary search (first, middle, last, missing).
	idxSpecs := &cmaf.MultiAudioIndex{FileSize: fileSize, SegmentSpecs: specs}
	for _, i := range []int{0, 1, 999, count - 1} {
		off, length, ok := idxSpecs.SegmentByteRange(specs[i])
		wantOff := specs[i].ByteOffset
		wantLen := int64(1_000_000)
		if i == count-1 {
			wantLen = fileSize - wantOff
		}
		if !ok || off != wantOff || length != wantLen {
			t.Fatalf("SegmentSpecs[%d] = (%d, %d, %v), want (%d, %d, true)", i, off, length, ok, wantOff, wantLen)
		}
	}
	if _, _, ok := idxSpecs.SegmentByteRange(cmaf.SegmentSpec{StartMS: 1234, EndMS: 5234}); ok {
		t.Fatal("expected missing SegmentSpec lookup to return false")
	}

	// 2. Keyframes binary search fallback (first, middle, last, out-of-range).
	idxKF := &cmaf.MultiAudioIndex{FileSize: fileSize, Keyframes: kfs}
	for _, i := range []int{0, 500, count - 1} {
		seg := cmaf.SegmentSpec{StartMS: int64(i) * 4000, EndMS: int64(i+1) * 4000}
		off, length, ok := idxKF.SegmentByteRange(seg)
		wantOff := kfs[i].Offset
		wantLen := int64(1_000_000)
		if i == count-1 {
			wantLen = fileSize - wantOff
		}
		if !ok || off != wantOff || length != wantLen {
			t.Fatalf("Keyframes[%d] = (%d, %d, %v), want (%d, %d, true)", i, off, length, ok, wantOff, wantLen)
		}
	}
	if _, _, ok := idxKF.SegmentByteRange(cmaf.SegmentSpec{StartMS: int64(count+5) * 4000, EndMS: int64(count+6) * 4000}); ok {
		t.Fatal("expected out-of-range Keyframes lookup to return false")
	}
}
