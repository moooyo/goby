package media

import (
	"encoding/binary"
	"math"
	"testing"
)

type testFLACBlock struct {
	blockType byte
	payload   []byte
}

func buildTestVorbisCommentPayload(vendor string, comments ...string) []byte {
	var out []byte
	out = binary.LittleEndian.AppendUint32(out, uint32(len(vendor)))
	out = append(out, vendor...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(comments)))
	for _, c := range comments {
		out = binary.LittleEndian.AppendUint32(out, uint32(len(c)))
		out = append(out, c...)
	}
	return out
}

func buildTestFLAC(sampleRate, channels, bitDepth int, totalSamples uint64, extraBlocks []testFLACBlock, withFrame bool) []byte {
	out := []byte("fLaC")
	si := make([]byte, 34)
	binary.BigEndian.PutUint16(si[0:2], 4096)
	binary.BigEndian.PutUint16(si[2:4], 4096)
	packed := (uint64(sampleRate) << 44) |
		(uint64(channels-1) << 41) |
		(uint64(bitDepth-1) << 36) |
		(totalSamples & ((uint64(1) << 36) - 1))
	binary.BigEndian.PutUint64(si[10:18], packed)

	writeBlock := func(blockType byte, isLast bool, payload []byte) {
		hdr0 := blockType & 0x7f
		if isLast {
			hdr0 |= 0x80
		}
		n := len(payload)
		out = append(out, hdr0, byte(n>>16), byte(n>>8), byte(n))
		out = append(out, payload...)
	}

	writeBlock(0, len(extraBlocks) == 0, si)
	for i, blk := range extraBlocks {
		writeBlock(blk.blockType, i == len(extraBlocks)-1, blk.payload)
	}
	if withFrame {
		out = append(out, 0xff, 0xf8, 0xca, 0x18, 0x00, 0x00, 0xaa, 0xbb)
	}
	return out
}

func buildTestOggPage(serial, sequence uint32, flags byte, granule uint64, packets ...[]byte) []byte {
	var laces, body []byte
	for _, pkt := range packets {
		rem := len(pkt)
		for rem >= 255 {
			laces = append(laces, 255)
			rem -= 255
		}
		laces = append(laces, byte(rem))
		body = append(body, pkt...)
	}
	page := make([]byte, 27+len(laces)+len(body))
	copy(page[:4], "OggS")
	page[5] = flags
	binary.LittleEndian.PutUint64(page[6:14], granule)
	binary.LittleEndian.PutUint32(page[14:18], serial)
	binary.LittleEndian.PutUint32(page[18:22], sequence)
	page[26] = byte(len(laces))
	copy(page[27:], laces)
	copy(page[27+len(laces):], body)
	crc := oggAudioChecksum(page)
	binary.LittleEndian.PutUint32(page[22:26], crc)
	return page
}

func buildTestOpusHead(channels byte, preSkip uint16) []byte {
	head := make([]byte, 19)
	copy(head, "OpusHead")
	head[8] = 1
	head[9] = channels
	binary.LittleEndian.PutUint16(head[10:12], preSkip)
	binary.LittleEndian.PutUint32(head[12:16], 48000)
	return head
}

func buildTestVorbisIdent(sampleRate uint32, channels byte, nominalBitrate uint32) []byte {
	head := make([]byte, 30)
	head[0] = 1
	copy(head[1:7], "vorbis")
	head[11] = channels
	binary.LittleEndian.PutUint32(head[12:16], sampleRate)
	binary.LittleEndian.PutUint32(head[20:24], nominalBitrate)
	head[28] = 0xb8 // blocksize small=8 (256), large=11 (2048)
	head[29] = 1    // framing bit
	return head
}

