package cmaf

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"sort"
	"strings"
)

const (
	mkvIDHeader              = 0x1A45DFA3
	mkvIDDocType             = 0x4282
	mkvIDSegment             = 0x18538067
	mkvIDSeekHead            = 0x114D9B74
	mkvIDSeek                = 0x4DBB
	mkvIDSeekID              = 0x53AB
	mkvIDSeekPosition        = 0x53AC
	mkvIDInfo                = 0x1549A966
	mkvIDTimestampScale      = 0x2AD7B1
	mkvIDDuration            = 0x4489
	mkvIDTracks              = 0x1654AE6B
	mkvIDTrackEntry          = 0xAE
	mkvIDTrackNumber         = 0xD7
	mkvIDTrackType           = 0x83
	mkvIDFlagDefault         = 0x88
	mkvIDFlagForced          = 0x55AA
	mkvIDDefaultDuration     = 0x23E383
	mkvIDTrackName           = 0x536E
	mkvIDLanguage            = 0x22B59C
	mkvIDLanguageBCP47       = 0x22B59D
	mkvIDCodecID             = 0x86
	mkvIDCodecPrivate        = 0x63A2
	mkvIDBlockAddMapping     = 0x41E4
	mkvIDBlockAddIDType      = 0x41E7
	mkvIDBlockAddIDExtraData = 0x41ED
	mkvIDContentEncodings    = 0x6D80
	mkvIDContentEncoding     = 0x6240
	mkvIDContentEncodingType = 0x5033
	mkvIDContentCompression  = 0x5034
	mkvIDContentEncryption   = 0x5035
	mkvIDVideo               = 0xE0
	mkvIDPixelWidth          = 0xB0
	mkvIDPixelHeight         = 0xBA
	mkvIDColour              = 0x55B0
	mkvIDMatrixCoeffs        = 0x55B1
	mkvIDColorRange          = 0x55B9
	mkvIDTransferChars       = 0x55BA
	mkvIDPrimaries           = 0x55BB
	mkvIDMaxCLL              = 0x55BC
	mkvIDMaxFALL             = 0x55BD
	mkvIDMasteringMetadata   = 0x55D0
	mkvIDPrimaryRX           = 0x55D1
	mkvIDPrimaryRY           = 0x55D2
	mkvIDPrimaryGX           = 0x55D3
	mkvIDPrimaryGY           = 0x55D4
	mkvIDPrimaryBX           = 0x55D5
	mkvIDPrimaryBY           = 0x55D6
	mkvIDWhitePointX         = 0x55D7
	mkvIDWhitePointY         = 0x55D8
	mkvIDLuminanceMax        = 0x55D9
	mkvIDLuminanceMin        = 0x55DA
	mkvIDAudio               = 0xE1
	mkvIDSamplingFreq        = 0xB5
	mkvIDOutputSamplingFreq  = 0x78B5
	mkvIDChannels            = 0x9F
	mkvIDBitDepth            = 0x6264
	mkvIDCues                = 0x1C53BB6B
	mkvIDCuePoint            = 0xBB
	mkvIDCueTime             = 0xB3
	mkvIDCueTrackPositions   = 0xB7
	mkvIDCueTrack            = 0xF7
	mkvIDCueClusterPosition  = 0xF1
	mkvIDCluster             = 0x1F43B675
	mkvIDClusterTimestamp    = 0xE7
	mkvIDSimpleBlock         = 0xA3
	mkvIDBlockGroup          = 0xA0
	mkvIDBlock               = 0xA1
	mkvIDBlockDuration       = 0x9B
	mkvIDReferenceBlock      = 0xFB
	mkvIDChapters            = 0x1043A770
	mkvIDAttachments         = 0x1941A469
	mkvIDTags                = 0x1254C367
	mkvIDVoid                = 0xEC
	mkvIDCRC32               = 0xBF
)

// MKVLacingMode identifies the Matroska block lacing mode (RFC 9559 Section 10.3).
type MKVLacingMode uint8

const (
	MKVLacingNone  MKVLacingMode = 0
	MKVLacingXiph  MKVLacingMode = 1
	MKVLacingFixed MKVLacingMode = 2
	MKVLacingEBML  MKVLacingMode = 3
)

// MKVDecodedBlock holds the parsed header and unlaced frame payloads of an MKV
// SimpleBlock (0xA3) or Block (0xA1).
type MKVDecodedBlock struct {
	TrackNumber uint64
	RelativeTS  int16
	Keyframe    bool
	Lacing      MKVLacingMode
	Frames      [][]byte
}

type mkvCueEntry struct {
	cueTime       int64 // in TimestampScale units
	timeMS        int64 // in milliseconds
	clusterOffset int64 // absolute file offset of Cluster element
}

type mkvTrackInfo struct {
	cfg             TrackConfig
	trackNumber     uint64
	defaultDurNs    uint64
	needFrameConfig bool // true for A_AC3 / A_EAC3 without CodecPrivate
	codecID         string
	title           string
	cmafMuxable     bool
}

type mkvIndex struct {
	fileSize              int64
	segDataOffset         int64
	segEndOffset          int64
	timestampScale        uint64 // nanoseconds per MKV unit (default 1,000,000)
	video                 *mkvTrackInfo
	audio                 *mkvTrackInfo
	cues                  []mkvCueEntry
	globalMaxReorderDepth int
	videoReorderShift     int64
}

type mkvContainerMeta struct {
	ebmlHeaderRaw      []byte
	segDataOffset      int64
	segEndOffset       int64
	firstClusterOffset int64
	infoPayload        []byte
	tracksPayload      []byte
	cuesPayload        []byte
	timestampScale     uint64
	durationMS         int64
}

func readMKVContainerMeta(r io.ReaderAt, size int64) (mkvContainerMeta, error) {
	const initialWindow int64 = 64 << 10
	win := make([]byte, min(size, initialWindow))
	if _, err := readFullAt(r, win, 0); err != nil {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_read_header_failed"}
	}

	pos := 0
	id, elSize, hdrLen, unknown, ok := readEBMLHeader(win, pos)
	if !ok || id != mkvIDHeader || unknown || elSize < 0 || int64(pos+hdrLen)+elSize > int64(len(win)) {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_invalid_ebml_header"}
	}
	if !validateMKVDocType(win[pos+hdrLen : pos+hdrLen+int(elSize)]) {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_unsupported_doctype"}
	}
	pos += hdrLen + int(elSize)
	ebmlHeaderRaw := append([]byte(nil), win[:pos]...)

	segID, segSize, segHdrLen, segUnknown, ok := readEBMLHeader(win, pos)
	if !ok || segID != mkvIDSegment {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_missing_segment"}
	}
	segDataOffset := int64(pos + segHdrLen)
	segEndOffset := size
	if !segUnknown && segSize >= 0 && segDataOffset+segSize < size {
		segEndOffset = segDataOffset + segSize
	}

	var (
		infoPayload        []byte
		tracksPayload      []byte
		cuesPayload        []byte
		seekInfoPos        int64 = -1
		seekTracksPos      int64 = -1
		seekCuesPos        int64 = -1
		secondarySeekHeads []int64
		firstClusterOffset int64 = -1
	)

	curOffset := segDataOffset
	for curOffset < segEndOffset {
		elID, elSz, elHL, elUnk, ok := readEBMLHeaderAt(r, segEndOffset, win, curOffset)
		if !ok {
			break
		}
		if elID == mkvIDCluster {
			firstClusterOffset = curOffset
			break
		}
		if elUnk || elSz < 0 || curOffset+int64(elHL)+elSz > segEndOffset {
			return mkvContainerMeta{}, ErrFallback{Reason: "mkv_malformed_top_element"}
		}
		payloadOffset := curOffset + int64(elHL)
		switch elID {
		case mkvIDSeekHead:
			if elSz <= MaxMKVHeaderElementBytes {
				if sh, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVHeaderElementBytes); ok {
					parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &seekCuesPos, &secondarySeekHeads)
				}
			}
		case mkvIDInfo:
			if elSz > MaxMKVHeaderElementBytes {
				return mkvContainerMeta{}, ErrFallback{Reason: "mkv_info_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVHeaderElementBytes)
			if !ok {
				return mkvContainerMeta{}, ErrFallback{Reason: "mkv_read_info_failed"}
			}
			infoPayload = p
		case mkvIDTracks:
			if elSz > MaxMKVHeaderElementBytes {
				return mkvContainerMeta{}, ErrFallback{Reason: "mkv_tracks_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVHeaderElementBytes)
			if !ok {
				return mkvContainerMeta{}, ErrFallback{Reason: "mkv_read_tracks_failed"}
			}
			tracksPayload = p
		case mkvIDCues:
			if elSz > MaxMKVCuesBytes {
				return mkvContainerMeta{}, ErrFallback{Reason: "mkv_cues_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVCuesBytes)
			if !ok {
				return mkvContainerMeta{}, ErrFallback{Reason: "mkv_read_cues_failed"}
			}
			cuesPayload = p
		}
		curOffset = payloadOffset + elSz
	}

	for i := 0; i < len(secondarySeekHeads) && i < 2 && (infoPayload == nil || tracksPayload == nil || cuesPayload == nil); i++ {
		if sh, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+secondarySeekHeads[i], mkvIDSeekHead, MaxMKVHeaderElementBytes); err == nil {
			parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &seekCuesPos, nil)
		}
	}
	if infoPayload == nil && seekInfoPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekInfoPos, mkvIDInfo, MaxMKVHeaderElementBytes)
		if err != nil {
			return mkvContainerMeta{}, err
		}
		infoPayload = p
	}
	if tracksPayload == nil && seekTracksPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekTracksPos, mkvIDTracks, MaxMKVHeaderElementBytes)
		if err != nil {
			return mkvContainerMeta{}, err
		}
		tracksPayload = p
	}
	if cuesPayload == nil && seekCuesPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekCuesPos, mkvIDCues, MaxMKVCuesBytes)
		if err != nil {
			return mkvContainerMeta{}, err
		}
		cuesPayload = p
	}
	if cuesPayload == nil {
		p, err := discoverTrailingMKVCues(r, segDataOffset, segEndOffset)
		if err != nil {
			return mkvContainerMeta{}, err
		}
		cuesPayload = p
	}
	if infoPayload == nil {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_missing_info"}
	}
	if tracksPayload == nil {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_missing_tracks"}
	}
	if cuesPayload == nil {
		return mkvContainerMeta{}, ErrFallback{Reason: "mkv_no_cues"}
	}
	timestampScale, durationMS, err := parseMKVInfoBox(infoPayload)
	if err != nil {
		return mkvContainerMeta{}, err
	}
	return mkvContainerMeta{
		ebmlHeaderRaw:      ebmlHeaderRaw,
		segDataOffset:      segDataOffset,
		segEndOffset:       segEndOffset,
		firstClusterOffset: firstClusterOffset,
		infoPayload:        infoPayload,
		tracksPayload:      tracksPayload,
		cuesPayload:        cuesPayload,
		timestampScale:     timestampScale,
		durationMS:         durationMS,
	}, nil
}

