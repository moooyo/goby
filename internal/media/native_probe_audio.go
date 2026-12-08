package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	nativeMaxAudioHeaderBytes   = 64 * 1024
	nativeMaxVorbisCommentBytes = 1 << 20
	nativeMaxOggHeaderScanBytes = 1 << 20
	nativeOggTailWindowBytes    = 64 * 1024
	nativeMaxFLACMetadataBlocks = 256
	nativeMaxVorbisCommentCount = 4096
)

// probeFLACNative probes a native FLAC file ("fLaC" magic) directly from its
// metadata blocks and leading frame header without spawning ffprobe.
//
// Files with PICTURE blocks, CUESHEET blocks, embedded cover-art comments,
// streaming/zero total_samples, or malformed headers return (Info{}, false) so
// ProbeFile falls back to ffprobe.
func probeFLACNative(file *os.File, fileSize int64) (Info, bool) {
	// Minimum valid FLAC: 4 ("fLaC") + 4 (STREAMINFO hdr) + 34 (STREAMINFO) + 6 (first frame hdr).
	if fileSize < 48 {
		return Info{}, false
	}
	readLen := fileSize
	if readLen > nativeMaxAudioHeaderBytes {
		readLen = nativeMaxAudioHeaderBytes
	}
	headBuf := make([]byte, readLen)
	if _, err := file.ReadAt(headBuf, 0); err != nil {
		return Info{}, false
	}
	if !bytes.Equal(headBuf[:4], []byte("fLaC")) {
		return Info{}, false
	}

	readBytes := func(offset, length int64) ([]byte, bool) {
		if offset < 0 || length < 0 || offset+length > fileSize {
			return nil, false
		}
		if offset+length <= int64(len(headBuf)) {
			return headBuf[offset : offset+length], true
		}
		out := make([]byte, length)
		if _, err := file.ReadAt(out, offset); err != nil {
			return nil, false
		}
		return out, true
	}

	var (
		sampleRate     int
		channels       int
		bitDepth       int
		layout         string
		totalSamples   int64
		hasStreamInfo  bool
		sawVorbisBlock bool
		embeddedMusic  = &MusicMetadata{Version: CurrentMusicMetadataVersion}
		foundLast      bool
	)

	offset := int64(4)
	for blockIdx := 0; blockIdx < nativeMaxFLACMetadataBlocks; blockIdx++ {
		hdr, ok := readBytes(offset, 4)
		if !ok {
			return Info{}, false
		}
		isLast := (hdr[0] & 0x80) != 0
		blockType := hdr[0] & 0x7f
		blockLen := int64(hdr[1])<<16 | int64(hdr[2])<<8 | int64(hdr[3])
		payloadOffset := offset + 4
		if blockType == 127 || payloadOffset+blockLen > fileSize {
			return Info{}, false
		}

		if blockIdx == 0 {
			if blockType != 0 || blockLen != 34 {
				return Info{}, false
			}
			si, ok := readBytes(payloadOffset, 34)
			if !ok {
				return Info{}, false
			}
			minBlock := binary.BigEndian.Uint16(si[0:2])
			maxBlock := binary.BigEndian.Uint16(si[2:4])
			if minBlock < 16 || maxBlock < minBlock {
				return Info{}, false
			}
			packed := binary.BigEndian.Uint64(si[10:18])
			sampleRate = int(packed >> 44)
			channels = int((packed>>41)&0x07) + 1
			bitDepth = int((packed>>36)&0x1f) + 1
			totalSamples = int64(packed & ((uint64(1) << 36) - 1))
			if sampleRate <= 0 || sampleRate > 768000 || bitDepth < 4 || bitDepth > 32 || totalSamples <= 0 {
				return Info{}, false
			}
			layout = flacChannelLayout(channels)
			if layout == "" {
				return Info{}, false
			}
			hasStreamInfo = true
		} else {
			switch blockType {
			case 0:
				// Duplicate STREAMINFO block is invalid.
				return Info{}, false
			case 1, 2, 3:
				// PADDING, APPLICATION, SEEKTABLE: safe to skip.
			case 4:
				// VORBIS_COMMENT: reject duplicates, cover art, chapters, channel masks;
				// extract EmbeddedMusic with exact parseProbe parity.
				if sawVorbisBlock || blockLen > nativeMaxVorbisCommentBytes {
					return Info{}, false
				}
				vc, ok := readBytes(payloadOffset, blockLen)
				if !ok {
					return Info{}, false
				}
				music, _, _, ok := parseVorbisComments(vc, true)
				if !ok {
					return Info{}, false
				}
				embeddedMusic = music
				sawVorbisBlock = true
			case 5, 6:
				// CUESHEET (chapters) or PICTURE (cover art) -> ffprobe.
				return Info{}, false
			default:
				// Unknown reserved metadata block type -> ffprobe.
				return Info{}, false
			}
		}

		offset = payloadOffset + blockLen
		if isLast {
			foundLast = true
			break
		}
	}
	if !hasStreamInfo || !foundLast {
		return Info{}, false
	}

	// Verify that audio frames immediately follow the metadata blocks and begin
	// with a valid FLAC frame sync at frame/sample 0.
	frameHdr, ok := readBytes(offset, 6)
	if !ok {
		return Info{}, false
	}
	if frameHdr[0] != 0xff || (frameHdr[1]&0xfe) != 0xf8 || (frameHdr[2]>>4) == 0 || (frameHdr[3]&1) != 0 || frameHdr[4] != 0x00 {
		return Info{}, false
	}

	durationTicks, ok := ticksFromRatio(totalSamples, int64(sampleRate))
	if !ok || durationTicks <= 0 {
		return Info{}, false
	}

	return Info{
		ProbeVersion:     CurrentProbeVersion,
		Container:        "flac",
		DurationTicks:    durationTicks,
		FormatStartTicks: 0,
		FormatStartKnown: false, // raw FLAC demuxer omits format.start_time in ffprobe.
		Bitrate:          nativeFormatBitrate(fileSize, durationTicks),
		Size:             fileSize,
		Streams: []Stream{{
			Index:            0,
			Codec:            "flac",
			CodecType:        "audio",
			CodecTag:         "0x0000",
			CodecTagString:   "[0][0][0][0]",
			Channels:         channels,
			SampleRate:       sampleRate,
			BitDepth:         bitDepth,
			ChannelLayout:    layout,
			TimeBase:         fmt.Sprintf("1/%d", sampleRate),
			AverageFrameRate: "0/0",
			RealFrameRate:    "0/0",
			IsDefault:        false,
		}},
		Chapters:      []Chapter{},
		EmbeddedMusic: embeddedMusic,
	}, true
}