func TestNativeProbeFLAC(t *testing.T) {
	t.Run("clean_flac_with_encoder_comment_and_padding", func(t *testing.T) {
		vc := buildTestVorbisCommentPayload("Lavf", "ENCODER=Lavf61.0")
		data := buildTestFLAC(48000, 2, 16, 96000, []testFLACBlock{
			{blockType: 4, payload: vc},
			{blockType: 1, payload: make([]byte, 64)},
		}, true)
		f, sz := writeTestTempFile(t, "clean.flac", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected clean FLAC to succeed")
		}
		if info.Container != "flac" || info.DurationTicks != 2*TicksPerSecond || info.FormatStartKnown || info.Bitrate <= 0 {
			t.Fatalf("unexpected FLAC Info: %+v", info)
		}
		if info.EmbeddedMusic == nil || info.EmbeddedMusic.Version != CurrentMusicMetadataVersion || info.EmbeddedMusic.Title != "" {
			t.Fatalf("unexpected FLAC EmbeddedMusic: %+v", info.EmbeddedMusic)
		}
		if len(info.Streams) != 1 {
			t.Fatalf("expected 1 stream, got %d", len(info.Streams))
		}
		st := info.Streams[0]
		if st.Codec != "flac" || st.CodecType != "audio" || st.SampleRate != 48000 || st.Channels != 2 ||
			st.BitDepth != 16 || st.ChannelLayout != "stereo" || st.TimeBase != "1/48000" || st.Bitrate != 0 || st.IsDefault {
			t.Fatalf("unexpected FLAC stream: %+v", st)
		}
	})

	t.Run("tagged_flac_extracts_music_metadata", func(t *testing.T) {
		vc := buildTestVorbisCommentPayload("Lavf",
			"TITLE=Moonlight",
			"ALBUM=Nocturnes",
			"ARTIST=Ensemble",
			"ALBUM_ARTIST=Ensemble",
			"TRACKNUMBER=3/12",
			"DATE=2024-05-01",
		)
		data := buildTestFLAC(44100, 2, 24, 44100, []testFLACBlock{{blockType: 4, payload: vc}}, true)
		f, sz := writeTestTempFile(t, "tagged.flac", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected tagged FLAC to succeed")
		}
		em := info.EmbeddedMusic
		if em == nil || em.Version != CurrentMusicMetadataVersion || em.Title != "Moonlight" || em.Album != "Nocturnes" ||
			em.Artist != "Ensemble" || em.AlbumArtist != "Ensemble" || em.TrackNumber != 3 || em.TrackTotal != 12 ||
			em.Year != 2024 || em.Date != "2024-05-01" {
			t.Fatalf("unexpected FLAC EmbeddedMusic: %+v", em)
		}
		if info.Streams[0].BitDepth != 24 || info.Streams[0].SampleRate != 44100 {
			t.Fatalf("unexpected FLAC stream: %+v", info.Streams[0])
		}
	})

	t.Run("flac_picture_cuesheet_zero_samples_and_truncated_rejected", func(t *testing.T) {
		cases := []struct {
			name string
			data []byte
		}{
			{
				name: "picture_block_type_6",
				data: buildTestFLAC(48000, 2, 16, 48000, []testFLACBlock{{blockType: 6, payload: make([]byte, 32)}}, true),
			},
			{
				name: "metadata_block_picture_vorbis_comment",
				data: buildTestFLAC(48000, 2, 16, 48000, []testFLACBlock{
					{blockType: 4, payload: buildTestVorbisCommentPayload("Lavf", "METADATA_BLOCK_PICTURE=AAAA")},
				}, true),
			},
			{
				name: "cuesheet_block_type_5",
				data: buildTestFLAC(48000, 2, 16, 48000, []testFLACBlock{{blockType: 5, payload: make([]byte, 32)}}, true),
			},
			{
				name: "zero_total_samples",
				data: buildTestFLAC(48000, 2, 16, 0, nil, true),
			},
			{
				name: "missing_audio_frame",
				data: buildTestFLAC(48000, 2, 16, 48000, nil, false),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				f, sz := writeTestTempFile(t, tc.name+".flac", tc.data)
				if info, ok := tryNativeContainerProbe(f, sz); ok {
					t.Fatalf("expected FLAC %s to fall back to ffprobe, got %+v", tc.name, info)
				}
			})
		}
	})
}

