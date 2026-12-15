package cmaf_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/subtitle"
)

func buildFullTrackSyntheticMKV(t *testing.T) ([]byte, *cmaftest.BuiltIndex) {
	t.Helper()
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	aacASC := sampleAACASC(2, 3, 2)

	makeHEVCFrame := func(isIDR bool, tag byte) []byte {
		nalType := byte(1 << 1)
		if isIDR {
			nalType = byte(19 << 1)
		}
		nal := []byte{nalType, 0x01, tag, 0x55}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	assHeader := []byte("[Script Info]\nScriptType: v4.00+\nPlayResX: 1920\nPlayResY: 1080\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,48,&H00FFFFFF,&H000000FF,&H00000000,&H64000000,0,0,0,0,100,100,0,0,1,2,1,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")

	infoElem := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 12000.0)...,
	))

	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 1_000_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))
	// Track 1 (TrackNumber 2): CMAF-muxable AAC
	aacEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 2),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000),
		ebmlElem(mkvIDTrackName, []byte("English AAC 2.0")),
		ebmlElem(mkvIDLanguage, []byte("eng")),
		ebmlElem(mkvIDCodecID, []byte("A_AAC")),
		ebmlElem(mkvIDCodecPrivate, aacASC),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 2)...)),
	}, nil))
	// Track 2 (TrackNumber 3): Non-CMAF TrueHD
	truehdEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 3),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlElem(mkvIDTrackName, []byte("English TrueHD Atmos 7.1")),
		ebmlElem(mkvIDLanguage, []byte("eng")),
		ebmlElem(mkvIDCodecID, []byte("A_TRUEHD")),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 8)...)),
	}, nil))
	// Track 3 (TrackNumber 4): Non-CMAF DTS-HD MA
	dtsEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 4),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlElem(mkvIDTrackName, []byte("Japanese DTS-HD MA 5.1")),
		ebmlElem(mkvIDLanguage, []byte("jpn")),
		ebmlElem(mkvIDCodecID, []byte("A_DTS")),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 6)...)),
	}, nil))
	// Track 4 (TrackNumber 5): Embedded UTF-8 SRT subtitle
	srtEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 5),
		ebmlUintElem(mkvIDTrackType, 17),
		ebmlUintElem(mkvIDFlagDefault, 1),
		ebmlElem(mkvIDTrackName, []byte("English SRT")),
		ebmlElem(mkvIDLanguage, []byte("eng")),
		ebmlElem(mkvIDCodecID, []byte("S_TEXT/UTF8")),
	}, nil))
	// Track 5 (TrackNumber 6): Embedded ASS subtitle with CodecPrivate header
	assEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 6),
		ebmlUintElem(mkvIDTrackType, 17),
		ebmlUintElem(mkvIDFlagForced, 1),
		ebmlElem(mkvIDTrackName, []byte("Chinese ASS")),
		ebmlElem(mkvIDLanguage, []byte("zho")),
		ebmlElem(mkvIDCodecID, []byte("S_TEXT/ASS")),
		ebmlElem(mkvIDCodecPrivate, assHeader),
	}, nil))
	// Track 6 (TrackNumber 7): Embedded WebVTT subtitle
	vttEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 7),
		ebmlUintElem(mkvIDTrackType, 17),
		ebmlElem(mkvIDTrackName, []byte("French VTT")),
		ebmlElem(mkvIDLanguage, []byte("fra")),
		ebmlElem(mkvIDCodecID, []byte("S_TEXT/WEBVTT")),
	}, nil))
	// Track 7 (TrackNumber 8): Embedded PGS bitmap subtitle
	pgsEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 8),
		ebmlUintElem(mkvIDTrackType, 17),
		ebmlElem(mkvIDTrackName, []byte("English PGS")),
		ebmlElem(mkvIDLanguage, []byte("eng")),
		ebmlElem(mkvIDCodecID, []byte("S_HDMV/PGS")),
	}, nil))

	tracksElem := ebmlElem(mkvIDTracks, bytes.Join([][]byte{
		videoEntry, aacEntry, truehdEntry, dtsEntry, srtEntry, assEntry, vttEntry, pgsEntry,
	}, nil))

	makeBlockGroup := func(trackNum uint64, relTS int16, dur uint64, payload []byte) []byte {
		blk := makeMKVSimpleBlock(trackNum, relTS, false, cmaf.MKVLacingNone, payload)
		return ebmlElem(mkvIDBlockGroup, append(
			ebmlElem(mkvIDBlock, blk),
			ebmlUintElem(mkvIDBlockDuration, dur)...,
		))
	}

	// Build 3 clusters (0ms, 4000ms, 8000ms) with video, AAC, TrueHD, DTS, SRT, ASS, VTT, PGS blocks.
	makeCluster := func(ts uint64, tag byte, srtText, assText, vttText string) []byte {
		var body []byte
		body = append(body, ebmlUintElem(mkvIDClusterTimestamp, ts)...)
		for i := 0; i < 4; i++ {
			rel := int16(i * 1000)
			body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, rel, i == 0, cmaf.MKVLacingNone, makeHEVCFrame(i == 0, tag+byte(i))))...)
			body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, rel, true, cmaf.MKVLacingNone, []byte{0x21, tag, byte(i)}))...)
			body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, rel, true, cmaf.MKVLacingNone, []byte{0xF8, 0x72, 0x6F, 0xBA, tag, byte(i)}))...)
			body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(4, rel, true, cmaf.MKVLacingNone, []byte{0x7F, 0xFE, 0x80, 0x01, tag, byte(i)}))...)
		}
		body = append(body, makeBlockGroup(5, 500, 2500, []byte(srtText))...)
		body = append(body, makeBlockGroup(6, 750, 2000, []byte(assText))...)
		body = append(body, makeBlockGroup(7, 1000, 1500, []byte(vttText))...)
		body = append(body, makeBlockGroup(8, 250, 1000, []byte{0x16, 0x00, 0x01, tag})...)
		return ebmlElem(mkvIDCluster, body)
	}

	c0 := makeCluster(0, 0x10, "Hello first line", `0,0,Default,,0,0,0,,{\i1}Styled{\i0}\NLine 1`, "Bonjour 1")
	c1 := makeCluster(4000, 0x20, "Second line here", `1,0,Default,,0,0,0,,Second\hASS`, "Bonjour 2")
	c2 := makeCluster(8000, 0x30, "Final subtitle", `2,1,Default,,0,0,0,,Final{\b1}Bold{\b0}`, "Bonjour 3")

	c0Pos := uint64(len(infoElem) + len(tracksElem))
	c1Pos := c0Pos + uint64(len(c0))
	c2Pos := c1Pos + uint64(len(c1))

	makeCue := func(cueTime, clusterPos uint64) []byte {
		tp := ebmlElem(mkvIDCueTrackPositions, append(
			ebmlUintElem(mkvIDCueTrack, 1),
			ebmlUintElem(mkvIDCueClusterPosition, clusterPos)...,
		))
		return ebmlElem(mkvIDCuePoint, append(ebmlUintElem(mkvIDCueTime, cueTime), tp...))
	}
	cuesElem := ebmlElem(mkvIDCues, bytes.Join([][]byte{
		makeCue(0, c0Pos),
		makeCue(4000, c1Pos),
		makeCue(8000, c2Pos),
	}, nil))

	ebmlHdr := ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
	segBody := bytes.Join([][]byte{infoElem, tracksElem, c0, c1, c2, cuesElem}, nil)
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), uint64(len(segBody)))
	mkvData := bytes.Join([][]byte{ebmlHdr, segHdr, segBody}, nil)
	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	cues := []cmaftest.MKVCueEntry{
		{CueTime: 0, TimeMS: 0, ClusterOffset: segDataOff + int64(c0Pos)},
		{CueTime: 4000, TimeMS: 4000, ClusterOffset: segDataOff + int64(c1Pos)},
		{CueTime: 8000, TimeMS: 8000, ClusterOffset: segDataOff + int64(c2Pos)},
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecHEVC,
		Timescale:     1000,
		Duration:      12000,
		Language:      "und",
		Width:         1920,
		Height:        1080,
		CodecConfig:   hvcc,
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    12000,
		OriginMS:      0,
		VideoTrack:    &vCfg,
		VideoTrackIdx: 0,
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         2,
				CodecID:             "A_AAC",
				Title:               "English AAC 2.0",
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
				CodecID:             "A_TRUEHD",
				Title:               "English TrueHD Atmos 7.1",
				CMAFMuxable:         false,
				Config: cmaf.TrackConfig{
					TrackID:    3,
					Codec:      cmaf.CodecTrueHD,
					Timescale:  48000,
					SampleRate: 48000,
					Channels:   8,
					SampleSize: 16,
					Language:   "eng",
				},
			},
			{
				ContainerTrackIndex: 3,
				TrackNumber:         4,
				CodecID:             "A_DTS",
				Title:               "Japanese DTS-HD MA 5.1",
				CMAFMuxable:         false,
				Config: cmaf.TrackConfig{
					TrackID:    4,
					Codec:      cmaf.CodecDTS,
					Timescale:  48000,
					SampleRate: 48000,
					Channels:   6,
					SampleSize: 16,
					Language:   "jpn",
				},
			},
		},
		SubtitleTracks: []cmaf.SubtitleTrack{
			{ContainerTrackIndex: 4, TrackNumber: 5, CodecID: "S_TEXT/UTF8", Language: "eng", Title: "English SRT", IsDefault: true},
			{ContainerTrackIndex: 5, TrackNumber: 6, CodecID: "S_TEXT/ASS", Language: "zho", Title: "Chinese ASS", IsForced: true, CodecPrivate: assHeader},
			{ContainerTrackIndex: 6, TrackNumber: 7, CodecID: "S_TEXT/WEBVTT", Language: "fra", Title: "French VTT"},
			{ContainerTrackIndex: 7, TrackNumber: 8, CodecID: "S_HDMV/PGS", Language: "eng", Title: "English PGS"},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvData)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvData)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 1_000_000_000},
			Audios: []*cmaftest.MKVTrackInfo{
				{TrackNumber: 2, DefaultDurNs: 500_000_000},
				{TrackNumber: 3},
				{TrackNumber: 4},
			},
			RawHeader: cmaftest.BuildMKVRawHeader(ebmlHdr, infoElem, tracksElem),
			Cues:      cues,
		},
	}
	return mkvData, built
}

