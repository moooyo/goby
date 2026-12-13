package cmaftest

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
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

	mkvClusterSingleReadCap int64 = 8 << 20
)

type mkvCueEntry struct {
	cueTime       int64
	timeMS        int64
	clusterOffset int64
}

type mkvTrackInfo struct {
	cfg             cmaf.TrackConfig
	trackNumber     uint64
	defaultDurNs    uint64
	needFrameConfig bool
	codecID         string
	title           string
	cmafMuxable     bool
}

type mkvMultiAudioIndex struct {
	fileSize              int64
	segDataOffset         int64
	segEndOffset          int64
	timestampScale        uint64
	video                 *mkvTrackInfo
	audios                []*mkvTrackInfo
	subtitles             []cmaf.SubtitleTrack
	rawHeader             []byte
	cues                  []mkvCueEntry
	globalMaxReorderDepth int
	videoReorderShift     int64
}

func indexMultiAudioMKVCore(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int, allowNonCMAFAudio bool) (*BuiltIndex, error) {
	meta, err := readMKVContainerMeta(r, size)
	if err != nil {
		return nil, err
	}

	videoTrack, audioTracks, resolvedAudioIdxs, subtitleTracks, err := parseMKVTracksBoxMulti(meta.tracksPayload, meta.timestampScale, videoTrackIdx, audioTrackIdxs, allowNonCMAFAudio)
	if err != nil {
		return nil, err
	}

	cueTrackNum := uint64(0)
	if videoTrack != nil {
		cueTrackNum = videoTrack.trackNumber
	} else if len(audioTracks) > 0 {
		cueTrackNum = audioTracks[0].trackNumber
	}
	cues, err := parseMKVCuesBox(meta.cuesPayload, meta.segDataOffset, meta.segEndOffset, meta.timestampScale, cueTrackNum)
	if err != nil {
		return nil, err
	}
	if len(cues) == 0 {
		return nil, cmaf.ErrFallback{Reason: "mkv_no_cues"}
	}

	rawHeader := buildMKVRawHeader(meta.ebmlHeaderRaw, meta.infoPayload, meta.tracksPayload)

	memUsed := int64(len(cues))*24 + int64(len(cues))*40 + int64(len(rawHeader)) + 512
	if videoTrack != nil {
		memUsed += int64(len(videoTrack.cfg.CodecConfig))
	}
	for _, a := range audioTracks {
		memUsed += int64(len(a.cfg.CodecConfig)) + 128
	}
	for _, st := range subtitleTracks {
		memUsed += int64(len(st.CodecPrivate)) + 128
	}
	if memUsed > cmaf.MaxIndexMemoryBytes {
		return nil, cmaf.ErrFallback{Reason: "mkv_index_too_large"}
	}

	clusterOff := meta.firstClusterOffset
	if clusterOff < 0 {
		clusterOff = cues[0].clusterOffset
	}
	for _, a := range audioTracks {
		if a.cmafMuxable && a.needFrameConfig {
			if err := populateMKVAudioConfigFromCluster(r, meta.segEndOffset, clusterOff, a); err != nil {
				return nil, err
			}
		}
	}

	globalMaxReorderDepth, videoReorderShift := computeMKVGlobalVideoReorder(r, meta.segEndOffset, meta.timestampScale, videoTrack, cues)

	var keyframes []cmaf.Keyframe
	if videoTrack != nil {
		keyframes = make([]cmaf.Keyframe, len(cues))
		vTS := int64(videoTrack.cfg.Timescale)
		for i, c := range cues {
			pts := mkvTimeToTimescale(c.cueTime, meta.timestampScale, vTS)
			keyframes[i] = cmaf.Keyframe{
				SampleIndex: i,
				PTS:         pts,
				DTS:         pts,
				TimeMS:      c.timeMS,
				Offset:      c.clusterOffset,
			}
		}
	}

	durationMS := meta.durationMS
	if durationMS <= 0 && len(cues) > 0 {
		durationMS = cues[len(cues)-1].timeMS
	}

	var originMS int64
	if len(keyframes) > 0 && keyframes[0].TimeMS > 0 {
		originMS = keyframes[0].TimeMS
	} else if len(cues) > 0 && cues[0].timeMS > 0 {
		originMS = cues[0].timeMS
	}

	audioOut := make([]cmaf.MultiAudioTrack, len(audioTracks))
	for i, a := range audioTracks {
		audioOut[i] = cmaf.MultiAudioTrack{
			ContainerTrackIndex: resolvedAudioIdxs[i],
			TrackNumber:         a.trackNumber,
			CodecID:             a.codecID,
			Title:               a.title,
			CMAFMuxable:         a.cmafMuxable,
			Config:              a.cfg,
		}
	}

	idx := &BuiltIndex{
		Container:             "mkv",
		DurationMS:            durationMS,
		OriginMS:              originMS,
		VideoTrackIdx:         videoTrackIdx,
		AudioTracks:           audioOut,
		SubtitleTracks:        subtitleTracks,
		Keyframes:             keyframes,
		GlobalMaxReorderDepth: globalMaxReorderDepth,
		VideoReorderShift:     videoReorderShift,
		mkv: &mkvMultiAudioIndex{
			fileSize:              size,
			segDataOffset:         meta.segDataOffset,
			segEndOffset:          meta.segEndOffset,
			timestampScale:        meta.timestampScale,
			video:                 videoTrack,
			audios:                audioTracks,
			subtitles:             subtitleTracks,
			rawHeader:             rawHeader,
			cues:                  cues,
			globalMaxReorderDepth: globalMaxReorderDepth,
			videoReorderShift:     videoReorderShift,
		},
	}
	if videoTrack != nil {
		cfg := videoTrack.cfg
		idx.VideoTrack = &cfg
	}
	return idx, nil
}

