package probe

import (
	"encoding/binary"
	"io"
	"math"
)

const (
	ebmlIDHeader              = 0x1A45DFA3
	ebmlIDDocType             = 0x4282
	ebmlIDSegment             = 0x18538067
	ebmlIDSeekHead            = 0x114D9B74
	ebmlIDSeek                = 0x4DBB
	ebmlIDSeekID              = 0x53AB
	ebmlIDSeekPosition        = 0x53AC
	ebmlIDInfo                = 0x1549A966
	ebmlIDTimestampScale      = 0x2AD7B1
	ebmlIDDuration            = 0x4489
	ebmlIDTracks              = 0x1654AE6B
	ebmlIDTrackEntry          = 0xAE
	ebmlIDTrackNumber         = 0xD7
	ebmlIDTrackType           = 0x83
	ebmlIDFlagDefault         = 0x88
	ebmlIDFlagForced          = 0x55AA
	ebmlIDName                = 0x536E
	ebmlIDLanguage            = 0x22B59C
	ebmlIDLanguageBCP47       = 0x22B59D
	ebmlIDCodecID             = 0x86
	ebmlIDCodecPrivate        = 0x63A2
	ebmlIDBlockAddMapping     = 0x41E4
	ebmlIDBlockAddIDType      = 0x41E7
	ebmlIDBlockAddIDExtraData = 0x41ED
	ebmlIDContentEncodings    = 0x6D80
	ebmlIDVideo               = 0xE0
	ebmlIDFlagInterlaced      = 0x9A
	ebmlIDPixelWidth          = 0xB0
	ebmlIDPixelHeight         = 0xBA
	ebmlIDStereoMode          = 0x53B8
	ebmlIDColour              = 0x55B0
	ebmlIDMatrixCoeffs        = 0x55B1
	ebmlIDBitsPerChannel      = 0x55B2
	ebmlIDTransferChars       = 0x55BA
	ebmlIDPrimaries           = 0x55BB
	ebmlIDMaxCLL              = 0x55BC
	ebmlIDMaxFALL             = 0x55BD
	ebmlIDMasteringMetadata   = 0x55D0

	mkvBlockAddTypeDVCC      = 0x64766343 // "dvcC"
	mkvBlockAddTypeDVVC      = 0x64767643 // "dvvC"
	mkvBlockAddTypeDVWC      = 0x64767743 // "dvwC"
	ebmlIDAudio              = 0xE1
	ebmlIDSamplingFreq       = 0xB5
	ebmlIDOutputSamplingFreq = 0x78B5
	ebmlIDChannels           = 0x9F
	ebmlIDCluster            = 0x1F43B675
	ebmlIDClusterTimestamp   = 0xE7
	ebmlIDSimpleBlock        = 0xA3
	ebmlIDBlockGroup         = 0xA0
	ebmlIDBlock              = 0xA1
	ebmlIDChapters           = 0x1043A770
	ebmlIDAttachments        = 0x1941A469
)