// IndexMKV parses a Matroska / WebM container via bounded io.ReaderAt calls,
// discovering Cues via header elements, SeekHead, or trailing 64 KiB scan, and
// builds an index for the selected 0-based container track indices (pass < 0 to omit).
func IndexMKV(r io.ReaderAt, size int64, videoTrackIdx, audioTrackIdx int) (*Index, error) {
	if r == nil || size < 16 {
		return nil, ErrFallback{Reason: "mkv_too_small"}
	}
	if videoTrackIdx < 0 && audioTrackIdx < 0 {
		return nil, ErrFallback{Reason: "no_tracks_selected"}
	}
	var audioIdxs []int
	if audioTrackIdx >= 0 {
		audioIdxs = []int{audioTrackIdx}
	}
	multi, err := indexMultiAudioMKVCore(r, size, videoTrackIdx, audioIdxs, false)
	if err != nil {
		return nil, err
	}
	var audioTrack *mkvTrackInfo
	if len(multi.mkv.audios) > 0 && multi.mkv.audios[0] != nil {
		audioTrack = multi.mkv.audios[0]
		if multi.mkv.video != nil {
			audioTrack.cfg.TrackID = 2
		} else {
			audioTrack.cfg.TrackID = 1
		}
	}
	idx := &Index{
		Container:   "mkv",
		DurationMS:  multi.DurationMS,
		Keyframes:   multi.Keyframes,
		memoryBytes: multi.memoryBytes,
		mkv: &mkvIndex{
			fileSize:              multi.mkv.fileSize,
			segDataOffset:         multi.mkv.segDataOffset,
			segEndOffset:          multi.mkv.segEndOffset,
			timestampScale:        multi.mkv.timestampScale,
			video:                 multi.mkv.video,
			audio:                 audioTrack,
			cues:                  multi.mkv.cues,
			globalMaxReorderDepth: multi.mkv.globalMaxReorderDepth,
			videoReorderShift:     multi.mkv.videoReorderShift,
		},
	}
	if multi.mkv.video != nil {
		cfg := multi.mkv.video.cfg
		idx.VideoTrack = &cfg
	}
	if audioTrack != nil {
		cfg := audioTrack.cfg
		idx.AudioTrack = &cfg
	}
	return idx, nil
}

func validateMKVDocType(data []byte) bool {
	docType := ""
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id == mkvIDDocType {
			docType = string(payload)
		}
		return true
	})
	return ok && (docType == "matroska" || docType == "webm")
}

func parseMKVSeekHead(data []byte, infoPos, tracksPos, cuesPos *int64, secondarySeekHeads *[]int64) {
	walkEBML(data, func(id uint32, payload []byte) bool {
		if id != mkvIDSeek {
			return true
		}
		var targetID uint32
		var targetPos int64 = -1
		walkEBML(payload, func(cid uint32, cp []byte) bool {
			switch cid {
			case mkvIDSeekID:
				if len(cp) >= 1 && len(cp) <= 4 {
					var v uint32
					for _, b := range cp {
						v = (v << 8) | uint32(b)
					}
					targetID = v
				}
			case mkvIDSeekPosition:
				if v, ok := ebmlUint(cp); ok && v <= math.MaxInt64 {
					targetPos = int64(v)
				}
			}
			return true
		})
		if targetPos < 0 {
			return true
		}
		switch targetID {
		case mkvIDInfo:
			if *infoPos < 0 {
				*infoPos = targetPos
			}
		case mkvIDTracks:
			if *tracksPos < 0 {
				*tracksPos = targetPos
			}
		case mkvIDCues:
			if *cuesPos < 0 {
				*cuesPos = targetPos
			}
		case mkvIDSeekHead:
			if secondarySeekHeads != nil {
				*secondarySeekHeads = append(*secondarySeekHeads, targetPos)
			}
		}
		return true
	})
}

func discoverTrailingMKVCues(r io.ReaderAt, segDataOffset, segEndOffset int64) ([]byte, error) {
	if segEndOffset <= segDataOffset {
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}
	scanStart := segEndOffset - MKVTrailingCuesScanBytes
	if scanStart < segDataOffset {
		scanStart = segDataOffset
	}
	tail := make([]byte, segEndOffset-scanStart)
	if _, err := readFullAt(r, tail, scanStart); err != nil {
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}

	cuesSig := []byte{0x1C, 0x53, 0xBB, 0x6B}
	searchFrom := 0
	for searchFrom < len(tail) {
		rel := bytes.Index(tail[searchFrom:], cuesSig)
		if rel < 0 {
			break
		}
		pos := searchFrom + rel
		id, elSize, hdrLen, unknown, ok := readEBMLHeader(tail, pos)
		if ok && id == mkvIDCues && !unknown && elSize > 0 {
			absPayloadStart := scanStart + int64(pos) + int64(hdrLen)
			if absPayloadStart+elSize <= segEndOffset {
				if elSize > MaxMKVCuesBytes {
					return nil, ErrFallback{Reason: "mkv_cues_too_large"}
				}
				var payload []byte
				if pos+hdrLen+int(elSize) <= len(tail) {
					payload = tail[pos+hdrLen : pos+hdrLen+int(elSize)]
				} else {
					payload = make([]byte, elSize)
					if _, err := readFullAt(r, payload, absPayloadStart); err != nil {
						return nil, ErrFallback{Reason: "mkv_read_cues_failed"}
					}
				}
				if cid, _, _, _, ok2 := readEBMLHeader(payload, 0); ok2 && cid == mkvIDCuePoint {
					return payload, nil
				}
			}
		}
		searchFrom = pos + 4
	}

	shSig := []byte{0x11, 0x4D, 0x9B, 0x74}
	searchFrom = 0
	for searchFrom < len(tail) {
		rel := bytes.Index(tail[searchFrom:], shSig)
		if rel < 0 {
			break
		}
		pos := searchFrom + rel
		id, elSize, hdrLen, unknown, ok := readEBMLHeader(tail, pos)
		if ok && id == mkvIDSeekHead && !unknown && elSize > 0 && pos+hdrLen+int(elSize) <= len(tail) {
			var infoPos, tracksPos, cuesPos int64 = -1, -1, -1
			parseMKVSeekHead(tail[pos+hdrLen:pos+hdrLen+int(elSize)], &infoPos, &tracksPos, &cuesPos, nil)
			if cuesPos >= 0 {
				return readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+cuesPos, mkvIDCues, MaxMKVCuesBytes)
			}
		}
		searchFrom = pos + 4
	}

	return nil, ErrFallback{Reason: "mkv_no_cues"}
}

func parseMKVInfoBox(data []byte) (timestampScale uint64, durationMS int64, err error) {
	timestampScale = 1_000_000 // Matroska default: 1 ms
	var duration float64
	var hasDuration bool
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case mkvIDTimestampScale:
			v, ok := ebmlUint(payload)
			if !ok || v == 0 {
				return false
			}
			timestampScale = v
		case mkvIDDuration:
			v, ok := ebmlFloat(payload)
			if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return false
			}
			duration = v
			hasDuration = true
		}
		return true
	})
	if !ok {
		return 0, 0, ErrFallback{Reason: "mkv_invalid_info"}
	}
	if hasDuration && duration > 0 {
		ns := duration * float64(timestampScale)
		if ns > float64(math.MaxInt64/2) {
			return 0, 0, ErrFallback{Reason: "mkv_invalid_duration"}
		}
		durationMS = int64(math.Round(ns / 1_000_000.0))
	}
	return timestampScale, durationMS, nil
}