func TestIndexV2FullTrackMKVRoundTripAndV1Rejection(t *testing.T) {
	mkvData, orig := buildFullTrackSyntheticMKV(t)
	r := bytes.NewReader(mkvData)

	if len(orig.AudioTracks) != 3 {
		t.Fatalf("expected 3 audio tracks, got %d", len(orig.AudioTracks))
	}
	if !orig.AudioTracks[0].CMAFMuxable || orig.AudioTracks[0].Config.Codec != cmaf.CodecAAC || orig.AudioTracks[0].CodecID != "A_AAC" {
		t.Fatalf("track 0 should be CMAF-muxable AAC, got %+v", orig.AudioTracks[0])
	}
	if orig.AudioTracks[1].CMAFMuxable || orig.AudioTracks[1].Config.Codec != cmaf.CodecTrueHD || orig.AudioTracks[1].CodecID != "A_TRUEHD" || orig.AudioTracks[1].Title != "English TrueHD Atmos 7.1" {
		t.Fatalf("track 1 should be non-CMAF TrueHD, got %+v", orig.AudioTracks[1])
	}
	if orig.AudioTracks[2].CMAFMuxable || orig.AudioTracks[2].Config.Codec != cmaf.CodecDTS || orig.AudioTracks[2].CodecID != "A_DTS" || orig.AudioTracks[2].Config.Channels != 6 {
		t.Fatalf("track 2 should be non-CMAF DTS 5.1, got %+v", orig.AudioTracks[2])
	}

	// Non-CMAF audio tracks must be rejected by Tier 1 CMAF init/segment builders.
	if _, err := orig.BuildAudioInitSegment(1); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for TrueHD BuildAudioInitSegment, got %v", err)
	}

	if len(orig.SubtitleTracks) != 4 {
		t.Fatalf("expected 4 subtitle tracks, got %d", len(orig.SubtitleTracks))
	}
	if orig.SubtitleTracks[0].CodecID != "S_TEXT/UTF8" || !orig.SubtitleTracks[0].IsDefault || !orig.SubtitleTracks[0].IsText() {
		t.Fatalf("unexpected subtitle[0]: %+v", orig.SubtitleTracks[0])
	}
	if orig.SubtitleTracks[1].CodecID != "S_TEXT/ASS" || !orig.SubtitleTracks[1].IsForced || !strings.Contains(string(orig.SubtitleTracks[1].CodecPrivate), "[Script Info]") {
		t.Fatalf("unexpected subtitle[1]: %+v", orig.SubtitleTracks[1])
	}
	if orig.SubtitleTracks[3].CodecID != "S_HDMV/PGS" || orig.SubtitleTracks[3].IsText() {
		t.Fatalf("unexpected subtitle[3]: %+v", orig.SubtitleTracks[3])
	}
	if !orig.HasMKVRawHeader() || len(orig.MKVRawHeader()) == 0 {
		t.Fatal("expected non-empty MKVRawHeader on v2 MKV index")
	}

	got, prebuilt, err := cmaftest.BuildDirectIndex(orig)
	if err != nil {
		t.Fatalf("BuildDirectIndex: %v", err)
	}
	if _, err := got.BuildAudioInitSegment(1); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for TrueHD BuildAudioInitSegment on decoded index, got %v", err)
	}
	if _, err := got.BuildAudioMediaSegment(r, 2, 1, got.Segments(4000)[0]); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for DTS BuildAudioMediaSegment, got %v", err)
	}
	if prebuilt == nil || len(prebuilt.Video) == 0 || len(prebuilt.Audios) != 3 {
		t.Fatalf("unexpected prebuilt inits: %+v", prebuilt)
	}
	if len(prebuilt.Audios[0]) == 0 || len(prebuilt.Audios[1]) != 0 || len(prebuilt.Audios[2]) != 0 {
		t.Fatalf("expected prebuilt init only for CMAF-muxable AAC track, got lens [%d,%d,%d]",
			len(prebuilt.Audios[0]), len(prebuilt.Audios[1]), len(prebuilt.Audios[2]))
	}
	if !reflect.DeepEqual(got.AudioTracks, orig.AudioTracks) {
		t.Fatalf("AudioTracks mismatch:\n got=%+v\nwant=%+v", got.AudioTracks, orig.AudioTracks)
	}
	if !reflect.DeepEqual(got.SubtitleTracks, orig.SubtitleTracks) {
		t.Fatalf("SubtitleTracks mismatch:\n got=%+v\nwant=%+v", got.SubtitleTracks, orig.SubtitleTracks)
	}
	if !bytes.Equal(got.MKVRawHeader(), orig.MKVRawHeader()) {
		t.Fatal("MKVRawHeader mismatch")
	}
}

