package fmp4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

type synthMultiMP4Track struct {
	synthMP4Track
	language string
}

// buildMultiAudioSyntheticMP4 builds a synthetic non-fragmented MP4 with
// per-track ISO-639-2 language codes in mdhd.
func buildMultiAudioSyntheticMP4(movieTS, movieDur uint32, tracks []synthMultiMP4Track) []byte {
	ftypW := newBoxWriter(32)
	ftyp := ftypW.beginBox("ftyp")
	ftypW.fourCC("isom")
	ftypW.u32(0)
	ftypW.fourCC("isom")
	ftypW.endBox(ftyp)
	ftypBytes := ftypW.bytes()

	mdatBase := len(ftypBytes) + 8
	var mdatPayload []byte
	type trackLayout struct {
		chunkOffsets []uint64
		stsc         []mp4STSCEntry
	}
	layouts := make([]trackLayout, len(tracks))
	for ti, tr := range tracks {
		stride := tr.chunkStride
		if stride <= 0 {
			stride = 1
		}
		var offsets []uint64
		var stsc []mp4STSCEntry
		for s := 0; s < len(tr.samples); {
			chunkNum := uint32(len(offsets) + 1)
			offsets = append(offsets, uint64(mdatBase+len(mdatPayload)))
			cnt := stride
			if s+cnt > len(tr.samples) {
				cnt = len(tr.samples) - s
			}
			if len(stsc) == 0 || stsc[len(stsc)-1].samplesPerChunk != uint32(cnt) {
				stsc = append(stsc, mp4STSCEntry{firstChunk: chunkNum, samplesPerChunk: uint32(cnt)})
			}
			for k := 0; k < cnt; k++ {
				mdatPayload = append(mdatPayload, tr.samples[s+k]...)
			}
			s += cnt
		}
		layouts[ti] = trackLayout{chunkOffsets: offsets, stsc: stsc}
	}

	w := newBoxWriter(len(ftypBytes) + len(mdatPayload) + 4096)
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
		w.raw(identityMatrix[:])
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
		w.u16(encodeISO639Lang(tr.language))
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

		stco := w.beginFullBox("stco", 0, 0)
		w.u32(uint32(len(layouts[ti].chunkOffsets)))
		for _, off := range layouts[ti].chunkOffsets {
			w.u32(uint32(off))
		}
		w.endBox(stco)

		w.endBox(stbl)
		w.endBox(minf)
		w.endBox(mdia)
		w.endBox(trak)
	}
	w.endBox(moov)
	return w.bytes()
}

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
	// tkhd v1: version(1)+flags(3)+creation(8)+modification(8)+track_ID(4)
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
	// 2 GOPs of 4 video frames each (1s/GOP @ 4fps, timescale 90000 -> dur=22500/frame)
	// plus 2 audio tracks:
	//   - track 1: AAC-LC 48kHz stereo, language "eng", 4 samples/sec (dur=12000)
	//   - track 2: Opus 48kHz 5.1, language "jpn", 4 samples/sec (dur=12000)
	// All tracks share a non-zero elst empty edit of 500ms (t0 = 0.5s = 5_000_000 ticks)
	// to prove identical deterministic tfdt origin across video and all audio tracks.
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

	makeDelayELST := func(movieDelayMS uint32, movieDurMS uint32) []byte {
		w := newBoxWriter(36)
		w.u8(0)
		w.u24(0)
		w.u32(2)
		// Empty edit: 500ms delay
		w.u32(movieDelayMS)
		w.i32(-1)
		w.i16(1)
		w.i16(0)
		// Normal playback from media_time=0
		w.u32(movieDurMS)
		w.i32(0)
		w.i16(1)
		w.i16(0)
		return w.bytes()
	}
	elstBytes := makeDelayELST(500, 2000)

	opusDOps, err := OpusHeadToDOps(sampleOpusHead(6, 312, 48000, 0, 1, []byte{4, 2, 0, 4, 1, 2, 3, 5}))
	if err != nil {
		t.Fatalf("OpusHeadToDOps: %v", err)
	}

	mp4Bytes := buildMultiAudioSyntheticMP4(1000, 2500, []synthMultiMP4Track{
		{
			synthMP4Track: synthMP4Track{
				handler:     "vide",
				timescale:   90000,
				width:       1920,
				height:      1080,
				fourCC:      "avc1",
				cfgBoxType:  "avcC",
				cfgPayload:  sampleAVCC(4),
				elst:        elstBytes,
				stts:        []mp4STTSEntry{{count: 8, delta: 22500}},
				stss:        []uint32{1, 5},
				samples:     vSamples,
				chunkStride: 2,
			},
			language: "und",
		},
		{
			synthMP4Track: synthMP4Track{
				handler:     "soun",
				timescale:   48000,
				sampleRate:  48000,
				channels:    2,
				fourCC:      "mp4a",
				cfgBoxType:  "esds",
				cfgPayload:  BuildESDSPayload(sampleAACASC(2, 3, 2), 128000, 128000),
				elst:        elstBytes,
				stts:        []mp4STTSEntry{{count: 8, delta: 12000}},
				samples:     a0Samples,
				chunkStride: 2,
			},
			language: "eng",
		},
		{
			synthMP4Track: synthMP4Track{
				handler:     "soun",
				timescale:   48000,
				sampleRate:  48000,
				channels:    6,
				fourCC:      "Opus",
				cfgBoxType:  "dOps",
				cfgPayload:  opusDOps,
				elst:        elstBytes,
				stts:        []mp4STTSEntry{{count: 8, delta: 12000}},
				samples:     a1Samples,
				chunkStride: 2,
			},
			language: "jpn",
		},
	})

	r := bytes.NewReader(mp4Bytes)
	idx, err := IndexMultiAudio(r, int64(len(mp4Bytes)), 0, []int{1, 2})
	if err != nil {
		t.Fatalf("IndexMultiAudio(MP4): %v", err)
	}
	if idx.Container != "mp4" {
		t.Fatalf("Container = %q, want mp4", idx.Container)
	}
	if idx.OriginTicks != 5_000_000 {
		t.Fatalf("OriginTicks = %d, want 5000000 (0.5s)", idx.OriginTicks)
	}
	if idx.VideoTrack == nil || len(idx.AudioTracks) != 2 {
		t.Fatalf("unexpected tracks: video=%v audios=%d", idx.VideoTrack != nil, len(idx.AudioTracks))
	}

	// Verify exact RFC 6381 codec strings.
	vCodec, err := CodecString(*idx.VideoTrack)
	if err != nil || vCodec != "avc1.640028" {
		t.Fatalf("video CodecString = %q, err=%v, want avc1.640028", vCodec, err)
	}
	a0Codec, err := CodecString(idx.AudioTracks[0].Config)
	if err != nil || a0Codec != "mp4a.40.2" {
		t.Fatalf("audio0 CodecString = %q, err=%v, want mp4a.40.2", a0Codec, err)
	}
	a1Codec, err := CodecString(idx.AudioTracks[1].Config)
	if err != nil || a1Codec != "Opus" {
		t.Fatalf("audio1 CodecString = %q, err=%v, want Opus", a1Codec, err)
	}

	// Verify independent single-track init segments (track_ID = 1, ISO-639-2 language).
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

	// Verify media segments align on identical tfdt timeline origin across video, audio-0, audio-1.
	segs := idx.Segments(1 * TicksPerSecond)
	if len(segs) != 2 {
		t.Fatalf("Segments len = %d, want 2", len(segs))
	}
	expectedOriginTicks := []int64{5_000_000, 15_000_000} // 0.5s, 1.5s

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

		vTicks := rescaleInt64(int64(vTFDT), TicksPerSecond, int64(vTS))
		a0Ticks := rescaleInt64(int64(a0TFDT), TicksPerSecond, int64(a0TS))
		a1Ticks := rescaleInt64(int64(a1TFDT), TicksPerSecond, int64(a1TS))

		if vTicks != expectedOriginTicks[i] || a0Ticks != vTicks || a1Ticks != vTicks {
			t.Fatalf("seg %d tfdt timeline drift: video=%d ticks (tfdt=%d), audio0=%d ticks (tfdt=%d), audio1=%d ticks (tfdt=%d), want %d",
				i, vTicks, vTFDT, a0Ticks, a0TFDT, a1Ticks, a1TFDT, expectedOriginTicks[i])
		}

		// Verify ReadTrackSegment dispatches identically by container track index.
		byIdx, err := idx.ReadTrackSegment(r, 2, segSpec)
		if err != nil {
			t.Fatalf("ReadTrackSegment(2)[%d]: %v", i, err)
		}
		if byIdx.TrackID != 1 || byIdx.BaseMediaDecodeTime != a1TFDT || !bytes.Equal(byIdx.Samples[0].Data, a1Samples[i*4]) {
			t.Fatalf("ReadTrackSegment(2)[%d] mismatch", i)
		}
	}
}

