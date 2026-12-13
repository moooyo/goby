package cmaf_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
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

func sampleHVCC(profileIDC byte, highTier bool, compat uint32, levelIDC byte, constraint0 byte, nalLenSize int) []byte {
	b := make([]byte, 23)
	b[0] = 1
	b[1] = profileIDC & 0x1F
	if highTier {
		b[1] |= 0x20
	}
	binary.BigEndian.PutUint32(b[2:6], compat)
	b[6] = constraint0
	b[12] = levelIDC
	b[13] = 0xF0
	b[15] = 0xFC
	b[16] = 0xFD
	b[17] = 0xF8
	b[18] = 0xF8
	b[21] = 0x0C | byte((nalLenSize-1)&0x03)
	b[22] = 0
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
	out := make([]byte, 4+4+34)
	copy(out[0:4], "fLaC")
	out[4] = 0x80
	out[7] = 34
	val := (sampleRate << 12) | (uint32(channels-1) << 9) | (uint32(bitDepth-1) << 4)
	binary.BigEndian.PutUint32(out[8+10:8+14], val)
	return out
}

func sampleAC3SyncFrame() []byte {
	frame := make([]byte, 32)
	frame[0] = 0x0B
	frame[1] = 0x77
	frame[4] = 0x1C
	frame[5] = 8 << 3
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
		hdr[1] = 0xF0
	} else {
		hdr[1] = 0xF1
	}
	hdr[2] = 0x50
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

func TestErrFallbackMatchesErrUnsupported(t *testing.T) {
	err := cmaf.ErrFallback{Reason: "mkv_no_cues"}
	if !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatal("expected ErrFallback to match ErrUnsupported via errors.Is")
	}
	if !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_no_cues"}) {
		t.Fatal("expected ErrFallback to match identical Reason")
	}
	if errors.Is(err, cmaf.ErrFallback{Reason: "other_reason"}) {
		t.Fatal("expected ErrFallback not to match a different Reason")
	}
	if err.Error() != "cmaf: unsupported: mkv_no_cues" {
		t.Fatalf("unexpected Error() string: %q", err.Error())
	}
}