func TestMKVClusterOver32MiBStreamsWithoutError(t *testing.T) {
	// Build a sparse synthetic MKV whose Cluster payload is 36 MiB (> 32 MiB MaxMP4MoovBytes)
	// using a 35 MiB Void padding element inside the Cluster plus valid video & audio blocks,
	// backed by sparseReaderAt so the test uses negligible RAM.
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	aacASC := sampleAACASC(2, 3, 2)
	nal := []byte{byte(19 << 1), 0x01, 0xAB, 0xCD}
	idr := append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)

	infoElem := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 4000.0)...,
	))
	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 1_000_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 3840), ebmlUintElem(mkvIDPixelHeight, 2160)...)),
	}, nil))
	audioEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 2),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlElem(mkvIDCodecID, []byte("A_AAC")),
		ebmlElem(mkvIDCodecPrivate, aacASC),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 2)...)),
	}, nil))
	tracksElem := ebmlElem(mkvIDTracks, append(videoEntry, audioEntry...))

	const voidPadSize = 36 << 20 // 36 MiB > 32 MiB old MaxMP4MoovBytes limit
	tsElem := ebmlUintElem(mkvIDClusterTimestamp, 0)
	vBlk := ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, cmaf.MKVLacingNone, idr))
	aBlk := ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 0, true, cmaf.MKVLacingNone, []byte{0x21, 0x42, 0x99}))
	voidHdr := appendEBMLSize(appendEBMLID(nil, mkvIDVoid), voidPadSize)
	vBlk2 := ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 1000, false, cmaf.MKVLacingNone, idr))

	clusterPayloadLen := uint64(len(tsElem) + len(vBlk) + len(aBlk) + len(voidHdr) + voidPadSize + len(vBlk2))
	clusterHdr := appendEBMLSize(appendEBMLID(nil, mkvIDCluster), clusterPayloadLen)

	c0Pos := uint64(len(infoElem) + len(tracksElem))
	cuesElem := ebmlElem(mkvIDCues, ebmlElem(mkvIDCuePoint, append(
		ebmlUintElem(mkvIDCueTime, 0),
		ebmlElem(mkvIDCueTrackPositions, append(
			ebmlUintElem(mkvIDCueTrack, 1),
			ebmlUintElem(mkvIDCueClusterPosition, c0Pos)...,
		))...,
	)))

	ebmlHdr := ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
	segPayloadLen := uint64(len(infoElem)+len(tracksElem)+len(clusterHdr)) + clusterPayloadLen + uint64(len(cuesElem))
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), segPayloadLen)

	prefix := bytes.Join([][]byte{ebmlHdr, segHdr, infoElem, tracksElem, clusterHdr, tsElem, vBlk, aBlk, voidHdr}, nil)
	tailOff := int64(len(prefix)) + voidPadSize
	tail := append(vBlk2, cuesElem...)
	totalSize := tailOff + int64(len(tail))

	sr := &sparseReaderAt{
		size: totalSize,
		chunks: []struct {
			off  int64
			data []byte
		}{
			{off: 0, data: prefix},
			{off: tailOff, data: tail},
		},
	}

	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	cues := []cmaftest.MKVCueEntry{{CueTime: 0, TimeMS: 0, ClusterOffset: segDataOff + int64(c0Pos)}}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecHEVC,
		Timescale:     1000,
		Duration:      4000,
		Language:      "und",
		Width:         3840,
		Height:        2160,
		CodecConfig:   hvcc,
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    4000,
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
					Language:    "und",
					CodecConfig: aacASC,
				},
			},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       totalSize,
			SegDataOffset:  segDataOff,
			SegEndOffset:   totalSize,
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 1_000_000_000},
			Audios:         []*cmaftest.MKVTrackInfo{{TrackNumber: 2}},
			RawHeader:      cmaftest.BuildMKVRawHeader(ebmlHdr, infoElem, tracksElem),
			Cues:           cues,
		},
	}

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex (>32MiB cluster): %v", err)
	}
	segs := idx.Segments(4000)
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment, got %d", len(segs))
	}
	vTr, err := testReadVideoTrack(idx, sr, segs[0])
	if err != nil {
		t.Fatalf("testReadVideoTrack on 36 MiB cluster failed: %v", err)
	}
	if len(vTr.Samples) != 2 {
		t.Fatalf("expected 2 video samples across 36 MiB cluster, got %d", len(vTr.Samples))
	}
	aTr, err := testReadAudioTrack(idx, sr, 0, segs[0])
	if err != nil {
		t.Fatalf("testReadAudioTrack on 36 MiB cluster failed: %v", err)
	}
	if len(aTr.Samples) != 1 {
		t.Fatalf("expected 1 audio sample, got %d", len(aTr.Samples))
	}
}