func TestMultiAudioMKVDemuxAndTFDTAlignment(t *testing.T) {
	// Synthetic MKV with 1 HEVC video track + 2 audio tracks:
	//   - track 1 (index 0): HEVC Main L93 (1920x1080)
	//   - track 2 (index 1): AAC-LC 48kHz stereo, language "eng"
	//   - track 3 (index 2): AC-3 48kHz 5.1 (without CodecPrivate -> synthesized from syncframe), language "jpn"
	// Cues ONLY index track 1 (video), matching real-world Matroska files.
	// Clusters start at non-zero t0 = 1000ms (1s) and 2000ms (2s).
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
		ebmlUintElem(mkvIDTimestampScale, 1_000_000), // 1 ms
		ebmlFloat64Elem(mkvIDDuration, 3000.0)...,    // ends at 3000 ms
	)
	infoElem := ebmlElem(mkvIDInfo, infoPayload)

	videoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000), // 500 ms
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
		// 2 video frames at relTS 0, 500
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 0, true, MKVLacingNone, makeHEVCFrame(true, tag)))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, 500, false, MKVLacingNone, makeHEVCFrame(false, tag+1)))...)
		// 2 AAC frames for track 2 at relTS 0, 500
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 0, true, MKVLacingNone, []byte{0x21, tag, 0x01}))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, 500, true, MKVLacingNone, []byte{0x21, tag, 0x02}))...)
		// 2 AC-3 frames for track 3 at relTS 0, 500
		f0 := append([]byte(nil), ac3Frame...)
		f0[len(f0)-1] = tag
		f1 := append([]byte(nil), ac3Frame...)
		f1[len(f1)-1] = tag + 1
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, 0, true, MKVLacingNone, f0))...)
		body = append(body, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(3, 500, true, MKVLacingNone, f1))...)
		return ebmlElem(mkvIDCluster, body)
	}

	c0 := makeCluster(1000, 0x10) // t0 = 1.0s
	c1 := makeCluster(2000, 0x20) // t1 = 2.0s

	c0Pos := uint64(len(infoElem) + len(tracksElem))
	c1Pos := c0Pos + uint64(len(c0))

	// Cues ONLY reference video trackNumber = 1.
	makeCuePoint := func(cueTime, clusterPos uint64) []byte {
		tp := ebmlElem(mkvIDCueTrackPositions, append(
			ebmlUintElem(mkvIDCueTrack, 1),
			ebmlUintElem(mkvIDCueClusterPosition, clusterPos)...,
		))
		return ebmlElem(mkvIDCuePoint, append(ebmlUintElem(mkvIDCueTime, cueTime), tp...))
	}
	cuesElem := ebmlElem(mkvIDCues, append(makeCuePoint(1000, c0Pos), makeCuePoint(2000, c1Pos)...))

	segPayload := bytes.Join([][]byte{infoElem, tracksElem, c0, c1, cuesElem}, nil)
	mkvBytes := append(makeMKVHeader(), ebmlElem(mkvIDSegment, segPayload)...)

	r := bytes.NewReader(mkvBytes)
	idx, err := IndexMultiAudio(r, int64(len(mkvBytes)), 0, []int{1, 2})
	if err != nil {
		t.Fatalf("IndexMultiAudio(MKV): %v", err)
	}
	if idx.Container != "mkv" {
		t.Fatalf("Container = %q, want mkv", idx.Container)
	}
	if idx.OriginTicks != 1*TicksPerSecond {
		t.Fatalf("OriginTicks = %d, want %d", idx.OriginTicks, 1*TicksPerSecond)
	}

	// Verify RFC 6381 codec strings.
	vCodec, err := CodecString(*idx.VideoTrack)
	if err != nil || vCodec != "hvc1.1.6.L93.B0" {
		t.Fatalf("video CodecString = %q, err=%v", vCodec, err)
	}
	a0Codec, err := CodecString(idx.AudioTracks[0].Config)
	if err != nil || a0Codec != "mp4a.40.2" {
		t.Fatalf("audio0 CodecString = %q, err=%v", a0Codec, err)
	}
	a1Codec, err := CodecString(idx.AudioTracks[1].Config)
	if err != nil || a1Codec != "ac-3" {
		t.Fatalf("audio1 CodecString = %q, err=%v", a1Codec, err)
	}

	// Verify single-track init segments (track_ID = 1 + ISO-639-2 language).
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

	segs := idx.Segments(1 * TicksPerSecond)
	if len(segs) != 2 {
		t.Fatalf("Segments len = %d, want 2", len(segs))
	}
	wantTicks := []int64{1 * TicksPerSecond, 2 * TicksPerSecond}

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

		vTicks := rescaleInt64(int64(vTFDT), TicksPerSecond, int64(vTS))
		a0Ticks := rescaleInt64(int64(a0TFDT), TicksPerSecond, int64(a0TS))
		a1Ticks := rescaleInt64(int64(a1TFDT), TicksPerSecond, int64(a1TS))

		if vTicks != wantTicks[i] || a0Ticks != vTicks || a1Ticks != vTicks {
			t.Fatalf("seg %d MKV tfdt drift: v=%d a0=%d a1=%d want=%d", i, vTicks, a0Ticks, a1Ticks, wantTicks[i])
		}
	}
}

