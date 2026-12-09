package probe

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"strings"
	"unicode/utf8"
)

// probeFLAC probes a native FLAC stream ("fLaC" magic) from its metadata blocks
// and leading frame sync without spawning ffprobe.
func probeFLAC(r io.ReaderAt, fileSize int64) (AssetFacts, bool) {
	if fileSize < 48 {
		return AssetFacts{}, false
	}
	readLen := min(fileSize, int64(maxAudioHeaderBytes))
	headBuf := make([]byte, readLen)
	if !readFullAt(r, headBuf, 0) || !bytes.Equal(headBuf[:4], []byte("fLaC")) {
		return AssetFacts{}, false
	}

	readBytes := func(offset, length int64) ([]byte, bool) {
		if offset < 0 || length < 0 || offset+length > fileSize {
			return nil, false
		}
		if offset+length <= int64(len(headBuf)) {
			return headBuf[offset : offset+length], true
		}
		out := make([]byte, length)
		if !readFullAt(r, out, offset) {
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
		foundLast      bool
	)

	offset := int64(4)
	for blockIdx := 0; blockIdx < maxFLACMetadataBlocks; blockIdx++ {
		hdr, ok := readBytes(offset, 4)
		if !ok {
			return AssetFacts{}, false
		}
		isLast := (hdr[0] & 0x80) != 0
		blockType := hdr[0] & 0x7f
		blockLen := int64(hdr[1])<<16 | int64(hdr[2])<<8 | int64(hdr[3])
		payloadOffset := offset + 4
		if blockType == 127 || payloadOffset+blockLen > fileSize {
			return AssetFacts{}, false
		}

		if blockIdx == 0 {
			if blockType != 0 || blockLen != 34 {
				return AssetFacts{}, false
			}
			si, ok := readBytes(payloadOffset, 34)
			if !ok {
				return AssetFacts{}, false
			}
			minBlock := binary.BigEndian.Uint16(si[0:2])
			maxBlock := binary.BigEndian.Uint16(si[2:4])
			if minBlock < 16 || maxBlock < minBlock {
				return AssetFacts{}, false
			}
			packed := binary.BigEndian.Uint64(si[10:18])
			sampleRate = int(packed >> 44)
			channels = int((packed>>41)&0x07) + 1
			bitDepth = int((packed>>36)&0x1f) + 1
			totalSamples = int64(packed & ((uint64(1) << 36) - 1))
			if sampleRate <= 0 || sampleRate > 768000 || bitDepth < 4 || bitDepth > 32 || totalSamples <= 0 {
				return AssetFacts{}, false
			}
			layout = flacChannelLayout(channels)
			if layout == "" {
				return AssetFacts{}, false
			}
			hasStreamInfo = true
		} else {
			switch blockType {
			case 0:
				return AssetFacts{}, false
			case 1, 2, 3:
				// PADDING, APPLICATION, SEEKTABLE
			case 4:
				if sawVorbisBlock || blockLen > maxVorbisCommentBytes {
					return AssetFacts{}, false
				}
				vc, ok := readBytes(payloadOffset, blockLen)
				if !ok {
					return AssetFacts{}, false
				}
				if _, _, ok := parseVorbisComments(vc); !ok {
					return AssetFacts{}, false
				}
				sawVorbisBlock = true
			case 5, 6:
				// CUESHEET (chapters) or PICTURE (cover art) -> ffprobe.
				return AssetFacts{}, false
			default:
				return AssetFacts{}, false
			}
		}

		offset = payloadOffset + blockLen
		if isLast {
			foundLast = true
			break
		}
	}
	if !hasStreamInfo || !foundLast {
		return AssetFacts{}, false
	}

	frameHdr, ok := readBytes(offset, 6)
	if !ok {
		return AssetFacts{}, false
	}
	if frameHdr[0] != 0xff || (frameHdr[1]&0xfe) != 0xf8 || (frameHdr[2]>>4) == 0 || (frameHdr[3]&1) != 0 || frameHdr[4] != 0x00 {
		return AssetFacts{}, false
	}

	durationMS, ok := msFromRatio(totalSamples, int64(sampleRate))
	if !ok || durationMS <= 0 {
		return AssetFacts{}, false
	}

	return AssetFacts{
		Container:   "flac",
		DurationMS:  durationMS,
		BitrateBPS:  formatBitrateBPS(fileSize, durationMS),
		ProbeSource: SourceNative,
		Streams: []StreamFacts{{
			Index:         0,
			Kind:          KindAudio,
			Codec:         "flac",
			BitDepth:      bitDepth,
			Channels:      channels,
			ChannelLayout: layout,
			SampleRate:    sampleRate,
		}},
		Chapters: []ChapterFacts{},
	}, true
}

var oggCRCTable = func() [256]uint32 {
	var table [256]uint32
	for index := range table {
		value := uint32(index) << 24
		for range 8 {
			if value&0x80000000 != 0 {
				value = value<<1 ^ 0x04c11db7
			} else {
				value <<= 1
			}
		}
		table[index] = value
	}
	return table
}()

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
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)^page[i]]
	}
	for i := 0; i < 4; i++ {
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)]
	}
	for i := 26; i < len(page); i++ {
		crc = crc<<8 ^ oggCRCTable[byte(crc>>24)^page[i]]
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

func readOggPageAt(r io.ReaderAt, fileSize int64, headBuf []byte, offset int64) (oggPage, int64, bool) {
	if offset < 0 || offset+27 > fileSize {
		return oggPage{}, 0, false
	}
	if offset+27 <= int64(len(headBuf)) {
		if p, pLen, ok := parseOggPage(headBuf, int(offset)); ok {
			return p, int64(pLen), true
		}
		if !bytes.Equal(headBuf[offset:offset+4], []byte("OggS")) || headBuf[offset+4] != 0 || (headBuf[offset+5]&^byte(7)) != 0 {
			return oggPage{}, 0, false
		}
	}
	var hdr [27]byte
	if !readFullAt(r, hdr[:], offset) {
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
	if !readFullAt(r, segBuf, offset+27) {
		return oggPage{}, 0, false
	}
	bodyLen := 0
	for _, s := range segBuf {
		bodyLen += int(s)
	}
	pageLen := 27 + numSegs + bodyLen
	if pageLen > maxOggPageBytes || offset+int64(pageLen) > fileSize {
		return oggPage{}, 0, false
	}
	pageBuf := make([]byte, pageLen)
	if !readFullAt(r, pageBuf, offset) {
		return oggPage{}, 0, false
	}
	p, parsedLen, ok := parseOggPage(pageBuf, 0)
	if !ok {
		return oggPage{}, 0, false
	}
	return p, int64(parsedLen), true
}

func oggOpusPacketSamples(pkt []byte) (uint16, bool) {
	if len(pkt) == 0 {
		return 0, false
	}
	toc := pkt[0]
	var frameSamples int
	if toc&0x80 != 0 {
		frameSamples = 120 << ((toc >> 3) & 3)
	} else if toc&0x60 == 0x60 {
		frameSamples = 480 << ((toc >> 3) & 1)
	} else if (toc>>3)&3 == 3 {
		frameSamples = 2880
	} else {
		frameSamples = 480 << ((toc >> 3) & 3)
	}
	frames := 1
	switch toc & 3 {
	case 1, 2:
		frames = 2
	case 3:
		if len(pkt) < 2 {
			return 0, false
		}
		frames = int(pkt[1] & 0x3f)
	}
	samples := frames * frameSamples
	if samples <= 0 || samples > 5760 {
		return 0, false
	}
	return uint16(samples), true
}

// probeOgg probes a single-stream Ogg Opus or Ogg Vorbis audio container
// without spawning ffprobe.
func probeOgg(r io.ReaderAt, fileSize int64) (AssetFacts, bool) {
	if fileSize < 27 {
		return AssetFacts{}, false
	}
	readLen := min(fileSize, int64(maxAudioHeaderBytes))
	headBuf := make([]byte, readLen)
	if !readFullAt(r, headBuf, 0) {
		return AssetFacts{}, false
	}

	page0, page0Len, ok := readOggPageAt(r, fileSize, headBuf, 0)
	if !ok {
		return AssetFacts{}, false
	}
	if (page0.flags&0x02) == 0 || (page0.flags&0x01) != 0 || (page0.flags&0x04) != 0 ||
		page0.sequence != 0 || page0.granule != 0 || len(page0.segments) == 0 {
		return AssetFacts{}, false
	}
	if page0.segments[len(page0.segments)-1] == 255 {
		return AssetFacts{}, false
	}
	for i := 0; i < len(page0.segments)-1; i++ {
		if page0.segments[i] < 255 {
			return AssetFacts{}, false
		}
	}

	serial := page0.serial
	var (
		codec        string
		sampleRate   int
		channels     int
		layout       string
		preSkip      uint64
		requiredHdrs int
		streamTitle  string
		streamLang   string
	)
	if ch, ps, lay, ok := parseOpusHeadHeader(page0.body); ok {
		codec = "opus"
		sampleRate = 48000
		channels = ch
		preSkip = ps
		layout = lay
		requiredHdrs = 2
	} else if sr, ch, lay, ok := parseVorbisIdentHeader(page0.body); ok {
		codec = "vorbis"
		sampleRate = sr
		channels = ch
		layout = lay
		requiredHdrs = 3
	} else {
		return AssetFacts{}, false
	}

	offset := page0Len
	expectedSeq := uint32(1)
	headers := 1
	packetOpen := false
	var curPacket []byte

	for headers < requiredHdrs {
		if offset >= fileSize || offset > maxOggHeaderScanBytes {
			return AssetFacts{}, false
		}
		p, pLen, ok := readOggPageAt(r, fileSize, headBuf, offset)
		if !ok {
			return AssetFacts{}, false
		}
		if p.serial != serial || (p.flags&0x02) != 0 || (p.flags&0x04) != 0 ||
			p.sequence != expectedSeq || ((p.flags&0x01) != 0) != packetOpen {
			return AssetFacts{}, false
		}
		if p.granule != 0 && p.granule != ^uint64(0) {
			return AssetFacts{}, false
		}
		bodyOff := 0
		for _, lace := range p.segments {
			segLen := int(lace)
			if bodyOff+segLen > len(p.body) || len(curPacket)+segLen > maxVorbisCommentBytes {
				return AssetFacts{}, false
			}
			curPacket = append(curPacket, p.body[bodyOff:bodyOff+segLen]...)
			bodyOff += segLen
			if lace == 255 {
				packetOpen = true
				continue
			}
			packetOpen = false
			if headers >= requiredHdrs {
				return AssetFacts{}, false
			}
			switch codec {
			case "opus":
				if len(curPacket) < 16 || !bytes.Equal(curPacket[:8], []byte("OpusTags")) {
					return AssetFacts{}, false
				}
				title, lang, ok := parseVorbisComments(curPacket[8:])
				if !ok {
					return AssetFacts{}, false
				}
				streamTitle, streamLang = title, lang
			case "vorbis":
				if headers == 1 {
					if len(curPacket) < 16 || curPacket[0] != 3 || !bytes.Equal(curPacket[1:7], []byte("vorbis")) ||
						(curPacket[len(curPacket)-1]&1) == 0 {
						return AssetFacts{}, false
					}
					title, lang, ok := parseVorbisComments(curPacket[7 : len(curPacket)-1])
					if !ok {
						return AssetFacts{}, false
					}
					streamTitle, streamLang = title, lang
				} else {
					if len(curPacket) < 8 || curPacket[0] != 5 || !bytes.Equal(curPacket[1:7], []byte("vorbis")) {
						return AssetFacts{}, false
					}
				}
			}
			headers++
			curPacket = curPacket[:0]
		}
		if headers >= requiredHdrs && packetOpen {
			return AssetFacts{}, false
		}
		offset += pLen
		expectedSeq++
	}

	if offset >= fileSize {
		return AssetFacts{}, false
	}
	firstData, firstDataLen, ok := readOggPageAt(r, fileSize, headBuf, offset)
	if !ok {
		return AssetFacts{}, false
	}
	if firstData.serial != serial || (firstData.flags&0x02) != 0 || (firstData.flags&0x01) != 0 ||
		firstData.sequence != expectedSeq {
		return AssetFacts{}, false
	}

	if codec == "opus" {
		var firstPageSamples uint64
		bodyOff := 0
		pktStart := 0
		pktLen := 0
		for _, lace := range firstData.segments {
			segLen := int(lace)
			if bodyOff+segLen > len(firstData.body) {
				return AssetFacts{}, false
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
				return AssetFacts{}, false
			}
			samples, ok := oggOpusPacketSamples(pkt)
			if !ok {
				return AssetFacts{}, false
			}
			firstPageSamples += uint64(samples)
			pktLen = 0
		}
		if firstPageSamples == 0 || firstData.granule == ^uint64(0) {
			return AssetFacts{}, false
		}
		if (firstData.flags & 0x04) == 0 {
			if firstData.granule != firstPageSamples {
				return AssetFacts{}, false
			}
		} else if firstData.granule <= preSkip || firstData.granule > firstPageSamples {
			return AssetFacts{}, false
		}
	}

	var lastPage oggPage
	if (firstData.flags & 0x04) != 0 {
		if offset+firstDataLen != fileSize {
			return AssetFacts{}, false
		}
		lastPage = firstData
	} else {
		var ok bool
		lastPage, ok = findFinalOggPage(r, fileSize, serial)
		if !ok {
			return AssetFacts{}, false
		}
	}

	if lastPage.granule == ^uint64(0) || lastPage.granule > math.MaxInt64 {
		return AssetFacts{}, false
	}

	var durationMS int64
	if codec == "opus" {
		if lastPage.granule <= preSkip {
			return AssetFacts{}, false
		}
		durationMS, ok = msFromRatio(int64(lastPage.granule-preSkip), 48000)
	} else {
		if lastPage.granule == 0 {
			return AssetFacts{}, false
		}
		durationMS, ok = msFromRatio(int64(lastPage.granule), int64(sampleRate))
	}
	if !ok || durationMS <= 0 {
		return AssetFacts{}, false
	}

	return AssetFacts{
		Container:   "ogg",
		DurationMS:  durationMS,
		BitrateBPS:  formatBitrateBPS(fileSize, durationMS),
		ProbeSource: SourceNative,
		Streams: []StreamFacts{{
			Index:         0,
			Kind:          KindAudio,
			Codec:         codec,
			Channels:      channels,
			ChannelLayout: layout,
			SampleRate:    sampleRate,
			Language:      normalizeLanguageTag(streamLang),
			Title:         streamTitle,
		}},
		Chapters: []ChapterFacts{},
	}, true
}

func findFinalOggPage(r io.ReaderAt, fileSize int64, serial uint32) (oggPage, bool) {
	tailLen := min(fileSize, int64(oggTailWindowBytes))
	tailOffset := fileSize - tailLen
	tailBuf := make([]byte, tailLen)
	if !readFullAt(r, tailBuf, tailOffset) {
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
					return oggPage{}, false
				}
				return p, true
			}
			if (p.flags & 0x04) != 0 {
				return oggPage{}, false
			}
			nextPage, nextLen, ok := parseOggPage(tailBuf, next)
			if !ok {
				return oggPage{}, false
			}
			cur = next
			p = nextPage
			pLen = nextLen
		}
	}
	return oggPage{}, false
}

