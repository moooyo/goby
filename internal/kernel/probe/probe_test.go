package probe

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// --- Bit writer & synthetic container builders for pure in-memory tests ---

type testBitWriter struct {
	buf []byte
	bit int
}

func (w *testBitWriter) writeBits(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.bit%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		if (val>>i)&1 != 0 {
			w.buf[len(w.buf)-1] |= 1 << (7 - (w.bit % 8))
		}
		w.bit++
	}
}

func (w *testBitWriter) writeUE(val uint32) {
	code := val + 1
	bitsLen := 0
	for tmp := code; tmp > 0; tmp >>= 1 {
		bitsLen++
	}
	for i := 0; i < bitsLen-1; i++ {
		w.writeBits(0, 1)
	}
	w.writeBits(code, bitsLen)
}

func buildTestH264AVCC(width, height int, transfer uint32) []byte {
	var bw testBitWriter
	bw.writeBits(100, 8) // profile_idc = High
	bw.writeBits(0, 8)   // constraint flags
	bw.writeBits(40, 8)  // level_idc = 4.0
	bw.writeUE(0)        // seq_parameter_set_id
	bw.writeUE(1)        // chroma_format_idc = 1 (4:2:0)
	bw.writeUE(0)        // bit_depth_luma_minus8 = 0 (8-bit)
	bw.writeUE(0)        // bit_depth_chroma_minus8 = 0
	bw.writeBits(0, 1)   // qpprime_y_zero_transform_bypass_flag
	bw.writeBits(0, 1)   // seq_scaling_matrix_present_flag
	bw.writeUE(0)        // log2_max_frame_num_minus4
	bw.writeUE(0)        // pic_order_cnt_type = 0
	bw.writeUE(0)        // log2_max_pic_order_cnt_lsb_minus4
	bw.writeUE(4)        // max_num_ref_frames
	bw.writeBits(0, 1)   // gaps_in_frame_num_value_allowed_flag

	mbW := (width + 15) / 16
	mbH := (height + 15) / 16
	bw.writeUE(uint32(mbW - 1))
	bw.writeUE(uint32(mbH - 1))
	bw.writeBits(1, 1) // frame_mbs_only_flag = 1 (progressive)
	bw.writeBits(1, 1) // direct_8x8_inference_flag

	cropR := (mbW*16 - width) / 2
	cropB := (mbH*16 - height) / 2
	if cropR > 0 || cropB > 0 {
		bw.writeBits(1, 1) // frame_cropping_flag
		bw.writeUE(0)
		bw.writeUE(uint32(cropR))
		bw.writeUE(0)
		bw.writeUE(uint32(cropB))
	} else {
		bw.writeBits(0, 1)
	}

	bw.writeBits(1, 1) // vui_parameters_present_flag
	bw.writeBits(0, 1) // aspect_ratio_info_present_flag
	bw.writeBits(0, 1) // overscan_info_present_flag
	bw.writeBits(1, 1) // video_signal_type_present_flag
	bw.writeBits(5, 3) // video_format = unspecified
	bw.writeBits(0, 1) // video_full_range_flag = tv
	bw.writeBits(1, 1) // colour_description_present_flag
	bw.writeBits(1, 8) // colour_primaries = bt709
	bw.writeBits(transfer, 8)
	bw.writeBits(1, 8) // matrix_coefficients = bt709
	bw.writeBits(1, 1) // rbsp trailing stop bit

	spsNAL := append([]byte{0x67}, bw.buf...)
	avcc := []byte{1, 100, 0, 40, 0xFF, 0xE1}
	avcc = binary.BigEndian.AppendUint16(avcc, uint16(len(spsNAL)))
	avcc = append(avcc, spsNAL...)
	avcc = append(avcc, 0) // numPPS
	return avcc
}