func TestSingleTrackInitHelpersAndValidation(t *testing.T) {
	// Language normalization: BCP-47 / ISO-639-1 -> ISO-639-2 in mdhd.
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
		initBytes, err := BuildAudioOnlyInitSegment(TrackConfig{
			TrackID:     99, // must be forced to 1
			Codec:       CodecAAC,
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

	// Reject mismatched codec kinds.
	if _, err := BuildVideoOnlyInitSegment(TrackConfig{Codec: CodecAAC, Timescale: 48000}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for audio codec in BuildVideoOnlyInitSegment, got %v", err)
	}
	if _, err := BuildAudioOnlyInitSegment(TrackConfig{Codec: CodecH264, Timescale: 90000}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for video codec in BuildAudioOnlyInitSegment, got %v", err)
	}

	// Reject invalid IndexMultiAudio inputs.
	dummy := bytes.NewReader(make([]byte, 32))
	if _, err := IndexMultiAudio(dummy, 32, -1, nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for no tracks, got %v", err)
	}
	if _, err := IndexMultiAudio(dummy, 32, 0, []int{0}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for duplicate video/audio index, got %v", err)
	}
	if _, err := IndexMultiAudio(dummy, 32, 0, []int{1, 1}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for duplicate audio index, got %v", err)
	}
	if _, err := IndexMultiAudio(dummy, 32, 0, []int{-1}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for negative audio index, got %v", err)
	}
}
