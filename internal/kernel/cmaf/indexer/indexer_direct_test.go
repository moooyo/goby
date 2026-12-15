package indexer_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"reflect"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/indexer"
)

// --- Synthetic MP4 container fixture builder (real ftyp + mdat + moov) ---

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

func sampleAVCC() []byte {
	// Minimal valid H.264 avcC (High profile, level 4.0, 4-byte NAL length).
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40, 0x78, 0x02, 0x27, 0xE5, 0xC0, 0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xC0, 0x3C, 0x60, 0xC6, 0x58}
	pps := []byte{0x68, 0xEB, 0xEC, 0xB2, 0x2C}
	var b []byte
	b = append(b, 1, sps[1], sps[2], sps[3], 0xFF, 0xE1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

func sampleESDSAACLC48kStereo() []byte {
	// FullBox esds wrapping an ES_Descriptor with objectTypeIndication=0x40 (AAC)
	// and AudioSpecificConfig [0x11, 0x90] (AAC-LC, 48kHz, 2ch).
	asc := []byte{0x11, 0x90}
	decSpec := append([]byte{0x05, byte(len(asc))}, asc...)
	decCfgBody := make([]byte, 13)
	decCfgBody[0] = 0x40 // Audio ISO/IEC 14496-3
	decCfgBody[1] = 0x15 // audioStream
	decCfgBody = append(decCfgBody, decSpec...)
	decCfg := append([]byte{0x04, byte(len(decCfgBody))}, decCfgBody...)
	slCfg := []byte{0x06, 0x01, 0x02}
	esBody := []byte{0x00, 0x01, 0x00}
	esBody = append(esBody, decCfg...)
	esBody = append(esBody, slCfg...)
	esDescr := append([]byte{0x03, byte(len(esBody))}, esBody...)
	return mp4FullBoxBytes("esds", 0, 0, esDescr)
}

func encodeISO639(lang string) uint16 {
	return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
}

func buildRealSyntheticMP4(videoSamplesCount, audioSamplesCount int, useCO64 bool) []byte {
	ftyp := mp4BoxBytes("ftyp", []byte("isom\x00\x00\x02\x00isomiso2avc1mp41"))

	// Lay out mdat sample payloads after ftyp + 8-byte mdat header.
	mdatHeaderStart := len(ftyp)
	mdatDataStart := uint64(mdatHeaderStart + 8)
	var mdatPayload []byte

	// Video samples (25fps, 40ms/frame @ 25000 timescale -> delta=1000).
	const videoChunkStride = 5
	vSizes := make([]uint32, videoSamplesCount)
	var vChunkOffsets []uint64
	var vSTSS []uint32
	vCTTS := make([]cmaf.MP4CTTSEntry, videoSamplesCount)

	for i := 0; i < videoSamplesCount; i++ {
		if i%videoChunkStride == 0 {
			vChunkOffsets = append(vChunkOffsets, mdatDataStart+uint64(len(mdatPayload)))
		}
		isSync := i%25 == 0
		if isSync {
			vSTSS = append(vSTSS, uint32(i+1))
		}
		nalType := byte(0x41) // non-IDR slice
		if isSync {
			nalType = 0x65 // IDR slice
		}
		nalLen := 16 + (i%9)*4
		nal := make([]byte, nalLen)
		nal[0] = nalType
		nal[1] = byte(i)
		nal[2] = byte(i >> 8)
		sample := append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
		mdatPayload = append(mdatPayload, sample...)
		vSizes[i] = uint32(len(sample))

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
		vCTTS[i] = cmaf.MP4CTTSEntry{Count: 1, Offset: cts}
	}

	// Audio track 0: AAC-LC 48kHz stereo, variable size.
	const audioChunkStride = 4
	a0Sizes := make([]uint32, audioSamplesCount)
	var a0ChunkOffsets []uint64
	for i := 0; i < audioSamplesCount; i++ {
		if i%audioChunkStride == 0 {
			a0ChunkOffsets = append(a0ChunkOffsets, mdatDataStart+uint64(len(mdatPayload)))
		}
		frame := make([]byte, 8+(i%5))
		frame[0] = 0x21
		frame[1] = byte(i)
		mdatPayload = append(mdatPayload, frame...)
		a0Sizes[i] = uint32(len(frame))
	}

	// Audio track 1: AC-3 48kHz 5.1, constant size.
	const a1ConstSize = 12
	var a1ChunkOffsets []uint64
	for i := 0; i < audioSamplesCount; i++ {
		if i%audioChunkStride == 0 {
			a1ChunkOffsets = append(a1ChunkOffsets, mdatDataStart+uint64(len(mdatPayload)))
		}
		frame := make([]byte, a1ConstSize)
		frame[0] = 0x0B
		frame[1] = 0x77
		frame[2] = byte(i)
		mdatPayload = append(mdatPayload, frame...)
	}

	mdat := mp4BoxBytes("mdat", mdatPayload)

	movieDurationMS := uint32(videoSamplesCount*40 + 500)
	// mvhd v0 (96 bytes payload after version+flags).
	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], 1000)            // timescale
	binary.BigEndian.PutUint32(mvhdBody[12:16], movieDurationMS) // duration
	mvhd := mp4FullBoxBytes("mvhd", 0, 0, mvhdBody)

	buildTKHD := func(trackID uint32, w, h uint16) []byte {
		b := make([]byte, 80)
		binary.BigEndian.PutUint32(b[8:12], trackID)
		binary.BigEndian.PutUint32(b[16:20], movieDurationMS)
		// Unity matrix at offset 36 (32 + 4 = 36 inside body after 4B version+flags -> offset 40 in FullBox payload).
		// Wait: parseTKHDMatrix checks mOff = 32 + 8 = 40 in FullBox payload (which includes 4B version+flags).
		// So in b (without 4B version+flags), matrix starts at offset 36!
		binary.BigEndian.PutUint32(b[36:40], 0x00010000) // a = 1.0
		binary.BigEndian.PutUint32(b[52:56], 0x00010000) // d = 1.0
		binary.BigEndian.PutUint32(b[68:72], 0x40000000) // w = 1.0
		binary.BigEndian.PutUint32(b[72:76], uint32(w)<<16)
		binary.BigEndian.PutUint32(b[76:80], uint32(h)<<16)
		return mp4FullBoxBytes("tkhd", 0, 3, b)
	}

	buildMDHD := func(ts uint32, dur uint32, lang string) []byte {
		b := make([]byte, 20)
		binary.BigEndian.PutUint32(b[8:12], ts)
		binary.BigEndian.PutUint32(b[12:16], dur)
		binary.BigEndian.PutUint16(b[16:18], encodeISO639(lang))
		return mp4FullBoxBytes("mdhd", 0, 0, b)
	}

	buildHDLR := func(handler string) []byte {
		b := make([]byte, 21)
		copy(b[4:8], handler)
		return mp4FullBoxBytes("hdlr", 0, 0, b)
	}

	buildSTSC := func(sampleCount, stride int) []byte {
		var entries [][3]uint32
		fullChunks := sampleCount / stride
		rem := sampleCount % stride
		if fullChunks > 0 {
			entries = append(entries, [3]uint32{1, uint32(stride), 1})
		}
		if rem > 0 {
			entries = append(entries, [3]uint32{uint32(fullChunks + 1), uint32(rem), 1})
		}
		b := binary.BigEndian.AppendUint32(nil, uint32(len(entries)))
		for _, e := range entries {
			b = binary.BigEndian.AppendUint32(b, e[0])
			b = binary.BigEndian.AppendUint32(b, e[1])
			b = binary.BigEndian.AppendUint32(b, e[2])
		}
		return mp4FullBoxBytes("stsc", 0, 0, b)
	}

	buildChunkOffsets := func(offsets []uint64, force64 bool) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(len(offsets)))
		if force64 {
			for _, off := range offsets {
				b = binary.BigEndian.AppendUint64(b, off)
			}
			return mp4FullBoxBytes("co64", 0, 0, b)
		}
		for _, off := range offsets {
			b = binary.BigEndian.AppendUint32(b, uint32(off))
		}
		return mp4FullBoxBytes("stco", 0, 0, b)
	}

	buildSTSZ := func(constSz uint32, count int, sizes []uint32) []byte {
		b := binary.BigEndian.AppendUint32(nil, constSz)
		b = binary.BigEndian.AppendUint32(b, uint32(count))
		if constSz == 0 {
			for _, sz := range sizes {
				b = binary.BigEndian.AppendUint32(b, sz)
			}
		}
		return mp4FullBoxBytes("stsz", 0, 0, b)
	}

	buildSTTS := func(count, delta uint32) []byte {
		b := binary.BigEndian.AppendUint32(nil, 1)
		b = binary.BigEndian.AppendUint32(b, count)
		b = binary.BigEndian.AppendUint32(b, delta)
		return mp4FullBoxBytes("stts", 0, 0, b)
	}

	// Video stsd: avc1 + avcC + pasp + colr(nclx)
	vEntry := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntry[6:8], 1)     // data_reference_index
	binary.BigEndian.PutUint16(vEntry[24:26], 1920)
	binary.BigEndian.PutUint16(vEntry[26:28], 1080)
	vEntry = append(vEntry, mp4BoxBytes("avcC", sampleAVCC())...)
	vEntry = append(vEntry, mp4BoxBytes("pasp", []byte{0, 0, 0, 1, 0, 0, 0, 1})...)
	vEntry = append(vEntry, mp4BoxBytes("colr", []byte{'n', 'c', 'l', 'x', 0, 1, 0, 1, 0, 1, 0x00})...)
	vSTSD := mp4FullBoxBytes("stsd", 0, 0, append(binary.BigEndian.AppendUint32(nil, 1), mp4BoxBytes("avc1", vEntry)...))

	// Video ctts (version 1 signed offsets)
	cttsBody := binary.BigEndian.AppendUint32(nil, uint32(len(vCTTS)))
	for _, e := range vCTTS {
		cttsBody = binary.BigEndian.AppendUint32(cttsBody, e.Count)
		cttsBody = binary.BigEndian.AppendUint32(cttsBody, uint32(e.Offset))
	}
	vCTTSBox := mp4FullBoxBytes("ctts", 1, 0, cttsBody)

	// Video stss
	stssBody := binary.BigEndian.AppendUint32(nil, uint32(len(vSTSS)))
	for _, s := range vSTSS {
		stssBody = binary.BigEndian.AppendUint32(stssBody, s)
	}
	vSTSSBox := mp4FullBoxBytes("stss", 0, 0, stssBody)

	// Video elst (+500ms empty delay at movie timescale 1000)
	elstBody := binary.BigEndian.AppendUint32(nil, 2)
	// Entry 0: empty edit 500ms
	elstBody = binary.BigEndian.AppendUint32(elstBody, 500)
	elstBody = binary.BigEndian.AppendUint32(elstBody, 0xFFFFFFFF) // media_time = -1
	elstBody = binary.BigEndian.AppendUint16(elstBody, 1)
	elstBody = binary.BigEndian.AppendUint16(elstBody, 0)
	// Entry 1: media from 0
	elstBody = binary.BigEndian.AppendUint32(elstBody, uint32(videoSamplesCount*40))
	elstBody = binary.BigEndian.AppendUint32(elstBody, 0)
	elstBody = binary.BigEndian.AppendUint16(elstBody, 1)
	elstBody = binary.BigEndian.AppendUint16(elstBody, 0)
	vEDTS := mp4BoxBytes("edts", mp4FullBoxBytes("elst", 0, 0, elstBody))

	var vSTBLPayload []byte
	vSTBLPayload = append(vSTBLPayload, vSTSD...)
	vSTBLPayload = append(vSTBLPayload, buildSTTS(uint32(videoSamplesCount), 1000)...)
	vSTBLPayload = append(vSTBLPayload, vCTTSBox...)
	vSTBLPayload = append(vSTBLPayload, vSTSSBox...)
	vSTBLPayload = append(vSTBLPayload, buildSTSC(videoSamplesCount, videoChunkStride)...)
	vSTBLPayload = append(vSTBLPayload, buildChunkOffsets(vChunkOffsets, useCO64)...)
	vSTBLPayload = append(vSTBLPayload, buildSTSZ(0, videoSamplesCount, vSizes)...)

	var vTrakPayload []byte
	vTrakPayload = append(vTrakPayload, buildTKHD(1, 1920, 1080)...)
	vTrakPayload = append(vTrakPayload, vEDTS...)
	vTrakPayload = append(vTrakPayload, mp4BoxBytes("mdia",
		bytes.Join([][]byte{
			buildMDHD(25000, uint32(videoSamplesCount*1000), "und"),
			buildHDLR("vide"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", vSTBLPayload)),
		}, nil),
	)...)
	vTrak := mp4BoxBytes("trak", vTrakPayload)

	// Audio 0 stsd: mp4a + esds
	a0Entry := make([]byte, 28)
	binary.BigEndian.PutUint16(a0Entry[6:8], 1)
	binary.BigEndian.PutUint16(a0Entry[16:18], 2)       // channels
	binary.BigEndian.PutUint16(a0Entry[18:20], 16)      // sample size
	binary.BigEndian.PutUint32(a0Entry[24:28], 48000<<16)
	a0Entry = append(a0Entry, sampleESDSAACLC48kStereo()...)
	a0STSD := mp4FullBoxBytes("stsd", 0, 0, append(binary.BigEndian.AppendUint32(nil, 1), mp4BoxBytes("mp4a", a0Entry)...))

	audioDelta := uint32((videoSamplesCount * 40 * 48) / max(audioSamplesCount, 1))
	a0STBL := bytes.Join([][]byte{
		a0STSD,
		buildSTTS(uint32(audioSamplesCount), audioDelta),
		buildSTSC(audioSamplesCount, audioChunkStride),
		buildChunkOffsets(a0ChunkOffsets, false),
		buildSTSZ(0, audioSamplesCount, a0Sizes),
	}, nil)
	a0Trak := mp4BoxBytes("trak", bytes.Join([][]byte{
		buildTKHD(2, 0, 0),
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			buildMDHD(48000, uint32(audioSamplesCount)*audioDelta, "eng"),
			buildHDLR("soun"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", a0STBL)),
		}, nil)),
	}, nil))

	// Audio 1 stsd: ac-3 + dac3 (constant sample size)
	a1Entry := make([]byte, 28)
	binary.BigEndian.PutUint16(a1Entry[6:8], 1)
	binary.BigEndian.PutUint16(a1Entry[16:18], 6)
	binary.BigEndian.PutUint16(a1Entry[18:20], 16)
	binary.BigEndian.PutUint32(a1Entry[24:28], 48000<<16)
	a1Entry = append(a1Entry, mp4BoxBytes("dac3", []byte{0x10, 0x3D, 0xC0})...)
	a1STSD := mp4FullBoxBytes("stsd", 0, 0, append(binary.BigEndian.AppendUint32(nil, 1), mp4BoxBytes("ac-3", a1Entry)...))

	a1STBL := bytes.Join([][]byte{
		a1STSD,
		buildSTTS(uint32(audioSamplesCount), audioDelta),
		buildSTSC(audioSamplesCount, audioChunkStride),
		buildChunkOffsets(a1ChunkOffsets, false),
		buildSTSZ(a1ConstSize, audioSamplesCount, nil),
	}, nil)
	a1Trak := mp4BoxBytes("trak", bytes.Join([][]byte{
		buildTKHD(3, 0, 0),
		mp4BoxBytes("mdia", bytes.Join([][]byte{
			buildMDHD(48000, uint32(audioSamplesCount)*audioDelta, "jpn"),
			buildHDLR("soun"),
			mp4BoxBytes("minf", mp4BoxBytes("stbl", a1STBL)),
		}, nil)),
	}, nil))

	moov := mp4BoxBytes("moov", bytes.Join([][]byte{mvhd, vTrak, a0Trak, a1Trak}, nil))
	return bytes.Join([][]byte{ftyp, mdat, moov}, nil)
}