func TestMKVGlobalBFrameReorderPreventsCrossSegmentTFDTOverlap(t *testing.T) {
	// Segment 0 [0, 4000ms): 0 B-frames (monotonically ordered I/P frames).
	// Segment 1 [4000ms, 8000ms): B-frame pyramid with reorder depth 2 (PTS: 4000, 4800, 4400, 4200, 4600 -> shift=600ms!).
	// Segment 2 [8000ms, 12000ms): returns to 0 B-frames.
	// Without global reorder shift, seg 0 ends at 4000 while seg 1 starts at tfdt=3400 (600ms OVERLAP!).
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	makeFrame := func(isIDR bool, tag byte) []byte {
		nalType := byte(1 << 1)
		if isIDR {
			nalType = byte(19 << 1)
		}
		nal := []byte{nalType, 0x01, tag, 0x22}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	infoElem := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 12000.0)...,
	))
	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 200_000_000), // 200ms per frame (5fps for clean math)
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))
	tracksElem := ebmlElem(mkvIDTracks, videoEntry)

	// Cluster 0: 0..3800ms ordered (0 B-frames).
	var c0Body []byte
	c0Body = append(c0Body, ebmlUintElem(mkvIDClusterTimestamp, 0)...)
	for i := 0; i < 20; i++ {
		c0Body = append(c0Body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, int16(i*200), i == 0, cmaf.MKVLacingNone, makeFrame(i == 0, byte(i))))...)
	}
	c0 := ebmlElem(mkvIDCluster, c0Body)

	// Cluster 1: 4000..7800ms with B-frame pyramid (max reorder depth 3, shift = 600ms).
	var c1Body []byte
	c1Body = append(c1Body, ebmlUintElem(mkvIDClusterTimestamp, 4000)...)
	// Decode order relative PTS: 0, 800, 400, 200, 600 (ranks 0,4,2,1,3 -> at idx 3, rawDTS=600, PTS=200 => shift=400;
	// let's use 0, 800, 600, 400, 200 -> at idx 4: rawDTS=800, PTS=200 => shift=600ms, depth=3!).
	c1Rels := []int16{
		0, 800, 600, 400, 200,
		1000, 1800, 1600, 1400, 1200,
		2000, 2800, 2600, 2400, 2200,
		3000, 3800, 3600, 3400, 3200,
	}
	for i, rel := range c1Rels {
		c1Body = append(c1Body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, rel, i == 0, cmaf.MKVLacingNone, makeFrame(i == 0, byte(0x40+i))))...)
	}
	c1 := ebmlElem(mkvIDCluster, c1Body)

	// Cluster 2: 8000..11800ms ordered again (0 B-frames).
	var c2Body []byte
	c2Body = append(c2Body, ebmlUintElem(mkvIDClusterTimestamp, 8000)...)
	for i := 0; i < 20; i++ {
		c2Body = append(c2Body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, int16(i*200), i == 0, cmaf.MKVLacingNone, makeFrame(i == 0, byte(0x80+i))))...)
	}
	c2 := ebmlElem(mkvIDCluster, c2Body)

	c0Pos := uint64(len(infoElem) + len(tracksElem))
	c1Pos := c0Pos + uint64(len(c0))
	c2Pos := c1Pos + uint64(len(c1))
	makeCue := func(cueTime, clusterPos uint64) []byte {
		tp := ebmlElem(mkvIDCueTrackPositions, append(
			ebmlUintElem(mkvIDCueTrack, 1),
			ebmlUintElem(mkvIDCueClusterPosition, clusterPos)...,
		))
		return ebmlElem(mkvIDCuePoint, append(ebmlUintElem(mkvIDCueTime, cueTime), tp...))
	}
	cuesElem := ebmlElem(mkvIDCues, bytes.Join([][]byte{makeCue(0, c0Pos), makeCue(4000, c1Pos), makeCue(8000, c2Pos)}, nil))
	ebmlHdr := ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
	segBody := bytes.Join([][]byte{infoElem, tracksElem, c0, c1, c2, cuesElem}, nil)
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), uint64(len(segBody)))
	mkvData := bytes.Join([][]byte{ebmlHdr, segHdr, segBody}, nil)
	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	cues := []cmaftest.MKVCueEntry{
		{CueTime: 0, TimeMS: 0, ClusterOffset: segDataOff + int64(c0Pos)},
		{CueTime: 4000, TimeMS: 4000, ClusterOffset: segDataOff + int64(c1Pos)},
		{CueTime: 8000, TimeMS: 8000, ClusterOffset: segDataOff + int64(c2Pos)},
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecHEVC,
		Timescale:     1000,
		Duration:      12000,
		Language:      "und",
		Width:         1920,
		Height:        1080,
		CodecConfig:   hvcc,
		NALLengthSize: 4,
	}
	orig := &cmaftest.BuiltIndex{
		Container:             "mkv",
		DurationMS:            12000,
		VideoTrack:            &vCfg,
		VideoTrackIdx:         0,
		Keyframes:             cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		GlobalMaxReorderDepth: 3,
		VideoReorderShift:     600,
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvData)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvData)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 200_000_000},
			RawHeader:      cmaftest.BuildMKVRawHeader(ebmlHdr, infoElem, tracksElem),
			Cues:           cues,
		},
	}

	r := bytes.NewReader(mkvData)

	idx, err := cmaftest.UnmarshalBuiltIndex(orig)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	if idx.GlobalMaxReorderDepth != 3 || idx.VideoReorderShift != 600 {
		t.Fatalf("reorder mismatch: depth=%d shift=%d", idx.GlobalMaxReorderDepth, idx.VideoReorderShift)
	}

	segs := idx.Segments(4000)
	if len(segs) != 3 {
		t.Fatalf("expected 3 segments, got %d", len(segs))
	}

	var prevEndDTS uint64
	for i, spec := range segs {
		vTr, err := testReadVideoTrack(idx, r, spec)
		if err != nil {
			t.Fatalf("testReadVideoTrack[%d]: %v", i, err)
		}
		if i > 0 && vTr.BaseMediaDecodeTime < prevEndDTS {
			t.Fatalf("cross-segment tfdt OVERLAP at seg %d: prevEndDTS=%d > BaseMediaDecodeTime=%d",
				i, prevEndDTS, vTr.BaseMediaDecodeTime)
		}
		curDTS := vTr.BaseMediaDecodeTime
		for j, s := range vTr.Samples {
			if s.CTSOffset < 0 {
				t.Fatalf("seg %d sample %d has negative CTSOffset=%d", i, j, s.CTSOffset)
			}
			curDTS += uint64(s.Duration)
		}
		prevEndDTS = curDTS
	}
}

