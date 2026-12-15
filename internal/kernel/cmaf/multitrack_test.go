package cmaf_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
)

func inspectSingleTrackInit(t *testing.T, initBytes []byte) (trackID uint32, handler string, timescale uint32, lang string) {
	t.Helper()
	top := parseBoxTree(t, initBytes)
	moov := findBox(top, "moov")
	if moov == nil {
		t.Fatal("init segment missing moov")
	}
	traks := findAllBoxes(moov.children, "trak")
	if len(traks) != 1 {
		t.Fatalf("expected exactly 1 trak in single-track init segment, got %d", len(traks))
	}
	tkhd := findBox(traks[0].children, "tkhd")
	if tkhd == nil || len(tkhd.payload) < 24 {
		t.Fatal("missing tkhd")
	}
	trackID = binary.BigEndian.Uint32(tkhd.payload[20:24])

	mdia := findBox(traks[0].children, "mdia")
	mdhd := findBox(mdia.children, "mdhd")
	ts, _, l, ok := parseMDHDBox(mdhd.payload)
	if !ok {
		t.Fatal("invalid mdhd")
	}
	timescale = ts
	lang = l

	hdlr := findBox(mdia.children, "hdlr")
	if hdlr == nil || len(hdlr.payload) < 12 {
		t.Fatal("missing hdlr")
	}
	handler = string(hdlr.payload[8:12])

	mvex := findBox(moov.children, "mvex")
	trexs := findAllBoxes(mvex.children, "trex")
	if len(trexs) != 1 {
		t.Fatalf("expected 1 trex, got %d", len(trexs))
	}
	trexID := binary.BigEndian.Uint32(trexs[0].payload[4:8])
	if trexID != trackID {
		t.Fatalf("trex track_ID=%d != tkhd track_ID=%d", trexID, trackID)
	}
	return trackID, handler, timescale, lang
}

func inspectSingleTrackMediaSeg(t *testing.T, segBytes []byte) (seq uint32, trackID uint32, tfdt uint64, sampleCount uint32) {
	t.Helper()
	top := parseBoxTree(t, segBytes)
	if len(top) != 3 || top[0].typ != "styp" || top[1].typ != "moof" || top[2].typ != "mdat" {
		t.Fatalf("unexpected media segment structure: %d boxes", len(top))
	}
	moof := top[1]
	mfhd := findBox(moof.children, "mfhd")
	seq = binary.BigEndian.Uint32(mfhd.payload[4:8])

	trafs := findAllBoxes(moof.children, "traf")
	if len(trafs) != 1 {
		t.Fatalf("expected exactly 1 traf in demuxed media segment, got %d", len(trafs))
	}
	tfhd := findBox(trafs[0].children, "tfhd")
	trackID = binary.BigEndian.Uint32(tfhd.payload[4:8])

	tfdtBox := findBox(trafs[0].children, "tfdt")
	if tfdtBox.payload[0] != 1 {
		t.Fatalf("expected tfdt v1, got v%d", tfdtBox.payload[0])
	}
	tfdt = binary.BigEndian.Uint64(tfdtBox.payload[4:12])

	trun := findBox(trafs[0].children, "trun")
	sampleCount = binary.BigEndian.Uint32(trun.payload[4:8])
	return seq, trackID, tfdt, sampleCount
}