type oggPage struct {
	flags    byte
	granule  uint64
	serial   uint32
	sequence uint32
	segments []byte
	body     []byte
}

func verifyOggPageCRC(page []byte) bool {
	if len(page) < 27 {
		return false
	}
	expected := binary.LittleEndian.Uint32(page[22:26])
	var crc uint32
	for i := 0; i < 22; i++ {
		crc = crc<<8 ^ oggAudioCRCTable[byte(crc>>24)^page[i]]
	}
	for i := 0; i < 4; i++ {
		crc = crc<<8 ^ oggAudioCRCTable[byte(crc>>24)]
	}
	for i := 26; i < len(page); i++ {
		crc = crc<<8 ^ oggAudioCRCTable[byte(crc>>24)^page[i]]
	}
	return crc == expected
}

func parseOggPage(data []byte, pos int) (oggPage, int, bool) {
	if pos < 0 || pos+27 > len(data) {
		return oggPage{}, 0, false
	}
	if !bytes.Equal(data[pos:pos+4], []byte("OggS")) || data[pos+4] != 0 || (data[pos+5]&^byte(7)) != 0 {
		return oggPage{}, 0, false
	}
	numSegs := int(data[pos+26])
	if pos+27+numSegs > len(data) {
		return oggPage{}, 0, false
	}
	segTable := data[pos+27 : pos+27+numSegs]
	bodyLen := 0
	for _, s := range segTable {
		bodyLen += int(s)
	}
	pageLen := 27 + numSegs + bodyLen
	if pos+pageLen > len(data) {
		return oggPage{}, 0, false
	}
	pageBytes := data[pos : pos+pageLen]
	if !verifyOggPageCRC(pageBytes) {
		return oggPage{}, 0, false
	}
	return oggPage{
		flags:    pageBytes[5],
		granule:  binary.LittleEndian.Uint64(pageBytes[6:14]),
		serial:   binary.LittleEndian.Uint32(pageBytes[14:18]),
		sequence: binary.LittleEndian.Uint32(pageBytes[18:22]),
		segments: segTable,
		body:     pageBytes[27+numSegs:],
	}, pageLen, true
}