func TestCodecStrings(t *testing.T) {
	cases := []struct {
		name string
		cfg  cmaf.TrackConfig
		want string
	}{
		{"H264 High 4.0", cmaf.TrackConfig{Codec: cmaf.CodecH264, CodecConfig: sampleAVCC(4)}, "avc1.640028"},
		{"HEVC Main L93", cmaf.TrackConfig{Codec: cmaf.CodecHEVC, CodecConfig: sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)}, "hvc1.1.6.L93.B0"},
		{"HEVC Main10 H153", cmaf.TrackConfig{Codec: cmaf.CodecHEVC, CodecConfig: sampleHVCC(2, true, 0x20000000, 153, 0x90, 4)}, "hvc1.2.4.H153.90"},
		{"AV1 Main 8-bit", cmaf.TrackConfig{Codec: cmaf.CodecAV1, CodecConfig: sampleAV1C(0, 4, false, false, false)}, "av01.0.04M.08"},
		{"AV1 Main 10-bit High Tier", cmaf.TrackConfig{Codec: cmaf.CodecAV1, CodecConfig: sampleAV1C(0, 8, true, true, false)}, "av01.0.08H.10"},
		{"AAC-LC raw ASC", cmaf.TrackConfig{Codec: cmaf.CodecAAC, CodecConfig: sampleAACASC(2, 3, 2)}, "mp4a.40.2"},
		{"AAC-LC from esds", cmaf.TrackConfig{Codec: cmaf.CodecAAC, CodecConfig: cmaf.BuildESDSPayload(sampleAACASC(2, 3, 2), 0, 0)}, "mp4a.40.2"},
		{"HE-AAC", cmaf.TrackConfig{Codec: cmaf.CodecAAC, CodecConfig: sampleAACASC(5, 6, 2)}, "mp4a.40.5"},
		{"Opus", cmaf.TrackConfig{Codec: cmaf.CodecOpus}, "Opus"},
		{"AC-3", cmaf.TrackConfig{Codec: cmaf.CodecAC3}, "ac-3"},
		{"E-AC-3", cmaf.TrackConfig{Codec: cmaf.CodecEAC3}, "ec-3"},
		{"FLAC", cmaf.TrackConfig{Codec: cmaf.CodecFLAC}, "fLaC"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cmaf.CodecString(tc.cfg)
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

		got, err := cmaf.NormalizeH264Sample(annexB, 0)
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

		got1, err := cmaf.NormalizeH264Sample(avcc1, 1)
		if err != nil {
			t.Fatalf("NormalizeH264Sample(1): %v", err)
		}

		avcc2 := binary.BigEndian.AppendUint16(nil, uint16(len(nal1)))
		avcc2 = append(avcc2, nal1...)
		avcc2 = binary.BigEndian.AppendUint16(avcc2, uint16(len(nal2)))
		avcc2 = append(avcc2, nal2...)

		got2, err := cmaf.NormalizeH264Sample(avcc2, 2)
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
		vps := []byte{32 << 1, 0x01, 0xAA, 0xBB}
		sps := []byte{33 << 1, 0x01, 0xCC, 0xDD}
		pps := []byte{34 << 1, 0x01, 0xEE}
		idr := []byte{19 << 1, 0x01, 0x11, 0x22, 0x33}

		var in []byte
		for _, nal := range [][]byte{vps, sps, pps, idr} {
			in = binary.BigEndian.AppendUint16(in, uint16(len(nal)))
			in = append(in, nal...)
		}
		got, err := cmaf.NormalizeHEVCSample(in, 2)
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
		td := []byte{0x12, 0x00}
		seq := []byte{0x0A, 0x03, 0x01, 0x02, 0x03}
		frm := []byte{0x32, 0x04, 0x09, 0x08, 0x07, 0x06}

		in := append(append(append([]byte(nil), td...), seq...), frm...)
		got, err := cmaf.NormalizeAV1Sample(in)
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

		got7, err := cmaf.StripADTS(adts7)
		if err != nil || !bytes.Equal(got7, raw) {
			t.Fatalf("StripADTS(7) = %x, err=%v, want %x", got7, err, raw)
		}
		got9, err := cmaf.StripADTS(adts9)
		if err != nil || !bytes.Equal(got9, raw) {
			t.Fatalf("StripADTS(9) = %x, err=%v, want %x", got9, err, raw)
		}
		gotRaw, err := cmaf.StripADTS(raw)
		if err != nil || !bytes.Equal(gotRaw, raw) {
			t.Fatalf("StripADTS(raw) = %x, err=%v, want %x", gotRaw, err, raw)
		}
	})

	t.Run("OpusHead LE to dOps BE", func(t *testing.T) {
		mapping := []byte{4, 2, 0, 4, 1, 2, 3, 5}
		head := sampleOpusHead(6, 312, 48000, -256, 1, mapping)
		dops, err := cmaf.OpusHeadToDOps(head)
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
		dfla, err := cmaf.BuildDFLaPayload(cp)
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
	tracks := []cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90000,
			Language:    "eng",
			Width:       1920,
			Height:      1080,
			PixelAspect: [2]uint32{1, 1},
			ColorInfo: &cmaf.ColorInfo{
				ColourPrimaries:         1,
				TransferCharacteristics: 1,
				MatrixCoefficients:      1,
				FullRange:               false,
			},
			CodecConfig: sampleAVCC(2),
		},
		{
			TrackID:     2,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			Language:    "jpn",
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: sampleAACASC(2, 3, 2),
		},
	}

	initSeg, err := cmaf.BuildInitSegment(tracks)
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

	extraInitSets := [][]cmaf.TrackConfig{
		{
			{TrackID: 1, Codec: cmaf.CodecHEVC, Timescale: 90000, Width: 3840, Height: 2160, CodecConfig: sampleHVCC(2, false, 0x20000000, 150, 0xB0, 4)},
			{TrackID: 2, Codec: cmaf.CodecOpus, Timescale: 48000, SampleRate: 48000, Channels: 2, CodecConfig: sampleOpusHead(2, 312, 48000, 0, 0, nil)},
		},
		{
			{TrackID: 1, Codec: cmaf.CodecAV1, Timescale: 90000, Width: 1280, Height: 720, CodecConfig: sampleAV1C(0, 4, false, false, false)},
			{TrackID: 2, Codec: cmaf.CodecAC3, Timescale: 48000, SampleRate: 48000, Channels: 6, CodecConfig: []byte{0x10, 0x3D, 0xC0}},
		},
		{
			{TrackID: 1, Codec: cmaf.CodecEAC3, Timescale: 48000, SampleRate: 48000, Channels: 6, CodecConfig: []byte{0x14, 0x00, 0x20, 0x0E, 0x00}},
			{TrackID: 2, Codec: cmaf.CodecFLAC, Timescale: 48000, SampleRate: 48000, Channels: 2, CodecConfig: sampleFLACCodecPrivate(48000, 2, 16)},
		},
	}
	for i, set := range extraInitSets {
		buf, err := cmaf.BuildInitSegment(set)
		if err != nil {
			t.Fatalf("extraInitSets[%d] BuildInitSegment: %v", i, err)
		}
		parseBoxTree(t, buf)
	}

	v0 := []byte{0x00, 0x00, 0x00, 0x03, 0x65, 0x01, 0x02}
	v1 := []byte{0x00, 0x00, 0x00, 0x02, 0x41, 0x03}
	v2 := []byte{0x00, 0x00, 0x00, 0x04, 0x01, 0x04, 0x05, 0x06}
	a0 := []byte{0xAA, 0xBB, 0xCC}
	a1 := []byte{0xDD, 0xEE, 0xFF, 0x11}

	segBytes, err := cmaf.BuildMediaSegment(7, []cmaf.SegmentTrack{
		{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			BaseMediaDecodeTime: 90000,
			Samples: []cmaf.Sample{
				{Data: v0, Duration: 3000, CTSOffset: 0, IsSync: true},
				{Data: v1, Duration: 3000, CTSOffset: 3000, IsSync: false},
				{Data: v2, Duration: 3000, CTSOffset: -3000, IsSync: false},
			},
		},
		{
			TrackID:             2,
			Codec:               cmaf.CodecAAC,
			BaseMediaDecodeTime: 48000,
			Samples: []cmaf.Sample{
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
	if gotCTS := int32(binary.BigEndian.Uint32(vTRUN.payload[16+2*12+8 : 16+2*12+12])); gotCTS != -3000 {
		t.Fatalf("sample 2 CTSOffset = %d, want -3000", gotCTS)
	}

	aTRUN := findBox(trafs[1].children, "trun")
	aDataOff := int(int32(binary.BigEndian.Uint32(aTRUN.payload[8:12])))
	aStart := moof.offset + aDataOff
	wantABytes := append(append([]byte(nil), a0...), a1...)
	if !bytes.Equal(segBytes[aStart:aStart+len(wantABytes)], wantABytes) {
		t.Fatalf("audio data_offset points to %x, want %x", segBytes[aStart:aStart+len(wantABytes)], wantABytes)
	}
}

type synthMP4Track struct {
	handler     string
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
	chunkStride int
	useCO64     bool
	pasp        [2]uint32
	colr        *cmaf.ColorInfo
	extraSTSD   []byte
}

func buildSyntheticMP4(movieTS uint32, movieDur uint32, tracks []synthMP4Track, extraTopBoxes []byte, extraMoovBoxes []byte, gapBetweenChunks int) []byte {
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
		if len(tr.extraSTSD) > 0 {
			w.raw(tr.extraSTSD)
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
	makeAVCC2 := func(nal []byte) []byte {
		out := binary.BigEndian.AppendUint16(nil, uint16(len(nal)))
		return append(out, nal...)
	}
	vSamplesRaw := [][]byte{
		{0x65, 0x01, 0x02, 0x03},
		{0x41, 0x11, 0x12},
		{0x01, 0x21, 0x22},
		{0x01, 0x31, 0x32},
		{0x65, 0x41, 0x42, 0x43},
		{0x41, 0x51, 0x52},
		{0x01, 0x61, 0x62},
		{0x01, 0x71, 0x72},
	}
	vSamples := make([][]byte, len(vSamplesRaw))
	for i, n := range vSamplesRaw {
		vSamples[i] = makeAVCC2(n)
	}

	aRaw := make([][]byte, 8)
	aSamples := make([][]byte, 8)
	for i := range aRaw {
		aRaw[i] = []byte{0x21, byte(i + 1), 0xAA, 0xBB, 0xCC}
		aSamples[i] = makeADTSFrame(aRaw[i], false)
	}

	elst := newBoxWriter(24)
	elst.u8(0)
	elst.u24(0)
	elst.u32(1)
	elst.u32(2000)
	elst.i32(250)
	elst.i16(1)
	elst.i16(0)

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
			colr:        &cmaf.ColorInfo{ColourPrimaries: 1, TransferCharacteristics: 1, MatrixCoefficients: 1},
		},
		{
			handler:     "soun",
			timescale:   48000,
			sampleRate:  48000,
			channels:    2,
			fourCC:      "mp4a",
			cfgBoxType:  "esds",
			cfgPayload:  cmaf.BuildESDSPayload(sampleAACASC(2, 3, 2), 128000, 128000),
			stts:        []mp4STTSEntry{{count: 8, delta: 12000}},
			samples:     aSamples,
			chunkStride: 2,
		},
	}, nil, nil, 1024)

	r := bytes.NewReader(mp4Bytes)
	idx, err := testIndexMP4(r, int64(len(mp4Bytes)), 0, 1)
	if err != nil {
		t.Fatalf("IndexMP4: %v", err)
	}
	if idx.DurationMS != 2000 {
		t.Fatalf("DurationMS = %d, want 2000", idx.DurationMS)
	}
	if len(idx.Keyframes) != 2 {
		t.Fatalf("Keyframes len = %d, want 2", len(idx.Keyframes))
	}
	if idx.Keyframes[0].TimeMS != 0 || idx.Keyframes[1].TimeMS != 1000 {
		t.Fatalf("unexpected keyframe timestamps: %+v", idx.Keyframes)
	}

	initSeg, err := cmaf.BuildInitSegment(testIndexTracks(idx))
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	parseBoxTree(t, initSeg)

	segs := idx.Segments(1000)
	if len(segs) != 2 {
		t.Fatalf("Segments len = %d, want 2", len(segs))
	}

	totalAudioSeen := 0
	for i, segSpec := range segs {
		cr := &countingReaderAt{r: r}
		segTracks, err := testReadSegment(idx, cr, segSpec)
		if err != nil {
			t.Fatalf("ReadSegment[%d]: %v", i, err)
		}
		if cr.calls > 2 {
			t.Fatalf("expected coalesced ReadAt calls <= 2, got %d", cr.calls)
		}
		if len(segTracks) != 2 || len(segTracks[0].Samples) != 4 || len(segTracks[1].Samples) != 4 {
			t.Fatalf("seg %d unexpected sample counts: %+v", i, segTracks)
		}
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
		if segTracks[0].Samples[0].CTSOffset != 0 || segTracks[0].Samples[2].CTSOffset != -250 {
			t.Fatalf("unexpected CTS offsets after elst priming: %d, %d",
				segTracks[0].Samples[0].CTSOffset, segTracks[0].Samples[2].CTSOffset)
		}

		mseg, err := cmaf.BuildMediaSegment(uint32(i+1), segTracks)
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

	r := bytes.NewReader(mp4Bytes)
	idx, err := testIndexMP4(r, int64(len(mp4Bytes)), 0, -1)
	if err != nil {
		t.Fatalf("IndexMP4: %v", err)
	}

	fullTrk, err := idx.ReadVideoSegment(r, cmaf.SegmentSpec{StartVideoSample: 0, EndVideoSample: n})
	if err != nil {
		t.Fatalf("ReadVideoSegment(full): %v", err)
	}
	if len(fullTrk.Samples) != n {
		t.Fatalf("full segment sample count = %d, want %d", len(fullTrk.Samples), n)
	}

	var wantDTS int64
	for i := 0; i < n; i++ {
		wantCTS := int32(3000)
		if i >= 1500 {
			wantCTS = -1500
		}
		var dur uint32
		switch {
		case i < 1000:
			dur = 3000
		case i < 1700:
			dur = 3003
		default:
			dur = 2997
		}
		if fullTrk.Samples[i].Duration != dur {
			t.Fatalf("sample[%d].Duration = %d, want %d", i, fullTrk.Samples[i].Duration, dur)
		}
		if fullTrk.Samples[i].CTSOffset != wantCTS {
			t.Fatalf("sample[%d].CTSOffset = %d, want %d", i, fullTrk.Samples[i].CTSOffset, wantCTS)
		}
		// Spot-check single-sample checkpoint lookups across all 3 checkpoint buckets
		// (0, 1024, 2048) including exact boundaries and i%137 strides.
		if i%137 == 0 || i == 1023 || i == 1024 || i == 1025 || i == 2047 || i == 2048 || i == 2049 || i == n-1 {
			one, err := idx.ReadVideoSegment(r, cmaf.SegmentSpec{StartVideoSample: i, EndVideoSample: i + 1})
			if err != nil {
				t.Fatalf("ReadVideoSegment(%d): %v", i, err)
			}
			if one.BaseMediaDecodeTime != uint64(wantDTS) {
				t.Fatalf("dtsAt(%d) = %d, want %d", i, one.BaseMediaDecodeTime, wantDTS)
			}
			if one.Samples[0].CTSOffset != wantCTS {
				t.Fatalf("ctsAt(%d) = %d, want %d", i, one.Samples[0].CTSOffset, wantCTS)
			}
		}
		wantDTS += int64(dur)
	}
	// Verify time-based lookup (sampleAtDTS) across checkpoint boundaries.
	for _, sampleIdx := range []int{0, 1024, 1500, 2048} {
		one, err := idx.ReadVideoSegment(r, cmaf.SegmentSpec{StartVideoSample: sampleIdx, EndVideoSample: sampleIdx + 1})
		if err != nil {
			t.Fatalf("ReadVideoSegment(%d): %v", sampleIdx, err)
		}
		startMS := cmaf.RescaleInt64(int64(one.BaseMediaDecodeTime), cmaf.MillisecondsPerSecond, 90000)
		byTime, err := idx.ReadVideoSegment(r, cmaf.SegmentSpec{StartMS: startMS, EndMS: startMS + 100})
		if err != nil {
			t.Fatalf("ReadVideoSegment(time %dms): %v", startMS, err)
		}
		if len(byTime.Samples) == 0 || !bytes.Equal(byTime.Samples[0].Data, samples[sampleIdx]) {
			// Allow 1-sample rounding tolerance when ms -> 90kHz rounds slightly past sampleIdx.
			if len(byTime.Samples) == 0 || (sampleIdx+1 < n && !bytes.Equal(byTime.Samples[0].Data, samples[sampleIdx+1])) {
				t.Fatalf("time seek for sample %d (%dms) landed on unexpected sample", sampleIdx, startMS)
			}
		}
	}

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
	}, nil, nil, 70<<10)

	idxGap, err := testIndexMP4(bytes.NewReader(mp4BigGap), int64(len(mp4BigGap)), 0, -1)
	if err != nil {
		t.Fatalf("IndexMP4 bigGap: %v", err)
	}
	cr := &countingReaderAt{r: bytes.NewReader(mp4BigGap)}
	if _, err := testReadSegment(idxGap, cr, cmaf.SegmentSpec{StartVideoSample: 0, EndVideoSample: 2}); err != nil {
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

	makeBox := func(typ string) []byte {
		w := newBoxWriter(16)
		b := w.beginBox(typ)
		w.u32(0)
		w.endBox(b)
		return w.bytes()
	}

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
		{"fragmented moof", buildSyntheticMP4(1000, 1000, []synthMP4Track{baseTrack}, makeBox("moof"), nil, 0), "mp4_fragmented"},
		{"fragmented mfra", buildSyntheticMP4(1000, 1000, []synthMP4Track{baseTrack}, makeBox("mfra"), nil, 0), "mp4_fragmented"},
		{"fragmented mvex", buildSyntheticMP4(1000, 1000, []synthMP4Track{baseTrack}, nil, makeBox("mvex"), 0), "mp4_fragmented"},
		{
			"encrypted encv",
			func() []byte {
				tr := baseTrack
				tr.fourCC = "encv"
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			"mp4_encrypted",
		},
		{
			"encrypted sinf",
			func() []byte {
				tr := baseTrack
				tr.sinf = true
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			"mp4_encrypted",
		},
		{
			"rotated tkhd",
			func() []byte {
				tr := baseTrack
				tr.rotated = true
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			"mp4_rotated_video",
		},
		{
			"complex 3-entry elst",
			func() []byte {
				tr := baseTrack
				tr.elst = elst3.bytes()
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			"mp4_complex_elst",
		},
		{
			"rate-scaled elst",
			func() []byte {
				tr := baseTrack
				tr.elst = elstRate.bytes()
				return buildSyntheticMP4(1000, 1000, []synthMP4Track{tr}, nil, nil, 0)
			}(),
			"mp4_complex_elst",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := testIndexMP4(bytes.NewReader(tc.data), int64(len(tc.data)), 0, -1)
			if !errors.Is(err, cmaf.ErrUnsupported) {
				t.Fatalf("expected ErrUnsupported, got %v", err)
			}
			if !errors.Is(err, cmaf.ErrFallback{Reason: tc.reason}) {
				t.Fatalf("expected reason %q, got %v", tc.reason, err)
			}
		})
	}
}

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

func makeMKVSimpleBlock(trackNum uint64, relTS int16, keyframe bool, lacing cmaf.MKVLacingMode, payload []byte) []byte {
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
	f0 := bytes.Repeat([]byte{0x11}, 260)
	f1 := bytes.Repeat([]byte{0x22}, 10)
	f2 := bytes.Repeat([]byte{0x33}, 50)
	f3 := bytes.Repeat([]byte{0x44}, 17)

	t.Run("None", func(t *testing.T) {
		raw := makeMKVSimpleBlock(1, 40, true, cmaf.MKVLacingNone, f3)
		blk, err := cmaf.DecodeMKVBlock(raw, true)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(None): %v", err)
		}
		if !blk.Keyframe || blk.TrackNumber != 1 || blk.RelativeTS != 40 || len(blk.Frames) != 1 || !bytes.Equal(blk.Frames[0], f3) {
			t.Fatalf("unexpected decoded None block: %+v", blk)
		}
	})

	t.Run("Xiph", func(t *testing.T) {
		var p []byte
		p = append(p, 3, 0xFF, 5, 10, 50)
		p = append(p, f0...)
		p = append(p, f1...)
		p = append(p, f2...)
		p = append(p, f3...)

		raw := makeMKVSimpleBlock(2, -10, false, cmaf.MKVLacingXiph, p)
		blk, err := cmaf.DecodeMKVBlock(raw, true)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(Xiph): %v", err)
		}
		if blk.RelativeTS != -10 || len(blk.Frames) != 4 ||
			!bytes.Equal(blk.Frames[0], f0) || !bytes.Equal(blk.Frames[1], f1) ||
			!bytes.Equal(blk.Frames[2], f2) || !bytes.Equal(blk.Frames[3], f3) {
			t.Fatalf("Xiph frames mismatch")
		}
	})

	t.Run("Fixed", func(t *testing.T) {
		a := []byte{1, 2, 3, 4}
		b := []byte{5, 6, 7, 8}
		c := []byte{9, 10, 11, 12}
		p := append([]byte{2}, a...)
		p = append(p, b...)
		p = append(p, c...)

		raw := makeMKVSimpleBlock(2, 0, false, cmaf.MKVLacingFixed, p)
		blk, err := cmaf.DecodeMKVBlock(raw, false)
		if err != nil {
			t.Fatalf("DecodeMKVBlock(Fixed): %v", err)
		}
		if len(blk.Frames) != 3 || !bytes.Equal(blk.Frames[0], a) || !bytes.Equal(blk.Frames[1], b) || !bytes.Equal(blk.Frames[2], c) {
			t.Fatalf("Fixed frames mismatch: %+v", blk.Frames)
		}
	})

	t.Run("EBML signed-delta", func(t *testing.T) {
		var p []byte
		p = append(p, 3)
		p = append(p, ebmlEncodeSize(260)...)
		p = append(p, ebmlEncodeSignedVINT(-250)...)
		p = append(p, ebmlEncodeSignedVINT(+40)...)
		p = append(p, f0...)
		p = append(p, f1...)
		p = append(p, f2...)
		p = append(p, f3...)

		raw := makeMKVSimpleBlock(2, 100, false, cmaf.MKVLacingEBML, p)
		blk, err := cmaf.DecodeMKVBlock(raw, true)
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
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	opusHead := sampleOpusHead(2, 312, 48000, 0, 0, nil)

	infoEl := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 1100.0)...,
	))

	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 100_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))

	audioEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 2),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlUintElem(mkvIDDefaultDuration, 20_000_000),
		ebmlElem(mkvIDCodecID, []byte("A_OPUS")),
		ebmlElem(mkvIDCodecPrivate, opusHead),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 2)...)),
	}, nil))

	tracksEl := ebmlElem(mkvIDTracks, append(videoEntry, audioEntry...))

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
	opusPkt := func(tag byte) []byte { return []byte{0x98, tag, 0xEE} }

	c0Body := bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 0),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, nal4(vps, sps, pps, idr0))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 0, true, cmaf.MKVLacingFixed, append(append([]byte{1}, opusPkt(0x01)...), opusPkt(0x02)...))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 300, false, cmaf.MKVLacingNone, nal4(vFrame(0x30)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, cmaf.MKVLacingNone, nal4(vFrame(0x10)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 200, false, cmaf.MKVLacingNone, nal4(vFrame(0x20)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 600, false, cmaf.MKVLacingNone, nal4(vFrame(0x60)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 400, false, cmaf.MKVLacingNone, nal4(vFrame(0x40)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 500, false, cmaf.MKVLacingNone, nal4(vFrame(0x50)))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 660, true, cmaf.MKVLacingNone, opusPkt(0x66))),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 700, true, cmaf.MKVLacingNone, opusPkt(0x70))),
	}, nil)
	cluster0 := ebmlElem(mkvIDCluster, c0Body)

	idr1 := []byte{19 << 1, 0x01, 0x77}
	bgKey := ebmlElem(mkvIDBlockGroup, ebmlElem(mkvIDBlock, makeMKVSimpleBlock(1, 0, false, cmaf.MKVLacingNone, nal4(idr1))))
	bgNonKey := func(rel int16, id byte) []byte {
		return ebmlElem(mkvIDBlockGroup, append(
			ebmlElem(mkvIDBlock, makeMKVSimpleBlock(1, rel, false, cmaf.MKVLacingNone, nal4(vFrame(id)))),
			ebmlUintElem(mkvIDReferenceBlock, 1)...,
		))
	}
	c1Body := bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 700),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, -20, true, cmaf.MKVLacingNone, opusPkt(0x68))),
		bgKey,
		bgNonKey(300, 0xA0),
		bgNonKey(100, 0x80),
		bgNonKey(200, 0x90),
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 20, true, cmaf.MKVLacingNone, opusPkt(0x72))),
	}, nil)
	cluster1 := ebmlElem(mkvIDCluster, c1Body)

	for _, useSeekHead := range []bool{true, false} {
		name := "trailing_cues_discovery"
		if useSeekHead {
			name = "seekhead_cues"
		}
		t.Run(name, func(t *testing.T) {
			var segBody []byte
			var c0Off, c1Off uint64
			if useSeekHead {
				placeholderSH := ebmlElem(mkvIDSeekHead, make([]byte, 32))
				c0Off = uint64(len(placeholderSH) + len(infoEl) + len(tracksEl))
				c1Off = c0Off + uint64(len(cluster0))
				cuesOff := c1Off + uint64(len(cluster1))
				cuesEl := ebmlElem(mkvIDCues, append(
					makeMKVCuePoint(0, 1, c0Off),
					makeMKVCuePoint(700, 1, c1Off)...,
				))
				realSH := ebmlElem(mkvIDSeekHead, makeMKVSeek(mkvIDCues, cuesOff))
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

			idx, err := testIndexMKV(r, int64(len(mkvBytes)), 0, 1)
			if err != nil {
				t.Fatalf("IndexMKV: %v", err)
			}
			if idx.DurationMS != 1100 {
				t.Fatalf("DurationMS = %d, want 1100", idx.DurationMS)
			}
			if len(idx.Keyframes) != 2 {
				t.Fatalf("Keyframes = %d, want 2", len(idx.Keyframes))
			}

			initSeg, err := cmaf.BuildInitSegment(testIndexTracks(idx))
			if err != nil {
				t.Fatalf("BuildInitSegment: %v", err)
			}
			parseBoxTree(t, initSeg)

			segs := idx.Segments(500)
			if len(segs) != 2 {
				t.Fatalf("Segments = %d, want 2", len(segs))
			}

			tr0, err := testReadSegment(idx, r, segs[0])
			if err != nil {
				t.Fatalf("ReadSegment[0]: %v", err)
			}
			if len(tr0) != 2 || len(tr0[0].Samples) != 7 {
				t.Fatalf("seg0 unexpected tracks/video count: %d / %d", len(tr0), len(tr0[0].Samples))
			}
			if !bytes.Equal(tr0[0].Samples[0].Data, nal4(idr0)) {
				t.Fatalf("seg0 frame0 HEVC param sets not stripped: %x", tr0[0].Samples[0].Data)
			}
			wantPTS0 := []int64{0, 300, 100, 200, 600, 400, 500}
			curDTS := int64(tr0[0].BaseMediaDecodeTime)
			for i, s := range tr0[0].Samples {
				if s.CTSOffset < 0 {
					t.Fatalf("seg0 frame %d has negative CTSOffset=%d (DTS=%d > PTS=%d)", i, s.CTSOffset, curDTS, curDTS+int64(s.CTSOffset))
				}
				gotPTS := curDTS + int64(s.CTSOffset)
				if gotPTS != wantPTS0[i] {
					t.Fatalf("seg0 frame %d: DTS=%d + CTS=%d = %d, want PTS=%d", i, curDTS, s.CTSOffset, gotPTS, wantPTS0[i])
				}
				curDTS += int64(s.Duration)
			}
			if curDTS != 600 {
				t.Fatalf("seg0 end video DTS = %d, want 600 (reorder-shifted to match seg1 tfdt)", curDTS)
			}
			wantAudio0 := []byte{0x01, 0x02, 0x66, 0x68}
			if len(tr0[1].Samples) != len(wantAudio0) {
				t.Fatalf("seg0 audio count = %d, want %d", len(tr0[1].Samples), len(wantAudio0))
			}
			for i, tag := range wantAudio0 {
				if tr0[1].Samples[i].Data[1] != tag {
					t.Fatalf("seg0 audio[%d] tag = 0x%02X, want 0x%02X", i, tr0[1].Samples[i].Data[1], tag)
				}
			}

			tr1, err := testReadSegment(idx, r, segs[1])
			if err != nil {
				t.Fatalf("ReadSegment[1]: %v", err)
			}
			if tr1[0].BaseMediaDecodeTime != uint64(curDTS) || len(tr1[0].Samples) != 4 || !tr1[0].Samples[0].IsSync {
				t.Fatalf("seg1 video unexpected: bmdt=%d (want %d) len=%d sync0=%v",
					tr1[0].BaseMediaDecodeTime, curDTS, len(tr1[0].Samples), tr1[0].Samples[0].IsSync)
			}
			wantPTS1 := []int64{700, 1000, 800, 900}
			curDTS1 := int64(tr1[0].BaseMediaDecodeTime)
			for i, s := range tr1[0].Samples {
				if s.CTSOffset < 0 {
					t.Fatalf("seg1 frame %d has negative CTSOffset=%d", i, s.CTSOffset)
				}
				if gotPTS := curDTS1 + int64(s.CTSOffset); gotPTS != wantPTS1[i] {
					t.Fatalf("seg1 frame %d: DTS=%d + CTS=%d = %d, want PTS=%d", i, curDTS1, s.CTSOffset, gotPTS, wantPTS1[i])
				}
				curDTS1 += int64(s.Duration)
			}
			wantAudio1 := []byte{0x70, 0x72}
			if len(tr1[1].Samples) != len(wantAudio1) {
				t.Fatalf("seg1 audio count = %d, want %d", len(tr1[1].Samples), len(wantAudio1))
			}
			for i, tag := range wantAudio1 {
				if tr1[1].Samples[i].Data[1] != tag {
					t.Fatalf("seg1 audio[%d] tag = 0x%02X, want 0x%02X", i, tr1[1].Samples[i].Data[1], tag)
				}
			}

			m0, err := cmaf.BuildMediaSegment(1, tr0)
			if err != nil {
				t.Fatalf("BuildMediaSegment(1): %v", err)
			}
			m0Tree := parseBoxTree(t, m0)
			m0Trun := findBox(findAllBoxes(findBox(m0Tree, "moof").children, "traf")[0].children, "trun")
			if m0Trun == nil || m0Trun.payload[0] != 0 {
				t.Fatalf("seg0 video trun expected v0 (non-negative CTO), got %v", m0Trun)
			}
			m1, err := cmaf.BuildMediaSegment(2, tr1)
			if err != nil {
				t.Fatalf("BuildMediaSegment(2): %v", err)
			}
			m1Tree := parseBoxTree(t, m1)
			m1Trun := findBox(findAllBoxes(findBox(m1Tree, "moof").children, "traf")[0].children, "trun")
			if m1Trun == nil || m1Trun.payload[0] != 0 {
				t.Fatalf("seg1 video trun expected v0 (non-negative CTO), got %v", m1Trun)
			}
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
		ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, sampleAC3SyncFrame()))...,
	))
	cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
	mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)

	idx, err := testIndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), -1, 0)
	if err != nil {
		t.Fatalf("IndexMKV AC3: %v", err)
	}
	if len(idx.AudioTracks) == 0 || idx.AudioTracks[0].Config.Codec != cmaf.CodecAC3 || len(idx.AudioTracks[0].Config.CodecConfig) != 3 {
		t.Fatalf("expected synthesized 3-byte dac3, got %+v", idx.AudioTracks)
	}
	initSeg, err := cmaf.BuildInitSegment(testIndexTracks(idx))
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
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, []byte{0, 0, 0, 2, 0x65, 1}))...,
		))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0}, nil)
		_, err := testIndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_no_cues"}) {
			t.Fatalf("expected mkv_no_cues, got %v", err)
		}
	})

	t.Run("ContentEncodings malformed -> mkv_encrypted", func(t *testing.T) {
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
		_, err := testIndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_encrypted"}) {
			t.Fatalf("expected mkv_encrypted, got %v", err)
		}
	})

	t.Run("ContentEncryption 0x5035 -> mkv_encrypted", func(t *testing.T) {
		ce := ebmlElem(mkvIDContentEncoding, bytes.Join([][]byte{
			ebmlUintElem(mkvIDContentEncodingType, 1),
			ebmlElem(mkvIDContentEncryption, ebmlUintElem(0x47E1, 5)),
		}, nil))
		encEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
			ebmlUintElem(mkvIDTrackNumber, 1),
			ebmlUintElem(mkvIDTrackType, 1),
			ebmlElem(mkvIDCodecID, []byte("V_MPEG4/ISO/AVC")),
			ebmlElem(mkvIDCodecPrivate, sampleAVCC(4)),
			ebmlElem(mkvIDContentEncodings, ce),
			ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1280), ebmlUintElem(mkvIDPixelHeight, 720)...)),
		}, nil))
		tracksEl := ebmlElem(mkvIDTracks, encEntry)
		c0 := ebmlElem(mkvIDCluster, ebmlUintElem(mkvIDClusterTimestamp, 0))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)
		_, err := testIndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_encrypted"}) {
			t.Fatalf("expected mkv_encrypted, got %v", err)
		}
	})

	t.Run("ContentCompression 0x5034 header removal -> mkv_compressed_track", func(t *testing.T) {
		ce := ebmlElem(mkvIDContentEncoding, bytes.Join([][]byte{
			ebmlUintElem(mkvIDContentEncodingType, 0),
			ebmlElem(mkvIDContentCompression, append(ebmlUintElem(0x4254, 3), ebmlElem(0x4255, []byte{0x00, 0x00, 0x01})...)),
		}, nil))
		compEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
			ebmlUintElem(mkvIDTrackNumber, 1),
			ebmlUintElem(mkvIDTrackType, 1),
			ebmlElem(mkvIDCodecID, []byte("V_MPEG4/ISO/AVC")),
			ebmlElem(mkvIDCodecPrivate, sampleAVCC(4)),
			ebmlElem(mkvIDContentEncodings, ce),
			ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1280), ebmlUintElem(mkvIDPixelHeight, 720)...)),
		}, nil))
		tracksEl := ebmlElem(mkvIDTracks, compEntry)
		c0 := ebmlElem(mkvIDCluster, ebmlUintElem(mkvIDClusterTimestamp, 0))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)
		_, err := testIndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_compressed_track"}) {
			t.Fatalf("expected mkv_compressed_track, got %v", err)
		}
	})

	t.Run("B-frame reorder depth > 16 -> mkv_bframe_reorder", func(t *testing.T) {
		tracksEl := ebmlElem(mkvIDTracks, baseVideoEntry)
		parts := [][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, []byte{0, 0, 0, 2, 0x65, 1})),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 1800, false, cmaf.MKVLacingNone, []byte{0, 0, 0, 2, 0x41, 2})),
		}
		for i := 1; i <= 17; i++ {
			parts = append(parts, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, int16(i*100), false, cmaf.MKVLacingNone, []byte{0, 0, 0, 2, 0x01, byte(i)})))
		}
		c0 := ebmlElem(mkvIDCluster, bytes.Join(parts, nil))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)

		r := bytes.NewReader(mkvBytes)
		idx, err := testIndexMKV(r, int64(len(mkvBytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMKV: %v", err)
		}
		_, err = testReadSegment(idx, r, cmaf.SegmentSpec{StartMS: 0, EndMS: 2000})
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_bframe_reorder"}) {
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
		_, err := testIndexMP4(bytes.NewReader(data), int64(len(data)), -1, 0)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mp4_encrypted"}) {
			t.Fatalf("expected mp4_encrypted for enca, got %v", err)
		}
	})

	t.Run("MP4 2-entry elst empty delay", func(t *testing.T) {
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
		idx, err := testIndexMP4(r, int64(len(data)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMP4 2-entry elst: %v", err)
		}
		if idx.Keyframes[0].TimeMS != 500 {
			t.Fatalf("keyframe0 TimeMS = %d, want 500", idx.Keyframes[0].TimeMS)
		}
		tracks, err := testReadSegment(idx, r, cmaf.SegmentSpec{StartVideoSample: 0, EndVideoSample: 2})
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
		binary.BigEndian.PutUint32(hdr[16:20], uint32(cmaf.MaxMP4MoovBytes+1024+8))
		copy(hdr[20:24], "moov")
		sr := &sparseReaderAt{
			chunks: []struct {
				off  int64
				data []byte
			}{{off: 0, data: hdr[:]}},
			size: 16 + cmaf.MaxMP4MoovBytes + 1024 + 8,
		}
		_, err := testIndexMP4(sr, sr.size, 0, -1)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mp4_moov_too_large"}) {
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
		var bigCuesHdr []byte
		bigCuesHdr = binary.BigEndian.AppendUint32(bigCuesHdr, mkvIDCues)
		bigCuesHdr = append(bigCuesHdr, ebmlEncodeSize(uint64(cmaf.MaxMKVCuesBytes+4096))...)

		prefix := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, bigCuesHdr}, nil)
		sr := &sparseReaderAt{
			chunks: []struct {
				off  int64
				data []byte
			}{{off: 0, data: prefix}},
			size: int64(len(prefix)) + cmaf.MaxMKVCuesBytes + 4096,
		}
		_, err := testIndexMKV(sr, sr.size, 0, -1)
		if !errors.Is(err, cmaf.ErrUnsupported) || !errors.Is(err, cmaf.ErrFallback{Reason: "mkv_cues_too_large"}) {
			t.Fatalf("expected mkv_cues_too_large, got %v", err)
		}
	})

	t.Run("MP4 coalesced read enforces 256 KiB chunk cap", func(t *testing.T) {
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
		idx, err := testIndexMP4(bytes.NewReader(data), int64(len(data)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMP4: %v", err)
		}
		cr := &countingReaderAt{r: bytes.NewReader(data)}
		if _, err := testReadSegment(idx, cr, cmaf.SegmentSpec{StartVideoSample: 0, EndVideoSample: 6}); err != nil {
			t.Fatalf("ReadSegment: %v", err)
		}
		if cr.calls != 2 {
			t.Fatalf("expected 2 coalesced ReadAt calls (256 KiB + 128 KiB), got %d", cr.calls)
		}
	})
}