func mp4BoxBytes(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func mp4FullBoxBytes(typ string, version byte, flags uint32, payload []byte) []byte {
	body := make([]byte, 4+len(payload))
	body[0] = version
	body[1] = byte(flags >> 16)
	body[2] = byte(flags >> 8)
	body[3] = byte(flags)
	copy(body[4:], payload)
	return mp4BoxBytes(typ, body)
}

func encodeLang16(lang string) uint16 {
	return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
}

func buildTestESDS(asc []byte) []byte {
	// FullBox header(4) + ES_Descr(0x03) -> DecConfig(0x04, obj=0x40) -> DecSpec(0x05, asc)
	decSpec := append([]byte{0x05, byte(len(asc))}, asc...)
	decCfgBody := append([]byte{0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, decSpec...)
	decCfg := append([]byte{0x04, byte(len(decCfgBody))}, decCfgBody...)
	esBody := append([]byte{0, 0, 0}, decCfg...)
	es := append([]byte{0x03, byte(len(esBody))}, esBody...)
	return append([]byte{0, 0, 0, 0}, es...)
}

func buildSyntheticMP4(majorBrand string, movieTS, movieDur uint32, avcc []byte, extraVideoChild []byte, extraTop []byte) []byte {
	ftypPayload := append([]byte(majorBrand), 0, 0, 0, 0)
	ftypPayload = append(ftypPayload, []byte(majorBrand)...)
	ftyp := mp4BoxBytes("ftyp", ftypPayload)

	// mvhd v0
	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], movieTS)
	binary.BigEndian.PutUint32(mvhdBody[12:16], movieDur)
	mvhd := mp4FullBoxBytes("mvhd", 0, 0, mvhdBody)

	makeTKHD := func(trackID uint32, w, h uint16, enabled bool) []byte {
		body := make([]byte, 80)
		binary.BigEndian.PutUint32(body[8:12], trackID)
		binary.BigEndian.PutUint32(body[16:20], movieDur)
		// Unity matrix at offset 36 (inside payload after version/flags -> offset 36+4=40 in tkhd)
		binary.BigEndian.PutUint32(body[36:40], 0x00010000)
		binary.BigEndian.PutUint32(body[52:56], 0x00010000)
		binary.BigEndian.PutUint32(body[68:72], 0x40000000)
		binary.BigEndian.PutUint32(body[72:76], uint32(w)<<16)
		binary.BigEndian.PutUint32(body[76:80], uint32(h)<<16)
		var flags uint32
		if enabled {
			flags = 3
		}
		return mp4FullBoxBytes("tkhd", 0, flags, body)
	}

	makeMDHD := func(ts, dur uint32, lang string) []byte {
		body := make([]byte, 20)
		binary.BigEndian.PutUint32(body[8:12], ts)
		binary.BigEndian.PutUint32(body[12:16], dur)
		binary.BigEndian.PutUint16(body[16:18], encodeLang16(lang))
		return mp4FullBoxBytes("mdhd", 0, 0, body)
	}

	makeHDLR := func(handler string) []byte {
		body := make([]byte, 21)
		copy(body[4:8], handler)
		return mp4FullBoxBytes("hdlr", 0, 0, body)
	}

	// Video trak
	vEntryBody := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntryBody[24:26], 1920)
	binary.BigEndian.PutUint16(vEntryBody[26:28], 1080)
	vEntryBody = append(vEntryBody, mp4BoxBytes("avcC", avcc)...)
	if len(extraVideoChild) > 0 {
		vEntryBody = append(vEntryBody, extraVideoChild...)
	}
	vSTSD := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes("avc1", vEntryBody)...))
	vTrak := mp4BoxBytes("trak", bytes.Join([][]byte{
		makeTKHD(1, 1920, 1080, true),
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			makeMDHD(90000, 900000, "und"),
			makeHDLR("vide"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", vSTSD)),
		}, nil)),
	}, nil))

	// Audio trak (AAC-LC 48kHz stereo, eng)
	asc := []byte{0x11, 0x90} // AOT=2 (LC), srIdx=3 (48kHz), ch=2
	aEntryBody := make([]byte, 28)
	binary.BigEndian.PutUint16(aEntryBody[16:18], 2)
	binary.BigEndian.PutUint16(aEntryBody[18:20], 16)
	binary.BigEndian.PutUint32(aEntryBody[24:28], 48000<<16)
	aEntryBody = append(aEntryBody, mp4BoxBytes("esds", buildTestESDS(asc))...)
	aSTSD := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes("mp4a", aEntryBody)...))
	aTrak := mp4BoxBytes("trak", bytes.Join([][]byte{
		makeTKHD(2, 0, 0, true),
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			makeMDHD(48000, 480000, "eng"),
			makeHDLR("soun"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", aSTSD)),
		}, nil)),
	}, nil))

	// Subtitle trak (tx3g / mov_text, jpn)
	sSTSD := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes("tx3g", make([]byte, 16))...))
	sTrak := mp4BoxBytes("trak", bytes.Join([][]byte{
		makeTKHD(3, 0, 0, false),
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			makeMDHD(1000, 10000, "jpn"),
			makeHDLR("sbtl"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", sSTSD)),
		}, nil)),
	}, nil))

	moov := mp4BoxBytes("moov", bytes.Join([][]byte{mvhd, vTrak, aTrak, sTrak}, nil))
	mdat := mp4BoxBytes("mdat", make([]byte, 1024))
	return bytes.Join([][]byte{ftyp, moov, mdat, extraTop}, nil)
}