func TestWriteMKVRawWindowAndTextSubtitleExtraction(t *testing.T) {
	mkvData, built := buildFullTrackSyntheticMKV(t)
	r := bytes.NewReader(mkvData)

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}

	// 1. Raw MKV window for [5000, 8000): aligns backward to cue 1 (4000ms) with preRollMS=1000ms,
	// writes ONLY cluster 1 (4000ms), preserves ALL 8 tracks including TrueHD, DTS, ASS, PGS!
	span, err := cmaf.ResolveMKVWindowSpan(idx, 5000, 8000)
	if err != nil {
		t.Fatalf("ResolveMKVWindowSpan: %v", err)
	}
	if span.StartCue != 1 || span.EndCue != 2 || span.PreRollMS != 1000 {
		t.Fatalf("unexpected span: %+v", span)
	}

	var winBuf bytes.Buffer
	if err := cmaf.WriteMKVRawWindow(context.Background(), r, idx, 5000, 8000, &winBuf); err != nil {
		t.Fatalf("WriteMKVRawWindow: %v", err)
	}
	winBytes := winBuf.Bytes()

	// Verify valid Matroska structure: EBML header -> unknown-size Segment -> Info -> Tracks -> single Cluster (ts=4000) -> no Cues!
	pos := 0
	ebmlID, ebmlSz, ebmlHL, ebmlUnk, ok := readEBMLHeader(winBytes, pos)
	if !ok || ebmlID != mkvIDHeader || ebmlUnk {
		t.Fatalf("window missing EBML header")
	}
	pos += ebmlHL + int(ebmlSz)

	segID, _, segHL, segUnk, ok := readEBMLHeader(winBytes, pos)
	if !ok || segID != mkvIDSegment || !segUnk {
		t.Fatalf("window Segment must have unknown size, got id=0x%x unk=%v", segID, segUnk)
	}
	pos += segHL

	var (
		sawInfo, sawTracks, sawCues bool
		clusterCount                int
		sawTrueHD, sawDTS, sawPGS   bool
	)
	for pos < len(winBytes) {
		elID, elSz, elHL, elUnk, ok := readEBMLHeader(winBytes, pos)
		if !ok || elUnk || elSz < 0 {
			t.Fatalf("malformed element at pos=%d", pos)
		}
		payload := winBytes[pos+elHL : pos+elHL+int(elSz)]
		switch elID {
		case mkvIDInfo:
			sawInfo = true
		case mkvIDTracks:
			sawTracks = true
			if bytes.Contains(payload, []byte("A_TRUEHD")) {
				sawTrueHD = true
			}
			if bytes.Contains(payload, []byte("A_DTS")) {
				sawDTS = true
			}
			if bytes.Contains(payload, []byte("S_HDMV/PGS")) {
				sawPGS = true
			}
		case mkvIDCluster:
			clusterCount++
			if !bytes.Contains(payload, []byte{0xF8, 0x72, 0x6F, 0xBA, 0x20}) {
				t.Fatal("cluster 1 missing verbatim TrueHD payload")
			}
			if !bytes.Contains(payload, []byte{0x7F, 0xFE, 0x80, 0x01, 0x20}) {
				t.Fatal("cluster 1 missing verbatim DTS payload")
			}
		case mkvIDCues:
			sawCues = true
		}
		pos += elHL + int(elSz)
	}
	if !sawInfo || !sawTracks || sawCues || clusterCount != 1 || !sawTrueHD || !sawDTS || !sawPGS {
		t.Fatalf("unexpected raw MKV window contents: info=%v tracks=%v cues=%v clusters=%d truehd=%v dts=%v pgs=%v",
			sawInfo, sawTracks, sawCues, clusterCount, sawTrueHD, sawDTS, sawPGS)
	}

	// Verify final-cue window trims trailing Cues cleanly.
	var tailWin bytes.Buffer
	if err := cmaf.WriteMKVRawWindow(context.Background(), r, idx, 8000, 12000, &tailWin); err != nil {
		t.Fatalf("WriteMKVRawWindow(tail): %v", err)
	}
	if bytes.Contains(tailWin.Bytes(), []byte{0x1C, 0x53, 0xBB, 0x6B}) {
		t.Fatal("tail raw MKV window must strip trailing Cues element")
	}

	// 2. Pure-Go on-the-fly text subtitle extraction: S_TEXT/UTF8 (trackNumber=5)
	srtCues, err := cmaf.ExtractMKVTextSubtitles(r, idx, 5, 0, 0)
	if err != nil {
		t.Fatalf("ExtractMKVTextSubtitles(SRT): %v", err)
	}
	if len(srtCues) != 3 || srtCues[0].StartMS != 500 || srtCues[0].EndMS != 3000 || srtCues[0].Text != "Hello first line" {
		t.Fatalf("unexpected SRT cues: %+v", srtCues)
	}
	vttDoc := string(cmaf.RenderWebVTT(srtCues, "S_TEXT/UTF8"))
	if !strings.HasPrefix(vttDoc, "WEBVTT\n\n") || !strings.Contains(vttDoc, "00:00:00.500 --> 00:00:03.000\nHello first line") || !strings.Contains(vttDoc, "Final subtitle") {
		t.Fatalf("unexpected WebVTT from SRT:\n%s", vttDoc)
	}
	srtDoc := string(cmaf.RenderSRT(srtCues, "S_TEXT/UTF8"))
	if !strings.Contains(srtDoc, "1\n00:00:00,500 --> 00:00:03,000\nHello first line") {
		t.Fatalf("unexpected SRT render:\n%s", srtDoc)
	}

	// Windowed extraction [3500, 7500) captures ONLY cue 1 (4500..7000).
	winCues, err := cmaf.ExtractMKVTextSubtitles(r, idx, 5, 3500, 7500)
	if err != nil {
		t.Fatalf("ExtractMKVTextSubtitles(window): %v", err)
	}
	if len(winCues) != 1 || winCues[0].Text != "Second line here" {
		t.Fatalf("expected 1 windowed cue, got %+v", winCues)
	}

	// 3. S_TEXT/ASS (trackNumber=6): RenderASS preserves CodecPrivate + reconstructs Dialogue lines; RenderWebVTT strips override tags.
	assCues, err := cmaf.ExtractMKVTextSubtitles(r, idx, 6, 0, 0)
	if err != nil {
		t.Fatalf("ExtractMKVTextSubtitles(ASS): %v", err)
	}
	if len(assCues) != 3 {
		t.Fatalf("expected 3 ASS cues, got %d", len(assCues))
	}
	assDoc := string(cmaf.RenderASS(assCues, idx.SubtitleTracks[1].CodecPrivate, "S_TEXT/ASS"))
	if !strings.Contains(assDoc, "[Script Info]") || !strings.Contains(assDoc, `Dialogue: 0,0:00:00.75,0:00:02.75,Default,,0,0,0,,{\i1}Styled{\i0}\NLine 1`) ||
		!strings.Contains(assDoc, `Dialogue: 1,0:00:08.75,0:00:10.75,Default,,0,0,0,,Final{\b1}Bold{\b0}`) {
		t.Fatalf("unexpected ASS render:\n%s", assDoc)
	}
	assAsVTT := string(cmaf.RenderWebVTT(assCues, "S_TEXT/ASS"))
	if !strings.Contains(assAsVTT, "Styled\nLine 1") || !strings.Contains(assAsVTT, "Second ASS") || strings.Contains(assAsVTT, `{\i1}`) {
		t.Fatalf("unexpected WebVTT from ASS:\n%s", assAsVTT)
	}

	// 4. S_TEXT/WEBVTT (trackNumber=7)
	vttCues, err := cmaf.ExtractMKVTextSubtitles(r, idx, 7, 0, 0)
	if err != nil || len(vttCues) != 3 || vttCues[1].Text != "Bonjour 2" {
		t.Fatalf("unexpected S_TEXT/WEBVTT cues: %+v err=%v", vttCues, err)
	}

	// 5. Bitmap PGS (trackNumber=8) must return ErrUnsupported cleanly.
	if _, err := cmaf.ExtractMKVTextSubtitles(r, idx, 8, 0, 0); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for PGS bitmap subtitle, got %v", err)
	}
}