func readOggPageAt(file *os.File, fileSize int64, headBuf []byte, offset int64) (oggPage, int64, bool) {
	if offset < 0 || offset+27 > fileSize {
		return oggPage{}, 0, false
	}
	if offset+27 <= int64(len(headBuf)) {
		if p, pLen, ok := parseOggPage(headBuf, int(offset)); ok {
			return p, int64(pLen), true
		}
		// If the page extends past headBuf, fall through to file.ReadAt.
		if !bytes.Equal(headBuf[offset:offset+4], []byte("OggS")) || headBuf[offset+4] != 0 || (headBuf[offset+5]&^byte(7)) != 0 {
			return oggPage{}, 0, false
		}
	}
	var hdr [27]byte
	if _, err := file.ReadAt(hdr[:], offset); err != nil {
		return oggPage{}, 0, false
	}
	if !bytes.Equal(hdr[:4], []byte("OggS")) || hdr[4] != 0 || (hdr[5]&^byte(7)) != 0 {
		return oggPage{}, 0, false
	}
	numSegs := int(hdr[26])
	if offset+int64(27+numSegs) > fileSize {
		return oggPage{}, 0, false
	}
	segBuf := make([]byte, numSegs)
	if _, err := file.ReadAt(segBuf, offset+27); err != nil {
		return oggPage{}, 0, false
	}
	bodyLen := 0
	for _, s := range segBuf {
		bodyLen += int(s)
	}
	pageLen := 27 + numSegs + bodyLen
	if pageLen > maxOggAudioPageBytes || offset+int64(pageLen) > fileSize {
		return oggPage{}, 0, false
	}
	pageBuf := make([]byte, pageLen)
	if _, err := file.ReadAt(pageBuf, offset); err != nil {
		return oggPage{}, 0, false
	}
	p, parsedLen, ok := parseOggPage(pageBuf, 0)
	if !ok {
		return oggPage{}, 0, false
	}
	return p, int64(parsedLen), true
}

