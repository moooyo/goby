package cmaf_test

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"reflect"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
)

func TestIndexCodecRoundTripMP4ComplexAndCompressed(t *testing.T) {
	hvcc := sampleHVCC(2, false, 0x60000000, 153, 0xB0, 4)
	aacASC := sampleAACASC(2, 3, 2) // 48kHz stereo AAC-LC
	dops := []byte{0, 2, 0x01, 0x38, 0x00, 0x00, 0xBB, 0x80, 0x00, 0x00, 0}

	mdcvPayload := make([]byte, 24)
	for i := range mdcvPayload {
		mdcvPayload[i] = byte(i + 1)
	}
	clliPayload := []byte{0x03, 0xE8, 0x01, 0x90}
	dvcCPayload := []byte{0x01, 0x00, 0x10, 0x16, 0x00, 0x00, 0x00, 0x00}

	// 2,500 video frames (> 2*MP4TimeCheckpointInterval and > 4 KiB Section 2 to trigger deflate).
	const videoSamplesCount = 2500
	videoSamples := make([][]byte, videoSamplesCount)
	var stss []uint32
	var ctts []cmaftest.MP4CTTSEntry
	for i := 0; i < videoSamplesCount; i++ {
		isSync := i%25 == 0
		if isSync {
			stss = append(stss, uint32(i+1))
		}
		nalType := byte(1 << 1)
		if isSync {
			nalType = byte(19 << 1)
		}
		// Vary sample sizes so delta sampleSizes exercises positive and negative deltas.
		payloadLen := 12 + (i%7)*3
		nal := make([]byte, payloadLen)
		nal[0] = nalType
		nal[1] = 0x01
		nal[2] = byte(i)
		nal[3] = byte(i >> 8)
		videoSamples[i] = append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)

		// Alternating B-frame CTS offsets (including negative offset for v1 ctts).
		var cts int32
		switch i % 4 {
		case 0:
			cts = 1000
		case 1:
			cts = 2000
		case 2:
			cts = -500
		case 3:
			cts = 0
		}
		ctts = append(ctts, cmaftest.MP4CTTSEntry{Count: 1, Offset: cts})
	}

	// 250 audio samples per audio track covering same 100s span (400ms each at 48kHz = 19200 ticks).
	const audioSamplesCount = 250
	a0Samples := make([][]byte, audioSamplesCount)
	a1Samples := make([][]byte, audioSamplesCount)
	for i := 0; i < audioSamplesCount; i++ {
		a0Samples[i] = []byte{0x21, byte(i), byte(i >> 4), 0xAA, 0xBB}
		a1Samples[i] = []byte{0xFC, byte(i), 0x33, 0x44}
	}

	mp4Data, orig := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  100500,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:           1,
				Codec:             cmaf.CodecHEVC,
				SampleEntryType:   "dvh1",
				Timescale:         25000,
				Width:             3840,
				Height:            2160,
				PixelAspect:       [2]uint32{1, 1},
				ColorInfo:         &cmaf.ColorInfo{ColourPrimaries: 9, TransferCharacteristics: 16, MatrixCoefficients: 9, FullRange: true},
				MasteringDisplay:  mdcvPayload,
				ContentLightLevel: clliPayload,
				DVConfigBoxType:   "dvcC",
				DVConfig:          dvcCPayload,
				CodecConfig:       hvcc,
				NALLengthSize:     4,
			},
			Samples:     videoSamples,
			STTS:        []cmaftest.MP4STTSEntry{{Count: videoSamplesCount, Delta: 1000}},
			CTTS:        ctts,
			STSS:        stss,
			EditShift:   12500, // +500ms edit list @ 25kHz
			UseCO64:     true,
			ChunkStride: 5,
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
					CodecConfig: aacASC,
				},
				Samples:     a0Samples,
				STTS:        []cmaftest.MP4STTSEntry{{Count: audioSamplesCount, Delta: 19200}},
				ChunkStride: 4,
			},
			{
				ContainerTrackIndex: 2,
				Config: cmaf.TrackConfig{
					TrackID:     3,
					Codec:       cmaf.CodecOpus,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					CodecConfig: dops,
				},
				Samples:     a1Samples,
				STTS:        []cmaftest.MP4STTSEntry{{Count: audioSamplesCount, Delta: 19200}},
				UseCO64:     true,
				ChunkStride: 3,
			},
		},
	})

	r := bytes.NewReader(mp4Data)

	const mtimeNS int64 = 1735689600_123456789
	blob, err := cmaftest.MarshalMultiAudioIndex(orig, mtimeNS, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(mp4): %v", err)
	}

	// Confirm Section 2 actually engaged raw deflate compression (> 4 KiB).
	sec2Codec := blob[indexHeaderSize+indexTOCEntrySize+2]
	if sec2Codec != indexCodecDeflate {
		t.Fatalf("expected Section 2 codec = deflate (%d), got %d", indexCodecDeflate, sec2Codec)
	}

	got, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(blob, int64(len(mp4Data)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(mp4): %v", err)
	}
	if prebuilt == nil {
		t.Fatal("expected non-nil PrebuiltInits")
	}
	if got.MemoryBytes() <= 0 || got.MemoryBytes() > cmaf.MaxIndexMemoryBytes {
		t.Fatalf("unexpected MemoryBytes = %d", got.MemoryBytes())
	}

	// Verify HDR10 + DV + ColorInfo + PixelAspect metadata preserved identically.
	if !reflect.DeepEqual(got.VideoTrack, orig.VideoTrack) {
		t.Fatalf("VideoTrack mismatch:\n got=%+v\nwant=%+v", got.VideoTrack, orig.VideoTrack)
	}
	if !reflect.DeepEqual(got.AudioTracks, orig.AudioTracks) {
		t.Fatalf("AudioTracks mismatch:\n got=%+v\nwant=%+v", got.AudioTracks, orig.AudioTracks)
	}
	if !reflect.DeepEqual(got.Keyframes, orig.Keyframes) {
		t.Fatalf("Keyframes mismatch (len got=%d want=%d)", len(got.Keyframes), len(orig.Keyframes))
	}
	if got.DurationMS != orig.DurationMS || got.OriginMS != orig.OriginMS || got.VideoTrackIdx != orig.VideoTrackIdx {
		t.Fatalf("header fields mismatch: got=(%d,%d,%d) want=(%d,%d,%d)",
			got.DurationMS, got.OriginMS, got.VideoTrackIdx, orig.DurationMS, orig.OriginMS, orig.VideoTrackIdx)
	}

	// Verify byte-identical BuildVideoInitSegment, BuildAudioInitSegment, and PrebuiltInits.
	origVInit, err := orig.BuildVideoInitSegment()
	if err != nil {
		t.Fatalf("orig.BuildVideoInitSegment: %v", err)
	}
	gotVInit, err := got.BuildVideoInitSegment()
	if err != nil {
		t.Fatalf("got.BuildVideoInitSegment: %v", err)
	}
	if !bytes.Equal(origVInit, gotVInit) || !bytes.Equal(origVInit, prebuilt.Video) {
		t.Fatal("video init.mp4 mismatch across orig / decoded / prebuilt")
	}
	for aPos := range orig.AudioTracks {
		origAInit, err := orig.BuildAudioInitSegment(aPos)
		if err != nil {
			t.Fatalf("orig.BuildAudioInitSegment(%d): %v", aPos, err)
		}
		gotAInit, err := got.BuildAudioInitSegment(aPos)
		if err != nil {
			t.Fatalf("got.BuildAudioInitSegment(%d): %v", aPos, err)
		}
		if !bytes.Equal(origAInit, gotAInit) || !bytes.Equal(origAInit, prebuilt.Audios[aPos]) {
			t.Fatalf("audio[%d] init.mp4 mismatch across orig / decoded / prebuilt", aPos)
		}
	}

	// Verify deterministic ReadVideoSegment & ReadAudioSegment across start, middle (> checkpoint 1024), and end.
	plainBlob, err := cmaftest.MarshalMultiAudioIndex(orig, mtimeNS, cmaftest.IndexEncodeOptions{})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(plain): %v", err)
	}
	got2, _, err := cmaf.UnmarshalMultiAudioIndex(plainBlob, int64(len(mp4Data)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(plain): %v", err)
	}
	gotSegs := got.Segments(4000)
	if len(gotSegs) < 3 {
		t.Fatalf("expected >= 3 segments, got %d", len(gotSegs))
	}
	if !reflect.DeepEqual(gotSegs, got2.Segments(4000)) {
		t.Fatalf("Segments() mismatch across plain/prebuilt blobs")
	}
	checkIndices := []int{0, len(gotSegs) / 2, len(gotSegs) - 1}
	for _, segIdx := range checkIndices {
		spec := gotSegs[segIdx]
		gotV, err := got.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("got.ReadVideoSegment[%d]: %v", segIdx, err)
		}
		got2V, err := got2.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("got2.ReadVideoSegment[%d]: %v", segIdx, err)
		}
		if !reflect.DeepEqual(gotV, got2V) {
			t.Fatalf("ReadVideoSegment[%d] differs across round-trips", segIdx)
		}
		if len(gotV.Samples) == 0 || !bytes.Equal(gotV.Samples[0].Data, videoSamples[spec.StartVideoSample]) {
			t.Fatalf("ReadVideoSegment[%d] first sample payload mismatch at sample %d", segIdx, spec.StartVideoSample)
		}
		wantBaseDTS := uint64(spec.StartVideoSample*1000 + 12500) // +500ms edit list @ 25kHz
		if gotV.BaseMediaDecodeTime != wantBaseDTS {
			t.Fatalf("ReadVideoSegment[%d] BaseMediaDecodeTime = %d, want %d", segIdx, gotV.BaseMediaDecodeTime, wantBaseDTS)
		}

		gotVSeg, err := got.BuildVideoMediaSegment(r, uint32(segIdx+1), spec)
		if err != nil {
			t.Fatalf("got.BuildVideoMediaSegment[%d]: %v", segIdx, err)
		}
		got2VSeg, err := got2.BuildVideoMediaSegment(r, uint32(segIdx+1), spec)
		if err != nil {
			t.Fatalf("got2.BuildVideoMediaSegment[%d]: %v", segIdx, err)
		}
		if !bytes.Equal(gotVSeg, got2VSeg) {
			t.Fatalf("BuildVideoMediaSegment[%d] bytes differ", segIdx)
		}

		for aPos := range orig.AudioTracks {
			gotA, err := got.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("got.ReadAudioSegment(%d)[%d]: %v", aPos, segIdx, err)
			}
			got2A, err := got2.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("got2.ReadAudioSegment(%d)[%d]: %v", aPos, segIdx, err)
			}
			if !reflect.DeepEqual(gotA, got2A) || len(gotA.Samples) == 0 {
				t.Fatalf("ReadAudioSegment(%d)[%d] differs or empty after round-trip", aPos, segIdx)
			}
		}
	}

	// Verify UnmarshalMultiAudioSummary matches without decoding Section 2.
	summary, sumPrebuilt, err := cmaf.UnmarshalMultiAudioSummary(blob, int64(len(mp4Data)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioSummary: %v", err)
	}
	if summary.Container != "mp4" || summary.DurationMS != orig.DurationMS || summary.OriginMS != orig.OriginMS ||
		summary.VideoTrackIdx != orig.VideoTrackIdx || summary.SourceFileSize != int64(len(mp4Data)) ||
		summary.SourceMtimeNS != mtimeNS || summary.Flags != cmaf.IndexFlagPrebuiltInits {
		t.Fatalf("unexpected summary header fields: %+v", summary)
	}
	if !reflect.DeepEqual(summary.VideoTrack, orig.VideoTrack) ||
		!reflect.DeepEqual(summary.AudioTracks, orig.AudioTracks) ||
		!reflect.DeepEqual(summary.Keyframes, orig.Keyframes) ||
		!reflect.DeepEqual(sumPrebuilt, prebuilt) {
		t.Fatal("UnmarshalMultiAudioSummary mismatch vs full unmarshal")
	}
}

