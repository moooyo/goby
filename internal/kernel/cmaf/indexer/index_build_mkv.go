package indexer

// Pure-Go Matroska/WebM container index builder.

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"sort"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

// --- MKV multi-audio indexing ---

func indexMultiAudioMKV(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, error) {
	return indexMultiAudioMKVCore(r, size, videoTrackIdx, audioTrackIdxs, true)
}

func indexMultiAudioMKVCore(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int, allowNonCMAFAudio bool) (*MultiAudioIndex, error) {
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
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}

	rawHeader := buildMKVRawHeader(meta.ebmlHeaderRaw, meta.infoPayload, meta.tracksPayload)

	memUsed := int64(len(rawHeader)) + int64(len(cues))*24 + 512
	if videoTrack != nil {
		memUsed += int64(len(cues)) * 40
		memUsed += int64(256 + len(videoTrack.cfg.CodecConfig) + len(videoTrack.cfg.MasteringDisplay) + len(videoTrack.cfg.ContentLightLevel) + len(videoTrack.cfg.DVConfig))
	}
	for _, a := range audioTracks {
		memUsed += int64(256 + len(a.cfg.CodecConfig) + len(a.cfg.MasteringDisplay) + len(a.cfg.ContentLightLevel) + len(a.cfg.DVConfig) + len(a.codecID) + len(a.title))
	}
	for _, st := range subtitleTracks {
		memUsed += int64(128 + len(st.CodecID) + len(st.Language) + len(st.Title) + len(st.CodecPrivate))
	}
	if memUsed > MaxIndexMemoryBytes {
		return nil, ErrFallback{Reason: "mkv_index_too_large"}
	}

	clusterOff := meta.firstClusterOffset
	if clusterOff < 0 {
		clusterOff = cues[0].ClusterOffset
	}
	for _, a := range audioTracks {
		if a.cmafMuxable && a.needFrameConfig {
			beforeCfg := len(a.cfg.CodecConfig)
			if err := populateMKVAudioConfigFromCluster(r, meta.segEndOffset, clusterOff, a); err != nil {
				return nil, err
			}
			memUsed += int64(len(a.cfg.CodecConfig) - beforeCfg)
			if memUsed > MaxIndexMemoryBytes {
				return nil, ErrFallback{Reason: "mkv_index_too_large"}
			}
		}
	}

	globalMaxReorderDepth, videoReorderShift := computeMKVGlobalVideoReorder(r, meta.segEndOffset, meta.timestampScale, videoTrack, cues)

	var keyframes []Keyframe
	if videoTrack != nil {
		keyframes = make([]Keyframe, len(cues))
		vTS := int64(videoTrack.cfg.Timescale)
		for i, c := range cues {
			pts := mkvTimeToTimescale(c.CueTime, meta.timestampScale, vTS)
			keyframes[i] = Keyframe{
				SampleIndex: i,
				PTS:         pts,
				DTS:         pts,
				TimeMS:      c.TimeMS,
				Offset:      c.ClusterOffset,
			}
		}
	}

	durationMS := meta.durationMS
	if durationMS <= 0 && len(cues) > 0 {
		durationMS = cues[len(cues)-1].TimeMS
	}

	var originMS int64
	if len(keyframes) > 0 && keyframes[0].TimeMS > 0 {
		originMS = keyframes[0].TimeMS
	} else if len(cues) > 0 && cues[0].TimeMS > 0 {
		originMS = cues[0].TimeMS
	}

	var (
		audioOut   []MultiAudioTrack
		audioSpecs []cmaf.MKVTrackSpec
	)
	if len(audioTracks) > 0 {
		audioOut = make([]MultiAudioTrack, len(audioTracks))
		audioSpecs = make([]cmaf.MKVTrackSpec, len(audioTracks))
		for i, a := range audioTracks {
			audioOut[i] = MultiAudioTrack{
				ContainerTrackIndex: resolvedAudioIdxs[i],
				TrackNumber:         a.trackNumber,
				CodecID:             a.codecID,
				Title:               a.title,
				CMAFMuxable:         a.cmafMuxable,
				Config:              a.cfg,
			}
			audioSpecs[i] = cmaf.MKVTrackSpec{
				Config:       a.cfg,
				TrackNumber:  a.trackNumber,
				DefaultDurNs: a.defaultDurNs,
				CodecID:      a.codecID,
				Title:        a.title,
				CMAFMuxable:  a.cmafMuxable,
			}
		}
	}

	var videoSpec *cmaf.MKVTrackSpec
	if videoTrack != nil {
		videoSpec = &cmaf.MKVTrackSpec{
			Config:       videoTrack.cfg,
			TrackNumber:  videoTrack.trackNumber,
			DefaultDurNs: videoTrack.defaultDurNs,
			CMAFMuxable:  true,
		}
	}

	return cmaf.NewMKVMultiAudioIndex(cmaf.MKVMultiAudioIndexSpec{
		FileSize:              size,
		SegDataOffset:         meta.segDataOffset,
		SegEndOffset:          meta.segEndOffset,
		TimestampScale:        meta.timestampScale,
		DurationMS:            durationMS,
		OriginMS:              originMS,
		VideoTrackIdx:         videoTrackIdx,
		Video:                 videoSpec,
		AudioTracks:           audioOut,
		Audios:                audioSpecs,
		SubtitleTracks:        subtitleTracks,
		RawHeader:             rawHeader,
		Cues:                  cues,
		Keyframes:             keyframes,
		GlobalMaxReorderDepth: globalMaxReorderDepth,
		VideoReorderShift:     videoReorderShift,
		MemoryBytes:           memUsed,
	}), nil
}

