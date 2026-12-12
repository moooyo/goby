package stream

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

const (
	tfhdFlagDefaultBaseIsMoof uint32 = 0x020000
	sampleFlagSync            uint32 = 0x02000000
	sampleFlagNonSync         uint32 = 0x01010000
)

type testBoxWriter struct {
	buf []byte
}

func newTestBoxWriter(capHint int) *testBoxWriter { return &testBoxWriter{buf: make([]byte, 0, capHint)} }
func (w *testBoxWriter) bytes() []byte            { return w.buf }
func (w *testBoxWriter) u8(v uint8)               { w.buf = append(w.buf, v) }
func (w *testBoxWriter) u24(v uint32)             { w.buf = append(w.buf, byte(v>>16), byte(v>>8), byte(v)) }
func (w *testBoxWriter) u32(v uint32)             { w.buf = binary.BigEndian.AppendUint32(w.buf, v) }
func (w *testBoxWriter) u64(v uint64)             { w.buf = binary.BigEndian.AppendUint64(w.buf, v) }

func (w *testBoxWriter) zeros(n int) {
	if n > 0 {
		w.buf = append(w.buf, make([]byte, n)...)
	}
}

func (w *testBoxWriter) beginBox(typ string) int {
	start := len(w.buf)
	w.u32(0)
	w.buf = append(w.buf, typ[0], typ[1], typ[2], typ[3])
	return start
}

func (w *testBoxWriter) beginFullBox(typ string, version uint8, flags uint32) int {
	start := w.beginBox(typ)
	w.u8(version)
	w.u24(flags)
	return start
}

func (w *testBoxWriter) endBox(start int) {
	binary.BigEndian.PutUint32(w.buf[start:start+4], uint32(len(w.buf)-start))
}