func TestIndexCodecRoundTripMKVMultiAudio(t *testing.T) {
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	aacASC := sampleAACASC(2, 3, 2)
	ac3Frame := sampleAC3SyncFrame()

	makeHEVCFrame := func(isIDR bool, tag byte) []byte {
		nalType := byte(1 << 1)
		if isIDR {
			nalType = byte(19 << 1)
		}
		nal := []byte{nalType, 0x01, tag, 0x77}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	infoElem := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 3000.0)...,
	))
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
	ebmlHdr := ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
	segBody := bytes.Join([][]byte{infoElem, tracksElem, c0, c1, cuesElem}, nil)
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), uint64(len(segBody)))
	mkvData := bytes.Join([][]byte{ebmlHdr, segHdr, segBody}, nil)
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
	orig := &cmaftest.BuiltIndex{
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
			FileSize:       int64(len(mkvData)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvData)),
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

	r := bytes.NewReader(mkvData)

	blob, err := cmaftest.MarshalMultiAudioIndex(orig, 424242, cmaftest.IndexEncodeOptions{
		IncludePrebuiltInits: true,
		Flags:                cmaf.IndexFlagScannedMKVCues,
	})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(mkv): %v", err)
	}

	got, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(blob, int64(len(mkvData)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(mkv): %v", err)
	}
	if prebuilt == nil {
		t.Fatal("expected non-nil PrebuiltInits for mkv")
	}

	origVInit, _ := orig.BuildVideoInitSegment()
	gotVInit, _ := got.BuildVideoInitSegment()
	if !bytes.Equal(origVInit, gotVInit) || !bytes.Equal(origVInit, prebuilt.Video) {
		t.Fatal("mkv video init mismatch")
	}
	for aPos := range orig.AudioTracks {
		origAInit, _ := orig.BuildAudioInitSegment(aPos)
		gotAInit, _ := got.BuildAudioInitSegment(aPos)
		if !bytes.Equal(origAInit, gotAInit) || !bytes.Equal(origAInit, prebuilt.Audios[aPos]) {
			t.Fatalf("mkv audio[%d] init mismatch", aPos)
		}
	}

	segs := got.Segments(1000)
	if len(segs) != 2 {
		t.Fatalf("mkv Segments() len = %d, want 2", len(segs))
	}
	for i, spec := range segs {
		gotV, err := got.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("got.ReadVideoSegment[%d]: %v", i, err)
		}
		if len(gotV.Samples) != 2 {
			t.Fatalf("mkv ReadVideoSegment[%d] sample count = %d, want 2", i, len(gotV.Samples))
		}
		for aPos := range orig.AudioTracks {
			gotA, err := got.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("got.ReadAudioSegment(%d)[%d]: %v", aPos, i, err)
			}
			if len(gotA.Samples) != 2 {
				t.Fatalf("mkv ReadAudioSegment(%d)[%d] sample count = %d, want 2", aPos, i, len(gotA.Samples))
			}
		}
	}

	summary, _, err := cmaf.UnmarshalMultiAudioSummary(blob, int64(len(mkvData)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioSummary(mkv): %v", err)
	}
	if summary.Flags != (cmaf.IndexFlagPrebuiltInits | cmaf.IndexFlagScannedMKVCues) {
		t.Fatalf("summary.Flags = 0x%x, want 0x%x", summary.Flags, cmaf.IndexFlagPrebuiltInits|cmaf.IndexFlagScannedMKVCues)
	}
}