func parseMKVTracksBoxMulti(
	data []byte,
	timestampScale uint64,
	videoTrackIdx int,
	audioTrackIdxs []int,
	allowNonCMAFAudio bool,
) (*mkvTrackInfo, []*mkvTrackInfo, []int, []SubtitleTrack, error) {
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
		subtitleTracks []SubtitleTrack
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
				parseErr = ErrFallback{Reason: "video_track_not_found"}
				return false
			}
			if _, wantAudio := audioSlotByIdx[curIdx]; wantAudio {
				parseErr = ErrFallback{Reason: "audio_track_not_found"}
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
		return nil, nil, nil, nil, ErrFallback{Reason: "mkv_invalid_tracks"}
	}
	if videoTrackIdx >= 0 && videoTrack == nil {
		return nil, nil, nil, nil, ErrFallback{Reason: "video_track_not_found"}
	}
	for _, a := range audioTracks {
		if a == nil {
			return nil, nil, nil, nil, ErrFallback{Reason: "audio_track_not_found"}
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
					if v, ok := ebmlUint(cp); ok {
						targetID = uint32(v)
					}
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

func parseMKVCuesBox(data []byte, segDataOffset, segEndOffset int64, timestampScale uint64, targetTrack uint64) ([]MKVCueEntry, error) {
	var cues []MKVCueEntry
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
		cues = append(cues, MKVCueEntry{
			CueTime:       int64(cueTime),
			TimeMS:        mkvTimeToMS(int64(cueTime), timestampScale),
			ClusterOffset: absOff,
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
		if cues[i].CueTime != cues[j].CueTime {
			return cues[i].CueTime < cues[j].CueTime
		}
		return cues[i].ClusterOffset < cues[j].ClusterOffset
	})

	dedup := cues[:0]
	for _, c := range cues {
		if len(dedup) > 0 && dedup[len(dedup)-1].ClusterOffset == c.ClusterOffset {
			continue
		}
		dedup = append(dedup, c)
	}
	return dedup, nil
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
	cues []MKVCueEntry,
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
		clusterOff := cues[cIdx].ClusterOffset
		if clusterOff < 0 || clusterOff >= segEndOffset {
			continue
		}
		limit := segEndOffset
		if cIdx+1 < len(cues) && cues[cIdx+1].ClusterOffset > clusterOff && cues[cIdx+1].ClusterOffset < limit {
			limit = cues[cIdx+1].ClusterOffset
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
				ptsTS := max(int64(0), RescaleInt64(baseNs+int64(i)*frameDurNs, vTS, 1_000_000_000))
				points = append(points, videoPTSPoint{ptsTS: ptsTS, isKey: blk.Keyframe && i == 0})
			}
			return len(points) >= maxFramesPerSampleCue
		})
		evalPoints(points)
	}

	return maxDepth, maxShift
}