func probeMKV(r io.ReaderAt, fileSize int64) (AssetFacts, bool) {
	const initialWindow = 64 * 1024
	readLen := min(fileSize, int64(initialWindow))
	buf := make([]byte, readLen)
	if !readFullAt(r, buf, 0) {
		return AssetFacts{}, false
	}

	pos := 0
	id, size, hdrLen, unknown, ok := readEBMLHeader(buf, pos)
	if !ok || id != ebmlIDHeader || unknown || size < 0 || int64(pos+hdrLen)+size > int64(len(buf)) {
		return AssetFacts{}, false
	}
	container, ok := parseMKVDocType(buf[pos+hdrLen : pos+hdrLen+int(size)])
	if !ok {
		return AssetFacts{}, false
	}
	pos += hdrLen + int(size)

	segID, _, segHdrLen, _, ok := readEBMLHeader(buf, pos)
	if !ok || segID != ebmlIDSegment {
		return AssetFacts{}, false
	}
	segDataOffset := int64(pos + segHdrLen)

	var (
		infoPayload        []byte
		tracksPayload      []byte
		hasChapters        bool
		seekInfoPos        int64 = -1
		seekTracksPos      int64 = -1
		firstClusterOffset int64 = -1
		firstClusterEnd    int64 = -1
	)

	curOffset := segDataOffset
	for curOffset < fileSize {
		elID, elSize, elHdrLen, elUnknown, ok := readEBMLHeaderAt(r, fileSize, buf, curOffset)
		if !ok {
			return AssetFacts{}, false
		}
		if elID == ebmlIDCluster {
			firstClusterOffset = curOffset + int64(elHdrLen)
			if !elUnknown && elSize > 0 && firstClusterOffset+elSize <= fileSize {
				firstClusterEnd = firstClusterOffset + elSize
			} else {
				firstClusterEnd = fileSize
			}
			break
		}
		if elUnknown || elSize < 0 || curOffset+int64(elHdrLen)+elSize > fileSize {
			return AssetFacts{}, false
		}
		payloadOffset := curOffset + int64(elHdrLen)
		switch elID {
		case ebmlIDChapters:
			return AssetFacts{}, false
		case ebmlIDAttachments:
			// Ignore embedded cover-art / font attachments cleanly.
		case ebmlIDSeekHead:
			if elSize > maxEBMLBlockBytes {
				return AssetFacts{}, false
			}
			sh, ok := readWindowOrReader(r, buf, payloadOffset, elSize)
			if !ok || !parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &hasChapters) {
				return AssetFacts{}, false
			}
			if hasChapters {
				return AssetFacts{}, false
			}
		case ebmlIDInfo:
			if elSize > maxEBMLBlockBytes {
				return AssetFacts{}, false
			}
			p, ok := readWindowOrReader(r, buf, payloadOffset, elSize)
			if !ok {
				return AssetFacts{}, false
			}
			infoPayload = p
		case ebmlIDTracks:
			if elSize > maxEBMLBlockBytes {
				return AssetFacts{}, false
			}
			p, ok := readWindowOrReader(r, buf, payloadOffset, elSize)
			if !ok {
				return AssetFacts{}, false
			}
			tracksPayload = p
		}
		curOffset = payloadOffset + elSize
	}

	if infoPayload == nil && seekInfoPos >= 0 {
		p, ok := readEBMLElementPayloadAt(r, fileSize, segDataOffset+seekInfoPos, ebmlIDInfo)
		if !ok {
			return AssetFacts{}, false
		}
		infoPayload = p
	}
	if tracksPayload == nil && seekTracksPos >= 0 {
		p, ok := readEBMLElementPayloadAt(r, fileSize, segDataOffset+seekTracksPos, ebmlIDTracks)
		if !ok {
			return AssetFacts{}, false
		}
		tracksPayload = p
	}
	if infoPayload == nil || tracksPayload == nil {
		return AssetFacts{}, false
	}

	durationMS, ok := parseMKVInfo(infoPayload)
	if !ok || durationMS <= 0 {
		return AssetFacts{}, false
	}

	streams, frameTracks, ok := parseMKVTracks(tracksPayload)
	if !ok || len(streams) == 0 {
		return AssetFacts{}, false
	}

	if len(frameTracks) > 0 {
		if firstClusterOffset < 0 {
			return AssetFacts{}, false
		}
		firstFrames, ok := extractMKVFirstFrames(r, buf, firstClusterOffset, firstClusterEnd, frameTracks)
		if !ok {
			return AssetFacts{}, false
		}
		for trackNum, streamIdx := range frameTracks {
			frame := firstFrames[trackNum]
			if len(frame) == 0 {
				return AssetFacts{}, false
			}
			st := &streams[streamIdx]
			switch st.Codec {
			case "ac3":
				sr, ch, lay, ok := parseAC3FrameHeader(frame)
				if !ok {
					return AssetFacts{}, false
				}
				st.SampleRate, st.Channels, st.ChannelLayout = sr, ch, lay
			case "eac3":
				sr, ch, lay, ok := parseEAC3FrameHeader(frame)
				if !ok {
					return AssetFacts{}, false
				}
				st.SampleRate, st.Channels, st.ChannelLayout = sr, ch, lay
			case "dts":
				prof, sr, ch, lay, ok := parseDTSFrameHeader(frame)
				if !ok {
					return AssetFacts{}, false
				}
				st.Profile, st.SampleRate, st.Channels, st.ChannelLayout = prof, sr, ch, lay
			case "mp3":
				sr, ch, lay, ok := parseMP3FrameHeader(frame)
				if !ok {
					return AssetFacts{}, false
				}
				st.SampleRate, st.Channels, st.ChannelLayout = sr, ch, lay
			default:
				return AssetFacts{}, false
			}
		}
	}

	return AssetFacts{
		Container:   container,
		DurationMS:  durationMS,
		BitrateBPS:  formatBitrateBPS(fileSize, durationMS),
		ProbeSource: SourceNative,
		Streams:     streams,
		Chapters:    []ChapterFacts{},
	}, true
}