func TestUnmarshalSummaryDoesNotDecodeSection2(t *testing.T) {
	blob := makeSmallValidMP4IndexBlob(t)

	// Corrupt Section 2 payload while updating payload CRC32C and header CRC32C
	// so the envelope is valid, Section 1 is intact, and Section 2 is invalid deflate.
	mut := append([]byte(nil), blob...)
	toc2 := indexHeaderSize + indexTOCEntrySize
	mut[toc2+2] = indexCodecDeflate
	sec2Off := binary.LittleEndian.Uint32(mut[toc2+4 : toc2+8])
	sec2Len := binary.LittleEndian.Uint32(mut[toc2+8 : toc2+12])
	for i := uint32(0); i < sec2Len; i++ {
		mut[sec2Off+i] = 0xFF
	}
	recomputeBlobCRCs(mut)

	if _, _, err := cmaf.UnmarshalMultiAudioSummary(mut, 0); err != nil {
		t.Fatalf("UnmarshalMultiAudioSummary should not decode Section 2, got err: %v", err)
	}
	if _, _, err := cmaf.UnmarshalMultiAudioIndex(mut, 0); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
		t.Fatalf("UnmarshalMultiAudioIndex should reject invalid Section 2, got err: %v", err)
	}
}

func TestIndexCodecValidationAndCorruption(t *testing.T) {
	blob := makeSmallValidMP4IndexBlob(t)
	origFileSize := int64(binary.LittleEndian.Uint64(blob[0x10:0x18]))

	t.Run("flipped magic byte", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[0] ^= 0x01
		if _, _, err := cmaf.UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("flipped header byte covered by header CRC", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[0x20] ^= 0x04
		if _, _, err := cmaf.UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("flipped TOC byte", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[indexHeaderSize+4] ^= 0x01
		if _, _, err := cmaf.UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("flipped payload byte", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[len(b)-1] ^= 0x80
		if _, _, err := cmaf.UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("truncated data", func(t *testing.T) {
		for _, cut := range []int{0, 10, indexHeaderSize - 1, indexHeaderSize + 8, len(blob) - 1} {
			if _, _, err := cmaf.UnmarshalMultiAudioIndex(blob[:cut], origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
				t.Fatalf("cut=%d: expected ErrInvalidIndexBlob, got %v", cut, err)
			}
		}
	})

	t.Run("wrong expectedFileSize", func(t *testing.T) {
		if _, _, err := cmaf.UnmarshalMultiAudioIndex(blob, origFileSize+1); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob on file size mismatch, got %v", err)
		}
	})

	t.Run("oversized decoded_len", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		toc2 := indexHeaderSize + indexTOCEntrySize
		binary.LittleEndian.PutUint32(b[toc2+12:toc2+16], uint32(cmaf.MaxIndexMemoryBytes+1))
		recomputeBlobCRCs(b)
		if _, _, err := cmaf.UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob on oversized decoded_len, got %v", err)
		}
	})

	t.Run("zip bomb mismatch (expands beyond declared decoded_len)", func(t *testing.T) {
		// Compress 64 KiB of zeros (tiny deflate stream) but claim decoded_len = 16 bytes.
		var comp bytes.Buffer
		fw, err := flate.NewWriter(&comp, flate.BestCompression)
		if err != nil {
			t.Fatalf("flate.NewWriter: %v", err)
		}
		if _, err := fw.Write(make([]byte, 64<<10)); err != nil {
			t.Fatalf("flate write: %v", err)
		}
		if err := fw.Close(); err != nil {
			t.Fatalf("flate close: %v", err)
		}
		bomb := comp.Bytes()

		toc2 := indexHeaderSize + indexTOCEntrySize
		sec2Off := int(binary.LittleEndian.Uint32(blob[toc2+4 : toc2+8]))
		b := make([]byte, sec2Off+len(bomb))
		copy(b, blob[:sec2Off])
		copy(b[sec2Off:], bomb)
		b[toc2+2] = indexCodecDeflate
		binary.LittleEndian.PutUint32(b[toc2+8:toc2+12], uint32(len(bomb)))
		binary.LittleEndian.PutUint32(b[toc2+12:toc2+16], 16) // lie: real expansion is 64 KiB
		recomputeBlobCRCs(b)

		if _, _, err := cmaf.UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob for zip-bomb mismatch, got %v", err)
		}
	})
}