func parseMKVTracksBoxMulti(
	data []byte,
	timestampScale uint64,
	videoTrackIdx int,
	audioTrackIdxs []int,
	allowNonCMAFAudio bool,
) (*mkvTrackInfo, []*mkvTrackInfo, []int, []cmaf.SubtitleTrack, error) {
	explicitAudio := len(audioTrackIdxs) > 0 || !allowNonCMAFAudio
	audioSlotByIdx := make(map[int]int, len(audioTrackIdxs))
	for slot, idx := range audioTrackIdxs {
		audioSlotByIdx[idx] = slot
	}

	var (
		entryIdx       int
		videoTrack     *mkvTrackInfo
		audioTracks    []*mkvTrackInfo
		resolvedIdxs   []int
		subtitleTracks []cmaf.SubtitleTrack
		parseErr       error
	)
	if len(audioTrackIdxs) > 0 {
		audioTracks = make([]*mkvTrackInfo, len(audioTrackIdxs))
		resolvedIdxs = append([]int(nil), audioTrackIdxs...)
	}

	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != mkvIDTrackEntry {
			return true
		}
		curIdx := entryIdx
		entryIdx++

		if sub, isSub := parseMKVSubtitleTrackEntry(payload, curIdx); isSub {
			subtitleTracks = append(subtitleTracks, sub)
			if curIdx == videoTrackIdx {
				parseErr = cmaf.ErrFallback{Reason: "video_track_not_found"}
				return false
			}
			if _, wantAudio := audioSlotByIdx[curIdx]; wantAudio {
				parseErr = cmaf.ErrFallback{Reason: "audio_track_not_found"}
				return false
			}
			return true
		}

		wantVideo := curIdx == videoTrackIdx
		audioSlot, wantAudio := audioSlotByIdx[curIdx]

		if wantVideo {
			tr, err := parseMKVTrackEntryBoxEx(payload, timestampScale, true, false)
			if err != nil {
				parseErr = err
				return false
			}
			tr.cfg.TrackID = 1
			videoTrack = tr
			return true
		}

		if wantAudio {
			tr, err := parseMKVTrackEntryBoxEx(payload, timestampScale, false, allowNonCMAFAudio)
			if err != nil {
				parseErr = err
				return false
			}
			tr.cfg.TrackID = 1
			if allowNonCMAFAudio {
				tr.cfg.Language = normalizeISO639Lang(tr.cfg.Language)
			}
			audioTracks[audioSlot] = tr
			return true
		}

		if !explicitAudio {
			if tr, err := parseMKVTrackEntryBoxEx(payload, timestampScale, false, true); err == nil {
				tr.cfg.TrackID = 1
				tr.cfg.Language = normalizeISO639Lang(tr.cfg.Language)
				audioTracks = append(audioTracks, tr)
				resolvedIdxs = append(resolvedIdxs, curIdx)
			}
		}
		return true
	})
	if parseErr != nil {
		return nil, nil, nil, nil, parseErr
	}
	if !ok {
		return nil, nil, nil, nil, cmaf.ErrFallback{Reason: "mkv_invalid_tracks"}
	}
	if videoTrackIdx >= 0 && videoTrack == nil {
		return nil, nil, nil, nil, cmaf.ErrFallback{Reason: "video_track_not_found"}
	}
	for _, a := range audioTracks {
		if a == nil {
			return nil, nil, nil, nil, cmaf.ErrFallback{Reason: "audio_track_not_found"}
		}
	}
	return videoTrack, audioTracks, resolvedIdxs, subtitleTracks, nil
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
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_read_header_failed"}
	}

	pos := 0
	id, elSize, hdrLen, unknown, ok := readEBMLHeader(win, pos)
	if !ok || id != mkvIDHeader || unknown || elSize < 0 || int64(pos+hdrLen)+elSize > int64(len(win)) {
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_invalid_ebml_header"}
	}
	if !validateMKVDocType(win[pos+hdrLen : pos+hdrLen+int(elSize)]) {
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_unsupported_doctype"}
	}
	pos += hdrLen + int(elSize)
	ebmlHeaderRaw := append([]byte(nil), win[:pos]...)

	segID, segSize, segHdrLen, segUnknown, ok := readEBMLHeader(win, pos)
	if !ok || segID != mkvIDSegment {
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_missing_segment"}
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
			return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_malformed_top_element"}
		}
		payloadOffset := curOffset + int64(elHL)
		switch elID {
		case mkvIDSeekHead:
			if elSz <= cmaf.MaxMKVHeaderElementBytes {
				if sh, ok := readWindowOrReader(r, win, payloadOffset, elSz, cmaf.MaxMKVHeaderElementBytes); ok {
					parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &seekCuesPos, &secondarySeekHeads)
				}
			}
		case mkvIDInfo:
			if elSz > cmaf.MaxMKVHeaderElementBytes {
				return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_info_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, cmaf.MaxMKVHeaderElementBytes)
			if !ok {
				return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_read_info_failed"}
			}
			infoPayload = p
		case mkvIDTracks:
			if elSz > cmaf.MaxMKVHeaderElementBytes {
				return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_tracks_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, cmaf.MaxMKVHeaderElementBytes)
			if !ok {
				return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_read_tracks_failed"}
			}
			tracksPayload = p
		case mkvIDCues:
			if elSz > cmaf.MaxMKVCuesBytes {
				return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_cues_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, cmaf.MaxMKVCuesBytes)
			if !ok {
				return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_read_cues_failed"}
			}
			cuesPayload = p
		}
		curOffset = payloadOffset + elSz
	}

	for i := 0; i < len(secondarySeekHeads) && i < 2 && (infoPayload == nil || tracksPayload == nil || cuesPayload == nil); i++ {
		if sh, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+secondarySeekHeads[i], mkvIDSeekHead, cmaf.MaxMKVHeaderElementBytes); err == nil {
			parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &seekCuesPos, nil)
		}
	}
	if infoPayload == nil && seekInfoPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekInfoPos, mkvIDInfo, cmaf.MaxMKVHeaderElementBytes)
		if err != nil {
			return mkvContainerMeta{}, err
		}
		infoPayload = p
	}
	if tracksPayload == nil && seekTracksPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekTracksPos, mkvIDTracks, cmaf.MaxMKVHeaderElementBytes)
		if err != nil {
			return mkvContainerMeta{}, err
		}
		tracksPayload = p
	}
	if cuesPayload == nil && seekCuesPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekCuesPos, mkvIDCues, cmaf.MaxMKVCuesBytes)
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
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_missing_info"}
	}
	if tracksPayload == nil {
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_missing_tracks"}
	}
	if cuesPayload == nil {
		return mkvContainerMeta{}, cmaf.ErrFallback{Reason: "mkv_no_cues"}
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
		return nil, cmaf.ErrFallback{Reason: "mkv_no_cues"}
	}
	scanStart := segEndOffset - cmaf.MKVTrailingCuesScanBytes
	if scanStart < segDataOffset {
		scanStart = segDataOffset
	}
	tail := make([]byte, segEndOffset-scanStart)
	if _, err := readFullAt(r, tail, scanStart); err != nil {
		return nil, cmaf.ErrFallback{Reason: "mkv_no_cues"}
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
				if elSize > cmaf.MaxMKVCuesBytes {
					return nil, cmaf.ErrFallback{Reason: "mkv_cues_too_large"}
				}
				var payload []byte
				if pos+hdrLen+int(elSize) <= len(tail) {
					payload = tail[pos+hdrLen : pos+hdrLen+int(elSize)]
				} else {
					payload = make([]byte, elSize)
					if _, err := readFullAt(r, payload, absPayloadStart); err != nil {
						return nil, cmaf.ErrFallback{Reason: "mkv_read_cues_failed"}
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
				return readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+cuesPos, mkvIDCues, cmaf.MaxMKVCuesBytes)
			}
		}
		searchFrom = pos + 4
	}

	return nil, cmaf.ErrFallback{Reason: "mkv_no_cues"}
}