// --- Synthetic Matroska container fixture builder ---

func ebmlID(id uint32) []byte {
	switch {
	case id <= 0xFF:
		return []byte{byte(id)}
	case id <= 0xFFFF:
		return []byte{byte(id >> 8), byte(id)}
	case id <= 0xFFFFFF:
		return []byte{byte(id >> 16), byte(id >> 8), byte(id)}
	default:
		return []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	}
}

func ebmlSize(sz uint64) []byte {
	for n := uint(1); n <= 8; n++ {
		if sz <= (uint64(1)<<(7*n))-2 {
			var tmp [8]byte
			v := sz
			for i := int(n) - 1; i >= 0; i-- {
				tmp[i] = byte(v & 0xFF)
				v >>= 8
			}
			tmp[0] |= byte(0x80) >> (n - 1)
			return tmp[:n]
		}
	}
	return []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
}

func ebmlEl(id uint32, payload []byte) []byte {
	out := ebmlID(id)
	out = append(out, ebmlSize(uint64(len(payload)))...)
	return append(out, payload...)
}

func ebmlUintEl(id uint32, v uint64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	start := 7
	for i := 0; i < 7; i++ {
		if tmp[i] != 0 {
			start = i
			break
		}
	}
	return ebmlEl(id, tmp[start:])
}