func TestMKVBFramePyramidAndOpenGOPSlicing(t *testing.T) {
	nal4 := func(tag byte, isIDR bool) []byte {
		nalType := byte(1 << 1)
		if isIDR {
			nalType = byte(19 << 1)
		}
		nal := []byte{nalType, 0x01, tag}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	infoEl := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 1100.0)...,
	))
	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 100_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))
	tracksEl := ebmlElem(mkvIDTracks, videoEntry)

	t.Run("open_gop_leading_bframes_preserved_and_cts_non_negative", func(t *testing.T) {
		// Cluster 0: I(0), P(300), B(100), B(200), P(400)
		c0 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, nal4(0x00, true))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 300, false, cmaf.MKVLacingNone, nal4(0x03, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, cmaf.MKVLacingNone, nal4(0x01, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 200, false, cmaf.MKVLacingNone, nal4(0x02, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 400, false, cmaf.MKVLacingNone, nal4(0x04, false))),
		}, nil))
		// Cluster 1 (Open-GOP): I(700), B(500), B(600), P(1000), B(800), B(900)
		// Leading B(500) and B(600) have PTS < Cluster 1's keyframe PTS (700) and MUST stay in seg 1!
		c1 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 700),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, nal4(0x07, true))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, -200, false, cmaf.MKVLacingNone, nal4(0x05, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, -100, false, cmaf.MKVLacingNone, nal4(0x06, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 300, false, cmaf.MKVLacingNone, nal4(0x0A, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, cmaf.MKVLacingNone, nal4(0x08, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 200, false, cmaf.MKVLacingNone, nal4(0x09, false))),
		}, nil))

		c0Off := uint64(len(infoEl) + len(tracksEl))
		c1Off := c0Off + uint64(len(c0))
		cuesEl := ebmlElem(mkvIDCues, append(makeMKVCuePoint(0, 1, c0Off), makeMKVCuePoint(700, 1, c1Off)...))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, c1, cuesEl}, nil)

		r := bytes.NewReader(mkvBytes)
		idx, err := testIndexMKV(r, int64(len(mkvBytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMKV: %v", err)
		}
		segs := idx.Segments(500)
		if len(segs) != 2 {
			t.Fatalf("Segments len = %d, want 2", len(segs))
		}

		tr0, err := testReadSegment(idx, r, segs[0])
		if err != nil {
			t.Fatalf("ReadSegment[0]: %v", err)
		}
		wantPTS0 := []int64{0, 300, 100, 200, 400}
		if len(tr0[0].Samples) != len(wantPTS0) {
			t.Fatalf("seg0 sample count = %d, want %d", len(tr0[0].Samples), len(wantPTS0))
		}
		dts0 := int64(tr0[0].BaseMediaDecodeTime)
		for i, s := range tr0[0].Samples {
			if s.CTSOffset < 0 {
				t.Fatalf("seg0 sample %d negative CTS=%d", i, s.CTSOffset)
			}
			if got := dts0 + int64(s.CTSOffset); got != wantPTS0[i] {
				t.Fatalf("seg0 sample %d PTS=%d, want %d", i, got, wantPTS0[i])
			}
			dts0 += int64(s.Duration)
		}

		tr1, err := testReadSegment(idx, r, segs[1])
		if err != nil {
			t.Fatalf("ReadSegment[1]: %v", err)
		}
		wantPTS1 := []int64{700, 500, 600, 1000, 800, 900}
		if len(tr1[0].Samples) != len(wantPTS1) {
			t.Fatalf("seg1 sample count = %d, want %d (open-GOP leading B-frames must not be dropped)", len(tr1[0].Samples), len(wantPTS1))
		}
		if tr1[0].BaseMediaDecodeTime != uint64(dts0) {
			t.Fatalf("open-GOP tfdt discontinuity: seg0 endDTS=%d, seg1 baseDTS=%d", dts0, tr1[0].BaseMediaDecodeTime)
		}
		dts1 := int64(tr1[0].BaseMediaDecodeTime)
		for i, s := range tr1[0].Samples {
			if s.CTSOffset < 0 {
				t.Fatalf("seg1 sample %d negative CTS=%d", i, s.CTSOffset)
			}
			if got := dts1 + int64(s.CTSOffset); got != wantPTS1[i] {
				t.Fatalf("seg1 sample %d PTS=%d, want %d", i, got, wantPTS1[i])
			}
			dts1 += int64(s.Duration)
		}
	})

	t.Run("trailing_non_keyframe_in_next_cluster_belongs_to_prev_gop", func(t *testing.T) {
		// Cluster 0 has I(0), P(300), B(100); Cluster 1 starts with B(200) before I(400), P(500).
		c0 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, nal4(0x00, true))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 300, false, cmaf.MKVLacingNone, nal4(0x03, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, cmaf.MKVLacingNone, nal4(0x01, false))),
		}, nil))
		c1 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 400),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, -200, false, cmaf.MKVLacingNone, nal4(0x02, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, nal4(0x04, true))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, cmaf.MKVLacingNone, nal4(0x05, false))),
		}, nil))

		c0Off := uint64(len(infoEl) + len(tracksEl))
		c1Off := c0Off + uint64(len(c0))
		cuesEl := ebmlElem(mkvIDCues, append(makeMKVCuePoint(0, 1, c0Off), makeMKVCuePoint(400, 1, c1Off)...))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, c1, cuesEl}, nil)

		r := bytes.NewReader(mkvBytes)
		idx, err := testIndexMKV(r, int64(len(mkvBytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMKV: %v", err)
		}
		segs := idx.Segments(300)
		if len(segs) != 2 {
			t.Fatalf("Segments len = %d, want 2", len(segs))
		}
		tr0, err := testReadSegment(idx, r, segs[0])
		if err != nil {
			t.Fatalf("ReadSegment[0]: %v", err)
		}
		if len(tr0[0].Samples) != 4 {
			t.Fatalf("seg0 sample count = %d, want 4 (including trailing B(200) from cluster 1)", len(tr0[0].Samples))
		}
		tr1, err := testReadSegment(idx, r, segs[1])
		if err != nil {
			t.Fatalf("ReadSegment[1]: %v", err)
		}
		if len(tr1[0].Samples) != 2 || !tr1[0].Samples[0].IsSync {
			t.Fatalf("seg1 expected 2 samples starting at keyframe, got len=%d sync0=%v", len(tr1[0].Samples), tr1[0].Samples[0].IsSync)
		}
	})

	t.Run("multi_gop_segment_with_b_pyramid_depth_2", func(t *testing.T) {
		// GOP 0: ordered I(0), P(100); GOP 1: B-pyramid I(200), P(600), B(400), B(300), B(500)
		c0 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, nal4(0x00, true))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 100, false, cmaf.MKVLacingNone, nal4(0x01, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 200, true, cmaf.MKVLacingNone, nal4(0x02, true))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 600, false, cmaf.MKVLacingNone, nal4(0x06, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 400, false, cmaf.MKVLacingNone, nal4(0x04, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 300, false, cmaf.MKVLacingNone, nal4(0x03, false))),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 500, false, cmaf.MKVLacingNone, nal4(0x05, false))),
		}, nil))
		c0Off := uint64(len(infoEl) + len(tracksEl))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, c0Off))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)

		r := bytes.NewReader(mkvBytes)
		idx, err := testIndexMKV(r, int64(len(mkvBytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMKV: %v", err)
		}
		tr, err := testReadSegment(idx, r, cmaf.SegmentSpec{StartMS: 0, EndMS: 1100, StartCueIndex: 0, EndCueIndex: 1})
		if err != nil {
			t.Fatalf("ReadSegment: %v", err)
		}
		wantPTS := []int64{0, 100, 200, 600, 400, 300, 500}
		if len(tr[0].Samples) != len(wantPTS) {
			t.Fatalf("sample count = %d, want %d", len(tr[0].Samples), len(wantPTS))
		}
		curDTS := int64(tr[0].BaseMediaDecodeTime)
		prevDTS := int64(-1)
		for i, s := range tr[0].Samples {
			if s.CTSOffset < 0 {
				t.Fatalf("sample %d negative CTS=%d", i, s.CTSOffset)
			}
			if curDTS <= prevDTS {
				t.Fatalf("sample %d non-monotonic DTS=%d <= prev=%d", i, curDTS, prevDTS)
			}
			if got := curDTS + int64(s.CTSOffset); got != wantPTS[i] {
				t.Fatalf("sample %d PTS=%d, want %d (DTS=%d CTS=%d)", i, got, wantPTS[i], curDTS, s.CTSOffset)
			}
			prevDTS = curDTS
			curDTS += int64(s.Duration)
		}
	})
}