func TestResolveAndWriteMKVWindowExtraLeadingCueForBurnIn(t *testing.T) {
	mkvData, built := buildFullTrackSyntheticMKV(t)
	r := bytes.NewReader(mkvData)

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}

	// Synthetic MKV has 3 cues at 0ms, 4000ms, 8000ms.
	// Standard [5000, 8000) starts at cue 1 (4000ms) with PreRollMS=1000ms.
	baseSpan, err := cmaf.ResolveMKVWindowSpan(idx, 5000, 8000)
	if err != nil {
		t.Fatalf("ResolveMKVWindowSpan: %v", err)
	}
	if baseSpan.StartCue != 1 || baseSpan.EndCue != 2 || baseSpan.StartMS != 4000 || baseSpan.PreRollMS != 1000 {
		t.Fatalf("unexpected base span: %+v", baseSpan)
	}

	// With extraLeadingCues=1, [5000, 8000) backs up to cue 0 (0ms) with PreRollMS=5000ms,
	// so embedded subtitle cues originating in cluster 0 and spanning past 5000ms are included.
	burnSpan, err := cmaf.ResolveMKVWindowSpanWithExtraCues(idx, 5000, 8000, 1)
	if err != nil {
		t.Fatalf("ResolveMKVWindowSpanWithExtraCues(5000,8000,1): %v", err)
	}
	if burnSpan.StartCue != 0 || burnSpan.EndCue != 2 || burnSpan.StartMS != 0 || burnSpan.PreRollMS != 5000 {
		t.Fatalf("unexpected burn-in span: %+v", burnSpan)
	}

	// [8500, 12000) with extraLeadingCues=1 backs up from cue 2 (8000ms) to cue 1 (4000ms) with PreRollMS=4500ms.
	lateSpan, err := cmaf.ResolveMKVWindowSpanWithExtraCues(idx, 8500, 12000, 1)
	if err != nil {
		t.Fatalf("ResolveMKVWindowSpanWithExtraCues(8500,12000,1): %v", err)
	}
	if lateSpan.StartCue != 1 || lateSpan.EndCue != 3 || lateSpan.StartMS != 4000 || lateSpan.PreRollMS != 4500 {
		t.Fatalf("unexpected late burn-in span: %+v", lateSpan)
	}

	// [1000, 4000) with extraLeadingCues=1 clamps cleanly to cue 0 (0ms) with PreRollMS=1000ms.
	clampedSpan, err := cmaf.ResolveMKVWindowSpanWithExtraCues(idx, 1000, 4000, 1)
	if err != nil {
		t.Fatalf("ResolveMKVWindowSpanWithExtraCues(1000,4000,1): %v", err)
	}
	if clampedSpan.StartCue != 0 || clampedSpan.EndCue != 1 || clampedSpan.StartMS != 0 || clampedSpan.PreRollMS != 1000 {
		t.Fatalf("unexpected clamped span: %+v", clampedSpan)
	}

	// WriteMKVRawWindowWithExtraCues writes both cluster 0 and cluster 1 (2 clusters total) for [5000, 8000).
	var winBuf bytes.Buffer
	if err := cmaf.WriteMKVRawWindowWithExtraCues(context.Background(), r, idx, 5000, 8000, 1, &winBuf); err != nil {
		t.Fatalf("WriteMKVRawWindowWithExtraCues: %v", err)
	}
	winBytes := winBuf.Bytes()

	pos := 0
	_, ebmlSz, ebmlHL, _, ok := readEBMLHeader(winBytes, pos)
	if !ok {
		t.Fatal("missing EBML header")
	}
	pos += ebmlHL + int(ebmlSz)
	_, _, segHL, _, ok := readEBMLHeader(winBytes, pos)
	if !ok {
		t.Fatal("missing Segment header")
	}
	pos += segHL

	clusterCount := 0
	sawCluster0Sub := false
	sawCluster1Sub := false
	for pos < len(winBytes) {
		elID, elSz, elHL, elUnk, ok := readEBMLHeader(winBytes, pos)
		if !ok || elUnk || elSz < 0 {
			t.Fatalf("malformed element at pos=%d", pos)
		}
		payload := winBytes[pos+elHL : pos+elHL+int(elSz)]
		if elID == mkvIDCluster {
			clusterCount++
			if bytes.Contains(payload, []byte("Hello first line")) {
				sawCluster0Sub = true
			}
			if bytes.Contains(payload, []byte("Second line here")) {
				sawCluster1Sub = true
			}
		}
		pos += elHL + int(elSz)
	}
	if clusterCount != 2 || !sawCluster0Sub || !sawCluster1Sub {
		t.Fatalf("expected 2 clusters containing cluster 0 and cluster 1 subtitles, got clusters=%d c0=%v c1=%v",
			clusterCount, sawCluster0Sub, sawCluster1Sub)
	}
}