// probeOggNative probes a single-stream Ogg Opus or Ogg Vorbis audio file
// without spawning ffprobe. Multi-stream, chained, Ogg Theora, Ogg FLAC,
// cover-art (METADATA_BLOCK_PICTURE), or non-zero-start Opus streams fall back
// to ffprobe.
func probeOggNative(file *os.File, fileSize int64) (Info, bool) {
	if fileSize < 27 {
		return Info{}, false
	}
	readLen := fileSize
	if readLen > nativeMaxAudioHeaderBytes {
		readLen = nativeMaxAudioHeaderBytes
	}
	headBuf := make([]byte, readLen)
	if _, err := file.ReadAt(headBuf, 0); err != nil {
		return Info{}, false
	}

	page0, page0Len, ok := readOggPageAt(file, fileSize, headBuf, 0)
	if !ok {
		return Info{}, false
	}
	// BOS page must have BOS=1, continuation=0, EOS=0, sequence=0, granule=0,
	// and contain exactly one complete identification packet.
	if (page0.flags&0x02) == 0 || (page0.flags&0x01) != 0 || (page0.flags&0x04) != 0 ||
		page0.sequence != 0 || page0.granule != 0 || len(page0.segments) == 0 {
		return Info{}, false
	}
	if page0.segments[len(page0.segments)-1] == 255 {
		return Info{}, false
	}
	for i := 0; i < len(page0.segments)-1; i++ {
		if page0.segments[i] < 255 {
			// More than one packet on BOS page is invalid for Opus/Vorbis.
			return Info{}, false
		}
	}

	serial := page0.serial
	var (
		codec          string
		sampleRate     int
		channels       int
		layout         string
		preSkip        uint64
		streamBitrate  int64
		requiredHdrs   int
		streamTitle    string
		streamLang     string
	)
	if ch, ps, lay, ok := parseOpusHeadHeader(page0.body); ok {
		codec = "opus"
		sampleRate = 48000
		channels = ch
		preSkip = ps
		layout = lay
		requiredHdrs = 2
	} else if sr, ch, lay, nomBR, ok := parseVorbisIdentHeader(page0.body); ok {
		codec = "vorbis"
		sampleRate = sr
		channels = ch
		layout = lay
		streamBitrate = nomBR
		requiredHdrs = 3
	} else {
		// Ogg Theora, Ogg FLAC, Speex, Skeleton, or unknown codec -> ffprobe.
		return Info{}, false
	}

	// Read remaining header pages sequentially to verify single-logical-stream
	// topology (no second BOS page) and inspect comment headers for cover art /
	// chapters / stream tags.
	offset := page0Len
	expectedSeq := uint32(1)
	headers := 1
	packetOpen := false
	var curPacket []byte

	for headers < requiredHdrs {
		if offset >= fileSize || offset > nativeMaxOggHeaderScanBytes {
			return Info{}, false
		}
		p, pLen, ok := readOggPageAt(file, fileSize, headBuf, offset)
		if !ok {
			return Info{}, false
		}
		if p.serial != serial || (p.flags&0x02) != 0 || (p.flags&0x04) != 0 ||
			p.sequence != expectedSeq || ((p.flags&0x01) != 0) != packetOpen {
			return Info{}, false
		}
		if p.granule != 0 && p.granule != ^uint64(0) {
			return Info{}, false
		}
		bodyOff := 0
		for _, lace := range p.segments {
			segLen := int(lace)
			if bodyOff+segLen > len(p.body) {
				return Info{}, false
			}
			if len(curPacket)+segLen > nativeMaxVorbisCommentBytes {
				return Info{}, false
			}
			curPacket = append(curPacket, p.body[bodyOff:bodyOff+segLen]...)
			bodyOff += segLen
			if lace == 255 {
				packetOpen = true
				continue
			}
			packetOpen = false
			if headers >= requiredHdrs {
				// Audio packet packed on the same page as the last header packet.
				return Info{}, false
			}
			switch codec {
			case "opus":
				if len(curPacket) < 16 || !bytes.Equal(curPacket[:8], []byte("OpusTags")) {
					return Info{}, false
				}
				_, title, lang, ok := parseVorbisComments(curPacket[8:], false)
				if !ok {
					return Info{}, false
				}
				streamTitle, streamLang = title, lang
			case "vorbis":
				if headers == 1 {
					if len(curPacket) < 16 || curPacket[0] != 3 || !bytes.Equal(curPacket[1:7], []byte("vorbis")) ||
						(curPacket[len(curPacket)-1]&1) == 0 {
						return Info{}, false
					}
					_, title, lang, ok := parseVorbisComments(curPacket[7:len(curPacket)-1], false)
					if !ok {
						return Info{}, false
					}
					streamTitle, streamLang = title, lang
				} else {
					if len(curPacket) < 8 || curPacket[0] != 5 || !bytes.Equal(curPacket[1:7], []byte("vorbis")) {
						return Info{}, false
					}
				}
			}
			headers++
			curPacket = curPacket[:0]
		}
		if headers >= requiredHdrs && packetOpen {
			return Info{}, false
		}
		offset += pLen
		expectedSeq++
	}

	// Inspect the first audio data page to confirm no multiplexed BOS follows
	// headers and (for Opus) verify the stream begins at granule 0.
	if offset >= fileSize {
		return Info{}, false
	}
	firstData, firstDataLen, ok := readOggPageAt(file, fileSize, headBuf, offset)
	if !ok {
		return Info{}, false
	}
	if firstData.serial != serial || (firstData.flags&0x02) != 0 || (firstData.flags&0x01) != 0 ||
		firstData.sequence != expectedSeq {
		return Info{}, false
	}

	if codec == "opus" {
		var firstPageSamples uint64
		bodyOff := 0
		pktStart := 0
		pktLen := 0
		for _, lace := range firstData.segments {
			segLen := int(lace)
			if bodyOff+segLen > len(firstData.body) {
				return Info{}, false
			}
			if pktLen == 0 {
				pktStart = bodyOff
			}
			bodyOff += segLen
			pktLen += segLen
			if lace == 255 {
				continue
			}
			pkt := firstData.body[pktStart : pktStart+pktLen]
			if bytes.HasPrefix(pkt, []byte("OpusHead")) || bytes.HasPrefix(pkt, []byte("OpusTags")) {
				return Info{}, false
			}
			samples, err := oggOpusPacketSamples(pkt, int64(len(pkt)))
			if err != nil {
				return Info{}, false
			}
			firstPageSamples += uint64(samples)
			pktLen = 0
		}
		if firstPageSamples == 0 || firstData.granule == ^uint64(0) {
			return Info{}, false
		}
		if (firstData.flags & 0x04) == 0 {
			if firstData.granule != firstPageSamples {
				// Non-zero start granule (e.g. cut/live Opus stream) -> ffprobe.
				return Info{}, false
			}
		} else if firstData.granule <= preSkip || firstData.granule > firstPageSamples {
			return Info{}, false
		}
	}

	var lastPage oggPage
	if (firstData.flags & 0x04) != 0 {
		// Single audio page covers the entire stream; reject trailing chained data.
		if offset+firstDataLen != fileSize {
			return Info{}, false
		}
		lastPage = firstData
	} else {
		var ok bool
		lastPage, ok = findFinalOggPage(file, fileSize, serial)
		if !ok {
			return Info{}, false
		}
	}

	if lastPage.granule == ^uint64(0) || lastPage.granule > math.MaxInt64 {
		return Info{}, false
	}

	var durationTicks int64
	if codec == "opus" {
		if lastPage.granule <= preSkip {
			return Info{}, false
		}
		durationTicks, ok = ticksFromRatio(int64(lastPage.granule-preSkip), 48000)
	} else {
		if lastPage.granule == 0 {
			return Info{}, false
		}
		durationTicks, ok = ticksFromRatio(int64(lastPage.granule), int64(sampleRate))
	}
	if !ok || durationTicks <= 0 {
		return Info{}, false
	}

	return Info{
		ProbeVersion:     CurrentProbeVersion,
		Container:        "ogg",
		DurationTicks:    durationTicks,
		FormatStartTicks: 0,
		FormatStartKnown: true,
		Bitrate:          nativeFormatBitrate(fileSize, durationTicks),
		Size:             fileSize,
		Streams: []Stream{{
			Index:            0,
			Codec:            codec,
			CodecType:        "audio",
			Language:         streamLang,
			Title:            streamTitle,
			CodecTag:         "0x0000",
			CodecTagString:   "[0][0][0][0]",
			Channels:         channels,
			SampleRate:       sampleRate,
			Bitrate:          streamBitrate,
			ChannelLayout:    layout,
			TimeBase:         fmt.Sprintf("1/%d", sampleRate),
			AverageFrameRate: "0/0",
			RealFrameRate:    "0/0",
			IsDefault:        false,
		}},
		Chapters:      []Chapter{},
		EmbeddedMusic: &MusicMetadata{Version: CurrentMusicMetadataVersion},
	}, true
}

