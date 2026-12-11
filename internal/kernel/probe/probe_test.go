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

	// HDR PQ transfer (16) probes natively as smpte2084.
	hdrAVCC := buildTestH264AVCC(1920, 1080, 16)
	hdrMP4 := buildSyntheticMP4("isom", 1000, 5_000, hdrAVCC, nil, nil)
	hdrFacts, ok := Probe(bytes.NewReader(hdrMP4), int64(len(hdrMP4)))
	if !ok || len(hdrFacts.Streams) == 0 || hdrFacts.Streams[0].ColorTransfer != "smpte2084" {
		t.Fatalf("expected HDR MP4 to probe natively as smpte2084, got ok=%v facts=%+v", ok, hdrFacts)
	}

	// Dolby Vision dvcC box (profile 8) probes natively with DVProfile=8.
	dvcC := make([]byte, 24)
	dvcC[0] = 1
	dvcC[1] = 0
	dvcC[2] = 8 << 1 // dv_profile = 8
	dvMP4 := buildSyntheticMP4("isom", 1000, 5_000, avcc, mp4BoxBytes("dvcC", dvcC), nil)
	dvFacts, ok := Probe(bytes.NewReader(dvMP4), int64(len(dvMP4)))
	if !ok || len(dvFacts.Streams) == 0 || dvFacts.Streams[0].DVProfile != 8 {
		t.Fatalf("expected Dolby Vision MP4 to probe natively with DVProfile=8, got ok=%v facts=%+v", ok, dvFacts)
	}

	// Fragmented MP4 with moof probes natively.
	fragMP4 := buildSyntheticMP4("isom", 1000, 5_000, avcc, nil, mp4BoxBytes("moof", make([]byte, 16)))
	fragFacts, ok := Probe(bytes.NewReader(fragMP4), int64(len(fragMP4)))
	if !ok || fragFacts.DurationMS != 5_000 {
		t.Fatalf("expected fragmented MP4 to probe natively, got ok=%v facts=%+v", ok, fragFacts)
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

func TestProbeMP4NeroCHPLChaptersAndTrefFilter(t *testing.T) {
	avcc := buildTestH264AVCC(1920, 1080, 1)
	ftypPayload := append([]byte("isom"), 0, 0, 0, 0)
	ftypPayload = append(ftypPayload, []byte("isom")...)
	ftyp := mp4BoxBytes("ftyp", ftypPayload)

	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], 1000)
	binary.BigEndian.PutUint32(mvhdBody[12:16], 10_000)
	mvhd := mp4FullBoxBytes("mvhd", 0, 0, mvhdBody)

	makeTKHD := func(trackID uint32, w, h uint16, enabled bool) []byte {
		body := make([]byte, 80)
		binary.BigEndian.PutUint32(body[8:12], trackID)
		binary.BigEndian.PutUint32(body[16:20], 10_000)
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

	// Video track with tref/chap pointing at shadow chapter track ID 2.
	vEntryBody := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntryBody[24:26], 1920)
	binary.BigEndian.PutUint16(vEntryBody[26:28], 1080)
	vEntryBody = append(vEntryBody, mp4BoxBytes("avcC", avcc)...)
	vSTSD := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes("avc1", vEntryBody)...))
	tref := mp4BoxBytes("tref", mp4BoxBytes("chap", binary.BigEndian.AppendUint32(nil, 2)))
	vTrak := mp4BoxBytes("trak", bytes.Join([][]byte{
		makeTKHD(1, 1920, 1080, true),
		tref,
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			makeMDHD(90000, 900000, "und"),
			makeHDLR("vide"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", vSTSD)),
		}, nil)),
	}, nil))

	// QuickTime shadow chapter track (hdlr="sbtl", stsd fourCC="text", trackID=2).
	chapSTSD := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes("text", make([]byte, 16))...))
	chapTrak := mp4BoxBytes("trak", bytes.Join([][]byte{
		makeTKHD(2, 0, 0, false),
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			makeMDHD(1000, 10000, "eng"),
			makeHDLR("sbtl"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", chapSTSD)),
		}, nil)),
	}, nil))

	// Nero chpl v1 box inside udta: 2 chapters at 0ms ("Intro") and 5000ms ("Main").
	var chplBody bytes.Buffer
	chplBody.Write([]byte{0, 0, 0, 0}) // reserved (v1)
	chplBody.WriteByte(2)              // count = 2
	// Chapter 1: start = 0 * 100ns
	chplBody.Write(binary.BigEndian.AppendUint64(nil, 0))
	chplBody.WriteByte(byte(len("Intro")))
	chplBody.WriteString("Intro")
	// Chapter 2: start = 5000ms = 50_000_000 * 100ns
	chplBody.Write(binary.BigEndian.AppendUint64(nil, 50_000_000))
	chplBody.WriteByte(byte(len("Main")))
	chplBody.WriteString("Main")
	udta := mp4BoxBytes("udta", mp4FullBoxBytes("chpl", 1, 0, chplBody.Bytes()))

	moov := mp4BoxBytes("moov", bytes.Join([][]byte{mvhd, vTrak, chapTrak, udta}, nil))
	mdat := mp4BoxBytes("mdat", make([]byte, 512))
	data := bytes.Join([][]byte{ftyp, moov, mdat}, nil)

	facts, ok := Probe(bytes.NewReader(data), int64(len(data)))
	if !ok {
		t.Fatal("Probe(MP4 with Nero chpl + tref/chap) returned ok=false")
	}
	if len(facts.Streams) != 1 || facts.Streams[0].Kind != KindVideo {
		t.Fatalf("expected shadow chapter text track to be filtered out, got streams=%+v", facts.Streams)
	}
	if len(facts.Chapters) != 2 {
		t.Fatalf("expected 2 chapters, got %+v", facts.Chapters)
	}
	if facts.Chapters[0].Title != "Intro" || facts.Chapters[0].StartMS != 0 || facts.Chapters[0].EndMS != 5000 {
		t.Fatalf("unexpected chapter[0]: %+v", facts.Chapters[0])
	}
	if facts.Chapters[1].Title != "Main" || facts.Chapters[1].StartMS != 5000 || facts.Chapters[1].EndMS != 10000 {
		t.Fatalf("unexpected chapter[1]: %+v", facts.Chapters[1])
	}

	// Standalone QuickTime text track NOT referenced by tref/chap must fall back.
	moovNoTref := mp4BoxBytes("moov", bytes.Join([][]byte{
		mvhd,
		mp4BoxBytes("trak", bytes.Join([][]byte{
			makeTKHD(1, 1920, 1080, true),
			mp4BoxBytes("mdia", bytes.Join([][]byte{
				makeMDHD(90000, 900000, "und"),
				makeHDLR("vide"),
				mp4BoxBytes("minf", mp4BoxBytes("stbl", vSTSD)),
			}, nil)),
		}, nil)),
		chapTrak,
	}, nil))
	dataNoTref := bytes.Join([][]byte{ftyp, moovNoTref, mdat}, nil)
	if _, ok := Probe(bytes.NewReader(dataNoTref), int64(len(dataNoTref))); ok {
		t.Fatal("expected unreferenced QuickTime text track to fall back to ffprobe")
	}
}

