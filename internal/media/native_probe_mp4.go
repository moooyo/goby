package media

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
)

func probeMP4Native(file *os.File, fileSize int64) (Info, bool) {
	var moovOffset, moovSize int64
	var foundFtyp, foundMoov bool

	var offset int64
	var hdr [16]byte
	for offset+8 <= fileSize {
		n, err := file.ReadAt(hdr[:8], offset)
		if err != nil || n < 8 {
			return Info{}, false
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		headerLen := int64(8)
		if boxSize == 1 {
			if offset+16 > fileSize {
				return Info{}, false
			}
			if _, err := file.ReadAt(hdr[8:16], offset+8); err != nil {
				return Info{}, false
			}
			u := binary.BigEndian.Uint64(hdr[8:16])
			if u < 16 || u > uint64(fileSize-offset) {
				return Info{}, false
			}
			boxSize = int64(u)
			headerLen = 16
		} else if boxSize == 0 {
			boxSize = fileSize - offset
		}
		if boxSize < headerLen || offset+boxSize > fileSize {
			return Info{}, false
		}
		switch boxType {
		case "ftyp":
			foundFtyp = true
		case "moof", "mfra":
			// Fragmented MP4: fall back to ffprobe for exact duration/segment handling.
			return Info{}, false
		case "moov":
			if foundMoov {
				return Info{}, false
			}
			payloadSize := boxSize - headerLen
			if payloadSize <= 0 || payloadSize > nativeMaxMoovBytes {
				return Info{}, false
			}
			moovOffset = offset + headerLen
			moovSize = payloadSize
			foundMoov = true
		}
		offset += boxSize
	}
	if !foundMoov || !foundFtyp {
		return Info{}, false
	}

	moov := make([]byte, moovSize)
	if _, err := file.ReadAt(moov, moovOffset); err != nil {
		return Info{}, false
	}
	return parseMP4Moov(moov, fileSize)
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

func parseMP4Moov(moov []byte, fileSize int64) (Info, bool) {
	var movieTimescale uint32
	var movieDuration uint64
	var hasMVHD bool
	var streams []Stream
	var videoCount int
	var hasChapters bool
	var hasMusicTags bool
	altGroupCounts := make(map[uint16]int)

	ok := walkMP4Boxes(moov, func(box mp4Box) bool {
		switch box.typ {
		case "mvex":
			// Fragmented MP4.
			return false
		case "mvhd":
			ts, dur, ok := parseMP4MVHD(box.payload)
			if !ok {
				return false
			}
			movieTimescale, movieDuration, hasMVHD = ts, dur, true
		case "trak":
			st, ag, ok := parseMP4Trak(box.payload, len(streams))
			if !ok {
				return false
			}
			if ag != 0 {
				altGroupCounts[ag]++
				// Multiple tracks sharing an alternate group may alter default disposition;
				// fall back to ffprobe in that case. Single tracks in a group (e.g.
				// ffmpeg's default alternate_group=1 on the sole audio track) are trivial.
				if altGroupCounts[ag] > 1 {
					return false
				}
			}
			if st.CodecType == "video" {
				videoCount++
			}
			streams = append(streams, st)
		case "udta":
			// Check for embedded chapters (chpl) or cover art (covr); if present,
			// fall back to ffprobe so chapter titles / attached pictures stay exact.
			if mp4ContainsBoxRecursive(box.payload, "chpl") || mp4ContainsBoxRecursive(box.payload, "covr") {
				hasChapters = true
				return false
			}
			if mp4UDTAHasMusicTags(box.payload) {
				hasMusicTags = true
			}
		case "meta":
			inner, ok := mp4MetaInner(box.payload)
			if !ok || mp4ContainsBoxRecursive(inner, "chpl") || mp4ContainsBoxRecursive(inner, "covr") {
				hasChapters = true
				return false
			}
			if mp4MetaHasMusicTags(box.payload) {
				hasMusicTags = true
			}
		}
		return true
	})
	if !ok || !hasMVHD || hasChapters || len(streams) == 0 || movieTimescale == 0 || movieDuration == 0 {
		return Info{}, false
	}

	audioOnly := videoCount == 0
	if audioOnly {
		// Allow clean single-audio-track M4A/MP4 files with supported codecs and
		// no embedded music tags (tagged M4A falls back to ffprobe for EmbeddedMusic).
		if len(streams) != 1 || streams[0].CodecType != "audio" || hasMusicTags ||
			!isSupportedAudioOnlyContainerCodec(streams[0].Codec) {
			return Info{}, false
		}
	}

	durationTicks, ok := ticksFromRatio(int64(movieDuration), int64(movieTimescale))
	if !ok || durationTicks <= 0 {
		return Info{}, false
	}

	info := Info{
		ProbeVersion:     CurrentProbeVersion,
		Container:        "mov,mp4,m4a,3gp,3g2,mj2",
		DurationTicks:    durationTicks,
		FormatStartTicks: 0,
		FormatStartKnown: true,
		Bitrate:          nativeFormatBitrate(fileSize, durationTicks),
		Size:             fileSize,
		Streams:          streams,
		Chapters:         []Chapter{},
	}
	if audioOnly {
		info.EmbeddedMusic = &MusicMetadata{Version: CurrentMusicMetadataVersion}
	}
	return info, true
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

func mp4UDTAHasMusicTags(udta []byte) bool {
	hasTags := false
	ok := walkMP4Boxes(udta, func(box mp4Box) bool {
		switch box.typ {
		case "free", "skip":
			return true
		case "meta":
			if mp4MetaHasMusicTags(box.payload) {
				hasTags = true
				return false
			}
			return true
		default:
			hasTags = true
			return false
		}
	})
	return hasTags || !ok
}

func mp4MetaHasMusicTags(metaPayload []byte) bool {
	inner, ok := mp4MetaInner(metaPayload)
	if !ok {
		return true
	}
	hasTags := false
	walked := walkMP4Boxes(inner, func(box mp4Box) bool {
		switch box.typ {
		case "hdlr", "free", "skip":
			return true
		case "ilst":
			okIlst := walkMP4Boxes(box.payload, func(atom mp4Box) bool {
				// FFmpeg writes ©too (encoder) even on untagged M4A files; any other
				// iTunes metadata atom may affect EmbeddedMusic so fall back to ffprobe.
				if atom.typ != "\xa9too" {
					hasTags = true
					return false
				}
				return true
			})
			if !okIlst {
				hasTags = true
				return false
			}
			return true
		default:
			hasTags = true
			return false
		}
	})
	return hasTags || !walked
}

func mp4ContainsBoxRecursive(data []byte, target string) bool {
	found := false
	walkMP4Boxes(data, func(box mp4Box) bool {
		if box.typ == target {
			found = true
			return false
		}
		switch box.typ {
		case "meta":
			if inner, ok := mp4MetaInner(box.payload); ok && mp4ContainsBoxRecursive(inner, target) {
				found = true
				return false
			}
		case "ilst":
			if mp4ContainsBoxRecursive(box.payload, target) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func parseMP4MVHD(b []byte) (timescale uint32, duration uint64, ok bool) {
	if len(b) < 24 {
		return 0, 0, false
	}
	version := b[0]
	if version == 0 {
		if len(b) < 20 {
			return 0, 0, false
		}
		timescale = binary.BigEndian.Uint32(b[12:16])
		duration = uint64(binary.BigEndian.Uint32(b[16:20]))
		return timescale, duration, timescale > 0
	}
	if version == 1 {
		if len(b) < 32 {
			return 0, 0, false
		}
		timescale = binary.BigEndian.Uint32(b[20:24])
		duration = binary.BigEndian.Uint64(b[24:32])
		return timescale, duration, timescale > 0
	}
	return 0, 0, false
}

func parseMP4Trak(trak []byte, index int) (Stream, uint16, bool) {
	var (
		hasTKHD       bool
		trackEnabled  bool
		altGroup      uint16
		tkhdWidth     int
		tkhdHeight    int
		hasMDIA       bool
		mdhdTimescale uint32
		mdhdDuration  uint64
		language      string
		handlerType   string
		stblPayload   []byte
	)

	ok := walkMP4Boxes(trak, func(box mp4Box) bool {
		switch box.typ {
		case "tkhd":
			enabled, ag, w, h, rotated, ok := parseMP4TKHD(box.payload)
			if !ok || rotated {
				return false
			}
			hasTKHD, trackEnabled, altGroup, tkhdWidth, tkhdHeight = true, enabled, ag, w, h
		case "edts":
			if !validateMP4Edts(box.payload) {
				return false
			}
		case "tref":
			// Chapter reference tracks or timed metadata references -> fall back.
			return false
		case "mdia":
			hasMDIA = true
			return walkMP4Boxes(box.payload, func(mb mp4Box) bool {
				switch mb.typ {
				case "mdhd":
					ts, dur, lang, ok := parseMP4MDHD(mb.payload)
					if !ok {
						return false
					}
					mdhdTimescale, mdhdDuration, language = ts, dur, lang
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
	if !ok || !hasTKHD || !hasMDIA || len(stblPayload) == 0 || mdhdTimescale == 0 {
		return Stream{}, 0, false
	}

	var codecType string
	switch handlerType {
	case "vide":
		codecType = "video"
	case "soun":
		codecType = "audio"
	case "sbtl", "text":
		codecType = "subtitle"
	default:
		// Timecode / metadata / hint tracks -> fall back to ffprobe.
		return Stream{}, 0, false
	}

	var stsdPayload, sttsPayload, stszPayload []byte
	var hasSTZ2 bool
	ok = walkMP4Boxes(stblPayload, func(box mp4Box) bool {
		switch box.typ {
		case "stsd":
			stsdPayload = box.payload
		case "stts":
			sttsPayload = box.payload
		case "stsz":
			stszPayload = box.payload
		case "stz2":
			hasSTZ2 = true
			return false
		}
		return true
	})
	if !ok || hasSTZ2 || len(stsdPayload) < 16 {
		return Stream{}, 0, false
	}

	stream := Stream{
		Index:            index,
		CodecType:        codecType,
		Language:         language,
		TimeBase:         fmt.Sprintf("1/%d", mdhdTimescale),
		AverageFrameRate: "0/0",
		RealFrameRate:    "0/0",
		IsDefault:        trackEnabled,
	}

	if !parseMP4STSD(stsdPayload, codecType, &stream) {
		return Stream{}, 0, false
	}

	// Compute track bitrate from stsz payload bytes and mdhd duration.
	totalBytes, sampleCount, stszOK := parseMP4STSZ(stszPayload)
	if !stszOK {
		return Stream{}, 0, false
	}
	if totalBytes > 0 && mdhdDuration > 0 && stream.Bitrate == 0 {
		// bits * timescale / duration
		num := new(big.Int).Mul(big.NewInt(totalBytes*8), big.NewInt(int64(mdhdTimescale)))
		stream.Bitrate = new(big.Int).Quo(num, new(big.Int).SetUint64(mdhdDuration)).Int64()
	}

	if codecType == "video" {
		if stream.Width == 0 {
			stream.Width = tkhdWidth
		}
		if stream.Height == 0 {
			stream.Height = tkhdHeight
		}
		if stream.Width <= 0 || stream.Height <= 0 {
			return Stream{}, 0, false
		}
		avgFPS, realFPS, ok := parseMP4VideoFrameRate(sttsPayload, mdhdTimescale, mdhdDuration, sampleCount)
		if !ok {
			return Stream{}, 0, false
		}
		stream.AverageFrameRate = avgFPS
		stream.RealFrameRate = realFPS
	}

	if codecType == "subtitle" {
		stream.IsTextSubtitleStream = isTextSubtitle(stream.Codec)
	}

	return stream, altGroup, true
}

func parseMP4TKHD(b []byte) (enabled bool, altGroup uint16, width, height int, rotated bool, ok bool) {
	if len(b) < 84 {
		return false, 0, 0, 0, false, false
	}
	version := b[0]
	flags := uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	enabled = (flags & 0x01) != 0
	var base int
	switch version {
	case 0:
		if len(b) < 84 {
			return false, 0, 0, 0, false, false
		}
		base = 32
	case 1:
		if len(b) < 96 {
			return false, 0, 0, 0, false, false
		}
		base = 44
	default:
		return false, 0, 0, 0, false, false
	}
	altGroup = binary.BigEndian.Uint16(b[base+2 : base+4])
	// 3x3 transformation matrix starts at base+8 (9 int32 values).
	// Identity (or pure scale) has b=0, c=0, a>0, d>0.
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
	return enabled, altGroup, width, height, rotated, true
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
			// Complex multi-entry edit lists may change effective start_time/duration.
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

func parseMP4MDHD(b []byte) (timescale uint32, duration uint64, lang string, ok bool) {
	if len(b) < 24 {
		return 0, 0, "", false
	}
	version := b[0]
	var langCode uint16
	switch version {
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
	c1 := byte(((langCode >> 10) & 0x1f) + 0x60)
	c2 := byte(((langCode >> 5) & 0x1f) + 0x60)
	c3 := byte((langCode & 0x1f) + 0x60)
	if c1 >= 'a' && c1 <= 'z' && c2 >= 'a' && c2 <= 'z' && c3 >= 'a' && c3 <= 'z' {
		lang = string([]byte{c1, c2, c3})
	}
	return timescale, duration, lang, true
}

func parseMP4STSD(b []byte, codecType string, stream *Stream) bool {
	if len(b) < 16 {
		return false
	}
	entryCount := binary.BigEndian.Uint32(b[4:8])
	if entryCount != 1 {
		return false
	}
	entrySize := int(binary.BigEndian.Uint32(b[8:12]))
	fourCC := string(b[12:16])
	if entrySize < 8 || 8+entrySize > len(b) {
		return false
	}
	entry := b[16 : 8+entrySize]
	stream.CodecTagString = fourCC
	stream.CodecTag = fourCCToHexLE(fourCC)

	switch codecType {
	case "video":
		// Reject Dolby Vision / encrypted sample entries immediately.
		switch fourCC {
		case "dvh1", "dvhe", "dva1", "dvav", "dav1", "encv":
			return false
		}
		if len(entry) < 78 {
			return false
		}
		stream.Width = int(binary.BigEndian.Uint16(entry[24:26]))
		stream.Height = int(binary.BigEndian.Uint16(entry[26:28]))
		children := entry[78:]
		var cfg nativeVideoConfig
		var hasCfg bool
		var colrRange, colrPrimaries, colrTransfer, colrSpace string
		ok := walkMP4Boxes(children, func(child mp4Box) bool {
			switch child.typ {
			case "dvcC", "dvvC", "dvwC", "mdcv", "clli", "sinf":
				// Dolby Vision, HDR10 mastering, or encryption -> ffprobe.
				return false
			case "fiel":
				// fiel: fields=1 means progressive; fields=2 means interlaced -> ffprobe.
				if len(child.payload) < 1 || child.payload[0] != 1 {
					return false
				}
			case "colr":
				if len(child.payload) >= 10 && string(child.payload[0:4]) == "nclx" {
					prim := uint32(binary.BigEndian.Uint16(child.payload[4:6]))
					trc := uint32(binary.BigEndian.Uint16(child.payload[6:8]))
					mat := uint32(binary.BigEndian.Uint16(child.payload[8:10]))
					if isHDRTransfer(trc) {
						return false
					}
					colrPrimaries = isoColorPrimaries(prim)
					colrTransfer = isoColorTransfer(trc)
					colrSpace = isoColorSpace(mat)
					if isBT2020OrHDRColor(colrPrimaries, colrTransfer, colrSpace) {
						return false
					}
					if len(child.payload) >= 11 {
						if (child.payload[10] & 0x80) != 0 {
							colrRange = "pc"
						} else {
							colrRange = "tv"
						}
					}
				}
			case "avcC":
				if fourCC != "avc1" && fourCC != "avc3" {
					return false
				}
				c, ok := parseAVCC(child.payload)
				if !ok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "h264"
				stream.IsAVC = true
				stream.IsAVCKnown = true
			case "hvcC":
				if fourCC != "hvc1" && fourCC != "hev1" {
					return false
				}
				c, ok := parseHVCC(child.payload)
				if !ok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "hevc"
			case "av1C":
				if fourCC != "av01" {
					return false
				}
				c, ok := parseAV1C(child.payload)
				if !ok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "av1"
			case "vpcC":
				if fourCC != "vp09" {
					return false
				}
				c, ok := parseVPCC(child.payload)
				if !ok {
					return false
				}
				cfg, hasCfg = c, true
				stream.Codec = "vp9"
			}
			return true
		})
		if !ok || !hasCfg {
			return false
		}
		stream.Profile = cfg.profile
		stream.Level = cfg.level
		stream.BitDepth = cfg.bitDepth
		stream.PixelFormat = cfg.pixelFormat
		stream.RefFrames = cfg.refFrames
		stream.FieldOrder = cfg.fieldOrder
		stream.InterlaceKnown = cfg.interlaceKnown
		if cfg.colorRange != "" {
			stream.ColorRange = cfg.colorRange
		} else if colrRange != "" {
			stream.ColorRange = colrRange
		}
		if cfg.colorPrimaries != "" {
			stream.ColorPrimaries = cfg.colorPrimaries
		} else if colrPrimaries != "" {
			stream.ColorPrimaries = colrPrimaries
		}
		if cfg.colorTransfer != "" {
			stream.ColorTransfer = cfg.colorTransfer
		} else if colrTransfer != "" {
			stream.ColorTransfer = colrTransfer
		}
		if cfg.colorSpace != "" {
			stream.ColorSpace = cfg.colorSpace
		} else if colrSpace != "" {
			stream.ColorSpace = colrSpace
		}
		return true

	case "audio":
		if fourCC == "enca" {
			return false
		}
		if len(entry) < 28 {
			return false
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
				return false
			}
			childOff = 64
		default:
			return false
		}
		if childOff > len(entry) {
			return false
		}
		children := entry[childOff:]
		var layout string
		switch fourCC {
		case "mp4a":
			var parsed bool
			ok := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "esds" {
					codec, prof, sr, ch, ok := parseMP4ESDS(child.payload)
					if !ok {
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
			if !ok || !parsed {
				return false
			}
		case "ac-3":
			var parsed bool
			ok := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dac3" {
					sr, ch, lay, br, ok := parseAC3DAC3(child.payload)
					if !ok {
						return false
					}
					stream.Codec = "ac3"
					sampleRate = sr
					channels = ch
					layout = lay
					stream.Bitrate = br
					parsed = true
				}
				return true
			})
			if !ok || !parsed {
				return false
			}
		case "ec-3":
			var parsed bool
			ok := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dec3" {
					sr, ch, lay, br, ok := parseEAC3DEC3(child.payload)
					if !ok {
						return false
					}
					stream.Codec = "eac3"
					sampleRate = sr
					channels = ch
					layout = lay
					stream.Bitrate = br
					parsed = true
				}
				return true
			})
			if !ok || !parsed {
				return false
			}
		case "fLaC":
			var parsed bool
			ok := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dfLa" {
					sr, ch, bd, lay, ok := parseFLACStreamInfo(child.payload, true)
					if !ok {
						return false
					}
					stream.Codec = "flac"
					sampleRate = sr
					channels = ch
					stream.BitDepth = bd
					layout = lay
					parsed = true
				}
				return true
			})
			if !ok || !parsed {
				return false
			}
		case "alac":
			var parsed bool
			ok := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "alac" {
					sr, ch, bd, lay, ok := parseALACConfig(child.payload, true)
					if !ok {
						return false
					}
					stream.Codec = "alac"
					sampleRate = sr
					channels = ch
					stream.BitDepth = bd
					layout = lay
					parsed = true
				}
				return true
			})
			if !ok || !parsed {
				return false
			}
		case "Opus":
			stream.Codec = "opus"
			sampleRate = 48000
			ok := walkMP4Boxes(children, func(child mp4Box) bool {
				if child.typ == "sinf" {
					return false
				}
				if child.typ == "dOps" {
					if len(child.payload) < 10 || child.payload[0] != 0 || child.payload[9] > 1 {
						return false
					}
					channels = int(child.payload[1])
				}
				return true
			})
			if !ok {
				return false
			}
			layout = oggVorbisChannelLayout(channels)
		default:
			return false
		}
		if sampleRate <= 0 || channels <= 0 {
			return false
		}
		stream.SampleRate = sampleRate
		stream.Channels = channels
		if layout == "" {
			layout = defaultChannelLayout(channels)
		}
		stream.ChannelLayout = layout
		return stream.ChannelLayout != ""

	case "subtitle":
		if fourCC == "tx3g" {
			stream.Codec = "mov_text"
			return true
		}
		return false
	}
	return false
}

func parseMP4ESDS(payload []byte) (codec, profile string, sampleRate, channels int, ok bool) {
	// FullBox: 4 bytes version + flags.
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

	// ES_DescrTag = 0x03
	if pos >= len(b) || b[pos] != 0x03 {
		return "", "", 0, 0, false
	}
	pos++
	if _, ok := readLen(); !ok {
		return "", "", 0, 0, false
	}
	if pos+3 > len(b) {
		return "", "", 0, 0, false
	}
	flags := b[pos+2]
	pos += 3
	if (flags & 0x80) != 0 { // streamDependenceFlag
		pos += 2
	}
	if (flags & 0x40) != 0 { // URL_Flag
		if pos >= len(b) {
			return "", "", 0, 0, false
		}
		pos += 1 + int(b[pos])
	}
	if (flags & 0x20) != 0 { // OCRstreamFlag
		pos += 2
	}

	// DecoderConfigDescrTag = 0x04
	if pos >= len(b) || b[pos] != 0x04 {
		return "", "", 0, 0, false
	}
	pos++
	if _, ok := readLen(); !ok {
		return "", "", 0, 0, false
	}
	if pos+13 > len(b) {
		return "", "", 0, 0, false
	}
	objectType := b[pos]
	pos += 13

	switch objectType {
	case 0x40: // MPEG-4 Audio (AAC)
		if pos >= len(b) || b[pos] != 0x05 { // DecSpecificInfoTag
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
	case 0x69, 0x6B: // MPEG-2 / MPEG-1 Audio (MP3)
		return "mp3", "", 0, 0, true
	default:
		return "", "", 0, 0, false
	}
}

func parseMP4STSZ(b []byte) (totalBytes int64, sampleCount uint32, ok bool) {
	if len(b) < 12 {
		return 0, 0, false
	}
	sampleSize := binary.BigEndian.Uint32(b[4:8])
	sampleCount = binary.BigEndian.Uint32(b[8:12])
	if sampleSize != 0 {
		return int64(sampleSize) * int64(sampleCount), sampleCount, true
	}
	if uint64(len(b)) < 12+uint64(sampleCount)*4 {
		return 0, 0, false
	}
	var sum int64
	off := 12
	for i := uint32(0); i < sampleCount; i++ {
		sum += int64(binary.BigEndian.Uint32(b[off : off+4]))
		off += 4
	}
	return sum, sampleCount, true
}

func parseMP4VideoFrameRate(stts []byte, timescale uint32, mdhdDuration uint64, sampleCount uint32) (avgFPS, realFPS string, ok bool) {
	if len(stts) < 8 || timescale == 0 {
		return "", "", false
	}
	entryCount := binary.BigEndian.Uint32(stts[4:8])
	if entryCount == 0 || uint64(len(stts)) < 8+uint64(entryCount)*8 {
		return "", "", false
	}
	var totalSamples, totalDelta uint64
	var firstDelta uint32
	off := 8
	for i := uint32(0); i < entryCount; i++ {
		cnt := binary.BigEndian.Uint32(stts[off : off+4])
		delta := binary.BigEndian.Uint32(stts[off+4 : off+8])
		off += 8
		if cnt == 0 {
			continue
		}
		if firstDelta == 0 && delta > 0 {
			firstDelta = delta
		}
		totalSamples += uint64(cnt)
		totalDelta += uint64(cnt) * uint64(delta)
	}
	if totalSamples == 0 || totalDelta == 0 {
		return "", "", false
	}
	if entryCount == 1 && firstDelta > 0 {
		fps := formatReducedRatio(int64(timescale), int64(firstDelta))
		return fps, fps, true
	}
	// If sampleCount matches and duration is well-formed, compute avg_frame_rate
	// and fall back if VFR makes r_frame_rate ambiguous.
	if totalSamples > 0 && mdhdDuration > 0 && entryCount <= 2 && firstDelta > 0 {
		avg := formatReducedRatio(int64(totalSamples)*int64(timescale), int64(totalDelta))
		real := formatReducedRatio(int64(timescale), int64(firstDelta))
		return avg, real, true
	}
	return "", "", false
}