func parseMKVInfoBox(data []byte) (timestampScale uint64, durationMS int64, err error) {
	timestampScale = 1_000_000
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
		return 0, 0, cmaf.ErrFallback{Reason: "mkv_invalid_info"}
	}
	if hasDuration && duration > 0 {
		ns := duration * float64(timestampScale)
		if ns > float64(math.MaxInt64/2) {
			return 0, 0, cmaf.ErrFallback{Reason: "mkv_invalid_duration"}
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
		return nil, cmaf.ErrFallback{Reason: contentEncodingReason}
	}
	if !ok || trackNumber == 0 || codecID == "" {
		return nil, cmaf.ErrFallback{Reason: "mkv_invalid_track_entry"}
	}

	lang := language
	if langBCP47 != "" && len(langBCP47) == 3 {
		lang = langBCP47
	}

	if wantVideo {
		if trackType != 1 {
			return nil, cmaf.ErrFallback{Reason: "video_track_not_found"}
		}
		var pixelW, pixelH uint16
		var colorInfo *cmaf.ColorInfo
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
					ci := &cmaf.ColorInfo{}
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

		cfg := cmaf.TrackConfig{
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
				return nil, cmaf.ErrFallback{Reason: "h264_invalid_avcc"}
			}
			cfg.Codec = cmaf.CodecH264
			cfg.NALLengthSize = int(codecPrivate[4]&0x03) + 1
		case "V_MPEGH/ISO/HEVC":
			if len(codecPrivate) < 23 || codecPrivate[0] != 1 {
				return nil, cmaf.ErrFallback{Reason: "hevc_invalid_hvcc"}
			}
			cfg.Codec = cmaf.CodecHEVC
			cfg.NALLengthSize = int(codecPrivate[21]&0x03) + 1
		case "V_AV1":
			if len(codecPrivate) < 4 || codecPrivate[0] != 0x81 {
				return nil, cmaf.ErrFallback{Reason: "av1_invalid_av1c"}
			}
			cfg.Codec = cmaf.CodecAV1
		default:
			return nil, cmaf.ErrFallback{Reason: "mkv_unsupported_video_codec"}
		}
		if cfg.Width == 0 || cfg.Height == 0 {
			return nil, cmaf.ErrFallback{Reason: "mkv_missing_video_dimensions"}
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
		return nil, cmaf.ErrFallback{Reason: "audio_track_not_found"}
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

	cfg := cmaf.TrackConfig{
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
					return nil, cmaf.ErrFallback{Reason: "aac_invalid_config"}
				}
				cmafMuxable = false
				cfg.Codec = cmaf.CodecAAC
			} else {
				cfg.Codec = cmaf.CodecAAC
				cfg.CodecConfig = codecPrivate
			}
		case "A_AAC/MPEG4/LC", "A_AAC/MPEG2/LC", "A_AAC/MPEG4/MAIN", "A_AAC/MPEG2/MAIN", "A_AAC/MPEG4/SBR":
			cfg.Codec = cmaf.CodecAAC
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
			dops, err := cmaf.OpusHeadToDOps(codecPrivate)
			if err != nil {
				if !allowNonCMAFAudio {
					return nil, err
				}
				cmafMuxable = false
				cfg.Codec = cmaf.CodecOpus
			} else {
				cfg.Codec = cmaf.CodecOpus
				cfg.CodecConfig = dops
				cfg.SampleRate = 48000
				cfg.Channels = uint16(dops[1])
			}
		case "A_FLAC":
			dfla, err := cmaf.BuildDFLaPayload(codecPrivate)
			if err != nil {
				if !allowNonCMAFAudio {
					return nil, err
				}
				cmafMuxable = false
				cfg.Codec = cmaf.CodecFLAC
			} else {
				cfg.Codec = cmaf.CodecFLAC
				cfg.CodecConfig = dfla
				if fsr, fch, fbd, ok := parseFLACMetadata(dfla); ok {
					cfg.SampleRate = fsr
					cfg.Channels = fch
					cfg.SampleSize = fbd
				}
			}
		case "A_AC3":
			cfg.Codec = cmaf.CodecAC3
			if len(codecPrivate) >= 3 {
				cfg.CodecConfig = codecPrivate[:3]
			} else {
				needFrameConfig = true
			}
		case "A_EAC3":
			cfg.Codec = cmaf.CodecEAC3
			if len(codecPrivate) >= 5 {
				cfg.CodecConfig = codecPrivate
			} else {
				needFrameConfig = true
			}
		default:
			if !allowNonCMAFAudio {
				return nil, cmaf.ErrFallback{Reason: "mkv_unsupported_audio_codec"}
			}
			cmafMuxable = false
			cfg.Codec = mapMKVNonCMAFAudioCodec(codecID)
		}
	} else {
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

func mapMKVNonCMAFAudioCodec(codecID string) cmaf.Codec {
	upper := strings.ToUpper(strings.TrimSpace(codecID))
	switch {
	case upper == "A_TRUEHD" || strings.HasPrefix(upper, "A_TRUEHD/") || upper == "A_MLP":
		return cmaf.CodecTrueHD
	case upper == "A_DTS" || strings.HasPrefix(upper, "A_DTS/"):
		return cmaf.CodecDTS
	case strings.HasPrefix(upper, "A_PCM"):
		return cmaf.CodecPCM
	case upper == "A_VORBIS":
		return cmaf.CodecVorbis
	case upper == "A_MPEG/L3":
		return cmaf.CodecMP3
	case upper == "A_MPEG/L2" || upper == "A_MPEG/L1":
		return cmaf.CodecMP2
	case upper == "A_AC3":
		return cmaf.CodecAC3
	case upper == "A_EAC3":
		return cmaf.CodecEAC3
	case upper == "A_AAC" || strings.HasPrefix(upper, "A_AAC/"):
		return cmaf.CodecAAC
	case upper == "A_OPUS":
		return cmaf.CodecOpus
	case upper == "A_FLAC":
		return cmaf.CodecFLAC
	default:
		return cmaf.CodecOther
	}
}

func parseMKVSubtitleTrackEntry(data []byte, containerIdx int) (cmaf.SubtitleTrack, bool) {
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
		return cmaf.SubtitleTrack{}, false
	}
	lang := language
	if langBCP47 != "" && len(langBCP47) == 3 {
		lang = langBCP47
	}
	return cmaf.SubtitleTrack{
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
		return nil, cmaf.ErrFallback{Reason: "mkv_invalid_cues"}
	}
	if len(cues) == 0 {
		return nil, cmaf.ErrFallback{Reason: "mkv_no_cues"}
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

func populateMKVAudioConfigFromCluster(r io.ReaderAt, segEndOffset, clusterOff int64, audio *mkvTrackInfo) error {
	if clusterOff < 0 || clusterOff >= segEndOffset {
		return cmaf.ErrFallback{Reason: "mkv_missing_audio_frame"}
	}
	readLen := min(segEndOffset-clusterOff, 256<<10)
	buf := make([]byte, readLen)
	if _, err := readFullAt(r, buf, clusterOff); err != nil {
		return cmaf.ErrFallback{Reason: "mkv_read_cluster_failed"}
	}
	id, _, hdrLen, _, ok := readEBMLHeader(buf, 0)
	if !ok || id != mkvIDCluster {
		return cmaf.ErrFallback{Reason: "mkv_invalid_cluster"}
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
			if blk, err := cmaf.DecodeMKVBlock(buf[pStart:pEnd], true); err == nil && blk.TrackNumber == audio.trackNumber && len(blk.Frames) > 0 {
				firstFrame = blk.Frames[0]
			}
		case mkvIDBlockGroup:
			walkEBML(buf[pStart:pEnd], func(bid uint32, bp []byte) bool {
				if bid == mkvIDBlock && firstFrame == nil {
					if blk, err := cmaf.DecodeMKVBlock(bp, false); err == nil && blk.TrackNumber == audio.trackNumber && len(blk.Frames) > 0 {
						firstFrame = blk.Frames[0]
					}
				}
				return true
			})
		}
		pos = pEnd
	}
	if len(firstFrame) == 0 {
		return cmaf.ErrFallback{Reason: "mkv_missing_audio_frame"}
	}
	switch audio.cfg.Codec {
	case cmaf.CodecAC3:
		dac3, sr, ch, err := synthesizeDAC3FromFrame(firstFrame)
		if err != nil {
			return err
		}
		audio.cfg.CodecConfig = dac3
		audio.cfg.SampleRate = sr
		audio.cfg.Timescale = sr
		audio.cfg.Channels = ch
	case cmaf.CodecEAC3:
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
	return append(dst, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
}

func appendEBMLElement(dst []byte, id uint32, payload []byte) []byte {
	dst = appendEBMLID(dst, id)
	dst = appendEBMLSize(dst, uint64(len(payload)))
	return append(dst, payload...)
}

func buildMKVRawHeader(ebmlHeaderRaw, infoPayload, tracksPayload []byte) []byte {
	out := make([]byte, 0, len(ebmlHeaderRaw)+12+len(infoPayload)+len(tracksPayload)+32)
	out = append(out, ebmlHeaderRaw...)
	out = append(out, 0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
	out = appendEBMLElement(out, mkvIDInfo, infoPayload)
	out = appendEBMLElement(out, mkvIDTracks, tracksPayload)
	return out
}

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
			gopDepth, gopShift := computeMKVGOPReorder(pts[start:end])
			if gopDepth > cmaf.MaxMKVReorderDepth {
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
		_, _ = walkMKVClusterSpan(r, clusterOff, limit, segEndOffset, func(blk cmaf.MKVDecodedBlock, cTS int64, bDur uint64, _ int64) bool {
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
				ptsTS := max(int64(0), cmaf.RescaleInt64(baseNs+int64(i)*frameDurNs, vTS, 1_000_000_000))
				points = append(points, videoPTSPoint{ptsTS: ptsTS, isKey: blk.Keyframe && i == 0})
			}
			return len(points) >= maxFramesPerSampleCue
		})
		evalPoints(points)
	}

	return maxDepth, maxShift
}

func computeMKVGOPReorder(pts []int64) (maxReorder int, maxShift int64) {
	n := len(pts)
	ordered := true
	for i := 1; i < n; i++ {
		if pts[i] < pts[i-1] {
			ordered = false
			break
		}
	}
	if ordered {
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
		if d-pts[r] > maxShift {
			maxShift = d - pts[r]
		}
	}
	return maxReorder, maxShift
}

func walkMKVClusterSpan(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset int64,
	onBlock func(blk cmaf.MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) (stop bool),
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	if spanLen > mkvClusterSingleReadCap {
		return walkMKVClusterSpanStreaming(r, spanStart, spanEnd, onBlock)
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
			if elSize > cmaf.MaxMKVClusterBytes {
				return false, cmaf.ErrFallback{Reason: "mkv_cluster_too_large"}
			}
			if int64(pStart)+elSize > int64(len(spanBuf)) {
				streamEnd := min(segEndOffset, clusterOffset+int64(hdrLen)+elSize)
				return walkMKVClusterSpanStreaming(r, clusterOffset, streamEnd, onBlock)
			}
			clusterPayload = spanBuf[pStart : pStart+int(elSize)]
			pos = pStart + int(elSize)
		} else {
			clusterPayload = spanBuf[pStart:]
			pos = len(spanBuf)
		}
		stopped, err := walkMKVClusterPayload(clusterPayload, clusterOffset, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
	}
	return false, nil
}

func walkMKVClusterPayload(
	payload []byte,
	clusterOffset int64,
	onBlock func(cmaf.MKVDecodedBlock, int64, uint64, int64) bool,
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
		stopped, err := dispatchMKVClusterChild(id, payload[pStart:pEnd], clusterOffset, &clusterTS, &hasClusterTS, onBlock)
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
	onBlock func(cmaf.MKVDecodedBlock, int64, uint64, int64) bool,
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
		if !unknown && elSize > cmaf.MaxMKVClusterBytes {
			return false, cmaf.ErrFallback{Reason: "mkv_cluster_too_large"}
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
				if csz > cmaf.MaxMKVBlockBytes {
					return false, cmaf.ErrFallback{Reason: "mkv_block_too_large"}
				}
				buf := make([]byte, csz)
				if _, err := io.ReadFull(br, buf); err != nil {
					return false, err
				}
				relOff += csz
				consumed += csz
				stopped, err := dispatchMKVClusterChild(cid, buf, clusterOffset, &clusterTS, &hasClusterTS, onBlock)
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
	onBlock func(cmaf.MKVDecodedBlock, int64, uint64, int64) bool,
) (bool, error) {
	switch id {
	case mkvIDClusterTimestamp:
		if v, ok := ebmlUint(buf); ok && v <= math.MaxInt64 {
			*clusterTS = int64(v)
			*hasClusterTS = true
		}
	case mkvIDSimpleBlock:
		if *hasClusterTS {
			blk, err := cmaf.DecodeMKVBlock(buf, true)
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
			blk, err := cmaf.DecodeMKVBlock(buf, false)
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

func decodeMKVBlockGroupPayload(buf []byte) (blk cmaf.MKVDecodedBlock, blockDur uint64, hasBlock bool, err error) {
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
		return cmaf.MKVDecodedBlock{}, 0, false, nil
	}
	blk, err = cmaf.DecodeMKVBlock(blockPayload, false)
	if err != nil {
		return cmaf.MKVDecodedBlock{}, 0, false, err
	}
	blk.Keyframe = !hasRef
	return blk, blockDur, true, nil
}

func isMKVTopLevelID(id uint32) bool {
	switch id {
	case mkvIDCluster, mkvIDCues, mkvIDTags, mkvIDChapters, mkvIDAttachments, mkvIDSeekHead, mkvIDInfo, mkvIDTracks:
		return true
	}
	return false
}

func mkvTimeToMS(mkvTime int64, timestampScale uint64) int64 {
	return cmaf.RescaleInt64(mkvTime, int64(timestampScale), 1_000_000)
}

func mkvTimeToTimescale(mkvTime int64, timestampScale uint64, timescale int64) int64 {
	return cmaf.RescaleInt64(mkvTime*int64(timestampScale), timescale, 1_000_000_000)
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
		return nil, cmaf.ErrFallback{Reason: "mkv_seek_out_of_range"}
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return nil, cmaf.ErrFallback{Reason: "mkv_seek_read_failed"}
	}
	id, size, hdrLen, unknown, ok := readEBMLHeader(tmp[:n], 0)
	if !ok || id != expectedID || unknown || size < 0 {
		return nil, cmaf.ErrFallback{Reason: "mkv_seek_mismatch"}
	}
	if size > maxCap {
		if expectedID == mkvIDCues {
			return nil, cmaf.ErrFallback{Reason: "mkv_cues_too_large"}
		}
		return nil, cmaf.ErrFallback{Reason: "mkv_element_too_large"}
	}
	if offset+int64(hdrLen)+size > limit {
		return nil, cmaf.ErrFallback{Reason: "mkv_seek_truncated"}
	}
	out := make([]byte, size)
	if _, err := readFullAt(r, out, offset+int64(hdrLen)); err != nil {
		return nil, cmaf.ErrFallback{Reason: "mkv_seek_read_failed"}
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