func TestProbeMP4AndMOV(t *testing.T) {
	avcc := buildTestH264AVCC(1920, 1080, 1) // bt709 SDR
	mp4Bytes := buildSyntheticMP4("isom", 1000, 12_500, avcc, nil, nil)

	facts, ok := Probe(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)))
	if !ok {
		t.Fatal("Probe(MP4) returned ok=false")
	}
	if facts.Container != "mp4" || facts.ProbeSource != SourceNative {
		t.Fatalf("unexpected container/source: %q / %q", facts.Container, facts.ProbeSource)
	}
	if facts.DurationMS != 12_500 {
		t.Fatalf("DurationMS = %d, want 12500", facts.DurationMS)
	}
	if facts.BitrateBPS <= 0 {
		t.Fatalf("BitrateBPS = %d, want > 0", facts.BitrateBPS)
	}
	if len(facts.Streams) != 3 {
		t.Fatalf("Streams len = %d, want 3", len(facts.Streams))
	}

	v := facts.Streams[0]
	if v.Kind != KindVideo || v.Codec != "h264" || v.Profile != "High" ||
		v.BitDepth != 8 || v.Chroma != "4:2:0" || v.Width != 1920 || v.Height != 1080 ||
		v.ColorSpace != "bt709" || v.ColorTransfer != "bt709" || !v.IsDefault {
		t.Fatalf("unexpected video stream facts: %+v", v)
	}

	a := facts.Streams[1]
	if a.Kind != KindAudio || a.Codec != "aac" || a.Profile != "LC" ||
		a.Channels != 2 || a.ChannelLayout != "stereo" || a.SampleRate != 48000 ||
		a.Language != "eng" || !a.IsDefault {
		t.Fatalf("unexpected audio stream facts: %+v", a)
	}

	s := facts.Streams[2]
	if s.Kind != KindSubtitle || s.Codec != "mov_text" || s.Language != "jpn" || s.IsDefault {
		t.Fatalf("unexpected subtitle stream facts: %+v", s)
	}

	// QuickTime MOV major brand
	movBytes := buildSyntheticMP4("qt  ", 1000, 5_000, avcc, nil, nil)
	movFacts, ok := Probe(bytes.NewReader(movBytes), int64(len(movBytes)))
	if !ok || movFacts.Container != "mov" || movFacts.DurationMS != 5_000 {
		t.Fatalf("Probe(MOV) failed: ok=%v facts=%+v", ok, movFacts)
	}

	// Reject HDR PQ transfer (16) -> clean fallback.
	hdrAVCC := buildTestH264AVCC(1920, 1080, 16)
	hdrMP4 := buildSyntheticMP4("isom", 1000, 5_000, hdrAVCC, nil, nil)
	if _, ok := Probe(bytes.NewReader(hdrMP4), int64(len(hdrMP4))); ok {
		t.Fatal("expected HDR MP4 to return ok=false for ffprobe fallback")
	}

	// Reject Dolby Vision dvcC box -> clean fallback.
	dvMP4 := buildSyntheticMP4("isom", 1000, 5_000, avcc, mp4BoxBytes("dvcC", make([]byte, 24)), nil)
	if _, ok := Probe(bytes.NewReader(dvMP4), int64(len(dvMP4))); ok {
		t.Fatal("expected Dolby Vision MP4 to return ok=false")
	}

	// Reject fragmented MP4 (moof) -> clean fallback.
	fragMP4 := buildSyntheticMP4("isom", 1000, 5_000, avcc, nil, mp4BoxBytes("moof", make([]byte, 16)))
	if _, ok := Probe(bytes.NewReader(fragMP4), int64(len(fragMP4))); ok {
		t.Fatal("expected fragmented MP4 to return ok=false")
	}
}

// --- Synthetic MKV / WebM helpers ---

