package fmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"testing"
)

// --- Synthetic fixture helpers ---

func sampleAVCC(nalLenSize int) []byte {
	// Minimal valid avcC: High profile (0x64), compat 0x00, level 4.0 (0x28), 1 SPS, 1 PPS.
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{
		1,                      // configurationVersion
		0x64, 0x00, 0x28,       // profile, compat, level
		0xFC | byte(nalLenSize-1), // lengthSizeMinusOne
		0xE1,                   // numSPS = 1
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1) // numPPS = 1
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

func sampleHVCC(profileIDC byte, highTier bool, compat uint32, levelIDC byte, constraint0 byte, nalLenSize int) []byte {
	// Minimal 23-byte valid hvcC (ISO/IEC 14496-15).
	b := make([]byte, 23)
	b[0] = 1 // configurationVersion
	b[1] = profileIDC & 0x1F
	if highTier {
		b[1] |= 0x20
	}
	binary.BigEndian.PutUint32(b[2:6], compat)
	b[6] = constraint0
	b[12] = levelIDC
	b[13] = 0xF0 // min_spatial_segmentation_idc
	b[15] = 0xFC // parallelismType
	b[16] = 0xFD // chromaFormat = 1 (4:2:0)
	b[17] = 0xF8 // bitDepthLumaMinus8 = 0
	b[18] = 0xF8 // bitDepthChromaMinus8 = 0
	b[21] = 0x0C | byte((nalLenSize-1)&0x03)
	b[22] = 0 // numOfArrays
	return b
}

func sampleAV1C(profile, level byte, highTier, highBitDepth, twelveBit bool) []byte {
	b := []byte{0x81, (profile&0x07)<<5 | (level & 0x1F), 0x0C, 0x00}
	if highTier {
		b[2] |= 0x80
	}
	if highBitDepth {
		b[2] |= 0x40
	}
	if twelveBit {
		b[2] |= 0x20
	}
	return b
}

func sampleAACASC(aot, srIdx, ch int) []byte {
	return []byte{
		byte(aot<<3) | byte((srIdx>>1)&0x07),
		byte((srIdx&1)<<7) | byte((ch&0x0F)<<3),
	}
}

func sampleOpusHead(channels byte, preSkip uint16, inputSR uint32, gain int16, family byte, mapping []byte) []byte {
	out := make([]byte, 0, 19+len(mapping))
	out = append(out, "OpusHead"...)
	out = append(out, 1, channels)
	out = binary.LittleEndian.AppendUint16(out, preSkip)
	out = binary.LittleEndian.AppendUint32(out, inputSR)
	out = binary.LittleEndian.AppendUint16(out, uint16(gain))
	out = append(out, family)
	if family != 0 {
		out = append(out, mapping...)
	}
	return out
}

func sampleFLACCodecPrivate(sampleRate uint32, channels, bitDepth uint16) []byte {
	// "fLaC" magic + last-metadata-block STREAMINFO (0x80, length 34) + 34-byte STREAMINFO.
	out := make([]byte, 4+4+34)
	copy(out[0:4], "fLaC")
	out[4] = 0x80 // isLast=1, type=0 (STREAMINFO)
	out[7] = 34
	val := (sampleRate << 12) | (uint32(channels-1) << 9) | (uint32(bitDepth-1) << 4)
	binary.BigEndian.PutUint32(out[8+10:8+14], val)
	return out
}

func sampleAC3SyncFrame() []byte {
	// Valid AC-3 syncframe: syncword 0x0B77, 48kHz (fscod=0), 384kbps (frmsizecod=0x1C),
	// bsid=8, bsmod=0, acmod=7 (3/2 5ch), cmixlev=0, surmixlev=0, lfeon=1 -> 5.1.
	frame := make([]byte, 32)
	frame[0] = 0x0B
	frame[1] = 0x77
	frame[4] = 0x1C // fscod=0 (48kHz), frmsizecod=28 (bit_rate_code=14 -> 384kbps)
	frame[5] = 8 << 3
	// byte 6 bits: acmod(3)=111, cmixlev(2)=00, surmixlev(2)=00, lfeon(1)=1 -> 0b11100001 = 0xE1
	frame[6] = 0xE1
	return frame
}

func makeADTSFrame(payload []byte, withCRC bool) []byte {
	hdrLen := 7
	if withCRC {
		hdrLen = 9
	}
	frameLen := hdrLen + len(payload)
	hdr := make([]byte, hdrLen)
	hdr[0] = 0xFF
	if withCRC {
		hdr[1] = 0xF0 // MPEG-4, layer=0, protection_absent=0 (CRC present)
	} else {
		hdr[1] = 0xF1 // MPEG-4, layer=0, protection_absent=1 (no CRC)
	}
	hdr[2] = 0x50 // AAC-LC (profile=1), 48kHz (srIdx=3)
	hdr[3] = 0x80 | byte((frameLen>>11)&0x03)
	hdr[4] = byte((frameLen >> 3) & 0xFF)
	hdr[5] = byte((frameLen&0x07)<<5) | 0x1F
	hdr[6] = 0xFC
	if withCRC {
		hdr[7] = 0xAA
		hdr[8] = 0xBB
	}
	return append(hdr, payload...)
}

// --- Parsed MP4 box tree inspector for assertions ---

type parsedBox struct {
	typ      string
	offset   int
	size     int
	payload  []byte
	children []*parsedBox
}

func parseBoxTree(t *testing.T, data []byte) []*parsedBox {
	t.Helper()
	var walk func(buf []byte, base int) []*parsedBox
	containers := map[string]bool{
		"moov": true, "trak": true, "mdia": true, "minf": true,
		"dinf": true, "stbl": true, "mvex": true, "moof": true, "traf": true,
	}
	walk = func(buf []byte, base int) []*parsedBox {
		var out []*parsedBox
		pos := 0
		for pos+8 <= len(buf) {
			sz := int(binary.BigEndian.Uint32(buf[pos : pos+4]))
			typ := string(buf[pos+4 : pos+8])
			if sz < 8 || pos+sz > len(buf) {
				t.Fatalf("malformed box %q at %d: size=%d bufLen=%d", typ, base+pos, sz, len(buf))
			}
			b := &parsedBox{
				typ:     typ,
				offset:  base + pos,
				size:    sz,
				payload: buf[pos+8 : pos+sz],
			}
			if containers[typ] {
				b.children = walk(b.payload, base+pos+8)
			}
			out = append(out, b)
			pos += sz
		}
		if pos != len(buf) {
			t.Fatalf("trailing %d bytes after boxes at base %d", len(buf)-pos, base)
		}
		return out
	}
	return walk(data, 0)
}

func findBox(boxes []*parsedBox, typ string) *parsedBox {
	for _, b := range boxes {
		if b.typ == typ {
			return b
		}
	}
	return nil
}

func findAllBoxes(boxes []*parsedBox, typ string) []*parsedBox {
	var out []*parsedBox
	for _, b := range boxes {
		if b.typ == typ {
			out = append(out, b)
		}
	}
	return out
}

func containsBoxRecursive(boxes []*parsedBox, typ string) bool {
	for _, b := range boxes {
		if b.typ == typ || containsBoxRecursive(b.children, typ) {
			return true
		}
	}
	return false
}

// --- Tests ---

func TestErrFallbackMatchesErrUnsupported(t *testing.T) {
	err := ErrFallback{Reason: "mkv_no_cues"}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatal("expected ErrFallback to match ErrUnsupported via errors.Is")
	}
	if !errors.Is(err, ErrFallback{Reason: "mkv_no_cues"}) {
		t.Fatal("expected ErrFallback to match identical Reason")
	}
	if errors.Is(err, ErrFallback{Reason: "other_reason"}) {
		t.Fatal("expected ErrFallback not to match a different Reason")
	}
	if err.Error() != "fmp4: unsupported: mkv_no_cues" {
		t.Fatalf("unexpected Error() string: %q", err.Error())
	}
}