func buildSyntheticPGSMKV(t *testing.T, useZlib bool) ([]byte, *cmaf.MultiAudioIndex) {
	t.Helper()
	hvcc := sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4)
	makeHEVCFrame := func(tag byte) []byte {
		nal := []byte{19 << 1, 0x01, tag, 0x55}
		return append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
	}

	// Build raw Matroska PGS segment payload (without 10-byte PG+PTS+DTS .sup header).
	makePGSSeg := func(segType byte, payload []byte) []byte {
		out := make([]byte, 3+len(payload))
		out[0] = segType
		binary.BigEndian.PutUint16(out[1:3], uint16(len(payload)))
		copy(out[3:], payload)
		return out
	}
	makePCS := func(compState byte, objCount byte) []byte {
		p := make([]byte, 11)
		binary.BigEndian.PutUint16(p[0:2], 1920)
		binary.BigEndian.PutUint16(p[2:4], 1080)
		p[4] = 0x10
		p[7] = compState
		p[10] = objCount
		return makePGSSeg(0x16, p)
	}
	makeEND := func() []byte { return makePGSSeg(0x80, nil) }

	maybeCompress := func(raw []byte) []byte {
		if !useZlib {
			return raw
		}
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		if _, err := zw.Write(raw); err != nil {
			t.Fatalf("zlib write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("zlib close: %v", err)
		}
		return buf.Bytes()
	}

	infoElem := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 180_000.0)...,
	))
	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlElem(mkvIDCodecID, []byte("V_MPEGH/ISO/HEVC")),
		ebmlElem(mkvIDCodecPrivate, hvcc),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))

	pgsParts := [][]byte{
		ebmlUintElem(mkvIDTrackNumber, 3),
		ebmlUintElem(mkvIDTrackType, 17),
		ebmlElem(mkvIDCodecID, []byte("S_HDMV/PGS")),
	}
	if useZlib {
		// ContentEncodings -> ContentEncoding -> ContentCompression (default algo=0 zlib)
		comp := ebmlElem(0x5034, ebmlUintElem(0x4254, 0))
		enc := ebmlElem(0x6240, comp)
		pgsParts = append(pgsParts, ebmlElem(0x6D80, enc))
	}
	pgsEntry := ebmlElem(mkvIDTrackEntry, bytes.Join(pgsParts, nil))
	tracksElem := ebmlElem(mkvIDTracks, append(videoEntry, pgsEntry...))

	// Build 5 clusters:
	//   Cluster 0 (0ms):    PGS Epoch Start (obj=1) at 5s + END
	//   Cluster 1 (58000ms): PGS Epoch Start (obj=1) at 58s + END (active across 60s boundary!)
	//   Cluster 2 (62000ms): PGS Normal Update (obj=1) at 62s + END, then Clear (obj=0) at 65s + END
	//   Cluster 3 (120000ms): video only (empty window 2!)
	//   Cluster 4 (150000ms): video only
	sb := func(trackNum uint64, relTS int16, payload []byte) []byte {
		return ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(trackNum, relTS, true, cmaf.MKVLacingNone, payload))
	}
	c0 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 0),
		sb(1, 0, makeHEVCFrame(0x01)),
		sb(3, 5000, maybeCompress(append(makePCS(0x80, 1), makeEND()...))),
	}, nil))
	c1 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 58_000),
		sb(1, 0, makeHEVCFrame(0x02)),
		sb(3, 0, maybeCompress(makePCS(0x80, 1))),
		sb(3, 0, maybeCompress(makeEND())),
	}, nil))
	c2 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 62_000),
		sb(1, 0, makeHEVCFrame(0x03)),
		sb(3, 0, maybeCompress(append(makePCS(0x00, 1), makeEND()...))),
		sb(3, 3000, maybeCompress(append(makePCS(0x80, 0), makeEND()...))),
	}, nil))
	c3 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 120_000),
		sb(1, 0, makeHEVCFrame(0x04)),
	}, nil))
	c4 := ebmlElem(mkvIDCluster, bytes.Join([][]byte{
		ebmlUintElem(mkvIDClusterTimestamp, 150_000),
		sb(1, 0, makeHEVCFrame(0x05)),
	}, nil))

	ebmlHdr := ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
	relOff0 := int64(len(infoElem) + len(tracksElem))
	relOff1 := relOff0 + int64(len(c0))
	relOff2 := relOff1 + int64(len(c1))
	relOff3 := relOff2 + int64(len(c2))
	relOff4 := relOff3 + int64(len(c3))
	makeCuePt := func(ts uint64, relPos int64) []byte {
		return ebmlElem(mkvIDCuePoint, append(
			ebmlUintElem(mkvIDCueTime, ts),
			ebmlElem(mkvIDCueTrackPositions, append(
				ebmlUintElem(mkvIDCueTrack, 1),
				ebmlUintElem(mkvIDCueClusterPosition, uint64(relPos))...,
			))...,
		))
	}
	cuesElem := ebmlElem(mkvIDCues, bytes.Join([][]byte{
		makeCuePt(0, relOff0),
		makeCuePt(58_000, relOff1),
		makeCuePt(62_000, relOff2),
		makeCuePt(120_000, relOff3),
		makeCuePt(150_000, relOff4),
	}, nil))
	segBody := bytes.Join([][]byte{infoElem, tracksElem, c0, c1, c2, c3, c4, cuesElem}, nil)
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), uint64(len(segBody)))
	fileBytes := bytes.Join([][]byte{ebmlHdr, segHdr, segBody}, nil)
	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	off0 := segDataOff + relOff0
	off1 := segDataOff + relOff1
	off2 := segDataOff + relOff2
	off3 := segDataOff + relOff3
	off4 := segDataOff + relOff4
	cues := []cmaftest.MKVCueEntry{
		{CueTime: 0, TimeMS: 0, ClusterOffset: off0},
		{CueTime: 58_000, TimeMS: 58_000, ClusterOffset: off1},
		{CueTime: 62_000, TimeMS: 62_000, ClusterOffset: off2},
		{CueTime: 120_000, TimeMS: 120_000, ClusterOffset: off3},
		{CueTime: 150_000, TimeMS: 150_000, ClusterOffset: off4},
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecHEVC,
		Timescale:     1000,
		Duration:      180_000,
		Language:      "und",
		Width:         1920,
		Height:        1080,
		CodecConfig:   hvcc,
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    180_000,
		VideoTrack:    &vCfg,
		VideoTrackIdx: 0,
		SubtitleTracks: []cmaf.SubtitleTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         3,
				CodecID:             "S_HDMV/PGS",
			},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(fileBytes)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(fileBytes)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1},
			RawHeader:      cmaftest.BuildMKVRawHeader(ebmlHdr, infoElem, tracksElem),
			Cues:           cues,
		},
	}

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	return fileBytes, idx
}