func TestCMAFHDR10AndDolbyVisionPreservation(t *testing.T) {
	makeBox := func(typ string, payload []byte) []byte {
		w := newBoxWriter(8 + len(payload))
		b := w.beginBox(typ)
		w.raw(payload)
		w.endBox(b)
		return w.bytes()
	}

	// Build deterministic 24-byte mdcv (Display P3 / 1000 nits) and 4-byte clli (1000 / 400).
	mdcvPayload := make([]byte, 24)
	binary.BigEndian.PutUint16(mdcvPayload[0:2], 13250)      // Gx = 0.265
	binary.BigEndian.PutUint16(mdcvPayload[2:4], 34500)      // Gy = 0.690
	binary.BigEndian.PutUint16(mdcvPayload[4:6], 7500)       // Bx = 0.150
	binary.BigEndian.PutUint16(mdcvPayload[6:8], 3000)       // By = 0.060
	binary.BigEndian.PutUint16(mdcvPayload[8:10], 34000)     // Rx = 0.680
	binary.BigEndian.PutUint16(mdcvPayload[10:12], 16000)    // Ry = 0.320
	binary.BigEndian.PutUint16(mdcvPayload[12:14], 15635)    // Wx = 0.3127
	binary.BigEndian.PutUint16(mdcvPayload[14:16], 16450)    // Wy = 0.3290
	binary.BigEndian.PutUint32(mdcvPayload[16:20], 10000000) // Lmax = 1000 cd/m^2
	binary.BigEndian.PutUint32(mdcvPayload[20:24], 50)       // Lmin = 0.005 cd/m^2

	clliPayload := []byte{0x03, 0xE8, 0x01, 0x90} // MaxCLL=1000, MaxFALL=400

	// Build 24-byte DOVIDecoderConfigurationRecord for Profile 5, Level 6 (dvh1.05.06).
	makeDVConfig := func(profile, level byte) []byte {
		b := make([]byte, 24)
		b[0] = 1
		b[1] = 0
		b[2] = (profile << 1) | ((level >> 5) & 0x01)
		b[3] = ((level & 0x1F) << 3) | 0x05 // rpu=1, el=0, bl=1
		return b
	}

	extractVideoSTSDChildren := func(t *testing.T, initSeg []byte) (entryType string, children map[string][]byte) {
		t.Helper()
		top := parseBoxTree(t, initSeg)
		moov := findBox(top, "moov")
		trak := findBox(moov.children, "trak")
		stbl := findBox(findBox(findBox(trak.children, "mdia").children, "minf").children, "stbl")
		stsd := findBox(stbl.children, "stsd")
		if stsd == nil || len(stsd.payload) < 16 {
			t.Fatal("missing stsd in init segment")
		}
		entrySize := int(binary.BigEndian.Uint32(stsd.payload[8:12]))
		entryType = string(stsd.payload[12:16])
		entryPayload := stsd.payload[16 : 8+entrySize]
		children = make(map[string][]byte)
		if err := walkMP4Boxes(entryPayload[78:], func(box mp4Box) error {
			children[box.typ] = append([]byte(nil), box.payload...)
			return nil
		}); err != nil {
			t.Fatalf("walk video sample entry children: %v", err)
		}
		return entryType, children
	}

	t.Run("MP4 HDR10 + DV Profile 8.1 hvc1 preserves mdcv clli dvvC", func(t *testing.T) {
		dv8 := makeDVConfig(8, 6)
		extra := bytes.Join([][]byte{
			makeBox("mdcv", mdcvPayload),
			makeBox("clli", clliPayload),
			makeBox("dvvC", dv8),
		}, nil)
		mp4Bytes := buildSyntheticMP4(1000, 1000, []synthMP4Track{
			{
				handler:    "vide",
				timescale:  90000,
				width:      3840,
				height:     2160,
				fourCC:     "hvc1",
				cfgBoxType: "hvcC",
				cfgPayload: sampleHVCC(2, true, 0x20000000, 150, 0x90, 4),
				colr:       &cmaf.ColorInfo{ColourPrimaries: 9, TransferCharacteristics: 16, MatrixCoefficients: 9},
				extraSTSD:  extra,
				stts:       []mp4STTSEntry{{count: 1, delta: 3750}},
				stss:       []uint32{1},
				samples:    [][]byte{{0, 0, 0, 3, 19 << 1, 0x01, 0x10}},
			},
		}, nil, nil, 0)

		idx, err := testIndexMP4(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMP4 HDR10+DV: %v", err)
		}
		initSeg, err := cmaf.BuildInitSegment(testIndexTracks(idx))
		if err != nil {
			t.Fatalf("BuildInitSegment HDR10+DV: %v", err)
		}
		entryType, children := extractVideoSTSDChildren(t, initSeg)
		if entryType != "hvc1" {
			t.Fatalf("entryType = %q, want hvc1", entryType)
		}
		if !bytes.Equal(children["mdcv"], mdcvPayload) {
			t.Fatalf("mdcv mismatch: got %x want %x", children["mdcv"], mdcvPayload)
		}
		if !bytes.Equal(children["clli"], clliPayload) {
			t.Fatalf("clli mismatch: got %x want %x", children["clli"], clliPayload)
		}
		if !bytes.Equal(children["dvvC"], dv8) {
			t.Fatalf("dvvC mismatch: got %x want %x", children["dvvC"], dv8)
		}
		if len(children["colr"]) == 0 {
			t.Fatal("missing colr box")
		}
	})

	for _, tc := range []struct {
		name          string
		fourCC        string
		wantEntryType string
		cfgBoxType    string
		cfgPayload    []byte
		dvBoxType     string
		dvProfile     byte
		dvLevel       byte
		wantCodecStr  string
		sample        []byte
	}{
		{
			name:          "MP4 dvh1 + dvcC",
			fourCC:        "dvh1",
			wantEntryType: "dvh1",
			cfgBoxType:    "hvcC",
			cfgPayload:    sampleHVCC(2, true, 0x20000000, 150, 0x90, 4),
			dvBoxType:     "dvcC",
			dvProfile:     5,
			dvLevel:       6,
			wantCodecStr:  "dvh1.05.06",
			sample:        []byte{0, 0, 0, 3, 19 << 1, 0x01, 0x10},
		},
		{
			name:          "MP4 dvhe + dvcC normalized to dvh1",
			fourCC:        "dvhe",
			wantEntryType: "dvh1",
			cfgBoxType:    "hvcC",
			cfgPayload:    sampleHVCC(2, true, 0x20000000, 150, 0x90, 4),
			dvBoxType:     "dvcC",
			dvProfile:     5,
			dvLevel:       9,
			wantCodecStr:  "dvh1.05.09",
			sample:        []byte{0, 0, 0, 3, 19 << 1, 0x01, 0x10},
		},
		{
			name:          "MP4 dav1 + dvvC",
			fourCC:        "dav1",
			wantEntryType: "dav1",
			cfgBoxType:    "av1C",
			cfgPayload:    sampleAV1C(0, 8, false, true, false),
			dvBoxType:     "dvvC",
			dvProfile:     10,
			dvLevel:       6,
			wantCodecStr:  "dav1.10.06",
			sample:        []byte{0x0A, 0x02, 0xAA, 0xBB},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dvCfg := makeDVConfig(tc.dvProfile, tc.dvLevel)
			mp4Bytes := buildSyntheticMP4(1000, 1000, []synthMP4Track{
				{
					handler:    "vide",
					timescale:  90000,
					width:      3840,
					height:     2160,
					fourCC:     tc.fourCC,
					cfgBoxType: tc.cfgBoxType,
					cfgPayload: tc.cfgPayload,
					extraSTSD:  makeBox(tc.dvBoxType, dvCfg),
					stts:       []mp4STTSEntry{{count: 1, delta: 3750}},
					stss:       []uint32{1},
					samples:    [][]byte{tc.sample},
				},
			}, nil, nil, 0)

			idx, err := testIndexMP4(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)), 0, -1)
			if err != nil {
				t.Fatalf("testIndexMP4(%s): %v", tc.fourCC, err)
			}
			gotCodecStr, err := cmaf.CodecString(*idx.VideoTrack)
			if err != nil || gotCodecStr != tc.wantCodecStr {
				t.Fatalf("CodecString = %q (err=%v), want %q", gotCodecStr, err, tc.wantCodecStr)
			}
			initSeg, err := cmaf.BuildInitSegment(testIndexTracks(idx))
			if err != nil {
				t.Fatalf("BuildInitSegment(%s): %v", tc.fourCC, err)
			}
			entryType, children := extractVideoSTSDChildren(t, initSeg)
			if entryType != tc.wantEntryType {
				t.Fatalf("entryType = %q, want %q", entryType, tc.wantEntryType)
			}
			if !bytes.Equal(children[tc.dvBoxType], dvCfg) {
				t.Fatalf("%s payload mismatch: got %x want %x", tc.dvBoxType, children[tc.dvBoxType], dvCfg)
			}
		})
	}

	t.Run("MKV Colour MasteringMetadata MaxCLL MaxFALL and BlockAdditionMapping dvvC", func(t *testing.T) {
		dv8 := makeDVConfig(8, 6)
		infoEl := ebmlElem(mkvIDInfo, append(
			ebmlUintElem(mkvIDTimestampScale, 1_000_000),
			ebmlFloat64Elem(mkvIDDuration, 1000.0)...,
		))
		masteringEl := ebmlElem(mkvIDMasteringMetadata, bytes.Join([][]byte{
			ebmlFloat64Elem(mkvIDPrimaryRX, 0.680),
			ebmlFloat64Elem(mkvIDPrimaryRY, 0.320),
			ebmlFloat64Elem(mkvIDPrimaryGX, 0.265),
			ebmlFloat64Elem(mkvIDPrimaryGY, 0.690),
			ebmlFloat64Elem(mkvIDPrimaryBX, 0.150),
			ebmlFloat64Elem(mkvIDPrimaryBY, 0.060),
			ebmlFloat64Elem(mkvIDWhitePointX, 0.3127),
			ebmlFloat64Elem(mkvIDWhitePointY, 0.3290),
			ebmlFloat64Elem(mkvIDLuminanceMax, 1000.0),
			ebmlFloat64Elem(mkvIDLuminanceMin, 0.005),
		}, nil))
		colourEl := ebmlElem(mkvIDColour, bytes.Join([][]byte{
			ebmlUintElem(mkvIDPrimaries, 9),
			ebmlUintElem(mkvIDTransferChars, 16),
			ebmlUintElem(mkvIDMatrixCoeffs, 9),
			ebmlUintElem(mkvIDMaxCLL, 1000),
			ebmlUintElem(mkvIDMaxFALL, 400),
			masteringEl,
		}, nil))
		blockAddEl := ebmlElem(mkvIDBlockAddMapping, bytes.Join([][]byte{
			ebmlUintElem(mkvIDBlockAddIDType, 0x64767643), // "dvvC"
			ebmlElem(mkvIDBlockAddIDExtraData, dv8),
		}, nil))
		videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
			ebmlUintElem(mkvIDTrackNumber, 1),
			ebmlUintElem(mkvIDTrackType, 1),
			ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
			ebmlElem(mkvIDCodecPrivate, sampleHVCC(2, true, 0x20000000, 150, 0x90, 4)),
			blockAddEl,
			ebmlElem(mkvIDVideo, bytes.Join([][]byte{
				ebmlUintElem(mkvIDPixelWidth, 3840),
				ebmlUintElem(mkvIDPixelHeight, 2160),
				colourEl,
			}, nil)),
		}, nil))
		tracksEl := ebmlElem(mkvIDTracks, videoEntry)
		c0 := ebmlElem(mkvIDCluster, append(
			ebmlUintElem(mkvIDClusterTimestamp, 0),
			ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, []byte{0, 0, 0, 3, 19 << 1, 0x01, 0x10}))...,
		))
		cuesEl := ebmlElem(mkvIDCues, makeMKVCuePoint(0, 1, uint64(len(infoEl)+len(tracksEl))))
		mkvBytes := bytes.Join([][]byte{makeMKVHeader(), ebmlElemUnknownSize(mkvIDSegment), infoEl, tracksEl, c0, cuesEl}, nil)

		idx, err := testIndexMKV(bytes.NewReader(mkvBytes), int64(len(mkvBytes)), 0, -1)
		if err != nil {
			t.Fatalf("IndexMKV HDR10+DV: %v", err)
		}
		initSeg, err := cmaf.BuildInitSegment(testIndexTracks(idx))
		if err != nil {
			t.Fatalf("BuildInitSegment MKV HDR10+DV: %v", err)
		}
		entryType, children := extractVideoSTSDChildren(t, initSeg)
		if entryType != "hvc1" {
			t.Fatalf("entryType = %q, want hvc1", entryType)
		}
		if !bytes.Equal(children["mdcv"], mdcvPayload) {
			t.Fatalf("MKV->mdcv mismatch: got %x want %x", children["mdcv"], mdcvPayload)
		}
		if !bytes.Equal(children["clli"], clliPayload) {
			t.Fatalf("MKV->clli mismatch: got %x want %x", children["clli"], clliPayload)
		}
		if !bytes.Equal(children["dvvC"], dv8) {
			t.Fatalf("MKV->dvvC mismatch: got %x want %x", children["dvvC"], dv8)
		}
	})
}