func ebmlFloat64El(id uint32, v float64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], math.Float64bits(v))
	return ebmlEl(id, tmp[:])
}

func mkvSimpleBlock(trackNum uint8, relTS int16, keyframe bool, frame []byte) []byte {
	var flags byte
	if keyframe {
		flags |= 0x80
	}
	body := make([]byte, 4+len(frame))
	body[0] = 0x80 | trackNum
	binary.BigEndian.PutUint16(body[1:3], uint16(relTS))
	body[3] = flags
	copy(body[4:], frame)
	return ebmlEl(0xA3, body)
}

func buildRealSyntheticMKV(numClusters int) []byte {
	ebmlHdr := ebmlEl(0x1A45DFA3, ebmlEl(0x4282, []byte("matroska")))

	// Info: TimestampScale=1_000_000 (1ms), Duration = numClusters * 1000ms.
	infoPayload := bytes.Join([][]byte{
		ebmlUintEl(0x2AD7B1, 1_000_000),
		ebmlFloat64El(0x4489, float64(numClusters*1000)),
	}, nil)
	infoEl := ebmlEl(0x1549A966, infoPayload)

	// Track 1: H.264 video with Colour metadata.
	colourEl := ebmlEl(0x55B0, bytes.Join([][]byte{
		ebmlUintEl(0x55BB, 9), // BT.2020 primaries
		ebmlUintEl(0x55BA, 16), // PQ transfer
		ebmlUintEl(0x55B1, 9), // BT.2020nc matrix
		ebmlUintEl(0x55B9, 1), // limited range
		ebmlUintEl(0x55BC, 1000),
		ebmlUintEl(0x55BD, 400),
	}, nil))
	videoEntry := ebmlEl(0xAE, bytes.Join([][]byte{
		ebmlUintEl(0xD7, 1),                // TrackNumber=1
		ebmlUintEl(0x83, 1),                // TrackType=video
		ebmlUintEl(0x23E383, 40_000_000),   // DefaultDuration=40ms (25fps)
		ebmlEl(0x86, []byte("V_MPEG4/ISO/AVC")),
		ebmlEl(0x63A2, sampleAVCC()),
		ebmlEl(0xE0, bytes.Join([][]byte{
			ebmlUintEl(0xB0, 1920),
			ebmlUintEl(0xBA, 1080),
			colourEl,
		}, nil)),
	}, nil))

	// Track 2: AAC-LC stereo audio (CMAF-muxable).
	aacEntry := ebmlEl(0xAE, bytes.Join([][]byte{
		ebmlUintEl(0xD7, 2),
		ebmlUintEl(0x83, 2),
		ebmlUintEl(0x23E383, 21_333_333),
		ebmlEl(0x536E, []byte("English Stereo")),
		ebmlEl(0x22B59C, []byte("eng")),
		ebmlEl(0x86, []byte("A_AAC")),
		ebmlEl(0x63A2, []byte{0x11, 0x90}),
		ebmlEl(0xE1, bytes.Join([][]byte{
			ebmlFloat64El(0xB5, 48000),
			ebmlUintEl(0x9F, 2),
		}, nil)),
	}, nil))

	// Track 3: TrueHD 7.1 audio (non-CMAF muxable).
	truehdEntry := ebmlEl(0xAE, bytes.Join([][]byte{
		ebmlUintEl(0xD7, 3),
		ebmlUintEl(0x83, 2),
		ebmlEl(0x536E, []byte("Japanese TrueHD")),
		ebmlEl(0x22B59C, []byte("jpn")),
		ebmlEl(0x86, []byte("A_TRUEHD")),
		ebmlEl(0xE1, bytes.Join([][]byte{
			ebmlFloat64El(0xB5, 48000),
			ebmlUintEl(0x9F, 8),
		}, nil)),
	}, nil))

	// Track 4: UTF-8 SRT subtitle track.
	subEntry := ebmlEl(0xAE, bytes.Join([][]byte{
		ebmlUintEl(0xD7, 4),
		ebmlUintEl(0x83, 17),
		ebmlUintEl(0x88, 1), // FlagDefault
		ebmlEl(0x536E, []byte("English SDH")),
		ebmlEl(0x22B59C, []byte("eng")),
		ebmlEl(0x86, []byte("S_TEXT/UTF8")),
	}, nil))

	tracksEl := ebmlEl(0x1654AE6B, bytes.Join([][]byte{videoEntry, aacEntry, truehdEntry, subEntry}, nil))

	// Build Clusters and record relative offsets after SeekHead + Info + Tracks.
	// Use a fixed-size SeekHead placeholder (actually compute exact positions in two passes).
	var clustersBuf bytes.Buffer
	clusterRelOffsets := make([]int64, numClusters)
	for c := 0; c < numClusters; c++ {
		clusterTS := uint64(c * 1000)
		// Include B-frame reordered PTS: 0 (IDR), +80 (P), +40 (B), +120 (P) -> reorder depth = 1.
		idr := append(binary.BigEndian.AppendUint32(nil, 8), 0x65, byte(c), 0, 0, 1, 2, 3, 4)
		nonIDR := append(binary.BigEndian.AppendUint32(nil, 6), 0x41, byte(c), 1, 2, 3, 4)
		aacFrame := []byte{0x21, byte(c), 0xAA, 0xBB, 0xCC}

		cBody := bytes.Join([][]byte{
			ebmlUintEl(0xE7, clusterTS),
			mkvSimpleBlock(1, 0, true, idr),
			mkvSimpleBlock(1, 80, false, nonIDR),
			mkvSimpleBlock(1, 40, false, nonIDR),
			mkvSimpleBlock(1, 120, false, nonIDR),
			mkvSimpleBlock(2, 0, true, aacFrame),
			mkvSimpleBlock(2, 500, true, aacFrame),
		}, nil)
		clusterRelOffsets[c] = int64(clustersBuf.Len())
		clustersBuf.Write(ebmlEl(0x1F43B675, cBody))
	}

	// Build SeekHead pointing to Info, Tracks, Cues.
	makeSeekHead := func(infoPos, tracksPos, cuesPos uint64) []byte {
		seekEntry := func(targetID uint32, pos uint64) []byte {
			return ebmlEl(0x4DBB, append(ebmlEl(0x53AB, ebmlID(targetID)), ebmlUintEl(0x53AC, pos)...))
		}
		return ebmlEl(0x114D9B74, bytes.Join([][]byte{
			seekEntry(0x1549A966, infoPos),
			seekEntry(0x1654AE6B, tracksPos),
			seekEntry(0x1C53BB6B, cuesPos),
		}, nil))
	}

	// Converge SeekHead size (1-2 iterations).
	var seekHeadEl, cuesEl []byte
	for iter := 0; iter < 4; iter++ {
		shLen := uint64(len(seekHeadEl))
		infoPos := shLen
		tracksPos := infoPos + uint64(len(infoEl))
		clustersBase := tracksPos + uint64(len(tracksEl))
		cuesPos := clustersBase + uint64(clustersBuf.Len())
		nextSH := makeSeekHead(infoPos, tracksPos, cuesPos)
		if len(nextSH) == len(seekHeadEl) {
			seekHeadEl = nextSH
			var cuesPayload bytes.Buffer
			for c := 0; c < numClusters; c++ {
				tp := ebmlEl(0xB7, append(ebmlUintEl(0xF7, 1), ebmlUintEl(0xF1, clustersBase+uint64(clusterRelOffsets[c]))...))
				cuesPayload.Write(ebmlEl(0xBB, append(ebmlUintEl(0xB3, uint64(c*1000)), tp...)))
			}
			cuesEl = ebmlEl(0x1C53BB6B, cuesPayload.Bytes())
			break
		}
		seekHeadEl = nextSH
	}

	segBody := bytes.Join([][]byte{seekHeadEl, infoEl, tracksEl, clustersBuf.Bytes(), cuesEl}, nil)
	segEl := ebmlEl(0x18538067, segBody)
	return append(ebmlHdr, segEl...)
}