func parseMKVTrackEntryBoxEx(data []byte, timestampScale uint64, wantVideo bool, allowNonCMAFAudio bool) (*mkvTrackInfo, error) {
	var (
		trackNumber           uint64
		trackType             uint64
		defaultDurNs          uint64
		trackName             string
		language              string
		langBCP47             string
		codecID               string
		codecPrivate          []byte
		videoPayload          []byte
		audioPayload          []byte
		dvConfigBoxType       string
		dvConfigPayload       []byte
		contentEncodingReason string
	)

	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case mkvIDContentEncodings:
			contentEncodingReason = classifyMKVContentEncodings(payload)
			if wantVideo || !allowNonCMAFAudio || contentEncodingReason == "mkv_encrypted" {
				return false
			}
		case mkvIDBlockAddMapping:
			if boxType, dvData := parseMKVBlockAddMappingDV(payload); boxType != "" {
				dvConfigBoxType = boxType
				dvConfigPayload = dvData
			}
		case mkvIDTrackNumber:
			if v, ok := ebmlUint(payload); ok {
				trackNumber = v
			}
		case mkvIDTrackType:
			if v, ok := ebmlUint(payload); ok {
				trackType = v
			}
		case mkvIDDefaultDuration:
			if v, ok := ebmlUint(payload); ok {
				defaultDurNs = v
			}
		case mkvIDTrackName:
			trackName = strings.TrimRight(string(payload), "\x00")
		case mkvIDLanguage:
			language = string(payload)
		case mkvIDLanguageBCP47:
			langBCP47 = string(payload)
		case mkvIDCodecID:
			codecID = string(payload)
		case mkvIDCodecPrivate:
			codecPrivate = append([]byte(nil), payload...)
		case mkvIDVideo:
			videoPayload = payload
		case mkvIDAudio:
			audioPayload = payload
		}
		return true
	})
	if contentEncodingReason != "" && (wantVideo || !allowNonCMAFAudio || contentEncodingReason == "mkv_encrypted") {
		return nil, ErrFallback{Reason: contentEncodingReason}
	}
	if !ok || trackNumber == 0 || codecID == "" {
		return nil, ErrFallback{Reason: "mkv_invalid_track_entry"}
	}

	lang := language
	if langBCP47 != "" && len(langBCP47) == 3 {
		lang = langBCP47
	}

	if wantVideo {
		if trackType != 1 {
			return nil, ErrFallback{Reason: "video_track_not_found"}
		}
		var pixelW, pixelH uint16
		var colorInfo *ColorInfo
		var masteringDisplay []byte
		var contentLightLevel []byte
		if len(videoPayload) > 0 {
			walkEBML(videoPayload, func(vid uint32, vp []byte) bool {
				switch vid {
				case mkvIDPixelWidth:
					if v, ok := ebmlUint(vp); ok && v > 0 && v <= 65535 {
						pixelW = uint16(v)
					}
				case mkvIDPixelHeight:
					if v, ok := ebmlUint(vp); ok && v > 0 && v <= 65535 {
						pixelH = uint16(v)
					}
				case mkvIDColour:
					ci := &ColorInfo{}
					var hasAny bool
					var maxCLL, maxFALL uint64
					var hasCLL bool
					walkEBML(vp, func(cid uint32, cp []byte) bool {
						switch cid {
						case mkvIDPrimaries:
							if v, ok := ebmlUint(cp); ok {
								ci.ColourPrimaries = uint16(v)
								hasAny = true
							}
						case mkvIDTransferChars:
							if v, ok := ebmlUint(cp); ok {
								ci.TransferCharacteristics = uint16(v)
								hasAny = true
							}
						case mkvIDMatrixCoeffs:
							if v, ok := ebmlUint(cp); ok {
								ci.MatrixCoefficients = uint16(v)
								hasAny = true
							}
						case mkvIDColorRange:
							if v, ok := ebmlUint(cp); ok {
								ci.FullRange = v == 2
								hasAny = true
							}
						case mkvIDMaxCLL:
							if v, ok := ebmlUint(cp); ok {
								maxCLL = v
								hasCLL = true
							}
						case mkvIDMaxFALL:
							if v, ok := ebmlUint(cp); ok {
								maxFALL = v
								hasCLL = true
							}
						case mkvIDMasteringMetadata:
							if mdcv := parseMKVMasteringMetadata(cp); len(mdcv) == 24 {
								masteringDisplay = mdcv
							}
						}
						return true
					})
					if hasAny {
						colorInfo = ci
					}
					if hasCLL && (maxCLL > 0 || maxFALL > 0) {
						clli := make([]byte, 4)
						binary.BigEndian.PutUint16(clli[0:2], uint16(min(maxCLL, math.MaxUint16)))
						binary.BigEndian.PutUint16(clli[2:4], uint16(min(maxFALL, math.MaxUint16)))
						contentLightLevel = clli
					}
				}
				return true
			})
		}

		videoTS := uint32(90000)
		if timestampScale > 0 && 1_000_000_000%timestampScale == 0 {
			cand := 1_000_000_000 / timestampScale
			if cand >= 1000 && cand <= 1_000_000 {
				videoTS = uint32(cand)
			}
		}

		cfg := TrackConfig{
			Timescale:         videoTS,
			Language:          lang,
			Width:             pixelW,
			Height:            pixelH,
			ColorInfo:         colorInfo,
			MasteringDisplay:  masteringDisplay,
			ContentLightLevel: contentLightLevel,
			DVConfigBoxType:   dvConfigBoxType,
			DVConfig:          dvConfigPayload,
			CodecConfig:       codecPrivate,
		}
		switch codecID {
		case "V_MPEG4/ISO/AVC":
			if len(codecPrivate) < 7 || codecPrivate[0] != 1 {
				return nil, ErrFallback{Reason: "h264_invalid_avcc"}
			}
			cfg.Codec = CodecH264
			cfg.NALLengthSize = int(codecPrivate[4]&0x03) + 1
		case "V_MPEGH/ISO/HEVC":
			if len(codecPrivate) < 23 || codecPrivate[0] != 1 {
				return nil, ErrFallback{Reason: "hevc_invalid_hvcc"}
			}
			cfg.Codec = CodecHEVC
			cfg.NALLengthSize = int(codecPrivate[21]&0x03) + 1
		case "V_AV1":
			if len(codecPrivate) < 4 || codecPrivate[0] != 0x81 {
				return nil, ErrFallback{Reason: "av1_invalid_av1c"}
			}
			cfg.Codec = CodecAV1
		default:
			return nil, ErrFallback{Reason: "mkv_unsupported_video_codec"}
		}
		if cfg.Width == 0 || cfg.Height == 0 {
			return nil, ErrFallback{Reason: "mkv_missing_video_dimensions"}
		}
		return &mkvTrackInfo{
			cfg:          cfg,
			trackNumber:  trackNumber,
			defaultDurNs: defaultDurNs,
			codecID:      codecID,
			title:        trackName,
			cmafMuxable:  true,
		}, nil
	}

	if trackType != 2 {
		return nil, ErrFallback{Reason: "audio_track_not_found"}
	}
	var sampleRate, outSampleRate float64
	channels := uint16(1)
	var bitDepth uint16
	if len(audioPayload) > 0 {
		walkEBML(audioPayload, func(aid uint32, ap []byte) bool {
			switch aid {
			case mkvIDSamplingFreq:
				if v, ok := ebmlFloat(ap); ok && v > 0 {
					sampleRate = v
				}
			case mkvIDOutputSamplingFreq:
				if v, ok := ebmlFloat(ap); ok && v > 0 {
					outSampleRate = v
				}
			case mkvIDChannels:
				if v, ok := ebmlUint(ap); ok && v > 0 && v <= 64 {
					channels = uint16(v)
				}
			case mkvIDBitDepth:
				if v, ok := ebmlUint(ap); ok && v > 0 && v <= 64 {
					bitDepth = uint16(v)
				}
			}
			return true
		})
	}
	if outSampleRate > 0 {
		sampleRate = outSampleRate
	}
	sr := uint32(math.Round(sampleRate))

	cfg := TrackConfig{
		Language:   lang,
		SampleRate: sr,
		Channels:   channels,
		SampleSize: bitDepth,
	}
	needFrameConfig := false
	cmafMuxable := contentEncodingReason == ""

	if cmafMuxable {
		switch codecID {
		case "A_AAC":
			if len(codecPrivate) < 2 {
				if !allowNonCMAFAudio {
					return nil, ErrFallback{Reason: "aac_invalid_config"}
				}
				cmafMuxable = false
				cfg.Codec = CodecAAC
			} else {
				cfg.Codec = CodecAAC
				cfg.CodecConfig = codecPrivate
			}
		case "A_AAC/MPEG4/LC", "A_AAC/MPEG2/LC", "A_AAC/MPEG4/MAIN", "A_AAC/MPEG2/MAIN", "A_AAC/MPEG4/SBR":
			cfg.Codec = CodecAAC
			if len(codecPrivate) >= 2 {
				cfg.CodecConfig = codecPrivate
			} else {
				objType := 2
				switch codecID {
				case "A_AAC/MPEG4/MAIN", "A_AAC/MPEG2/MAIN":
					objType = 1
				case "A_AAC/MPEG4/SBR":
					objType = 5
				}
				asc, err := synthesizeAACAudioSpecificConfig(objType, int(sr), int(channels))
				if err != nil {
					if !allowNonCMAFAudio {
						return nil, err
					}
					cmafMuxable = false
				} else {
					cfg.CodecConfig = asc
				}
			}
		case "A_OPUS":
			dops, err := OpusHeadToDOps(codecPrivate)
			if err != nil {
				if !allowNonCMAFAudio {
					return nil, err
				}
				cmafMuxable = false
				cfg.Codec = CodecOpus
			} else {
				cfg.Codec = CodecOpus
				cfg.CodecConfig = dops
				cfg.SampleRate = 48000
				cfg.Channels = uint16(dops[1])
			}
		case "A_FLAC":
			dfla, err := BuildDFLaPayload(codecPrivate)
			if err != nil {
				if !allowNonCMAFAudio {
					return nil, err
				}
				cmafMuxable = false
				cfg.Codec = CodecFLAC
			} else {
				cfg.Codec = CodecFLAC
				cfg.CodecConfig = dfla
				if fsr, fch, fbd, ok := parseFLACMetadata(dfla); ok {
					cfg.SampleRate = fsr
					cfg.Channels = fch
					cfg.SampleSize = fbd
				}
			}
		case "A_AC3":
			cfg.Codec = CodecAC3
			if len(codecPrivate) >= 3 {
				cfg.CodecConfig = codecPrivate[:3]
			} else {
				needFrameConfig = true
			}
		case "A_EAC3":
			cfg.Codec = CodecEAC3
			if len(codecPrivate) >= 5 {
				cfg.CodecConfig = codecPrivate
			} else {
				needFrameConfig = true
			}
		default:
			if !allowNonCMAFAudio {
				return nil, ErrFallback{Reason: "mkv_unsupported_audio_codec"}
			}
			cmafMuxable = false
			cfg.Codec = mapMKVNonCMAFAudioCodec(codecID)
		}
	} else {
		// Content-compressed audio track (e.g. Matroska header removal): keep for
		// raw MKV Demux-at-Edge transcode without exposing in Tier 1 CMAF Remux.
		cfg.Codec = mapMKVNonCMAFAudioCodec(codecID)
	}

	if cfg.SampleRate > 0 {
		cfg.Timescale = cfg.SampleRate
	} else {
		cfg.Timescale = 48000
	}
	return &mkvTrackInfo{
		cfg:             cfg,
		trackNumber:     trackNumber,
		defaultDurNs:    defaultDurNs,
		needFrameConfig: needFrameConfig && cmafMuxable,
		codecID:         codecID,
		title:           trackName,
		cmafMuxable:     cmafMuxable,
	}, nil
}

func mapMKVNonCMAFAudioCodec(codecID string) Codec {
	upper := strings.ToUpper(strings.TrimSpace(codecID))
	switch {
	case upper == "A_TRUEHD" || strings.HasPrefix(upper, "A_TRUEHD/") || upper == "A_MLP":
		return CodecTrueHD
	case upper == "A_DTS" || strings.HasPrefix(upper, "A_DTS/"):
		return CodecDTS
	case strings.HasPrefix(upper, "A_PCM"):
		return CodecPCM
	case upper == "A_VORBIS":
		return CodecVorbis
	case upper == "A_MPEG/L3":
		return CodecMP3
	case upper == "A_MPEG/L2" || upper == "A_MPEG/L1":
		return CodecMP2
	case upper == "A_AC3":
		return CodecAC3
	case upper == "A_EAC3":
		return CodecEAC3
	case upper == "A_AAC" || strings.HasPrefix(upper, "A_AAC/"):
		return CodecAAC
	case upper == "A_OPUS":
		return CodecOpus
	case upper == "A_FLAC":
		return CodecFLAC
	default:
		return CodecOther
	}
}