func TestMultiAudioMP4DemuxAndTFDTAlignment(t *testing.T) {
	makeAVCC4 := func(nal []byte) []byte {
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}
	vSamples := make([][]byte, 8)
	for i := range vSamples {
		nalType := byte(0x41)
		if i%4 == 0 {
			nalType = 0x65
		}
		vSamples[i] = makeAVCC4([]byte{nalType, byte(i + 1), 0xAA, 0xBB})
	}
	a0Samples := make([][]byte, 8)
	a1Samples := make([][]byte, 8)
	for i := range a0Samples {
		a0Samples[i] = []byte{0x21, 0x10, byte(i + 1), 0xEE}
		a1Samples[i] = []byte{0xFC, byte(i + 1), 0xDD, 0xCC}
	}

	opusDOps, err := cmaf.OpusHeadToDOps(sampleOpusHead(6, 312, 48000, 0, 1, []byte{4, 2, 0, 4, 1, 2, 3, 5}))
	if err != nil {
		t.Fatalf("OpusHeadToDOps: %v", err)
	}

	mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  2500,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     90000,
				Width:         1920,
				Height:        1080,
				Language:      "und",
				CodecConfig:   sampleAVCC(4),
				NALLengthSize: 4,
			},
			EditShift:   45000, // +500ms @ 90kHz
			STTS:        []cmaftest.MP4STTSEntry{{Count: 8, Delta: 22500}},
			STSS:        []uint32{1, 5},
			Samples:     vSamples,
			ChunkStride: 2,
		},
		Audios: []cmaftest.SyntheticMP4TrackSpec{
			{
				ContainerTrackIndex: 1,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: sampleAACASC(2, 3, 2),
				},
				EditShift:   24000, // +500ms @ 48kHz
				STTS:        []cmaftest.MP4STTSEntry{{Count: 8, Delta: 12000}},
				Samples:     a0Samples,
				ChunkStride: 2,
			},
			{
				ContainerTrackIndex: 2,
				Config: cmaf.TrackConfig{
					TrackID:     3,
					Codec:       cmaf.CodecOpus,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    6,
					SampleSize:  16,
					Language:    "jpn",
					CodecConfig: opusDOps,
				},
				EditShift:   24000, // +500ms @ 48kHz
				STTS:        []cmaftest.MP4STTSEntry{{Count: 8, Delta: 12000}},
				Samples:     a1Samples,
				ChunkStride: 2,
			},
		},
	})

	r := bytes.NewReader(mp4Bytes)
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(MP4): %v", err)
	}
	if idx.Container != "mp4" {
		t.Fatalf("Container = %q, want mp4", idx.Container)
	}
	if idx.OriginMS != 500 {
		t.Fatalf("OriginMS = %d, want 500", idx.OriginMS)
	}
	if idx.VideoTrack == nil || len(idx.AudioTracks) != 2 {
		t.Fatalf("unexpected tracks: video=%v audios=%d", idx.VideoTrack != nil, len(idx.AudioTracks))
	}

	vCodec, err := cmaf.CodecString(*idx.VideoTrack)
	if err != nil || vCodec != "avc1.640028" {
		t.Fatalf("video CodecString = %q, err=%v", vCodec, err)
	}
	a0Codec, err := cmaf.CodecString(idx.AudioTracks[0].Config)
	if err != nil || a0Codec != "mp4a.40.2" {
		t.Fatalf("audio0 CodecString = %q, err=%v", a0Codec, err)
	}
	a1Codec, err := cmaf.CodecString(idx.AudioTracks[1].Config)
	if err != nil || a1Codec != "Opus" {
		t.Fatalf("audio1 CodecString = %q, err=%v", a1Codec, err)
	}

	vInit, err := idx.BuildVideoInitSegment()
	if err != nil {
		t.Fatalf("BuildVideoInitSegment: %v", err)
	}
	vID, vHdlr, vTS, _ := inspectSingleTrackInit(t, vInit)
	if vID != 1 || vHdlr != "vide" || vTS != 90000 {
		t.Fatalf("video init mismatch: id=%d hdlr=%q ts=%d", vID, vHdlr, vTS)
	}

	a0Init, err := idx.BuildAudioInitSegment(0)
	if err != nil {
		t.Fatalf("BuildAudioInitSegment(0): %v", err)
	}
	a0ID, a0Hdlr, a0TS, a0Lang := inspectSingleTrackInit(t, a0Init)
	if a0ID != 1 || a0Hdlr != "soun" || a0TS != 48000 || a0Lang != "eng" {
		t.Fatalf("audio0 init mismatch: id=%d hdlr=%q ts=%d lang=%q", a0ID, a0Hdlr, a0TS, a0Lang)
	}

	a1Init, err := idx.BuildAudioInitSegment(1)
	if err != nil {
		t.Fatalf("BuildAudioInitSegment(1): %v", err)
	}
	a1ID, a1Hdlr, a1TS, a1Lang := inspectSingleTrackInit(t, a1Init)
	if a1ID != 1 || a1Hdlr != "soun" || a1TS != 48000 || a1Lang != "jpn" {
		t.Fatalf("audio1 init mismatch: id=%d hdlr=%q ts=%d lang=%q", a1ID, a1Hdlr, a1TS, a1Lang)
	}

	segs := idx.Segments(1000)
	if len(segs) != 2 {
		t.Fatalf("Segments len = %d, want 2", len(segs))
	}
	expectedOriginMS := []int64{500, 1500}

	for i, segSpec := range segs {
		vSegBytes, err := idx.BuildVideoMediaSegment(r, uint32(i+1), segSpec)
		if err != nil {
			t.Fatalf("BuildVideoMediaSegment[%d]: %v", i, err)
		}
		a0SegBytes, err := idx.BuildAudioMediaSegment(r, 0, uint32(i+1), segSpec)
		if err != nil {
			t.Fatalf("BuildAudioMediaSegment(0)[%d]: %v", i, err)
		}
		a1SegBytes, err := idx.BuildAudioMediaSegment(r, 1, uint32(i+1), segSpec)
		if err != nil {
			t.Fatalf("BuildAudioMediaSegment(1)[%d]: %v", i, err)
		}

		vSeq, vTrkID, vTFDT, vCnt := inspectSingleTrackMediaSeg(t, vSegBytes)
		a0Seq, a0TrkID, a0TFDT, a0Cnt := inspectSingleTrackMediaSeg(t, a0SegBytes)
		a1Seq, a1TrkID, a1TFDT, a1Cnt := inspectSingleTrackMediaSeg(t, a1SegBytes)

		if vSeq != uint32(i+1) || a0Seq != uint32(i+1) || a1Seq != uint32(i+1) {
			t.Fatalf("seg %d sequence mismatch: %d/%d/%d", i, vSeq, a0Seq, a1Seq)
		}
		if vTrkID != 1 || a0TrkID != 1 || a1TrkID != 1 {
			t.Fatalf("seg %d track_IDs must all be 1, got %d/%d/%d", i, vTrkID, a0TrkID, a1TrkID)
		}
		if vCnt != 4 || a0Cnt != 4 || a1Cnt != 4 {
			t.Fatalf("seg %d sample counts = %d/%d/%d, want 4/4/4", i, vCnt, a0Cnt, a1Cnt)
		}

		vMS := cmaf.RescaleInt64(int64(vTFDT), cmaf.MillisecondsPerSecond, int64(vTS))
		a0MS := cmaf.RescaleInt64(int64(a0TFDT), cmaf.MillisecondsPerSecond, int64(a0TS))
		a1MS := cmaf.RescaleInt64(int64(a1TFDT), cmaf.MillisecondsPerSecond, int64(a1TS))

		if vMS != expectedOriginMS[i] || a0MS != vMS || a1MS != vMS {
			t.Fatalf("seg %d tfdt timeline drift: video=%dms, audio0=%dms, audio1=%dms, want %dms",
				i, vMS, a0MS, a1MS, expectedOriginMS[i])
		}

		byIdx, err := testReadAudioTrack(idx, r, 1, segSpec)
		if err != nil {
			t.Fatalf("testReadAudioTrack(1)[%d]: %v", i, err)
		}
		if byIdx.TrackID != 1 || byIdx.BaseMediaDecodeTime != a1TFDT || !bytes.Equal(byIdx.Samples[0].Data, a1Samples[i*4]) {
			t.Fatalf("testReadAudioTrack(1)[%d] mismatch", i)
		}
	}
}