func buildTestHVCC(profileIDC byte, chromaFormat byte, bitDepth int) []byte {
	b := make([]byte, 23)
	b[0] = 1
	b[1] = profileIDC & 0x1f
	b[12] = 153 // level 5.1
	b[16] = 0xFC | (chromaFormat & 0x03)
	b[17] = 0xF8 | byte((bitDepth-8)&0x07)
	b[18] = 0xF8 | byte((bitDepth-8)&0x07)
	b[21] = 0xFF
	b[22] = 0
	return b
}

func buildTestDVConfig(profile int) []byte {
	b := make([]byte, 24)
	b[0] = 1 // dv_version_major
	b[1] = 0 // dv_version_minor
	b[2] = byte((profile & 0x7f) << 1)
	b[3] = 0x05 // rpu_present + bl_present
	return b
}

func buildTestColrNCLX(primaries, transfer, matrix uint16) []byte {
	p := make([]byte, 11)
	copy(p[0:4], "nclx")
	binary.BigEndian.PutUint16(p[4:6], primaries)
	binary.BigEndian.PutUint16(p[6:8], transfer)
	binary.BigEndian.PutUint16(p[8:10], matrix)
	p[10] = 0 // limited range
	return mp4BoxBytes("colr", p)
}

func buildTestAV1C10BitHDR(seqProfile byte, subX, subY byte, prim, trc, mat uint32) []byte {
	// Build Sequence Header OBU (type 1, has_size=1) with reduced_still_picture_header=1.
	var bw testBitWriter
	bw.writeBits(uint32(seqProfile), 3) // seq_profile
	bw.writeBits(1, 1)                  // still_picture
	bw.writeBits(1, 1)                  // reduced_still_picture_header
	bw.writeBits(12, 5)                 // seq_level_idx[0]
	bw.writeBits(11, 4)                 // frame_width_bits_minus_1 (12 bits)
	bw.writeBits(11, 4)                 // frame_height_bits_minus_1 (12 bits)
	bw.writeBits(3839, 12)              // max_frame_width_minus_1 = 3839
	bw.writeBits(2159, 12)              // max_frame_height_minus_1 = 2159
	bw.writeBits(0, 3)                  // use_128x128_superblock + filter_intra + intra_edge_filter
	bw.writeBits(0, 3)                  // enable_cdef + enable_restoration + film_grain_params_present (wait: 3 skipped bits)
	bw.writeBits(1, 1)                  // high_bitdepth = 1 (10-bit)
	if seqProfile == 2 {
		bw.writeBits(0, 1) // twelve_bit = 0 -> 10-bit
	}
	if seqProfile != 1 {
		bw.writeBits(0, 1) // mono_chrome = 0
	}
	bw.writeBits(1, 1) // color_description_present_flag
	bw.writeBits(prim, 8)
	bw.writeBits(trc, 8)
	bw.writeBits(mat, 8)
	bw.writeBits(0, 1) // color_range

	obuPayload := bw.buf
	obu := []byte{
		(1 << 3) | 0x02, // obu_type=1 (Sequence Header), has_size=1
		byte(len(obuPayload)),
	}
	obu = append(obu, obuPayload...)

	flags := byte(0x40) | ((subX & 1) << 3) | ((subY & 1) << 2) // high_bitdepth=1
	av1c := []byte{0x81, (seqProfile << 5) | 12, flags, 0x00}
	return append(av1c, obu...)
}