func parseMKVDocType(data []byte) (string, bool) {
	docType := ""
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id == ebmlIDDocType {
			docType = string(payload)
		}
		return true
	})
	if !ok {
		return "", false
	}
	switch docType {
	case "matroska":
		return "mkv", true
	case "webm":
		return "webm", true
	default:
		return "", false
	}
}

func parseMKVSeekHead(data []byte, infoPos, tracksPos *int64, hasChapters *bool) bool {
	return walkEBML(data, func(id uint32, payload []byte) bool {
		if id != ebmlIDSeek {
			return true
		}
		var targetID uint32
		var targetPos int64 = -1
		ok := walkEBML(payload, func(cid uint32, cp []byte) bool {
			switch cid {
			case ebmlIDSeekID:
				if len(cp) >= 1 && len(cp) <= 4 {
					var v uint32
					for _, b := range cp {
						v = (v << 8) | uint32(b)
					}
					targetID = v
				}
			case ebmlIDSeekPosition:
				if v, ok := ebmlUint(cp); ok && v <= math.MaxInt64 {
					targetPos = int64(v)
				}
			}
			return true
		})
		if !ok {
			return false
		}
		switch targetID {
		case ebmlIDInfo:
			if *infoPos < 0 && targetPos >= 0 {
				*infoPos = targetPos
			}
		case ebmlIDTracks:
			if *tracksPos < 0 && targetPos >= 0 {
				*tracksPos = targetPos
			}
		case ebmlIDChapters:
			*hasChapters = true
		}
		return true
	})
}

func parseMKVInfo(data []byte) (durationMS int64, ok bool) {
	timestampScale := uint64(1_000_000)
	var duration float64
	var hasDuration bool
	parsed := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case ebmlIDTimestampScale:
			v, ok := ebmlUint(payload)
			if !ok || v == 0 {
				return false
			}
			timestampScale = v
		case ebmlIDDuration:
			v, ok := ebmlFloat(payload)
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
				return false
			}
			duration = v
			hasDuration = true
		}
		return true
	})
	if !parsed || !hasDuration {
		return 0, false
	}
	durationNs := duration * float64(timestampScale)
	if durationNs <= 0 || durationNs > float64(math.MaxInt64/2) {
		return 0, false
	}
	durationMS = int64(math.Round(durationNs / 1_000_000.0))
	return durationMS, durationMS > 0
}

func parseMKVTracks(data []byte) ([]StreamFacts, map[uint64]int, bool) {
	var streams []StreamFacts
	var frameTracks map[uint64]int
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != ebmlIDTrackEntry {
			return true
		}
		st, trackNum, needFrame, skipped, ok := parseMKVTrackEntry(payload, len(streams))
		if !ok {
			return false
		}
		if skipped {
			return true
		}
		if needFrame {
			if trackNum == 0 {
				return false
			}
			if frameTracks == nil {
				frameTracks = make(map[uint64]int)
			}
			frameTracks[trackNum] = len(streams)
		}
		streams = append(streams, st)
		return true
	})
	if !ok || len(streams) == 0 {
		return nil, nil, false
	}
	return streams, frameTracks, true
}

func parseMKVBlockAddMapping(data []byte) (dvProfile int, ok bool) {
	var (
		blockAddType uint64
		extraData    []byte
	)
	walkOK := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case ebmlIDBlockAddIDType:
			v, vok := ebmlUint(payload)
			if !vok {
				return false
			}
			blockAddType = v
		case ebmlIDBlockAddIDExtraData:
			extraData = payload
		}
		return true
	})
	if !walkOK {
		return 0, false
	}
	switch blockAddType {
	case mkvBlockAddTypeDVCC, mkvBlockAddTypeDVVC, mkvBlockAddTypeDVWC:
		prof, dvOK := parseDolbyVisionConfig(extraData)
		if !dvOK {
			return 0, false
		}
		return prof, true
	}
	return 0, true
}