func parseMKVSubtitleTrackEntry(data []byte, containerIdx int) (SubtitleTrack, bool) {
	var (
		trackNumber  uint64
		trackType    uint64
		defaultDurNs uint64
		trackName    string
		language     string
		langBCP47    string
		codecID      string
		codecPrivate []byte
		isDefault    bool
		isForced     bool
	)
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		switch id {
		case mkvIDTrackNumber:
			if v, ok := ebmlUint(payload); ok {
				trackNumber = v
			}
		case mkvIDTrackType:
			if v, ok := ebmlUint(payload); ok {
				trackType = v
			}
		case mkvIDDefaultDuration:
			if v, ok := ebmlUint(payload); ok {
				defaultDurNs = v
			}
		case mkvIDTrackName:
			trackName = strings.TrimRight(string(payload), "\x00")
		case mkvIDLanguage:
			language = string(payload)
		case mkvIDLanguageBCP47:
			langBCP47 = string(payload)
		case mkvIDCodecID:
			codecID = strings.TrimRight(string(payload), "\x00")
		case mkvIDCodecPrivate:
			codecPrivate = append([]byte(nil), payload...)
		case mkvIDFlagDefault:
			if v, ok := ebmlUint(payload); ok {
				isDefault = v != 0
			}
		case mkvIDFlagForced:
			if v, ok := ebmlUint(payload); ok {
				isForced = v != 0
			}
		}
		return true
	})
	if !ok || trackType != 17 || trackNumber == 0 || codecID == "" {
		return SubtitleTrack{}, false
	}
	lang := language
	if langBCP47 != "" && len(langBCP47) == 3 {
		lang = langBCP47
	}
	return SubtitleTrack{
		ContainerTrackIndex: containerIdx,
		TrackNumber:         trackNumber,
		CodecID:             codecID,
		Language:            normalizeISO639Lang(lang),
		Title:               trackName,
		CodecPrivate:        codecPrivate,
		DefaultDurationNs:   defaultDurNs,
		IsDefault:           isDefault,
		IsForced:            isForced,
	}, true
}

func classifyMKVContentEncodings(data []byte) string {
	hasEncryption := false
	hasCompression := false
	hasAnyEncoding := false
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != mkvIDContentEncoding {
			return true
		}
		hasAnyEncoding = true
		var (
			encType uint64
			sawType bool
			sawComp bool
			sawEnc  bool
		)
		if !walkEBML(payload, func(cid uint32, cp []byte) bool {
			switch cid {
			case mkvIDContentEncodingType:
				if v, ok := ebmlUint(cp); ok {
					encType = v
					sawType = true
				}
			case mkvIDContentCompression:
				sawComp = true
			case mkvIDContentEncryption:
				sawEnc = true
			}
			return true
		}) {
			return false
		}
		if sawEnc || (sawType && encType == 1) {
			hasEncryption = true
		} else if sawComp || (sawType && encType == 0) {
			hasCompression = true
		} else {
			// Matroska spec default for ContentEncodingType is 0 (Compression).
			hasCompression = true
		}
		return true
	})
	if !ok || !hasAnyEncoding || hasEncryption {
		return "mkv_encrypted"
	}
	if hasCompression {
		return "mkv_compressed_track"
	}
	return "mkv_encrypted"
}

func parseMKVMasteringMetadata(data []byte) []byte {
	var (
		rx, ry, gx, gy, bx, by, wx, wy float64
		lumMax, lumMin                 float64
		hasAny                         bool
	)
	walkEBML(data, func(id uint32, p []byte) bool {
		v, ok := ebmlFloat(p)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return true
		}
		switch id {
		case mkvIDPrimaryRX:
			rx, hasAny = v, true
		case mkvIDPrimaryRY:
			ry, hasAny = v, true
		case mkvIDPrimaryGX:
			gx, hasAny = v, true
		case mkvIDPrimaryGY:
			gy, hasAny = v, true
		case mkvIDPrimaryBX:
			bx, hasAny = v, true
		case mkvIDPrimaryBY:
			by, hasAny = v, true
		case mkvIDWhitePointX:
			wx, hasAny = v, true
		case mkvIDWhitePointY:
			wy, hasAny = v, true
		case mkvIDLuminanceMax:
			lumMax, hasAny = v, true
		case mkvIDLuminanceMin:
			lumMin, hasAny = v, true
		}
		return true
	})
	if !hasAny {
		return nil
	}
	scaleChroma := func(v float64) uint16 {
		if v <= 0 {
			return 0
		}
		scaled := math.Round(v * 50000.0)
		if scaled > math.MaxUint16 {
			return math.MaxUint16
		}
		return uint16(scaled)
	}
	scaleLum := func(v float64) uint32 {
		if v <= 0 {
			return 0
		}
		scaled := math.Round(v * 10000.0)
		if scaled > math.MaxUint32 {
			return math.MaxUint32
		}
		return uint32(scaled)
	}
	// ISO/IEC 14496-12 mdcv primary order is G, B, R (matching SMPTE ST 2086 / H.265).
	mdcv := make([]byte, 24)
	binary.BigEndian.PutUint16(mdcv[0:2], scaleChroma(gx))
	binary.BigEndian.PutUint16(mdcv[2:4], scaleChroma(gy))
	binary.BigEndian.PutUint16(mdcv[4:6], scaleChroma(bx))
	binary.BigEndian.PutUint16(mdcv[6:8], scaleChroma(by))
	binary.BigEndian.PutUint16(mdcv[8:10], scaleChroma(rx))
	binary.BigEndian.PutUint16(mdcv[10:12], scaleChroma(ry))
	binary.BigEndian.PutUint16(mdcv[12:14], scaleChroma(wx))
	binary.BigEndian.PutUint16(mdcv[14:16], scaleChroma(wy))
	binary.BigEndian.PutUint32(mdcv[16:20], scaleLum(lumMax))
	binary.BigEndian.PutUint32(mdcv[20:24], scaleLum(lumMin))
	return mdcv
}

func parseMKVBlockAddMappingDV(data []byte) (string, []byte) {
	var idType uint64
	var extra []byte
	walkEBML(data, func(id uint32, p []byte) bool {
		switch id {
		case mkvIDBlockAddIDType:
			if v, ok := ebmlUint(p); ok {
				idType = v
			}
		case mkvIDBlockAddIDExtraData:
			extra = p
		}
		return true
	})
	if len(extra) < 4 {
		return "", nil
	}
	switch idType {
	case 0x64766343: // "dvcC"
		return "dvcC", append([]byte(nil), extra...)
	case 0x64767643: // "dvvC"
		return "dvvC", append([]byte(nil), extra...)
	case 0x64767743: // "dvwC"
		return "dvwC", append([]byte(nil), extra...)
	default:
		return "", nil
	}
}

func parseMKVCuesBox(data []byte, segDataOffset, segEndOffset int64, timestampScale uint64, targetTrack uint64) ([]mkvCueEntry, error) {
	var cues []mkvCueEntry
	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != mkvIDCuePoint {
			return true
		}
		var cueTime uint64
		var hasTime bool
		var clusterPos int64 = -1
		var matchedTrack bool
		var fallbackClusterPos int64 = -1

		walkEBML(payload, func(cid uint32, cp []byte) bool {
			switch cid {
			case mkvIDCueTime:
				if v, ok := ebmlUint(cp); ok {
					cueTime = v
					hasTime = true
				}
			case mkvIDCueTrackPositions:
				var cTrack uint64
				var cPos int64 = -1
				walkEBML(cp, func(pid uint32, pp []byte) bool {
					switch pid {
					case mkvIDCueTrack:
						if v, ok := ebmlUint(pp); ok {
							cTrack = v
						}
					case mkvIDCueClusterPosition:
						if v, ok := ebmlUint(pp); ok && v <= math.MaxInt64 {
							cPos = int64(v)
						}
					}
					return true
				})
				if cPos >= 0 {
					if fallbackClusterPos < 0 {
						fallbackClusterPos = cPos
					}
					if cTrack == targetTrack {
						clusterPos = cPos
						matchedTrack = true
					}
				}
			}
			return true
		})

		if !hasTime {
			return true
		}
		if !matchedTrack {
			if targetTrack != 0 {
				return true
			}
			clusterPos = fallbackClusterPos
		}
		if clusterPos < 0 {
			return true
		}
		absOff := segDataOffset + clusterPos
		if absOff >= segEndOffset {
			return true
		}
		cues = append(cues, mkvCueEntry{
			cueTime:       int64(cueTime),
			timeMS:        mkvTimeToMS(int64(cueTime), timestampScale),
			clusterOffset: absOff,
		})
		return true
	})
	if !ok {
		return nil, ErrFallback{Reason: "mkv_invalid_cues"}
	}
	if len(cues) == 0 {
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}

	sort.Slice(cues, func(i, j int) bool {
		if cues[i].cueTime != cues[j].cueTime {
			return cues[i].cueTime < cues[j].cueTime
		}
		return cues[i].clusterOffset < cues[j].clusterOffset
	})

	dedup := cues[:0]
	for _, c := range cues {
		if len(dedup) > 0 && dedup[len(dedup)-1].clusterOffset == c.clusterOffset {
			continue
		}
		dedup = append(dedup, c)
	}
	return dedup, nil
}

