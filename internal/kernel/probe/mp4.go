package probe

import (
	"encoding/binary"
	"io"
	"math"
	"strings"
)

type mp4Span struct {
	offset int64
	size   int64
}

func probeMP4(r io.ReaderAt, fileSize int64) (AssetFacts, bool) {
	var (
		moovOffset int64
		moovSize   int64
		foundFtyp  bool
		foundMoov  bool
		container  = "mp4"
		offset     int64
		hdr        [16]byte
		moofSpans  []mp4Span
	)

	for offset+8 <= fileSize {
		if !readFullAt(r, hdr[:8], offset) {
			return AssetFacts{}, false
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		headerLen := int64(8)
		if boxSize == 1 {
			if offset+16 > fileSize || !readFullAt(r, hdr[8:16], offset+8) {
				return AssetFacts{}, false
			}
			u := binary.BigEndian.Uint64(hdr[8:16])
			if u < 16 || u > uint64(fileSize-offset) {
				return AssetFacts{}, false
			}
			boxSize = int64(u)
			headerLen = 16
		} else if boxSize == 0 {
			boxSize = fileSize - offset
		}
		if boxSize < headerLen || offset+boxSize > fileSize {
			return AssetFacts{}, false
		}
		switch boxType {
		case "ftyp":
			foundFtyp = true
			if boxSize-headerLen >= 4 {
				var brand [4]byte
				if readFullAt(r, brand[:], offset+headerLen) && string(brand[:]) == "qt  " {
					container = "mov"
				}
			}
		case "moof":
			payloadSize := boxSize - headerLen
			if payloadSize > 0 && len(moofSpans) < maxMoofScanBoxes {
				moofSpans = append(moofSpans, mp4Span{
					offset: offset + headerLen,
					size:   payloadSize,
				})
			}
		case "moov":
			if foundMoov {
				return AssetFacts{}, false
			}
			payloadSize := boxSize - headerLen
			if payloadSize <= 0 || payloadSize > maxMoovBytes {
				return AssetFacts{}, false
			}
			moovOffset = offset + headerLen
			moovSize = payloadSize
			foundMoov = true
		}
		offset += boxSize
	}
	if !foundMoov || !foundFtyp {
		return AssetFacts{}, false
	}

	moov := make([]byte, moovSize)
	if !readFullAt(r, moov, moovOffset) {
		return AssetFacts{}, false
	}
	return parseMP4Moov(moov, r, moofSpans, fileSize, container)
}

type mp4Box struct {
	typ     string
	payload []byte
}

func walkMP4Boxes(data []byte, fn func(box mp4Box) bool) bool {
	pos := 0
	for pos+8 <= len(data) {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		if size == 1 {
			if pos+16 > len(data) {
				return false
			}
			u := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if u < 16 || u > uint64(len(data)-pos) {
				return false
			}
			size = int64(u)
			hdrLen = 16
		} else if size == 0 {
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || int64(pos)+size > int64(len(data)) {
			return false
		}
		if !fn(mp4Box{typ: typ, payload: data[pos+hdrLen : pos+int(size)]}) {
			return false
		}
		pos += int(size)
	}
	return true
}

func parseMP4Moov(moov []byte, r io.ReaderAt, moofSpans []mp4Span, fileSize int64, container string) (AssetFacts, bool) {
	var (
		movieTimescale uint32
		movieDuration  uint64
		mehdDuration   uint64
		hasMVHD        bool
		streams        []StreamFacts
		chapters       []ChapterFacts
	)
	altGroupCounts := make(map[uint16]int)
	trackTimescales := make(map[uint32]uint32)
	trexDefaultDur := make(map[uint32]uint32)
	chapTrackIDs := make(map[uint32]struct{})
	type parsedTrack struct {
		stream  StreamFacts
		trackID uint32
		isText  bool
	}
	var rawTracks []parsedTrack

	ok := walkMP4Boxes(moov, func(box mp4Box) bool {
		switch box.typ {
		case "mvex":
			dur, defaults, ok := parseMP4MVEX(box.payload)
			if !ok {
				return false
			}
			if dur > 0 {
				mehdDuration = dur
			}
			for tid, defDur := range defaults {
				trexDefaultDur[tid] = defDur
			}
		case "mvhd":
			ts, dur, ok := parseMP4MVHD(box.payload)
			if !ok {
				return false
			}
			movieTimescale, movieDuration, hasMVHD = ts, dur, true
		case "trak":
			st, trackID, mdhdTS, ag, chapRefs, isText, skipped, ok := parseMP4Trak(box.payload, len(rawTracks))
			if !ok {
				return false
			}
			for _, refID := range chapRefs {
				chapTrackIDs[refID] = struct{}{}
			}
			if skipped {
				return true
			}
			if ag != 0 {
				altGroupCounts[ag]++
				if altGroupCounts[ag] > 1 {
					return false
				}
			}
			if trackID > 0 && mdhdTS > 0 {
				trackTimescales[trackID] = mdhdTS
			}
			rawTracks = append(rawTracks, parsedTrack{stream: st, trackID: trackID, isText: isText})
		case "udta":
			if chs, found, chOK := extractMP4CHPLRecursive(box.payload); found {
				if !chOK {
					return false
				}
				chapters = chs
			}
		case "meta":
			if inner, ok := mp4MetaInner(box.payload); ok {
				if chs, found, chOK := extractMP4CHPLRecursive(inner); found {
					if !chOK {
						return false
					}
					chapters = chs
				}
			}
		}
		return true
	})
	if !ok || !hasMVHD || len(rawTracks) == 0 || movieTimescale == 0 {
		return AssetFacts{}, false
	}

	// Filter out QuickTime chapter shadow tracks referenced via tref/chap when chpl
	// chapters were parsed (FFmpeg emits both udta/chpl and a shadow sbtl/text track).
	for _, rt := range rawTracks {
		if _, isChapTrack := chapTrackIDs[rt.trackID]; isChapTrack && rt.isText {
			continue
		}
		if rt.stream.Kind == KindSubtitle && rt.stream.Codec == "text" {
			// Standalone non-chapter QuickTime text track: fall back to libav/ffprobe.
			return AssetFacts{}, false
		}
		st := rt.stream
		st.Index = len(streams)
		streams = append(streams, st)
	}
	if len(streams) == 0 {
		return AssetFacts{}, false
	}
	// If the file uses QuickTime tref/chap tracks WITHOUT a Nero chpl atom, fall
	// back so libav/ffprobe can extract the sample-table chapter strings.
	if len(chapTrackIDs) > 0 && len(chapters) == 0 {
		return AssetFacts{}, false
	}

	var durationMS int64
	switch {
	case movieDuration > 0:
		durationMS, ok = msFromRatio(int64(movieDuration), int64(movieTimescale))
	case mehdDuration > 0:
		durationMS, ok = msFromRatio(int64(mehdDuration), int64(movieTimescale))
	case len(moofSpans) > 0:
		durationMS, ok = scanMP4MoofDurationMS(r, moofSpans, trackTimescales, trexDefaultDur)
	default:
		ok = false
	}
	if !ok || durationMS <= 0 {
		return AssetFacts{}, false
	}

	if len(chapters) > 0 {
		for i := range chapters {
			if i+1 < len(chapters) && chapters[i+1].StartMS >= chapters[i].StartMS {
				chapters[i].EndMS = chapters[i+1].StartMS
			} else if durationMS > chapters[i].StartMS {
				chapters[i].EndMS = durationMS
			} else {
				chapters[i].EndMS = chapters[i].StartMS
			}
		}
	} else {
		chapters = []ChapterFacts{}
	}

	return AssetFacts{
		Container:   container,
		DurationMS:  durationMS,
		BitrateBPS:  formatBitrateBPS(fileSize, durationMS),
		ProbeSource: SourceNative,
		Streams:     streams,
		Chapters:    chapters,
	}, true
}

func parseMP4MVEX(mvex []byte) (mehdDuration uint64, trexDefaults map[uint32]uint32, ok bool) {
	trexDefaults = make(map[uint32]uint32)
	ok = walkMP4Boxes(mvex, func(box mp4Box) bool {
		switch box.typ {
		case "mehd":
			if len(box.payload) < 8 {
				return false
			}
			switch box.payload[0] {
			case 0:
				mehdDuration = uint64(binary.BigEndian.Uint32(box.payload[4:8]))
			case 1:
				if len(box.payload) < 12 {
					return false
				}
				mehdDuration = binary.BigEndian.Uint64(box.payload[4:12])
			default:
				return false
			}
		case "trex":
			if len(box.payload) < 24 {
				return false
			}
			trackID := binary.BigEndian.Uint32(box.payload[4:8])
			defaultDur := binary.BigEndian.Uint32(box.payload[12:16])
			if trackID > 0 {
				trexDefaults[trackID] = defaultDur
			}
		}
		return true
	})
	return mehdDuration, trexDefaults, ok
}

func scanMP4MoofDurationMS(
	r io.ReaderAt,
	spans []mp4Span,
	trackTimescales map[uint32]uint32,
	trexDefaultDur map[uint32]uint32,
) (int64, bool) {
	var totalRead int64
	trackTicks := make(map[uint32]uint64, len(trackTimescales))

	for _, sp := range spans {
		if sp.size <= 0 || sp.size > maxMoovBytes || totalRead+sp.size > maxMoofScanBytes {
			return 0, false
		}
		buf := make([]byte, sp.size)
		if !readFullAt(r, buf, sp.offset) {
			return 0, false
		}
		totalRead += sp.size

		ok := walkMP4Boxes(buf, func(box mp4Box) bool {
			if box.typ != "traf" {
				return true
			}
			var (
				trackID    uint32
				hasTFHD    bool
				defaultDur uint32
				hasDefDur  bool
				trafTicks  uint64
			)
			tOK := walkMP4Boxes(box.payload, func(tb mp4Box) bool {
				switch tb.typ {
				case "tfhd":
					if len(tb.payload) < 8 {
						return false
					}
					flags := uint32(tb.payload[1])<<16 | uint32(tb.payload[2])<<8 | uint32(tb.payload[3])
					trackID = binary.BigEndian.Uint32(tb.payload[4:8])
					hasTFHD = true
					pos := 8
					if (flags & 0x000001) != 0 {
						pos += 8 // base_data_offset
					}
					if (flags & 0x000002) != 0 {
						pos += 4 // sample_description_index
					}
					if (flags & 0x000008) != 0 {
						if pos+4 > len(tb.payload) {
							return false
						}
						defaultDur = binary.BigEndian.Uint32(tb.payload[pos : pos+4])
						hasDefDur = true
					}
				case "trun":
					if len(tb.payload) < 8 {
						return false
					}
					flags := uint32(tb.payload[1])<<16 | uint32(tb.payload[2])<<8 | uint32(tb.payload[3])
					sampleCount := binary.BigEndian.Uint32(tb.payload[4:8])
					pos := 8
					if (flags & 0x000001) != 0 {
						pos += 4 // data_offset
					}
					if (flags & 0x000004) != 0 {
						pos += 4 // first_sample_flags
					}
					hasSampleDur := (flags & 0x000100) != 0
					if hasSampleDur {
						stride := 4
						if (flags & 0x000200) != 0 {
							stride += 4
						}
						if (flags & 0x000400) != 0 {
							stride += 4
						}
						if (flags & 0x000800) != 0 {
							stride += 4
						}
						if uint64(pos)+uint64(sampleCount)*uint64(stride) > uint64(len(tb.payload)) {
							return false
						}
						for i := uint32(0); i < sampleCount; i++ {
							trafTicks += uint64(binary.BigEndian.Uint32(tb.payload[pos : pos+4]))
							pos += stride
						}
					} else {
						effDur := defaultDur
						if !hasDefDur {
							effDur = trexDefaultDur[trackID]
						}
						trafTicks += uint64(sampleCount) * uint64(effDur)
					}
				}
				return true
			})
			if !tOK {
				return false
			}
			if hasTFHD && trafTicks > 0 {
				trackTicks[trackID] += trafTicks
			}
			return true
		})
		if !ok {
			return 0, false
		}
	}

	var maxMS int64
	for tid, ticks := range trackTicks {
		ts := trackTimescales[tid]
		if ts == 0 || ticks == 0 || ticks > math.MaxInt64 {
			continue
		}
		if ms, ok := msFromRatio(int64(ticks), int64(ts)); ok && ms > maxMS {
			maxMS = ms
		}
	}
	return maxMS, maxMS > 0
}

func mp4MetaInner(payload []byte) ([]byte, bool) {
	if len(payload) >= 8 && string(payload[4:8]) == "hdlr" {
		return payload, true
	}
	if len(payload) >= 12 && payload[0] == 0 && payload[1] == 0 && payload[2] == 0 && payload[3] == 0 {
		return payload[4:], true
	}
	return nil, false
}

func extractMP4CHPLRecursive(data []byte) ([]ChapterFacts, bool, bool) {
	var (
		chapters []ChapterFacts
		found    bool
		ok       = true
	)
	walkMP4Boxes(data, func(box mp4Box) bool {
		if box.typ == "chpl" {
			found = true
			chapters, ok = parseMP4CHPL(box.payload)
			return false
		}
		switch box.typ {
		case "meta":
			if inner, iok := mp4MetaInner(box.payload); iok {
				if chs, f, cok := extractMP4CHPLRecursive(inner); f {
					found = true
					chapters = chs
					ok = cok
					return false
				}
			}
		case "ilst":
			if chs, f, cok := extractMP4CHPLRecursive(box.payload); f {
				found = true
				chapters = chs
				ok = cok
				return false
			}
		}
		return true
	})
	return chapters, found, ok
}

// parseMP4CHPL decodes a Nero-style MP4 chpl atom (written by FFmpeg/MP4Box):
//   v0: [version=0 (1B)][flags (3B)][count (1B)][entries...]
//   v1: [version=1 (1B)][flags (3B)][reserved (4B)][count (1B)][entries...]
// Each entry: [start_100ns (8B BE)][title_len (1B)][title UTF-8 bytes].
func parseMP4CHPL(b []byte) ([]ChapterFacts, bool) {
	if len(b) < 5 {
		return nil, false
	}
	var count int
	var pos int
	switch b[0] {
	case 0:
		count = int(b[4])
		pos = 5
	case 1:
		if len(b) < 9 {
			return nil, false
		}
		count = int(b[8])
		pos = 9
	default:
		return nil, false
	}
	if count == 0 {
		return nil, true
	}
	out := make([]ChapterFacts, 0, count)
	for i := 0; i < count; i++ {
		if pos+9 > len(b) {
			return nil, false
		}
		start100ns := binary.BigEndian.Uint64(b[pos : pos+8])
		titleLen := int(b[pos+8])
		pos += 9
		if pos+titleLen > len(b) {
			return nil, false
		}
		title := strings.TrimSpace(string(b[pos : pos+titleLen]))
		pos += titleLen
		out = append(out, ChapterFacts{
			StartMS: int64(start100ns / 10_000),
			Title:   title,
		})
	}
	return out, true
}

func parseMP4TrefChapters(b []byte) ([]uint32, bool) {
	var refs []uint32
	ok := walkMP4Boxes(b, func(box mp4Box) bool {
		if box.typ != "chap" {
			return false
		}
		if len(box.payload) < 4 || len(box.payload)%4 != 0 {
			return false
		}
		for off := 0; off+4 <= len(box.payload); off += 4 {
			if id := binary.BigEndian.Uint32(box.payload[off : off+4]); id > 0 {
				refs = append(refs, id)
			}
		}
		return true
	})
	return refs, ok && len(refs) > 0
}

func parseMP4MVHD(b []byte) (timescale uint32, duration uint64, ok bool) {
	if len(b) < 20 {
		return 0, 0, false
	}
	switch b[0] {
	case 0:
		timescale = binary.BigEndian.Uint32(b[12:16])
		duration = uint64(binary.BigEndian.Uint32(b[16:20]))
		return timescale, duration, timescale > 0
	case 1:
		if len(b) < 32 {
			return 0, 0, false
		}
		timescale = binary.BigEndian.Uint32(b[20:24])
		duration = binary.BigEndian.Uint64(b[24:32])
		return timescale, duration, timescale > 0
	default:
		return 0, 0, false
	}
}

func parseMP4Trak(trak []byte, index int) (stream StreamFacts, trackID uint32, mdhdTimescale uint32, altGroup uint16, chapRefs []uint32, isText bool, skipped bool, ok bool) {
	var (
		hasTKHD      bool
		trackEnabled bool
		tkhdWidth    int
		tkhdHeight   int
		hasMDIA      bool
		language     string
		handlerType  string
		stblPayload  []byte
	)

	walkOK := walkMP4Boxes(trak, func(box mp4Box) bool {
		switch box.typ {
		case "tkhd":
			tid, enabled, ag, w, h, rotated, tok := parseMP4TKHD(box.payload)
			if !tok || rotated {
				return false
			}
			hasTKHD, trackID, trackEnabled, altGroup, tkhdWidth, tkhdHeight = true, tid, enabled, ag, w, h
		case "edts":
			if !validateMP4Edts(box.payload) {
				return false
			}
		case "tref":
			refs, tok := parseMP4TrefChapters(box.payload)
			if !tok {
				return false
			}
			chapRefs = append(chapRefs, refs...)
		case "mdia":
			hasMDIA = true
			return walkMP4Boxes(box.payload, func(mb mp4Box) bool {
				switch mb.typ {
				case "mdhd":
					ts, lang, mok := parseMP4MDHD(mb.payload)
					if !mok {
						return false
					}
					mdhdTimescale, language = ts, lang
				case "hdlr":
					if len(mb.payload) < 12 {
						return false
					}
					handlerType = string(mb.payload[8:12])
				case "minf":
					return walkMP4Boxes(mb.payload, func(minfBox mp4Box) bool {
						if minfBox.typ == "stbl" {
							stblPayload = minfBox.payload
						}
						return true
					})
				}
				return true
			})
		}
		return true
	})
	if !walkOK || !hasTKHD || !hasMDIA || len(stblPayload) == 0 || mdhdTimescale == 0 {
		return StreamFacts{}, 0, 0, 0, nil, false, false, false
	}

	var kind string
	switch handlerType {
	case "vide":
		kind = KindVideo
	case "soun":
		kind = KindAudio
	case "sbtl", "text":
		kind = KindSubtitle
		isText = true
	default:
		return StreamFacts{}, 0, 0, 0, nil, false, false, false
	}

	var stsdPayload []byte
	var hasSTZ2 bool
	walkOK = walkMP4Boxes(stblPayload, func(box mp4Box) bool {
		switch box.typ {
		case "stsd":
			stsdPayload = box.payload
		case "stz2":
			hasSTZ2 = true
			return false
		}
		return true
	})
	if !walkOK || hasSTZ2 || len(stsdPayload) < 16 {
		return StreamFacts{}, 0, 0, 0, nil, false, false, false
	}

	stream = StreamFacts{
		Index:     index,
		Kind:      kind,
		Language:  normalizeLanguageTag(language),
		IsDefault: trackEnabled,
	}

	stsdSkipped, stsdOK := parseMP4STSD(stsdPayload, kind, &stream)
	if !stsdOK {
		return StreamFacts{}, 0, 0, 0, nil, false, false, false
	}
	if stsdSkipped {
		return StreamFacts{}, trackID, mdhdTimescale, altGroup, chapRefs, isText, true, true
	}

	if kind == KindVideo {
		if stream.Width == 0 {
			stream.Width = tkhdWidth
		}
		if stream.Height == 0 {
			stream.Height = tkhdHeight
		}
		if stream.Width <= 0 || stream.Height <= 0 {
			return StreamFacts{}, 0, 0, 0, nil, false, false, false
		}
	}

	return stream, trackID, mdhdTimescale, altGroup, chapRefs, isText, false, true
}

func parseMP4TKHD(b []byte) (trackID uint32, enabled bool, altGroup uint16, width, height int, rotated bool, ok bool) {
	if len(b) < 84 {
		return 0, false, 0, 0, 0, false, false
	}
	flags := uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	enabled = (flags & 0x01) != 0
	var base int
	switch b[0] {
	case 0:
		trackID = binary.BigEndian.Uint32(b[12:16])
		base = 32
	case 1:
		if len(b) < 96 {
			return 0, false, 0, 0, 0, false, false
		}
		trackID = binary.BigEndian.Uint32(b[20:24])
		base = 44
	default:
		return 0, false, 0, 0, 0, false, false
	}
	altGroup = binary.BigEndian.Uint16(b[base+2 : base+4])
	mOff := base + 8
	a := int32(binary.BigEndian.Uint32(b[mOff : mOff+4]))
	mb := int32(binary.BigEndian.Uint32(b[mOff+4 : mOff+8]))
	mc := int32(binary.BigEndian.Uint32(b[mOff+12 : mOff+16]))
	d := int32(binary.BigEndian.Uint32(b[mOff+16 : mOff+20]))
	if mb != 0 || mc != 0 || a <= 0 || d <= 0 {
		rotated = true
	}
	width = int(binary.BigEndian.Uint32(b[mOff+36:mOff+40]) >> 16)
	height = int(binary.BigEndian.Uint32(b[mOff+40:mOff+44]) >> 16)
	return trackID, enabled, altGroup, width, height, rotated, true
}

func validateMP4Edts(edts []byte) bool {
	valid := true
	walkMP4Boxes(edts, func(box mp4Box) bool {
		if box.typ != "elst" {
			return true
		}
		if len(box.payload) < 8 {
			valid = false
			return false
		}
		version := box.payload[0]
		entryCount := binary.BigEndian.Uint32(box.payload[4:8])
		if entryCount > 1 {
			valid = false
			return false
		}
		if entryCount == 1 {
			if version == 0 {
				if len(box.payload) < 20 {
					valid = false
					return false
				}
				mediaTime := int32(binary.BigEndian.Uint32(box.payload[12:16]))
				mediaRateInt := int16(binary.BigEndian.Uint16(box.payload[16:18]))
				if mediaTime < 0 || mediaRateInt != 1 {
					valid = false
					return false
				}
			} else if version == 1 {
				if len(box.payload) < 28 {
					valid = false
					return false
				}
				mediaTime := int64(binary.BigEndian.Uint64(box.payload[16:24]))
				mediaRateInt := int16(binary.BigEndian.Uint16(box.payload[24:26]))
				if mediaTime < 0 || mediaRateInt != 1 {
					valid = false
					return false
				}
			} else {
				valid = false
				return false
			}
		}
		return true
	})
	return valid
}

func parseMP4MDHD(b []byte) (timescale uint32, lang string, ok bool) {
	if len(b) < 24 {
		return 0, "", false
	}
	var langCode uint16
	switch b[0] {
	case 0:
		timescale = binary.BigEndian.Uint32(b[12:16])
		langCode = binary.BigEndian.Uint16(b[20:22])
	case 1:
		if len(b) < 36 {
			return 0, "", false
		}
		timescale = binary.BigEndian.Uint32(b[20:24])
		langCode = binary.BigEndian.Uint16(b[32:34])
	default:
		return 0, "", false
	}
	if timescale == 0 {
		return 0, "", false
	}
	c1 := byte(((langCode >> 10) & 0x1f) + 0x60)
	c2 := byte(((langCode >> 5) & 0x1f) + 0x60)
	c3 := byte((langCode & 0x1f) + 0x60)
	if c1 >= 'a' && c1 <= 'z' && c2 >= 'a' && c2 <= 'z' && c3 >= 'a' && c3 <= 'z' {
		lang = string([]byte{c1, c2, c3})
	}
	return timescale, lang, true
}

func isMP4CoverArtESDS(payload []byte) bool {
	if len(payload) < 8 {
		return false
	}
	b := payload[4:]
	pos := 0
	readLen := func() (int, bool) {
		val := 0
		for i := 0; i < 4; i++ {
			if pos >= len(b) {
				return 0, false
			}
			cur := b[pos]
			pos++
			val = (val << 7) | int(cur&0x7f)
			if (cur & 0x80) == 0 {
				return val, true
			}
		}
		return val, true
	}
	if pos >= len(b) || b[pos] != 0x03 {
		return false
	}
	pos++
	if _, ok := readLen(); !ok || pos+3 > len(b) {
		return false
	}
	flags := b[pos+2]
	pos += 3
	if (flags & 0x80) != 0 {
		pos += 2
	}
	if (flags & 0x40) != 0 {
		if pos >= len(b) {
			return false
		}
		pos += 1 + int(b[pos])
	}
	if (flags & 0x20) != 0 {
		pos += 2
	}
	if pos >= len(b) || b[pos] != 0x04 {
		return false
	}
	pos++
	if _, ok := readLen(); !ok || pos+1 > len(b) {
		return false
	}
	// 0x6C = JPEG / MJPEG, 0x6D = PNG
	return b[pos] == 0x6C || b[pos] == 0x6D
}

func parseMP4STSD(b []byte, kind string, stream *StreamFacts) (skipped bool, ok bool) {
	if len(b) < 16 {
		return false, false
	}
	entryCount := binary.BigEndian.Uint32(b[4:8])
	if entryCount != 1 {
		return false, false
	}
	entrySize := int(binary.BigEndian.Uint32(b[8:12]))
	fourCC := string(b[12:16])
	if entrySize < 8 || 8+entrySize > len(b) {
		return false, false
	}
	entry := b[16 : 8+entrySize]

	switch kind {
	case KindVideo:
		if fourCC == "encv" {
			return false, false
		}
		// Embedded still-image cover-art tracks (MJPEG / PNG / GIF / TIFF).
		switch fourCC {
		case "jpeg", "mjpa", "mjpb", "png ", "gif ", "tiff":
			return true, true
		}
		if len(entry) < 78 {
			return false, false
		}
		stream.Width = int(binary.BigEndian.Uint16(entry[24:26]))
		stream.Height = int(binary.BigEndian.Uint16(entry[26:28]))
		children := entry[78:]
		if fourCC == "mp4v" {
			isCover := false
			walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "esds" && isMP4CoverArtESDS(child.payload) {
					isCover = true
					return false
				}
				return true
			})
			if isCover {
				return true, true
			}
			return false, false
		}
		var cfg parsedVideoConfig
		var hasCfg bool
		var colrTransfer, colrSpace string
		var dvProfile int
		isDVFourCC := fourCC == "dvh1" || fourCC == "dvhe" || fourCC == "dvHE" ||
			fourCC == "dva1" || fourCC == "dvav" || fourCC == "dav1"

		walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
			switch child.typ {
			case "sinf":
				return false
			case "mdcv", "clli":
				// HDR10 static mastering display / content light level metadata.
				return true
			case "dvcC", "dvvC", "dvwC":
				prof, dvOK := parseDolbyVisionConfig(child.payload)
				if !dvOK {
					return false
				}
				dvProfile = prof
			case "fiel":
				if len(child.payload) < 1 {
					return false
				}
				switch child.payload[0] {
				case 1:
					stream.Interlaced = false
				case 2:
					stream.Interlaced = true
				default:
					return false
				}
			case "colr":
				if len(child.payload) >= 10 && string(child.payload[0:4]) == "nclx" {
					trc := uint32(binary.BigEndian.Uint16(child.payload[6:8]))
					mat := uint32(binary.BigEndian.Uint16(child.payload[8:10]))
					colrTransfer = isoColorTransfer(trc)
					colrSpace = isoColorSpace(mat)
				}
			case "avcC":
				if fourCC != "avc1" && fourCC != "avc3" && fourCC != "dva1" && fourCC != "dvav" {
					return false
				}
				c, cok := parseAVCC(child.payload)
				if !cok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "h264"
			case "hvcC":
				if fourCC != "hvc1" && fourCC != "hev1" && fourCC != "dvh1" && fourCC != "dvhe" && fourCC != "dvHE" {
					return false
				}
				c, cok := parseHVCC(child.payload)
				if !cok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "hevc"
			case "av1C":
				if fourCC != "av01" && fourCC != "dav1" {
					return false
				}
				c, cok := parseAV1C(child.payload)
				if !cok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "av1"
			case "vpcC":
				if fourCC != "vp09" {
					return false
				}
				c, cok := parseVPCC(child.payload)
				if !cok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "vp9"
			}
			return true
		})
		if !walkOK || !hasCfg {
			return false, false
		}
		if isDVFourCC && dvProfile == 0 {
			return false, false
		}
		stream.Profile = cfg.profile
		stream.BitDepth = cfg.bitDepth
		stream.Chroma = cfg.chroma
		stream.DVProfile = dvProfile
		if cfg.interlaced {
			stream.Interlaced = true
		}
		if cfg.colorTransfer != "" {
			stream.ColorTransfer = cfg.colorTransfer
		} else {
			stream.ColorTransfer = colrTransfer
		}
		if cfg.colorSpace != "" {
			stream.ColorSpace = cfg.colorSpace
		} else {
			stream.ColorSpace = colrSpace
		}
		return false, true

	case KindAudio:
		if fourCC == "enca" {
			return false, false
		}
		if len(entry) < 28 {
			return false, false
		}
		soundVersion := binary.BigEndian.Uint16(entry[8:10])
		channels := int(binary.BigEndian.Uint16(entry[16:18]))
		sampleRate := int(binary.BigEndian.Uint32(entry[24:28]) >> 16)
		childOff := 28
		switch soundVersion {
		case 0:
		case 1:
			childOff = 44
		case 2:
			if len(entry) < 64 {
				return false, false
			}
			if srBits := binary.BigEndian.Uint64(entry[28:36]); srBits != 0 {
				if sr := math.Float64frombits(srBits); sr > 0 && !math.IsNaN(sr) && !math.IsInf(sr, 0) {
					sampleRate = int(math.Round(sr))
				}
			}
			if ch := binary.BigEndian.Uint32(entry[36:40]); ch > 0 && ch <= 64 {
				channels = int(ch)
			}
			childOff = 64
		default:
			return false, false
		}
		if childOff > len(entry) {
			return false, false
		}
		children := entry[childOff:]
		var layout string
		switch fourCC {
		case "mp4a":
			var parsed bool
			walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "esds" {
					codec, prof, sr, ch, eok := parseMP4ESDS(child.payload)
					if !eok {
						return false
					}
					stream.Codec = codec
					stream.Profile = prof
					if sr > 0 {
						sampleRate = sr
					}
					if ch > 0 {
						channels = ch
					}
					parsed = true
				}
				return true
			})
			if !walkOK || !parsed {
				return false, false
			}
		case "ac-3":
			var parsed bool
			walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dac3" {
					sr, ch, lay, aok := parseAC3DAC3(child.payload)
					if !aok {
						return false
					}
					stream.Codec = "ac3"
					sampleRate, channels, layout = sr, ch, lay
					parsed = true
				}
				return true
			})
			if !walkOK || !parsed {
				return false, false
			}
		case "ec-3":
			var parsed bool
			walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dec3" {
					sr, ch, lay, eok := parseEAC3DEC3(child.payload)
					if !eok {
						return false
					}
					stream.Codec = "eac3"
					sampleRate, channels, layout = sr, ch, lay
					parsed = true
				}
				return true
			})
			if !walkOK || !parsed {
				return false, false
			}
		case "fLaC":
			var parsed bool
			walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dfLa" {
					sr, ch, bd, lay, fok := parseFLACStreamInfo(child.payload, true)
					if !fok {
						return false
					}
					stream.Codec = "flac"
					stream.BitDepth = bd
					sampleRate, channels, layout = sr, ch, lay
					parsed = true
				}
				return true
			})
			if !walkOK || !parsed {
				return false, false
			}
		case "alac":
			var parsed bool
			walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "alac" {
					sr, ch, bd, lay, aok := parseALACConfig(child.payload, true)
					if !aok {
						return false
					}
					stream.Codec = "alac"
					stream.BitDepth = bd
					sampleRate, channels, layout = sr, ch, lay
					parsed = true
				}
				return true
			})
			if !walkOK || !parsed {
				return false, false
			}
		case "Opus":
			stream.Codec = "opus"
			sampleRate = 48000
			walkOK := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dOps" {
					if len(child.payload) < 11 || child.payload[0] != 0 || child.payload[10] > 1 {
						return false
					}
					channels = int(child.payload[1])
				}
				return true
			})
			if !walkOK {
				return false, false
			}
			layout = oggVorbisChannelLayout(channels)
		default:
			return false, false
		}
		if sampleRate <= 0 || channels <= 0 {
			return false, false
		}
		stream.SampleRate = sampleRate
		stream.Channels = channels
		if layout == "" {
			layout = defaultChannelLayout(channels)
		}
		stream.ChannelLayout = layout
		return false, stream.ChannelLayout != ""

	case KindSubtitle:
		if fourCC == "tx3g" {
			stream.Codec = "mov_text"
			return false, true
		}
		if fourCC == "text" {
			stream.Codec = "text"
			return false, true
		}
		return false, false
	}
	return false, false
}