func TestCodecStrings(t *testing.T) {
	cases := []struct {
		name string
		cfg  TrackConfig
		want string
	}{
		{
			name: "H264 High 4.0",
			cfg:  TrackConfig{Codec: CodecH264, CodecConfig: sampleAVCC(4)},
			want: "avc1.640028",
		},
		{
			name: "HEVC Main L93",
			cfg:  TrackConfig{Codec: CodecHEVC, CodecConfig: sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)},
			want: "hvc1.1.6.L93.B0",
		},
		{
			name: "HEVC Main10 H153",
			cfg:  TrackConfig{Codec: CodecHEVC, CodecConfig: sampleHVCC(2, true, 0x20000000, 153, 0x90, 4)},
			want: "hvc1.2.4.H153.90",
		},
		{
			name: "AV1 Main 8-bit",
			cfg:  TrackConfig{Codec: CodecAV1, CodecConfig: sampleAV1C(0, 4, false, false, false)},
			want: "av01.0.04M.08",
		},
		{
			name: "AV1 Main 10-bit High Tier",
			cfg:  TrackConfig{Codec: CodecAV1, CodecConfig: sampleAV1C(0, 8, true, true, false)},
			want: "av01.0.08H.10",
		},
		{
			name: "AAC-LC raw ASC",
			cfg:  TrackConfig{Codec: CodecAAC, CodecConfig: sampleAACASC(2, 3, 2)},
			want: "mp4a.40.2",
		},
		{
			name: "AAC-LC from esds",
			cfg:  TrackConfig{Codec: CodecAAC, CodecConfig: BuildESDSPayload(sampleAACASC(2, 3, 2), 0, 0)},
			want: "mp4a.40.2",
		},
		{
			name: "HE-AAC",
			cfg:  TrackConfig{Codec: CodecAAC, CodecConfig: sampleAACASC(5, 6, 2)},
			want: "mp4a.40.5",
		},
		{
			name: "Opus",
			cfg:  TrackConfig{Codec: CodecOpus},
			want: "Opus",
		},
		{
			name: "AC-3",
			cfg:  TrackConfig{Codec: CodecAC3},
			want: "ac-3",
		},
		{
			name: "E-AC-3",
			cfg:  TrackConfig{Codec: CodecEAC3},
			want: "ec-3",
		},
		{
			name: "FLAC",
			cfg:  TrackConfig{Codec: CodecFLAC},
			want: "fLaC",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CodecString(tc.cfg)
			if err != nil {
				t.Fatalf("CodecString error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CodecString = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBitstreamNormalizers(t *testing.T) {
	t.Run("H264 Annex-B 3-byte and 4-byte to AVCC4", func(t *testing.T) {
		nal1 := []byte{0x65, 0x88, 0x84, 0x01}
		nal2 := []byte{0x06, 0x05, 0x02}
		annexB := append([]byte{0x00, 0x00, 0x00, 0x01}, nal1...)
		annexB = append(annexB, 0x00, 0x00, 0x01)
		annexB = append(annexB, nal2...)

		got, err := NormalizeH264Sample(annexB, 0)
		if err != nil {
			t.Fatalf("NormalizeH264Sample: %v", err)
		}
		var want []byte
		want = binary.BigEndian.AppendUint32(want, uint32(len(nal1)))
		want = append(want, nal1...)
		want = binary.BigEndian.AppendUint32(want, uint32(len(nal2)))
		want = append(want, nal2...)
		if !bytes.Equal(got, want) {
			t.Fatalf("got %x, want %x", got, want)
		}
	})

	t.Run("H264 1-byte and 2-byte AVCC to AVCC4", func(t *testing.T) {
		nal1 := []byte{0x41, 0x9A, 0x11}
		nal2 := []byte{0x41, 0x9B, 0x22, 0x33}
		avcc1 := []byte{byte(len(nal1))}
		avcc1 = append(avcc1, nal1...)
		avcc1 = append(avcc1, byte(len(nal2)))
		avcc1 = append(avcc1, nal2...)

		got1, err := NormalizeH264Sample(avcc1, 1)
		if err != nil {
			t.Fatalf("NormalizeH264Sample(1): %v", err)
		}

		avcc2 := binary.BigEndian.AppendUint16(nil, uint16(len(nal1)))
		avcc2 = append(avcc2, nal1...)
		avcc2 = binary.BigEndian.AppendUint16(avcc2, uint16(len(nal2)))
		avcc2 = append(avcc2, nal2...)

		got2, err := NormalizeH264Sample(avcc2, 2)
		if err != nil {
			t.Fatalf("NormalizeH264Sample(2): %v", err)
		}

		if !bytes.Equal(got1, got2) {
			t.Fatalf("avcc1 (%x) != avcc2 (%x)", got1, got2)
		}
		if binary.BigEndian.Uint32(got1[0:4]) != uint32(len(nal1)) {
			t.Fatalf("unexpected first NAL len: %d", binary.BigEndian.Uint32(got1[0:4]))
		}
	})

	t.Run("HEVC strips VPS/SPS/PPS and enforces 4-byte length", func(t *testing.T) {
		vps := []byte{32 << 1, 0x01, 0xAA, 0xBB} // type 32
		sps := []byte{33 << 1, 0x01, 0xCC, 0xDD} // type 33
		pps := []byte{34 << 1, 0x01, 0xEE}       // type 34
		idr := []byte{19 << 1, 0x01, 0x11, 0x22, 0x33}

		var in []byte
		for _, nal := range [][]byte{vps, sps, pps, idr} {
			in = binary.BigEndian.AppendUint16(in, uint16(len(nal)))
			in = append(in, nal...)
		}
		got, err := NormalizeHEVCSample(in, 2)
		if err != nil {
			t.Fatalf("NormalizeHEVCSample: %v", err)
		}
		want := binary.BigEndian.AppendUint32(nil, uint32(len(idr)))
		want = append(want, idr...)
		if !bytes.Equal(got, want) {
			t.Fatalf("HEVC stripped = %x, want %x", got, want)
		}
	})

	t.Run("AV1 strips OBU_TEMPORAL_DELIMITER", func(t *testing.T) {
		// OBU_TEMPORAL_DELIMITER: type=2 -> (2<<3)|0x02 (has_size=1) = 0x12, size=0
		td := []byte{0x12, 0x00}
		// OBU_SEQUENCE_HEADER: type=1 -> (1<<3)|0x02 = 0x0A, size=3, payload 1,2,3
		seq := []byte{0x0A, 0x03, 0x01, 0x02, 0x03}
		// OBU_FRAME: type=6 -> (6<<3)|0x02 = 0x32, size=4, payload 9,8,7,6
		frm := []byte{0x32, 0x04, 0x09, 0x08, 0x07, 0x06}

		in := append(append(append([]byte(nil), td...), seq...), frm...)
		got, err := NormalizeAV1Sample(in)
		if err != nil {
			t.Fatalf("NormalizeAV1Sample: %v", err)
		}
		want := append(append([]byte(nil), seq...), frm...)
		if !bytes.Equal(got, want) {
			t.Fatalf("AV1 stripped = %x, want %x", got, want)
		}
	})

	t.Run("AAC StripADTS 7-byte and 9-byte and raw passthrough", func(t *testing.T) {
		raw := []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C}
		adts7 := makeADTSFrame(raw, false)
		adts9 := makeADTSFrame(raw, true)

		got7, err := StripADTS(adts7)
		if err != nil || !bytes.Equal(got7, raw) {
			t.Fatalf("StripADTS(7) = %x, err=%v, want %x", got7, err, raw)
		}
		got9, err := StripADTS(adts9)
		if err != nil || !bytes.Equal(got9, raw) {
			t.Fatalf("StripADTS(9) = %x, err=%v, want %x", got9, err, raw)
		}
		gotRaw, err := StripADTS(raw)
		if err != nil || !bytes.Equal(gotRaw, raw) {
			t.Fatalf("StripADTS(raw) = %x, err=%v, want %x", gotRaw, err, raw)
		}
	})

	t.Run("OpusHead LE to dOps BE", func(t *testing.T) {
		// 5.1 surround OpusHead with mapping family 1
		mapping := []byte{4, 2, 0, 4, 1, 2, 3, 5}
		head := sampleOpusHead(6, 312, 48000, -256, 1, mapping)
		dops, err := OpusHeadToDOps(head)
		if err != nil {
			t.Fatalf("OpusHeadToDOps: %v", err)
		}
		if len(dops) != 11+len(mapping) {
			t.Fatalf("dOps len = %d, want %d", len(dops), 11+len(mapping))
		}
		if dops[0] != 0 || dops[1] != 6 {
			t.Fatalf("dOps version/channels = %d/%d", dops[0], dops[1])
		}
		if got := binary.BigEndian.Uint16(dops[2:4]); got != 312 {
			t.Fatalf("preSkip BE = %d, want 312", got)
		}
		if got := binary.BigEndian.Uint32(dops[4:8]); got != 48000 {
			t.Fatalf("inputSampleRate BE = %d, want 48000", got)
		}
		if got := int16(binary.BigEndian.Uint16(dops[8:10])); got != -256 {
			t.Fatalf("outputGain BE = %d, want -256", got)
		}
		if dops[10] != 1 || !bytes.Equal(dops[11:], mapping) {
			t.Fatalf("mapping mismatch: %x", dops[10:])
		}
	})

	t.Run("FLAC BuildDFLaPayload strips fLaC magic", func(t *testing.T) {
		cp := sampleFLACCodecPrivate(48000, 2, 24)
		dfla, err := BuildDFLaPayload(cp)
		if err != nil {
			t.Fatalf("BuildDFLaPayload: %v", err)
		}
		if len(dfla) != 4+38 {
			t.Fatalf("dfLa len = %d, want 42", len(dfla))
		}
		if !bytes.Equal(dfla[0:4], []byte{0, 0, 0, 0}) {
			t.Fatalf("dfLa FullBox header = %x, want zeros", dfla[0:4])
		}
		if !bytes.Equal(dfla[4:], cp[4:]) {
			t.Fatal("dfLa metadata blocks do not match CodecPrivate after fLaC magic")
		}
	})
}

func TestBuildInitAndMediaSegmentBoxHierarchy(t *testing.T) {
	tracks := []TrackConfig{
		{
			TrackID:     1,
			Codec:       CodecH264,
			Timescale:   90000,
			Language:    "eng",
			Width:       1920,
			Height:      1080,
			PixelAspect: [2]uint32{1, 1},
			ColorInfo: &ColorInfo{
				ColourPrimaries:         1,
				TransferCharacteristics: 1,
				MatrixCoefficients:      1,
				FullRange:               false,
			},
			CodecConfig: sampleAVCC(2), // 2-byte source should be patched to 4-byte in init avcC
		},
		{
			TrackID:     2,
			Codec:       CodecAAC,
			Timescale:   48000,
			Language:    "jpn",
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}

	initSeg, err := BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	top := parseBoxTree(t, initSeg)
	if len(top) != 2 || top[0].typ != "ftyp" || top[1].typ != "moov" {
		t.Fatalf("unexpected top-level init boxes: %d", len(top))
	}
	if string(top[0].payload[0:4]) != "iso5" {
		t.Fatalf("ftyp major_brand = %q, want iso5", string(top[0].payload[0:4]))
	}
	moov := top[1]
	mvhd := findBox(moov.children, "mvhd")
	if mvhd == nil || mvhd.payload[0] != 1 {
		t.Fatal("expected mvhd v1")
	}
	if containsBoxRecursive(moov.children, "edts") || containsBoxRecursive(moov.children, "elst") {
		t.Fatal("init segment must not contain edts/elst")
	}
	traks := findAllBoxes(moov.children, "trak")
	if len(traks) != 2 {
		t.Fatalf("expected 2 trak boxes, got %d", len(traks))
	}
	// Verify tkhd v1, mdhd v1, empty stts/stsc/stsz/stco, and patched avcC lengthSizeMinusOne=3.
	for i, tr := range traks {
		tkhd := findBox(tr.children, "tkhd")
		if tkhd == nil || tkhd.payload[0] != 1 {
			t.Fatalf("trak %d missing tkhd v1", i)
		}
		mdia := findBox(tr.children, "mdia")
		mdhd := findBox(mdia.children, "mdhd")
		if mdhd == nil || mdhd.payload[0] != 1 {
			t.Fatalf("trak %d missing mdhd v1", i)
		}
		stbl := findBox(findBox(mdia.children, "minf").children, "stbl")
		for _, emptyTyp := range []string{"stts", "stsc", "stsz", "stco"} {
			if findBox(stbl.children, emptyTyp) == nil {
				t.Fatalf("trak %d missing %s", i, emptyTyp)
			}
		}
	}
	mvex := findBox(moov.children, "mvex")
	if mvex == nil || len(findAllBoxes(mvex.children, "trex")) != 2 {
		t.Fatal("expected mvex with 2 trex boxes")
	}

	// Verify all remaining codecs also build valid init segments.
	extraInitSets := [][]TrackConfig{
		{
			{TrackID: 1, Codec: CodecHEVC, Timescale: 90000, Width: 3840, Height: 2160, CodecConfig: sampleHVCC(2, false, 0x20000000, 150, 0xB0, 4)},
			{TrackID: 2, Codec: CodecOpus, Timescale: 48000, SampleRate: 48000, Channels: 2, CodecConfig: sampleOpusHead(2, 312, 48000, 0, 0, nil)},
		},
		{
			{TrackID: 1, Codec: CodecAV1, Timescale: 90000, Width: 1280, Height: 720, CodecConfig: sampleAV1C(0, 4, false, false, false)},
			{TrackID: 2, Codec: CodecAC3, Timescale: 48000, SampleRate: 48000, Channels: 6, CodecConfig: []byte{0x10, 0x3D, 0xC0}},
		},
		{
			{TrackID: 1, Codec: CodecEAC3, Timescale: 48000, SampleRate: 48000, Channels: 6, CodecConfig: []byte{0x14, 0x00, 0x20, 0x0E, 0x00}},
			{TrackID: 2, Codec: CodecFLAC, Timescale: 48000, SampleRate: 48000, Channels: 2, CodecConfig: sampleFLACCodecPrivate(48000, 2, 16)},
		},
	}
	for i, set := range extraInitSets {
		buf, err := BuildInitSegment(set)
		if err != nil {
			t.Fatalf("extraInitSets[%d] BuildInitSegment: %v", i, err)
		}
		parseBoxTree(t, buf)
	}

	// Build media segment with B-frame signed int32 CTSOffset and verify exact data_offset pointers.
	v0 := []byte{0x00, 0x00, 0x00, 0x03, 0x65, 0x01, 0x02}
	v1 := []byte{0x00, 0x00, 0x00, 0x02, 0x41, 0x03}
	v2 := []byte{0x00, 0x00, 0x00, 0x04, 0x01, 0x04, 0x05, 0x06}
	a0 := []byte{0xAA, 0xBB, 0xCC}
	a1 := []byte{0xDD, 0xEE, 0xFF, 0x11}

	segBytes, err := BuildMediaSegment(7, []SegmentTrack{
		{
			TrackID:             1,
			Codec:               CodecH264,
			BaseMediaDecodeTime: 90000,
			Samples: []Sample{
				{Data: v0, Duration: 3000, CTSOffset: 0, IsSync: true},
				{Data: v1, Duration: 3000, CTSOffset: 3000, IsSync: false},
				{Data: v2, Duration: 3000, CTSOffset: -3000, IsSync: false},
			},
		},
		{
			TrackID:             2,
			Codec:               CodecAAC,
			BaseMediaDecodeTime: 48000,
			Samples: []Sample{
				{Data: a0, Duration: 1024, IsSync: true},
				{Data: a1, Duration: 1024, IsSync: true},
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildMediaSegment: %v", err)
	}

	segTop := parseBoxTree(t, segBytes)
	if len(segTop) != 3 || segTop[0].typ != "styp" || segTop[1].typ != "moof" || segTop[2].typ != "mdat" {
		t.Fatalf("unexpected media segment top boxes: %d", len(segTop))
	}
	moof := segTop[1]
	mfhd := findBox(moof.children, "mfhd")
	if mfhd == nil || binary.BigEndian.Uint32(mfhd.payload[4:8]) != 7 {
		t.Fatal("mfhd sequence_number mismatch")
	}
	trafs := findAllBoxes(moof.children, "traf")
	if len(trafs) != 2 {
		t.Fatalf("expected 2 trafs, got %d", len(trafs))
	}

	// Verify video traf: tfhd flags, tfdt v1=90000, trun v1 with first-sample IDR & signed CTS, exact data_offset.
	vTFHD := findBox(trafs[0].children, "tfhd")
	vTFHDFlags := uint32(vTFHD.payload[1])<<16 | uint32(vTFHD.payload[2])<<8 | uint32(vTFHD.payload[3])
	if vTFHDFlags != (tfhdFlagDefaultBaseIsMoof | tfhdFlagDefaultSampleFlagsPresent) {
		t.Fatalf("video tfhd flags = 0x%X", vTFHDFlags)
	}
	vTFDT := findBox(trafs[0].children, "tfdt")
	if vTFDT.payload[0] != 1 || binary.BigEndian.Uint64(vTFDT.payload[4:12]) != 90000 {
		t.Fatal("video tfdt v1 mismatch")
	}
	vTRUN := findBox(trafs[0].children, "trun")
	if vTRUN.payload[0] != 1 {
		t.Fatalf("expected trun v1, got v%d", vTRUN.payload[0])
	}
	vTRUNFlags := uint32(vTRUN.payload[1])<<16 | uint32(vTRUN.payload[2])<<8 | uint32(vTRUN.payload[3])
	wantVFlags := trunFlagDataOffsetPresent | trunFlagFirstSampleFlagsPresent |
		trunFlagSampleDurationPresent | trunFlagSampleSizePresent | trunFlagSampleCTOPresent
	if vTRUNFlags != wantVFlags {
		t.Fatalf("video trun flags = 0x%X, want 0x%X", vTRUNFlags, wantVFlags)
	}
	vDataOff := int(int32(binary.BigEndian.Uint32(vTRUN.payload[8:12])))
	vStart := moof.offset + vDataOff
	wantVBytes := append(append(append([]byte(nil), v0...), v1...), v2...)
	if !bytes.Equal(segBytes[vStart:vStart+len(wantVBytes)], wantVBytes) {
		t.Fatalf("video data_offset points to %x, want %x", segBytes[vStart:vStart+len(wantVBytes)], wantVBytes)
	}
	// Check signed int32 CTSOffset on sample 2 (entry offset: 16 + 2*12 + 8 = 48).
	if gotCTS := int32(binary.BigEndian.Uint32(vTRUN.payload[16+2*12+8 : 16+2*12+12])); gotCTS != -3000 {
		t.Fatalf("sample 2 CTSOffset = %d, want -3000", gotCTS)
	}

	// Verify audio traf data_offset points directly to a0+a1.
	aTRUN := findBox(trafs[1].children, "trun")
	aDataOff := int(int32(binary.BigEndian.Uint32(aTRUN.payload[8:12])))
	aStart := moof.offset + aDataOff
	wantABytes := append(append([]byte(nil), a0...), a1...)
	if !bytes.Equal(segBytes[aStart:aStart+len(wantABytes)], wantABytes) {
		t.Fatalf("audio data_offset points to %x, want %x", segBytes[aStart:aStart+len(wantABytes)], wantABytes)
	}
}

// --- Synthetic MP4 builder for end-to-end demux/index/mux testing ---

type synthMP4Track struct {
	handler     string // "vide" or "soun"
	timescale   uint32
	width       uint16
	height      uint16
	sampleRate  uint32
	channels    uint16
	fourCC      string
	cfgBoxType  string
	cfgPayload  []byte
	rotated     bool
	sinf        bool
	elst        []byte
	stts        []mp4STTSEntry
	ctts        []mp4CTTSEntry
	stss        []uint32
	samples     [][]byte
	chunkStride int // samples per chunk (default 1)
	useCO64     bool
	pasp        [2]uint32
	colr        *ColorInfo
}

func buildSyntheticMP4(movieTS uint32, movieDur uint32, tracks []synthMP4Track, extraTopBoxes []byte, extraMoovBoxes []byte, gapBetweenChunks int) []byte {
	// First layout mdat so we know exact chunk offsets.
	// Place ftyp (20 bytes) + mdat (8 + payload) + moov at the end.
	ftypW := newBoxWriter(32)
	ftyp := ftypW.beginBox("ftyp")
	ftypW.fourCC("isom")
	ftypW.u32(0)
	ftypW.fourCC("isom")
	ftypW.endBox(ftyp)
	ftypBytes := ftypW.bytes()

	mdatBase := len(ftypBytes) + 8
	var mdatPayload []byte
	type trackChunkLayout struct {
		chunkOffsets []uint64
		stsc         []mp4STSCEntry
	}
	layouts := make([]trackChunkLayout, len(tracks))

	for ti, tr := range tracks {
		stride := tr.chunkStride
		if stride <= 0 {
			stride = 1
		}
		var offsets []uint64
		var stsc []mp4STSCEntry
		for s := 0; s < len(tr.samples); {
			if len(mdatPayload) > 0 && gapBetweenChunks > 0 {
				mdatPayload = append(mdatPayload, make([]byte, gapBetweenChunks)...)
			}
			chunkNum := uint32(len(offsets) + 1)
			offsets = append(offsets, uint64(mdatBase+len(mdatPayload)))
			cnt := stride
			if s+cnt > len(tr.samples) {
				cnt = len(tr.samples) - s
			}
			if len(stsc) == 0 || stsc[len(stsc)-1].samplesPerChunk != uint32(cnt) {
				stsc = append(stsc, mp4STSCEntry{
					firstChunk:      chunkNum,
					samplesPerChunk: uint32(cnt),
				})
			}
			for k := 0; k < cnt; k++ {
				mdatPayload = append(mdatPayload, tr.samples[s+k]...)
			}
			s += cnt
		}
		layouts[ti] = trackChunkLayout{chunkOffsets: offsets, stsc: stsc}
	}

	w := newBoxWriter(len(ftypBytes) + len(mdatPayload) + 2048)
	w.raw(ftypBytes)

	mdat := w.beginBox("mdat")
	w.raw(mdatPayload)
	w.endBox(mdat)

	moov := w.beginBox("moov")
	mvhd := w.beginFullBox("mvhd", 0, 0)
	w.u32(0)
	w.u32(0)
	w.u32(movieTS)
	w.u32(movieDur)
	w.i32(0x00010000)
	w.i16(0x0100)
	w.zeros(10)
	w.raw(identityMatrix[:])
	w.zeros(24)
	w.u32(uint32(len(tracks) + 1))
	w.endBox(mvhd)

	if len(extraMoovBoxes) > 0 {
		w.raw(extraMoovBoxes)
	}

	for ti, tr := range tracks {
		trak := w.beginBox("trak")

		tkhd := w.beginFullBox("tkhd", 0, 3)
		w.u32(0)
		w.u32(0)
		w.u32(uint32(ti + 1))
		w.u32(0)
		w.u32(movieDur)
		w.zeros(8)
		w.i16(0)
		w.i16(0)
		w.i16(0)
		w.u16(0)
		mat := identityMatrix
		if tr.rotated {
			// 90-degree rotation matrix: a=0, b=1.0, c=-1.0, d=0
			clear(mat[0:20])
			binary.BigEndian.PutUint32(mat[4:8], 0x00010000)
			binary.BigEndian.PutUint32(mat[12:16], 0xFFFF0000)
		}
		w.raw(mat[:])
		w.u32(uint32(tr.width) << 16)
		w.u32(uint32(tr.height) << 16)
		w.endBox(tkhd)

		if len(tr.elst) > 0 {
			edts := w.beginBox("edts")
			elst := w.beginBox("elst")
			w.raw(tr.elst)
			w.endBox(elst)
			w.endBox(edts)
		}

		mdia := w.beginBox("mdia")
		mdhd := w.beginFullBox("mdhd", 0, 0)
		w.u32(0)
		w.u32(0)
		w.u32(tr.timescale)
		var mdDur uint32
		for _, e := range tr.stts {
			mdDur += e.count * e.delta
		}
		w.u32(mdDur)
		w.u16(encodeISO639Lang("eng"))
		w.u16(0)
		w.endBox(mdhd)

		hdlr := w.beginFullBox("hdlr", 0, 0)
		w.u32(0)
		w.fourCC(tr.handler)
		w.zeros(12)
		w.u8(0)
		w.endBox(hdlr)

		minf := w.beginBox("minf")
		stbl := w.beginBox("stbl")

		stsd := w.beginFullBox("stsd", 0, 0)
		w.u32(1)
		se := w.beginBox(tr.fourCC)
		if tr.handler == "vide" {
			w.zeros(6)
			w.u16(1)
			w.zeros(16)
			w.u16(tr.width)
			w.u16(tr.height)
			w.u32(0x00480000)
			w.u32(0x00480000)
			w.u32(0)
			w.u16(1)
			w.zeros(32)
			w.u16(0x0018)
			w.u16(0xFFFF)
		} else {
			w.zeros(6)
			w.u16(1)
			w.zeros(8)
			w.u16(tr.channels)
			w.u16(16)
			w.u16(0)
			w.u16(0)
			w.u32(tr.sampleRate << 16)
		}
		if tr.cfgBoxType != "" {
			cb := w.beginBox(tr.cfgBoxType)
			w.raw(tr.cfgPayload)
			w.endBox(cb)
		}
		if tr.pasp[0] > 0 && tr.pasp[1] > 0 {
			p := w.beginBox("pasp")
			w.u32(tr.pasp[0])
			w.u32(tr.pasp[1])
			w.endBox(p)
		}
		if tr.colr != nil {
			c := w.beginBox("colr")
			w.fourCC("nclx")
			w.u16(tr.colr.ColourPrimaries)
			w.u16(tr.colr.TransferCharacteristics)
			w.u16(tr.colr.MatrixCoefficients)
			if tr.colr.FullRange {
				w.u8(0x80)
			} else {
				w.u8(0)
			}
			w.endBox(c)
		}
		if tr.sinf {
			s := w.beginBox("sinf")
			w.u32(0)
			w.endBox(s)
		}
		w.endBox(se)
		w.endBox(stsd)

		stts := w.beginFullBox("stts", 0, 0)
		w.u32(uint32(len(tr.stts)))
		for _, e := range tr.stts {
			w.u32(e.count)
			w.u32(e.delta)
		}
		w.endBox(stts)

		if len(tr.ctts) > 0 {
			ctts := w.beginFullBox("ctts", 1, 0)
			w.u32(uint32(len(tr.ctts)))
			for _, e := range tr.ctts {
				w.u32(e.count)
				w.i32(e.offset)
			}
			w.endBox(ctts)
		}

		if len(tr.stss) > 0 {
			stss := w.beginFullBox("stss", 0, 0)
			w.u32(uint32(len(tr.stss)))
			for _, s := range tr.stss {
				w.u32(s)
			}
			w.endBox(stss)
		}

		stsc := w.beginFullBox("stsc", 0, 0)
		w.u32(uint32(len(layouts[ti].stsc)))
		for _, e := range layouts[ti].stsc {
			w.u32(e.firstChunk)
			w.u32(e.samplesPerChunk)
			w.u32(1)
		}
		w.endBox(stsc)

		stsz := w.beginFullBox("stsz", 0, 0)
		w.u32(0)
		w.u32(uint32(len(tr.samples)))
		for _, s := range tr.samples {
			w.u32(uint32(len(s)))
		}
		w.endBox(stsz)

		if tr.useCO64 {
			co64 := w.beginFullBox("co64", 0, 0)
			w.u32(uint32(len(layouts[ti].chunkOffsets)))
			for _, off := range layouts[ti].chunkOffsets {
				w.u64(off)
			}
			w.endBox(co64)
		} else {
			stco := w.beginFullBox("stco", 0, 0)
			w.u32(uint32(len(layouts[ti].chunkOffsets)))
			for _, off := range layouts[ti].chunkOffsets {
				w.u32(uint32(off))
			}
			w.endBox(stco)
		}

		w.endBox(stbl)
		w.endBox(minf)
		w.endBox(mdia)
		w.endBox(trak)
	}
	w.endBox(moov)

	if len(extraTopBoxes) > 0 {
		w.raw(extraTopBoxes)
	}
	return w.bytes()
}

type countingReaderAt struct {
	r     io.ReaderAt
	calls int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.calls++
	return c.r.ReadAt(p, off)
}

func TestMP4EndToEndIndexAndMux(t *testing.T) {
	// 2 GOPs of 4 video frames each (1s per GOP @ 4fps, timescale 1000 -> dur=250 each),
	// 2-byte AVCC NALs + B-frame ctts + 1-entry elst priming (mediaTime=250).
	makeAVCC2 := func(nal []byte) []byte {
		out := binary.BigEndian.AppendUint16(nil, uint16(len(nal)))
		return append(out, nal...)
	}
	vSamplesRaw := [][]byte{
		{0x65, 0x01, 0x02, 0x03}, // GOP0 IDR
		{0x41, 0x11, 0x12},       // GOP0 P
		{0x01, 0x21, 0x22},       // GOP0 B
		{0x01, 0x31, 0x32},       // GOP0 B
		{0x65, 0x41, 0x42, 0x43}, // GOP1 IDR
		{0x41, 0x51, 0x52},       // GOP1 P
		{0x01, 0x61, 0x62},       // GOP1 B
		{0x01, 0x71, 0x72},       // GOP1 B
	}
	vSamples := make([][]byte, len(vSamplesRaw))
	for i, n := range vSamplesRaw {
		vSamples[i] = makeAVCC2(n)
	}

	// Audio: 8 AAC samples wrapped in 7-byte ADTS headers, 250ms each (timescale 48000, dur=12000).
	aRaw := make([][]byte, 8)
	aSamples := make([][]byte, 8)
	for i := range aRaw {
		aRaw[i] = []byte{0x21, byte(i + 1), 0xAA, 0xBB, 0xCC}
		aSamples[i] = makeADTSFrame(aRaw[i], false)
	}

	// 1-entry elst v0 priming: media_time=250 (shifts first video frame cts=+250 to PTS=0).
	elst := newBoxWriter(24)
	elst.u8(0)
	elst.u24(0)
	elst.u32(1)    // entry_count
	elst.u32(2000) // segment_duration
	elst.i32(250)  // media_time
	elst.i16(1)    // media_rate_integer
	elst.i16(0)    // media_rate_fraction

	mp4Bytes := buildSyntheticMP4(1000, 2000, []synthMP4Track{
		{
			handler:    "vide",
			timescale:  1000,
			width:      1280,
			height:     720,
			fourCC:     "avc1",
			cfgBoxType: "avcC",
			cfgPayload: sampleAVCC(2),
			elst:       elst.bytes(),
			stts:       []mp4STTSEntry{{count: 8, delta: 250}},
			ctts: []mp4CTTSEntry{
				{count: 1, offset: 250},
				{count: 1, offset: 750},
				{count: 2, offset: 0},
				{count: 1, offset: 250},
				{count: 1, offset: 750},
				{count: 2, offset: 0},
			},
			stss:        []uint32{1, 5},
			samples:     vSamples,
			chunkStride: 2,
			useCO64:     true,
			pasp:        [2]uint32{1, 1},
			colr:        &ColorInfo{ColourPrimaries: 1, TransferCharacteristics: 1, MatrixCoefficients: 1},
		},
		{
			handler:     "soun",
			timescale:   48000,
			sampleRate:  48000,
			channels:    2,
			fourCC:      "mp4a",
			cfgBoxType:  "esds",
			cfgPayload:  BuildESDSPayload(sampleAACASC(2, 3, 2), 128000, 128000),
			stts:        []mp4STTSEntry{{count: 8, delta: 12000}},
			samples:     aSamples,
			chunkStride: 2,
		},
	}, nil, nil, 1024) // 1 KiB gap between chunks -> coalesced!

	r := bytes.NewReader(mp4Bytes)
	idx, err := IndexMP4(r, int64(len(mp4Bytes)), 0, 1)
	if err != nil {
		t.Fatalf("IndexMP4: %v", err)
	}
	if len(idx.Keyframes) != 2 {
		t.Fatalf("Keyframes len = %d, want 2", len(idx.Keyframes))
	}
	if idx.Keyframes[0].TimeTicks != 0 || idx.Keyframes[1].TimeTicks != 1*TicksPerSecond {
		t.Fatalf("unexpected keyframe ticks: %+v", idx.Keyframes)
	}

	initSeg, err := BuildInitSegment(idx.Tracks())
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	parseBoxTree(t, initSeg)

	segs := idx.Segments(1 * TicksPerSecond)
	if len(segs) != 2 {
		t.Fatalf("Segments len = %d, want 2", len(segs))
	}

	totalAudioSeen := 0
	for i, segSpec := range segs {
		cr := &countingReaderAt{r: r}
		segTracks, err := idx.ReadSegment(cr, segSpec)
		if err != nil {
			t.Fatalf("ReadSegment[%d]: %v", i, err)
		}
		// 4 video + 4 audio samples across 4 chunks separated by 1 KiB should coalesce into 1 ReadAt call!
		if cr.calls > 2 {
			t.Fatalf("expected coalesced ReadAt calls <= 2, got %d", cr.calls)
		}
		if len(segTracks) != 2 || len(segTracks[0].Samples) != 4 || len(segTracks[1].Samples) != 4 {
			t.Fatalf("seg %d unexpected sample counts: %+v", i, segTracks)
		}
		// Verify video samples were normalized to 4-byte AVCC and audio had ADTS stripped.
		for j, s := range segTracks[0].Samples {
			rawNAL := vSamplesRaw[i*4+j]
			want := append(binary.BigEndian.AppendUint32(nil, uint32(len(rawNAL))), rawNAL...)
			if !bytes.Equal(s.Data, want) {
				t.Fatalf("seg %d video sample %d mismatch: got %x want %x", i, j, s.Data, want)
			}
		}
		for j, s := range segTracks[1].Samples {
			if !bytes.Equal(s.Data, aRaw[totalAudioSeen]) {
				t.Fatalf("seg %d audio sample %d mismatch: got %x want %x", i, j, s.Data, aRaw[totalAudioSeen])
			}
			totalAudioSeen++
		}
		// Verify elst shift put video sample 0 effective CTS to 0 (250 - 250) and sample 2 to -250.
		if segTracks[0].Samples[0].CTSOffset != 0 || segTracks[0].Samples[2].CTSOffset != -250 {
			t.Fatalf("unexpected CTS offsets after elst priming: %d, %d",
				segTracks[0].Samples[0].CTSOffset, segTracks[0].Samples[2].CTSOffset)
		}

		mseg, err := BuildMediaSegment(uint32(i+1), segTracks)
		if err != nil {
			t.Fatalf("BuildMediaSegment[%d]: %v", i, err)
		}
		parseBoxTree(t, mseg)
	}
	if totalAudioSeen != len(aRaw) {
		t.Fatalf("totalAudioSeen = %d, want %d", totalAudioSeen, len(aRaw))
	}
}

func TestMP4CheckpointsAndCoalesceGapCap(t *testing.T) {
	// Build a track with 2,500 samples (> 2x 1,024 checkpoint stride) across multiple stts/ctts runs.
	const n = 2500
	samples := make([][]byte, n)
	for i := 0; i < n; i++ {
		nal := []byte{0x41, byte(i >> 8), byte(i)}
		if i%500 == 0 {
			nal[0] = 0x65
		}
		samples[i] = append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}
	stts := []mp4STTSEntry{
		{count: 1000, delta: 3000},
		{count: 700, delta: 3003},
		{count: 800, delta: 2997},
	}
	ctts := []mp4CTTSEntry{
		{count: 1500, offset: 3000},
		{count: 1000, offset: -1500},
	}

	mp4Bytes := buildSyntheticMP4(90000, 7500000, []synthMP4Track{
		{
			handler:     "vide",
			timescale:   90000,
			width:       640,
			height:      360,
			fourCC:      "avc1",
			cfgBoxType:  "avcC",
			cfgPayload:  sampleAVCC(4),
			stts:        stts,
			ctts:        ctts,
			stss:        []uint32{1, 501, 1001, 1501, 2001},
			samples:     samples,
			chunkStride: 10,
		},
	}, nil, nil, 0)

	idx, err := IndexMP4(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)), 0, -1)
	if err != nil {
		t.Fatalf("IndexMP4: %v", err)
	}
	vt := idx.mp4.video
	if len(vt.sttsCheckpts) != 3 { // 0, 1024, 2048
		t.Fatalf("stts checkpoints = %d, want 3", len(vt.sttsCheckpts))
	}

	// Verify dtsAt, ctsAt, and sampleAtDTS against linear ground truth.
	var wantDTS int64
	for i := 0; i < n; i++ {
		if got := vt.dtsAt(i); got != wantDTS {
			t.Fatalf("dtsAt(%d) = %d, want %d", i, got, wantDTS)
		}
		wantCTS := int32(3000)
		if i >= 1500 {
			wantCTS = -1500
		}
		if got := vt.ctsAt(i); got != wantCTS {
			t.Fatalf("ctsAt(%d) = %d, want %d", i, got, wantCTS)
		}
		if i%137 == 0 {
			if got := vt.sampleAtDTS(wantDTS); got != i {
				t.Fatalf("sampleAtDTS(%d) = %d, want %d", wantDTS, got, i)
			}
		}
		var dur int64
		switch {
		case i < 1000:
			dur = 3000
		case i < 1700:
			dur = 3003
		default:
			dur = 2997
		}
		wantDTS += dur
	}

	// Test gap > 64 KiB is NOT coalesced.
	mp4BigGap := buildSyntheticMP4(1000, 1000, []synthMP4Track{
		{
			handler:     "vide",
			timescale:   1000,
			width:       320,
			height:      240,
			fourCC:      "avc1",
			cfgBoxType:  "avcC",
			cfgPayload:  sampleAVCC(4),
			stts:        []mp4STTSEntry{{count: 2, delta: 500}},
			stss:        []uint32{1},
			samples:     [][]byte{samples[0], samples[1]},
			chunkStride: 1,
		},
	}, nil, nil, 70<<10) // 70 KiB gap > 64 KiB cap

	idxGap, err := IndexMP4(bytes.NewReader(mp4BigGap), int64(len(mp4BigGap)), 0, -1)
	if err != nil {
		t.Fatalf("IndexMP4 bigGap: %v", err)
	}
	cr := &countingReaderAt{r: bytes.NewReader(mp4BigGap)}
	if _, err := idxGap.ReadSegment(cr, SegmentSpec{StartVideoSample: 0, EndVideoSample: 2}); err != nil {
		t.Fatalf("ReadSegment bigGap: %v", err)
	}
	if cr.calls != 2 {
		t.Fatalf("expected 2 separate ReadAt calls across 70 KiB gap, got %d", cr.calls)
	}
}

func TestMP4FallbackCases(t *testing.T) {
	baseTrack := synthMP4Track{
		handler:    "vide",
		timescale:  1000,
		width:      640,
		height:     360,
		fourCC:     "avc1",
		cfgBoxType: "avcC",
		cfgPayload: sampleAVCC(4),
		stts:       []mp4STTSEntry{{count: 1, delta: 1000}},
		stss:       []uint32{1},
		samples:    [][]byte{{0x00, 0x00, 0x00, 0x02, 0x65, 0x01}},
	}

	makeSimpleBox := func(typ string) []byte {
		w := newBoxWriter(16)
		b := w.beginBox(typ)
		w.u32(0)
		w.endBox(b)
		return w.bytes()
	}

	// Complex 3-entry elst
	elst3 := newBoxWriter(48)
	elst3.u8(0)
	elst3.u24(0)
	elst3.u32(3)
	for i := 0; i < 3; i++ {
		elst3.u32(300)
		elst3.i32(int32(i * 300))
		elst3.i16(1)
		elst3.i16(0)
	}

	// Rate-scaled elst (media_rate=2)
	elstRate := newBoxWriter(24)
	elstRate.u8(0)
	elstRate.u24(0)
	elstRate.u32(1)
	elstRate.u32(1000)
	elstRate.i32(0)
	elstRate.i16(2)
	elstRate.i16(0)

	cases := []struct {
		name   string
		data   []byte
		reason string
	}{
		{
			name:   "fragmented moof",
			data:   buildSyntheticMP4(1000, 1000, []synthMP4Track{baseTrack}, makeSimpleBox("moof"), nil, 0),
			reason: "mp4_fragmented",
		},
		{
			name:   "fragmented mfra",
			data:   buildSyntheticMP4(1000, 1000, []synthMP4Track{baseTrack}, makeSimpleBox("mfra"), nil, 0),
			reason: "mp4_fragmented",
		},
		{
			name:   "fragmented mvex",
			data:   buildSyntheticMP4(1000, 1000, []synthMP4Track{baseTrack}, nil, makeSimpleBox("mvex"), 0),
			reason: "mp4_fragmented",
		},
		{
			name: "encrypted encv",
			data: func() []byte {
				tr := baseTrack
				tr.fourCC = "encv"
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			reason: "mp4_encrypted",
		},
		{
			name: "encrypted sinf",
			data: func() []byte {
				tr := baseTrack
				tr.sinf = true
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			reason: "mp4_encrypted",
		},
		{
			name: "rotated tkhd",
			data: func() []byte {
				tr := baseTrack
				tr.rotated = true
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			reason: "mp4_rotated_video",
		},
		{
			name: "complex 3-entry elst",
			data: func() []byte {
				tr := baseTrack
				tr.elst = elst3.bytes()
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			reason: "mp4_complex_elst",
		},
		{
			name: "rate-scaled elst",
			data: func() []byte {
				tr := baseTrack
				tr.elst = elstRate.bytes()
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			reason: "mp4_complex_elst",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := IndexMP4(bytes.NewReader(tc.data), int64(len(tc.data)), 0, -1)
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("expected ErrUnsupported, got %v", err)
			}
			if !errors.Is(err, ErrFallback{Reason: tc.reason}) {
				t.Fatalf("expected reason %q, got %v", tc.reason, err)
			}
		})
	}
}

// --- Synthetic EBML/MKV builder helpers ---

func ebmlElem(id uint32, payload []byte) []byte {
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
	out = append(out, ebmlEncodeSize(uint64(len(payload)))...)
	return append(out, payload...)
}

func ebmlElemUnknownSize(id uint32) []byte {
	var out []byte
	out = binary.BigEndian.AppendUint32(out, id)
	out = append(out, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	return out
}

func ebmlEncodeSize(v uint64) []byte {
	switch {
	case v < (1<<7)-1:
		return []byte{byte(v) | 0x80}
	case v < (1<<14)-1:
		return []byte{byte(v>>8) | 0x40, byte(v)}
	case v < (1<<21)-1:
		return []byte{byte(v>>16) | 0x20, byte(v >> 8), byte(v)}
	default:
		return []byte{byte(v>>24) | 0x10, byte(v >> 16), byte(v >> 8), byte(v)}
	}
}

func ebmlEncodeSignedVINT(delta int64) []byte {
	if delta >= -63 && delta <= 63 {
		return []byte{byte(delta+63) | 0x80}
	}
	u := uint64(delta + 8191)
	return []byte{byte(u>>8) | 0x40, byte(u)}
}

func ebmlUintElem(id uint32, v uint64) []byte {
	if v == 0 {
		return ebmlElem(id, []byte{0})
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 7 && buf[i] == 0 {
		i++
	}
	return ebmlElem(id, buf[i:])
}

func ebmlFloat64Elem(id uint32, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	return ebmlElem(id, buf[:])
}

func makeMKVSimpleBlock(trackNum uint64, relTS int16, keyframe bool, lacing MKVLacingMode, payload []byte) []byte {
	b := ebmlEncodeSize(trackNum)
	b = binary.BigEndian.AppendUint16(b, uint16(relTS))
	flags := byte(lacing) << 1
	if keyframe {
		flags |= 0x80
	}
	b = append(b, flags)
	return append(b, payload...)
}

func TestMKVLacingModes(t *testing.T) {
	f0 := bytes.Repeat([]byte{0x11}, 260) // > 255 to exercise multi-byte Xiph 0xFF run and 2-byte EBML VINT!
	f1 := bytes.Repeat([]byte{0x22}, 10)  // negative delta from 260 -> -250 (2-byte signed VINT!)
	f2 := bytes.Repeat([]byte{0x33}, 50)  // positive delta from 10 -> +40 (1-byte signed VINT!)
	f3 := bytes.Repeat([]byte{0x44}, 17)  // last frame inferred from remainder

	t.Run("None", func(t *testing.T) {
		raw := makeMKVSimpleBlock(1, 40, true, MKVLacingNone, f3)
		blk, err := DecodeMKVBlock(raw, true)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(None): %v", err)
		}
		if !blk.Keyframe || blk.TrackNumber != 1 || blk.RelativeTS != 40 || len(blk.Frames) != 1 || !bytes.Equal(blk.Frames[0], f3) {
			t.Fatalf("unexpected decoded None block: %+v", blk)
		}
	})

	t.Run("Xiph", func(t *testing.T) {
		var p []byte
		p = append(p, 3)            // 4 frames - 1
		p = append(p, 0xFF, 5)      // 255 + 5 = 260
		p = append(p, 10)           // 10
		p = append(p, 50)           // 50
		p = append(p, f0...)
		p = append(p, f1...)
		p = append(p, f2...)
		p = append(p, f3...)

		raw := makeMKVSimpleBlock(2, -10, false, MKVLacingXiph, p)
		blk, err := DecodeMKVBlock(raw, true)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(Xiph): %v", err)
		}
		if blk.RelativeTS != -10 || len(blk.Frames) != 4 ||
			!bytes.Equal(blk.Frames[0], f0) || !bytes.Equal(blk.Frames[1], f1) ||
			!bytes.Equal(blk.Frames[2], f2) || !bytes.Equal(blk.Frames[3], f3) {
			t.Fatalf("Xiph frames mismatch: lens=%d,%d,%d,%d",
				len(blk.Frames[0]), len(blk.Frames[1]), len(blk.Frames[2]), len(blk.Frames[3]))
		}
	})

	t.Run("Fixed", func(t *testing.T) {
		a := []byte{1, 2, 3, 4}
		b := []byte{5, 6, 7, 8}
		c := []byte{9, 10, 11, 12}
		p := append([]byte{2}, a...)
		p = append(p, b...)
		p = append(p, c...)

		raw := makeMKVSimpleBlock(2, 0, false, MKVLacingFixed, p)
		blk, err := DecodeMKVBlock(raw, false)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(Fixed): %v", err)
		}
		if len(blk.Frames) != 3 || !bytes.Equal(blk.Frames[0], a) || !bytes.Equal(blk.Frames[1], b) || !bytes.Equal(blk.Frames[2], c) {
			t.Fatalf("Fixed frames mismatch: %+v", blk.Frames)
		}
	})

	t.Run("EBML signed-delta", func(t *testing.T) {
		var p []byte
		p = append(p, 3) // 4 frames - 1
		p = append(p, ebmlEncodeSize(260)...)
		p = append(p, ebmlEncodeSignedVINT(-250)...)
		p = append(p, ebmlEncodeSignedVINT(+40)...)
		p = append(p, f0...)
		p = append(p, f1...)
		p = append(p, f2...)
		p = append(p, f3...)

		raw := makeMKVSimpleBlock(2, 100, false, MKVLacingEBML, p)
		blk, err := DecodeMKVBlock(raw, true)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(EBML): %v", err)
		}
		if len(blk.Frames) != 4 ||
			!bytes.Equal(blk.Frames[0], f0) || !bytes.Equal(blk.Frames[1], f1) ||
			!bytes.Equal(blk.Frames[2], f2) || !bytes.Equal(blk.Frames[3], f3) {
			t.Fatalf("EBML frames mismatch")
		}
	})
}

func makeMKVHeader() []byte {
	return ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
}

func makeMKVSeek(targetID uint32, pos uint64) []byte {
	var idBytes []byte
	idBytes = binary.BigEndian.AppendUint32(idBytes, targetID)
	return ebmlElem(mkvIDSeek, append(ebmlElem(mkvIDSeekID, idBytes), ebmlUintElem(mkvIDSeekPosition, pos)...))
}

func makeMKVCuePoint(cueTime, trackNum, clusterPos uint64) []byte {
	tp := append(ebmlUintElem(mkvIDCueTrack, trackNum), ebmlUintElem(mkvIDCueClusterPosition, clusterPos)...)
	return ebmlElem(mkvIDCuePoint, append(ebmlUintElem(mkvIDCueTime, cueTime), ebmlElem(mkvIDCueTrackPositions, tp)...))
}

func TestMKVEndToEndIndexBFramesAndAudioBoundary(t *testing.T) {
	// HEVC video with in-band VPS/SPS/PPS and B-frames + Opus audio with cross-cluster boundary packets.
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	opusHead := sampleOpusHead(2, 312, 48000, 0, 0, nil)

	infoEl := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000), // 1 ms
		ebmlFloat64Elem(mkvIDDuration, 1100.0)...,
	))

	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 100_000_000), // 100ms
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))

	audioEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 2),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlUintElem(mkvIDDefaultDuration, 20_000_000), // 20ms
		ebmlElem(mkvIDCodecID, []byte("A_OPUS")),
		ebmlElem(mkvIDCodecPrivate, opusHead),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 2)...)),
	}, nil))

	tracksEl := ebmlElem(mkvIDTracks, append(videoEntry, audioEntry...))

	// Helper to make 4-byte length-prefixed HEVC NALs
	nal4 := func(nals ...[]byte) []byte {
		var out []byte
		for _, n := range nals {
			out = binary.BigEndian.AppendUint32(out, uint32(len(n)))
			out = append(out, n...)
		}
		return out
	}
	vps := []byte{32 << 1, 0x01, 0xAA}
	sps := []byte{33 << 1, 0x01, 0xBB}
	pps := []byte{34 << 1, 0x01, 0xCC}
	idr0 := []byte{19 << 1, 0x01, 0x10}
	vFrame := func(id byte) []byte { return []byte{1 << 1, 0x01, id} }
	// Opus 20ms CELT packet: config=19 (20ms), code=0 (1 frame) -> TOC = (19<<3)|0 = 0x98
	opusPkt := func(tag byte) []byte { return []byte{0x98, tag, 0xEE} }

	// Cluster 0 (ts=0):
	// Video decode order: I(0) [with VPS/SPS/PPS], P(300), B(100), B(200), P(600), B(400), B(500)
	// Audio: 0ms, 20ms (Fixed-laced 2 frames!), 660ms, and 700ms (physically in Cluster 0, owned by Segment 1!)
	c0Body := bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 0),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, MKVLacingNone, nal4(vps, sps, pps, idr0))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 0, true, MKVLacingFixed, append(append([]byte{1}, opusPkt(0x01)...), opusPkt(0x02)...))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 300, false, MKVLacingNone, nal4(vFrame(0x30)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, MKVLacingNone, nal4(vFrame(0x10)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 200, false, MKVLacingNone, nal4(vFrame(0x20)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 600, false, MKVLacingNone, nal4(vFrame(0x60)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 400, false, MKVLacingNone, nal4(vFrame(0x40)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 500, false, MKVLacingNone, nal4(vFrame(0x50)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 660, true, MKVLacingNone, opusPkt(0x66))),
		// Cross-cluster audio: timestamp 700ms sits inside Cluster 0, MUST be owned by Segment 1!
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 700, true, MKVLacingNone, opusPkt(0x70))),
	}, nil)
	cluster0 := ebmlElem(mkvIDCluster, c0Body)

	// Cluster 1 (ts=700):
	// Cross-cluster audio: timestamp 680ms (rel=-20) sits in Cluster 1, MUST be owned by Segment 0!
	// Video decode order: I(700) via BlockGroup (no ReferenceBlock -> keyframe), P(1000), B(800), B(900)
	idr1 := []byte{19 << 1, 0x01, 0x77}
	bgKey := ebmlElem(mkvIDBlockGroup, ebmlElem(mkvIDBlock, makeMKVSimpleBlock(1, 0, false, MKVLacingNone, nal4(idr1))))
	bgNonKey := func(rel int16, id byte) []byte {
		return ebmlElem(mkvIDBlockGroup, append(
			ebmlElem(mkvIDBlock, makeMKVSimpleBlock(1, rel, false, MKVLacingNone, nal4(vFrame(id)))),
			ebmlUintElem(mkvIDReferenceBlock, 1)...,
		))
	}
	c1Body := bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 700),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, -20, true, MKVLacingNone, opusPkt(0x68))),
		bgKey,
		bgNonKey(300, 0xA0),
		bgNonKey(100, 0x80),
		bgNonKey(200, 0x90),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 20, true, MKVLacingNone, opusPkt(0x72))),
	}, nil)
	cluster1 := ebmlElem(mkvIDCluster, c1Body)

	// Build two variants: (1) with SeekHead, (2) without SeekHead (trailing 64 KiB Cues discovery).
	for _, useSeekHead := range []bool{true, false} {
		name := "trailing_cues_discovery"
		if useSeekHead {
			name = "seekhead_cues"
		}
		t.Run(name, func(t *testing.T) {
			var segBody []byte
			var c0Off, c1Off uint64
			if useSeekHead {
				// Reserve fixed-size SeekHead using two passes.
				placeholderSH := ebmlElem(mkvIDSeekHead, make([]byte, 32))
				c0Off = uint64(len(placeholderSH) + len(infoEl) + len(tracksEl))
				c1Off = c0Off + uint64(len(cluster0))
				cuesOff := c1Off + uint64(len(cluster1))
				cuesEl := ebmlElem(mkvIDCues, append(
					makeMKVCuePoint(0, 1, c0Off),
					makeMKVCuePoint(700, 1, c1Off)...,
				))
				realSH := ebmlElem(mkvIDSeekHead, makeMKVSeek(mkvIDCues, cuesOff))
				// Pad with Void so offsets remain exact.
				padLen := len(placeholderSH) - len(realSH)
				if padLen < 2 {
					t.Fatalf("unexpected SeekHead padLen=%d", padLen)
				}
				voidEl := ebmlElem(mkvIDVoid, make([]byte, padLen-2))
				segBody = bytes.Join([][]byte{realSH, voidEl, infoEl, tracksEl, cluster0, cluster1, cuesEl}, nil)
			} else {
				c0Off = uint64(len(infoEl) + len(tracksEl))
				c1Off = c0Off + uint64(len(cluster0))
				cuesEl := ebmlElem(mkvIDCues, append(
					makeMKVCuePoint(0, 1, c0Off),
					makeMKVCuePoint(700, 1, c1Off)...,
				))
				segBody = bytes.Join([][]byte{infoEl, tracksEl, cluster0, cluster1, cuesEl}, nil)
			}

			mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), segBody}, nil)
			r := bytes.NewReader(mkvBytes)

			idx, err := IndexMKV(r, int64(len(mkvBytes)), 0, 1)
			if err != nil {
				t.Fatalf("IndexMKV: %v", err)
			}
			if len(idx.Keyframes) != 2 {
				t.Fatalf("Keyframes = %d, want 2", len(idx.Keyframes))
			}

			initSeg, err := BuildInitSegment(idx.Tracks())
			if err != nil {
				t.Fatalf("BuildInitSegment: %v", err)
			}
			parseBoxTree(t, initSeg)

			segs := idx.Segments(500 * (TicksPerSecond / 1000))
			if len(segs) != 2 {
				t.Fatalf("Segments = %d, want 2", len(segs))
			}

			// Segment 0: [0, 700ms)
			tr0, err := idx.ReadSegment(r, segs[0])
			if err != nil {
				t.Fatalf("ReadSegment[0]: %v", err)
			}
			if len(tr0) != 2 || len(tr0[0].Samples) != 7 {
				t.Fatalf("seg0 unexpected tracks/video count: %d / %d", len(tr0), len(tr0[0].Samples))
			}
			// Verify HEVC VPS/SPS/PPS were stripped from frame 0!
			if !bytes.Equal(tr0[0].Samples[0].Data, nal4(idr0)) {
				t.Fatalf("seg0 frame0 HEVC param sets not stripped: %x", tr0[0].Samples[0].Data)
			}
			// Verify exact B-frame DTS/CTS reconstruction for all 7 frames in GOP 0.
			wantPTS0 := []int64{0, 300, 100, 200, 600, 400, 500}
			curDTS := int64(tr0[0].BaseMediaDecodeTime)
			for i, s := range tr0[0].Samples {
				gotPTS := curDTS + int64(s.CTSOffset)
				if gotPTS != wantPTS0[i] {
					t.Fatalf("seg0 frame %d: DTS=%d + CTS=%d = %d, want PTS=%d", i, curDTS, s.CTSOffset, gotPTS, wantPTS0[i])
				}
				curDTS += int64(s.Duration)
			}
			if curDTS != 700 {
				t.Fatalf("seg0 total video duration = %d, want 700", curDTS)
			}
			// Verify deterministic audio ownership in [0, 700ms):
			// Must contain 0x01 (0ms), 0x02 (20ms), 0x66 (660ms), AND 0x68 (680ms from Cluster 1),
			// and MUST NOT contain 0x70 (700ms from Cluster 0)!
			wantAudio0 := []byte{0x01, 0x02, 0x66, 0x68}
			if len(tr0[1].Samples) != len(wantAudio0) {
				t.Fatalf("seg0 audio count = %d, want %d", len(tr0[1].Samples), len(wantAudio0))
			}
			for i, tag := range wantAudio0 {
				if tr0[1].Samples[i].Data[1] != tag {
					t.Fatalf("seg0 audio[%d] tag = 0x%02X, want 0x%02X", i, tr0[1].Samples[i].Data[1], tag)
				}
			}

			// Segment 1: [700ms, 1100ms)
			tr1, err := idx.ReadSegment(r, segs[1])
			if err != nil {
				t.Fatalf("ReadSegment[1]: %v", err)
			}
			if tr1[0].BaseMediaDecodeTime != 700 || len(tr1[0].Samples) != 4 || !tr1[0].Samples[0].IsSync {
				t.Fatalf("seg1 video unexpected: bmdt=%d len=%d sync0=%v",
					tr1[0].BaseMediaDecodeTime, len(tr1[0].Samples), tr1[0].Samples[0].IsSync)
			}
			// Must contain 0x70 (700ms from Cluster 0!) and 0x72 (720ms from Cluster 1)!
			wantAudio1 := []byte{0x70, 0x72}
			if len(tr1[1].Samples) != len(wantAudio1) {
				t.Fatalf("seg1 audio count = %d, want %d", len(tr1[1].Samples), len(wantAudio1))
			}
			for i, tag := range wantAudio1 {
				if tr1[1].Samples[i].Data[1] != tag {
					t.Fatalf("seg1 audio[%d] tag = 0x%02X, want 0x%02X", i, tr1[1].Samples[i].Data[1], tag)
				}
			}

			// Mux both segments and validate box structure.
			m0, err := BuildMediaSegment(1, tr0)
			if err != nil {
				t.Fatalf("BuildMediaSegment(1): %v", err)
			}
			parseBoxTree(t, m0)
			m1, err := BuildMediaSegment(2, tr1)
			if err != nil {
				t.Fatalf("BuildMediaSegment(2): %v", err)
			}
			parseBoxTree(t, m1)
		})
	}
}

