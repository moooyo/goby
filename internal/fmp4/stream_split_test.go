package fmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
)

func buildExtendedBox(typ string, payload []byte) []byte {
	total := uint64(16 + len(payload))
	out := make([]byte, 16+len(payload))
	binary.BigEndian.PutUint32(out[0:4], 1)
	copy(out[4:8], typ)
	binary.BigEndian.PutUint64(out[8:16], total)
	copy(out[16:], payload)
	return out
}

func buildSimpleBox(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func TestStreamSplitterMuxedMultiFragment(t *testing.T) {
	tracks := []TrackConfig{
		{
			TrackID:     1,
			Codec:       CodecH264,
			Timescale:   90000,
			Width:       1280,
			Height:      720,
			CodecConfig: sampleAVCC(4),
		},
		{
			TrackID:     2,
			Codec:       CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}

	initBytes, err := BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	// Build 3 fragments: 2s each at 30fps (3000 ticks/frame @ 90kHz -> 60 frames = 180000 ticks).
	// Fragment 2 intentionally starts with a non-sync video frame to verify Keyframe=false.
	var expectedSegs [][]byte
	var stream bytes.Buffer
	stream.Write(initBytes)

	type fragExpect struct {
		seq      uint32
		baseDTS  uint64
		durTicks uint64
		keyframe bool
	}
	expects := []fragExpect{
		{seq: 1, baseDTS: 0, durTicks: 180000, keyframe: true},
		{seq: 2, baseDTS: 180000, durTicks: 90000, keyframe: false},
		{seq: 3, baseDTS: 270000, durTicks: 180000, keyframe: true},
	}

	for idx, exp := range expects {
		videoFrames := int(exp.durTicks / 3000)
		vSamples := make([]Sample, videoFrames)
		for i := range vSamples {
			vSamples[i] = Sample{
				Data:     []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(i)},
				Duration: 3000,
				IsSync:   i == 0 && exp.keyframe,
			}
		}
		aSamples := []Sample{
			{Data: []byte{0xde, 0xad, 0xbe, 0xef}, Duration: 1024, IsSync: true},
			{Data: []byte{0xca, 0xfe, 0xba, 0xbe}, Duration: 1024, IsSync: true},
		}

		// Place audio track BEFORE video track in fragment 2 to confirm video is still preferred.
		segTracks := []SegmentTrack{
			{TrackID: 1, Codec: CodecH264, BaseMediaDecodeTime: exp.baseDTS, Samples: vSamples},
			{TrackID: 2, Codec: CodecAAC, BaseMediaDecodeTime: uint64(idx) * 2048, Samples: aSamples},
		}
		if idx == 1 {
			segTracks[0], segTracks[1] = segTracks[1], segTracks[0]
		}

		segBytes, err := BuildMediaSegment(exp.seq, segTracks)
		if err != nil {
			t.Fatalf("BuildMediaSegment(%d): %v", exp.seq, err)
		}
		expectedSegs = append(expectedSegs, segBytes)
		stream.Write(segBytes)
	}

	// Append a trailing mfra box like FFmpeg can emit at stream end.
	stream.Write(buildSimpleBox("mfra", make([]byte, 16)))

	splitter := NewStreamSplitter(&stream)
	gotInit, err := splitter.ReadInit()
	if err != nil {
		t.Fatalf("ReadInit: %v", err)
	}
	if !bytes.Equal(gotInit, initBytes) {
		t.Fatalf("init mismatch: got %d bytes, want %d", len(gotInit), len(initBytes))
	}
	// Second ReadInit call returns cached bytes cleanly.
	gotInit2, err := splitter.ReadInit()
	if err != nil || !bytes.Equal(gotInit2, initBytes) {
		t.Fatalf("second ReadInit mismatch: err=%v len=%d", err, len(gotInit2))
	}

	for i, exp := range expects {
		frag, err := splitter.NextFragment()
		if err != nil {
			t.Fatalf("NextFragment[%d]: %v", i, err)
		}
		if frag.Sequence != exp.seq {
			t.Errorf("frag[%d].Sequence = %d, want %d", i, frag.Sequence, exp.seq)
		}
		if frag.TrackID != 1 {
			t.Errorf("frag[%d].TrackID = %d, want 1 (video)", i, frag.TrackID)
		}
		if frag.Timescale != 90000 {
			t.Errorf("frag[%d].Timescale = %d, want 90000", i, frag.Timescale)
		}
		if frag.BaseDecodeTime != exp.baseDTS {
			t.Errorf("frag[%d].BaseDecodeTime = %d, want %d", i, frag.BaseDecodeTime, exp.baseDTS)
		}
		if frag.DurationTicks != exp.durTicks {
			t.Errorf("frag[%d].DurationTicks = %d, want %d", i, frag.DurationTicks, exp.durTicks)
		}
		wantSec := float64(exp.durTicks) / 90000.0
		if math.Abs(frag.DurationSeconds-wantSec) > 1e-9 {
			t.Errorf("frag[%d].DurationSeconds = %.9f, want %.9f", i, frag.DurationSeconds, wantSec)
		}
		if frag.Keyframe != exp.keyframe {
			t.Errorf("frag[%d].Keyframe = %v, want %v", i, frag.Keyframe, exp.keyframe)
		}
		if !bytes.Equal(frag.Bytes, expectedSegs[i]) {
			t.Errorf("frag[%d].Bytes len=%d != expected len=%d", i, len(frag.Bytes), len(expectedSegs[i]))
		}
	}

	if _, err := splitter.NextFragment(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF after final fragment, got %v", err)
	}
}

func TestStreamSplitterDefaultSampleDurationFromTrexAndTFHD(t *testing.T) {
	tracks := []TrackConfig{
		{
			TrackID:               1,
			Codec:                 CodecH264,
			Timescale:             24000,
			Width:                 640,
			Height:                360,
			CodecConfig:           sampleAVCC(4),
			DefaultSampleDuration: 1001, // 23.976 fps in trex
		},
	}
	initBytes, err := BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	// Build fragment 1: trun omits per-sample duration -> must inherit trex default_sample_duration (1001 * 48 = 48048).
	buildMoofWithoutPerSampleDur := func(seq uint32, tfdtV0 bool, baseDTS uint64, overrideTFHDDur uint32, sampleCount uint32, firstSync bool) []byte {
		w := newBoxWriter(256)
		moof := w.beginBox("moof")
		mfhd := w.beginFullBox("mfhd", 0, 0)
		w.u32(seq)
		w.endBox(mfhd)

		traf := w.beginBox("traf")
		tfhdFlags := tfhdFlagDefaultBaseIsMoof | tfhdFlagDefaultSampleFlagsPresent
		if overrideTFHDDur > 0 {
			tfhdFlags |= tfhdFlagDefaultSampleDurationPresent
		}
		tfhd := w.beginFullBox("tfhd", 0, tfhdFlags)
		w.u32(1) // trackID
		if overrideTFHDDur > 0 {
			w.u32(overrideTFHDDur)
		}
		w.u32(sampleFlagNonSync)
		w.endBox(tfhd)

		if tfdtV0 {
			tfdt := w.beginFullBox("tfdt", 0, 0)
			w.u32(uint32(baseDTS))
			w.endBox(tfdt)
		} else {
			tfdt := w.beginFullBox("tfdt", 1, 0)
			w.u64(baseDTS)
			w.endBox(tfdt)
		}

		trunFlags := trunFlagSampleSizePresent
		if firstSync {
			trunFlags |= trunFlagFirstSampleFlagsPresent
		}
		trun := w.beginFullBox("trun", 0, trunFlags)
		w.u32(sampleCount)
		if firstSync {
			w.u32(sampleFlagSync)
		}
		for i := uint32(0); i < sampleCount; i++ {
			w.u32(4) // sample size only, no duration!
		}
		w.endBox(trun)
		w.endBox(traf)
		w.endBox(moof)

		mdat := w.beginBox("mdat")
		w.zeros(int(sampleCount * 4))
		w.endBox(mdat)
		return w.bytes()
	}

	var stream bytes.Buffer
	stream.Write(initBytes)
	// Fragment 1: inherits trex=1001, tfdt v0, seq=1
	stream.Write(buildMoofWithoutPerSampleDur(1, true, 1001, 0, 48, true))
	// Fragment 2: overrides via tfhd=1000, tfdt v1 (> 32-bit), repeated seq=1 (must bump monotonically to 2)
	const largeDTS uint64 = (1 << 33) + 48048
	stream.Write(buildMoofWithoutPerSampleDur(1, false, largeDTS, 1000, 24, false))

	// Also verify NextFragment lazily reads init segment.
	splitter := NewStreamSplitter(&stream)
	f1, err := splitter.NextFragment()
	if err != nil {
		t.Fatalf("NextFragment[1]: %v", err)
	}
	if len(splitter.InitSegment()) != len(initBytes) {
		t.Fatalf("InitSegment not populated on lazy NextFragment")
	}
	if f1.Sequence != 1 || f1.DurationTicks != 48*1001 || f1.BaseDecodeTime != 1001 || !f1.Keyframe {
		t.Fatalf("unexpected frag 1: %+v", f1)
	}
	if math.Abs(f1.DurationSeconds-float64(48*1001)/24000.0) > 1e-9 {
		t.Fatalf("frag 1 DurationSeconds = %v", f1.DurationSeconds)
	}

	f2, err := splitter.NextFragment()
	if err != nil {
		t.Fatalf("NextFragment[2]: %v", err)
	}
	if f2.Sequence != 2 || f2.DurationTicks != 24*1000 || f2.BaseDecodeTime != largeDTS || f2.Keyframe {
		t.Fatalf("unexpected frag 2: %+v", f2)
	}
}

func TestStreamSplitterExtended64BitBoxesAndStypSidx(t *testing.T) {
	tracks := []TrackConfig{
		{
			TrackID:     1,
			Codec:       CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}
	initBytes, err := BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	// Re-wrap ftyp and moov using 64-bit extended top-level headers.
	var extInit bytes.Buffer
	if err := walkMP4Boxes(initBytes, func(box mp4Box) error {
		extInit.Write(buildExtendedBox(box.typ, box.payload))
		return nil
	}); err != nil {
		t.Fatalf("walk init: %v", err)
	}

	segBytes, err := BuildMediaSegment(5, []SegmentTrack{
		{
			TrackID:             1,
			Codec:               CodecAAC,
			BaseMediaDecodeTime: 96000,
			Samples: []Sample{
				{Data: []byte{1, 2, 3, 4}, Duration: 1024, IsSync: true},
				{Data: []byte{5, 6, 7, 8}, Duration: 1024, IsSync: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildMediaSegment: %v", err)
	}

	// Build [styp][sidx][extended moof][extended mdat].
	var extFrag bytes.Buffer
	sidxPayload := make([]byte, 24)
	extFrag.Write(buildSimpleBox("styp", []byte("msdh\x00\x00\x00\x00cmfc")))
	extFrag.Write(buildSimpleBox("sidx", sidxPayload))
	if err := walkMP4Boxes(segBytes, func(box mp4Box) error {
		if box.typ == "moof" || box.typ == "mdat" {
			extFrag.Write(buildExtendedBox(box.typ, box.payload))
		}
		return nil
	}); err != nil {
		t.Fatalf("walk seg: %v", err)
	}

	var stream bytes.Buffer
	stream.Write(extInit.Bytes())
	stream.Write(extFrag.Bytes())

	splitter := NewStreamSplitter(&stream)
	gotInit, err := splitter.ReadInit()
	if err != nil {
		t.Fatalf("ReadInit extended: %v", err)
	}
	if !bytes.Equal(gotInit, extInit.Bytes()) {
		t.Fatalf("extended init mismatch")
	}
	frag, err := splitter.NextFragment()
	if err != nil {
		t.Fatalf("NextFragment extended: %v", err)
	}
	if frag.Sequence != 5 || frag.TrackID != 1 || frag.Timescale != 48000 || frag.DurationTicks != 2048 || !frag.Keyframe {
		t.Fatalf("unexpected extended fragment: %+v", frag)
	}
	if !bytes.Equal(frag.Bytes, extFrag.Bytes()) {
		t.Fatalf("extended fragment bytes mismatch: got %d want %d", len(frag.Bytes), extFrag.Len())
	}
}

func TestStreamSplitterErrorsAndSizeCaps(t *testing.T) {
	validInit, err := BuildInitSegment([]TrackConfig{
		{
			TrackID:     1,
			Codec:       CodecH264,
			Timescale:   90000,
			Width:       320,
			Height:      180,
			CodecConfig: sampleAVCC(4),
		},
	})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	validSeg, err := BuildMediaSegment(1, []SegmentTrack{
		{
			TrackID: 1,
			Codec:   CodecH264,
			Samples: []Sample{{Data: []byte{1, 2, 3, 4}, Duration: 3000, IsSync: true}},
		},
	})
	if err != nil {
		t.Fatalf("BuildMediaSegment: %v", err)
	}

	t.Run("empty_stream_returns_eof", func(t *testing.T) {
		s := NewStreamSplitter(bytes.NewReader(nil))
		if _, err := s.ReadInit(); !errors.Is(err, io.EOF) {
			t.Fatalf("got %v, want io.EOF", err)
		}
	})

	t.Run("truncated_header", func(t *testing.T) {
		s := NewStreamSplitter(bytes.NewReader([]byte{0x00, 0x00, 0x00}))
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("invalid_box_size_lt_8", func(t *testing.T) {
		raw := []byte{0x00, 0x00, 0x00, 0x05, 'f', 't', 'y', 'p'}
		s := NewStreamSplitter(bytes.NewReader(raw))
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("invalid_extended_size_lt_16", func(t *testing.T) {
		raw := make([]byte, 16)
		binary.BigEndian.PutUint32(raw[0:4], 1)
		copy(raw[4:8], "ftyp")
		binary.BigEndian.PutUint64(raw[8:16], 12)
		s := NewStreamSplitter(bytes.NewReader(raw))
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("ftyp_eof_without_moov", func(t *testing.T) {
		ftyp := buildSimpleBox("ftyp", []byte("iso5\x00\x00\x02\x00iso5"))
		s := NewStreamSplitter(bytes.NewReader(ftyp))
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("moof_before_moov", func(t *testing.T) {
		var b bytes.Buffer
		b.Write(buildSimpleBox("ftyp", []byte("iso5\x00\x00\x02\x00iso5")))
		b.Write(buildSimpleBox("moof", make([]byte, 16)))
		s := NewStreamSplitter(&b)
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("mdat_without_moof", func(t *testing.T) {
		var b bytes.Buffer
		b.Write(validInit)
		b.Write(buildSimpleBox("mdat", []byte{1, 2, 3, 4}))
		s := NewStreamSplitter(&b)
		if _, err := s.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}
		if _, err := s.NextFragment(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("truncated_mdat_payload", func(t *testing.T) {
		var b bytes.Buffer
		b.Write(validInit)
		b.Write(validSeg[:len(validSeg)-2])
		s := NewStreamSplitter(&b)
		if _, err := s.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}
		if _, err := s.NextFragment(); !errors.Is(err, ErrStreamMalformed) {
			t.Fatalf("got %v, want ErrStreamMalformed", err)
		}
	})

	t.Run("init_cap_enforced_without_oom", func(t *testing.T) {
		// Claim a 100 GiB extended ftyp box; must reject before allocating.
		hdr := make([]byte, 16)
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "ftyp")
		binary.BigEndian.PutUint64(hdr[8:16], 100<<30)
		s := NewStreamSplitter(bytes.NewReader(hdr), StreamSplitOptions{MaxInitBytes: 1024})
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamInitTooLarge) {
			t.Fatalf("got %v, want ErrStreamInitTooLarge", err)
		}
	})

	t.Run("init_cap_enforced_normal_box", func(t *testing.T) {
		s := NewStreamSplitter(bytes.NewReader(validInit), StreamSplitOptions{MaxInitBytes: int64(len(validInit) - 1)})
		if _, err := s.ReadInit(); !errors.Is(err, ErrStreamInitTooLarge) {
			t.Fatalf("got %v, want ErrStreamInitTooLarge", err)
		}
	})

	t.Run("fragment_cap_enforced_without_oom", func(t *testing.T) {
		var b bytes.Buffer
		b.Write(validInit)
		hdr := make([]byte, 16)
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], "mdat")
		binary.BigEndian.PutUint64(hdr[8:16], 100<<30)
		b.Write(hdr)

		s := NewStreamSplitter(&b, StreamSplitOptions{MaxFragmentBytes: 4096})
		if _, err := s.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}
		if _, err := s.NextFragment(); !errors.Is(err, ErrStreamFragmentTooLarge) {
			t.Fatalf("got %v, want ErrStreamFragmentTooLarge", err)
		}
	})

	t.Run("fragment_cap_enforced_normal_box", func(t *testing.T) {
		var b bytes.Buffer
		b.Write(validInit)
		b.Write(validSeg)

		s := NewStreamSplitter(&b, StreamSplitOptions{MaxFragmentBytes: int64(len(validSeg) - 1)})
		if _, err := s.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}
		if _, err := s.NextFragment(); !errors.Is(err, ErrStreamFragmentTooLarge) {
			t.Fatalf("got %v, want ErrStreamFragmentTooLarge", err)
		}
	})
}