func buildTestVPCC(profile byte, bitDepth byte, chromaSub byte, prim, trc, mat byte) []byte {
	p := make([]byte, 12)
	p[0] = 1 // version 1
	p[4] = profile
	p[5] = 51 // level 5.1
	p[6] = (bitDepth << 4) | ((chromaSub & 0x07) << 1)
	p[7] = prim
	p[8] = trc
	p[9] = mat
	return p
}

func buildCustomVideoMP4(fourCC string, width, height uint16, movieTS, movieDur uint32, videoChildren []byte, extraMoovBoxes [][]byte, extraTopBoxes [][]byte) []byte {
	ftyp := mp4BoxBytes("ftyp", []byte("isom\x00\x00\x00\x00isommp41"))

	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], movieTS)
	binary.BigEndian.PutUint32(mvhdBody[12:16], movieDur)
	mvhd := mp4FullBoxBytes("mvhd", 0, 0, mvhdBody)

	tkhdBody := make([]byte, 80)
	binary.BigEndian.PutUint32(tkhdBody[8:12], 1) // track_ID = 1
	binary.BigEndian.PutUint32(tkhdBody[16:20], movieDur)
	binary.BigEndian.PutUint32(tkhdBody[36:40], 0x00010000)
	binary.BigEndian.PutUint32(tkhdBody[52:56], 0x00010000)
	binary.BigEndian.PutUint32(tkhdBody[68:72], 0x40000000)
	binary.BigEndian.PutUint32(tkhdBody[72:76], uint32(width)<<16)
	binary.BigEndian.PutUint32(tkhdBody[76:80], uint32(height)<<16)
	tkhd := mp4FullBoxBytes("tkhd", 0, 3, tkhdBody)

	mdhdBody := make([]byte, 20)
	binary.BigEndian.PutUint32(mdhdBody[8:12], 90000)
	binary.BigEndian.PutUint32(mdhdBody[12:16], movieDur*90)
	binary.BigEndian.PutUint16(mdhdBody[16:18], encodeLang16("eng"))
	mdhd := mp4FullBoxBytes("mdhd", 0, 0, mdhdBody)

	hdlrBody := make([]byte, 21)
	copy(hdlrBody[4:8], "vide")
	hdlr := mp4FullBoxBytes("hdlr", 0, 0, hdlrBody)

	vEntryBody := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntryBody[24:26], width)
	binary.BigEndian.PutUint16(vEntryBody[26:28], height)
	vEntryBody = append(vEntryBody, videoChildren...)
	stsd := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes(fourCC, vEntryBody)...))
	trak := mp4BoxBytes("trak", bytes.Join([][]byte{
		tkhd,
		mp4BoxBytes("mdia", bytes.Join([][]byte{mdhd, hdlr, mp4BoxBytes("minf", mp4BoxBytes("stbl", stsd))}, nil)),
	}, nil))

	moovParts := [][]byte{mvhd, trak}
	moovParts = append(moovParts, extraMoovBoxes...)
	moov := mp4BoxBytes("moov", bytes.Join(moovParts, nil))

	topParts := [][]byte{ftyp, moov, mp4BoxBytes("mdat", make([]byte, 256))}
	topParts = append(topParts, extraTopBoxes...)
	return bytes.Join(topParts, nil)
}

