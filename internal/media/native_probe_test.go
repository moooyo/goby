package media

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestNativeProbeCodecEdgeGuards(t *testing.T) {
	t.Run("vpcc_sdr_and_hdr_rejection", func(t *testing.T) {
		// Version 1, Profile 0, level 31, 8-bit 4:2:0 TV range, BT.709.
		sdr := []byte{1, 0, 0, 0, 0, 31, (8 << 4) | (0 << 1) | 0, 1, 1, 1, 0, 0}
		cfg, ok := parseVPCC(sdr)
		if !ok {
			t.Fatal("expected SDR Profile 0 vpcC to succeed")
		}
		if cfg.profile != "Profile 0" || cfg.pixelFormat != "yuv420p" || cfg.colorPrimaries != "bt709" {
			t.Fatalf("unexpected vpcC config: %+v", cfg)
		}
		// 10-bit VP9 Profile 2 -> must reject for ffprobe fallback.
		hdr10 := []byte{1, 0, 0, 0, 2, 41, (10 << 4) | (0 << 1) | 0, 9, 16, 9, 0, 0}
		if _, ok := parseVPCC(hdr10); ok {
			t.Fatal("expected 10-bit PQ vpcC to fall back to ffprobe")
		}
	})

	t.Run("eac3_dec3_atmos_and_dependent_substream_rejection", func(t *testing.T) {
		// Single independent 5.1 substream, 448 kbps, 48 kHz, 0 dependent substreams (5 bytes).
		// data_rate=448 (0x1C0 -> 13 bits), num_ind_sub=0 (3 bits) => 0x0E00
		// fscod=0 (2b), bsid=16 (5b), res=0 (1b), asvc=0 (1b), bsmod=0 (3b), acmod=7 (3b), lfeon=1 (1b)
		// res=0 (3b), num_dep_sub=0 (4b), res=0 (1b)
		clean := []byte{0x0e, 0x00, 0x20, 0x0f, 0x00}
		sr, ch, lay, br, ok := parseEAC3DEC3(clean)
		if !ok || sr != 48000 || ch != 6 || lay != "5.1(side)" || br != 448000 {
			t.Fatalf("unexpected clean dec3 parse: ok=%v sr=%d ch=%d lay=%q br=%d", ok, sr, ch, lay, br)
		}
		// Trailing JOC / Atmos extension byte -> must fall back.
		atmos := append(append([]byte(nil), clean...), 0x01)
		if _, _, _, _, ok := parseEAC3DEC3(atmos); ok {
			t.Fatal("expected Atmos JOC dec3 to fall back to ffprobe")
		}
		// Dependent substream (num_dep_sub=1) -> must fall back.
		dep := []byte{0x0e, 0x00, 0x20, 0x0f, 0x02}
		if _, _, _, _, ok := parseEAC3DEC3(dep); ok {
			t.Fatal("expected dependent-substream dec3 to fall back to ffprobe")
		}
	})

	t.Run("dts_exss_rejection", func(t *testing.T) {
		// Minimal core header (fsize=15 -> coreSize=16) followed by EXSS sync 0x64582025.
		frame := make([]byte, 24)
		frame[0], frame[1], frame[2], frame[3] = 0x7f, 0xfe, 0x80, 0x01
		// Set FSIZE=15, AMODE=9, SFREQ=13 (48kHz), RATE=15 (768k), LFF=1
		// Bits after sync (32b): FTYPE(1)=1, SHORT(5)=31, CPF(1)=0, NBLKS(7)=15, FSIZE(14)=15
		// Bytes 4..7: 1_11111_0_0001111_00000000001111...
		frame[4] = 0xfc
		frame[5] = 0x3c
		frame[6] = 0x00
		frame[7] = 0xf0 | (9 >> 2)
		frame[8] = ((9 & 3) << 6) | (13 << 2) | (15 >> 3)
		frame[9] = ((15 & 7) << 5)
		frame[10] = 0x00
		frame[11] = 0x20 // LFF=1
		// Append EXSS syncword at offset 16.
		frame[16], frame[17], frame[18], frame[19] = 0x64, 0x58, 0x20, 0x25
		if _, _, _, _, _, ok := parseDTSFrameHeader(frame); ok {
			t.Fatal("expected DTS with EXSS extension to fall back to ffprobe")
		}
	})

	t.Run("mp3_vbr_xing_rejection", func(t *testing.T) {
		// Valid MPEG-1 Layer III 192 kbps 44.1 kHz stereo frame with Xing VBR header.
		frame := make([]byte, 64)
		frame[0], frame[1], frame[2], frame[3] = 0xff, 0xfb, 0xb0, 0x00
		if sr, ch, lay, br, ok := parseMP3FrameHeader(frame); !ok || sr != 44100 || ch != 2 || lay != "stereo" || br != 192000 {
			t.Fatalf("unexpected CBR MP3 parse: ok=%v sr=%d ch=%d lay=%q br=%d", ok, sr, ch, lay, br)
		}
		copy(frame[36:], "Xing")
		if _, _, _, _, ok := parseMP3FrameHeader(frame); ok {
			t.Fatal("expected VBR Xing MP3 to fall back to ffprobe")
		}
	})
}