func parseMP4ESDS(payload []byte) (codec, profile string, sampleRate, channels int, ok bool) {
	if len(payload) < 8 {
		return "", "", 0, 0, false
	}
	b := payload[4:]
	pos := 0
	readLen := func() (int, bool) {
		val := 0
		for i := 0; i < 4; i++ {
			if pos >= len(b) {
				return 0, false
			}
			cur := b[pos]
			pos++
			val = (val << 7) | int(cur&0x7f)
			if (cur & 0x80) == 0 {
				return val, true
			}
		}
		return val, true
	}

	if pos >= len(b) || b[pos] != 0x03 {
		return "", "", 0, 0, false
	}
	pos++
	if _, ok := readLen(); !ok || pos+3 > len(b) {
		return "", "", 0, 0, false
	}
	flags := b[pos+2]
	pos += 3
	if (flags & 0x80) != 0 {
		pos += 2
	}
	if (flags & 0x40) != 0 {
		if pos >= len(b) {
			return "", "", 0, 0, false
		}
		pos += 1 + int(b[pos])
	}
	if (flags & 0x20) != 0 {
		pos += 2
	}

	if pos >= len(b) || b[pos] != 0x04 {
		return "", "", 0, 0, false
	}
	pos++
	if _, ok := readLen(); !ok || pos+13 > len(b) {
		return "", "", 0, 0, false
	}
	objectType := b[pos]
	pos += 13

	switch objectType {
	case 0x40:
		if pos >= len(b) || b[pos] != 0x05 {
			return "", "", 0, 0, false
		}
		pos++
		ascLen, ok := readLen()
		if !ok || ascLen < 2 || pos+ascLen > len(b) {
			return "", "", 0, 0, false
		}
		prof, sr, ch, ok := parseAACAudioSpecificConfig(b[pos : pos+ascLen])
		if !ok {
			return "", "", 0, 0, false
		}
		return "aac", prof, sr, ch, true
	case 0x69, 0x6B:
		return "mp3", "", 0, 0, true
	default:
		return "", "", 0, 0, false
	}
}