func TestMKVAC3FrameConfigSynthesis(t *testing.T) {
	infoEl := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 500.0)...,
	))
	audioEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlElem(mkvIDCodecID, []byte("A_AC3")),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 6)...)),
	}, nil))
	tracksEl := ebmlElem(mkvIDTracks, audioEntry)
	c0 := ebmlElem(mkvIDCluster, append(
		ebmlUintElem(mkvIDClusterTimestamp, 0),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, MKVLacingNone, sampleAC3SyncFrame()))...,
	))
	cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
	mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)

	idx, err := IndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), -1, 0)
	if err != nil {
		t.Fatalf("IndexMKV AC3: %v", err)
	}
	if idx.AudioTrack == nil || idx.AudioTrack.Codec != CodecAC3 || len(idx.AudioTrack.CodecConfig) != 3 {
		t.Fatalf("expected synthesized 3-byte dac3, got %+v", idx.AudioTrack)
	}
	initSeg, err := BuildInitSegment(idx.Tracks())
	if err != nil {
		t.Fatalf("BuildInitSegment AC3: %v", err)
	}
	parseBoxTree(t, initSeg)
}

func TestMKVFallbackCases(t *testing.T) {
	infoEl := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 2000.0)...,
	))

	baseVideoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 40_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEG4/ISO/AVC")),
		ebmlElem(mkvIDCodecPrivate, sampleAVCC(4)),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1280), ebmlUintElem(mkvIDPixelHeight, 720)...)),
	}, nil))

	t.Run("missing Cues -> mkv_no_cues", func(t *testing.T) {
		tracksEl := ebmlElem(mkvIDTracks, baseVideoEntry)
		c0 := ebmlElem(mkvIDCluster, append(
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, MKVLacingNone, []byte{0, 0, 0, 2, 0x65, 1}))...,
		))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0}, nil)
		_, err := IndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrFallback{Reason: "mkv_no_cues"}) {
			t.Fatalf("expected mkv_no_cues, got %v", err)
		}
	})

	t.Run("ContentEncodings -> mkv_encrypted", func(t *testing.T) {
		encEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
			ebmlUintElem(mkvIDTrackNumber, 1),
			ebmlUintElem(mkvIDTrackType, 1),
			ebmlElem(mkvIDCodecID, []byte("V_MPEG4/ISO/AVC")),
			ebmlElem(mkvIDCodecPrivate, sampleAVCC(4)),
			ebmlElem(mkvIDContentEncodings, []byte{0x01}),
			ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1280), ebmlUintElem(mkvIDPixelHeight, 720)...)),
		}, nil))
		tracksEl := ebmlElem(mkvIDTracks, encEntry)
		c0 := ebmlElem(mkvIDCluster, ebmlUintElem(mkvIDClusterTimestamp, 0))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)
		_, err := IndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrFallback{Reason: "mkv_encrypted"}) {
			t.Fatalf("expected mkv_encrypted, got %v", err)
		}
	})

	t.Run("B-frame reorder depth > 16 -> mkv_bframe_reorder", func(t *testing.T) {
		tracksEl := ebmlElem(mkvIDTracks, baseVideoEntry)
		// Construct a GOP with reorder depth 17: I(0), P(1800), B(100)..B(1700).
		parts := [][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, MKVLacingNone, []byte{0, 0, 0, 2, 0x65, 1})),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 1800, false, MKVLacingNone, []byte{0, 0, 0, 2, 0x41, 2})),
		}
		for i := 1; i <= 17; i++ {
			parts = append(parts, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, int16(i*100), false, MKVLacingNone, []byte{0, 0, 0, 2, 0x01, byte(i)})))
		}
		c0 := ebmlElem(mkvIDCluster, bytes.Join(parts, nil))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)

		r := bytes.NewReader(mkvBytes)
		idx, err := IndexMKV(r, int64(len(mkvBytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMKV: %v", err)
		}
		_, err = idx.ReadSegment(r, SegmentSpec{StartTicks: 0, EndTicks: 2 * TicksPerSecond})
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrFallback{Reason: "mkv_bframe_reorder"}) {
			t.Fatalf("expected mkv_bframe_reorder, got %v", err)
		}
	})
}