// --- Parity Tests ---

func TestDirectBuildParityMP4(t *testing.T) {
	for _, tc := range []struct {
		name    string
		useCO64 bool
	}{
		{name: "stco32", useCO64: false},
		{name: "co64", useCO64: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 2,500 video samples (> 2*MP4TimeCheckpointInterval & triggers Section 2 deflate).
			mp4Data := buildRealSyntheticMP4(2500, 250, tc.useCO64)
			r := bytes.NewReader(mp4Data)
			size := int64(len(mp4Data))
			const mtimeNS int64 = 1735689600_000000000

			directIdx, directPrebuilt, err := indexer.BuildMultiAudioIndex(r, size, 0, []int{1, 2})
			if err != nil {
				t.Fatalf("BuildMultiAudioIndex(mp4): %v", err)
			}
			directMP4Idx, directMP4Prebuilt, err := indexer.BuildMP4MultiAudioIndex(r, size, 0, []int{1, 2})
			if err != nil {
				t.Fatalf("BuildMP4MultiAudioIndex(mp4): %v", err)
			}
			if !reflect.DeepEqual(directIdx, directMP4Idx) || !reflect.DeepEqual(directPrebuilt, directMP4Prebuilt) {
				t.Fatal("BuildMultiAudioIndex and BuildMP4MultiAudioIndex diverged")
			}

			blob, err := indexer.BuildIndexBlob(r, size, 0, []int{1, 2}, mtimeNS)
			if err != nil {
				t.Fatalf("BuildIndexBlob(mp4): %v", err)
			}
			rtIdx, rtPrebuilt, err := cmaf.UnmarshalMultiAudioIndex(blob, size)
			if err != nil {
				t.Fatalf("UnmarshalMultiAudioIndex(mp4): %v", err)
			}

			if !reflect.DeepEqual(directIdx, rtIdx) {
				t.Fatalf("MP4 direct MultiAudioIndex differs from round-tripped index:\ndirect=%+v\nroundtrip=%+v", directIdx, rtIdx)
			}
			if !reflect.DeepEqual(directPrebuilt, rtPrebuilt) {
				t.Fatal("MP4 direct PrebuiltInits differs from round-tripped PrebuiltInits")
			}
			if directIdx.SourceFileSize() != size {
				t.Fatalf("SourceFileSize() = %d, want %d", directIdx.SourceFileSize(), size)
			}
			if directIdx.MemoryBytes() != rtIdx.MemoryBytes() {
				t.Fatalf("MemoryBytes() = %d, want %d", directIdx.MemoryBytes(), rtIdx.MemoryBytes())
			}

			// Verify marshaling directIdx + directPrebuilt produces byte-identical goby.idx.v2 blob.
			reBlob, err := cmaf.MarshalMultiAudioIndex(directIdx, mtimeNS, cmaf.IndexEncodeOptions{
				IncludePrebuiltInits: true,
				PrebuiltInits:        directPrebuilt,
			})
			if err != nil {
				t.Fatalf("MarshalMultiAudioIndex(direct mp4): %v", err)
			}
			if !bytes.Equal(reBlob, blob) {
				t.Fatalf("marshaled direct MP4 blob differs from BuildIndexBlob (%d vs %d bytes)", len(reBlob), len(blob))
			}

			// Verify segment schedule and actual remuxed video + audio media segments are byte-identical.
			segs := directIdx.Segments(4000)
			if !reflect.DeepEqual(segs, rtIdx.Segments(4000)) || len(segs) == 0 {
				t.Fatalf("Segments mismatch or empty (len=%d)", len(segs))
			}
			for _, segIdx := range []int{0, len(segs) / 2, len(segs) - 1} {
				vDirect, err := directIdx.BuildVideoMediaSegment(r, uint32(segIdx+1), segs[segIdx])
				if err != nil {
					t.Fatalf("direct BuildVideoMediaSegment(%d): %v", segIdx, err)
				}
				vRT, err := rtIdx.BuildVideoMediaSegment(r, uint32(segIdx+1), segs[segIdx])
				if err != nil {
					t.Fatalf("rt BuildVideoMediaSegment(%d): %v", segIdx, err)
				}
				if !bytes.Equal(vDirect, vRT) {
					t.Fatalf("video segment %d bytes differ between direct and round-trip", segIdx)
				}
				for audioPos := range directIdx.AudioTracks {
					aDirect, err := directIdx.BuildAudioMediaSegment(r, audioPos, uint32(segIdx+1), segs[segIdx])
					if err != nil {
						t.Fatalf("direct BuildAudioMediaSegment(track=%d, seg=%d): %v", audioPos, segIdx, err)
					}
					aRT, err := rtIdx.BuildAudioMediaSegment(r, audioPos, uint32(segIdx+1), segs[segIdx])
					if err != nil {
						t.Fatalf("rt BuildAudioMediaSegment(track=%d, seg=%d): %v", audioPos, segIdx, err)
					}
					if !bytes.Equal(aDirect, aRT) {
						t.Fatalf("audio %d segment %d bytes differ between direct and round-trip", audioPos, segIdx)
					}
				}
			}
		})
	}
}