func parseMKVTrackEntry(data []byte, index int) (stream StreamFacts, trackNumber uint64, needFrame bool, skipped bool, ok bool) {
	var (
		trackType     uint64
		flagDefault   = true
		flagForced    bool
		name          string
		language      string
		languageBCP47 string
		codecID       string
		codecPrivate  []byte
		videoPayload  []byte
		audioPayload  []byte
		dvProfile     int
	)

	walkOK := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case ebmlIDContentEncodings:
			return false
		case ebmlIDBlockAddMapping:
			prof, mok := parseMKVBlockAddMapping(payload)
			if !mok {
				return false
			}
			if prof > 0 {
				dvProfile = prof
			}
		case ebmlIDTrackNumber:
			v, vok := ebmlUint(payload)
			if !vok {
				return false
			}
			trackNumber = v
		case ebmlIDTrackType:
			v, vok := ebmlUint(payload)
			if !vok {
				return false
			}
			trackType = v
		case ebmlIDFlagDefault:
			v, vok := ebmlUint(payload)
			if !vok {
				return false
			}
			flagDefault = v != 0
		case ebmlIDFlagForced:
			v, vok := ebmlUint(payload)
			if !vok {
				return false
			}
			flagForced = v != 0
		case ebmlIDName:
			name = string(payload)
		case ebmlIDLanguage:
			language = string(payload)
		case ebmlIDLanguageBCP47:
			languageBCP47 = string(payload)
		case ebmlIDCodecID:
			codecID = string(payload)
		case ebmlIDCodecPrivate:
			codecPrivate = payload
		case ebmlIDVideo:
			videoPayload = payload
		case ebmlIDAudio:
			audioPayload = payload
		}
		return true
	})
	if !walkOK || codecID == "" {
		return StreamFacts{}, 0, false, false, false
	}

	lang := normalizeLanguageTag(language)
	if languageBCP47 != "" {
		lang = normalizeLanguageTag(languageBCP47)
	}

	stream = StreamFacts{
		Index:     index,
		Language:  lang,
		Title:     name,
		IsDefault: flagDefault,
		IsForced:  flagForced,
	}

	switch trackType {
	case 1:
		// Embedded still-image cover-art video tracks (MJPEG / PNG).
		if codecID == "V_MJPEG" || codecID == "V_PNG" {
			return StreamFacts{}, trackNumber, false, true, true
		}
		stream.Kind = KindVideo
		var pixelW, pixelH int
		var mkvTransfer, mkvSpace string
		var mkvBitDepth int
		if len(videoPayload) > 0 {
			vok := walkEBML(videoPayload, func(vid uint32, vp []byte) bool {
				switch vid {
				case ebmlIDFlagInterlaced:
					if v, vok := ebmlUint(vp); vok {
						switch v {
						case 1:
							stream.Interlaced = true
						case 2:
							stream.Interlaced = false
						}
					}
				case ebmlIDStereoMode:
					if v, vok := ebmlUint(vp); vok && v > 0 {
						return false
					}
				case ebmlIDPixelWidth:
					if v, vok := ebmlUint(vp); vok {
						pixelW = int(v)
					}
				case ebmlIDPixelHeight:
					if v, vok := ebmlUint(vp); vok {
						pixelH = int(v)
					}
				case ebmlIDColour:
					return walkEBML(vp, func(cid uint32, cp []byte) bool {
						switch cid {
						case ebmlIDMaxCLL, ebmlIDMaxFALL, ebmlIDMasteringMetadata:
							// Static HDR10 metadata elements; ignore cleanly.
							return true
						case ebmlIDBitsPerChannel:
							if v, vok := ebmlUint(cp); vok && v > 0 && v <= 16 {
								mkvBitDepth = int(v)
							}
						case ebmlIDTransferChars:
							if v, vok := ebmlUint(cp); vok {
								mkvTransfer = isoColorTransfer(uint32(v))
							}
						case ebmlIDPrimaries:
							// Parsed without bailing on BT.2020.
							return true
						case ebmlIDMatrixCoeffs:
							if v, vok := ebmlUint(cp); vok {
								mkvSpace = isoColorSpace(uint32(v))
							}
						}
						return true
					})
				}
				return true
			})
			if !vok {
				return StreamFacts{}, 0, false, false, false
			}
		}

		var cfg parsedVideoConfig
		var cfgOK bool
		switch codecID {
		case "V_MPEG4/ISO/AVC":
			stream.Codec = "h264"
			cfg, cfgOK = parseAVCC(codecPrivate)
		case "V_MPEGH/ISO/HEVC":
			stream.Codec = "hevc"
			cfg, cfgOK = parseHVCC(codecPrivate)
		case "V_AV1":
			stream.Codec = "av1"
			cfg, cfgOK = parseAV1C(codecPrivate)
		case "V_VP9":
			stream.Codec = "vp9"
			cfg, cfgOK = parseMKVVP9CodecPrivate(codecPrivate, mkvBitDepth)
		default:
			return StreamFacts{}, 0, false, false, false
		}
		if !cfgOK {
			return StreamFacts{}, 0, false, false, false
		}
		if pixelW > 0 {
			stream.Width = pixelW
		} else {
			stream.Width = cfg.width
		}
		if pixelH > 0 {
			stream.Height = pixelH
		} else {
			stream.Height = cfg.height
		}
		if stream.Width <= 0 || stream.Height <= 0 {
			return StreamFacts{}, 0, false, false, false
		}
		stream.Profile = cfg.profile
		if cfg.bitDepth > 0 {
			stream.BitDepth = cfg.bitDepth
		} else {
			stream.BitDepth = mkvBitDepth
		}
		stream.Chroma = cfg.chroma
		stream.DVProfile = dvProfile
		if cfg.interlaced {
			stream.Interlaced = true
		}
		if cfg.colorTransfer != "" {
			stream.ColorTransfer = cfg.colorTransfer
		} else {
			stream.ColorTransfer = mkvTransfer
		}
		if cfg.colorSpace != "" {
			stream.ColorSpace = cfg.colorSpace
		} else {
			stream.ColorSpace = mkvSpace
		}
		return stream, trackNumber, false, false, true

	case 2:
		stream.Kind = KindAudio
		var sampleRate, outSampleRate float64
		channels := 1
		if len(audioPayload) > 0 {
			aok := walkEBML(audioPayload, func(aid uint32, ap []byte) bool {
				switch aid {
				case ebmlIDSamplingFreq:
					if v, vok := ebmlFloat(ap); vok {
						sampleRate = v
					}
				case ebmlIDOutputSamplingFreq:
					if v, vok := ebmlFloat(ap); vok {
						outSampleRate = v
					}
				case ebmlIDChannels:
					if v, vok := ebmlUint(ap); vok && v > 0 {
						channels = int(v)
					}
				}
				return true
			})
			if !aok {
				return StreamFacts{}, 0, false, false, false
			}
		}
		if outSampleRate > 0 {
			sampleRate = outSampleRate
		}
		var layout string
		switch codecID {
		case "A_AAC":
			stream.Codec = "aac"
			if len(codecPrivate) < 2 {
				return StreamFacts{}, 0, false, false, false
			}
			prof, sr, ch, aok := parseAACAudioSpecificConfig(codecPrivate)
			if !aok {
				return StreamFacts{}, 0, false, false, false
			}
			stream.Profile = prof
			if sr > 0 {
				sampleRate = float64(sr)
			}
			if ch > 0 {
				channels = ch
			}
		case "A_AAC/MPEG4/LC", "A_AAC/MPEG2/LC":
			stream.Codec = "aac"
			stream.Profile = "LC"
		case "A_AAC/MPEG4/MAIN", "A_AAC/MPEG2/MAIN":
			stream.Codec = "aac"
			stream.Profile = "Main"
		case "A_AAC/MPEG4/SBR":
			stream.Codec = "aac"
			stream.Profile = "HE-AAC"
		case "A_OPUS":
			stream.Codec = "opus"
			sampleRate = 48000
			if len(codecPrivate) > 0 {
				ch, _, lay, ook := parseOpusHeadHeader(codecPrivate)
				if !ook {
					return StreamFacts{}, 0, false, false, false
				}
				channels = ch
				layout = lay
			} else {
				layout = oggVorbisChannelLayout(channels)
			}
		case "A_VORBIS":
			sr, ch, lay, vok := parseMKVVorbisCodecPrivate(codecPrivate)
			if !vok {
				return StreamFacts{}, 0, false, false, false
			}
			stream.Codec = "vorbis"
			sampleRate = float64(sr)
			channels = ch
			layout = lay
		case "A_ALAC":
			sr, ch, bd, lay, aok := parseALACConfig(codecPrivate, false)
			if !aok {
				return StreamFacts{}, 0, false, false, false
			}
			stream.Codec = "alac"
			stream.BitDepth = bd
			sampleRate = float64(sr)
			channels = ch
			layout = lay
		case "A_FLAC":
			sr, ch, bd, lay, fok := parseFLACStreamInfo(codecPrivate, false)
			if !fok {
				return StreamFacts{}, 0, false, false, false
			}
			stream.Codec = "flac"
			stream.BitDepth = bd
			sampleRate = float64(sr)
			channels = ch
			layout = lay
		case "A_AC3":
			stream.Codec = "ac3"
			return stream, trackNumber, true, false, true
		case "A_EAC3":
			stream.Codec = "eac3"
			return stream, trackNumber, true, false, true
		case "A_DTS":
			stream.Codec = "dts"
			return stream, trackNumber, true, false, true
		case "A_MPEG/L3":
			stream.Codec = "mp3"
			return stream, trackNumber, true, false, true
		default:
			return StreamFacts{}, 0, false, false, false
		}
		if sampleRate <= 0 || channels <= 0 {
			return StreamFacts{}, 0, false, false, false
		}
		stream.SampleRate = int(math.Round(sampleRate))
		stream.Channels = channels
		if layout == "" {
			layout = defaultChannelLayout(channels)
		}
		stream.ChannelLayout = layout
		return stream, trackNumber, false, false, stream.ChannelLayout != ""

	case 0x11:
		stream.Kind = KindSubtitle
		switch codecID {
		case "S_TEXT/UTF8":
			stream.Codec = "subrip"
		case "S_TEXT/ASS", "S_TEXT/SSA":
			stream.Codec = "ass"
		case "S_TEXT/WEBVTT":
			stream.Codec = "webvtt"
		case "S_HDMV/PGS":
			stream.Codec = "hdmv_pgs_subtitle"
		case "S_VOBSUB":
			stream.Codec = "dvd_subtitle"
		default:
			return StreamFacts{}, 0, false, false, false
		}
		return stream, trackNumber, false, false, true

	default:
		return StreamFacts{}, 0, false, false, false
	}
}

