package media

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
)

const (
	ebmlIDHeader             = 0x1A45DFA3
	ebmlIDDocType            = 0x4282
	ebmlIDSegment            = 0x18538067
	ebmlIDSeekHead           = 0x114D9B74
	ebmlIDSeek               = 0x4DBB
	ebmlIDSeekID             = 0x53AB
	ebmlIDSeekPosition       = 0x53AC
	ebmlIDInfo               = 0x1549A966
	ebmlIDTimestampScale     = 0x2AD7B1
	ebmlIDDuration           = 0x4489
	ebmlIDTitle              = 0x7BA9
	ebmlIDTracks             = 0x1654AE6B
	ebmlIDTrackEntry         = 0xAE
	ebmlIDTrackNumber        = 0xD7
	ebmlIDTrackType          = 0x83
	ebmlIDFlagDefault        = 0x88
	ebmlIDFlagForced         = 0x55AA
	ebmlIDFlagHearingImp     = 0x55AB
	ebmlIDDefaultDuration    = 0x23E383
	ebmlIDName               = 0x536E
	ebmlIDLanguage           = 0x22B59C
	ebmlIDLanguageBCP47      = 0x22B59D
	ebmlIDCodecID            = 0x86
	ebmlIDCodecPrivate       = 0x63A2
	ebmlIDBlockAddMapping    = 0x41E4
	ebmlIDContentEncodings   = 0x6D80
	ebmlIDVideo              = 0xE0
	ebmlIDFlagInterlaced     = 0x9A
	ebmlIDPixelWidth         = 0xB0
	ebmlIDPixelHeight        = 0xBA
	ebmlIDDisplayWidth       = 0x54B0
	ebmlIDDisplayHeight      = 0x54BA
	ebmlIDStereoMode         = 0x53B8
	ebmlIDColour             = 0x55B0
	ebmlIDMatrixCoeffs       = 0x55B1
	ebmlIDColorRange         = 0x55B9
	ebmlIDTransferChars      = 0x55BA
	ebmlIDPrimaries          = 0x55BB
	ebmlIDMaxCLL             = 0x55BC
	ebmlIDMaxFALL            = 0x55BD
	ebmlIDMasteringMetadata  = 0x55D0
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
	ebmlIDTags               = 0x1254C367
	ebmlIDTag                = 0x7373
	ebmlIDSimpleTag          = 0x67C8
	ebmlIDTagName            = 0x45A3
)