func testEBMLElem(id uint32, payload []byte) []byte {
	var out []byte
	switch {
	case id <= 0xFF:
		out = append(out, byte(id))
	case id <= 0xFFFF:
		out = binary.BigEndian.AppendUint16(out, uint16(id))
	case id <= 0xFFFFFF:
		out = append(out, byte(id>>16), byte(id>>8), byte(id))
	default:
		out = binary.BigEndian.AppendUint32(out, id)
	}
	v := uint64(len(payload))
	switch {
	case v < (1<<7)-1:
		out = append(out, byte(v)|0x80)
	case v < (1<<14)-1:
		out = append(out, byte(v>>8)|0x40, byte(v))
	default:
		out = append(out, byte(v>>16)|0x20, byte(v>>8), byte(v))
	}
	return append(out, payload...)
}

func testEBMLUint(id uint32, v uint64) []byte {
	if v == 0 {
		return testEBMLElem(id, []byte{0})
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 7 && buf[i] == 0 {
		i++
	}
	return testEBMLElem(id, buf[i:])
}

func testEBMLFloat64(id uint32, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	return testEBMLElem(id, buf[:])
}

func sampleHEVC8BitHVCC() []byte {
	b := make([]byte, 23)
	b[0] = 1
	b[1] = 1 // Main
	b[12] = 150
	b[16] = 0xFD // 4:2:0
	b[17] = 0xF8 // 8-bit luma
	b[18] = 0xF8 // 8-bit chroma
	b[21] = 0xFF
	b[22] = 0
	return b
}

func sampleAC3Frame() []byte {
	// 48kHz, 384kbps, bsid=8, acmod=7 (3/2), lfeon=1 -> 5.1(side)
	f := make([]byte, 32)
	f[0], f[1] = 0x0b, 0x77
	f[4] = 0x1c
	f[5] = 8 << 3
	f[6] = 0xe1
	return f
}

func TestProbeMKVAndWebM(t *testing.T) {
	infoEl := testEBMLElem(ebmlIDInfo, append(
		testEBMLUint(ebmlIDTimestampScale, 1_000_000),
		testEBMLFloat64(ebmlIDDuration, 90_250.0)...,
	))

	videoTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
		testEBMLUint(ebmlIDTrackNumber, 1),
		testEBMLUint(ebmlIDTrackType, 1),
		testEBMLElem(ebmlIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		testEBMLElem(ebmlIDCodecPrivate, sampleHEVC8BitHVCC()),
		testEBMLElem(ebmlIDVideo, bytes.Join([][]byte{
			testEBMLUint(ebmlIDPixelWidth, 3840),
			testEBMLUint(ebmlIDPixelHeight, 2160),
			testEBMLElem(ebmlIDColour, bytes.Join([][]byte{
				testEBMLUint(ebmlIDPrimaries, 1),
				testEBMLUint(ebmlIDTransferChars, 1),
				testEBMLUint(ebmlIDMatrixCoeffs, 1),
			}, nil)),
		}, nil)),
	}, nil))

	audioTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
		testEBMLUint(ebmlIDTrackNumber, 2),
		testEBMLUint(ebmlIDTrackType, 2),
		testEBMLElem(ebmlIDName, []byte("Surround 5.1")),
		testEBMLElem(ebmlIDLanguage, []byte("eng")),
		testEBMLElem(ebmlIDCodecID, []byte("A_AC3")),
		testEBMLElem(ebmlIDAudio, append(testEBMLFloat64(ebmlIDSamplingFreq, 48000), testEBMLUint(ebmlIDChannels, 6)...)),
	}, nil))

	subTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
		testEBMLUint(ebmlIDTrackNumber, 3),
		testEBMLUint(ebmlIDTrackType, 0x11),
		testEBMLUint(ebmlIDFlagDefault, 0),
		testEBMLUint(ebmlIDFlagForced, 1),
		testEBMLElem(ebmlIDName, []byte("Signs & Songs")),
		testEBMLElem(ebmlIDLanguage, []byte("jpn")),
		testEBMLElem(ebmlIDCodecID, []byte("S_TEXT/ASS")),
	}, nil))

	tracksEl := testEBMLElem(ebmlIDTracks, bytes.Join([][]byte{videoTrack, audioTrack, subTrack}, nil))

	// First cluster contains an AC-3 SimpleBlock on track 2.
	ac3Block := append([]byte{0x82, 0x00, 0x00, 0x80}, sampleAC3Frame()...)
	clusterEl := testEBMLElem(ebmlIDCluster, append(
		testEBMLUint(ebmlIDClusterTimestamp, 0),
		testEBMLElem(ebmlIDSimpleBlock, ac3Block)...,
	))

	mkvBytes := append(
		testEBMLElem(ebmlIDHeader, testEBMLElem(ebmlIDDocType, []byte("matroska"))),
		testEBMLElem(ebmlIDSegment, bytes.Join([][]byte{infoEl, tracksEl, clusterEl}, nil))...,
	)

	facts, ok := Probe(bytes.NewReader(mkvBytes), int64(len(mkvBytes)))
	if !ok {
		t.Fatal("Probe(MKV) returned ok=false")
	}
	if facts.Container != "mkv" || facts.DurationMS != 90_250 || facts.ProbeSource != SourceNative {
		t.Fatalf("unexpected MKV facts: %+v", facts)
	}
	if len(facts.Streams) != 3 {
		t.Fatalf("MKV Streams len = %d, want 3", len(facts.Streams))
	}
	v := facts.Streams[0]
	if v.Kind != KindVideo || v.Codec != "hevc" || v.Profile != "Main" || v.BitDepth != 8 || v.Chroma != "4:2:0" ||
		v.Width != 3840 || v.Height != 2160 || v.ColorSpace != "bt709" || v.ColorTransfer != "bt709" {
		t.Fatalf("unexpected MKV video stream: %+v", v)
	}
	a := facts.Streams[1]
	if a.Kind != KindAudio || a.Codec != "ac3" || a.SampleRate != 48000 || a.Channels != 6 ||
		a.ChannelLayout != "5.1(side)" || a.Language != "eng" || a.Title != "Surround 5.1" {
		t.Fatalf("unexpected MKV audio stream: %+v", a)
	}
	s := facts.Streams[2]
	if s.Kind != KindSubtitle || s.Codec != "ass" || s.IsDefault || !s.IsForced ||
		s.Language != "jpn" || s.Title != "Signs & Songs" {
		t.Fatalf("unexpected MKV subtitle stream: %+v", s)
	}

	// WebM with AV1 + Opus
	av1c := []byte{0x81, 0x04, 0x0C, 0x00}
	opusHead := make([]byte, 19)
	copy(opusHead[0:8], "OpusHead")
	opusHead[8] = 1
	opusHead[9] = 2
	binary.LittleEndian.PutUint16(opusHead[10:12], 312)
	binary.LittleEndian.PutUint32(opusHead[12:16], 48000)

	webmTracks := testEBMLElem(ebmlIDTracks, bytes.Join([][]byte{
		testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 1),
			testEBMLUint(ebmlIDTrackType, 1),
			testEBMLElem(ebmlIDCodecID, []byte("V_AV1")),
			testEBMLElem(ebmlIDCodecPrivate, av1c),
			testEBMLElem(ebmlIDVideo, append(testEBMLUint(ebmlIDPixelWidth, 1280), testEBMLUint(ebmlIDPixelHeight, 720)...)),
		}, nil)),
		testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 2),
			testEBMLUint(ebmlIDTrackType, 2),
			testEBMLElem(ebmlIDCodecID, []byte("A_OPUS")),
			testEBMLElem(ebmlIDCodecPrivate, opusHead),
			testEBMLElem(ebmlIDAudio, append(testEBMLFloat64(ebmlIDSamplingFreq, 48000), testEBMLUint(ebmlIDChannels, 2)...)),
		}, nil)),
	}, nil))
	webmBytes := append(
		testEBMLElem(ebmlIDHeader, testEBMLElem(ebmlIDDocType, []byte("webm"))),
		testEBMLElem(ebmlIDSegment, bytes.Join([][]byte{infoEl, webmTracks}, nil))...,
	)
	wf, ok := Probe(bytes.NewReader(webmBytes), int64(len(webmBytes)))
	if !ok || wf.Container != "webm" || len(wf.Streams) != 2 || wf.Streams[0].Codec != "av1" || wf.Streams[1].Codec != "opus" {
		t.Fatalf("Probe(WebM) unexpected: ok=%v facts=%+v", ok, wf)
	}

	// Reject MKV with Chapters element -> fallback to ffprobe.
	chapMKV := append(
		testEBMLElem(ebmlIDHeader, testEBMLElem(ebmlIDDocType, []byte("matroska"))),
		testEBMLElem(ebmlIDSegment, bytes.Join([][]byte{infoEl, tracksEl, testEBMLElem(ebmlIDChapters, []byte{0})}, nil))...,
	)
	if _, ok := Probe(bytes.NewReader(chapMKV), int64(len(chapMKV))); ok {
		t.Fatal("expected MKV with Chapters to return ok=false")
	}
}