func TestDirectBuildParityMKV(t *testing.T) {
	// 250 clusters (> 4 KiB Section 2 to exercise deflate compression) with B-frame reorder,
	// CMAF audio, non-CMAF TrueHD audio, and embedded UTF-8 subtitle track.
	mkvData := buildRealSyntheticMKV(250)
	r := bytes.NewReader(mkvData)
	size := int64(len(mkvData))
	const mtimeNS int64 = 1735689600_000000000

	directIdx, directPrebuilt, err := indexer.BuildMultiAudioIndex(r, size, 0, []int{1, 2})
	if err != nil {
		t.Fatalf("BuildMultiAudioIndex(mkv): %v", err)
	}
	directMKVIdx, directMKVPrebuilt, err := indexer.BuildMKVMultiAudioIndex(r, size, 0, []int{1, 2})
	if err != nil {
		t.Fatalf("BuildMKVMultiAudioIndex(mkv): %v", err)
	}
	if !reflect.DeepEqual(directIdx, directMKVIdx) || !reflect.DeepEqual(directPrebuilt, directMKVPrebuilt) {
		t.Fatal("BuildMultiAudioIndex and BuildMKVMultiAudioIndex diverged")
	}

	blob, err := indexer.BuildIndexBlob(r, size, 0, []int{1, 2}, mtimeNS)
	if err != nil {
		t.Fatalf("BuildIndexBlob(mkv): %v", err)
	}
	rtIdx, rtPrebuilt, err := cmaf.UnmarshalMultiAudioIndex(blob, size)
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(mkv): %v", err)
	}

	if !reflect.DeepEqual(directIdx, rtIdx) {
		t.Fatalf("MKV direct MultiAudioIndex differs from round-tripped index:\ndirect=%+v\nroundtrip=%+v", directIdx, rtIdx)
	}
	if !reflect.DeepEqual(directPrebuilt, rtPrebuilt) {
		t.Fatal("MKV direct PrebuiltInits differs from round-tripped PrebuiltInits")
	}
	if directIdx.GlobalMaxReorderDepth != 1 || directIdx.VideoReorderShift <= 0 {
		t.Fatalf("expected MKV B-frame reorder detection, got depth=%d shift=%d", directIdx.GlobalMaxReorderDepth, directIdx.VideoReorderShift)
	}
	if len(directIdx.AudioTracks) != 2 || !directIdx.AudioTracks[0].CMAFMuxable || directIdx.AudioTracks[1].CMAFMuxable {
		t.Fatalf("unexpected MKV audio muxability: %+v", directIdx.AudioTracks)
	}
	if len(directIdx.SubtitleTracks) != 1 || directIdx.SubtitleTracks[0].CodecID != "S_TEXT/UTF8" {
		t.Fatalf("unexpected MKV subtitle tracks: %+v", directIdx.SubtitleTracks)
	}
	if !bytes.Equal(directIdx.MKVRawHeader(), rtIdx.MKVRawHeader()) {
		t.Fatal("MKVRawHeader differs between direct and round-trip")
	}
	if directIdx.MemoryBytes() != rtIdx.MemoryBytes() {
		t.Fatalf("MemoryBytes() = %d, want %d", directIdx.MemoryBytes(), rtIdx.MemoryBytes())
	}

	reBlob, err := cmaf.MarshalMultiAudioIndex(directIdx, mtimeNS, cmaf.IndexEncodeOptions{
		IncludePrebuiltInits: true,
		PrebuiltInits:        directPrebuilt,
	})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(direct mkv): %v", err)
	}
	if !bytes.Equal(reBlob, blob) {
		t.Fatalf("marshaled direct MKV blob differs from BuildIndexBlob (%d vs %d bytes)", len(reBlob), len(blob))
	}

	segs := directIdx.Segments(4000)
	if !reflect.DeepEqual(segs, rtIdx.Segments(4000)) || len(segs) == 0 {
		t.Fatalf("MKV Segments mismatch or empty (len=%d)", len(segs))
	}
	for _, segIdx := range []int{0, len(segs) / 2, len(segs) - 1} {
		vDirect, err := directIdx.BuildVideoMediaSegment(r, uint32(segIdx+1), segs[segIdx])
		if err != nil {
			t.Fatalf("direct MKV BuildVideoMediaSegment(%d): %v", segIdx, err)
		}
		vRT, err := rtIdx.BuildVideoMediaSegment(r, uint32(segIdx+1), segs[segIdx])
		if err != nil {
			t.Fatalf("rt MKV BuildVideoMediaSegment(%d): %v", segIdx, err)
		}
		if !bytes.Equal(vDirect, vRT) {
			t.Fatalf("MKV video segment %d bytes differ between direct and round-trip", segIdx)
		}
		aDirect, err := directIdx.BuildAudioMediaSegment(r, 0, uint32(segIdx+1), segs[segIdx])
		if err != nil {
			t.Fatalf("direct MKV BuildAudioMediaSegment(%d): %v", segIdx, err)
		}
		aRT, err := rtIdx.BuildAudioMediaSegment(r, 0, uint32(segIdx+1), segs[segIdx])
		if err != nil {
			t.Fatalf("rt MKV BuildAudioMediaSegment(%d): %v", segIdx, err)
		}
		if !bytes.Equal(aDirect, aRT) {
			t.Fatalf("MKV audio segment %d bytes differ between direct and round-trip", segIdx)
		}
	}
}