// DecodeMKVBlock decodes an MKV SimpleBlock (0xA3) or Block (0xA1) payload,
// supporting all 4 Matroska lacing modes: None, Xiph, Fixed-size, and EBML signed-delta.
func DecodeMKVBlock(block []byte, isSimpleBlock bool) (MKVDecodedBlock, error) {
	tNum, tLen, unknown, ok := readEBMLSize(block, 0)
	if !ok || unknown || tNum <= 0 || tLen+3 > len(block) {
		return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	relTS := int16(binary.BigEndian.Uint16(block[tLen : tLen+2]))
	flags := block[tLen+2]
	lacing := MKVLacingMode((flags >> 1) & 0x03)
	keyframe := isSimpleBlock && (flags&0x80) != 0

	pos := tLen + 3
	out := MKVDecodedBlock{
		TrackNumber: uint64(tNum),
		RelativeTS:  relTS,
		Keyframe:    keyframe,
		Lacing:      lacing,
	}

	switch lacing {
	case MKVLacingNone:
		out.Frames = [][]byte{block[pos:]}
		return out, nil

	case MKVLacingXiph:
		if pos >= len(block) {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
		}
		numFrames := int(block[pos]) + 1
		pos++
		sizes := make([]int, numFrames)
		totalPrefix := 0
		for i := 0; i < numFrames-1; i++ {
			sz := 0
			for {
				if pos >= len(block) {
					return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
				}
				b := int(block[pos])
				pos++
				sz += b
				if b < 0xFF {
					break
				}
			}
			sizes[i] = sz
			totalPrefix += sz
		}
		rem := len(block) - pos
		if totalPrefix > rem {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_xiph_lacing"}
		}
		sizes[numFrames-1] = rem - totalPrefix
		frames := make([][]byte, numFrames)
		for i, sz := range sizes {
			frames[i] = block[pos : pos+sz]
			pos += sz
		}
		out.Frames = frames
		return out, nil

	case MKVLacingFixed:
		if pos >= len(block) {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_fixed_lacing"}
		}
		numFrames := int(block[pos]) + 1
		pos++
		rem := len(block) - pos
		if rem%numFrames != 0 {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_fixed_lacing"}
		}
		frameSize := rem / numFrames
		frames := make([][]byte, numFrames)
		for i := 0; i < numFrames; i++ {
			frames[i] = block[pos : pos+frameSize]
			pos += frameSize
		}
		out.Frames = frames
		return out, nil

	case MKVLacingEBML:
		if pos >= len(block) {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_ebml_lacing"}
		}
		numFrames := int(block[pos]) + 1
		pos++
		sizes := make([]int, numFrames)

		firstSz, nBytes, unk, ok := readEBMLSize(block, pos)
		if !ok || unk || firstSz < 0 {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		pos += nBytes
		sizes[0] = int(firstSz)
		prevSz := firstSz
		totalPrefix := int64(firstSz)

		for i := 1; i < numFrames-1; i++ {
			delta, dBytes, ok := readEBMLSignedVINT(block, pos)
			if !ok {
				return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
			}
			pos += dBytes
			curSz := prevSz + delta
			if curSz < 0 {
				return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_negative_ebml_lacing_size"}
			}
			sizes[i] = int(curSz)
			prevSz = curSz
			totalPrefix += curSz
		}

		rem := int64(len(block) - pos)
		if totalPrefix > rem {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		sizes[numFrames-1] = int(rem - totalPrefix)
		frames := make([][]byte, numFrames)
		for i, sz := range sizes {
			frames[i] = block[pos : pos+sz]
			pos += sz
		}
		out.Frames = frames
		return out, nil

	default:
		return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_unknown_lacing"}
	}
}

func readEBMLSignedVINT(data []byte, pos int) (val int64, length int, ok bool) {
	u, n, _, ok := readEBMLSize(data, pos)
	if !ok || n < 1 || n > 8 {
		return 0, 0, false
	}
	first := data[pos]
	mask := byte(0x80) >> (n - 1)
	raw := uint64(first & (mask - 1))
	for i := 1; i < n; i++ {
		raw = (raw << 8) | uint64(data[pos+i])
	}
	_ = u
	bias := (uint64(1) << (7*uint(n) - 1)) - 1
	return int64(raw) - int64(bias), n, true
}

func populateMKVAudioConfigFromCluster(r io.ReaderAt, segEndOffset, clusterOff int64, audio *mkvTrackInfo) error {
	if clusterOff < 0 || clusterOff >= segEndOffset {
		return ErrFallback{Reason: "mkv_missing_audio_frame"}
	}
	readLen := min(segEndOffset-clusterOff, 256<<10)
	buf := make([]byte, readLen)
	if _, err := readFullAt(r, buf, clusterOff); err != nil {
		return ErrFallback{Reason: "mkv_read_cluster_failed"}
	}
	id, _, hdrLen, _, ok := readEBMLHeader(buf, 0)
	if !ok || id != mkvIDCluster {
		return ErrFallback{Reason: "mkv_invalid_cluster"}
	}
	var firstFrame []byte
	pos := hdrLen
	for pos < len(buf) && firstFrame == nil {
		cid, csz, chl, cunk, ok := readEBMLHeader(buf, pos)
		if !ok || cunk || csz < 0 {
			break
		}
		pStart := pos + chl
		pEnd := pStart + int(csz)
		if pEnd > len(buf) {
			break
		}
		switch cid {
		case mkvIDSimpleBlock:
			if blk, err := DecodeMKVBlock(buf[pStart:pEnd], true); err == nil && blk.TrackNumber == audio.trackNumber && len(blk.Frames) > 0 {
				firstFrame = blk.Frames[0]
			}
		case mkvIDBlockGroup:
			walkEBML(buf[pStart:pEnd], func(bid uint32, bp []byte) bool {
				if bid == mkvIDBlock && firstFrame == nil {
					if blk, err := DecodeMKVBlock(bp, false); err == nil && blk.TrackNumber == audio.trackNumber && len(blk.Frames) > 0 {
						firstFrame = blk.Frames[0]
					}
				}
				return true
			})
		}
		pos = pEnd
	}
	if len(firstFrame) == 0 {
		return ErrFallback{Reason: "mkv_missing_audio_frame"}
	}
	switch audio.cfg.Codec {
	case CodecAC3:
		dac3, sr, ch, err := synthesizeDAC3FromFrame(firstFrame)
		if err != nil {
			return err
		}
		audio.cfg.CodecConfig = dac3
		audio.cfg.SampleRate = sr
		audio.cfg.Timescale = sr
		audio.cfg.Channels = ch
	case CodecEAC3:
		dec3, sr, ch, err := synthesizeDEC3FromFrame(firstFrame)
		if err != nil {
			return err
		}
		audio.cfg.CodecConfig = dec3
		audio.cfg.SampleRate = sr
		audio.cfg.Timescale = sr
		audio.cfg.Channels = ch
	}
	audio.needFrameConfig = false
	return nil
}

type mkvRawVideoFrame struct {
	ptsMS int64
	ptsTS int64
	isKey bool
	data  []byte
}

type mkvRawAudioFrame struct {
	ptsNs int64
	ptsMS int64
	durNs int64
	data  []byte
}

type mkvVideoSliceState int

const (
	mkvVideoBeforeStart mkvVideoSliceState = iota
	mkvVideoCollecting
	mkvVideoDone
)

func (idx *Index) readMKVSegment(r io.ReaderAt, seg SegmentSpec) ([]SegmentTrack, error) {
	m := idx.mkv
	if m == nil || len(m.cues) == 0 {
		return nil, ErrFallback{Reason: "mkv_not_indexed"}
	}

	startCue := 0
	if seg.StartCueIndex > 0 && seg.StartCueIndex < len(m.cues) {
		startCue = seg.StartCueIndex
	} else if seg.StartCueIndex == 0 && seg.EndCueIndex > 0 {
		startCue = 0
	} else {
		pos := sort.Search(len(m.cues), func(i int) bool {
			return m.cues[i].timeMS > seg.StartMS
		}) - 1
		if pos > 0 {
			startCue = pos
		}
	}

	isLastSeg := (seg.EndCueIndex > 0 && seg.EndCueIndex >= len(m.cues)) ||
		(seg.EndCueIndex == 0 && seg.EndMS >= idx.DurationMS)

	endCue := len(m.cues)
	if !isLastSeg {
		if seg.EndCueIndex > startCue && seg.EndCueIndex < len(m.cues) {
			endCue = seg.EndCueIndex
		} else {
			cand := sort.Search(len(m.cues), func(i int) bool {
				return m.cues[i].timeMS >= seg.EndMS
			})
			if cand <= startCue && startCue+1 < len(m.cues) {
				cand = startCue + 1
			}
			if cand < len(m.cues) {
				endCue = cand
			} else {
				isLastSeg = true
			}
		}
	}

	startClusterOffset := m.cues[startCue].clusterOffset
	endClusterOffset := m.segEndOffset
	if !isLastSeg && endCue < len(m.cues) {
		endClusterOffset = m.cues[endCue].clusterOffset
	}

	scanStartCue := startCue
	if m.audio != nil && scanStartCue > 0 {
		scanStartCue--
	}

	scanEndOffset := m.segEndOffset
	if !isLastSeg && endCue+1 < len(m.cues) {
		scanEndOffset = m.cues[endCue+1].clusterOffset
	}

	var videoFrames []mkvRawVideoFrame
	var audioFrames []mkvRawAudioFrame
	videoState := mkvVideoBeforeStart

	const postEndMarginMS = 2 * MillisecondsPerSecond

	onClusterTS := func(clusterTS int64) bool {
		return !isLastSeg && (m.video == nil || videoState == mkvVideoDone) &&
			mkvTimeToMS(clusterTS, m.timestampScale) > seg.EndMS+postEndMarginMS
	}
	onBlock := func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) bool {
		m.collectBlockFrames(blk, clusterTS, blockDur, clusterOffset, startClusterOffset, endClusterOffset, seg, isLastSeg, &videoState, &videoFrames, &audioFrames)
		return m.audio == nil && videoState == mkvVideoDone
	}

	for cueIdx := scanStartCue; cueIdx < len(m.cues); cueIdx++ {
		spanStart := m.cues[cueIdx].clusterOffset
		if spanStart >= scanEndOffset {
			break
		}
		spanEnd := m.segEndOffset
		if cueIdx+1 < len(m.cues) && m.cues[cueIdx+1].clusterOffset > spanStart {
			spanEnd = m.cues[cueIdx+1].clusterOffset
		}
		if spanEnd > scanEndOffset {
			spanEnd = scanEndOffset
		}
		if spanEnd <= spanStart {
			continue
		}
		stopped, err := walkMKVClusterSpan(r, spanStart, spanEnd, m.segEndOffset, onClusterTS, onBlock)
		if err != nil {
			return nil, err
		}
		if stopped || (m.audio == nil && videoState == mkvVideoDone) {
			break
		}
	}

	tracks := make([]SegmentTrack, 0, 2)

	if m.video != nil && len(videoFrames) > 0 {
		vTrack, err := buildMKVVideoSegmentTrack(m.video, videoFrames, seg, isLastSeg, m.videoReorderShift)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, vTrack)
	}

	if m.audio != nil && len(audioFrames) > 0 {
		aTrack, err := buildMKVAudioSegmentTrack(m.audio, audioFrames)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, aTrack)
	}

	if len(tracks) == 0 {
		return nil, ErrFallback{Reason: "segment_empty"}
	}
	return tracks, nil
}