func buildSyntheticFLAC(sampleRate, channels, bitDepth int, totalSamples uint64, extraBlockType byte) []byte {
	var out bytes.Buffer
	out.WriteString("fLaC")

	si := make([]byte, 34)
	binary.BigEndian.PutUint16(si[0:2], 4096)
	binary.BigEndian.PutUint16(si[2:4], 4096)
	packed := (uint64(sampleRate) << 44) |
		(uint64(channels-1) << 41) |
		(uint64(bitDepth-1) << 36) |
		(totalSamples & ((uint64(1) << 36) - 1))
	binary.BigEndian.PutUint64(si[10:18], packed)

	if extraBlockType == 0 {
		out.Write([]byte{0x80, 0, 0, 34})
		out.Write(si)
	} else {
		out.Write([]byte{0x00, 0, 0, 34})
		out.Write(si)
		out.Write([]byte{0x80 | extraBlockType, 0, 0, 4, 1, 2, 3, 4})
	}

	// Minimal valid FLAC audio frame sync header at frame 0.
	out.Write([]byte{0xff, 0xf8, 0x69, 0x00, 0x00, 0x00, 0xAA, 0xBB})
	return out.Bytes()
}

func TestProbeFLAC(t *testing.T) {
	// 48,000 Hz, 2ch, 24-bit, 480,000 samples = 10,000 ms
	flacBytes := buildSyntheticFLAC(48000, 2, 24, 480_000, 0)
	facts, ok := Probe(bytes.NewReader(flacBytes), int64(len(flacBytes)))
	if !ok {
		t.Fatal("Probe(FLAC) returned ok=false")
	}
	if facts.Container != "flac" || facts.DurationMS != 10_000 || facts.ProbeSource != SourceNative {
		t.Fatalf("unexpected FLAC facts: %+v", facts)
	}
	if len(facts.Streams) != 1 {
		t.Fatalf("FLAC streams len = %d, want 1", len(facts.Streams))
	}
	st := facts.Streams[0]
	if st.Kind != KindAudio || st.Codec != "flac" || st.SampleRate != 48000 ||
		st.Channels != 2 || st.ChannelLayout != "stereo" || st.BitDepth != 24 {
		t.Fatalf("unexpected FLAC stream: %+v", st)
	}

	// PICTURE block (type 6) must fall back to ffprobe.
	picFLAC := buildSyntheticFLAC(48000, 2, 16, 48_000, 6)
	if _, ok := Probe(bytes.NewReader(picFLAC), int64(len(picFLAC))); ok {
		t.Fatal("expected FLAC with PICTURE block to return ok=false")
	}
}