// --- Cold L3 Indexing Benchmarks: Direct vs Binary Round-Trip ---

func BenchmarkColdL3IndexMP4_Direct(b *testing.B) {
	mp4Data := buildRealSyntheticMP4(12000, 1200, true)
	r := bytes.NewReader(mp4Data)
	size := int64(len(mp4Data))
	audioIdxs := []int{1, 2}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx, prebuilt, err := indexer.BuildMultiAudioIndex(r, size, 0, audioIdxs)
		if err != nil || idx == nil || prebuilt == nil {
			b.Fatalf("BuildMultiAudioIndex: %v", err)
		}
	}
}

func BenchmarkColdL3IndexMP4_RoundTrip(b *testing.B) {
	mp4Data := buildRealSyntheticMP4(12000, 1200, true)
	r := bytes.NewReader(mp4Data)
	size := int64(len(mp4Data))
	audioIdxs := []int{1, 2}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := indexer.BuildIndexBlob(r, size, 0, audioIdxs, 1735689600_000000000)
		if err != nil {
			b.Fatalf("BuildIndexBlob: %v", err)
		}
		idx, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(raw, size)
		if err != nil || idx == nil || prebuilt == nil {
			b.Fatalf("UnmarshalMultiAudioIndex: %v", err)
		}
	}
}

func BenchmarkColdL3IndexMKV_Direct(b *testing.B) {
	mkvData := buildRealSyntheticMKV(500)
	r := bytes.NewReader(mkvData)
	size := int64(len(mkvData))
	audioIdxs := []int{1, 2}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		idx, prebuilt, err := indexer.BuildMultiAudioIndex(r, size, 0, audioIdxs)
		if err != nil || idx == nil || prebuilt == nil {
			b.Fatalf("BuildMultiAudioIndex: %v", err)
		}
	}
}

func BenchmarkColdL3IndexMKV_RoundTrip(b *testing.B) {
	mkvData := buildRealSyntheticMKV(500)
	r := bytes.NewReader(mkvData)
	size := int64(len(mkvData))
	audioIdxs := []int{1, 2}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := indexer.BuildIndexBlob(r, size, 0, audioIdxs, 1735689600_000000000)
		if err != nil {
			b.Fatalf("BuildIndexBlob: %v", err)
		}
		idx, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(raw, size)
		if err != nil || idx == nil || prebuilt == nil {
			b.Fatalf("UnmarshalMultiAudioIndex: %v", err)
		}
	}
}