func sampleAVCC(nalLenSize int) []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{
		1,
		0x64, 0x00, 0x28,
		0xFC | byte(nalLenSize-1),
		0xE1,
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

func sampleAACASC(aot, srIdx, ch int) []byte {
	return []byte{
		byte(aot<<3) | byte((srIdx>>1)&0x07),
		byte((srIdx&1)<<7) | byte((ch&0x0F)<<3),
	}
}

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
	tracks := []cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90000,
			Width:       1280,
			Height:      720,
			CodecConfig: sampleAVCC(4),
		},
		{
			TrackID:     2,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}

	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	var expectedSegs [][]byte
	var stream bytes.Buffer
	stream.Write(initBytes)

	type fragExpect struct {
		seq      uint32
		baseDTS  uint64
		durUnits uint64
		durMS    int64
		keyframe bool
	}
	expects := []fragExpect{
		{seq: 1, baseDTS: 0, durUnits: 180000, durMS: 2000, keyframe: true},
		{seq: 2, baseDTS: 180000, durUnits: 90000, durMS: 1000, keyframe: false},
		{seq: 3, baseDTS: 270000, durUnits: 180000, durMS: 2000, keyframe: true},
	}

	for idx, exp := range expects {
		videoFrames := int(exp.durUnits / 3000)
		vSamples := make([]cmaf.Sample, videoFrames)
		for i := range vSamples {
			vSamples[i] = cmaf.Sample{
				Data:     []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(i)},
				Duration: 3000,
				IsSync:   i == 0 && exp.keyframe,
			}
		}
		aSamples := []cmaf.Sample{
			{Data: []byte{0xde, 0xad, 0xbe, 0xef}, Duration: 1024, IsSync: true},
			{Data: []byte{0xca, 0xfe, 0xba, 0xbe}, Duration: 1024, IsSync: true},
		}

		segTracks := []cmaf.SegmentTrack{
			{TrackID: 1, Codec: cmaf.CodecH264, BaseMediaDecodeTime: exp.baseDTS, Samples: vSamples},
			{TrackID: 2, Codec: cmaf.CodecAAC, BaseMediaDecodeTime: uint64(idx) * 2048, Samples: aSamples},
		}
		if idx == 1 {
			segTracks[0], segTracks[1] = segTracks[1], segTracks[0]
		}

		segBytes, err := cmaf.BuildMediaSegment(exp.seq, segTracks)
		if err != nil {
			t.Fatalf("cmaf.BuildMediaSegment(%d): %v", exp.seq, err)
		}
		expectedSegs = append(expectedSegs, segBytes)
		stream.Write(segBytes)
	}

	stream.Write(buildSimpleBox("mfra", make([]byte, 16)))

	splitter := NewStreamSplitter(&stream)
	gotInit, err := splitter.ReadInit()
	if err != nil {
		t.Fatalf("ReadInit: %v", err)
	}
	if !bytes.Equal(gotInit, initBytes) {
		t.Fatalf("init mismatch: got %d bytes, want %d", len(gotInit), len(initBytes))
	}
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
		if frag.DurationUnits != exp.durUnits {
			t.Errorf("frag[%d].DurationUnits = %d, want %d", i, frag.DurationUnits, exp.durUnits)
		}
		if frag.DurationMS != exp.durMS {
			t.Errorf("frag[%d].DurationMS = %d, want %d", i, frag.DurationMS, exp.durMS)
		}
		if frag.Duration != time.Duration(exp.durMS)*time.Millisecond {
			t.Errorf("frag[%d].Duration = %v, want %v", i, frag.Duration, time.Duration(exp.durMS)*time.Millisecond)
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
	tracks := []cmaf.TrackConfig{
		{
			TrackID:               1,
			Codec:                 cmaf.CodecH264,
			Timescale:             24000,
			Width:                 640,
			Height:                360,
			CodecConfig:           sampleAVCC(4),
			DefaultSampleDuration: 1001,
		},
	}
	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	buildMoofWithoutPerSampleDur := func(seq uint32, tfdtV0 bool, baseDTS uint64, overrideTFHDDur uint32, sampleCount uint32, firstSync bool) []byte {
		w := newTestBoxWriter(256)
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
		w.u32(1)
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
			w.u32(4)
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
	stream.Write(buildMoofWithoutPerSampleDur(1, true, 1001, 0, 48, true))
	const largeDTS uint64 = (1 << 33) + 48048
	stream.Write(buildMoofWithoutPerSampleDur(1, false, largeDTS, 1000, 24, false))

	splitter := NewStreamSplitter(&stream)
	f1, err := splitter.NextFragment()
	if err != nil {
		t.Fatalf("NextFragment[1]: %v", err)
	}
	if len(splitter.InitSegment()) != len(initBytes) {
		t.Fatalf("InitSegment not populated on lazy NextFragment")
	}
	if f1.Sequence != 1 || f1.DurationUnits != 48*1001 || f1.BaseDecodeTime != 1001 || !f1.Keyframe {
		t.Fatalf("unexpected frag 1: %+v", f1)
	}
	if f1.DurationMS != 2002 {
		t.Fatalf("frag 1 DurationMS = %d, want 2002", f1.DurationMS)
	}

	f2, err := splitter.NextFragment()
	if err != nil {
		t.Fatalf("NextFragment[2]: %v", err)
	}
	if f2.Sequence != 2 || f2.DurationUnits != 24*1000 || f2.DurationMS != 1000 || f2.BaseDecodeTime != largeDTS || f2.Keyframe {
		t.Fatalf("unexpected frag 2: %+v", f2)
	}
}

func TestStreamSplitterExtended64BitBoxesAndStypSidx(t *testing.T) {
	tracks := []cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}
	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	var extInit bytes.Buffer
	if err := walkMP4Boxes(initBytes, func(box mp4Box) error {
		extInit.Write(buildExtendedBox(box.typ, box.payload))
		return nil
	}); err != nil {
		t.Fatalf("walk init: %v", err)
	}

	segBytes, err := cmaf.BuildMediaSegment(5, []cmaf.SegmentTrack{
		{
			TrackID:             1,
			Codec:               cmaf.CodecAAC,
			BaseMediaDecodeTime: 96000,
			Samples: []cmaf.Sample{
				{Data: []byte{1, 2, 3, 4}, Duration: 1024, IsSync: true},
				{Data: []byte{5, 6, 7, 8}, Duration: 1024, IsSync: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildMediaSegment: %v", err)
	}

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
	if frag.Sequence != 5 || frag.TrackID != 1 || frag.Timescale != 48000 || frag.DurationUnits != 2048 || !frag.Keyframe {
		t.Fatalf("unexpected extended fragment: %+v", frag)
	}
	if !bytes.Equal(frag.Bytes, extFrag.Bytes()) {
		t.Fatalf("extended fragment bytes mismatch: got %d want %d", len(frag.Bytes), extFrag.Len())
	}
}

func TestStreamSplitterErrorsAndSizeCaps(t *testing.T) {
	validInit, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90000,
			Width:       320,
			Height:      180,
			CodecConfig: sampleAVCC(4),
		},
	})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	validSeg, err := cmaf.BuildMediaSegment(1, []cmaf.SegmentTrack{
		{
			TrackID: 1,
			Codec:   cmaf.CodecH264,
			Samples: []cmaf.Sample{{Data: []byte{1, 2, 3, 4}, Duration: 3000, IsSync: true}},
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

func TestSegmentChunkerMultiFragment4sGrid(t *testing.T) {
	tracks := []cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90000,
			Width:       1280,
			Height:      720,
			CodecConfig: sampleAVCC(4),
		},
		{
			TrackID:     2,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}
	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	build500msChunk := func(rawSeq uint32, anchorStartMS int64, chunkIdx int, keyframe bool) []byte {
		// 15 frames @ 30fps (3000 ticks @ 90kHz) = 45,000 ticks = 500ms.
		vSamples := make([]cmaf.Sample, 15)
		for i := range vSamples {
			vSamples[i] = cmaf.Sample{
				Data:     []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(chunkIdx)},
				Duration: 3000,
				IsSync:   i == 0 && keyframe,
			}
		}
		aSamples := make([]cmaf.Sample, 24)
		for i := range aSamples {
			aSamples[i] = cmaf.Sample{
				Data:     []byte{0xaa, 0xbb, 0xcc, 0xdd},
				Duration: 1000,
				IsSync:   true,
			}
		}
		segBytes, err := cmaf.BuildMediaSegment(rawSeq, []cmaf.SegmentTrack{
			{TrackID: 1, Codec: cmaf.CodecH264, BaseMediaDecodeTime: uint64(anchorStartMS)*90 + uint64(chunkIdx)*45000, Samples: vSamples},
			{TrackID: 2, Codec: cmaf.CodecAAC, BaseMediaDecodeTime: uint64(anchorStartMS)*48 + uint64(chunkIdx)*24000, Samples: aSamples},
		})
		if err != nil {
			t.Fatalf("cmaf.BuildMediaSegment(%d): %v", rawSeq, err)
		}
		return segBytes
	}

	t.Run("groups_8x500ms_chunks_into_4s_segments_with_monotonic_seq_and_tfdt", func(t *testing.T) {
		const (
			startSeg      = 10
			anchorStartMS = int64(40_000)
		)
		var rawStream bytes.Buffer
		rawStream.Write(initBytes)
		// 2 x 4.0s segments = 16 x 500ms chunks. Keyframes at chunk 0 and chunk 8.
		for i := 0; i < 16; i++ {
			rawStream.Write(build500msChunk(uint32(i+1), anchorStartMS, i, i%8 == 0))
		}

		splitter := NewStreamSplitter(&rawStream)
		gotInit, err := splitter.ReadInit()
		if err != nil || !bytes.Equal(gotInit, initBytes) {
			t.Fatalf("ReadInit mismatch: err=%v len=%d", err, len(gotInit))
		}

		chunker := NewSegmentChunker(splitter, startSeg, 4000, true)
		segChunks := make(map[int][][]byte)
		segFinalized := make(map[int]bool)

		for {
			ch, err := chunker.NextChunk()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("NextChunk: %v", err)
			}
			if segFinalized[ch.Index] {
				t.Fatalf("received chunk for already-finalized segment %d", ch.Index)
			}
			if len(ch.Data) > 0 {
				segChunks[ch.Index] = append(segChunks[ch.Index], ch.Data)
			}
			if ch.IsFinal {
				segFinalized[ch.Index] = true
			}
		}

		if len(segChunks) != 2 || !segFinalized[10] || !segFinalized[11] {
			t.Fatalf("expected finalized segments 10 and 11, got chunks=%d finalized=%v", len(segChunks), segFinalized)
		}

		expectedVideoDTS := uint64(anchorStartMS) * 90
		for _, segIdx := range []int{10, 11} {
			if len(segChunks[segIdx]) != 8 {
				t.Fatalf("seg %d chunk count = %d, want 8", segIdx, len(segChunks[segIdx]))
			}
			// Concatenate all 8 chunks into one complete 4.0s .m4s segment and verify
			// ISO BMFF structure, strictly increasing mfhd.sequence_number, and monotonic tfdt.
			var combined bytes.Buffer
			combined.Write(initBytes)
			for _, c := range segChunks[segIdx] {
				combined.Write(c)
			}
			verifySplitter := NewStreamSplitter(&combined)
			if _, err := verifySplitter.ReadInit(); err != nil {
				t.Fatalf("verify ReadInit seg %d: %v", segIdx, err)
			}
			for ci := 0; ci < 8; ci++ {
				frag, err := verifySplitter.NextFragment()
				if err != nil {
					t.Fatalf("verify seg %d frag %d: %v", segIdx, ci, err)
				}
				wantSeq := uint32(segIdx)*ChunkedSequenceStride + uint32(ci) + 1
				if frag.Sequence != wantSeq {
					t.Fatalf("seg %d frag %d sequence = %d, want %d", segIdx, ci, frag.Sequence, wantSeq)
				}
				if frag.BaseDecodeTime != expectedVideoDTS {
					t.Fatalf("seg %d frag %d tfdt = %d, want %d", segIdx, ci, frag.BaseDecodeTime, expectedVideoDTS)
				}
				wantKF := ci == 0
				if frag.Keyframe != wantKF {
					t.Fatalf("seg %d frag %d keyframe = %v, want %v", segIdx, ci, frag.Keyframe, wantKF)
				}
				expectedVideoDTS += 45000
			}
			if _, err := verifySplitter.NextFragment(); !errors.Is(err, io.EOF) {
				t.Fatalf("seg %d expected EOF after 8 fragments, got %v", segIdx, err)
			}
		}
	})

	t.Run("non_chunked_mode_emits_each_fragment_as_final_segment", func(t *testing.T) {
		var rawStream bytes.Buffer
		rawStream.Write(initBytes)
		rawStream.Write(build500msChunk(1, 0, 0, true))
		rawStream.Write(build500msChunk(2, 0, 1, true))

		splitter := NewStreamSplitter(&rawStream)
		if _, err := splitter.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}
		chunker := NewSegmentChunker(splitter, 3, 4000, false)
		for wantIdx := 3; wantIdx <= 4; wantIdx++ {
			ch, err := chunker.NextChunk()
			if err != nil {
				t.Fatalf("NextChunk(%d): %v", wantIdx, err)
			}
			if ch.Index != wantIdx || !ch.IsFinal || len(ch.Data) == 0 {
				t.Fatalf("got {idx=%d final=%v len=%d}, want idx=%d final=true non-empty",
					ch.Index, ch.IsFinal, len(ch.Data), wantIdx)
			}
		}
		if _, err := chunker.NextChunk(); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF, got %v", err)
		}
	})

	t.Run("full_grid_single_fragment_emits_directly_without_empty_finalizer", func(t *testing.T) {
		var rawStream bytes.Buffer
		rawStream.Write(initBytes)
		for seg := 0; seg < 2; seg++ {
			vSamples := make([]cmaf.Sample, 120) // 4.0s @ 30fps
			for i := range vSamples {
				vSamples[i] = cmaf.Sample{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(seg)}, Duration: 3000, IsSync: i == 0}
			}
			segBytes, err := cmaf.BuildMediaSegment(uint32(seg+1), []cmaf.SegmentTrack{
				{TrackID: 1, Codec: cmaf.CodecH264, BaseMediaDecodeTime: uint64(seg) * 360000, Samples: vSamples},
			})
			if err != nil {
				t.Fatalf("BuildMediaSegment: %v", err)
			}
			rawStream.Write(segBytes)
		}
		splitter := NewStreamSplitter(&rawStream)
		if _, err := splitter.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}
		chunker := NewSegmentChunker(splitter, 0, 4000, true)
		for wantIdx := 0; wantIdx < 2; wantIdx++ {
			ch, err := chunker.NextChunk()
			if err != nil {
				t.Fatalf("NextChunk(%d): %v", wantIdx, err)
			}
			if ch.Index != wantIdx || !ch.IsFinal || len(ch.Data) == 0 {
				t.Fatalf("full-grid chunk %d: got {idx=%d final=%v len=%d}", wantIdx, ch.Index, ch.IsFinal, len(ch.Data))
			}
		}
		if _, err := chunker.NextChunk(); !errors.Is(err, io.EOF) {
			t.Fatalf("expected EOF, got %v", err)
		}
	})
}