func testIndexMP4(r io.ReaderAt, size int64, videoIdx, audioIdx int) (*cmaf.MultiAudioIndex, error) {
	var audioIdxs []int
	if audioIdx >= 0 {
		audioIdxs = []int{audioIdx}
	}
	return cmaftest.IndexMultiAudio(r, size, videoIdx, audioIdxs)
}

func testIndexMKV(r io.ReaderAt, size int64, videoIdx, audioIdx int) (*cmaf.MultiAudioIndex, error) {
	var audioIdxs []int
	if audioIdx >= 0 {
		audioIdxs = []int{audioIdx}
	}
	return cmaftest.IndexMultiAudioMKVStrict(r, size, videoIdx, audioIdxs)
}

func testIndexTracks(idx *cmaf.MultiAudioIndex) []cmaf.TrackConfig {
	tracks := make([]cmaf.TrackConfig, 0, 2)
	if idx.VideoTrack != nil {
		vt := *idx.VideoTrack
		vt.TrackID = 1
		tracks = append(tracks, vt)
	}
	if len(idx.AudioTracks) > 0 {
		at := idx.AudioTracks[0].Config
		if idx.VideoTrack != nil {
			at.TrackID = 2
		} else {
			at.TrackID = 1
		}
		tracks = append(tracks, at)
	}
	return tracks
}