type testBitWriter struct {
	buf []byte
	cur byte
	nb  int
}

func (w *testBitWriter) writeBits(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		w.cur = (w.cur << 1) | byte((val>>i)&1)
		w.nb++
		if w.nb == 8 {
			w.buf = append(w.buf, w.cur)
			w.cur = 0
			w.nb = 0
		}
	}
}

func (w *testBitWriter) writeFlag(b bool) {
	if b {
		w.writeBits(1, 1)
	} else {
		w.writeBits(0, 1)
	}
}

func (w *testBitWriter) writeUE(v uint32) {
	codeNum := v + 1
	bits := 0
	for tmp := codeNum; tmp > 0; tmp >>= 1 {
		bits++
	}
	for i := 0; i < bits-1; i++ {
		w.writeBits(0, 1)
	}
	w.writeBits(codeNum, bits)
}

func (w *testBitWriter) bytes() []byte {
	w.writeBits(1, 1) // rbsp_stop_one_bit
	if w.nb > 0 {
		w.buf = append(w.buf, w.cur<<(8-w.nb))
		w.cur = 0
		w.nb = 0
	}
	return w.buf
}

func buildTestHEVCSPSNAL(profileIDC, chromaFormat, bitDepthMinus8 uint32, hasVUI, hasColorDesc, fullRange bool, primaries, transfer, matrix uint32) []byte {
	var w testBitWriter
	w.writeBits(0, 4)          // sps_video_parameter_set_id
	w.writeBits(0, 3)          // sps_max_sub_layers_minus1
	w.writeFlag(true)          // sps_temporal_id_nesting_flag
	w.writeBits(profileIDC, 8) // general_profile_space(2)=0, tier(1)=0, profile_idc(5)
	w.writeBits(0, 32)         // general_profile_compatibility_flag
	w.writeFlag(true)          // general_progressive_source_flag
	w.writeFlag(false)         // general_interlaced_source_flag
	w.writeBits(0, 14)         // constraint flags part 1
	w.writeBits(0, 32)         // constraint flags part 2
	w.writeBits(120, 8)        // general_level_idc (Level 4.0)
	w.writeUE(0)               // sps_seq_parameter_set_id
	w.writeUE(chromaFormat)
	if chromaFormat == 3 {
		w.writeFlag(false) // separate_colour_plane_flag
	}
	w.writeUE(1920)    // pic_width_in_luma_samples
	w.writeUE(1080)    // pic_height_in_luma_samples
	w.writeFlag(false) // conformance_window_flag
	w.writeUE(bitDepthMinus8)
	w.writeUE(bitDepthMinus8)
	w.writeUE(4)       // log2_max_pic_order_cnt_lsb_minus4
	w.writeFlag(false) // sps_sub_layer_ordering_info_present_flag
	w.writeUE(1)       // sps_max_dec_pic_buffering_minus1
	w.writeUE(0)       // sps_max_num_reorder_pics
	w.writeUE(0)       // sps_max_latency_increase_plus1
	for i := 0; i < 6; i++ {
		w.writeUE(0)
	}
	w.writeFlag(false) // scaling_list_enabled_flag
	w.writeBits(0, 2)  // amp, sao
	w.writeFlag(false) // pcm_enabled_flag
	w.writeUE(0)       // num_short_term_ref_pic_sets
	w.writeFlag(false) // long_term_ref_pics_present_flag
	w.writeBits(0, 2)  // temporal_mvp, strong_intra_smoothing
	w.writeFlag(hasVUI)
	if hasVUI {
		w.writeFlag(false) // aspect_ratio_info_present_flag
		w.writeFlag(false) // overscan_info_present_flag
		w.writeFlag(true)  // video_signal_type_present_flag
		w.writeBits(5, 3)  // video_format
		w.writeFlag(fullRange)
		w.writeFlag(hasColorDesc)
		if hasColorDesc {
			w.writeBits(primaries, 8)
			w.writeBits(transfer, 8)
			w.writeBits(matrix, 8)
		}
	}
	rbsp := w.bytes()
	nal := make([]byte, 0, 2+len(rbsp)+4)
	nal = append(nal, byte(33<<1), 0x01) // HEVC SPS NAL header (type 33)
	zeros := 0
	for _, b := range rbsp {
		if zeros == 2 && b <= 0x03 {
			nal = append(nal, 0x03)
			zeros = 0
		}
		nal = append(nal, b)
		if b == 0x00 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return nal
}

type testHVCCArray struct {
	nalType byte
	nalus   [][]byte
}

func buildTestHVCC(profileIDC, levelIDC, chromaFormat, bitDepthLumaMinus8, bitDepthChromaMinus8 byte, arrays ...testHVCCArray) []byte {
	out := make([]byte, 23)
	out[0] = 1
	out[1] = profileIDC & 0x1f
	out[12] = levelIDC
	out[16] = 0xfc | (chromaFormat & 0x03)
	out[17] = 0xf8 | (bitDepthLumaMinus8 & 0x07)
	out[18] = 0xf8 | (bitDepthChromaMinus8 & 0x07)
	out[21] = 0x03
	out[22] = byte(len(arrays))
	for _, arr := range arrays {
		out = append(out, 0x80|(arr.nalType&0x3f))
		out = binary.BigEndian.AppendUint16(out, uint16(len(arr.nalus)))
		for _, nal := range arr.nalus {
			out = binary.BigEndian.AppendUint16(out, uint16(len(nal)))
			out = append(out, nal...)
		}
	}
	return out
}

func TestNativeProbeHVCC10BitSDRAndHDRGuards(t *testing.T) {
	t.Run("10bit_main10_sdr_bt709_accepted", func(t *testing.T) {
		sps := buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 1)
		hvcc := buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{sps}})
		cfg, ok := parseHVCC(hvcc)
		if !ok {
			t.Fatal("expected 10-bit Main 10 SDR BT.709 hvcC to succeed")
		}
		if cfg.profile != "Main 10" || cfg.level != 120 || cfg.bitDepth != 0 || cfg.pixelFormat != "yuv420p10le" ||
			cfg.colorRange != "tv" || cfg.colorPrimaries != "bt709" || cfg.colorTransfer != "bt709" || cfg.colorSpace != "bt709" {
			t.Fatalf("unexpected 10-bit SDR hvcC config: %+v", cfg)
		}
		st := Stream{CodecType: "video", Codec: "hevc", BitDepth: cfg.bitDepth, PixelFormat: cfg.pixelFormat}
		if EffectiveVideoBitDepth(st) != 10 {
			t.Fatalf("expected EffectiveVideoBitDepth=10, got %d", EffectiveVideoBitDepth(st))
		}
	})

	t.Run("10bit_main10_sdr_smpte170m_and_bt470bg_accepted", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			prim, trc, mat uint32
			wantPrim       string
			wantTrc        string
			wantSpace      string
		}{
			{"smpte170m", 6, 6, 6, "smpte170m", "smpte170m", "smpte170m"},
			{"bt470bg", 5, 5, 5, "bt470bg", "bt470bg", "bt470bg"},
			{"bt709_bt470m_trc", 1, 4, 1, "bt709", "bt470m", "bt709"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sps := buildTestHEVCSPSNAL(2, 1, 2, true, true, false, tc.prim, tc.trc, tc.mat)
				hvcc := buildTestHVCC(2, 93, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{sps}})
				cfg, ok := parseHVCC(hvcc)
				if !ok {
					t.Fatalf("expected 10-bit SDR %s to succeed", tc.name)
				}
				if cfg.colorPrimaries != tc.wantPrim || cfg.colorTransfer != tc.wantTrc || cfg.colorSpace != tc.wantSpace {
					t.Fatalf("unexpected color tags for %s: %+v", tc.name, cfg)
				}
			})
		}
	})

	t.Run("10bit_main10_with_user_data_sei_accepted", func(t *testing.T) {
		sps := buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 1)
		// Harmless PREFIX_SEI (nalType 39) with payloadType=5 (user_data_unregistered).
		sei := []byte{byte(39 << 1), 0x01, 5, 4, 'x', '2', '6', '5', 0x80}
		hvcc := buildTestHVCC(2, 120, 1, 2, 2,
			testHVCCArray{nalType: 33, nalus: [][]byte{sps}},
			testHVCCArray{nalType: 39, nalus: [][]byte{sei}},
		)
		if _, ok := parseHVCC(hvcc); !ok {
			t.Fatal("expected 10-bit SDR HEVC with harmless user_data SEI to succeed")
		}
	})

	t.Run("10bit_hdr_bt2020_missing_vui_unknown_and_12bit_rejected", func(t *testing.T) {
		cases := []struct {
			name string
			hvcc []byte
		}{
			{
				name: "hdr10_pq_bt2020",
				hvcc: buildTestHVCC(2, 150, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 9, 16, 9),
				}}),
			},
			{
				name: "hlg_bt2020",
				hvcc: buildTestHVCC(2, 150, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 9, 18, 9),
				}}),
			},
			{
				name: "bt2020_10_transfer",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 9, 14, 9),
				}}),
			},
			{
				name: "bt709_prim_with_bt2020nc_matrix",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 9),
				}}),
			},
			{
				name: "missing_vui",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, false, false, false, 0, 0, 0),
				}}),
			},
			{
				name: "vui_missing_colour_desc",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, true, false, false, 0, 0, 0),
				}}),
			},
			{
				name: "unknown_color_tags",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 2, 2, 2),
				}}),
			},
			{
				name: "no_sps_nal",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2),
			},
			{
				name: "hdr10_mastering_display_sei",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2,
					testHVCCArray{nalType: 33, nalus: [][]byte{buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 1)}},
					testHVCCArray{nalType: 39, nalus: [][]byte{{byte(39 << 1), 0x01, 137, 2, 0x00, 0x01, 0x80}}},
				),
			},
			{
				name: "hdr10plus_t35_sei",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2,
					testHVCCArray{nalType: 33, nalus: [][]byte{buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 1)}},
					testHVCCArray{nalType: 39, nalus: [][]byte{{byte(39 << 1), 0x01, 4, 2, 0xb5, 0x00, 0x80}}},
				),
			},
			{
				name: "dolby_vision_rpu_nal",
				hvcc: buildTestHVCC(2, 120, 1, 2, 2,
					testHVCCArray{nalType: 33, nalus: [][]byte{buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 1)}},
					testHVCCArray{nalType: 62, nalus: [][]byte{{byte(62 << 1), 0x01, 0x19, 0x08}}},
				),
			},
			{
				name: "12bit_rext",
				hvcc: buildTestHVCC(4, 120, 1, 4, 4, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(4, 1, 4, true, true, false, 1, 1, 1),
				}}),
			},
			{
				name: "10bit_422_chroma",
				hvcc: buildTestHVCC(2, 120, 2, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{
					buildTestHEVCSPSNAL(2, 2, 2, true, true, false, 1, 1, 1),
				}}),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if cfg, ok := parseHVCC(tc.hvcc); ok {
					t.Fatalf("expected %s to fall back to ffprobe, got %+v", tc.name, cfg)
				}
			})
		}
	})

	t.Run("mp4_and_mkv_container_hdr_dv_guards_override_10bit_sdr_hvcc", func(t *testing.T) {
		sdrSPS := buildTestHEVCSPSNAL(2, 1, 2, true, true, false, 1, 1, 1)
		sdrHVCC := buildTestHVCC(2, 120, 1, 2, 2, testHVCCArray{nalType: 33, nalus: [][]byte{sdrSPS}})

		buildVideoSTSD := func(fourCC string, extraBoxes ...[]byte) []byte {
			entry := make([]byte, 78)
			binary.BigEndian.PutUint16(entry[24:26], 1920)
			binary.BigEndian.PutUint16(entry[26:28], 1080)
			entry = append(entry, testMP4Box("hvcC", sdrHVCC)...)
			for _, b := range extraBoxes {
				entry = append(entry, b...)
			}
			stsd := make([]byte, 8)
			binary.BigEndian.PutUint32(stsd[4:8], 1)
			stsd = append(stsd, testMP4Box(fourCC, entry)...)
			return stsd
		}

		var st Stream
		if !parseMP4STSD(buildVideoSTSD("hvc1"), "video", &st) || st.Codec != "hevc" || st.Profile != "Main 10" || st.PixelFormat != "yuv420p10le" || st.BitDepth != 0 {
			t.Fatalf("expected clean 10-bit SDR MP4 hvc1 to succeed, got %+v", st)
		}
		for _, fourCC := range []string{"dvhe", "dvh1"} {
			var rej Stream
			if parseMP4STSD(buildVideoSTSD(fourCC), "video", &rej) {
				t.Fatalf("expected MP4 %s Dolby Vision entry to fall back", fourCC)
			}
		}
		for _, boxName := range []string{"dvcC", "dvvC", "mdcv", "clli"} {
			var rej Stream
			if parseMP4STSD(buildVideoSTSD("hvc1", testMP4Box(boxName, make([]byte, 24))), "video", &rej) {
				t.Fatalf("expected MP4 with %s box to fall back", boxName)
			}
		}
		colrBT2020 := []byte{'n', 'c', 'l', 'x', 0, 9, 0, 1, 0, 9, 0}
		var rejColr Stream
		if parseMP4STSD(buildVideoSTSD("hvc1", testMP4Box("colr", colrBT2020)), "video", &rejColr) {
			t.Fatal("expected MP4 with BT.2020 colr box to fall back")
		}

		buildMKVHEVCTrack := func(extraTrack, extraVideo []byte) []byte {
			video := append(testEBMLElem(ebmlIDPixelWidth, testEBMLUint(1920)), testEBMLElem(ebmlIDPixelHeight, testEBMLUint(1080))...)
			video = append(video, extraVideo...)
			track := append([]byte(nil), testEBMLElem(ebmlIDTrackNumber, testEBMLUint(1))...)
			track = append(track, testEBMLElem(ebmlIDTrackType, testEBMLUint(1))...)
			track = append(track, testEBMLElem(ebmlIDDefaultDuration, testEBMLUint(41666667))...)
			track = append(track, testEBMLElem(ebmlIDCodecID, []byte("V_MPEGH/ISO/HEVC"))...)
			track = append(track, testEBMLElem(ebmlIDCodecPrivate, sdrHVCC)...)
			track = append(track, testEBMLElem(ebmlIDVideo, video)...)
			track = append(track, extraTrack...)
			return track
		}

		if mkvSt, _, _, ok := parseMKVTrackEntry(buildMKVHEVCTrack(nil, nil), 0, "1/1000"); !ok ||
			mkvSt.Codec != "hevc" || mkvSt.Profile != "Main 10" || mkvSt.PixelFormat != "yuv420p10le" || mkvSt.BitDepth != 0 {
			t.Fatalf("expected clean 10-bit SDR MKV track to succeed, got ok=%v st=%+v", ok, mkvSt)
		}
		if _, _, _, ok := parseMKVTrackEntry(buildMKVHEVCTrack(testEBMLElem(ebmlIDBlockAddMapping, []byte{0}), nil), 0, "1/1000"); ok {
			t.Fatal("expected MKV BlockAddMapping (Dolby Vision) to fall back")
		}
		for _, hdrChild := range []struct {
			name string
			elem []byte
		}{
			{"MasteringMetadata", testEBMLElem(ebmlIDMasteringMetadata, []byte{0})},
			{"MaxCLL", testEBMLElem(ebmlIDMaxCLL, testEBMLUint(1000))},
			{"MaxFALL", testEBMLElem(ebmlIDMaxFALL, testEBMLUint(400))},
			{"PQTransfer", testEBMLElem(ebmlIDTransferChars, testEBMLUint(16))},
			{"BT2020Primaries", testEBMLElem(ebmlIDPrimaries, testEBMLUint(9))},
		} {
			colour := testEBMLElem(ebmlIDColour, hdrChild.elem)
			if _, _, _, ok := parseMKVTrackEntry(buildMKVHEVCTrack(nil, colour), 0, "1/1000"); ok {
				t.Fatalf("expected MKV Colour with %s to fall back", hdrChild.name)
			}
		}
	})
}

func testMP4Box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func testEBMLElem(id uint32, payload []byte) []byte {
	var out []byte
	switch {
	case id <= 0xff:
		out = append(out, byte(id))
	case id <= 0xffff:
		out = append(out, byte(id>>8), byte(id))
	case id <= 0xffffff:
		out = append(out, byte(id>>16), byte(id>>8), byte(id))
	default:
		out = append(out, byte(id>>24), byte(id>>16), byte(id>>8), byte(id))
	}
	n := len(payload)
	switch {
	case n < 0x7f:
		out = append(out, byte(0x80|n))
	case n < 0x3fff:
		out = append(out, byte(0x40|(n>>8)), byte(n))
	default:
		out = append(out, byte(0x20|(n>>16)), byte(n>>8), byte(n))
	}
	return append(out, payload...)
}

func testEBMLUint(v uint64) []byte {
	if v == 0 {
		return []byte{0}
	}
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	i := 0
	for i < 7 && tmp[i] == 0 {
		i++
	}
	return tmp[i:]
}

func writeTestTempFile(t *testing.T, name string, data []byte) (*os.File, int64) {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, int64(len(data))
}
