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

type inspectedTraf struct {
	trackID     uint32
	tfdtVersion uint8
	tfdtSize    int
	baseDTS     uint64
	dataOffsets []int32
}

type inspectedFrag struct {
	seq       uint32
	moofStart int
	moofSize  int
	mdatStart int
	mdatData  []byte
	trafs     []inspectedTraf
	topTypes  []string
}

func inspectFragment(t *testing.T, raw []byte) inspectedFrag {
	t.Helper()
	var res inspectedFrag
	pos := 0
	for pos < len(raw) {
		typ, boxRaw, hdrLen, nextPos, err := nextRawBox(raw, pos)
		if err != nil {
			t.Fatalf("inspectFragment top box at %d: %v", pos, err)
		}
		res.topTypes = append(res.topTypes, typ)
		switch typ {
		case "moof":
			res.moofStart = pos
			res.moofSize = len(boxRaw)
			mpos := hdrLen
			for mpos < len(boxRaw) {
				mtyp, mraw, mhdr, mnext, err := nextRawBox(boxRaw, mpos)
				if err != nil {
					t.Fatalf("inspectFragment moof child at %d: %v", mpos, err)
				}
				mpayload := mraw[mhdr:]
				switch mtyp {
				case "mfhd":
					res.seq = binary.BigEndian.Uint32(mpayload[4:8])
				case "traf":
					var tr inspectedTraf
					tpos := mhdr
					for tpos < len(mraw) {
						ttyp, traw, thdr, tnext, err := nextRawBox(mraw, tpos)
						if err != nil {
							t.Fatalf("inspectFragment traf child at %d: %v", tpos, err)
						}
						tpayload := traw[thdr:]
						switch ttyp {
						case "tfhd":
							tr.trackID = binary.BigEndian.Uint32(tpayload[4:8])
						case "tfdt":
							tr.tfdtVersion = tpayload[0]
							tr.tfdtSize = len(traw)
							bdt, err := parseTFDT(tpayload)
							if err != nil {
								t.Fatalf("parseTFDT: %v", err)
							}
							tr.baseDTS = bdt
						case "trun":
							flags := uint32(tpayload[1])<<16 | uint32(tpayload[2])<<8 | uint32(tpayload[3])
							if flags&trunFlagDataOffsetPresent != 0 {
								tr.dataOffsets = append(tr.dataOffsets, int32(binary.BigEndian.Uint32(tpayload[8:12])))
							}
						}
						tpos = tnext
					}
					res.trafs = append(res.trafs, tr)
				}
				mpos = mnext
			}
		case "mdat":
			res.mdatStart = pos
			res.mdatData = append([]byte(nil), boxRaw[hdrLen:]...)
		}
		pos = nextPos
	}
	return res
}