func probeMKVNative(file *os.File, fileSize int64) (Info, bool) {
	// Read an initial header window from offset 0. Almost all Matroska/WebM files
	// place EBML, SeekHead, Info, and Tracks well within the first 64 KiB.
	const initialWindow = 64 * 1024
	readLen := fileSize
	if readLen > initialWindow {
		readLen = initialWindow
	}
	buf := make([]byte, readLen)
	if _, err := file.ReadAt(buf, 0); err != nil {
		return Info{}, false
	}

	pos := 0
	id, size, hdrLen, unknown, ok := readEBMLHeader(buf, pos)
	if !ok || id != ebmlIDHeader || unknown || pos+hdrLen+int(size) > len(buf) {
		return Info{}, false
	}
	if !validateMKVEBMLHeader(buf[pos+hdrLen : pos+hdrLen+int(size)]) {
		return Info{}, false
	}
	pos += hdrLen + int(size)

	// Next top-level element must be Segment.
	segID, _, segHdrLen, _, ok := readEBMLHeader(buf, pos)
	if !ok || segID != ebmlIDSegment {
		return Info{}, false
	}
	segDataOffset := int64(pos + segHdrLen)

	var (
		infoPayload        []byte
		tracksPayload      []byte
		tagsPayload        []byte
		hasChapters        bool
		hasAttach          bool
		seekInfoPos        int64 = -1
		seekTracksPos      int64 = -1
		seekTagsPos        int64 = -1
		firstClusterOffset int64 = -1
		firstClusterEnd    int64 = -1
	)

	// Scan top-level Segment children from segDataOffset until the first Cluster.
	curOffset := segDataOffset
	for curOffset < fileSize {
		elID, elSize, elHdrLen, elUnknown, ok := readEBMLHeaderAt(file, fileSize, buf, curOffset)
		if !ok {
			return Info{}, false
		}
		if elID == ebmlIDCluster {
			firstClusterOffset = curOffset + int64(elHdrLen)
			if !elUnknown && elSize > 0 && firstClusterOffset+elSize <= fileSize {
				firstClusterEnd = firstClusterOffset + elSize
			} else {
				firstClusterEnd = fileSize
			}
			// Stop before media data clusters.
			break
		}
		if elUnknown || elSize < 0 || curOffset+int64(elHdrLen)+elSize > fileSize {
			return Info{}, false
		}
		payloadOffset := curOffset + int64(elHdrLen)
		switch elID {
		case ebmlIDChapters:
			hasChapters = true
			return Info{}, false
		case ebmlIDAttachments:
			hasAttach = true
			return Info{}, false
		case ebmlIDSeekHead:
			if elSize > nativeMaxEBMLBlockBytes {
				return Info{}, false
			}
			sh, ok := readWindowOrFile(file, buf, payloadOffset, elSize)
			if !ok {
				return Info{}, false
			}
			if !parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &seekTagsPos, &hasChapters, &hasAttach) {
				return Info{}, false
			}
			if hasChapters || hasAttach {
				return Info{}, false
			}
		case ebmlIDInfo:
			if elSize > nativeMaxEBMLBlockBytes {
				return Info{}, false
			}
			p, ok := readWindowOrFile(file, buf, payloadOffset, elSize)
			if !ok {
				return Info{}, false
			}
			infoPayload = p
		case ebmlIDTracks:
			if elSize > nativeMaxEBMLBlockBytes {
				return Info{}, false
			}
			p, ok := readWindowOrFile(file, buf, payloadOffset, elSize)
			if !ok {
				return Info{}, false
			}
			tracksPayload = p
		case ebmlIDTags:
			if elSize > nativeMaxEBMLBlockBytes {
				return Info{}, false
			}
			p, ok := readWindowOrFile(file, buf, payloadOffset, elSize)
			if !ok {
				return Info{}, false
			}
			tagsPayload = p
		}
		curOffset = payloadOffset + elSize
	}

	if infoPayload == nil && seekInfoPos >= 0 {
		p, ok := readEBMLElementPayloadAt(file, fileSize, segDataOffset+seekInfoPos, ebmlIDInfo)
		if !ok {
			return Info{}, false
		}
		infoPayload = p
	}
	if tracksPayload == nil && seekTracksPos >= 0 {
		p, ok := readEBMLElementPayloadAt(file, fileSize, segDataOffset+seekTracksPos, ebmlIDTracks)
		if !ok {
			return Info{}, false
		}
		tracksPayload = p
	}
	if infoPayload == nil || tracksPayload == nil {
		return Info{}, false
	}

	timestampScale, durationTicks, hasInfoTitle, ok := parseMKVInfo(infoPayload)
	if !ok || durationTicks <= 0 {
		return Info{}, false
	}
	if 1_000_000_000%timestampScale != 0 {
		return Info{}, false
	}
	timeBase := fmt.Sprintf("1/%d", 1_000_000_000/timestampScale)

	streams, frameTracks, audioOnly, ok := parseMKVTracks(tracksPayload, timeBase)
	if !ok || len(streams) == 0 {
		return Info{}, false
	}
	if audioOnly {
		// Audio-only MKV/WebM with segment Title or music metadata Tags falls back
		// to ffprobe so EmbeddedMusic stays exact.
		if hasInfoTitle {
			return Info{}, false
		}
		if tagsPayload == nil && seekTagsPos >= 0 {
			p, ok := readEBMLElementPayloadAt(file, fileSize, segDataOffset+seekTagsPos, ebmlIDTags)
			if !ok {
				return Info{}, false
			}
			tagsPayload = p
		}
		if tagsPayload != nil && mkvTagsHasMusicMetadata(tagsPayload) {
			return Info{}, false
		}
	}

	formatStartTicks := int64(0)
	var firstFrames map[uint64][]byte
	if firstClusterOffset >= 0 {
		if startTicks, frames, ok := inspectMKVFirstCluster(file, buf, firstClusterOffset, firstClusterEnd, timestampScale, len(streams), frameTracks); ok {
			formatStartTicks = startTicks
			firstFrames = frames
		}
	}
	if len(frameTracks) > 0 {
		for trackNum, streamIdx := range frameTracks {
			frame := firstFrames[trackNum]
			if len(frame) == 0 {
				return Info{}, false
			}
			st := &streams[streamIdx]
			switch st.Codec {
			case "ac3":
				sr, ch, lay, br, ok := parseAC3FrameHeader(frame)
				if !ok {
					return Info{}, false
				}
				st.SampleRate, st.Channels, st.ChannelLayout, st.Bitrate = sr, ch, lay, br
			case "eac3":
				sr, ch, lay, br, ok := parseEAC3FrameHeader(frame)
				if !ok {
					return Info{}, false
				}
				st.SampleRate, st.Channels, st.ChannelLayout, st.Bitrate = sr, ch, lay, br
			case "dts":
				prof, sr, ch, lay, br, ok := parseDTSFrameHeader(frame)
				if !ok {
					return Info{}, false
				}
				st.Profile, st.SampleRate, st.Channels, st.ChannelLayout, st.Bitrate = prof, sr, ch, lay, br
			case "mp3":
				sr, ch, lay, br, ok := parseMP3FrameHeader(frame)
				if !ok {
					return Info{}, false
				}
				st.SampleRate, st.Channels, st.ChannelLayout, st.Bitrate = sr, ch, lay, br
			default:
				return Info{}, false
			}
		}
	}

	info := Info{
		ProbeVersion:     CurrentProbeVersion,
		Container:        "matroska,webm",
		DurationTicks:    durationTicks,
		FormatStartTicks: formatStartTicks,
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

// inspectMKVFirstCluster inspects the first Cluster's Timestamp and leading
// SimpleBlock/Block headers to recover format.start_time and (when requested)
// the first frame payload for audio codecs whose bitrate/layout live in their
// syncframe header (AC-3, E-AC-3, DTS, MP3).
func inspectMKVFirstCluster(file *os.File, window []byte, clusterStart, clusterEnd int64, timestampScale uint64, streamCount int, needFrames map[uint64]int) (int64, map[uint64][]byte, bool) {
	if clusterStart < 0 || clusterStart >= clusterEnd {
		return 0, nil, false
	}
	readLen := clusterEnd - clusterStart
	maxScan := int64(32 * 1024)
	if len(needFrames) > 0 {
		maxScan = 256 * 1024
	}
	if readLen > maxScan {
		readLen = maxScan
	}
	data, ok := readWindowOrFile(file, window, clusterStart, readLen)
	if !ok {
		return 0, nil, false
	}
	var clusterTS int64
	var hasClusterTS bool
	minPTS := int64(math.MaxInt64)
	blocksSeen := 0
	maxBlocks := streamCount * 4
	if maxBlocks < 8 {
		maxBlocks = 8
	}
	var frames map[uint64][]byte
	if len(needFrames) > 0 {
		frames = make(map[uint64][]byte, len(needFrames))
	}
	recordBlock := func(block []byte) {
		trackNum, rel, payload, ok := parseMKVBlockHeader(block)
		if !ok {
			return
		}
		pts := clusterTS + int64(rel)
		if pts < minPTS {
			minPTS = pts
		}
		blocksSeen++
		if len(needFrames) > 0 && len(payload) > 0 {
			if _, want := needFrames[trackNum]; want {
				if _, already := frames[trackNum]; !already {
					frames[trackNum] = payload
				}
			}
		}
	}
	pos := 0
	for pos < len(data) && (blocksSeen < maxBlocks || len(frames) < len(needFrames)) {
		id, size, hdrLen, unknown, ok := readEBMLHeader(data, pos)
		if !ok || unknown || size < 0 {
			break
		}
		payloadStart := pos + hdrLen
		payloadEnd := payloadStart + int(size)
		switch id {
		case ebmlIDClusterTimestamp:
			if payloadEnd > len(data) {
				break
			}
			if v, ok := ebmlUint(data[payloadStart:payloadEnd]); ok && v <= math.MaxInt64 {
				clusterTS = int64(v)
				hasClusterTS = true
			}
		case ebmlIDSimpleBlock:
			if !hasClusterTS {
				break
			}
			if payloadStart+4 <= len(data) {
				recordBlock(data[payloadStart:min(payloadEnd, len(data))])
			}
		case ebmlIDBlockGroup:
			if !hasClusterTS || payloadEnd > len(data) {
				break
			}
			walkEBML(data[payloadStart:payloadEnd], func(cid uint32, cp []byte) bool {
				if cid == ebmlIDBlock {
					recordBlock(cp)
				}
				return true
			})
		}
		if int64(payloadStart)+size > int64(len(data)) {
			break
		}
		pos = payloadEnd
	}
	if blocksSeen == 0 || minPTS == math.MaxInt64 {
		return 0, frames, false
	}
	// Convert minPTS * timestampScale nanoseconds to 100 ns ticks.
	scaleTicks := int64(timestampScale) / 100
	if int64(timestampScale)%100 == 0 {
		return minPTS * scaleTicks, frames, true
	}
	return int64(math.Round(float64(minPTS) * float64(timestampScale) / 100.0)), frames, true
}

func parseMKVBlockHeader(block []byte) (trackNum uint64, rel int16, payload []byte, ok bool) {
	// Block starts with EBML VINT track number, signed int16 big-endian relative
	// timestamp, and 1-byte flags (bits 1..2 = lacing).
	tNum, trackLen, unknown, ok := readEBMLSize(block, 0)
	if !ok || unknown || tNum <= 0 || trackLen+3 > len(block) {
		return 0, 0, nil, false
	}
	rel = int16(binary.BigEndian.Uint16(block[trackLen : trackLen+2]))
	flags := block[trackLen+2]
	lacing := (flags >> 1) & 0x03
	switch lacing {
	case 0: // no lacing
		payload = block[trackLen+3:]
	case 2: // fixed-size lacing: 1 byte numFrames-1, then equal-size frames
		if trackLen+4 < len(block) {
			payload = block[trackLen+4:]
		}
	}
	return uint64(tNum), rel, payload, true
}

func validateMKVEBMLHeader(data []byte) bool {
	docType := ""
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id == ebmlIDDocType {
			docType = string(payload)
		}
		return true
	})
	return ok && (docType == "matroska" || docType == "webm")
}