func parseVorbisComments(data []byte) (title, language string, ok bool) {
	if len(data) < 8 {
		return "", "", false
	}
	vendorLen := binary.LittleEndian.Uint32(data[0:4])
	if uint64(vendorLen) > uint64(len(data)-8) {
		return "", "", false
	}
	pos := 4 + int(vendorLen)
	count := binary.LittleEndian.Uint32(data[pos : pos+4])
	pos += 4
	if count > maxVorbisCommentCount {
		return "", "", false
	}

	var seenTitle, seenLang bool
	for i := uint32(0); i < count; i++ {
		if pos+4 > len(data) {
			return "", "", false
		}
		entryLen := binary.LittleEndian.Uint32(data[pos : pos+4])
		pos += 4
		if uint64(entryLen) > uint64(len(data)-pos) {
			return "", "", false
		}
		entry := string(data[pos : pos+int(entryLen)])
		pos += int(entryLen)

		key, val, hasEq := strings.Cut(entry, "=")
		if !hasEq || key == "" {
			return "", "", false
		}
		if strings.EqualFold(key, "METADATA_BLOCK_PICTURE") ||
			strings.EqualFold(key, "COVERART") ||
			strings.EqualFold(key, "COVERARTMIME") ||
			strings.EqualFold(key, "CUESHEET") ||
			strings.EqualFold(key, "WAVEFORMATEXTENSIBLE_CHANNEL_MASK") ||
			(len(key) >= 7 && strings.EqualFold(key[:7], "CHAPTER")) {
			return "", "", false
		}

		if strings.EqualFold(key, "title") {
			if seenTitle || !utf8.ValidString(val) {
				return "", "", false
			}
			title = val
			seenTitle = true
		} else if strings.EqualFold(key, "language") {
			if seenLang || !utf8.ValidString(val) {
				return "", "", false
			}
			language = val
			seenLang = true
		}
	}
	return title, language, true
}