// findFinalOggPage reads a bounded 64 KiB tail window near EOF, locates the
// authentic CRC-verified Ogg page chain reaching EOF, verifies single-stream
// serial/EOS consistency, and returns the final EOS page.
func findFinalOggPage(file *os.File, fileSize int64, serial uint32) (oggPage, bool) {
	tailLen := fileSize
	if tailLen > nativeOggTailWindowBytes {
		tailLen = nativeOggTailWindowBytes
	}
	tailOffset := fileSize - tailLen
	tailBuf := make([]byte, tailLen)
	if _, err := file.ReadAt(tailBuf, tailOffset); err != nil {
		return oggPage{}, false
	}

	magic := []byte("OggS")
	search := 0
	for search+27 <= len(tailBuf) {
		rel := bytes.Index(tailBuf[search:], magic)
		if rel < 0 {
			return oggPage{}, false
		}
		cand := search + rel
		first, firstLen, ok := parseOggPage(tailBuf, cand)
		if !ok {
			search = cand + 1
			continue
		}
		// Walk from this CRC-verified page to EOF. Any serial mismatch, chained
		// BOS, or premature EOS proves a multi-stream / chained Ogg -> reject.
		cur := cand
		p := first
		pLen := firstLen
		var prevSeq uint32
		hasPrev := false
		for {
			if p.serial != serial {
				return oggPage{}, false
			}
			if (p.flags&0x02) != 0 && tailOffset+int64(cur) != 0 {
				return oggPage{}, false
			}
			if hasPrev && p.sequence != prevSeq+1 {
				return oggPage{}, false
			}
			prevSeq = p.sequence
			hasPrev = true
			next := cur + pLen
			if next == len(tailBuf) {
				if (p.flags & 0x04) == 0 {
					// Truncated Ogg stream without EOS flag -> ffprobe.
					return oggPage{}, false
				}
				return p, true
			}
			if (p.flags & 0x04) != 0 {
				// Premature EOS before EOF -> chained Ogg -> ffprobe.
				return oggPage{}, false
			}
			nextPage, nextLen, ok := parseOggPage(tailBuf, next)
			if !ok {
				// Trailing garbage or broken page chain -> ffprobe.
				return oggPage{}, false
			}
			cur = next
			p = nextPage
			pLen = nextLen
		}
	}
	return oggPage{}, false
}