func buildMultiTrackV0Fragment(seq uint32, videoBaseDTS, audioBaseDTS uint32, videoPayload, audioPayload []byte) []byte {
	w := newBoxWriter(512)

	// Prefix styp to verify top-level boxes before moof are preserved cleanly.
	styp := w.beginBox("styp")
	w.fourCC("msdh")
	w.u32(0)
	w.fourCC("cmfc")
	w.endBox(styp)

	moofStart := w.beginBox("moof")
	mfhd := w.beginFullBox("mfhd", 0, 0)
	w.u32(seq)
	w.endBox(mfhd)

	// Track 1: Video (tfdt v0, trun with data_offset)
	traf1 := w.beginBox("traf")
	tfhd1 := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleFlagsPresent)
	w.u32(1)
	w.u32(sampleFlagSync)
	w.endBox(tfhd1)
	tfdt1 := w.beginFullBox("tfdt", 0, 0)
	w.u32(videoBaseDTS)
	w.endBox(tfdt1)
	trun1 := w.beginFullBox("trun", 0, trunFlagDataOffsetPresent|trunFlagSampleDurationPresent|trunFlagSampleSizePresent)
	w.u32(1)
	vDataOffPos := w.len()
	w.i32(0)
	w.u32(360000) // 4s at 90kHz
	w.u32(uint32(len(videoPayload)))
	w.endBox(trun1)
	w.endBox(traf1)

	// Track 2: Audio (tfdt v0, trun with data_offset)
	traf2 := w.beginBox("traf")
	tfhd2 := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleFlagsPresent)
	w.u32(2)
	w.u32(sampleFlagSync)
	w.endBox(tfhd2)
	tfdt2 := w.beginFullBox("tfdt", 0, 0)
	w.u32(audioBaseDTS)
	w.endBox(tfdt2)
	trun2 := w.beginFullBox("trun", 0, trunFlagDataOffsetPresent|trunFlagSampleDurationPresent|trunFlagSampleSizePresent)
	w.u32(1)
	aDataOffPos := w.len()
	w.i32(0)
	w.u32(192000) // 4s at 48kHz
	w.u32(uint32(len(audioPayload)))
	w.endBox(trun2)
	w.endBox(traf2)

	w.endBox(moofStart)

	mdat := w.beginBox("mdat")
	vPayloadPos := w.len()
	w.raw(videoPayload)
	aPayloadPos := w.len()
	w.raw(audioPayload)
	w.endBox(mdat)

	w.patchI32(vDataOffPos, int32(vPayloadPos-moofStart))
	w.patchI32(aDataOffPos, int32(aPayloadPos-moofStart))
	return w.bytes()
}

func TestRebaseFragmentTimingV0PromotionAndMultiTrack(t *testing.T) {
	videoPayload := []byte{0x00, 0x00, 0x00, 0x04, 0x65, 0x11, 0x22, 0x33}
	audioPayload := []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	orig := buildMultiTrackV0Fragment(1, 0, 0, videoPayload, audioPayload)
	before := inspectFragment(t, orig)

	timescales := map[uint32]uint32{1: 90000, 2: 48000}
	// Shift by +60,000 ms (60s) and rewrite sequence to 16.
	rebased, err := RebaseFragmentTiming(orig, 16, timescales, 60_000)
	if err != nil {
		t.Fatalf("RebaseFragmentTiming: %v", err)
	}
	after := inspectFragment(t, rebased)

	if after.seq != 16 {
		t.Fatalf("mfhd.sequence_number = %d, want 16", after.seq)
	}
	if len(after.topTypes) != 3 || after.topTypes[0] != "styp" || after.topTypes[1] != "moof" || after.topTypes[2] != "mdat" {
		t.Fatalf("unexpected top-level boxes: %v", after.topTypes)
	}
	// Two v0 tfdt boxes promoted to v1 -> moof grows by +8 bytes total.
	if growth := after.moofSize - before.moofSize; growth != 8 {
		t.Fatalf("moof growth = %d, want 8", growth)
	}
	if !bytes.Equal(after.mdatData, before.mdatData) {
		t.Fatalf("mdat payload was mutated")
	}
	if len(after.trafs) != 2 {
		t.Fatalf("traf count = %d, want 2", len(after.trafs))
	}

	// Track 1 (video 90kHz): 60s = 5,400,000 ticks, promoted to v1 (20 bytes).
	vTraf := after.trafs[0]
	if vTraf.trackID != 1 || vTraf.tfdtVersion != 1 || vTraf.tfdtSize != 20 || vTraf.baseDTS != 5_400_000 {
		t.Fatalf("unexpected rebased video traf: %+v", vTraf)
	}
	if vTraf.dataOffsets[0] != before.trafs[0].dataOffsets[0]+8 {
		t.Fatalf("video trun.data_offset = %d, want %d", vTraf.dataOffsets[0], before.trafs[0].dataOffsets[0]+8)
	}
	gotVideoBytes := rebased[after.moofStart+int(vTraf.dataOffsets[0]) : after.moofStart+int(vTraf.dataOffsets[0])+len(videoPayload)]
	if !bytes.Equal(gotVideoBytes, videoPayload) {
		t.Fatalf("rebased video trun.data_offset points to %x, want %x", gotVideoBytes, videoPayload)
	}

	// Track 2 (audio 48kHz): 60s = 2,880,000 ticks, promoted to v1 (20 bytes).
	aTraf := after.trafs[1]
	if aTraf.trackID != 2 || aTraf.tfdtVersion != 1 || aTraf.tfdtSize != 20 || aTraf.baseDTS != 2_880_000 {
		t.Fatalf("unexpected rebased audio traf: %+v", aTraf)
	}
	if aTraf.dataOffsets[0] != before.trafs[1].dataOffsets[0]+8 {
		t.Fatalf("audio trun.data_offset = %d, want %d", aTraf.dataOffsets[0], before.trafs[1].dataOffsets[0]+8)
	}
	gotAudioBytes := rebased[after.moofStart+int(aTraf.dataOffsets[0]) : after.moofStart+int(aTraf.dataOffsets[0])+len(audioPayload)]
	if !bytes.Equal(gotAudioBytes, audioPayload) {
		t.Fatalf("rebased audio trun.data_offset points to %x, want %x", gotAudioBytes, audioPayload)
	}

	// Negative delta clamps to 0 without underflow.
	clamped, err := RebaseFragmentTiming(rebased, 0, timescales, -90_000)
	if err != nil {
		t.Fatalf("RebaseFragmentTiming negative clamp: %v", err)
	}
	clampedInfo := inspectFragment(t, clamped)
	if clampedInfo.seq != 16 {
		t.Fatalf("seq=0 should preserve existing sequence 16, got %d", clampedInfo.seq)
	}
	if clampedInfo.trafs[0].baseDTS != 0 || clampedInfo.trafs[1].baseDTS != 0 {
		t.Fatalf("negative delta must clamp baseDTS to 0, got video=%d audio=%d",
			clampedInfo.trafs[0].baseDTS, clampedInfo.trafs[1].baseDTS)
	}
}