func testReadSegment(idx *cmaf.MultiAudioIndex, r io.ReaderAt, seg cmaf.SegmentSpec) ([]cmaf.SegmentTrack, error) {
	var out []cmaf.SegmentTrack
	if idx.VideoTrack != nil {
		vt, err := idx.ReadVideoSegment(r, seg)
		if err != nil {
			return nil, err
		}
		out = append(out, vt)
	}
	if len(idx.AudioTracks) > 0 {
		at, err := idx.ReadAudioSegment(r, 0, seg)
		if err != nil && !errors.Is(err, cmaf.ErrFallback{Reason: "segment_empty"}) {
			return nil, err
		}
		if len(at.Samples) > 0 {
			if idx.VideoTrack != nil {
				at.TrackID = 2
			}
			out = append(out, at)
		}
	}
	if len(out) == 0 {
		return nil, cmaf.ErrFallback{Reason: "segment_empty"}
	}
	return out, nil
}

// --- Shared test-only container fixture & inspection helpers ---

const (
	tfhdFlagDefaultSampleFlagsPresent uint32 = 0x000020
	tfhdFlagDefaultBaseIsMoof         uint32 = 0x020000
	trunFlagDataOffsetPresent         uint32 = 0x000001
	trunFlagFirstSampleFlagsPresent   uint32 = 0x000004
	trunFlagSampleDurationPresent     uint32 = 0x000100
	trunFlagSampleSizePresent         uint32 = 0x000200
	trunFlagSampleCTOPresent          uint32 = 0x000800

	indexHeaderSize   = 64
	indexTOCEntrySize = 16
	indexCodecDeflate = 1

	mkvIDHeader              = 0x1A45DFA3
	mkvIDDocType             = 0x4282
	mkvIDSegment             = 0x18538067
	mkvIDSeekHead            = 0x114D9B74
	mkvIDSeek                = 0x4DBB
	mkvIDSeekID              = 0x53AB
	mkvIDSeekPosition        = 0x53AC
	mkvIDInfo                = 0x1549A966
	mkvIDTimestampScale      = 0x2AD7B1
	mkvIDDuration            = 0x4489
	mkvIDTracks              = 0x1654AE6B
	mkvIDTrackEntry          = 0xAE
	mkvIDTrackNumber         = 0xD7
	mkvIDTrackType           = 0x83
	mkvIDFlagDefault         = 0x88
	mkvIDFlagForced          = 0x55AA
	mkvIDDefaultDuration     = 0x23E383
	mkvIDTrackName           = 0x536E
	mkvIDLanguage            = 0x22B59C
	mkvIDCodecID             = 0x86
	mkvIDCodecPrivate        = 0x63A2
	mkvIDBlockAddMapping     = 0x41E4
	mkvIDBlockAddIDType      = 0x41E7
	mkvIDBlockAddIDExtraData = 0x41ED
	mkvIDContentEncodings    = 0x6D80
	mkvIDContentEncoding     = 0x6240
	mkvIDContentEncodingType = 0x5033
	mkvIDContentCompression  = 0x5034
	mkvIDContentEncryption   = 0x5035
	mkvIDVideo               = 0xE0
	mkvIDPixelWidth          = 0xB0
	mkvIDPixelHeight         = 0xBA
	mkvIDColour              = 0x55B0
	mkvIDMatrixCoeffs        = 0x55B1
	mkvIDColorRange          = 0x55B9
	mkvIDTransferChars       = 0x55BA
	mkvIDPrimaries           = 0x55BB
	mkvIDMaxCLL              = 0x55BC
	mkvIDMaxFALL             = 0x55BD
	mkvIDMasteringMetadata   = 0x55D0
	mkvIDPrimaryRX           = 0x55D1
	mkvIDPrimaryRY           = 0x55D2
	mkvIDPrimaryGX           = 0x55D3
	mkvIDPrimaryGY           = 0x55D4
	mkvIDPrimaryBX           = 0x55D5
	mkvIDPrimaryBY           = 0x55D6
	mkvIDWhitePointX         = 0x55D7
	mkvIDWhitePointY         = 0x55D8
	mkvIDLuminanceMax        = 0x55D9
	mkvIDLuminanceMin        = 0x55DA
	mkvIDAudio               = 0xE1
	mkvIDSamplingFreq        = 0xB5
	mkvIDChannels            = 0x9F
	mkvIDCues                = 0x1C53BB6B
	mkvIDCuePoint            = 0xBB
	mkvIDCueTime             = 0xB3
	mkvIDCueTrackPositions   = 0xB7
	mkvIDCueTrack            = 0xF7
	mkvIDCueClusterPosition  = 0xF1
	mkvIDCluster             = 0x1F43B675
	mkvIDClusterTimestamp    = 0xE7
	mkvIDSimpleBlock         = 0xA3
	mkvIDBlockGroup          = 0xA0
	mkvIDBlock               = 0xA1
	mkvIDBlockDuration       = 0x9B
	mkvIDReferenceBlock      = 0xFB
	mkvIDVoid                = 0xEC
)