func TestProbe4KHDR10HLGDolbyVision10BitMP4(t *testing.T) {
	t.Run("4K HDR10 PQ 10-bit HEVC with mdcv+clli+colr", func(t *testing.T) {
		children := bytes.Join([][]byte{
			mp4BoxBytes("hvcC", buildTestHVCC(2, 1, 10)),
			buildTestColrNCLX(9, 16, 9), // BT.2020, smpte2084 (PQ), bt2020nc
			mp4BoxBytes("mdcv", make([]byte, 24)),
			mp4BoxBytes("clli", make([]byte, 4)),
		}, nil)
		raw := buildCustomVideoMP4("hvc1", 3840, 2160, 1000, 120_000, children, nil, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(4K HDR10 MP4) returned ok=false")
		}
		v := facts.Streams[0]
		if v.Codec != "hevc" || v.Profile != "Main 10" || v.BitDepth != 10 || v.Chroma != "4:2:0" ||
			v.Width != 3840 || v.Height != 2160 || v.ColorTransfer != "smpte2084" || v.ColorSpace != "bt2020nc" || v.DVProfile != 0 {
			t.Fatalf("unexpected 4K HDR10 facts: %+v", v)
		}
	})

	t.Run("4K HLG 10-bit HEVC 4:2:2 Rext", func(t *testing.T) {
		children := bytes.Join([][]byte{
			mp4BoxBytes("hvcC", buildTestHVCC(4, 2, 10)), // Rext, 4:2:2, 10-bit
			buildTestColrNCLX(9, 18, 9),                  // BT.2020, arib-std-b67 (HLG), bt2020nc
		}, nil)
		raw := buildCustomVideoMP4("hev1", 3840, 2160, 1000, 60_000, children, nil, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(4K HLG 4:2:2 MP4) returned ok=false")
		}
		v := facts.Streams[0]
		if v.Codec != "hevc" || v.Profile != "Rext" || v.BitDepth != 10 || v.Chroma != "4:2:2" ||
			v.ColorTransfer != "arib-std-b67" || v.ColorSpace != "bt2020nc" {
			t.Fatalf("unexpected 4K HLG 4:2:2 facts: %+v", v)
		}
	})

	for _, tc := range []struct {
		name      string
		fourCC    string
		dvBoxType string
		profile   int
	}{
		{"DV Profile 5 dvh1+dvcC", "dvh1", "dvcC", 5},
		{"DV Profile 7 dvhe+dvcC", "dvhe", "dvcC", 7},
		{"DV Profile 8 dvHE+dvvC", "dvHE", "dvvC", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			children := bytes.Join([][]byte{
				mp4BoxBytes("hvcC", buildTestHVCC(2, 1, 10)),
				mp4BoxBytes(tc.dvBoxType, buildTestDVConfig(tc.profile)),
				buildTestColrNCLX(9, 16, 9),
			}, nil)
			raw := buildCustomVideoMP4(tc.fourCC, 3840, 2160, 1000, 90_000, children, nil, nil)
			facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
			if !ok {
				t.Fatalf("Probe(%s) returned ok=false", tc.name)
			}
			v := facts.Streams[0]
			if v.Codec != "hevc" || v.BitDepth != 10 || v.DVProfile != tc.profile || v.ColorTransfer != "smpte2084" {
				t.Fatalf("unexpected %s facts: %+v", tc.name, v)
			}
		})
	}

	t.Run("4K 10-bit AV1 HDR10 4:2:2", func(t *testing.T) {
		children := mp4BoxBytes("av1C", buildTestAV1C10BitHDR(2, 1, 0, 9, 16, 9)) // Profile 2 (Professional), 4:2:2, 10-bit, PQ
		raw := buildCustomVideoMP4("av01", 3840, 2160, 1000, 30_000, children, nil, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(10-bit AV1 MP4) returned ok=false")
		}
		v := facts.Streams[0]
		if v.Codec != "av1" || v.Profile != "Professional" || v.BitDepth != 10 || v.Chroma != "4:2:2" ||
			v.ColorTransfer != "smpte2084" || v.ColorSpace != "bt2020nc" {
			t.Fatalf("unexpected 10-bit AV1 facts: %+v", v)
		}
	})

	t.Run("4K 10-bit VP9 HDR10 4:2:0 and 4:2:2", func(t *testing.T) {
		children := mp4BoxBytes("vpcC", buildTestVPCC(2, 10, 0, 9, 16, 9)) // Profile 2, 10-bit, 4:2:0, PQ
		raw := buildCustomVideoMP4("vp09", 3840, 2160, 1000, 45_000, children, nil, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(10-bit VP9 MP4) returned ok=false")
		}
		v := facts.Streams[0]
		if v.Codec != "vp9" || v.Profile != "Profile 2" || v.BitDepth != 10 || v.Chroma != "4:2:0" ||
			v.ColorTransfer != "smpte2084" || v.ColorSpace != "bt2020nc" {
			t.Fatalf("unexpected 10-bit VP9 4:2:0 facts: %+v", v)
		}

		children422 := mp4BoxBytes("vpcC", buildTestVPCC(3, 10, 2, 9, 18, 9)) // Profile 3, 10-bit, 4:2:2, HLG
		raw422 := buildCustomVideoMP4("vp09", 3840, 2160, 1000, 45_000, children422, nil, nil)
		facts422, ok := Probe(bytes.NewReader(raw422), int64(len(raw422)))
		if !ok {
			t.Fatal("Probe(10-bit VP9 4:2:2 MP4) returned ok=false")
		}
		v422 := facts422.Streams[0]
		if v422.Codec != "vp9" || v422.Profile != "Profile 3" || v422.BitDepth != 10 || v422.Chroma != "4:2:2" ||
			v422.ColorTransfer != "arib-std-b67" || v422.ColorSpace != "bt2020nc" {
			t.Fatalf("unexpected 10-bit VP9 4:2:2 facts: %+v", v422)
		}
	})

	t.Run("Fragmented MP4 with mvex/mehd and mvhd duration=0", func(t *testing.T) {
		mehdBody := make([]byte, 4)
		binary.BigEndian.PutUint32(mehdBody, 75_500)
		mvex := mp4BoxBytes("mvex", mp4FullBoxBytes("mehd", 0, 0, mehdBody))
		children := mp4BoxBytes("hvcC", buildTestHVCC(2, 1, 10))
		raw := buildCustomVideoMP4("hvc1", 3840, 2160, 1000, 0, children, [][]byte{mvex}, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(fragmented MP4 mehd) returned ok=false")
		}
		if facts.DurationMS != 75_500 {
			t.Fatalf("DurationMS = %d, want 75500", facts.DurationMS)
		}
	})

	t.Run("Fragmented MP4 with mvhd=0 and moof/trun duration scan", func(t *testing.T) {
		// trex: track_ID=1, default_sample_duration=3000 (at 90kHz -> 1/30s per frame)
		trexBody := make([]byte, 20)
		binary.BigEndian.PutUint32(trexBody[0:4], 1)
		binary.BigEndian.PutUint32(trexBody[8:12], 3000)
		mvex := mp4BoxBytes("mvex", mp4FullBoxBytes("trex", 0, 0, trexBody))

		// moof 1: 60 samples using trex default_sample_duration (60 * 3000 = 180000 ticks = 2000ms)
		tfhd1 := mp4FullBoxBytes("tfhd", 0, 0, binary.BigEndian.AppendUint32(nil, 1))
		trun1 := mp4FullBoxBytes("trun", 0, 0, binary.BigEndian.AppendUint32(nil, 60))
		moof1 := mp4BoxBytes("moof", mp4BoxBytes("traf", append(tfhd1, trun1...)))

		// moof 2: 3 explicit sample durations of 30000 ticks each (90000 ticks = 1000ms)
		tfhd2 := mp4FullBoxBytes("tfhd", 0, 0, binary.BigEndian.AppendUint32(nil, 1))
		var trun2Body []byte
		trun2Body = binary.BigEndian.AppendUint32(trun2Body, 3) // sample_count
		trun2Body = binary.BigEndian.AppendUint32(trun2Body, 30000)
		trun2Body = binary.BigEndian.AppendUint32(trun2Body, 30000)
		trun2Body = binary.BigEndian.AppendUint32(trun2Body, 30000)
		trun2 := mp4FullBoxBytes("trun", 0, 0x000100, trun2Body)
		moof2 := mp4BoxBytes("moof", mp4BoxBytes("traf", append(tfhd2, trun2...)))

		children := mp4BoxBytes("hvcC", buildTestHVCC(2, 1, 10))
		raw := buildCustomVideoMP4("hvc1", 3840, 2160, 1000, 0, children, [][]byte{mvex}, [][]byte{moof1, moof2})
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(fragmented MP4 moof scan) returned ok=false")
		}
		if facts.DurationMS != 3_000 {
			t.Fatalf("DurationMS = %d, want 3000", facts.DurationMS)
		}
	})

	t.Run("MP4 ignores covr atom and embedded jpeg/png cover-art tracks", func(t *testing.T) {
		udtaWithCovr := mp4BoxBytes("udta", mp4FullBoxBytes("meta", 0, 0, mp4BoxBytes("ilst", mp4BoxBytes("covr", []byte("fakejpeg")))))

		// Build a second trak with fourCC="jpeg" (cover-art attachment track)
		tkhdBody := make([]byte, 80)
		binary.BigEndian.PutUint32(tkhdBody[8:12], 2)
		binary.BigEndian.PutUint32(tkhdBody[36:40], 0x00010000)
		binary.BigEndian.PutUint32(tkhdBody[52:56], 0x00010000)
		binary.BigEndian.PutUint32(tkhdBody[68:72], 0x40000000)
		binary.BigEndian.PutUint32(tkhdBody[72:76], 600<<16)
		binary.BigEndian.PutUint32(tkhdBody[76:80], 900<<16)
		tkhd := mp4FullBoxBytes("tkhd", 0, 0, tkhdBody)
		mdhdBody := make([]byte, 20)
		binary.BigEndian.PutUint32(mdhdBody[8:12], 90000)
		mdhd := mp4FullBoxBytes("mdhd", 0, 0, mdhdBody)
		hdlrBody := make([]byte, 21)
		copy(hdlrBody[4:8], "vide")
		hdlr := mp4FullBoxBytes("hdlr", 0, 0, hdlrBody)
		jpegSTSD := mp4FullBoxBytes("stsd", 0, 0, append([]byte{0, 0, 0, 1}, mp4BoxBytes("jpeg", make([]byte, 78))...))
		coverTrak := mp4BoxBytes("trak", bytes.Join([][]byte{
			tkhd,
			mp4BoxBytes("mdia", bytes.Join([][]byte{mdhd, hdlr, mp4BoxBytes("minf", mp4BoxBytes("stbl", jpegSTSD))}, nil)),
		}, nil))

		children := mp4BoxBytes("hvcC", buildTestHVCC(2, 1, 10))
		raw := buildCustomVideoMP4("hvc1", 3840, 2160, 1000, 10_000, children, [][]byte{coverTrak, udtaWithCovr}, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(MP4 with cover-art) returned ok=false")
		}
		if len(facts.Streams) != 1 || facts.Streams[0].Codec != "hevc" {
			t.Fatalf("expected cover-art track skipped leaving 1 video stream, got %+v", facts.Streams)
		}
	})

	t.Run("Encrypted MP4 still falls back", func(t *testing.T) {
		children := bytes.Join([][]byte{
			mp4BoxBytes("hvcC", buildTestHVCC(2, 1, 10)),
			mp4BoxBytes("sinf", []byte("drm")),
		}, nil)
		raw := buildCustomVideoMP4("hvc1", 3840, 2160, 1000, 10_000, children, nil, nil)
		if _, ok := Probe(bytes.NewReader(raw), int64(len(raw))); ok {
			t.Fatal("expected encrypted MP4 (sinf) to return ok=false")
		}
	})
}

