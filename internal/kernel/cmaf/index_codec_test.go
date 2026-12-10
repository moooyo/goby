package cmaf

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"reflect"
	"testing"
)

func TestIndexCodecRoundTripMP4ComplexAndCompressed(t *testing.T) {
	hvcc := sampleHVCC(2, false, 0x60000000, 153, 0xB0, 4)
	aacASC := sampleAACASC(2, 3, 2) // 48kHz stereo AAC-LC
	dops := []byte{0, 2, 0x01, 0x38, 0x00, 0x00, 0xBB, 0x80, 0x00, 0x00, 0}

	// Build extra stsd child boxes for HDR10 + Dolby Vision.
	mdcvPayload := make([]byte, 24)
	for i := range mdcvPayload {
		mdcvPayload[i] = byte(i + 1)
	}
	clliPayload := []byte{0x03, 0xE8, 0x01, 0x90}
	dvcCPayload := []byte{0x01, 0x00, 0x10, 0x16, 0x00, 0x00, 0x00, 0x00}
	ew := newBoxWriter(128)
	b := ew.beginBox("mdcv")
	ew.raw(mdcvPayload)
	ew.endBox(b)
	b = ew.beginBox("clli")
	ew.raw(clliPayload)
	ew.endBox(b)
	b = ew.beginBox("dvcC")
	ew.raw(dvcCPayload)
	ew.endBox(b)

	// 2,500 video frames (> 2*MP4TimeCheckpointInterval and > 4 KiB Section 2 to trigger deflate).
	const videoSamplesCount = 2500
	videoSamples := make([][]byte, videoSamplesCount)
	var stss []uint32
	var ctts []mp4CTTSEntry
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
		ctts = append(ctts, mp4CTTSEntry{count: 1, offset: cts})
	}

	// 250 audio samples per audio track covering same 100s span (400ms each at 48kHz = 19200 ticks).
	const audioSamplesCount = 250
	a0Samples := make([][]byte, audioSamplesCount)
	a1Samples := make([][]byte, audioSamplesCount)
	for i := 0; i < audioSamplesCount; i++ {
		a0Samples[i] = []byte{0x21, byte(i), byte(i >> 4), 0xAA, 0xBB}
		a1Samples[i] = []byte{0xFC, byte(i), 0x33, 0x44}
	}

	// Build an edit list shifting video by +500 movie ticks (500ms).
	elstW := newBoxWriter(32)
	elstW.u8(0)
	elstW.zeros(3)
	elstW.u32(2)
	elstW.u32(500)
	elstW.i32(-1)
	elstW.i16(1)
	elstW.i16(0)
	elstW.u32(100000)
	elstW.i32(0)
	elstW.i16(1)
	elstW.i16(0)

	mp4Data := buildSyntheticMP4(1000, 100500, []synthMP4Track{
		{
			handler:     "vide",
			fourCC:      "dvh1",
			timescale:   25000,
			width:       3840,
			height:      2160,
			cfgBoxType:  "hvcC",
			cfgPayload:  hvcc,
			pasp:        [2]uint32{1, 1},
			colr:        &ColorInfo{ColourPrimaries: 9, TransferCharacteristics: 16, MatrixCoefficients: 9, FullRange: true},
			extraSTSD:   ew.bytes(),
			samples:     videoSamples,
			stts:        []mp4STTSEntry{{count: videoSamplesCount, delta: 1000}},
			ctts:        ctts,
			stss:        stss,
			elst:        elstW.bytes(),
			useCO64:     true,
			chunkStride: 5,
		},
		{
			handler:     "soun",
			fourCC:      "mp4a",
			timescale:   48000,
			channels:    2,
			sampleRate:  48000,
			cfgBoxType:  "esds",
			cfgPayload:  BuildESDSPayload(aacASC, 0, 0),
			samples:     a0Samples,
			stts:        []mp4STTSEntry{{count: audioSamplesCount, delta: 19200}},
			chunkStride: 4,
		},
		{
			handler:     "soun",
			fourCC:      "Opus",
			timescale:   48000,
			channels:    2,
			sampleRate:  48000,
			cfgBoxType:  "dOps",
			cfgPayload:  dops,
			samples:     a1Samples,
			stts:        []mp4STTSEntry{{count: audioSamplesCount, delta: 19200}},
			useCO64:     true,
			chunkStride: 3,
		},
	}, nil, nil, 0)

	r := bytes.NewReader(mp4Data)
	orig, err := IndexMultiAudio(r, int64(len(mp4Data)), 0, []int{1, 2})
	if err != nil {
		t.Fatalf("IndexMultiAudio(mp4): %v", err)
	}

	const mtimeNS int64 = 1735689600_123456789
	blob, err := MarshalMultiAudioIndex(orig, mtimeNS, IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(mp4): %v", err)
	}

	// Confirm Section 2 actually engaged raw deflate compression (> 4 KiB).
	sec2Codec := blob[indexHeaderSize+indexTOCEntrySize+2]
	if sec2Codec != indexCodecDeflate {
		t.Fatalf("expected Section 2 codec = deflate (%d), got %d", indexCodecDeflate, sec2Codec)
	}

	got, prebuilt, err := UnmarshalMultiAudioIndex(blob, int64(len(mp4Data)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(mp4): %v", err)
	}
	if prebuilt == nil {
		t.Fatal("expected non-nil PrebuiltInits")
	}
	if got.MemoryBytes() <= 0 || got.MemoryBytes() > MaxIndexMemoryBytes {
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

	// Verify reconstructed checkpoints match original deterministically.
	if !reflect.DeepEqual(got.mp4.video.sttsCheckpts, orig.mp4.video.sttsCheckpts) {
		t.Fatal("reconstructed video sttsCheckpts differ from original")
	}
	if !reflect.DeepEqual(got.mp4.video.cttsCheckpts, orig.mp4.video.cttsCheckpts) {
		t.Fatal("reconstructed video cttsCheckpts differ from original")
	}
	if !reflect.DeepEqual(got.mp4.video.stsc, orig.mp4.video.stsc) {
		t.Fatal("reconstructed video stsc differs from original")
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

	// Verify byte-identical ReadVideoSegment & ReadAudioSegment across start, middle (> checkpoint 1024), and end.
	origSegs := orig.Segments(4000)
	gotSegs := got.Segments(4000)
	if !reflect.DeepEqual(origSegs, gotSegs) {
		t.Fatalf("Segments() mismatch: got %d vs want %d", len(gotSegs), len(origSegs))
	}
	checkIndices := []int{0, len(origSegs) / 2, len(origSegs) - 1}
	for _, segIdx := range checkIndices {
		spec := origSegs[segIdx]
		origV, err := orig.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("orig.ReadVideoSegment[%d]: %v", segIdx, err)
		}
		gotV, err := got.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("got.ReadVideoSegment[%d]: %v", segIdx, err)
		}
		if !reflect.DeepEqual(origV, gotV) {
			t.Fatalf("ReadVideoSegment[%d] differs after round-trip", segIdx)
		}

		origVSeg, _ := orig.BuildVideoMediaSegment(r, uint32(segIdx+1), spec)
		gotVSeg, _ := got.BuildVideoMediaSegment(r, uint32(segIdx+1), spec)
		if !bytes.Equal(origVSeg, gotVSeg) {
			t.Fatalf("BuildVideoMediaSegment[%d] bytes differ", segIdx)
		}

		for aPos := range orig.AudioTracks {
			origA, err := orig.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("orig.ReadAudioSegment(%d)[%d]: %v", aPos, segIdx, err)
			}
			gotA, err := got.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("got.ReadAudioSegment(%d)[%d]: %v", aPos, segIdx, err)
			}
			if !reflect.DeepEqual(origA, gotA) {
				t.Fatalf("ReadAudioSegment(%d)[%d] differs after round-trip", aPos, segIdx)
			}
		}
	}

	// Verify UnmarshalMultiAudioSummary matches without decoding Section 2.
	summary, sumPrebuilt, err := UnmarshalMultiAudioSummary(blob, int64(len(mp4Data)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioSummary: %v", err)
	}
	if summary.Container != "mp4" || summary.DurationMS != orig.DurationMS || summary.OriginMS != orig.OriginMS ||
		summary.VideoTrackIdx != orig.VideoTrackIdx || summary.SourceFileSize != int64(len(mp4Data)) ||
		summary.SourceMtimeNS != mtimeNS || summary.Flags != IndexFlagPrebuiltInits {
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
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, MKVLacingNone, makeHEVCFrame(true, tag)))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 500, false, MKVLacingNone, makeHEVCFrame(false, tag+1)))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 0, true, MKVLacingNone, []byte{0x21, tag, 0x01}))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 500, true, MKVLacingNone, []byte{0x21, tag, 0x02}))...)
		f0 := append([]byte(nil), ac3Frame...)
		f0[len(f0)-1] = tag
		f1 := append([]byte(nil), ac3Frame...)
		f1[len(f1)-1] = tag + 1
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, 0, true, MKVLacingNone, f0))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, 500, true, MKVLacingNone, f1))...)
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
	mkvData := append(ebmlHdr, ebmlElem(mkvIDSegment, segBody)...)

	r := bytes.NewReader(mkvData)
	orig, err := IndexMultiAudio(r, int64(len(mkvData)), 0, []int{1, 2})
	if err != nil {
		t.Fatalf("IndexMultiAudio(mkv): %v", err)
	}

	blob, err := MarshalMultiAudioIndex(orig, 424242, IndexEncodeOptions{
		IncludePrebuiltInits: true,
		Flags:                IndexFlagScannedMKVCues,
	})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(mkv): %v", err)
	}

	got, prebuilt, err := UnmarshalMultiAudioIndex(blob, int64(len(mkvData)))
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

	segs := orig.Segments(1000)
	if !reflect.DeepEqual(segs, got.Segments(1000)) {
		t.Fatal("mkv Segments() mismatch")
	}
	for i, spec := range segs {
		origV, err := orig.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("orig.ReadVideoSegment[%d]: %v", i, err)
		}
		gotV, err := got.ReadVideoSegment(r, spec)
		if err != nil {
			t.Fatalf("got.ReadVideoSegment[%d]: %v", i, err)
		}
		if !reflect.DeepEqual(origV, gotV) {
			t.Fatalf("mkv ReadVideoSegment[%d] mismatch", i)
		}
		for aPos := range orig.AudioTracks {
			origA, err := orig.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("orig.ReadAudioSegment(%d)[%d]: %v", aPos, i, err)
			}
			gotA, err := got.ReadAudioSegment(r, aPos, spec)
			if err != nil {
				t.Fatalf("got.ReadAudioSegment(%d)[%d]: %v", aPos, i, err)
			}
			if !reflect.DeepEqual(origA, gotA) {
				t.Fatalf("mkv ReadAudioSegment(%d)[%d] mismatch", aPos, i)
			}
		}
	}

	summary, _, err := UnmarshalMultiAudioSummary(blob, int64(len(mkvData)))
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioSummary(mkv): %v", err)
	}
	if summary.Flags != (IndexFlagPrebuiltInits | IndexFlagScannedMKVCues) {
		t.Fatalf("summary.Flags = 0x%x, want 0x%x", summary.Flags, IndexFlagPrebuiltInits|IndexFlagScannedMKVCues)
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

	if _, _, err := UnmarshalMultiAudioSummary(mut, 0); err != nil {
		t.Fatalf("UnmarshalMultiAudioSummary should not decode Section 2, got err: %v", err)
	}
	if _, _, err := UnmarshalMultiAudioIndex(mut, 0); !errors.Is(err, ErrInvalidIndexBlob) {
		t.Fatalf("UnmarshalMultiAudioIndex should reject invalid Section 2, got err: %v", err)
	}
}