func buildOggPage(flags byte, granule uint64, serial, seq uint32, packets ...[]byte) []byte {
	var segs []byte
	var body []byte
	for _, pkt := range packets {
		rem := len(pkt)
		for rem >= 255 {
			segs = append(segs, 255)
			rem -= 255
		}
		segs = append(segs, byte(rem))
		body = append(body, pkt...)
	}
	page := make([]byte, 27+len(segs)+len(body))
	copy(page[0:4], "OggS")
	page[4] = 0
	page[5] = flags
	binary.LittleEndian.PutUint64(page[6:14], granule)
	binary.LittleEndian.PutUint32(page[14:18], serial)
	binary.LittleEndian.PutUint32(page[18:22], seq)
	page[26] = byte(len(segs))
	copy(page[27:], segs)
	copy(page[27+len(segs):], body)

	var crc uint32
	for _, b := range page {
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)^b]
	}
	binary.LittleEndian.PutUint32(page[22:26], crc)
	return page
}

func buildVorbisCommentBlock(vendor string, entries []string) []byte {
	var b bytes.Buffer
	b.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(vendor))))
	b.WriteString(vendor)
	b.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(entries))))
	for _, e := range entries {
		b.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(e))))
		b.WriteString(e)
	}
	return b.Bytes()
}