func TestNativeProbeOggOpusAndVorbis(t *testing.T) {
	opusTags := func(comments ...string) []byte {
		return append([]byte("OpusTags"), buildTestVorbisCommentPayload("libopus", comments...)...)
	}
	vorbisComment := func(comments ...string) []byte {
		pkt := append([]byte{3}, []byte("vorbis")...)
		pkt = append(pkt, buildTestVorbisCommentPayload("libvorbis", comments...)...)
		return append(pkt, 1) // framing bit
	}
	vorbisSetup := append([]byte{5}, []byte("vorbis\x01\x02\x03")...)
	opus20ms := []byte{0xf8, 0x00, 0x00} // CELT 20 ms = 960 samples

	t.Run("clean_ogg_opus_multipage_and_tags", func(t *testing.T) {
		var data []byte
		data = append(data, buildTestOggPage(42, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		data = append(data, buildTestOggPage(42, 1, 0x00, 0, opusTags("TITLE=Test Opus", "LANGUAGE=eng"))...)
		data = append(data, buildTestOggPage(42, 2, 0x00, 960, opus20ms)...)
		data = append(data, buildTestOggPage(42, 3, 0x04, 48312, opus20ms)...)

		f, sz := writeTestTempFile(t, "clean.opus", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected clean Ogg Opus to succeed")
		}
		if info.Container != "ogg" || info.DurationTicks != TicksPerSecond || !info.FormatStartKnown || info.FormatStartTicks != 0 || info.Bitrate <= 0 {
			t.Fatalf("unexpected Ogg Opus Info: %+v", info)
		}
		if info.EmbeddedMusic == nil || info.EmbeddedMusic.Version != CurrentMusicMetadataVersion {
			t.Fatalf("unexpected Ogg Opus EmbeddedMusic: %+v", info.EmbeddedMusic)
		}
		st := info.Streams[0]
		if st.Codec != "opus" || st.SampleRate != 48000 || st.Channels != 2 || st.ChannelLayout != "stereo" ||
			st.Bitrate != 0 || st.TimeBase != "1/48000" || st.IsDefault || st.Title != "Test Opus" || st.Language != "eng" {
			t.Fatalf("unexpected Ogg Opus stream: %+v", st)
		}
	})

	t.Run("clean_ogg_opus_single_audio_page_eos", func(t *testing.T) {
		var data []byte
		data = append(data, buildTestOggPage(7, 0, 0x02, 0, buildTestOpusHead(1, 312))...)
		data = append(data, buildTestOggPage(7, 1, 0x00, 0, opusTags())...)
		data = append(data, buildTestOggPage(7, 2, 0x04, 1512, opus20ms, opus20ms)...) // 1920 raw, trimmed to 1512 -> 1200 audible = 25ms

		f, sz := writeTestTempFile(t, "single.opus", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected single-page Ogg Opus to succeed")
		}
		wantTicks, _ := ticksFromRatio(1200, 48000)
		if info.DurationTicks != wantTicks || info.Streams[0].ChannelLayout != "mono" {
			t.Fatalf("unexpected single-page Ogg Opus: %+v", info)
		}
	})

	t.Run("clean_ogg_vorbis", func(t *testing.T) {
		var data []byte
		data = append(data, buildTestOggPage(99, 0, 0x02, 0, buildTestVorbisIdent(44100, 2, 128000))...)
		data = append(data, buildTestOggPage(99, 1, 0x00, 0, vorbisComment("ENCODER=libvorbis"), vorbisSetup)...)
		data = append(data, buildTestOggPage(99, 2, 0x00, 44100, []byte{0x00, 0x01})...)
		data = append(data, buildTestOggPage(99, 3, 0x04, 88200, []byte{0x00, 0x02})...)

		f, sz := writeTestTempFile(t, "clean.ogg", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected clean Ogg Vorbis to succeed")
		}
		if info.Container != "ogg" || info.DurationTicks != 2*TicksPerSecond || !info.FormatStartKnown || info.FormatStartTicks != 0 {
			t.Fatalf("unexpected Ogg Vorbis Info: %+v", info)
		}
		st := info.Streams[0]
		if st.Codec != "vorbis" || st.SampleRate != 44100 || st.Channels != 2 || st.ChannelLayout != "stereo" ||
			st.Bitrate != 128000 || st.TimeBase != "1/44100" || st.IsDefault {
			t.Fatalf("unexpected Ogg Vorbis stream: %+v", st)
		}
	})

	t.Run("ogg_edge_cases_rejected", func(t *testing.T) {
		// Chained Opus stream (two serials back-to-back).
		var chained []byte
		chained = append(chained, buildTestOggPage(1, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		chained = append(chained, buildTestOggPage(1, 1, 0x00, 0, opusTags())...)
		chained = append(chained, buildTestOggPage(1, 2, 0x04, 960, opus20ms)...)
		chained = append(chained, buildTestOggPage(2, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		chained = append(chained, buildTestOggPage(2, 1, 0x00, 0, opusTags())...)
		chained = append(chained, buildTestOggPage(2, 2, 0x04, 960, opus20ms)...)

		// Multiplexed Ogg (two BOS pages).
		var muxed []byte
		muxed = append(muxed, buildTestOggPage(1, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		muxed = append(muxed, buildTestOggPage(2, 0, 0x02, 0, buildTestVorbisIdent(44100, 2, 96000))...)

		// Opus with METADATA_BLOCK_PICTURE.
		var withPic []byte
		withPic = append(withPic, buildTestOggPage(10, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		withPic = append(withPic, buildTestOggPage(10, 1, 0x00, 0, opusTags("METADATA_BLOCK_PICTURE=AAAA"))...)
		withPic = append(withPic, buildTestOggPage(10, 2, 0x04, 960, opus20ms)...)

		// Non-zero start granule Opus.
		var nonZeroStart []byte
		nonZeroStart = append(nonZeroStart, buildTestOggPage(11, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		nonZeroStart = append(nonZeroStart, buildTestOggPage(11, 1, 0x00, 0, opusTags())...)
		nonZeroStart = append(nonZeroStart, buildTestOggPage(11, 2, 0x00, 1920, opus20ms)...)
		nonZeroStart = append(nonZeroStart, buildTestOggPage(11, 3, 0x04, 48312, opus20ms)...)

		// Missing EOS flag on final page.
		var noEOS []byte
		noEOS = append(noEOS, buildTestOggPage(12, 0, 0x02, 0, buildTestOpusHead(2, 312))...)
		noEOS = append(noEOS, buildTestOggPage(12, 1, 0x00, 0, opusTags())...)
		noEOS = append(noEOS, buildTestOggPage(12, 2, 0x00, 960, opus20ms)...)

		// Ogg Theora & Ogg FLAC.
		theora := buildTestOggPage(13, 0, 0x02, 0, append([]byte{0x80}, []byte("theora\x03\x02\x01")...))
		oggFLAC := buildTestOggPage(14, 0, 0x02, 0, oggAudioTestFLACHead(1))

		for _, tc := range []struct {
			name string
			data []byte
		}{
			{"chained_opus", chained},
			{"multiplexed_bos", muxed},
			{"opus_with_picture", withPic},
			{"opus_nonzero_start", nonZeroStart},
			{"missing_eos", noEOS},
			{"ogg_theora", theora},
			{"ogg_flac", oggFLAC},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, sz := writeTestTempFile(t, tc.name+".ogg", tc.data)
				if info, ok := tryNativeContainerProbe(f, sz); ok {
					t.Fatalf("expected Ogg %s to fall back to ffprobe, got %+v", tc.name, info)
				}
			})
		}
	})
}

func buildTestAudioMP4(fourCC string, sampleEntryChildren []byte, extraMoovBoxes ...[]byte) []byte {
	ftyp := testMP4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))

	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:16], 1000) // timescale
	binary.BigEndian.PutUint32(mvhd[16:20], 2000) // duration = 2.0s

	tkhd := make([]byte, 84)
	tkhd[3] = 1 // enabled
	// Identity matrix at offset 32+8 = 40: a=0x00010000, d=0x00010000.
	binary.BigEndian.PutUint32(tkhd[40:44], 0x00010000)
	binary.BigEndian.PutUint32(tkhd[56:60], 0x00010000)

	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:16], 48000) // timescale
	binary.BigEndian.PutUint32(mdhd[16:20], 96000) // duration = 2.0s

	hdlr := make([]byte, 24)
	copy(hdlr[8:12], "soun")

	soundEntry := make([]byte, 28)
	binary.BigEndian.PutUint16(soundEntry[16:18], 2)
	binary.BigEndian.PutUint32(soundEntry[24:28], 48000<<16)
	soundEntry = append(soundEntry, sampleEntryChildren...)

	stsd := make([]byte, 8)
	binary.BigEndian.PutUint32(stsd[4:8], 1)
	stsd = append(stsd, testMP4Box(fourCC, soundEntry)...)

	stsz := make([]byte, 12)
	binary.BigEndian.PutUint32(stsz[4:8], 256) // constant sample size
	binary.BigEndian.PutUint32(stsz[8:12], 100)

	stbl := append(testMP4Box("stsd", stsd), testMP4Box("stsz", stsz)...)
	minf := testMP4Box("minf", testMP4Box("stbl", stbl))
	mdia := append(testMP4Box("mdhd", mdhd), testMP4Box("hdlr", hdlr)...)
	mdia = append(mdia, minf...)
	trak := append(testMP4Box("tkhd", tkhd), testMP4Box("mdia", mdia)...)

	moovPayload := append(testMP4Box("mvhd", mvhd), testMP4Box("trak", trak)...)
	for _, extra := range extraMoovBoxes {
		moovPayload = append(moovPayload, extra...)
	}
	out := append(ftyp, testMP4Box("moov", moovPayload)...)
	out = append(out, testMP4Box("mdat", make([]byte, 256))...)
	return out
}

func buildTestMP4AACConfig() []byte {
	// esds FullBox: version/flags(4) + ES_DescrTag(0x03) + DecoderConfig(0x04, 0x40 AAC) + DecSpecificInfo(0x05, AAC-LC 48kHz stereo = 0x11 0x90).
	esds := []byte{
		0, 0, 0, 0,
		0x03, 0x19, 0x00, 0x01, 0x00,
		0x04, 0x11, 0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0x05, 0x02, 0x11, 0x90,
	}
	return testMP4Box("esds", esds)
}

func buildTestMP4ALACConfig(sampleRate uint32, channels, bitDepth byte) []byte {
	alac := make([]byte, 28)
	binary.BigEndian.PutUint32(alac[4:8], 4096) // frameLength
	alac[8] = 0                                 // compatibleVersion
	alac[9] = bitDepth
	alac[13] = channels
	binary.BigEndian.PutUint32(alac[24:28], sampleRate)
	return testMP4Box("alac", alac)
}

func TestNativeProbeAudioOnlyMP4(t *testing.T) {
	t.Run("clean_m4a_aac_with_encoder_atom", func(t *testing.T) {
		ilst := testMP4Box("ilst", testMP4Box("\xa9too", testMP4Box("data", []byte{0, 0, 0, 1, 0, 0, 0, 0, 'L', 'a', 'v', 'f'})))
		meta := append([]byte{0, 0, 0, 0}, testMP4Box("hdlr", make([]byte, 24))...)
		meta = append(meta, ilst...)
		udta := testMP4Box("udta", testMP4Box("meta", meta))

		data := buildTestAudioMP4("mp4a", buildTestMP4AACConfig(), udta)
		f, sz := writeTestTempFile(t, "clean.m4a", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected clean audio-only M4A AAC to succeed")
		}
		if info.Container != "mov,mp4,m4a,3gp,3g2,mj2" || info.DurationTicks != 2*TicksPerSecond || !info.FormatStartKnown || info.FormatStartTicks != 0 {
			t.Fatalf("unexpected M4A Info: %+v", info)
		}
		if info.EmbeddedMusic == nil || info.EmbeddedMusic.Version != CurrentMusicMetadataVersion {
			t.Fatalf("expected versioned EmbeddedMusic on audio-only M4A: %+v", info.EmbeddedMusic)
		}
		st := info.Streams[0]
		if st.Codec != "aac" || st.Profile != "LC" || st.SampleRate != 48000 || st.Channels != 2 || st.ChannelLayout != "stereo" || st.Bitrate != 102400 {
			t.Fatalf("unexpected M4A AAC stream: %+v", st)
		}
	})

	t.Run("clean_m4a_alac_24bit", func(t *testing.T) {
		data := buildTestAudioMP4("alac", buildTestMP4ALACConfig(48000, 2, 24))
		f, sz := writeTestTempFile(t, "alac.m4a", data)
		info, ok := tryNativeContainerProbe(f, sz)
		if !ok {
			t.Fatal("expected clean audio-only M4A ALAC to succeed")
		}
		st := info.Streams[0]
		if st.Codec != "alac" || st.BitDepth != 24 || st.SampleRate != 48000 || st.Channels != 2 || st.ChannelLayout != "stereo" {
			t.Fatalf("unexpected M4A ALAC stream: %+v", st)
		}
	})

	t.Run("m4a_with_cover_art_or_music_tags_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			atomTyp string
		}{
			{"covr_cover_art", "covr"},
			{"nam_music_title", "\xa9nam"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ilst := testMP4Box("ilst", testMP4Box(tc.atomTyp, testMP4Box("data", make([]byte, 16))))
				meta := append([]byte{0, 0, 0, 0}, testMP4Box("hdlr", make([]byte, 24))...)
				meta = append(meta, ilst...)
				udta := testMP4Box("udta", testMP4Box("meta", meta))
				data := buildTestAudioMP4("mp4a", buildTestMP4AACConfig(), udta)
				f, sz := writeTestTempFile(t, tc.name+".m4a", data)
				if info, ok := tryNativeContainerProbe(f, sz); ok {
					t.Fatalf("expected M4A with %s to fall back to ffprobe, got %+v", tc.name, info)
				}
			})
		}
	})
}

func buildTestAudioMKV(codecID string, codecPrivate []byte, channels uint64, sampleRate float64, infoExtra []byte, segExtra ...[]byte) []byte {
	ebmlHdr := testEBMLElem(ebmlIDHeader, testEBMLElem(ebmlIDDocType, []byte("matroska")))

	var durBuf [8]byte
	binary.BigEndian.PutUint64(durBuf[:], math.Float64bits(2000.0))
	infoPayload := append(testEBMLElem(ebmlIDTimestampScale, testEBMLUint(1000000)), testEBMLElem(ebmlIDDuration, durBuf[:])...)
	infoPayload = append(infoPayload, infoExtra...)

	var srBuf [8]byte
	binary.BigEndian.PutUint64(srBuf[:], math.Float64bits(sampleRate))
	audio := append(testEBMLElem(ebmlIDSamplingFreq, srBuf[:]), testEBMLElem(ebmlIDChannels, testEBMLUint(channels))...)

	track := append([]byte(nil), testEBMLElem(ebmlIDTrackNumber, testEBMLUint(1))...)
	track = append(track, testEBMLElem(ebmlIDTrackType, testEBMLUint(2))...)
	track = append(track, testEBMLElem(ebmlIDCodecID, []byte(codecID))...)
	if len(codecPrivate) > 0 {
		track = append(track, testEBMLElem(ebmlIDCodecPrivate, codecPrivate)...)
	}
	track = append(track, testEBMLElem(ebmlIDAudio, audio)...)

	var segPayload []byte
	segPayload = append(segPayload, testEBMLElem(ebmlIDInfo, infoPayload)...)
	segPayload = append(segPayload, testEBMLElem(ebmlIDTracks, testEBMLElem(ebmlIDTrackEntry, track))...)
	for _, extra := range segExtra {
		segPayload = append(segPayload, extra...)
	}
	// Minimal Cluster with timestamp 0 and one SimpleBlock at relative ts 0.
	cluster := append(testEBMLElem(ebmlIDClusterTimestamp, testEBMLUint(0)),
		testEBMLElem(ebmlIDSimpleBlock, []byte{0x81, 0x00, 0x00, 0x00, 0x00, 0x00})...)
	segPayload = append(segPayload, testEBMLElem(ebmlIDCluster, cluster)...)

	return append(ebmlHdr, testEBMLElem(ebmlIDSegment, segPayload)...)
}

func TestNativeProbeAudioOnlyMKV(t *testing.T) {
	t.Run("clean_audio_mkv_opus_vorbis_flac_alac", func(t *testing.T) {
		// Vorbis Xiph-laced CodecPrivate (ident + comment + setup).
		vIdent := buildTestVorbisIdent(44100, 2, 128000)
		vComm := append(append([]byte{3}, []byte("vorbis")...), buildTestVorbisCommentPayload("Lavf")...)
		vComm = append(vComm, 1)
		vSetup := append([]byte{5}, []byte("vorbis\x01\x02\x03")...)
		var vorbisCP []byte
		vorbisCP = append(vorbisCP, 2, byte(len(vIdent)), byte(len(vComm)))
		vorbisCP = append(vorbisCP, vIdent...)
		vorbisCP = append(vorbisCP, vComm...)
		vorbisCP = append(vorbisCP, vSetup...)

		// FLAC CodecPrivate ("fLaC" + STREAMINFO).
		flacCP := buildTestFLAC(48000, 2, 16, 96000, nil, false)

		// ALAC CodecPrivate (36-byte alac atom).
		alacCP := buildTestMP4ALACConfig(48000, 2, 24)

		// Non-music ENCODER tag should still be accepted.
		encoderTag := testEBMLElem(ebmlIDTags, testEBMLElem(ebmlIDTag, testEBMLElem(ebmlIDSimpleTag, testEBMLElem(ebmlIDTagName, []byte("ENCODER")))))

		for _, tc := range []struct {
			name       string
			codecID    string
			cp         []byte
			sr         float64
			wantCodec  string
			wantSR     int
			wantDepth  int
			wantLayout string
		}{
			{"opus", "A_OPUS", buildTestOpusHead(2, 312), 48000, "opus", 48000, 0, "stereo"},
			{"vorbis", "A_VORBIS", vorbisCP, 44100, "vorbis", 44100, 0, "stereo"},
			{"flac", "A_FLAC", flacCP, 48000, "flac", 48000, 16, "stereo"},
			{"alac", "A_ALAC", alacCP, 48000, "alac", 48000, 24, "stereo"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data := buildTestAudioMKV(tc.codecID, tc.cp, 2, tc.sr, nil, encoderTag)
				f, sz := writeTestTempFile(t, tc.name+".mkv", data)
				info, ok := tryNativeContainerProbe(f, sz)
				if !ok {
					t.Fatalf("expected clean audio-only MKV %s to succeed", tc.name)
				}
				if info.Container != "matroska,webm" || info.DurationTicks != 2*TicksPerSecond {
					t.Fatalf("unexpected MKV Info: %+v", info)
				}
				if info.EmbeddedMusic == nil || info.EmbeddedMusic.Version != CurrentMusicMetadataVersion {
					t.Fatalf("expected versioned EmbeddedMusic on audio-only MKV: %+v", info.EmbeddedMusic)
				}
				st := info.Streams[0]
				if st.Codec != tc.wantCodec || st.SampleRate != tc.wantSR || st.BitDepth != tc.wantDepth || st.ChannelLayout != tc.wantLayout {
					t.Fatalf("unexpected MKV %s stream: %+v", tc.name, st)
				}
			})
		}
	})

	t.Run("audio_mkv_attachments_or_music_tags_rejected", func(t *testing.T) {
		attach := testEBMLElem(ebmlIDAttachments, []byte{0x00})
		titleTag := testEBMLElem(ebmlIDTags, testEBMLElem(ebmlIDTag, testEBMLElem(ebmlIDSimpleTag, testEBMLElem(ebmlIDTagName, []byte("TITLE")))))
		infoTitle := testEBMLElem(ebmlIDTitle, []byte("Track Title"))

		for _, tc := range []struct {
			name string
			data []byte
		}{
			{"attachments", buildTestAudioMKV("A_OPUS", buildTestOpusHead(2, 312), 2, 48000, nil, attach)},
			{"music_tags", buildTestAudioMKV("A_OPUS", buildTestOpusHead(2, 312), 2, 48000, nil, titleTag)},
			{"info_title", buildTestAudioMKV("A_OPUS", buildTestOpusHead(2, 312), 2, 48000, infoTitle)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f, sz := writeTestTempFile(t, tc.name+".mkv", tc.data)
				if info, ok := tryNativeContainerProbe(f, sz); ok {
					t.Fatalf("expected audio MKV with %s to fall back to ffprobe, got %+v", tc.name, info)
				}
			})
		}
	})
}