func TestIndexCodecValidationAndCorruption(t *testing.T) {
	blob := makeSmallValidMP4IndexBlob(t)
	origFileSize := int64(binary.LittleEndian.Uint64(blob[0x10:0x18]))

	t.Run("flipped magic byte", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[0] ^= 0x01
		if _, _, err := UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("flipped header byte covered by header CRC", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[0x20] ^= 0x04
		if _, _, err := UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("flipped TOC byte", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[indexHeaderSize+4] ^= 0x01
		if _, _, err := UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("flipped payload byte", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		b[len(b)-1] ^= 0x80
		if _, _, err := UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob, got %v", err)
		}
	})

	t.Run("truncated data", func(t *testing.T) {
		for _, cut := range []int{0, 10, indexHeaderSize - 1, indexHeaderSize + 8, len(blob) - 1} {
			if _, _, err := UnmarshalMultiAudioIndex(blob[:cut], origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
				t.Fatalf("cut=%d: expected ErrInvalidIndexBlob, got %v", cut, err)
			}
		}
	})

	t.Run("wrong expectedFileSize", func(t *testing.T) {
		if _, _, err := UnmarshalMultiAudioIndex(blob, origFileSize+1); !errors.Is(err, ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob on file size mismatch, got %v", err)
		}
	})

	t.Run("oversized decoded_len", func(t *testing.T) {
		b := append([]byte(nil), blob...)
		toc2 := indexHeaderSize + indexTOCEntrySize
		binary.LittleEndian.PutUint32(b[toc2+12:toc2+16], uint32(MaxIndexMemoryBytes+1))
		recomputeBlobCRCs(b)
		if _, _, err := UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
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

		if _, _, err := UnmarshalMultiAudioIndex(b, origFileSize); !errors.Is(err, ErrInvalidIndexBlob) {
			t.Fatalf("expected ErrInvalidIndexBlob for zip-bomb mismatch, got %v", err)
		}
	})
}

func makeSmallValidMP4IndexBlob(t *testing.T) []byte {
	t.Helper()
	avcc := sampleAVCC(4)
	aacASC := sampleAACASC(2, 3, 2)
	mp4Data := buildMultiAudioSyntheticMP4(1000, 2000, []synthMultiMP4Track{
		{
			language: "und",
			synthMP4Track: synthMP4Track{
				handler:    "vide",
				fourCC:     "avc1",
				timescale:  1000,
				width:      1280,
				height:     720,
				cfgBoxType: "avcC",
				cfgPayload: avcc,
				samples: [][]byte{
					append(binary.BigEndian.AppendUint32(nil, 4), 0x65, 0x01, 0x02, 0x03),
					append(binary.BigEndian.AppendUint32(nil, 4), 0x41, 0x04, 0x05, 0x06),
				},
				stts: []mp4STTSEntry{{count: 2, delta: 1000}},
				stss: []uint32{1},
			},
		},
		{
			language: "eng",
			synthMP4Track: synthMP4Track{
				handler:    "soun",
				fourCC:     "mp4a",
				timescale:  48000,
				channels:   2,
				sampleRate: 48000,
				cfgBoxType: "esds",
				cfgPayload: BuildESDSPayload(aacASC, 0, 0),
				samples:    [][]byte{{0x21, 0x01, 0x02}, {0x21, 0x03, 0x04}},
				stts:       []mp4STTSEntry{{count: 2, delta: 48000}},
			},
		},
	})
	idx, err := IndexMultiAudio(bytes.NewReader(mp4Data), int64(len(mp4Data)), 0, []int{1})
	if err != nil {
		t.Fatalf("IndexMultiAudio: %v", err)
	}
	blob, err := MarshalMultiAudioIndex(idx, 123456, IndexEncodeOptions{IncludePrebuiltInits: true})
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