func TestProbeOggOpusAndVorbis(t *testing.T) {
	// --- Ogg Opus ---
	opusHead := make([]byte, 19)
	copy(opusHead[0:8], "OpusHead")
	opusHead[8] = 1
	opusHead[9] = 2
	binary.LittleEndian.PutUint16(opusHead[10:12], 312) // pre-skip
	binary.LittleEndian.PutUint32(opusHead[12:16], 48000)

	opusTags := append([]byte("OpusTags"), buildVorbisCommentBlock("goby-test", []string{"TITLE=Neon", "LANGUAGE=eng"})...)
	// Single 20ms Opus packet (960 samples @ 48kHz): TOC=0x98 (CELT 20ms, 1 frame)
	opusAudioPkt := []byte{0x98, 0x01, 0x02, 0x03}

	var opusFile bytes.Buffer
	opusFile.Write(buildOggPage(0x02, 0, 0x12345678, 0, opusHead))
	opusFile.Write(buildOggPage(0x00, 0, 0x12345678, 1, opusTags))
	opusFile.Write(buildOggPage(0x00, 960, 0x12345678, 2, opusAudioPkt))
	// Final EOS page at granule = 48000*5 + 312 -> exact 5,000 ms after subtracting preSkip
	opusFile.Write(buildOggPage(0x04, 48000*5+312, 0x12345678, 3, opusAudioPkt))

	opusFacts, ok := Probe(bytes.NewReader(opusFile.Bytes()), int64(opusFile.Len()))
	if !ok {
		t.Fatal("Probe(Ogg Opus) returned ok=false")
	}
	if opusFacts.Container != "ogg" || opusFacts.DurationMS != 5_000 || len(opusFacts.Streams) != 1 {
		t.Fatalf("unexpected Ogg Opus facts: %+v", opusFacts)
	}
	os := opusFacts.Streams[0]
	if os.Kind != KindAudio || os.Codec != "opus" || os.Channels != 2 || os.ChannelLayout != "stereo" ||
		os.SampleRate != 48000 || os.Title != "Neon" || os.Language != "eng" {
		t.Fatalf("unexpected Ogg Opus stream: %+v", os)
	}

	// --- Ogg Vorbis ---
	vorbisIdent := make([]byte, 30)
	vorbisIdent[0] = 1
	copy(vorbisIdent[1:7], "vorbis")
	vorbisIdent[11] = 2 // stereo
	binary.LittleEndian.PutUint32(vorbisIdent[12:16], 44100)
	vorbisIdent[28] = 0xB8 // blocksize0=8, blocksize1=11
	vorbisIdent[29] = 1

	vorbisComment := append([]byte{3}, []byte("vorbis")...)
	vorbisComment = append(vorbisComment, buildVorbisCommentBlock("goby-test", []string{"TITLE=Vorbis Track"})...)
	vorbisComment = append(vorbisComment, 1) // framing bit
	vorbisSetup := append([]byte{5}, []byte("vorbissetupdata")...)

	var vorbisFile bytes.Buffer
	vorbisFile.Write(buildOggPage(0x02, 0, 0xCAFEBABE, 0, vorbisIdent))
	vorbisFile.Write(buildOggPage(0x00, 0, 0xCAFEBABE, 1, vorbisComment, vorbisSetup))
	// Final EOS page at 44100 * 8 = 8,000 ms
	vorbisFile.Write(buildOggPage(0x04, 44100*8, 0xCAFEBABE, 2, []byte{0x00, 0x11, 0x22}))

	vorbisFacts, ok := Probe(bytes.NewReader(vorbisFile.Bytes()), int64(vorbisFile.Len()))
	if !ok {
		t.Fatal("Probe(Ogg Vorbis) returned ok=false")
	}
	if vorbisFacts.Container != "ogg" || vorbisFacts.DurationMS != 8_000 || len(vorbisFacts.Streams) != 1 {
		t.Fatalf("unexpected Ogg Vorbis facts: %+v", vorbisFacts)
	}
	vs := vorbisFacts.Streams[0]
	if vs.Kind != KindAudio || vs.Codec != "vorbis" || vs.SampleRate != 44100 ||
		vs.Channels != 2 || vs.ChannelLayout != "stereo" || vs.Title != "Vorbis Track" {
		t.Fatalf("unexpected Ogg Vorbis stream: %+v", vs)
	}

	// Corrupted Ogg CRC must return ok=false.
	corrupt := append([]byte(nil), opusFile.Bytes()...)
	corrupt[len(corrupt)-1] ^= 0xFF
	if _, ok := Probe(bytes.NewReader(corrupt), int64(len(corrupt))); ok {
		t.Fatal("expected corrupted Ogg CRC to return ok=false")
	}
}

func TestProbeFallbackOnUnknownAndInvalidInputs(t *testing.T) {
	cases := []struct {
		name string
		data []byte
	}{
		{"nil_empty", nil},
		{"too_small", []byte("ftypisom")},
		{"random_bytes", bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 16)},
		{"avi_riff", append([]byte("RIFF\x00\x01\x00\x00AVI "), make([]byte, 64)...)},
		{"mpegts_sync", bytes.Repeat([]byte{0x47, 0x40, 0x00, 0x10}, 64)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			facts, ok := Probe(bytes.NewReader(tc.data), int64(len(tc.data)))
			if ok || facts.Container != "" || facts.ProbeSource != "" {
				t.Fatalf("expected (AssetFacts{}, false) for %s, got ok=%v facts=%+v", tc.name, ok, facts)
			}
		})
	}
	if _, ok := Probe(nil, 1024); ok {
		t.Fatal("expected ok=false for nil reader")
	}
}