func extractMKVFirstFrames(r io.ReaderAt, window []byte, clusterStart, clusterEnd int64, needFrames map[uint64]int) (map[uint64][]byte, bool) {
	if clusterStart < 0 || clusterStart >= clusterEnd {
		return nil, false
	}
	readLen := min(clusterEnd-clusterStart, int64(256*1024))
	data, ok := readWindowOrReader(r, window, clusterStart, readLen)
	if !ok {
		return nil, false
	}
	frames := make(map[uint64][]byte, len(needFrames))
	recordBlock := func(block []byte) {
		trackNum, payload, ok := parseMKVBlockTrackPayload(block)
		if !ok || len(payload) == 0 {
			return
		}
		if _, want := needFrames[trackNum]; want {
			if _, already := frames[trackNum]; !already {
				frames[trackNum] = payload
			}
		}
	}
	pos := 0
	for pos < len(data) && len(frames) < len(needFrames) {
		id, size, hdrLen, unknown, ok := readEBMLHeader(data, pos)
		if !ok || unknown || size < 0 {
			break
		}
		payloadStart := pos + hdrLen
		payloadEnd := payloadStart + int(size)
		switch id {
		case ebmlIDSimpleBlock:
			if payloadStart+4 <= len(data) {
				recordBlock(data[payloadStart:min(payloadEnd, len(data))])
			}
		case ebmlIDBlockGroup:
			if payloadEnd <= len(data) {
				walkEBML(data[payloadStart:payloadEnd], func(cid uint32, cp []byte) bool {
					if cid == ebmlIDBlock {
						recordBlock(cp)
					}
					return true
				})
			}
		}
		if int64(payloadStart)+size > int64(len(data)) {
			break
		}
		pos = payloadEnd
	}
	return frames, len(frames) == len(needFrames)
}