func TestProbe4KHDR10HLGDolbyVision10BitMKV(t *testing.T) {
	infoEl := testEBMLElem(ebmlIDInfo, append(
		testEBMLUint(ebmlIDTimestampScale, 1_000_000),
		testEBMLFloat64(ebmlIDDuration, 120_000.0)...,
	))

	buildMKV := func(docType string, trackEntries [][]byte, extraSegElems [][]byte) []byte {
		segElems := [][]byte{infoEl, testEBMLElem(ebmlIDTracks, bytes.Join(trackEntries, nil))}
		segElems = append(segElems, extraSegElems...)
		return append(
			testEBMLElem(ebmlIDHeader, testEBMLElem(ebmlIDDocType, []byte(docType))),
			testEBMLElem(ebmlIDSegment, bytes.Join(segElems, nil))...,
		)
	}

	t.Run("MKV 4K HDR10 PQ + Dolby Vision Profile 7 + Attachments + MJPEG cover track", func(t *testing.T) {
		blockAddDV := testEBMLElem(ebmlIDBlockAddMapping, bytes.Join([][]byte{
			testEBMLUint(ebmlIDBlockAddIDType, mkvBlockAddTypeDVCC),
			testEBMLElem(ebmlIDBlockAddIDExtraData, buildTestDVConfig(7)),
		}, nil))

		videoTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 1),
			testEBMLUint(ebmlIDTrackType, 1),
			testEBMLElem(ebmlIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
			testEBMLElem(ebmlIDCodecPrivate, buildTestHVCC(2, 1, 10)),
			blockAddDV,
			testEBMLElem(ebmlIDVideo, bytes.Join([][]byte{
				testEBMLUint(ebmlIDPixelWidth, 3840),
				testEBMLUint(ebmlIDPixelHeight, 2160),
				testEBMLElem(ebmlIDColour, bytes.Join([][]byte{
					testEBMLUint(ebmlIDMatrixCoeffs, 9),    // bt2020nc
					testEBMLUint(ebmlIDBitsPerChannel, 10), // 10-bit
					testEBMLUint(ebmlIDTransferChars, 16),  // smpte2084
					testEBMLUint(ebmlIDPrimaries, 9),       // bt2020
					testEBMLUint(ebmlIDMaxCLL, 1000),
					testEBMLUint(ebmlIDMaxFALL, 400),
					testEBMLElem(ebmlIDMasteringMetadata, []byte{0}),
				}, nil)),
			}, nil)),
		}, nil))

		coverTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 2),
			testEBMLUint(ebmlIDTrackType, 1),
			testEBMLElem(ebmlIDCodecID, []byte("V_MJPEG")),
			testEBMLElem(ebmlIDVideo, append(testEBMLUint(ebmlIDPixelWidth, 600), testEBMLUint(ebmlIDPixelHeight, 900)...)),
		}, nil))

		attachmentsEl := testEBMLElem(ebmlIDAttachments, []byte("cover-jpg-attachment"))
		raw := buildMKV("matroska", [][]byte{videoTrack, coverTrack}, [][]byte{attachmentsEl})

		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(MKV 4K HDR10 DV7 + attachments) returned ok=false")
		}
		if len(facts.Streams) != 1 {
			t.Fatalf("expected 1 stream (cover track ignored), got %d: %+v", len(facts.Streams), facts.Streams)
		}
		v := facts.Streams[0]
		if v.Codec != "hevc" || v.BitDepth != 10 || v.Chroma != "4:2:0" || v.Width != 3840 || v.Height != 2160 ||
			v.ColorTransfer != "smpte2084" || v.ColorSpace != "bt2020nc" || v.DVProfile != 7 {
			t.Fatalf("unexpected MKV HDR10 DV7 facts: %+v", v)
		}
	})

	t.Run("MKV 4K HLG Dolby Vision Profile 8 (dvvC) + 10-bit VP9 4:2:2", func(t *testing.T) {
		blockAddDV8 := testEBMLElem(ebmlIDBlockAddMapping, bytes.Join([][]byte{
			testEBMLUint(ebmlIDBlockAddIDType, mkvBlockAddTypeDVVC),
			testEBMLElem(ebmlIDBlockAddIDExtraData, buildTestDVConfig(8)),
		}, nil))

		// Matroska VP9 CodecPrivate: Profile=3 (10-bit 4:2:2), BitDepth=10, Chroma=2 (4:2:2)
		vp9Private := []byte{
			1, 1, 3, // Profile 3
			3, 1, 10, // BitDepth 10
			4, 1, 2, // ChromaSubsampling 4:2:2
		}
		videoTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 1),
			testEBMLUint(ebmlIDTrackType, 1),
			testEBMLElem(ebmlIDCodecID, []byte("V_VP9")),
			testEBMLElem(ebmlIDCodecPrivate, vp9Private),
			blockAddDV8,
			testEBMLElem(ebmlIDVideo, bytes.Join([][]byte{
				testEBMLUint(ebmlIDPixelWidth, 3840),
				testEBMLUint(ebmlIDPixelHeight, 2160),
				testEBMLElem(ebmlIDColour, bytes.Join([][]byte{
					testEBMLUint(ebmlIDMatrixCoeffs, 9),
					testEBMLUint(ebmlIDBitsPerChannel, 10),
					testEBMLUint(ebmlIDTransferChars, 18), // arib-std-b67 (HLG)
					testEBMLUint(ebmlIDPrimaries, 9),
				}, nil)),
			}, nil)),
		}, nil))

		raw := buildMKV("webm", [][]byte{videoTrack}, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(WebM 10-bit VP9 HLG DV8) returned ok=false")
		}
		v := facts.Streams[0]
		if v.Codec != "vp9" || v.Profile != "Profile 3" || v.BitDepth != 10 || v.Chroma != "4:2:2" ||
			v.ColorTransfer != "arib-std-b67" || v.ColorSpace != "bt2020nc" || v.DVProfile != 8 {
			t.Fatalf("unexpected WebM VP9 HLG DV8 facts: %+v", v)
		}
	})

	t.Run("MKV 4K 10-bit AV1 HDR10", func(t *testing.T) {
		videoTrack := testEBMLElem(ebmlIDTrackEntry, bytes.Join([][]byte{
			testEBMLUint(ebmlIDTrackNumber, 1),
			testEBMLUint(ebmlIDTrackType, 1),
			testEBMLElem(ebmlIDCodecID, []byte("V_AV1")),
			testEBMLElem(ebmlIDCodecPrivate, buildTestAV1C10BitHDR(0, 1, 1, 9, 16, 9)),
			testEBMLElem(ebmlIDVideo, append(testEBMLUint(ebmlIDPixelWidth, 3840), testEBMLUint(ebmlIDPixelHeight, 2160)...)),
		}, nil))
		raw := buildMKV("matroska", [][]byte{videoTrack}, nil)
		facts, ok := Probe(bytes.NewReader(raw), int64(len(raw)))
		if !ok {
			t.Fatal("Probe(MKV 10-bit AV1 HDR10) returned ok=false")
		}
		v := facts.Streams[0]
		if v.Codec != "av1" || v.Profile != "Main" || v.BitDepth != 10 || v.Chroma != "4:2:0" ||
			v.ColorTransfer != "smpte2084" || v.ColorSpace != "bt2020nc" {
			t.Fatalf("unexpected MKV 10-bit AV1 HDR10 facts: %+v", v)
		}
	})
}