type sparseReaderAt struct {
	chunks []struct {
		off  int64
		data []byte
	}
	size int64
}

func (s *sparseReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= s.size {
		return 0, io.EOF
	}
	n := len(p)
	if off+int64(n) > s.size {
		n = int(s.size - off)
	}
	clear(p[:n])
	for _, c := range s.chunks {
		start := max(off, c.off)
		end := min(off+int64(n), c.off+int64(len(c.data)))
		if start < end {
			copy(p[start-off:end-off], c.data[start-c.off:end-c.off])
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestCapsAndAdditionalEdgeCases(t *testing.T) {
	t.Run("MP4 enca encrypted audio fallback", func(t *testing.T) {
		data := buildSyntheticMP4(1000, 1000, []synthMP4Track{
			{
				handler:    "soun",
				timescale:  48000,
				sampleRate: 48000,
				channels:   2,
				fourCC:     "enca",
				stts:       []mp4STTSEntry{{count: 1, delta: 1024}},
				samples:    [][]byte{{0x01, 0x02}},
			},
		}, nil, nil, 0)
		_, err := IndexMP4(bytes.NewReader(data), int64(len(data)), -1, 0)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrFallback{Reason: "mp4_encrypted"}) {
			t.Fatalf("expected mp4_encrypted for enca, got %v", err)
		}
	})

	t.Run("MP4 2-entry elst empty delay", func(t *testing.T) {
		// Entry 0: empty edit 500ms (movie timescale 1000); Entry 1: mediaTime=0, rate=1.
		elst := newBoxWriter(36)
		elst.u8(0)
		elst.u24(0)
		elst.u32(2)
		elst.u32(500)
		elst.i32(-1)
		elst.i16(1)
		elst.i16(0)
		elst.u32(1000)
		elst.i32(0)
		elst.i16(1)
		elst.i16(0)

		data := buildSyntheticMP4(1000, 1500, []synthMP4Track{
			{
				handler:    "vide",
				timescale:  1000,
				width:      640,
				height:     360,
				fourCC:     "avc1",
				cfgBoxType: "avcC",
				cfgPayload: sampleAVCC(4),
				elst:       elst.bytes(),
				stts:       []mp4STTSEntry{{count: 2, delta: 500}},
				stss:       []uint32{1},
				samples: [][]byte{
					{0, 0, 0, 2, 0x65, 1},
					{0, 0, 0, 2, 0x41, 2},
				},
			},
		}, nil, nil, 0)
		r := bytes.NewReader(data)
		idx, err := IndexMP4(r, int64(len(data)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMP4 2-entry elst: %v", err)
		}
		if idx.Keyframes[0].TimeTicks != 500*(TicksPerSecond/1000) {
			t.Fatalf("keyframe0 TimeTicks = %d, want 500ms", idx.Keyframes[0].TimeTicks)
		}
		tracks, err := idx.ReadSegment(r, SegmentSpec{StartVideoSample: 0, EndVideoSample: 2})
		if err != nil {
			t.Fatalf("ReadSegment 2-entry elst: %v", err)
		}
		if tracks[0].BaseMediaDecodeTime != 500 {
			t.Fatalf("BaseMediaDecodeTime = %d, want 500", tracks[0].BaseMediaDecodeTime)
		}
	})

	t.Run("MP4 moov > 32 MiB cap", func(t *testing.T) {
		var hdr [24]byte
		binary.BigEndian.PutUint32(hdr[0:4], 16)
		copy(hdr[4:8], "ftyp")
		copy(hdr[8:12], "isom")
		// moov box declaring 33 MiB payload
		binary.BigEndian.PutUint32(hdr[16:20], uint32(MaxMP4MoovBytes+1024+8))
		copy(hdr[20:24], "moov")
		sr := &sparseReaderAt{
			chunks: []struct {
				off  int64
				data []byte
			}{{off: 0, data: hdr[:]}},
			size: 16 + MaxMP4MoovBytes + 1024 + 8,
		}
		_, err := IndexMP4(sr, sr.size, 0, -1)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrFallback{Reason: "mp4_moov_too_large"}) {
			t.Fatalf("expected mp4_moov_too_large, got %v", err)
		}
	})

	t.Run("MKV Cues > 8 MiB cap", func(t *testing.T) {
		infoEl := ebmlElem(mkvIDInfo, ebmlUintElem(mkvIDTimestampScale, 1_000_000))
		tracksEl := ebmlElem(mkvIDTracks, ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
			ebmlUintElem(mkvIDTrackNumber, 1),
			ebmlUintElem(mkvIDTrackType, 1),
			ebmlElem(mkvIDCodecID, []byte("V_MPEG4/ISO/AVC")),
			ebmlElem(mkvIDCodecPrivate, sampleAVCC(4)),
			ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 640), ebmlUintElem(mkvIDPixelHeight, 360)...)),
		}, nil)))
		// Cues header declaring 9 MiB size right before Cluster.
		var bigCuesHdr []byte
		bigCuesHdr = binary.BigEndian.AppendUint32(bigCuesHdr, mkvIDCues)
		bigCuesHdr = append(bigCuesHdr, ebmlEncodeSize(uint64(MaxMKVCuesBytes+4096))...)

		prefix := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, bigCuesHdr}, nil)
		sr := &sparseReaderAt{
			chunks: []struct {
				off  int64
				data []byte
			}{{off: 0, data: prefix}},
			size: int64(len(prefix)) + MaxMKVCuesBytes + 4096,
		}
		_, err := IndexMKV(sr, sr.size, 0, -1)
		if !errors.Is(err, ErrUnsupported) || !errors.Is(err, ErrFallback{Reason: "mkv_cues_too_large"}) {
			t.Fatalf("expected mkv_cues_too_large, got %v", err)
		}
	})

	t.Run("MP4 coalesced read enforces 256 KiB chunk cap", func(t *testing.T) {
		// 6 contiguous 64 KiB samples (384 KiB total): must split into 2 ReadAt calls (256 KiB + 128 KiB).
		samples := make([][]byte, 6)
		for i := range samples {
			nal := make([]byte, (64<<10)-4)
			nal[0] = 0x41
			if i == 0 {
				nal[0] = 0x65
			}
			samples[i] = append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
		}
		data := buildSyntheticMP4(1000, 600, []synthMP4Track{
			{
				handler:     "vide",
				timescale:   1000,
				width:       1280,
				height:      720,
				fourCC:      "avc1",
				cfgBoxType:  "avcC",
				cfgPayload:  sampleAVCC(4),
				stts:        []mp4STTSEntry{{count: 6, delta: 100}},
				stss:        []uint32{1},
				samples:     samples,
				chunkStride: 1,
			},
		}, nil, nil, 0)
		idx, err := IndexMP4(bytes.NewReader(data), int64(len(data)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMP4: %v", err)
		}
		cr := &countingReaderAt{r: bytes.NewReader(data)}
		if _, err := idx.ReadSegment(cr, SegmentSpec{StartVideoSample: 0, EndVideoSample: 6}); err != nil {
			t.Fatalf("ReadSegment: %v", err)
		}
		if cr.calls != 2 {
			t.Fatalf("expected 2 coalesced ReadAt calls (256 KiB + 128 KiB), got %d", cr.calls)
		}
	})
}