func TestExtractMKVPGSSubtitleWindowRawAndZlibEpochRewind(t *testing.T) {
	rawFile, rawIdx := buildSyntheticPGSMKV(t, false)
	zlibFile, zlibIdx := buildSyntheticPGSMKV(t, true)

	// Window 0 [0, 60s): contains 5s Epoch Start and 58s Epoch Start.
	w0Raw, err := cmaf.ExtractMKVPGSSubtitleWindow(bytes.NewReader(rawFile), rawIdx, 3, 0, 60_000)
	if err != nil {
		t.Fatalf("w0 raw: %v", err)
	}
	w0Zlib, err := cmaf.ExtractMKVPGSSubtitleWindow(bytes.NewReader(zlibFile), zlibIdx, 3, 0, 60_000)
	if err != nil {
		t.Fatalf("w0 zlib: %v", err)
	}
	if !bytes.Equal(w0Raw, w0Zlib) {
		t.Fatalf("raw vs zlib window 0 mismatch: len(raw)=%d len(zlib)=%d", len(w0Raw), len(w0Zlib))
	}
	m0, err := subtitle.BuildPGSWindowManifest(w0Raw, 60_000)
	if err != nil || len(m0.Windows) == 0 || m0.Windows[0].CueCount != 2 {
		t.Fatalf("window 0 parsed manifest mismatch: %+v err=%v", m0, err)
	}

	// Window 1 [60s, 120s): MUST rewind to the 58s Epoch Start display set (still visible across 60s!)
	// and include the 62s Normal Update + 65s Clear.
	w1Raw, err := cmaf.ExtractMKVPGSSubtitleWindow(bytes.NewReader(rawFile), rawIdx, 3, 60_000, 120_000)
	if err != nil {
		t.Fatalf("w1 raw: %v", err)
	}
	w1Zlib, err := cmaf.ExtractMKVPGSSubtitleWindow(bytes.NewReader(zlibFile), zlibIdx, 3, 60_000, 120_000)
	if err != nil {
		t.Fatalf("w1 zlib: %v", err)
	}
	if !bytes.Equal(w1Raw, w1Zlib) {
		t.Fatalf("raw vs zlib window 1 mismatch")
	}
	if len(w1Raw) < 13 || w1Raw[0] != 'P' || w1Raw[1] != 'G' {
		t.Fatalf("window 1 missing PG magic: len=%d", len(w1Raw))
	}
	// First packet PTS must be 58s (58_000 * 90 = 5_220_000) proving Epoch-Start rewind!
	firstPTS90k := binary.BigEndian.Uint32(w1Raw[2:6])
	if firstPTS90k != 58_000*90 {
		t.Fatalf("window 1 first packet PTS90k = %d (%dms), want %d (58000ms Epoch Start rewind)",
			firstPTS90k, firstPTS90k/90, 58_000*90)
	}

	// Window 2 [120s, 180s): previous display set at 65s was a clear screen and no new cues -> empty 0-byte slice!
	w2Raw, err := cmaf.ExtractMKVPGSSubtitleWindow(bytes.NewReader(rawFile), rawIdx, 3, 120_000, 180_000)
	if err != nil {
		t.Fatalf("w2 raw: %v", err)
	}
	if len(w2Raw) != 0 {
		t.Fatalf("expected empty 0-byte slice for silent window 2, got %d bytes", len(w2Raw))
	}

	// Verify BuildMKVMultiAudioIndex (indexMultiAudioMKV) caches ContentEncodings directly at index build time.
	directZlibIdx, _, err := cmaf.BuildMKVMultiAudioIndex(bytes.NewReader(zlibFile), int64(len(zlibFile)), 0, nil)
	if err != nil {
		t.Fatalf("BuildMKVMultiAudioIndex(zlib PGS): %v", err)
	}
	w0DirectZlib, err := cmaf.ExtractMKVPGSSubtitleWindow(bytes.NewReader(zlibFile), directZlibIdx, 3, 0, 60_000)
	if err != nil {
		t.Fatalf("w0 direct zlib: %v", err)
	}
	if !bytes.Equal(w0DirectZlib, w0Raw) {
		t.Fatalf("direct-indexed zlib PGS window 0 mismatch: len=%d want=%d", len(w0DirectZlib), len(w0Raw))
	}
}