func parseMKVSeekHead(data []byte, infoPos, tracksPos, tagsPos *int64, hasChapters, hasAttach *bool) bool {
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
		case ebmlIDTags:
			if *tagsPos < 0 && targetPos >= 0 {
				*tagsPos = targetPos
			}
		case ebmlIDChapters:
			*hasChapters = true
		case ebmlIDAttachments:
			*hasAttach = true
		}
		return true
	})
}

func mkvTagsHasMusicMetadata(data []byte) bool {
	hasMusic := false
	var checkSimpleTag func(payload []byte) bool
	checkSimpleTag = func(payload []byte) bool {
		return walkEBML(payload, func(id uint32, p []byte) bool {
			switch id {
			case ebmlIDTagName:
				if musicMetadataTagName(string(p)) != "" {
					hasMusic = true
					return false
				}
			case ebmlIDSimpleTag:
				return checkSimpleTag(p)
			}
			return true
		})
	}
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != ebmlIDTag {
			return true
		}
		return walkEBML(payload, func(cid uint32, cp []byte) bool {
			if cid == ebmlIDSimpleTag {
				return checkSimpleTag(cp)
			}
			return true
		})
	})
	return hasMusic || !ok
}

func parseMKVInfo(data []byte) (timestampScale uint64, durationTicks int64, hasTitle bool, ok bool) {
	timestampScale = 1_000_000 // Matroska default: 1 ms per tick.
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
		case ebmlIDTitle:
			if len(payload) > 0 {
				hasTitle = true
			}
		}
		return true
	})
	if !parsed || !hasDuration {
		return 0, 0, false, false
	}
	// Duration is in TimestampScale nanoseconds. Convert to 100 ns ticks.
	// Using rounded nanoseconds divided by 100 matches ffprobe's microsecond precision.
	durationNs := duration * float64(timestampScale)
	if durationNs <= 0 || durationNs > float64(math.MaxInt64/2) {
		return 0, 0, false, false
	}
	durationTicks = int64(math.Round(durationNs / 100.0))
	return timestampScale, durationTicks, hasTitle, durationTicks > 0
}