func decodeMKVBlockGroupPayload(buf []byte) (blk MKVDecodedBlock, blockDur uint64, hasBlock bool, err error) {
	var blockPayload []byte
	hasRef := false
	walkEBML(buf, func(bid uint32, bp []byte) bool {
		switch bid {
		case mkvIDBlock:
			blockPayload = bp
		case mkvIDBlockDuration:
			if v, ok := ebmlUint(bp); ok {
				blockDur = v
			}
		case mkvIDReferenceBlock:
			hasRef = true
		}
		return true
	})
	if len(blockPayload) == 0 {
		return MKVDecodedBlock{}, 0, false, nil
	}
	blk, err = DecodeMKVBlock(blockPayload, false)
	if err != nil {
		return MKVDecodedBlock{}, 0, false, err
	}
	blk.Keyframe = !hasRef
	return blk, blockDur, true, nil
}

// walkMKVClusterSpan walks all Matroska Cluster blocks within [spanStart, spanEnd).
// Spans <= mkvClusterSingleReadCap are read in a single ReaderAt call to maximize
// MKV cluster LRU cache hit rate across video, audio, and subtitle readers.
// Larger spans (including >32 MiB 4K REMUX clusters) are streamed element-by-element.
func walkMKVClusterSpan(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset int64,
	onClusterTS func(clusterTS int64) (stop bool),
	onBlock func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) (stop bool),
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	if spanLen > mkvClusterSingleReadCap {
		return walkMKVClusterSpanStreaming(r, spanStart, spanEnd, onClusterTS, onBlock)
	}

	spanBuf := make([]byte, spanLen)
	if _, err := readFullAt(r, spanBuf, spanStart); err != nil {
		return false, err
	}

	pos := 0
	for pos < len(spanBuf) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(spanBuf, pos)
		if !ok {
			break
		}
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 && int64(pos+hdrLen)+elSize <= int64(len(spanBuf)) {
				pos += hdrLen + int(elSize)
				continue
			}
			break
		}
		clusterOffset := spanStart + int64(pos)
		pStart := pos + hdrLen
		var clusterPayload []byte
		if !unknown && elSize >= 0 {
			if elSize > MaxMKVClusterBytes {
				return false, ErrFallback{Reason: "mkv_cluster_too_large"}
			}
			if int64(pStart)+elSize > int64(len(spanBuf)) {
				streamEnd := min(segEndOffset, clusterOffset+int64(hdrLen)+elSize)
				return walkMKVClusterSpanStreaming(r, clusterOffset, streamEnd, onClusterTS, onBlock)
			}
			clusterPayload = spanBuf[pStart : pStart+int(elSize)]
			pos = pStart + int(elSize)
		} else {
			clusterPayload = spanBuf[pStart:]
			pos = len(spanBuf)
		}
		stopped, err := walkMKVClusterPayload(clusterPayload, clusterOffset, onClusterTS, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
	}
	return false, nil
}

func walkMKVClusterPayload(
	payload []byte,
	clusterOffset int64,
	onClusterTS func(int64) bool,
	onBlock func(MKVDecodedBlock, int64, uint64, int64) bool,
) (bool, error) {
	var (
		clusterTS    int64
		hasClusterTS bool
	)
	for pos := 0; pos < len(payload); {
		id, elSize, hdrLen, unknown, ok := readEBMLHeader(payload, pos)
		if !ok || unknown || elSize < 0 || isMKVTopLevelID(id) {
			break
		}
		pStart := pos + hdrLen
		pEnd := pStart + int(elSize)
		if pEnd > len(payload) {
			break
		}
		stopped, err := dispatchMKVClusterChild(id, payload[pStart:pEnd], clusterOffset, &clusterTS, &hasClusterTS, onClusterTS, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
		pos = pEnd
	}
	return false, nil
}

func walkMKVClusterSpanStreaming(
	r io.ReaderAt,
	spanStart, spanEnd int64,
	onClusterTS func(int64) bool,
	onBlock func(MKVDecodedBlock, int64, uint64, int64) bool,
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	br := bufio.NewReaderSize(io.NewSectionReader(r, spanStart, spanLen), 256<<10)

	var (
		relOff         int64
		hasPending     bool
		pendingID      uint32
		pendingSize    int64
		pendingUnknown bool
		pendingOff     int64
	)
	for relOff < spanLen || hasPending {
		var (
			elID          uint32
			elSize        int64
			unknown       bool
			clusterOffset int64
		)
		if hasPending {
			elID, elSize, unknown, clusterOffset = pendingID, pendingSize, pendingUnknown, pendingOff
			hasPending = false
		} else {
			var hdrLen int
			var ok bool
			clusterOffset = spanStart + relOff
			elID, elSize, hdrLen, unknown, ok = readEBMLHeaderFromBufio(br)
			if !ok {
				break
			}
			relOff += int64(hdrLen)
		}
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 {
				if err := discardN(br, elSize); err != nil {
					break
				}
				relOff += elSize
				continue
			}
			break
		}
		if !unknown && elSize > MaxMKVClusterBytes {
			return false, ErrFallback{Reason: "mkv_cluster_too_large"}
		}

		var (
			consumed     int64
			clusterTS    int64
			hasClusterTS bool
		)
		for unknown || consumed < elSize {
			if relOff >= spanLen {
				break
			}
			childOff := spanStart + relOff
			cid, csz, chl, cunk, ok := readEBMLHeaderFromBufio(br)
			if !ok {
				break
			}
			relOff += int64(chl)
			if isMKVTopLevelID(cid) {
				hasPending, pendingID, pendingSize, pendingUnknown, pendingOff = true, cid, csz, cunk, childOff
				break
			}
			consumed += int64(chl)
			if cunk || csz < 0 || (!unknown && consumed+csz > elSize) {
				break
			}
			switch cid {
			case mkvIDClusterTimestamp, mkvIDSimpleBlock, mkvIDBlockGroup, mkvIDBlock:
				if csz > MaxMKVBlockBytes {
					return false, ErrFallback{Reason: "mkv_block_too_large"}
				}
				buf := make([]byte, csz)
				if _, err := io.ReadFull(br, buf); err != nil {
					return false, err
				}
				relOff += csz
				consumed += csz
				stopped, err := dispatchMKVClusterChild(cid, buf, clusterOffset, &clusterTS, &hasClusterTS, onClusterTS, onBlock)
				if err != nil || stopped {
					return stopped, err
				}
			default:
				if err := discardN(br, csz); err != nil {
					return false, err
				}
				relOff += csz
				consumed += csz
			}
		}
	}
	return false, nil
}

func dispatchMKVClusterChild(
	id uint32,
	buf []byte,
	clusterOffset int64,
	clusterTS *int64,
	hasClusterTS *bool,
	onClusterTS func(int64) bool,
	onBlock func(MKVDecodedBlock, int64, uint64, int64) bool,
) (bool, error) {
	switch id {
	case mkvIDClusterTimestamp:
		if v, ok := ebmlUint(buf); ok && v <= math.MaxInt64 {
			*clusterTS = int64(v)
			*hasClusterTS = true
			if onClusterTS != nil && onClusterTS(*clusterTS) {
				return true, nil
			}
		}
	case mkvIDSimpleBlock:
		if *hasClusterTS {
			blk, err := DecodeMKVBlock(buf, true)
			if err != nil {
				return false, err
			}
			if onBlock(blk, *clusterTS, 0, clusterOffset) {
				return true, nil
			}
		}
	case mkvIDBlockGroup:
		if *hasClusterTS {
			blk, blockDur, ok, err := decodeMKVBlockGroupPayload(buf)
			if err != nil {
				return false, err
			}
			if ok && onBlock(blk, *clusterTS, blockDur, clusterOffset) {
				return true, nil
			}
		}
	case mkvIDBlock:
		if *hasClusterTS {
			blk, err := DecodeMKVBlock(buf, false)
			if err != nil {
				return false, err
			}
			if onBlock(blk, *clusterTS, 0, clusterOffset) {
				return true, nil
			}
		}
	}
	return false, nil
}

func isMKVTopLevelID(id uint32) bool {
	switch id {
	case mkvIDCluster, mkvIDCues, mkvIDTags, mkvIDChapters, mkvIDAttachments, mkvIDSeekHead, mkvIDInfo, mkvIDTracks:
		return true
	}
	return false
}

func (m *mkvIndex) collectBlockFrames(
	blk MKVDecodedBlock,
	clusterTS int64,
	blockDur uint64,
	clusterOffset int64,
	startClusterOffset int64,
	endClusterOffset int64,
	seg SegmentSpec,
	isLastSeg bool,
	videoState *mkvVideoSliceState,
	videoOut *[]mkvRawVideoFrame,
	audioOut *[]mkvRawAudioFrame,
) {
	blockTS := clusterTS + int64(blk.RelativeTS)

	if m.video != nil && blk.TrackNumber == m.video.trackNumber {
		// Slice video by GOP / decode-order cluster boundaries rather than PTS
		// window filtering so open-GOP leading B-frames and boundary frames keep
		// their decode references intact.
		if *videoState == mkvVideoDone || clusterOffset < startClusterOffset {
			return
		}
		vTS := int64(m.video.cfg.Timescale)
		frameDurNs := int64(m.video.defaultDurNs)
		if blockDur > 0 && len(blk.Frames) > 0 {
			frameDurNs = int64(blockDur*m.timestampScale) / int64(len(blk.Frames))
		}
		baseNs := blockTS * int64(m.timestampScale)
		for i, frame := range blk.Frames {
			isKey := blk.Keyframe && i == 0
			if *videoState == mkvVideoBeforeStart {
				if !isKey {
					continue
				}
				*videoState = mkvVideoCollecting
			} else if !isLastSeg && clusterOffset >= endClusterOffset && isKey {
				*videoState = mkvVideoDone
				return
			}
			ptsNs := baseNs + int64(i)*frameDurNs
			ptsMS := nsToMS(ptsNs)
			*videoOut = append(*videoOut, mkvRawVideoFrame{
				ptsMS: ptsMS,
				ptsTS: rescaleInt64(ptsNs, vTS, 1_000_000_000),
				isKey: isKey,
				data:  frame,
			})
		}
		return
	}

	if m.audio != nil && blk.TrackNumber == m.audio.trackNumber {
		baseNs := blockTS * int64(m.timestampScale)
		defaultFrameDurNs := inferMKVAudioFrameDurationNs(m.audio, blockDur, m.timestampScale, len(blk.Frames))
		curNs := baseNs
		for _, frame := range blk.Frames {
			fDurNs := defaultFrameDurNs
			if m.audio.cfg.Codec == CodecOpus && blockDur == 0 {
				if opusNs := opusPacketDurationNs(frame); opusNs > 0 {
					fDurNs = opusNs
				}
			}
			ptsMS := nsToMS(curNs)
			if ptsMS >= seg.StartMS && (isLastSeg || ptsMS < seg.EndMS) {
				*audioOut = append(*audioOut, mkvRawAudioFrame{
					ptsNs: curNs,
					ptsMS: ptsMS,
					durNs: fDurNs,
					data:  frame,
				})
			}
			curNs += fDurNs
		}
	}
}