func makeSmallValidMP4IndexBlob(t *testing.T) []byte {
	t.Helper()
	avcc := sampleAVCC(4)
	aacASC := sampleAACASC(2, 3, 2)
	_, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  2000,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     1000,
				Language:      "und",
				Width:         1280,
				Height:        720,
				CodecConfig:   avcc,
				NALLengthSize: 4,
			},
			Samples: [][]byte{
				append(binary.BigEndian.AppendUint32(nil, 4), 0x65, 0x01, 0x02, 0x03),
				append(binary.BigEndian.AppendUint32(nil, 4), 0x41, 0x04, 0x05, 0x06),
			},
			STTS: []cmaftest.MP4STTSEntry{{Count: 2, Delta: 1000}},
			STSS: []uint32{1},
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
					CodecConfig: aacASC,
				},
				Samples: [][]byte{{0x21, 0x01, 0x02}, {0x21, 0x03, 0x04}},
				STTS:    []cmaftest.MP4STTSEntry{{Count: 2, Delta: 48000}},
			},
		},
	})
	blob, err := cmaftest.MarshalMultiAudioIndex(built, 123456, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex: %v", err)
	}
	return blob
}

func recomputeBlobCRCs(b []byte) {
	secCount := int(b[0x09])
	tocEnd := indexHeaderSize + secCount*indexTOCEntrySize
	payloadCRC := crc32.New(castagnoliTable)
	for i := 0; i < secCount; i++ {
		off := indexHeaderSize + i*indexTOCEntrySize
		secOff := binary.LittleEndian.Uint32(b[off+4 : off+8])
		secLen := binary.LittleEndian.Uint32(b[off+8 : off+12])
		_, _ = payloadCRC.Write(b[secOff : secOff+secLen])
	}
	binary.LittleEndian.PutUint64(b[0x38:0x40], uint64(payloadCRC.Sum32()))
	hdrCRC := crc32.New(castagnoliTable)
	_, _ = hdrCRC.Write(b[0x10:tocEnd])
	binary.LittleEndian.PutUint32(b[0x0C:0x10], hdrCRC.Sum32())
}