func TestProbeInterlacedMP4AndMKV(t *testing.T) {
	avcc := buildTestH264AVCC(1920, 1080, 1)

	t.Run("MP4 fiel field_count=2 marks Interlaced=true", func(t *testing.T) {
		mp4Bytes := buildSyntheticMP4("isom", 1000, 5_000, avcc, mp4BoxBytes("fiel", []byte{2, 9}), nil)
		facts, ok := Probe(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)))
		if !ok {
			t.Fatal("Probe(interlaced MP4) returned ok=false")
		}
		if !facts.Streams[0].Interlaced {
			t.Fatalf("expected video stream Interlaced=true, got %+v", facts.Streams[0])
		}
		if facts.Streams[1].Interlaced {
			t.Fatalf("expected audio stream Interlaced=false, got %+v", facts.Streams[1])
		}
	})

	t.Run("MP4 fiel field_count=1 marks Interlaced=false", func(t *testing.T) {
		mp4Bytes := buildSyntheticMP4("isom", 1000, 5_000, avcc, mp4BoxBytes("fiel", []byte{1, 0}), nil)
		facts, ok := Probe(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)))
		if !ok {
			t.Fatal("Probe(progressive MP4) returned ok=false")
		}
		if facts.Streams[0].Interlaced {
			t.Fatalf("expected video stream Interlaced=false, got %+v", facts.Streams[0])
		}
	})

	t.Run("MP4 fiel invalid field_count falls back", func(t *testing.T) {
		mp4Bytes := buildSyntheticMP4("isom", 1000, 5_000, avcc, mp4BoxBytes("fiel", []byte{0, 0}), nil)
		if _, ok := Probe(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes))); ok {
			t.Fatal("expected invalid fiel box to return ok=false")
		}
	})

	buildMKVWithFlagInterlaced := func(flag uint64) []byte {
		infoEl := testEBMLElem(ebmlIDInfo, append(
			testEBMLUint(ebmlIDTimestampScale, 1_000_000),
			testEBMLFloat64(ebmlIDDuration, 10_000.0)...,
		))
		videoTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 1),
			testEBMLUint(ebmlIDTrackType, 1),
			testEBMLElem(ebmlIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
			testEBMLElem(ebmlIDCodecPrivate, sampleHEVC8BitHVCC()),
			testEBMLElem(ebmlIDVideo, bytes.Join([][]byte{
				testEBMLUint(ebmlIDFlagInterlaced, flag),
				testEBMLUint(ebmlIDPixelWidth, 1920),
				testEBMLUint(ebmlIDPixelHeight, 1080),
			}, nil)),
		}, nil))
		tracksEl := testEBMLElem(ebmlIDTracks, videoTrack)
		return append(
			testEBMLElem(ebmlIDHeader, testEBMLElem(ebmlIDDocType, []byte("matroska"))),
			testEBMLElem(ebmlIDSegment, bytes.Join([][]byte{infoEl, tracksEl}, nil))...,
		)
	}

	t.Run("MKV FlagInterlaced=1 marks Interlaced=true", func(t *testing.T) {
		mkvBytes := buildMKVWithFlagInterlaced(1)
		facts, ok := Probe(bytes.NewReader(mkvBytes), int64(len(mkvBytes)))
		if !ok {
			t.Fatal("Probe(interlaced MKV) returned ok=false")
		}
		if len(facts.Streams) != 1 || !facts.Streams[0].Interlaced {
			t.Fatalf("expected MKV video Interlaced=true, got %+v", facts.Streams)
		}
	})

	t.Run("MKV FlagInterlaced=2 marks Interlaced=false", func(t *testing.T) {
		mkvBytes := buildMKVWithFlagInterlaced(2)
		facts, ok := Probe(bytes.NewReader(mkvBytes), int64(len(mkvBytes)))
		if !ok {
			t.Fatal("Probe(progressive MKV) returned ok=false")
		}
		if len(facts.Streams) != 1 || facts.Streams[0].Interlaced {
			t.Fatalf("expected MKV video Interlaced=false, got %+v", facts.Streams)
		}
	})
}