func parseMKVTracks(data []byte, timeBase string) ([]Stream, map[uint64]int, bool, bool) {
	var streams []Stream
	var frameTracks map[uint64]int
	var videoCount int
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != ebmlIDTrackEntry {
			return true
		}
		st, trackNum, needFrame, ok := parseMKVTrackEntry(payload, len(streams), timeBase)
		if !ok {
			return false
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
		if st.CodecType == "video" {
			videoCount++
		}
		streams = append(streams, st)
		return true
	})
	if !ok || len(streams) == 0 {
		return nil, nil, false, false
	}
	audioOnly := videoCount == 0
	if audioOnly {
		if len(streams) != 1 || streams[0].CodecType != "audio" ||
			!isSupportedAudioOnlyContainerCodec(streams[0].Codec) {
			return nil, nil, false, false
		}
	}
	return streams, frameTracks, audioOnly, true
}

func parseMKVTrackEntry(data []byte, index int, timeBase string) (Stream, uint64, bool, bool) {
	var (
		trackNumber     uint64
		trackType       uint64
		flagDefault     = true // Matroska spec default is 1.
		flagForced      bool
		flagHearingImp  bool
		defaultDuration uint64
		name            string
		language        string
		languageBCP47   string
		codecID         string
		codecPrivate    []byte
		videoPayload    []byte
		audioPayload    []byte
	)

	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case ebmlIDBlockAddMapping, ebmlIDContentEncodings:
			// Dolby Vision block-addition mapping or header compression/encryption -> ffprobe.
			return false
		case ebmlIDTrackNumber:
			v, ok := ebmlUint(payload)
			if !ok {
				return false
			}
			trackNumber = v
		case ebmlIDTrackType:
			v, ok := ebmlUint(payload)
			if !ok {
				return false
			}
			trackType = v
		case ebmlIDFlagDefault:
			v, ok := ebmlUint(payload)
			if !ok {
				return false
			}
			flagDefault = v != 0
		case ebmlIDFlagForced:
			v, ok := ebmlUint(payload)
			if !ok {
				return false
			}
			flagForced = v != 0
		case ebmlIDFlagHearingImp:
			v, ok := ebmlUint(payload)
			if !ok {
				return false
			}
			flagHearingImp = v != 0
		case ebmlIDDefaultDuration:
			v, ok := ebmlUint(payload)
			if !ok {
				return false
			}
			defaultDuration = v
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
	if !ok || codecID == "" {
		return Stream{}, 0, false, false
	}

	lang := normalizeLanguageTag(language)
	if languageBCP47 != "" {
		lang = normalizeLanguageTag(languageBCP47)
	}
	if lang == "und" {
		// FFmpeg's matroska demuxer omits the undetermined placeholder language.
		lang = ""
	}

	stream := Stream{
		Index:             index,
		Language:          lang,
		Title:             name,
		CodecTag:          "0x0000",
		CodecTagString:    "[0][0][0][0]",
		TimeBase:          timeBase,
		AverageFrameRate:  "0/0",
		RealFrameRate:     "0/0",
		IsDefault:         flagDefault,
		IsForced:          flagForced,
		IsHearingImpaired: flagHearingImp,
	}

	switch trackType {
	case 1: // Video
		stream.CodecType = "video"
		var pixelW, pixelH, dispW, dispH int
		var mkvColorRange, mkvPrimaries, mkvTransfer, mkvSpace string
		if len(videoPayload) > 0 {
			vok := walkEBML(videoPayload, func(vid uint32, vp []byte) bool {
				switch vid {
				case ebmlIDFlagInterlaced:
					if v, ok := ebmlUint(vp); ok && v == 1 {
						return false
					}
				case ebmlIDStereoMode:
					if v, ok := ebmlUint(vp); ok && v > 0 {
						return false
					}
				case ebmlIDPixelWidth:
					if v, ok := ebmlUint(vp); ok {
						pixelW = int(v)
					}
				case ebmlIDPixelHeight:
					if v, ok := ebmlUint(vp); ok {
						pixelH = int(v)
					}
				case ebmlIDDisplayWidth:
					if v, ok := ebmlUint(vp); ok {
						dispW = int(v)
					}
				case ebmlIDDisplayHeight:
					if v, ok := ebmlUint(vp); ok {
						dispH = int(v)
					}
				case ebmlIDColour:
					return walkEBML(vp, func(cid uint32, cp []byte) bool {
						switch cid {
						case ebmlIDMaxCLL, ebmlIDMaxFALL, ebmlIDMasteringMetadata:
							return false
						case ebmlIDTransferChars:
							if v, ok := ebmlUint(cp); ok {
								if isHDRTransfer(uint32(v)) {
									return false
								}
								mkvTransfer = isoColorTransfer(uint32(v))
								if mkvTransfer == "bt2020-10" || mkvTransfer == "bt2020-12" {
									return false
								}
							}
						case ebmlIDPrimaries:
							if v, ok := ebmlUint(cp); ok {
								mkvPrimaries = isoColorPrimaries(uint32(v))
								if mkvPrimaries == "bt2020" {
									return false
								}
							}
						case ebmlIDMatrixCoeffs:
							if v, ok := ebmlUint(cp); ok {
								mkvSpace = isoColorSpace(uint32(v))
								if mkvSpace == "bt2020nc" || mkvSpace == "bt2020c" {
									return false
								}
							}
						case ebmlIDColorRange:
							if v, ok := ebmlUint(cp); ok {
								switch v {
								case 1:
									mkvColorRange = "tv"
								case 2:
									mkvColorRange = "pc"
								}
							}
						}
						return true
					})
				}
				return true
			})
			if !vok {
				return Stream{}, 0, false, false
			}
		}
		_ = dispW
		_ = dispH

		var cfg nativeVideoConfig
		var cfgOK bool
		switch codecID {
		case "V_MPEG4/ISO/AVC":
			stream.Codec = "h264"
			stream.IsAVC = true
			stream.IsAVCKnown = true
			cfg, cfgOK = parseAVCC(codecPrivate)
		case "V_MPEGH/ISO/HEVC":
			stream.Codec = "hevc"
			cfg, cfgOK = parseHVCC(codecPrivate)
		case "V_AV1":
			stream.Codec = "av1"
			cfg, cfgOK = parseAV1C(codecPrivate)
		default:
			return Stream{}, 0, false, false
		}
		if !cfgOK {
			return Stream{}, 0, false, false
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
			return Stream{}, 0, false, false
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
		} else if mkvColorRange != "" {
			stream.ColorRange = mkvColorRange
		}
		if cfg.colorPrimaries != "" {
			stream.ColorPrimaries = cfg.colorPrimaries
		} else if mkvPrimaries != "" {
			stream.ColorPrimaries = mkvPrimaries
		}
		if cfg.colorTransfer != "" {
			stream.ColorTransfer = cfg.colorTransfer
		} else if mkvTransfer != "" {
			stream.ColorTransfer = mkvTransfer
		}
		if cfg.colorSpace != "" {
			stream.ColorSpace = cfg.colorSpace
		} else if mkvSpace != "" {
			stream.ColorSpace = mkvSpace
		}
		if defaultDuration == 0 {
			// Without DefaultDuration, ffprobe computes frame rate from clusters.
			return Stream{}, 0, false, false
		}
		fps := mkvFrameRateFromDefaultDuration(defaultDuration)
		stream.AverageFrameRate = fps
		stream.RealFrameRate = fps
		return stream, trackNumber, false, true

	case 2: // Audio
		stream.CodecType = "audio"
		var sampleRate, outSampleRate float64
		channels := 1
		if len(audioPayload) > 0 {
			aok := walkEBML(audioPayload, func(aid uint32, ap []byte) bool {
				switch aid {
				case ebmlIDSamplingFreq:
					if v, ok := ebmlFloat(ap); ok {
						sampleRate = v
					}
				case ebmlIDOutputSamplingFreq:
					if v, ok := ebmlFloat(ap); ok {
						outSampleRate = v
					}
				case ebmlIDChannels:
					if v, ok := ebmlUint(ap); ok && v > 0 {
						channels = int(v)
					}
				}
				return true
			})
			if !aok {
				return Stream{}, 0, false, false
			}
		}
		if outSampleRate > 0 {
			sampleRate = outSampleRate
		}
		var layout string
		switch codecID {
		case "A_AAC":
			stream.Codec = "aac"
			if len(codecPrivate) >= 2 {
				prof, sr, ch, ok := parseAACAudioSpecificConfig(codecPrivate)
				if !ok {
					return Stream{}, 0, false, false
				}
				stream.Profile = prof
				if sr > 0 {
					sampleRate = float64(sr)
				}
				if ch > 0 {
					channels = ch
				}
			} else {
				return Stream{}, 0, false, false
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
				ch, _, lay, ok := parseOpusHeadHeader(codecPrivate)
				if !ok {
					return Stream{}, 0, false, false
				}
				channels = ch
				layout = lay
			} else {
				layout = oggVorbisChannelLayout(channels)
			}
		case "A_VORBIS":
			sr, ch, lay, ok := parseMKVVorbisCodecPrivate(codecPrivate)
			if !ok {
				return Stream{}, 0, false, false
			}
			stream.Codec = "vorbis"
			sampleRate = float64(sr)
			channels = ch
			layout = lay
		case "A_ALAC":
			sr, ch, bd, lay, ok := parseALACConfig(codecPrivate, false)
			if !ok {
				return Stream{}, 0, false, false
			}
			stream.Codec = "alac"
			stream.BitDepth = bd
			sampleRate = float64(sr)
			channels = ch
			layout = lay
		case "A_FLAC":
			sr, ch, bd, lay, ok := parseFLACStreamInfo(codecPrivate, false)
			if !ok {
				return Stream{}, 0, false, false
			}
			stream.Codec = "flac"
			stream.BitDepth = bd
			sampleRate = float64(sr)
			channels = ch
			layout = lay
		case "A_AC3":
			stream.Codec = "ac3"
			return stream, trackNumber, true, true
		case "A_EAC3":
			stream.Codec = "eac3"
			return stream, trackNumber, true, true
		case "A_DTS":
			stream.Codec = "dts"
			return stream, trackNumber, true, true
		case "A_MPEG/L3":
			stream.Codec = "mp3"
			return stream, trackNumber, true, true
		default:
			return Stream{}, 0, false, false
		}
		if sampleRate <= 0 || channels <= 0 {
			return Stream{}, 0, false, false
		}
		stream.SampleRate = int(math.Round(sampleRate))
		stream.Channels = channels
		if layout == "" {
			layout = defaultChannelLayout(channels)
		}
		stream.ChannelLayout = layout
		return stream, trackNumber, false, stream.ChannelLayout != ""

	case 0x11: // Subtitle
		stream.CodecType = "subtitle"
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
			return Stream{}, 0, false, false
		}
		stream.IsTextSubtitleStream = isTextSubtitle(stream.Codec)
		return stream, trackNumber, false, true

	default:
		return Stream{}, 0, false, false
	}
}