func parseMKVBlockTrackPayload(block []byte) (trackNum uint64, payload []byte, ok bool) {
	tNum, trackLen, unknown, ok := readEBMLSize(block, 0)
	if !ok || unknown || tNum <= 0 || trackLen+3 > len(block) {
		return 0, nil, false
	}
	flags := block[trackLen+2]
	lacing := (flags >> 1) & 0x03
	switch lacing {
	case 0:
		payload = block[trackLen+3:]
	case 2:
		if trackLen+4 < len(block) {
			payload = block[trackLen+4:]
		}
	}
	return uint64(tNum), payload, true
}

func readEBMLHeader(data []byte, pos int) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	id, idLen, ok := readEBMLID(data, pos)
	if !ok {
		return 0, 0, 0, false, false
	}
	size, sizeLen, unknown, ok := readEBMLSize(data, pos+idLen)
	if !ok {
		return 0, 0, 0, false, false
	}
	return id, size, idLen + sizeLen, unknown, true
}

func readEBMLHeaderAt(r io.ReaderAt, fileSize int64, window []byte, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	if offset < 0 || offset >= fileSize {
		return 0, 0, 0, false, false
	}
	if offset+16 <= int64(len(window)) {
		return readEBMLHeader(window, int(offset))
	}
	var tmp [16]byte
	rem := min(fileSize-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return 0, 0, 0, false, false
	}
	return readEBMLHeader(tmp[:n], 0)
}