func inferMKVAudioFrameDurationNs(audio *mkvTrackInfo, blockDur, timestampScale uint64, numFrames int) int64 {
	if blockDur > 0 && numFrames > 0 {
		return int64(blockDur*timestampScale) / int64(numFrames)
	}
	if audio.defaultDurNs > 0 {
		return int64(audio.defaultDurNs)
	}
	sr := int64(audio.cfg.SampleRate)
	if sr <= 0 {
		sr = 48000
	}
	switch audio.cfg.Codec {
	case CodecAAC:
		return rescaleInt64(1024, 1_000_000_000, sr)
	case CodecOpus:
		return 20_000_000
	case CodecAC3, CodecEAC3:
		return rescaleInt64(1536, 1_000_000_000, sr)
	case CodecFLAC:
		return rescaleInt64(4096, 1_000_000_000, sr)
	default:
		return rescaleInt64(1024, 1_000_000_000, sr)
	}
}

func opusPacketDurationNs(pkt []byte) int64 {
	if len(pkt) == 0 {
		return 0
	}
	toc := pkt[0]
	config := toc >> 3
	code := toc & 0x03

	var frameNs int64
	switch {
	case config < 12:
		switch config & 0x03 {
		case 0:
			frameNs = 10_000_000
		case 1:
			frameNs = 20_000_000
		case 2:
			frameNs = 40_000_000
		case 3:
			frameNs = 60_000_000
		}
	case config < 16:
		if (config & 0x01) == 0 {
			frameNs = 10_000_000
		} else {
			frameNs = 20_000_000
		}
	default:
		switch config & 0x03 {
		case 0:
			frameNs = 2_500_000
		case 1:
			frameNs = 5_000_000
		case 2:
			frameNs = 10_000_000
		case 3:
			frameNs = 20_000_000
		}
	}

	var frameCount int64
	switch code {
	case 0:
		frameCount = 1
	case 1, 2:
		frameCount = 2
	case 3:
		if len(pkt) < 2 {
			return 0
		}
		frameCount = int64(pkt[1] & 0x3F)
		if frameCount == 0 {
			return 0
		}
	}
	return frameNs * frameCount
}

// computeMKVGOPReorder ranks decode-order PTS values in a single GOP to compute
// raw monotonically sorted DTS values (optional dst), maximum B-frame reorder
// displacement in frames, and maximum DTS-minus-PTS shift in timescale units.
func computeMKVGOPReorder(pts []int64, rawDTSDst []int64) (maxReorder int, maxShift int64) {
	n := len(pts)
	ordered := true
	for i := 1; i < n; i++ {
		if pts[i] < pts[i-1] {
			ordered = false
			break
		}
	}
	if ordered {
		if rawDTSDst != nil {
			copy(rawDTSDst, pts)
		}
		return 0, 0
	}
	type ptsRank struct {
		pts     int64
		origIdx int
	}
	ranked := make([]ptsRank, n)
	for i, p := range pts {
		ranked[i] = ptsRank{pts: p, origIdx: i}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].pts < ranked[j].pts })
	for r, pr := range ranked {
		disp := r - pr.origIdx
		if disp < 0 {
			disp = -disp
		}
		if disp > maxReorder {
			maxReorder = disp
		}
		d := ranked[r].pts
		if rawDTSDst != nil {
			rawDTSDst[r] = d
		}
		if d-pts[r] > maxShift {
			maxShift = d - pts[r]
		}
	}
	return maxReorder, maxShift
}

func buildMKVVideoSegmentTrack(video *mkvTrackInfo, frames []mkvRawVideoFrame, seg SegmentSpec, isLastSeg bool, globalReorderShift int64) (SegmentTrack, error) {
	n := len(frames)
	vTS := int64(video.cfg.Timescale)
	defaultDurTS := uint32(0)
	if video.defaultDurNs > 0 {
		defaultDurTS = uint32(rescaleInt64(int64(video.defaultDurNs), vTS, 1_000_000_000))
	}

	type gopRange struct{ start, end int }
	var gops []gopRange
	gStart := 0
	for i := 1; i < n; i++ {
		if frames[i].isKey {
			gops = append(gops, gopRange{gStart, i})
			gStart = i
		}
	}
	gops = append(gops, gopRange{gStart, n})

	pts := make([]int64, n)
	for i, f := range frames {
		pts[i] = max(int64(0), f.ptsTS)
	}

	rawDTS := make([]int64, n)
	var segReorderShift int64
	for _, g := range gops {
		maxReorder, gopShift := computeMKVGOPReorder(pts[g.start:g.end], rawDTS[g.start:g.end])
		if maxReorder > MaxMKVReorderDepth {
			return SegmentTrack{}, ErrFallback{Reason: "mkv_bframe_reorder"}
		}
		if gopShift > segReorderShift {
			segReorderShift = gopShift
		}
	}

	// Use the global full-file reorder shift across every segment so segments with
	// varying B-frame pyramid depths share one consistent DTS shift and never produce
	// cross-segment tfdt overlaps.
	effectiveShift := max(globalReorderShift, segReorderShift)

	// Shift DTS earlier by effectiveShift so DTS <= PTS (CTS >= 0) holds for every
	// frame without negative trun composition offsets or edit lists, clamping near
	// zero only when a leading GOP's shifted DTS would become negative.
	dts := make([]int64, n)
	cts := make([]int32, n)
	for i := 0; i < n; i++ {
		d := rawDTS[i] - effectiveShift
		if i == 0 {
			if d < 0 {
				d = 0
			}
		} else if d <= dts[i-1] {
			if dts[i-1]+1 <= pts[i] {
				d = dts[i-1] + 1
			} else {
				d = pts[i]
			}
		}
		if d > pts[i] {
			d = pts[i]
		}
		dts[i] = d
		cts[i] = int32(pts[i] - d)
	}

	dur := make([]uint32, n)
	segEndTS := rescaleInt64(seg.EndMS, vTS, MillisecondsPerSecond)
	for i := 0; i < n; i++ {
		if i+1 < n && dts[i+1] > dts[i] {
			dur[i] = uint32(dts[i+1] - dts[i])
		} else if i == n-1 {
			if effectiveShift > 0 {
				if !isLastSeg && segEndTS-effectiveShift > dts[i] && (defaultDurTS == 0 || segEndTS-effectiveShift-dts[i] <= int64(defaultDurTS)*2) {
					dur[i] = uint32(segEndTS - effectiveShift - dts[i])
				} else if defaultDurTS > 0 {
					dur[i] = defaultDurTS
				} else if i > 0 && dur[i-1] > 0 {
					dur[i] = dur[i-1]
				} else if !isLastSeg && segEndTS-effectiveShift > dts[i] {
					dur[i] = uint32(segEndTS - effectiveShift - dts[i])
				} else {
					dur[i] = 1
				}
			} else {
				if !isLastSeg && segEndTS > dts[i] && (defaultDurTS == 0 || segEndTS-dts[i] <= int64(defaultDurTS)*2) {
					dur[i] = uint32(segEndTS - dts[i])
				} else if defaultDurTS > 0 {
					dur[i] = defaultDurTS
				} else if i > 0 && dur[i-1] > 0 {
					dur[i] = dur[i-1]
				} else {
					dur[i] = 1
				}
			}
		} else if defaultDurTS > 0 {
			dur[i] = defaultDurTS
		} else if i > 0 && dur[i-1] > 0 {
			dur[i] = dur[i-1]
		} else {
			dur[i] = 1
		}
	}

	samples := make([]Sample, n)
	for i, f := range frames {
		norm, err := NormalizeSample(video.cfg, f.data)
		if err != nil {
			return SegmentTrack{}, err
		}
		samples[i] = Sample{
			Data:      norm,
			Duration:  dur[i],
			CTSOffset: cts[i],
			IsSync:    f.isKey,
		}
	}

	baseDTS := dts[0]
	if baseDTS < 0 {
		baseDTS = 0
	}
	return SegmentTrack{
		TrackID:             video.cfg.TrackID,
		Codec:               video.cfg.Codec,
		BaseMediaDecodeTime: uint64(baseDTS),
		Samples:             samples,
	}, nil
}

func buildMKVAudioSegmentTrack(audio *mkvTrackInfo, frames []mkvRawAudioFrame) (SegmentTrack, error) {
	n := len(frames)
	aTS := int64(audio.cfg.Timescale)

	timestamps := make([]int64, n)
	for i, f := range frames {
		timestamps[i] = rescaleInt64(f.ptsNs, aTS, 1_000_000_000)
		if timestamps[i] < 0 {
			timestamps[i] = 0
		}
	}

	samples := make([]Sample, n)
	for i, f := range frames {
		norm, err := NormalizeSample(audio.cfg, f.data)
		if err != nil {
			return SegmentTrack{}, err
		}
		var dur uint32
		if i+1 < n && timestamps[i+1] > timestamps[i] {
			dur = uint32(timestamps[i+1] - timestamps[i])
		} else if f.durNs > 0 {
			dur = uint32(rescaleInt64(f.durNs, aTS, 1_000_000_000))
		}
		if dur == 0 {
			if i > 0 && samples[i-1].Duration > 0 {
				dur = samples[i-1].Duration
			} else {
				dur = 1024
			}
		}
		samples[i] = Sample{
			Data:     norm,
			Duration: dur,
			IsSync:   true,
		}
	}

	return SegmentTrack{
		TrackID:             audio.cfg.TrackID,
		Codec:               audio.cfg.Codec,
		BaseMediaDecodeTime: uint64(timestamps[0]),
		Samples:             samples,
	}, nil
}