var (
	castagnoliTable = crc32.MakeTable(crc32.Castagnoli)
	identityMatrix  = [36]byte{
		0x00, 0x01, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x01, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x40, 0x00, 0x00, 0x00,
	}
)

type mp4STTSEntry struct {
	count uint32
	delta uint32
}

type mp4CTTSEntry struct {
	count  uint32
	offset int32
}

type mp4STSCEntry struct {
	firstChunk      uint32
	samplesPerChunk uint32
}

type boxWriter struct {
	buf []byte
}

func newBoxWriter(capHint int) *boxWriter { return &boxWriter{buf: make([]byte, 0, capHint)} }
func (w *boxWriter) bytes() []byte        { return w.buf }
func (w *boxWriter) u8(v uint8)           { w.buf = append(w.buf, v) }
func (w *boxWriter) u16(v uint16)         { w.buf = binary.BigEndian.AppendUint16(w.buf, v) }
func (w *boxWriter) i16(v int16)          { w.buf = binary.BigEndian.AppendUint16(w.buf, uint16(v)) }
func (w *boxWriter) u24(v uint32)         { w.buf = append(w.buf, byte(v>>16), byte(v>>8), byte(v)) }
func (w *boxWriter) u32(v uint32)         { w.buf = binary.BigEndian.AppendUint32(w.buf, v) }
func (w *boxWriter) i32(v int32)          { w.buf = binary.BigEndian.AppendUint32(w.buf, uint32(v)) }
func (w *boxWriter) u64(v uint64)         { w.buf = binary.BigEndian.AppendUint64(w.buf, v) }
func (w *boxWriter) raw(b []byte)         { w.buf = append(w.buf, b...) }