func TestRebaseFragmentTimingV1InPlaceAndSequenceRewrite(t *testing.T) {
	seg, err := cmaf.BuildMediaSegment(1, []cmaf.SegmentTrack{
		{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			BaseMediaDecodeTime: 90_000,
			Samples: []cmaf.Sample{
				{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x65, 0x88}, Duration: 3000, IsSync: true},
			},
		},
		{
			TrackID:             2,
			Codec:               cmaf.CodecAAC,
			BaseMediaDecodeTime: 48_000,
			Samples: []cmaf.Sample{
				{Data: []byte{0xde, 0xad, 0xbe, 0xef}, Duration: 1024, IsSync: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildMediaSegment: %v", err)
	}
	before := inspectFragment(t, seg)
	timescales := map[uint32]uint32{1: 90000, 2: 48000}

	rebased, err := RebaseFragmentTiming(seg, 42, timescales, 120_000)
	if err != nil {
		t.Fatalf("RebaseFragmentTiming v1: %v", err)
	}
	after := inspectFragment(t, rebased)

	if len(rebased) != len(seg) || after.moofSize != before.moofSize {
		t.Fatalf("v1 tfdt rebase must not change size: before=%d after=%d", len(seg), len(rebased))
	}
	if after.seq != 42 {
		t.Fatalf("seq = %d, want 42", after.seq)
	}
	if after.trafs[0].baseDTS != 90_000+120*90_000 {
		t.Fatalf("video baseDTS = %d, want %d", after.trafs[0].baseDTS, 90_000+120*90_000)
	}
	if after.trafs[1].baseDTS != 48_000+120*48_000 {
		t.Fatalf("audio baseDTS = %d, want %d", after.trafs[1].baseDTS, 48_000+120*48_000)
	}
	if after.trafs[0].dataOffsets[0] != before.trafs[0].dataOffsets[0] || after.trafs[1].dataOffsets[0] != before.trafs[1].dataOffsets[0] {
		t.Fatalf("v1 in-place rebase must keep trun.data_offset unchanged")
	}
	if !bytes.Equal(after.mdatData, before.mdatData) {
		t.Fatalf("mdat payload changed")
	}
}

func TestStreamSplitterIdempotentAnchorRebasingAndStartSequence(t *testing.T) {
	initBytes, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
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
	})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	videoPayload := []byte{0x00, 0x00, 0x00, 0x02, 0x65, 0x01}
	audioPayload := []byte{0x11, 0x22, 0x33, 0x44}

	t.Run("shifts_tfdt_when_stream_starts_at_zero", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(initBytes)
		// FFmpeg ignored offset and started at t=0s and t=4s with v0 tfdt.
		stream.Write(buildMultiTrackV0Fragment(1, 0, 0, videoPayload, audioPayload))
		stream.Write(buildMultiTrackV0Fragment(2, 360_000, 192_000, videoPayload, audioPayload))

		splitter := NewStreamSplitter(&stream, StreamSplitOptions{
			AnchorStartMS: 60_000,
			StartSequence: 16,
		})
		if _, err := splitter.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}

		f1, err := splitter.NextFragment()
		if err != nil {
			t.Fatalf("NextFragment[1]: %v", err)
		}
		if f1.Sequence != 16 || f1.BaseDecodeTime != 5_400_000 {
			t.Fatalf("frag 1 got seq=%d bdt=%d, want seq=16 bdt=5400000", f1.Sequence, f1.BaseDecodeTime)
		}
		info1 := inspectFragment(t, f1.Bytes)
		if info1.seq != 16 || info1.trafs[0].baseDTS != 5_400_000 || info1.trafs[1].baseDTS != 2_880_000 {
			t.Fatalf("frag 1 bytes mismatch: %+v", info1)
		}

		f2, err := splitter.NextFragment()
		if err != nil {
			t.Fatalf("NextFragment[2]: %v", err)
		}
		if f2.Sequence != 17 || f2.BaseDecodeTime != 5_760_000 {
			t.Fatalf("frag 2 got seq=%d bdt=%d, want seq=17 bdt=5760000", f2.Sequence, f2.BaseDecodeTime)
		}
		info2 := inspectFragment(t, f2.Bytes)
		if info2.seq != 17 || info2.trafs[0].baseDTS != 5_760_000 || info2.trafs[1].baseDTS != 3_072_000 {
			t.Fatalf("frag 2 bytes mismatch: %+v", info2)
		}
	})

	t.Run("noop_when_stream_already_anchored_within_20ms", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(initBytes)
		// FFmpeg already honored -output_ts_offset (+10ms jitter from 60,000ms: within 20ms deadband).
		frag1 := buildMultiTrackV0Fragment(1, 5_400_900, 2_880_480, videoPayload, audioPayload)
		frag2 := buildMultiTrackV0Fragment(2, 5_760_900, 3_072_480, videoPayload, audioPayload)
		stream.Write(frag1)
		stream.Write(frag2)

		splitter := NewStreamSplitter(&stream, StreamSplitOptions{
			AnchorStartMS: 60_000,
			StartSequence: 16,
		})
		if _, err := splitter.ReadInit(); err != nil {
			t.Fatalf("ReadInit: %v", err)
		}

		f1, err := splitter.NextFragment()
		if err != nil {
			t.Fatalf("NextFragment[1]: %v", err)
		}
		if f1.Sequence != 16 || f1.BaseDecodeTime != 5_400_900 {
			t.Fatalf("frag 1 must not double-offset: seq=%d bdt=%d", f1.Sequence, f1.BaseDecodeTime)
		}
		info1 := inspectFragment(t, f1.Bytes)
		if info1.seq != 16 || info1.trafs[0].baseDTS != 5_400_900 || info1.trafs[1].baseDTS != 2_880_480 {
			t.Fatalf("frag 1 bytes double-offset or wrong seq: %+v", info1)
		}

		f2, err := splitter.NextFragment()
		if err != nil {
			t.Fatalf("NextFragment[2]: %v", err)
		}
		if f2.Sequence != 17 || f2.BaseDecodeTime != 5_760_900 {
			t.Fatalf("frag 2 must not double-offset: seq=%d bdt=%d", f2.Sequence, f2.BaseDecodeTime)
		}
		info2 := inspectFragment(t, f2.Bytes)
		if info2.seq != 17 || info2.trafs[0].baseDTS != 5_760_900 || info2.trafs[1].baseDTS != 3_072_480 {
			t.Fatalf("frag 2 bytes double-offset or wrong seq: %+v", info2)
		}
	})

	t.Run("rebases_60ms_drift_to_exact_anchor", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			vStartTicks uint32
			aStartTicks uint32
		}{
			// +60ms drift from 60,000ms (60,060ms)
			{"positive_60ms_drift", 5_405_400, 2_882_880},
			// -60ms drift from 60,000ms (59,940ms)
			{"negative_60ms_drift", 5_394_600, 2_877_120},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var stream bytes.Buffer
				stream.Write(initBytes)
				stream.Write(buildMultiTrackV0Fragment(1, tc.vStartTicks, tc.aStartTicks, videoPayload, audioPayload))
				stream.Write(buildMultiTrackV0Fragment(2, tc.vStartTicks+360_000, tc.aStartTicks+192_000, videoPayload, audioPayload))

				splitter := NewStreamSplitter(&stream, StreamSplitOptions{
					AnchorStartMS: 60_000,
					StartSequence: 16,
				})
				f1, err := splitter.NextFragment()
				if err != nil {
					t.Fatalf("NextFragment[1]: %v", err)
				}
				if f1.Sequence != 16 || f1.BaseDecodeTime != 5_400_000 {
					t.Fatalf("frag 1 got seq=%d bdt=%d, want seq=16 bdt=5400000", f1.Sequence, f1.BaseDecodeTime)
				}
				info1 := inspectFragment(t, f1.Bytes)
				if info1.trafs[0].baseDTS != 5_400_000 || info1.trafs[1].baseDTS != 2_880_000 {
					t.Fatalf("frag 1 bytes not rebased accurately: %+v", info1)
				}

				f2, err := splitter.NextFragment()
				if err != nil {
					t.Fatalf("NextFragment[2]: %v", err)
				}
				if f2.Sequence != 17 || f2.BaseDecodeTime != 5_760_000 {
					t.Fatalf("frag 2 got seq=%d bdt=%d, want seq=17 bdt=5760000", f2.Sequence, f2.BaseDecodeTime)
				}
				info2 := inspectFragment(t, f2.Bytes)
				if info2.trafs[0].baseDTS != 5_760_000 || info2.trafs[1].baseDTS != 3_072_000 {
					t.Fatalf("frag 2 bytes not rebased accurately: %+v", info2)
				}
			})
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

	build500msChunk := func(rawSeq uint32, chunkIdx int, keyframe bool) []byte {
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
			{TrackID: 1, Codec: cmaf.CodecH264, BaseMediaDecodeTime: uint64(chunkIdx) * 45000, Samples: vSamples},
			{TrackID: 2, Codec: cmaf.CodecAAC, BaseMediaDecodeTime: uint64(chunkIdx) * 24000, Samples: aSamples},
		})
		if err != nil {
			t.Fatalf("cmaf.BuildMediaSegment(%d): %v", rawSeq, err)
		}
		return segBytes
	}

	t.Run("groups_8x500ms_chunks_into_4s_segments_with_monotonic_seq_and_tfdt", func(t *testing.T) {
		var rawStream bytes.Buffer
		rawStream.Write(initBytes)
		// 2 x 4.0s segments = 16 x 500ms chunks. Keyframes at chunk 0 and chunk 8.
		for i := 0; i < 16; i++ {
			rawStream.Write(build500msChunk(uint32(i+1), i, i%8 == 0))
		}

		const (
			startSeg      = 10
			anchorStartMS = int64(40_000)
			startSeq      = uint32(11)
		)
		splitter := NewStreamSplitter(&rawStream, StreamSplitOptions{
			AnchorStartMS: anchorStartMS,
			StartSequence: startSeq,
		})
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
		rawStream.Write(build500msChunk(1, 0, true))
		rawStream.Write(build500msChunk(2, 1, true))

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