func readWindowOrReader(r io.ReaderAt, window []byte, offset, size int64) ([]byte, bool) {
	if size < 0 || size > maxEBMLBlockBytes {
		return nil, false
	}
	if offset >= 0 && offset+size <= int64(len(window)) {
		return window[offset : offset+size], true
	}
	out := make([]byte, size)
	if !readFullAt(r, out, offset) {
		return nil, false
	}
	return out, true
}

func readEBMLElementPayloadAt(r io.ReaderAt, fileSize, offset int64, expectedID uint32) ([]byte, bool) {
	if offset < 0 || offset >= fileSize {
		return nil, false
	}
	var tmp [16]byte
	rem := min(fileSize-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return nil, false
	}
	id, size, hdrLen, unknown, ok := readEBMLHeader(tmp[:n], 0)
	if !ok || id != expectedID || unknown || size < 0 || size > maxEBMLBlockBytes {
		return nil, false
	}
	if offset+int64(hdrLen)+size > fileSize {
		return nil, false
	}
	out := make([]byte, size)
	if !readFullAt(r, out, offset+int64(hdrLen)) {
		return nil, false
	}
	return out, true
}

func readEBMLID(data []byte, pos int) (id uint32, length int, ok bool) {
	if pos >= len(data) {
		return 0, 0, false
	}
	first := data[pos]
	if first == 0 {
		return 0, 0, false
	}
	mask := byte(0x80)
	length = 1
	for length <= 4 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 4 || pos+length > len(data) {
		return 0, 0, false
	}
	for i := 0; i < length; i++ {
		id = (id << 8) | uint32(data[pos+i])
	}
	return id, length, true
}

func readEBMLSize(data []byte, pos int) (size int64, length int, unknown bool, ok bool) {
	if pos >= len(data) {
		return 0, 0, false, false
	}
	first := data[pos]
	if first == 0 {
		return 0, 0, false, false
	}
	mask := byte(0x80)
	length = 1
	for length <= 8 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 8 || pos+length > len(data) {
		return 0, 0, false, false
	}
	val := uint64(first & (mask - 1))
	allOnes := uint64(mask - 1)
	for i := 1; i < length; i++ {
		val = (val << 8) | uint64(data[pos+i])
		allOnes = (allOnes << 8) | 0xff
	}
	if val == allOnes {
		return -1, length, true, true
	}
	if val > math.MaxInt64 {
		return 0, 0, false, false
	}
	return int64(val), length, false, true
}

func walkEBML(data []byte, fn func(id uint32, payload []byte) bool) bool {
	pos := 0
	for pos < len(data) {
		id, size, hdrLen, unknown, ok := readEBMLHeader(data, pos)
		if !ok || unknown || size < 0 || int64(pos+hdrLen)+size > int64(len(data)) {
			return false
		}
		payload := data[pos+hdrLen : pos+hdrLen+int(size)]
		if !fn(id, payload) {
			return false
		}
		pos += hdrLen + int(size)
	}
	return true
}

func ebmlUint(data []byte) (uint64, bool) {
	if len(data) > 8 {
		return 0, false
	}
	var v uint64
	for _, b := range data {
		v = (v << 8) | uint64(b)
	}
	return v, true
}

func ebmlFloat(data []byte) (float64, bool) {
	switch len(data) {
	case 0:
		return 0, true
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(data))), true
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(data)), true
	default:
		return 0, false
	}
}