func (w *boxWriter) zeros(n int) {
	if n > 0 {
		w.buf = append(w.buf, make([]byte, n)...)
	}
}

func (w *boxWriter) fourCC(s string) {
	if len(s) == 4 {
		w.buf = append(w.buf, s[0], s[1], s[2], s[3])
		return
	}
	var tmp [4]byte
	copy(tmp[:], s)
	w.buf = append(w.buf, tmp[:]...)
}

func (w *boxWriter) beginBox(typ string) int {
	start := len(w.buf)
	w.u32(0)
	w.fourCC(typ)
	return start
}

func (w *boxWriter) beginFullBox(typ string, version uint8, flags uint32) int {
	start := w.beginBox(typ)
	w.u8(version)
	w.u24(flags)
	return start
}

func (w *boxWriter) endBox(start int) {
	binary.BigEndian.PutUint32(w.buf[start:start+4], uint32(len(w.buf)-start))
}

func encodeISO639Lang(lang string) uint16 {
	lang = strings.ToLower(strings.TrimSpace(strings.TrimRight(lang, "\x00")))
	if len(lang) != 3 || lang[0] < 'a' || lang[0] > 'z' || lang[1] < 'a' || lang[1] > 'z' || lang[2] < 'a' || lang[2] > 'z' {
		lang = "und"
	}
	return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
}

type mp4Box struct {
	typ     string
	payload []byte
}

func walkMP4Boxes(data []byte, fn func(box mp4Box) error) error {
	pos := 0
	for pos+8 <= len(data) {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		if size == 1 {
			if pos+16 > len(data) {
				return cmaf.ErrFallback{Reason: "mp4_truncated_box"}
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		} else if size == 0 {
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || int64(pos)+size > int64(len(data)) {
			return cmaf.ErrFallback{Reason: "mp4_invalid_box_size"}
		}
		if err := fn(mp4Box{typ: typ, payload: data[pos+hdrLen : pos+int(size)]}); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}

func parseMDHDBox(b []byte) (timescale uint32, duration uint64, lang string, ok bool) {
	if len(b) < 24 {
		return 0, 0, "", false
	}
	var langCode uint16
	switch b[0] {
	case 0:
		timescale = binary.BigEndian.Uint32(b[12:16])
		duration = uint64(binary.BigEndian.Uint32(b[16:20]))
		langCode = binary.BigEndian.Uint16(b[20:22])
	case 1:
		if len(b) < 36 {
			return 0, 0, "", false
		}
		timescale = binary.BigEndian.Uint32(b[20:24])
		duration = binary.BigEndian.Uint64(b[24:32])
		langCode = binary.BigEndian.Uint16(b[32:34])
	default:
		return 0, 0, "", false
	}
	if timescale == 0 {
		return 0, 0, "", false
	}
	c1 := byte(((langCode >> 10) & 0x1F) + 0x60)
	c2 := byte(((langCode >> 5) & 0x1F) + 0x60)
	c3 := byte((langCode & 0x1F) + 0x60)
	if c1 >= 'a' && c1 <= 'z' && c2 >= 'a' && c2 <= 'z' && c3 >= 'a' && c3 <= 'z' {
		lang = string([]byte{c1, c2, c3})
	}
	return timescale, duration, lang, true
}

func appendEBMLID(dst []byte, id uint32) []byte {
	switch {
	case id <= 0xFF:
		return append(dst, byte(id))
	case id <= 0xFFFF:
		return append(dst, byte(id>>8), byte(id))
	case id <= 0xFFFFFF:
		return append(dst, byte(id>>16), byte(id>>8), byte(id))
	default:
		return append(dst, byte(id>>24), byte(id>>16), byte(id>>8), byte(id))
	}
}

func appendEBMLSize(dst []byte, size uint64) []byte {
	for n := uint(1); n <= 8; n++ {
		maxKnown := (uint64(1) << (7 * n)) - 2
		if size <= maxKnown {
			var tmp [8]byte
			for i := int(n) - 1; i >= 0; i-- {
				tmp[i] = byte(size & 0xFF)
				size >>= 8
			}
			tmp[0] |= byte(0x80) >> (n - 1)
			return append(dst, tmp[:n]...)
		}
	}
	return append(dst, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
}

func readEBMLHeader(data []byte, pos int) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	if pos >= len(data) || data[pos] == 0 {
		return 0, 0, 0, false, false
	}
	mask := byte(0x80)
	idLen := 1
	for idLen <= 4 && (data[pos]&mask) == 0 {
		mask >>= 1
		idLen++
	}
	if idLen > 4 || pos+idLen > len(data) {
		return 0, 0, 0, false, false
	}
	for i := 0; i < idLen; i++ {
		id = (id << 8) | uint32(data[pos+i])
	}
	sPos := pos + idLen
	if sPos >= len(data) || data[sPos] == 0 {
		return 0, 0, 0, false, false
	}
	smask := byte(0x80)
	sizeLen := 1
	for sizeLen <= 8 && (data[sPos]&smask) == 0 {
		smask >>= 1
		sizeLen++
	}
	if sizeLen > 8 || sPos+sizeLen > len(data) {
		return 0, 0, 0, false, false
	}
	val := uint64(data[sPos] & (smask - 1))
	allOnes := uint64(smask - 1)
	for i := 1; i < sizeLen; i++ {
		val = (val << 8) | uint64(data[sPos+i])
		allOnes = (allOnes << 8) | 0xFF
	}
	if val == allOnes {
		return id, -1, idLen + sizeLen, true, true
	}
	if val > math.MaxInt64 {
		return 0, 0, 0, false, false
	}
	return id, int64(val), idLen + sizeLen, false, true
}