func mkvTimeToMS(mkvTime int64, timestampScale uint64) int64 {
	return rescaleInt64(mkvTime, int64(timestampScale), 1_000_000)
}

func mkvTimeToTimescale(mkvTime int64, timestampScale uint64, timescale int64) int64 {
	return rescaleInt64(mkvTime*int64(timestampScale), timescale, 1_000_000_000)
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

func readEBMLHeaderAt(r io.ReaderAt, limit int64, window []byte, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	if offset < 0 || offset >= limit {
		return 0, 0, 0, false, false
	}
	if len(window) > 0 && offset+16 <= int64(len(window)) {
		return readEBMLHeader(window, int(offset))
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return 0, 0, 0, false, false
	}
	return readEBMLHeader(tmp[:n], 0)
}

func readWindowOrReader(r io.ReaderAt, window []byte, offset, size, maxCap int64) ([]byte, bool) {
	if size < 0 || size > maxCap {
		return nil, false
	}
	if len(window) > 0 && offset >= 0 && offset+size <= int64(len(window)) {
		return window[offset : offset+size], true
	}
	out := make([]byte, size)
	if _, err := readFullAt(r, out, offset); err != nil {
		return nil, false
	}
	return out, true
}

func readEBMLElementPayloadAt(r io.ReaderAt, limit, offset int64, expectedID uint32, maxCap int64) ([]byte, error) {
	if offset < 0 || offset >= limit {
		return nil, ErrFallback{Reason: "mkv_seek_out_of_range"}
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return nil, ErrFallback{Reason: "mkv_seek_read_failed"}
	}
	id, size, hdrLen, unknown, ok := readEBMLHeader(tmp[:n], 0)
	if !ok || id != expectedID || unknown || size < 0 {
		return nil, ErrFallback{Reason: "mkv_seek_mismatch"}
	}
	if size > maxCap {
		if expectedID == mkvIDCues {
			return nil, ErrFallback{Reason: "mkv_cues_too_large"}
		}
		return nil, ErrFallback{Reason: "mkv_element_too_large"}
	}
	if offset+int64(hdrLen)+size > limit {
		return nil, ErrFallback{Reason: "mkv_seek_truncated"}
	}
	out := make([]byte, size)
	if _, err := readFullAt(r, out, offset+int64(hdrLen)); err != nil {
		return nil, ErrFallback{Reason: "mkv_seek_read_failed"}
	}
	return out, nil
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
		allOnes = (allOnes << 8) | 0xFF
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

func readEBMLHeaderFromBufio(br *bufio.Reader) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	b0, err := br.ReadByte()
	if err != nil || b0 == 0 {
		return 0, 0, 0, false, false
	}
	mask := byte(0x80)
	idLen := 1
	for idLen <= 4 && (b0&mask) == 0 {
		mask >>= 1
		idLen++
	}
	if idLen > 4 {
		return 0, 0, 0, false, false
	}
	id = uint32(b0)
	for i := 1; i < idLen; i++ {
		b, err := br.ReadByte()
		if err != nil {
			return 0, 0, 0, false, false
		}
		id = (id << 8) | uint32(b)
	}

	s0, err := br.ReadByte()
	if err != nil || s0 == 0 {
		return 0, 0, 0, false, false
	}
	smask := byte(0x80)
	sizeLen := 1
	for sizeLen <= 8 && (s0&smask) == 0 {
		smask >>= 1
		sizeLen++
	}
	if sizeLen > 8 {
		return 0, 0, 0, false, false
	}
	val := uint64(s0 & (smask - 1))
	allOnes := uint64(smask - 1)
	for i := 1; i < sizeLen; i++ {
		b, err := br.ReadByte()
		if err != nil {
			return 0, 0, 0, false, false
		}
		val = (val << 8) | uint64(b)
		allOnes = (allOnes << 8) | 0xFF
	}
	if val == allOnes {
		return id, -1, idLen + sizeLen, true, true
	}
	if val > math.MaxInt64 {
		return 0, 0, 0, false, false
	}
	return id, int64(val), idLen + sizeLen, false, true
}

func discardN(br *bufio.Reader, n int64) error {
	if n <= 0 {
		return nil
	}
	_, err := io.CopyN(io.Discard, br, n)
	return err
}

func appendEBMLID(dst []byte, id uint32) []byte {
	switch {
	case id <= 0xFF:
		return append(dst, byte(id))
	case id <= 0xFFFF:
		return append(dst, byte(id>>8), byte(id))
	case id <= 0xFFFFFF:
		return append(dst, byte(id>>16), byte(id>>8), byte(id))
	default:
		return append(dst, byte(id>>24), byte(id>>16), byte(id>>8), byte(id))
	}
}

func appendEBMLSize(dst []byte, size uint64) []byte {
	for n := uint(1); n <= 8; n++ {
		// Maximum representable known size in n bytes is (1 << (7*n)) - 2
		// (all-ones is reserved for unknown size).
		maxKnown := (uint64(1) << (7 * n)) - 2
		if size <= maxKnown {
			var tmp [8]byte
			for i := int(n) - 1; i >= 0; i-- {
				tmp[i] = byte(size & 0xFF)
				size >>= 8
			}
			tmp[0] |= byte(0x80) >> (n - 1)
			return append(dst, tmp[:n]...)
		}
	}
	// Fallback 8-byte unknown size marker if >= 2^56-1.
	return append(dst, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
}

func appendEBMLElement(dst []byte, id uint32, payload []byte) []byte {
	dst = appendEBMLID(dst, id)
	dst = appendEBMLSize(dst, uint64(len(payload)))
	return append(dst, payload...)
}

// buildMKVRawHeader synthesizes a self-contained Matroska stream header prefix:
// original EBML Header + unknown-size Segment header + Info + Tracks.
// SeekHead and Cues are intentionally omitted so raw sliced Cluster windows
// stream cleanly over non-seekable pipes (pipe:0) with all tracks preserved verbatim.
func buildMKVRawHeader(ebmlHeaderRaw, infoPayload, tracksPayload []byte) []byte {
	out := make([]byte, 0, len(ebmlHeaderRaw)+12+len(infoPayload)+len(tracksPayload)+32)
	out = append(out, ebmlHeaderRaw...)
	// Segment ID (0x18538067) + 8-byte EBML unknown size (RFC 8794 Section 6.2).
	out = append(out, 0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	out = appendEBMLElement(out, mkvIDInfo, infoPayload)
	out = appendEBMLElement(out, mkvIDTracks, tracksPayload)
	return out
}

// computeMKVGlobalVideoReorder inspects video block PTS ordering across cues
// (every cue when <= 32 cues, or 32 evenly distributed cues on long files) to
// determine the full-file maximum B-frame reorder depth and DTS shift in video
// timescale units. Using one global shift across all segments prevents cross-
// segment tfdt overlaps when B-frame pyramid depth varies between segments.
func computeMKVGlobalVideoReorder(
	r io.ReaderAt,
	segEndOffset int64,
	timestampScale uint64,
	video *mkvTrackInfo,
	cues []mkvCueEntry,
) (maxDepth int, maxShift int64) {
	if r == nil || video == nil || len(cues) == 0 || timestampScale == 0 {
		return 0, 0
	}

	const (
		maxSampledCues        = 32
		maxFramesPerSampleCue = 96
	)

	var sampleIndices []int
	if len(cues) <= maxSampledCues {
		sampleIndices = make([]int, len(cues))
		for i := range cues {
			sampleIndices[i] = i
		}
	} else {
		sampleIndices = make([]int, 0, maxSampledCues)
		lastIdx := -1
		for i := 0; i < maxSampledCues; i++ {
			idx := (i * (len(cues) - 1)) / (maxSampledCues - 1)
			if idx != lastIdx {
				sampleIndices = append(sampleIndices, idx)
				lastIdx = idx
			}
		}
	}

	type videoPTSPoint struct {
		ptsTS int64
		isKey bool
	}

	vTS := int64(video.cfg.Timescale)
	evalPoints := func(points []videoPTSPoint) {
		if len(points) < 2 {
			return
		}
		pts := make([]int64, len(points))
		for i, p := range points {
			pts[i] = p.ptsTS
		}
		gStart := 0
		processGOP := func(start, end int) {
			if end-start < 2 {
				return
			}
			gopDepth, gopShift := computeMKVGOPReorder(pts[start:end], nil)
			if gopDepth > MaxMKVReorderDepth {
				return
			}
			if gopDepth > maxDepth {
				maxDepth = gopDepth
			}
			if gopShift > maxShift {
				maxShift = gopShift
			}
		}
		for i := 1; i < len(points); i++ {
			if points[i].isKey {
				processGOP(gStart, i)
				gStart = i
			}
		}
		processGOP(gStart, len(points))
	}

	for _, cIdx := range sampleIndices {
		clusterOff := cues[cIdx].clusterOffset
		if clusterOff < 0 || clusterOff >= segEndOffset {
			continue
		}
		limit := segEndOffset
		if cIdx+1 < len(cues) && cues[cIdx+1].clusterOffset > clusterOff && cues[cIdx+1].clusterOffset < limit {
			limit = cues[cIdx+1].clusterOffset
		}
		var points []videoPTSPoint
		_, _ = walkMKVClusterSpan(r, clusterOff, limit, segEndOffset, nil, func(blk MKVDecodedBlock, cTS int64, bDur uint64, _ int64) bool {
			if blk.TrackNumber != video.trackNumber {
				return false
			}
			frameDurNs := int64(video.defaultDurNs)
			if bDur > 0 && len(blk.Frames) > 0 {
				frameDurNs = int64(bDur*timestampScale) / int64(len(blk.Frames))
			}
			baseNs := (cTS + int64(blk.RelativeTS)) * int64(timestampScale)
			for i := range blk.Frames {
				if len(points) >= maxFramesPerSampleCue {
					return true
				}
				ptsTS := max(int64(0), rescaleInt64(baseNs+int64(i)*frameDurNs, vTS, 1_000_000_000))
				points = append(points, videoPTSPoint{ptsTS: ptsTS, isKey: blk.Keyframe && i == 0})
			}
			return len(points) >= maxFramesPerSampleCue
		})
		evalPoints(points)
	}

	return maxDepth, maxShift
}