func TestMultiAudioMKVDemuxAndTFDTAlignment(t *testing.T) {
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	aacASC := sampleAACASC(2, 3, 2)
	ac3Frame := sampleAC3SyncFrame()

	makeHEVCFrame := func(isIDR bool, tag byte) []byte {
		nalType := byte(1 << 1)
		if isIDR {
			nalType = byte(19 << 1)
		}
		nal := []byte{nalType, 0x01, tag, 0x99}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	infoPayload := append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 3000.0)...,
	)
	infoElem := ebmlElem(mkvIDInfo, infoPayload)

	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))

	audio0Entry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 2),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000),
		ebmlElem(mkvIDLanguage, []byte("eng")),
		ebmlElem(mkvIDCodecID, []byte("A_AAC")),
		ebmlElem(mkvIDCodecPrivate, aacASC),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 2)...)),
	}, nil))

	audio1Entry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 3),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000),
		ebmlElem(mkvIDLanguage, []byte("jpn")),
		ebmlElem(mkvIDCodecID, []byte("A_AC3")),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 6)...)),
	}, nil))

	tracksElem := ebmlElem(mkvIDTracks, bytes.Join([][]byte{videoEntry, audio0Entry, audio1Entry}, nil))

	makeCluster := func(ts uint64, tag byte) []byte {
		var body []byte
		body = append(body, ebmlUintElem(mkvIDClusterTimestamp, ts)...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, makeHEVCFrame(true, tag)))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 500, false, cmaf.MKVLacingNone, makeHEVCFrame(false, tag+1)))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 0, true, cmaf.MKVLacingNone, []byte{0x21, tag, 0x01}))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 500, true, cmaf.MKVLacingNone, []byte{0x21, tag, 0x02}))...)
		f0 := append([]byte(nil), ac3Frame...)
		f0[len(f0)-1] = tag
		f1 := append([]byte(nil), ac3Frame...)
		f1[len(f1)-1] = tag + 1
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, 0, true, cmaf.MKVLacingNone, f0))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, 500, true, cmaf.MKVLacingNone, f1))...)
		return ebmlElem(mkvIDCluster, body)
	}

	c0 := makeCluster(1000, 0x10)
	c1 := makeCluster(2000, 0x20)

	c0Pos := uint64(len(infoElem) + len(tracksElem))
	c1Pos := c0Pos + uint64(len(c0))

	makeCuePoint := func(cueTime, clusterPos uint64) []byte {
		tp := ebmlElem(mkvIDCueTrackPositions, append(
			ebmlUintElem(mkvIDCueTrack, 1),
			ebmlUintElem(mkvIDCueClusterPosition, clusterPos)...,
		))
		return ebmlElem(mkvIDCuePoint, append(ebmlUintElem(mkvIDCueTime, cueTime), tp...))
	}
	cuesElem := ebmlElem(mkvIDCues, append(makeCuePoint(1000, c0Pos), makeCuePoint(2000, c1Pos)...))

	ebmlHdr := makeMKVHeader()
	segPayload := bytes.Join([][]byte{infoElem, tracksElem, c0, c1, cuesElem}, nil)
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), uint64(len(segPayload)))
	mkvBytes := bytes.Join([][]byte{ebmlHdr, segHdr, segPayload}, nil)
	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	cues := []cmaftest.MKVCueEntry{
		{CueTime: 1000, TimeMS: 1000, ClusterOffset: segDataOff + int64(c0Pos)},
		{CueTime: 2000, TimeMS: 2000, ClusterOffset: segDataOff + int64(c1Pos)},
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecHEVC,
		Timescale:     1000,
		Duration:      3000,
		Language:      "und",
		Width:         1920,
		Height:        1080,
		CodecConfig:   hvcc,
		NALLengthSize: 4,
	}
	builtMKV := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    3000,
		OriginMS:      1000,
		VideoTrack:    &vCfg,
		VideoTrackIdx: 0,
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         2,
				CodecID:             "A_AAC",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: aacASC,
				},
			},
			{
				ContainerTrackIndex: 2,
				TrackNumber:         3,
				CodecID:             "A_AC3",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     3,
					Codec:       cmaf.CodecAC3,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    6,
					SampleSize:  16,
					Language:    "jpn",
					CodecConfig: []byte{0x10, 0x3D, 0xC0},
				},
			},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvBytes)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvBytes)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 500_000_000},
			Audios: []*cmaftest.MKVTrackInfo{
				{TrackNumber: 2, DefaultDurNs: 500_000_000},
				{TrackNumber: 3, DefaultDurNs: 500_000_000},
			},
			RawHeader: cmaftest.BuildMKVRawHeader(ebmlHdr, infoElem, tracksElem),
			Cues:      cues,
		},
	}

	r := bytes.NewReader(mkvBytes)
	idx, err := cmaftest.UnmarshalBuiltIndex(builtMKV)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(MKV): %v", err)
	}
	if idx.Container != "mkv" {
		t.Fatalf("Container = %q, want mkv", idx.Container)
	}
	if idx.OriginMS != 1000 {
		t.Fatalf("OriginMS = %d, want 1000", idx.OriginMS)
	}

	vCodec, err := cmaf.CodecString(*idx.VideoTrack)
	if err != nil || vCodec != "hvc1.1.6.L93.B0" {
		t.Fatalf("video CodecString = %q, err=%v", vCodec, err)
	}
	a0Codec, err := cmaf.CodecString(idx.AudioTracks[0].Config)
	if err != nil || a0Codec != "mp4a.40.2" {
		t.Fatalf("audio0 CodecString = %q, err=%v", a0Codec, err)
	}
	a1Codec, err := cmaf.CodecString(idx.AudioTracks[1].Config)
	if err != nil || a1Codec != "ac-3" {
		t.Fatalf("audio1 CodecString = %q, err=%v", a1Codec, err)
	}

	vInit, err := idx.BuildVideoInitSegment()
	if err != nil {
		t.Fatalf("BuildVideoInitSegment: %v", err)
	}
	vID, vHdlr, vTS, _ := inspectSingleTrackInit(t, vInit)
	if vID != 1 || vHdlr != "vide" || vTS != 1000 {
		t.Fatalf("video init mismatch: id=%d hdlr=%q ts=%d", vID, vHdlr, vTS)
	}
	a0Init, err := idx.BuildAudioInitSegment(0)
	if err != nil {
		t.Fatalf("BuildAudioInitSegment(0): %v", err)
	}
	a0ID, a0Hdlr, a0TS, a0Lang := inspectSingleTrackInit(t, a0Init)
	if a0ID != 1 || a0Hdlr != "soun" || a0TS != 48000 || a0Lang != "eng" {
		t.Fatalf("audio0 init mismatch: id=%d hdlr=%q ts=%d lang=%q", a0ID, a0Hdlr, a0TS, a0Lang)
	}
	a1Init, err := idx.BuildAudioInitSegment(1)
	if err != nil {
		t.Fatalf("BuildAudioInitSegment(1): %v", err)
	}
	a1ID, a1Hdlr, a1TS, a1Lang := inspectSingleTrackInit(t, a1Init)
	if a1ID != 1 || a1Hdlr != "soun" || a1TS != 48000 || a1Lang != "jpn" {
		t.Fatalf("audio1 init mismatch: id=%d hdlr=%q ts=%d lang=%q", a1ID, a1Hdlr, a1TS, a1Lang)
	}

	segs := idx.Segments(1000)
	if len(segs) != 2 {
		t.Fatalf("Segments len = %d, want 2", len(segs))
	}
	wantMS := []int64{1000, 2000}

	for i, segSpec := range segs {
		vSeg, err := idx.BuildVideoMediaSegment(r, uint32(i+1), segSpec)
		if err != nil {
			t.Fatalf("BuildVideoMediaSegment[%d]: %v", i, err)
		}
		a0Seg, err := idx.BuildAudioMediaSegment(r, 0, uint32(i+1), segSpec)
		if err != nil {
			t.Fatalf("BuildAudioMediaSegment(0)[%d]: %v", i, err)
		}
		a1Seg, err := idx.BuildAudioMediaSegment(r, 1, uint32(i+1), segSpec)
		if err != nil {
			t.Fatalf("BuildAudioMediaSegment(1)[%d]: %v", i, err)
		}

		_, vTrkID, vTFDT, vCnt := inspectSingleTrackMediaSeg(t, vSeg)
		_, a0TrkID, a0TFDT, a0Cnt := inspectSingleTrackMediaSeg(t, a0Seg)
		_, a1TrkID, a1TFDT, a1Cnt := inspectSingleTrackMediaSeg(t, a1Seg)

		if vTrkID != 1 || a0TrkID != 1 || a1TrkID != 1 {
			t.Fatalf("seg %d track_IDs = %d/%d/%d, want 1/1/1", i, vTrkID, a0TrkID, a1TrkID)
		}
		if vCnt != 2 || a0Cnt != 2 || a1Cnt != 2 {
			t.Fatalf("seg %d counts = %d/%d/%d, want 2/2/2", i, vCnt, a0Cnt, a1Cnt)
		}

		vMS := cmaf.RescaleInt64(int64(vTFDT), cmaf.MillisecondsPerSecond, int64(vTS))
		a0MS := cmaf.RescaleInt64(int64(a0TFDT), cmaf.MillisecondsPerSecond, int64(a0TS))
		a1MS := cmaf.RescaleInt64(int64(a1TFDT), cmaf.MillisecondsPerSecond, int64(a1TS))

		if vMS != wantMS[i] || a0MS != vMS || a1MS != vMS {
			t.Fatalf("seg %d MKV tfdt drift: v=%d a0=%d a1=%d want=%d", i, vMS, a0MS, a1MS, wantMS[i])
		}
	}
}