// parseVorbisComments parses a Vorbis-style comment block (used by FLAC
// VORBIS_COMMENT, Ogg OpusTags, and Ogg/MKV Vorbis comment headers).
//
// Any embedded picture, cuesheet, chapter tag, channel-mask override, malformed
// entry, or duplicate key returns ok=false so ffprobe inspects the file.
// When extractMusicTags is true (FLAC format.tags), recognized music metadata
// tags are parsed with completeMusicMetadata for exact EmbeddedMusic parity.
// When extractMusicTags is false (Ogg stream.tags), TITLE and LANGUAGE are
// returned for Stream.Title and Stream.Language parity.
func parseVorbisComments(data []byte, extractMusicTags bool) (music *MusicMetadata, title, language string, ok bool) {
	if len(data) < 8 {
		return nil, "", "", false
	}
	vendorLen := binary.LittleEndian.Uint32(data[0:4])
	if uint64(vendorLen) > uint64(len(data)-8) {
		return nil, "", "", false
	}
	pos := 4 + int(vendorLen)
	count := binary.LittleEndian.Uint32(data[pos : pos+4])
	pos += 4
	if count > nativeMaxVorbisCommentCount {
		return nil, "", "", false
	}

	var musicTags map[string]string
	if extractMusicTags {
		musicTags = make(map[string]string)
	}
	var seenTitle, seenLang bool

	for i := uint32(0); i < count; i++ {
		if pos+4 > len(data) {
			return nil, "", "", false
		}
		entryLen := binary.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		if uint64(entryLen) > uint64(len(data)-pos) {
			return nil, "", "", false
		}
		entry := string(data[pos : pos+int(entryLen)])
		pos += int(entryLen)

		key, val, hasEq := strings.Cut(entry, "=")
		if !hasEq || key == "" {
			return nil, "", "", false
		}
		if strings.EqualFold(key, "METADATA_BLOCK_PICTURE") ||
			strings.EqualFold(key, "COVERART") ||
			strings.EqualFold(key, "COVERARTMIME") ||
			strings.EqualFold(key, "CUESHEET") ||
			strings.EqualFold(key, "WAVEFORMATEXTENSIBLE_CHANNEL_MASK") ||
			(len(key) >= 7 && strings.EqualFold(key[:7], "CHAPTER")) {
			return nil, "", "", false
		}

		if extractMusicTags {
			norm := musicMetadataTagName(key)
			if norm == "" {
				continue
			}
			if !utf8.ValidString(val) || len(val) > maxMusicMetadataNameBytes || strings.IndexFunc(val, unicode.IsControl) >= 0 {
				return nil, "", "", false
			}
			// FFmpeg concatenates duplicate Vorbis comment keys with ";"; fall back
			// to ffprobe on duplicates to avoid any divergence.
			if _, dup := musicTags[norm]; dup {
				return nil, "", "", false
			}
			musicTags[norm] = val
		} else {
			if strings.EqualFold(key, "title") {
				if seenTitle || !utf8.ValidString(val) {
					return nil, "", "", false
				}
				title = val
				seenTitle = true
			} else if strings.EqualFold(key, "language") {
				if seenLang || !utf8.ValidString(val) {
					return nil, "", "", false
				}
				language = val
				seenLang = true
			}
		}
	}

	if extractMusicTags {
		result := MusicMetadata{
			Version:     CurrentMusicMetadataVersion,
			Title:       musicTags["title"],
			Album:       musicTags["album"],
			Artist:      musicTags["artist"],
			AlbumArtist: musicTags["album_artist"],
		}
		if err := completeMusicMetadata(&result, musicTags); err != nil {
			return nil, "", "", false
		}
		return &result, "", "", true
	}
	return nil, title, language, true
}