func mkvFrameRateFromDefaultDuration(ns uint64) string {
	// Match standard broadcast/cinema frame durations to exact rational ratios
	// (identical to libavformat's av_d2q snapping for Matroska DefaultDuration).
	switch {
	case ns >= 41708000 && ns <= 41708700:
		return "24000/1001"
	case ns >= 41666000 && ns <= 41667000:
		return "24/1"
	case ns == 40000000:
		return "25/1"
	case ns >= 33366000 && ns <= 33367000:
		return "30000/1001"
	case ns >= 33333000 && ns <= 33334000:
		return "30/1"
	case ns == 20000000:
		return "50/1"
	case ns >= 16683000 && ns <= 16684000:
		return "60000/1001"
	case ns >= 16666000 && ns <= 16667000:
		return "60/1"
	}
	return formatReducedRatio(1_000_000_000, int64(ns))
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

func readEBMLHeaderAt(file *os.File, fileSize int64, window []byte, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	if offset < 0 || offset >= fileSize {
		return 0, 0, 0, false, false
	}
	if offset+16 <= int64(len(window)) {
		return readEBMLHeader(window, int(offset))
	}
	var tmp [16]byte
	rem := fileSize - offset
	if rem > int64(len(tmp)) {
		rem = int64(len(tmp))
	}
	n, err := file.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return 0, 0, 0, false, false
	}
	return readEBMLHeader(tmp[:n], 0)
}

func readWindowOrFile(file *os.File, window []byte, offset, size int64) ([]byte, bool) {
	if size < 0 || size > nativeMaxEBMLBlockBytes {
		return nil, false
	}
	if offset >= 0 && offset+size <= int64(len(window)) {
		return window[offset : offset+size], true
	}
	out := make([]byte, size)
	if _, err := file.ReadAt(out, offset); err != nil {
		return nil, false
	}
	return out, true
}

func readEBMLElementPayloadAt(file *os.File, fileSize, offset int64, expectedID uint32) ([]byte, bool) {
	if offset < 0 || offset >= fileSize {
		return nil, false
	}
	var tmp [16]byte
	rem := fileSize - offset
	if rem > int64(len(tmp)) {
		rem = int64(len(tmp))
	}
	n, err := file.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return nil, false
	}
	id, size, hdrLen, unknown, ok := readEBMLHeader(tmp[:n], 0)
	if !ok || id != expectedID || unknown || size < 0 || size > nativeMaxEBMLBlockBytes {
		return nil, false
	}
	if offset+int64(hdrLen)+size > fileSize {
		return nil, false
	}
	out := make([]byte, size)
	if _, err := file.ReadAt(out, offset+int64(hdrLen)); err != nil {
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