func TestSingleTrackInitHelpersAndValidation(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"eng", "eng"},
		{"en", "eng"},
		{"en-US", "eng"},
		{"ja-JP", "jpn"},
		{"zh-Hans", "zho"},
		{"", "und"},
		{"invalid-code", "und"},
	} {
		initBytes, err := cmaf.BuildAudioOnlyInitSegment(cmaf.TrackConfig{
			TrackID:     99,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			Language:    tc.in,
			CodecConfig: sampleAACASC(2, 3, 2),
		})
		if err != nil {
			t.Fatalf("BuildAudioOnlyInitSegment(%q): %v", tc.in, err)
		}
		id, hdlr, _, lang := inspectSingleTrackInit(t, initBytes)
		if id != 1 || hdlr != "soun" || lang != tc.want {
			t.Fatalf("BuildAudioOnlyInitSegment(%q): id=%d hdlr=%q lang=%q, want 1/soun/%q", tc.in, id, hdlr, lang, tc.want)
		}
	}

	if _, err := cmaf.BuildVideoOnlyInitSegment(cmaf.TrackConfig{Codec: cmaf.CodecAAC, Timescale: 48000}); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for audio codec in BuildVideoOnlyInitSegment, got %v", err)
	}
	if _, err := cmaf.BuildAudioOnlyInitSegment(cmaf.TrackConfig{Codec: cmaf.CodecH264, Timescale: 90000}); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for video codec in BuildAudioOnlyInitSegment, got %v", err)
	}
}
