package cmaftest

import (
	"encoding/binary"
	"io"
	"math"
	"sort"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

type mp4Box struct {
	typ     string
	payload []byte
}

func walkMP4Boxes(data []byte, fn func(box mp4Box) error) error {
	pos := 0
	for pos+8 <= len(data) {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		if size == 1 {
			if pos+16 > len(data) {
				return cmaf.ErrFallback{Reason: "mp4_truncated_box"}
			}
			u := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if u < 16 || u > uint64(len(data)-pos) {
				return cmaf.ErrFallback{Reason: "mp4_invalid_box_size"}
			}
			size = int64(u)
			hdrLen = 16
		} else if size == 0 {
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || int64(pos)+size > int64(len(data)) {
			return cmaf.ErrFallback{Reason: "mp4_invalid_box_size"}
		}
		if err := fn(mp4Box{typ: typ, payload: data[pos+hdrLen : pos+int(size)]}); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}

type mp4STTSEntry struct {
	count uint32
	delta uint32
}

type mp4CTTSEntry struct {
	count  uint32
	offset int32
}

type mp4TimeCheckpoint struct {
	sampleIdx   uint32
	entryIdx    uint32
	entryOffset uint32
	cumDTS      int64
}

type mp4CTSCheckpoint struct {
	sampleIdx   uint32
	entryIdx    uint32
	entryOffset uint32
}

type mp4STSCEntry struct {
	firstChunk      uint32
	samplesPerChunk uint32
	firstSample     uint32
}

type mp4MultiAudioIndex struct {
	fileSize       int64
	movieTimescale uint32
	movieDuration  uint64
	video          *mp4TrackTable
	audios         []*mp4TrackTable
}

type mp4TrackTable struct {
	cfg           cmaf.TrackConfig
	sampleCount   uint32
	constSize     uint32
	sampleSizes   []uint32
	stco32        []uint32
	co64          []uint64
	stsc          []mp4STSCEntry
	stss          []uint32
	hasSTSS       bool
	stts          []mp4STTSEntry
	sttsCheckpts  []mp4TimeCheckpoint
	ctts          []mp4CTTSEntry
	cttsCheckpts  []mp4CTSCheckpoint
	totalDuration int64

	editShift int64
	dtsShift  int64
	ctsShift  int32
	rawELST   []byte
}

func indexMultiAudioMP4(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*BuiltIndex, error) {
	var (
		moovOffset int64
		moovSize   int64
		foundMoov  bool
		offset     int64
		hdr        [16]byte
	)

	for offset+8 <= size {
		n, err := r.ReadAt(hdr[:8], offset)
		if err != nil && n < 8 {
			return nil, cmaf.ErrFallback{Reason: "mp4_read_header_failed"}
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		hdrLen := int64(8)
		if boxSize == 1 {
			if offset+16 > size {
				return nil, cmaf.ErrFallback{Reason: "mp4_truncated_box"}
			}
			if n2, err := r.ReadAt(hdr[8:16], offset+8); err != nil && n2 < 8 {
				return nil, cmaf.ErrFallback{Reason: "mp4_read_header_failed"}
			}
			u := binary.BigEndian.Uint64(hdr[8:16])
			if u < 16 || u > uint64(size-offset) {
				return nil, cmaf.ErrFallback{Reason: "mp4_invalid_box_size"}
			}
			boxSize = int64(u)
			hdrLen = 16
		} else if boxSize == 0 {
			boxSize = size - offset
		}
		if boxSize < hdrLen || offset+boxSize > size {
			return nil, cmaf.ErrFallback{Reason: "mp4_invalid_box_size"}
		}

		switch boxType {
		case "moof", "mfra":
			return nil, cmaf.ErrFallback{Reason: "mp4_fragmented"}
		case "moov":
			if foundMoov {
				return nil, cmaf.ErrFallback{Reason: "mp4_multiple_moov"}
			}
			payloadSize := boxSize - hdrLen
			if payloadSize <= 0 {
				return nil, cmaf.ErrFallback{Reason: "mp4_empty_moov"}
			}
			if payloadSize > cmaf.MaxMP4MoovBytes {
				return nil, cmaf.ErrFallback{Reason: "mp4_moov_too_large"}
			}
			moovOffset = offset + hdrLen
			moovSize = payloadSize
			foundMoov = true
		}
		offset += boxSize
	}

	if !foundMoov {
		return nil, cmaf.ErrFallback{Reason: "mp4_no_moov"}
	}

	moov := make([]byte, moovSize)
	if _, err := readFullAt(r, moov, moovOffset); err != nil {
		return nil, cmaf.ErrFallback{Reason: "mp4_read_moov_failed"}
	}

	audioSlotByContainerIdx := make(map[int]int, len(audioTrackIdxs))
	for slot, cIdx := range audioTrackIdxs {
		audioSlotByContainerIdx[cIdx] = slot
	}

	var (
		movieTimescale uint32
		movieDuration  uint64
		hasMVHD        bool
		trakIdx        int
		videoTable     *mp4TrackTable
		audioTables    = make([]*mp4TrackTable, len(audioTrackIdxs))
		memUsed        int64
	)

	err := walkMP4Boxes(moov, func(box mp4Box) error {
		switch box.typ {
		case "mvex":
			return cmaf.ErrFallback{Reason: "mp4_fragmented"}
		case "mvhd":
			ts, dur, ok := parseMVHDBox(box.payload)
			if !ok {
				return cmaf.ErrFallback{Reason: "mp4_invalid_mvhd"}
			}
			movieTimescale, movieDuration, hasMVHD = ts, dur, true
		case "trak":
			curIdx := trakIdx
			trakIdx++
			wantVideo := curIdx == videoTrackIdx
			audioSlot, wantAudio := audioSlotByContainerIdx[curIdx]
			if !wantVideo && !wantAudio {
				return nil
			}
			expectedHandler := "vide"
			if wantAudio {
				expectedHandler = "soun"
			}
			tbl, tblMem, err := parseMP4TrakTable(box.payload, expectedHandler, memUsed)
			if err != nil {
				return err
			}
			memUsed += tblMem
			if memUsed > cmaf.MaxIndexMemoryBytes {
				return cmaf.ErrFallback{Reason: "mp4_index_too_large"}
			}
			tbl.cfg.TrackID = 1
			if wantVideo {
				videoTable = tbl
			} else {
				tbl.cfg.Language = normalizeISO639Lang(tbl.cfg.Language)
				audioTables[audioSlot] = tbl
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasMVHD || movieTimescale == 0 {
		return nil, cmaf.ErrFallback{Reason: "mp4_missing_mvhd"}
	}
	if videoTrackIdx >= 0 && videoTable == nil {
		return nil, cmaf.ErrFallback{Reason: "video_track_not_found"}
	}
	for _, tbl := range audioTables {
		if tbl == nil {
			return nil, cmaf.ErrFallback{Reason: "audio_track_not_found"}
		}
	}

	if videoTable != nil {
		if err := videoTable.resolveELST(movieTimescale); err != nil {
			return nil, err
		}
	}
	for _, tbl := range audioTables {
		if err := tbl.resolveELST(movieTimescale); err != nil {
			return nil, err
		}
	}

	var durationMS int64
	if movieDuration > 0 {
		durationMS = cmaf.RescaleInt64(int64(movieDuration), cmaf.MillisecondsPerSecond, int64(movieTimescale))
	}
	if videoTable != nil && videoTable.totalDuration > 0 {
		vt := cmaf.RescaleInt64(videoTable.totalDuration+videoTable.editShift, cmaf.MillisecondsPerSecond, int64(videoTable.cfg.Timescale))
		if vt > durationMS {
			durationMS = vt
		}
	}
	if durationMS <= 0 {
		for _, tbl := range audioTables {
			if tbl.totalDuration > 0 {
				at := cmaf.RescaleInt64(tbl.totalDuration+tbl.editShift, cmaf.MillisecondsPerSecond, int64(tbl.cfg.Timescale))
				if at > durationMS {
					durationMS = at
				}
			}
		}
	}

	var keyframes []cmaf.Keyframe
	if videoTable != nil && videoTable.sampleCount > 0 {
		kfCount := int(videoTable.sampleCount)
		if videoTable.hasSTSS {
			kfCount = len(videoTable.stss)
		}
		kfMem := int64(kfCount) * 40
		if memUsed+kfMem > cmaf.MaxIndexMemoryBytes {
			return nil, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
		}
		memUsed += kfMem
		keyframes = make([]cmaf.Keyframe, 0, kfCount)

		appendKF := func(sampleIdx int) error {
			dts := videoTable.dtsAt(sampleIdx)
			cts := int64(videoTable.ctsAt(sampleIdx))
			pts := dts + cts + videoTable.editShift
			off, _, err := videoTable.sampleOffsetAndSize(sampleIdx)
			if err != nil {
				return err
			}
			keyframes = append(keyframes, cmaf.Keyframe{
				SampleIndex: sampleIdx,
				PTS:         pts,
				DTS:         dts + videoTable.dtsShift,
				TimeMS:      cmaf.RescaleInt64(pts, cmaf.MillisecondsPerSecond, int64(videoTable.cfg.Timescale)),
				Offset:      off,
			})
			return nil
		}

		if videoTable.hasSTSS {
			for _, syncOneBased := range videoTable.stss {
				if syncOneBased == 0 || syncOneBased > videoTable.sampleCount {
					continue
				}
				if err := appendKF(int(syncOneBased - 1)); err != nil {
					return nil, err
				}
			}
		} else {
			for sampleIdx := 0; sampleIdx < int(videoTable.sampleCount); sampleIdx++ {
				if err := appendKF(sampleIdx); err != nil {
					return nil, err
				}
			}
		}
	}

	var originMS int64
	if len(keyframes) > 0 && keyframes[0].TimeMS > 0 {
		originMS = keyframes[0].TimeMS
	} else if len(keyframes) == 0 && len(audioTables) > 0 && audioTables[0].sampleCount > 0 {
		firstPTS := audioTables[0].dtsAt(0) + int64(audioTables[0].ctsAt(0)) + audioTables[0].editShift
		if firstPTS > 0 {
			originMS = cmaf.RescaleInt64(firstPTS, cmaf.MillisecondsPerSecond, int64(audioTables[0].cfg.Timescale))
		}
	}

	audioOut := make([]cmaf.MultiAudioTrack, len(audioTables))
	for i, tbl := range audioTables {
		audioOut[i] = cmaf.MultiAudioTrack{
			ContainerTrackIndex: audioTrackIdxs[i],
			CMAFMuxable:         true,
			Config:              tbl.cfg,
		}
	}

	idx := &BuiltIndex{
		Container:     "mp4",
		DurationMS:    durationMS,
		OriginMS:      originMS,
		VideoTrackIdx: videoTrackIdx,
		AudioTracks:   audioOut,
		Keyframes:     keyframes,
		mp4: &mp4MultiAudioIndex{
			fileSize:       size,
			movieTimescale: movieTimescale,
			movieDuration:  movieDuration,
			video:          videoTable,
			audios:         audioTables,
		},
	}
	if videoTable != nil {
		cfg := videoTable.cfg
		idx.VideoTrack = &cfg
	}
	return idx, nil
}

func parseMVHDBox(b []byte) (timescale uint32, duration uint64, ok bool) {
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

func parseMP4TrakTable(trak []byte, expectedHandler string, memAlready int64) (*mp4TrackTable, int64, error) {
	var (
		hasTKHD     bool
		tkhdW       uint16
		tkhdH       uint16
		rotated     bool
		rawELST     []byte
		mdhdTS      uint32
		mdhdDur     uint64
		lang        string
		handlerType string
		stblPayload []byte
	)

	err := walkMP4Boxes(trak, func(box mp4Box) error {
		switch box.typ {
		case "tkhd":
			w, h, rot, ok := parseTKHDMatrix(box.payload)
			if !ok {
				return cmaf.ErrFallback{Reason: "mp4_invalid_tkhd"}
			}
			hasTKHD, tkhdW, tkhdH, rotated = true, w, h, rot
		case "edts":
			return walkMP4Boxes(box.payload, func(eb mp4Box) error {
				if eb.typ == "elst" {
					if rawELST != nil {
						return cmaf.ErrFallback{Reason: "mp4_complex_elst"}
					}
					rawELST = eb.payload
				}
				return nil
			})
		case "mdia":
			return walkMP4Boxes(box.payload, func(mb mp4Box) error {
				switch mb.typ {
				case "mdhd":
					ts, dur, l, ok := parseMDHDBox(mb.payload)
					if !ok {
						return cmaf.ErrFallback{Reason: "mp4_invalid_mdhd"}
					}
					mdhdTS, mdhdDur, lang = ts, dur, l
				case "hdlr":
					if len(mb.payload) < 12 {
						return cmaf.ErrFallback{Reason: "mp4_invalid_hdlr"}
					}
					handlerType = string(mb.payload[8:12])
				case "minf":
					return walkMP4Boxes(mb.payload, func(minfBox mp4Box) error {
						if minfBox.typ == "stbl" {
							stblPayload = minfBox.payload
						}
						return nil
					})
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if !hasTKHD || len(stblPayload) == 0 || mdhdTS == 0 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_incomplete_trak"}
	}
	if handlerType != expectedHandler {
		if expectedHandler == "vide" {
			return nil, 0, cmaf.ErrFallback{Reason: "video_track_not_found"}
		}
		return nil, 0, cmaf.ErrFallback{Reason: "audio_track_not_found"}
	}
	if expectedHandler == "vide" && rotated {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_rotated_video"}
	}

	var (
		stsdPayload []byte
		sttsPayload []byte
		cttsPayload []byte
		stssPayload []byte
		stscPayload []byte
		stcoPayload []byte
		co64Payload []byte
		stszPayload []byte
	)
	err = walkMP4Boxes(stblPayload, func(box mp4Box) error {
		switch box.typ {
		case "stsd":
			stsdPayload = box.payload
		case "stts":
			sttsPayload = box.payload
		case "ctts":
			cttsPayload = box.payload
		case "stss":
			stssPayload = box.payload
		case "stsc":
			stscPayload = box.payload
		case "stco":
			stcoPayload = box.payload
		case "co64":
			co64Payload = box.payload
		case "stsz":
			stszPayload = box.payload
		case "stz2":
			return cmaf.ErrFallback{Reason: "mp4_stz2_unsupported"}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(stsdPayload) < 16 || len(sttsPayload) < 8 || len(stscPayload) < 8 || len(stszPayload) < 12 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_incomplete_stbl"}
	}
	if len(stcoPayload) == 0 && len(co64Payload) == 0 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_missing_chunk_offsets"}
	}

	cfg := cmaf.TrackConfig{
		Timescale: mdhdTS,
		Duration:  mdhdDur,
		Language:  lang,
	}
	if err := parseSTSDBox(stsdPayload, expectedHandler, &cfg); err != nil {
		return nil, 0, err
	}
	if expectedHandler == "vide" {
		if cfg.Width == 0 {
			cfg.Width = tkhdW
		}
		if cfg.Height == 0 {
			cfg.Height = tkhdH
		}
		if cfg.Width == 0 || cfg.Height == 0 {
			return nil, 0, cmaf.ErrFallback{Reason: "mp4_missing_video_dimensions"}
		}
	}

	tbl := &mp4TrackTable{
		cfg:     cfg,
		rawELST: rawELST,
	}
	mem := int64(256 + len(cfg.CodecConfig) + len(cfg.MasteringDisplay) + len(cfg.ContentLightLevel) + len(cfg.DVConfig))

	constSize, sampleCount, sampleSizes, stszMem, err := parseSTSZBox(stszPayload, memAlready+mem)
	if err != nil {
		return nil, 0, err
	}
	tbl.constSize = constSize
	tbl.sampleCount = sampleCount
	tbl.sampleSizes = sampleSizes
	mem += stszMem

	if len(co64Payload) > 0 {
		offsets, m, err := parseCO64Box(co64Payload, memAlready+mem)
		if err != nil {
			return nil, 0, err
		}
		tbl.co64 = offsets
		mem += m
	} else {
		offsets, m, err := parseSTCOBox(stcoPayload, memAlready+mem)
		if err != nil {
			return nil, 0, err
		}
		tbl.stco32 = offsets
		mem += m
	}

	stsc, stscMem, err := parseSTSCBox(stscPayload, tbl.chunkCount(), memAlready+mem)
	if err != nil {
		return nil, 0, err
	}
	tbl.stsc = stsc
	mem += stscMem

	stts, sttsCk, totalDur, sttsMem, err := parseSTTSBox(sttsPayload, memAlready+mem)
	if err != nil {
		return nil, 0, err
	}
	tbl.stts = stts
	tbl.sttsCheckpts = sttsCk
	tbl.totalDuration = totalDur
	mem += sttsMem

	if len(cttsPayload) > 0 {
		ctts, cttsCk, cttsMem, err := parseCTTSBox(cttsPayload, memAlready+mem)
		if err != nil {
			return nil, 0, err
		}
		tbl.ctts = ctts
		tbl.cttsCheckpts = cttsCk
		mem += cttsMem
	}

	if len(stssPayload) > 0 {
		stss, stssMem, err := parseSTSSBox(stssPayload, memAlready+mem)
		if err != nil {
			return nil, 0, err
		}
		tbl.stss = stss
		tbl.hasSTSS = true
		mem += stssMem
	}

	return tbl, mem, nil
}

func parseTKHDMatrix(b []byte) (width, height uint16, rotated bool, ok bool) {
	if len(b) < 84 {
		return 0, 0, false, false
	}
	var base int
	switch b[0] {
	case 0:
		base = 32
	case 1:
		if len(b) < 96 {
			return 0, 0, false, false
		}
		base = 44
	default:
		return 0, 0, false, false
	}
	mOff := base + 8
	a := int32(binary.BigEndian.Uint32(b[mOff : mOff+4]))
	mb := int32(binary.BigEndian.Uint32(b[mOff+4 : mOff+8]))
	mc := int32(binary.BigEndian.Uint32(b[mOff+12 : mOff+16]))
	d := int32(binary.BigEndian.Uint32(b[mOff+16 : mOff+20]))
	if mb != 0 || mc != 0 || a <= 0 || d <= 0 {
		rotated = true
	}
	width = uint16(binary.BigEndian.Uint32(b[mOff+36:mOff+40]) >> 16)
	height = uint16(binary.BigEndian.Uint32(b[mOff+40:mOff+44]) >> 16)
	return width, height, rotated, true
}

func parseMDHDBox(b []byte) (timescale uint32, duration uint64, lang string, ok bool) {
	if len(b) < 24 {
		return 0, 0, "", false
	}
	var langCode uint16
	switch b[0] {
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
	c1 := byte(((langCode >> 10) & 0x1F) + 0x60)
	c2 := byte(((langCode >> 5) & 0x1F) + 0x60)
	c3 := byte((langCode & 0x1F) + 0x60)
	if c1 >= 'a' && c1 <= 'z' && c2 >= 'a' && c2 <= 'z' && c3 >= 'a' && c3 <= 'z' {
		lang = string([]byte{c1, c2, c3})
	}
	return timescale, duration, lang, true
}

func (t *mp4TrackTable) resolveELST(movieTimescale uint32) error {
	if len(t.rawELST) == 0 {
		return nil
	}
	b := t.rawELST
	if len(b) < 8 {
		return cmaf.ErrFallback{Reason: "mp4_invalid_elst"}
	}
	version := b[0]
	entryCount := binary.BigEndian.Uint32(b[4:8])
	if entryCount == 0 {
		return nil
	}
	if entryCount > 2 {
		return cmaf.ErrFallback{Reason: "mp4_complex_elst"}
	}

	type elstEntry struct {
		segDur        uint64
		mediaTime     int64
		mediaRateInt  int16
		mediaRateFrac int16
	}
	entries := make([]elstEntry, entryCount)
	pos := 8
	for i := uint32(0); i < entryCount; i++ {
		if version == 0 {
			if pos+12 > len(b) {
				return cmaf.ErrFallback{Reason: "mp4_invalid_elst"}
			}
			entries[i] = elstEntry{
				segDur:        uint64(binary.BigEndian.Uint32(b[pos : pos+4])),
				mediaTime:     int64(int32(binary.BigEndian.Uint32(b[pos+4 : pos+8]))),
				mediaRateInt:  int16(binary.BigEndian.Uint16(b[pos+8 : pos+10])),
				mediaRateFrac: int16(binary.BigEndian.Uint16(b[pos+10 : pos+12])),
			}
			pos += 12
		} else if version == 1 {
			if pos+20 > len(b) {
				return cmaf.ErrFallback{Reason: "mp4_invalid_elst"}
			}
			entries[i] = elstEntry{
				segDur:        binary.BigEndian.Uint64(b[pos : pos+8]),
				mediaTime:     int64(binary.BigEndian.Uint64(b[pos+8 : pos+16])),
				mediaRateInt:  int16(binary.BigEndian.Uint16(b[pos+16 : pos+18])),
				mediaRateFrac: int16(binary.BigEndian.Uint16(b[pos+18 : pos+20])),
			}
			pos += 20
		} else {
			return cmaf.ErrFallback{Reason: "mp4_invalid_elst"}
		}
	}

	var emptyDelayMedia int64
	var mediaStart int64

	if entryCount == 1 {
		e := entries[0]
		if e.mediaRateInt != 1 || e.mediaRateFrac != 0 || e.mediaTime < 0 {
			return cmaf.ErrFallback{Reason: "mp4_complex_elst"}
		}
		mediaStart = e.mediaTime
	} else {
		e0, e1 := entries[0], entries[1]
		if e0.mediaTime != -1 || e0.segDur == 0 {
			return cmaf.ErrFallback{Reason: "mp4_complex_elst"}
		}
		if e1.mediaTime < 0 || e1.mediaRateInt != 1 || e1.mediaRateFrac != 0 {
			return cmaf.ErrFallback{Reason: "mp4_complex_elst"}
		}
		emptyDelayMedia = cmaf.RescaleInt64(int64(e0.segDur), int64(t.cfg.Timescale), int64(movieTimescale))
		mediaStart = e1.mediaTime
	}

	t.editShift = emptyDelayMedia - mediaStart
	if t.editShift >= 0 {
		t.dtsShift = t.editShift
		t.ctsShift = 0
	} else if len(t.ctts) > 0 {
		t.dtsShift = 0
		t.ctsShift = int32(t.editShift)
	} else {
		t.dtsShift = t.editShift
		t.ctsShift = 0
	}
	return nil
}

func parseSTSDBox(b []byte, handlerType string, cfg *cmaf.TrackConfig) error {
	if len(b) < 16 {
		return cmaf.ErrFallback{Reason: "mp4_invalid_stsd"}
	}
	entryCount := binary.BigEndian.Uint32(b[4:8])
	if entryCount != 1 {
		return cmaf.ErrFallback{Reason: "mp4_multi_stsd"}
	}
	entrySize := int(binary.BigEndian.Uint32(b[8:12]))
	fourCC := string(b[12:16])
	if entrySize < 8 || 8+entrySize > len(b) {
		return cmaf.ErrFallback{Reason: "mp4_invalid_stsd"}
	}
	entry := b[16 : 8+entrySize]

	switch handlerType {
	case "vide":
		if fourCC == "encv" {
			return cmaf.ErrFallback{Reason: "mp4_encrypted"}
		}
		if len(entry) < 78 {
			return cmaf.ErrFallback{Reason: "mp4_invalid_video_stsd"}
		}
		cfg.Width = binary.BigEndian.Uint16(entry[24:26])
		cfg.Height = binary.BigEndian.Uint16(entry[26:28])
		children := entry[78:]
		var foundCfg bool
		err := walkMP4Boxes(children, func(child mp4Box) error {
			switch child.typ {
			case "sinf":
				return cmaf.ErrFallback{Reason: "mp4_encrypted"}
			case "pasp":
				if len(child.payload) >= 8 {
					cfg.PixelAspect = [2]uint32{
						binary.BigEndian.Uint32(child.payload[0:4]),
						binary.BigEndian.Uint32(child.payload[4:8]),
					}
				}
			case "colr":
				if len(child.payload) >= 10 && string(child.payload[0:4]) == "nclx" {
					ci := &cmaf.ColorInfo{
						ColourPrimaries:         binary.BigEndian.Uint16(child.payload[4:6]),
						TransferCharacteristics: binary.BigEndian.Uint16(child.payload[6:8]),
						MatrixCoefficients:      binary.BigEndian.Uint16(child.payload[8:10]),
					}
					if len(child.payload) >= 11 {
						ci.FullRange = (child.payload[10] & 0x80) != 0
					}
					cfg.ColorInfo = ci
				}
			case "mdcv":
				if len(child.payload) >= 24 {
					cfg.MasteringDisplay = append([]byte(nil), child.payload[:24]...)
				}
			case "clli":
				if len(child.payload) >= 4 {
					cfg.ContentLightLevel = append([]byte(nil), child.payload[:4]...)
				}
			case "dvcC", "dvvC", "dvwC":
				if len(child.payload) >= 4 {
					cfg.DVConfigBoxType = child.typ
					cfg.DVConfig = append([]byte(nil), child.payload...)
				}
			case "avcC":
				if fourCC != "avc1" && fourCC != "avc3" {
					return cmaf.ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.payload) < 7 || child.payload[0] != 1 {
					return cmaf.ErrFallback{Reason: "h264_invalid_avcc"}
				}
				cfg.Codec = cmaf.CodecH264
				cfg.CodecConfig = append([]byte(nil), child.payload...)
				cfg.NALLengthSize = int(child.payload[4]&0x03) + 1
				foundCfg = true
			case "hvcC":
				if fourCC != "hvc1" && fourCC != "hev1" && fourCC != "dvh1" && fourCC != "dvhe" {
					return cmaf.ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.payload) < 23 || child.payload[0] != 1 {
					return cmaf.ErrFallback{Reason: "hevc_invalid_hvcc"}
				}
				cfg.Codec = cmaf.CodecHEVC
				cfg.CodecConfig = append([]byte(nil), child.payload...)
				cfg.NALLengthSize = int(child.payload[21]&0x03) + 1
				if fourCC == "dvh1" || fourCC == "dvhe" {
					cfg.SampleEntryType = "dvh1"
				}
				foundCfg = true
			case "av1C":
				if fourCC != "av01" && fourCC != "dav1" {
					return cmaf.ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.payload) < 4 || child.payload[0] != 0x81 {
					return cmaf.ErrFallback{Reason: "av1_invalid_av1c"}
				}
				cfg.Codec = cmaf.CodecAV1
				cfg.CodecConfig = append([]byte(nil), child.payload...)
				if fourCC == "dav1" {
					cfg.SampleEntryType = "dav1"
				}
				foundCfg = true
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !foundCfg {
			return cmaf.ErrFallback{Reason: "mp4_unsupported_video_codec"}
		}
		return nil

	case "soun":
		if fourCC == "enca" {
			return cmaf.ErrFallback{Reason: "mp4_encrypted"}
		}
		if len(entry) < 28 {
			return cmaf.ErrFallback{Reason: "mp4_invalid_audio_stsd"}
		}
		soundVer := binary.BigEndian.Uint16(entry[8:10])
		cfg.Channels = binary.BigEndian.Uint16(entry[16:18])
		cfg.SampleSize = binary.BigEndian.Uint16(entry[18:20])
		cfg.SampleRate = binary.BigEndian.Uint32(entry[24:28]) >> 16
		childOff := 28
		switch soundVer {
		case 0:
		case 1:
			childOff = 44
		case 2:
			if len(entry) < 64 {
				return cmaf.ErrFallback{Reason: "mp4_invalid_audio_stsd"}
			}
			srBits := binary.BigEndian.Uint64(entry[28:36])
			if srBits != 0 {
				sr := math.Float64frombits(srBits)
				if sr > 0 && !math.IsNaN(sr) && !math.IsInf(sr, 0) {
					cfg.SampleRate = uint32(math.Round(sr))
				}
			}
			if ch := binary.BigEndian.Uint32(entry[36:40]); ch > 0 && ch <= 64 {
				cfg.Channels = uint16(ch)
			}
			childOff = 64
		default:
			return cmaf.ErrFallback{Reason: "mp4_unsupported_audio_stsd_version"}
		}
		if childOff > len(entry) {
			return cmaf.ErrFallback{Reason: "mp4_invalid_audio_stsd"}
		}
		children := entry[childOff:]
		var foundCfg bool
		err := walkMP4Boxes(children, func(child mp4Box) error {
			if child.typ == "sinf" {
				return cmaf.ErrFallback{Reason: "mp4_encrypted"}
			}
			switch fourCC {
			case "mp4a":
				if child.typ == "esds" {
					asc, objType, ok := parseESDSFullBox(child.payload)
					if !ok || objType != 0x40 || len(asc) < 2 {
						return cmaf.ErrFallback{Reason: "mp4_unsupported_audio_codec"}
					}
					cfg.Codec = cmaf.CodecAAC
					cfg.CodecConfig = asc
					foundCfg = true
				}
			case "Opus":
				if child.typ == "dOps" {
					dops, err := cmaf.OpusHeadToDOps(child.payload)
					if err != nil {
						return err
					}
					cfg.Codec = cmaf.CodecOpus
					cfg.CodecConfig = dops
					cfg.Channels = uint16(dops[1])
					cfg.SampleRate = 48000
					foundCfg = true
				}
			case "ac-3":
				if child.typ == "dac3" {
					if len(child.payload) < 3 {
						return cmaf.ErrFallback{Reason: "ac3_invalid_dac3"}
					}
					cfg.Codec = cmaf.CodecAC3
					cfg.CodecConfig = append([]byte(nil), child.payload[:3]...)
					foundCfg = true
				}
			case "ec-3":
				if child.typ == "dec3" {
					if len(child.payload) < 5 {
						return cmaf.ErrFallback{Reason: "eac3_invalid_dec3"}
					}
					cfg.Codec = cmaf.CodecEAC3
					cfg.CodecConfig = append([]byte(nil), child.payload...)
					foundCfg = true
				}
			case "fLaC":
				if child.typ == "dfLa" {
					dfla, err := cmaf.BuildDFLaPayload(child.payload)
					if err != nil {
						return err
					}
					cfg.Codec = cmaf.CodecFLAC
					cfg.CodecConfig = dfla
					if sr, ch, bd, ok := parseFLACMetadata(dfla); ok {
						cfg.SampleRate = sr
						cfg.Channels = ch
						cfg.SampleSize = bd
					}
					foundCfg = true
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !foundCfg {
			return cmaf.ErrFallback{Reason: "mp4_unsupported_audio_codec"}
		}
		if cfg.SampleRate == 0 {
			cfg.SampleRate = cfg.Timescale
		}
		return nil
	}

	return cmaf.ErrFallback{Reason: "mp4_unsupported_handler"}
}

func parseSTSZBox(b []byte, memSoFar int64) (constSize uint32, sampleCount uint32, sizes []uint32, mem int64, err error) {
	if len(b) < 12 {
		return 0, 0, nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stsz"}
	}
	constSize = binary.BigEndian.Uint32(b[4:8])
	sampleCount = binary.BigEndian.Uint32(b[8:12])
	if constSize != 0 {
		return constSize, sampleCount, nil, 0, nil
	}
	if uint64(len(b)) < 12+uint64(sampleCount)*4 {
		return 0, 0, nil, 0, cmaf.ErrFallback{Reason: "mp4_truncated_stsz"}
	}
	mem = int64(sampleCount) * 4
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return 0, 0, nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	sizes = make([]uint32, sampleCount)
	off := 12
	for i := uint32(0); i < sampleCount; i++ {
		sizes[i] = binary.BigEndian.Uint32(b[off : off+4])
		off += 4
	}
	return 0, sampleCount, sizes, mem, nil
}

func parseSTCOBox(b []byte, memSoFar int64) ([]uint32, int64, error) {
	if len(b) < 8 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stco"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*4 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_truncated_stco"}
	}
	mem := int64(count) * 4
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	offsets := make([]uint32, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		offsets[i] = binary.BigEndian.Uint32(b[off : off+4])
		off += 4
	}
	return offsets, mem, nil
}

func parseCO64Box(b []byte, memSoFar int64) ([]uint64, int64, error) {
	if len(b) < 8 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_co64"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_truncated_co64"}
	}
	mem := int64(count) * 8
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	offsets := make([]uint64, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		offsets[i] = binary.BigEndian.Uint64(b[off : off+8])
		off += 8
	}
	return offsets, mem, nil
}

func parseSTSCBox(b []byte, chunkCount uint32, memSoFar int64) ([]mp4STSCEntry, int64, error) {
	if len(b) < 8 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stsc"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if count == 0 || uint64(len(b)) < 8+uint64(count)*12 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_truncated_stsc"}
	}
	mem := int64(count) * 12
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	entries := make([]mp4STSCEntry, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		entries[i] = mp4STSCEntry{
			firstChunk:      binary.BigEndian.Uint32(b[off : off+4]),
			samplesPerChunk: binary.BigEndian.Uint32(b[off+4 : off+8]),
		}
		off += 12
	}
	if err := populateSTSCFirstSamples(entries); err != nil {
		return nil, 0, err
	}
	_ = chunkCount
	return entries, mem, nil
}

func parseSTTSBox(b []byte, memSoFar int64) ([]mp4STTSEntry, []mp4TimeCheckpoint, int64, int64, error) {
	if len(b) < 8 {
		return nil, nil, 0, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stts"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, nil, 0, 0, cmaf.ErrFallback{Reason: "mp4_truncated_stts"}
	}
	mem := int64(count) * 8
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return nil, nil, 0, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	entries := make([]mp4STTSEntry, 0, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		cnt := binary.BigEndian.Uint32(b[off : off+4])
		delta := binary.BigEndian.Uint32(b[off+4 : off+8])
		off += 8
		if cnt == 0 {
			continue
		}
		entries = append(entries, mp4STTSEntry{count: cnt, delta: delta})
	}
	checkpoints, curDTS, ckMem, err := buildSTTSCheckpoints(entries, memSoFar+mem)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	mem += ckMem
	return entries, checkpoints, curDTS, mem, nil
}

func parseCTTSBox(b []byte, memSoFar int64) ([]mp4CTTSEntry, []mp4CTSCheckpoint, int64, error) {
	if len(b) < 8 {
		return nil, nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_ctts"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, nil, 0, cmaf.ErrFallback{Reason: "mp4_truncated_ctts"}
	}
	mem := int64(count) * 8
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return nil, nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	entries := make([]mp4CTTSEntry, 0, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		cnt := binary.BigEndian.Uint32(b[off : off+4])
		cts := int32(binary.BigEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if cnt == 0 {
			continue
		}
		entries = append(entries, mp4CTTSEntry{count: cnt, offset: cts})
	}
	checkpoints, ckMem, err := buildCTTSCheckpoints(entries, memSoFar+mem)
	if err != nil {
		return nil, nil, 0, err
	}
	mem += ckMem
	return entries, checkpoints, mem, nil
}

func parseSTSSBox(b []byte, memSoFar int64) ([]uint32, int64, error) {
	if len(b) < 8 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stss"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*4 {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_truncated_stss"}
	}
	mem := int64(count) * 4
	if memSoFar+mem > cmaf.MaxIndexMemoryBytes {
		return nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
	}
	syncs := make([]uint32, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		syncs[i] = binary.BigEndian.Uint32(b[off : off+4])
		off += 4
	}
	return syncs, mem, nil
}

func populateSTSCFirstSamples(entries []mp4STSCEntry) error {
	if len(entries) == 0 {
		return cmaf.ErrFallback{Reason: "mp4_truncated_stsc"}
	}
	var cumSamples uint64
	for i := range entries {
		firstChunk := entries[i].firstChunk
		spc := entries[i].samplesPerChunk
		if firstChunk == 0 || spc == 0 || (i > 0 && firstChunk <= entries[i-1].firstChunk) {
			return cmaf.ErrFallback{Reason: "mp4_invalid_stsc"}
		}
		if i > 0 {
			chunksInPrev := uint64(firstChunk - entries[i-1].firstChunk)
			cumSamples += chunksInPrev * uint64(entries[i-1].samplesPerChunk)
			if cumSamples > math.MaxUint32 {
				return cmaf.ErrFallback{Reason: "mp4_invalid_stsc"}
			}
		}
		entries[i].firstSample = uint32(cumSamples)
	}
	return nil
}

func buildSTTSCheckpoints(entries []mp4STTSEntry, memSoFar int64) ([]mp4TimeCheckpoint, int64, int64, error) {
	var checkpoints []mp4TimeCheckpoint
	var curSample uint32
	var curDTS int64
	var nextCk uint32

	for i, e := range entries {
		if e.count == 0 {
			continue
		}
		runEnd := curSample + e.count
		if runEnd < curSample {
			return nil, 0, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stts"}
		}
		for nextCk < runEnd {
			inRun := nextCk - curSample
			checkpoints = append(checkpoints, mp4TimeCheckpoint{
				sampleIdx:   nextCk,
				entryIdx:    uint32(i),
				entryOffset: inRun,
				cumDTS:      curDTS + int64(inRun)*int64(e.delta),
			})
			if memSoFar+int64(len(checkpoints))*24 > cmaf.MaxIndexMemoryBytes {
				return nil, 0, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
			}
			if nextCk > math.MaxUint32-cmaf.MP4TimeCheckpointInterval {
				nextCk = math.MaxUint32
				break
			}
			nextCk += cmaf.MP4TimeCheckpointInterval
		}
		curSample = runEnd
		curDTS += int64(e.count) * int64(e.delta)
	}
	return checkpoints, curDTS, int64(len(checkpoints)) * 24, nil
}

func buildCTTSCheckpoints(entries []mp4CTTSEntry, memSoFar int64) ([]mp4CTSCheckpoint, int64, error) {
	var checkpoints []mp4CTSCheckpoint
	var curSample uint32
	var nextCk uint32

	for i, e := range entries {
		if e.count == 0 {
			continue
		}
		runEnd := curSample + e.count
		if runEnd < curSample {
			return nil, 0, cmaf.ErrFallback{Reason: "mp4_invalid_ctts"}
		}
		for nextCk < runEnd {
			checkpoints = append(checkpoints, mp4CTSCheckpoint{
				sampleIdx:   nextCk,
				entryIdx:    uint32(i),
				entryOffset: nextCk - curSample,
			})
			if memSoFar+int64(len(checkpoints))*12 > cmaf.MaxIndexMemoryBytes {
				return nil, 0, cmaf.ErrFallback{Reason: "mp4_index_too_large"}
			}
			if nextCk > math.MaxUint32-cmaf.MP4TimeCheckpointInterval {
				nextCk = math.MaxUint32
				break
			}
			nextCk += cmaf.MP4TimeCheckpointInterval
		}
		curSample = runEnd
	}
	return checkpoints, int64(len(checkpoints)) * 12, nil
}

func (t *mp4TrackTable) chunkCount() uint32 {
	if len(t.co64) > 0 {
		return uint32(len(t.co64))
	}
	return uint32(len(t.stco32))
}

func (t *mp4TrackTable) chunkOffset(chunkIdx uint32) (int64, bool) {
	if len(t.co64) > 0 {
		if int(chunkIdx) >= len(t.co64) {
			return 0, false
		}
		return int64(t.co64[chunkIdx]), true
	}
	if int(chunkIdx) >= len(t.stco32) {
		return 0, false
	}
	return int64(t.stco32[chunkIdx]), true
}

func (t *mp4TrackTable) dtsAt(idx int) int64 {
	if idx <= 0 || len(t.stts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / cmaf.MP4TimeCheckpointInterval)
	var eIdx, eOff, curSample uint32
	var dts int64
	if ckIdx < len(t.sttsCheckpts) {
		ck := t.sttsCheckpts[ckIdx]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
		dts = ck.cumDTS
	} else if len(t.sttsCheckpts) > 0 {
		ck := t.sttsCheckpts[len(t.sttsCheckpts)-1]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
		dts = ck.cumDTS
	}
	for int(eIdx) < len(t.stts) && curSample < uIdx {
		avail := t.stts[eIdx].count - eOff
		need := uIdx - curSample
		if need < avail {
			dts += int64(need) * int64(t.stts[eIdx].delta)
			return dts
		}
		dts += int64(avail) * int64(t.stts[eIdx].delta)
		curSample += avail
		eIdx++
		eOff = 0
	}
	return dts
}

func (t *mp4TrackTable) ctsAt(idx int) int32 {
	if idx < 0 || len(t.ctts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / cmaf.MP4TimeCheckpointInterval)
	var eIdx, eOff, curSample uint32
	if ckIdx < len(t.cttsCheckpts) {
		ck := t.cttsCheckpts[ckIdx]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	} else if len(t.cttsCheckpts) > 0 {
		ck := t.cttsCheckpts[len(t.cttsCheckpts)-1]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	}
	for int(eIdx) < len(t.ctts) {
		avail := t.ctts[eIdx].count - eOff
		if uIdx < curSample+avail {
			return t.ctts[eIdx].offset
		}
		curSample += avail
		eIdx++
		eOff = 0
	}
	return 0
}

func (t *mp4TrackTable) locateSampleChunk(sampleIdx uint32) (chunkIdx uint32, chunkFirstSample uint32, spc uint32, ok bool) {
	if len(t.stsc) == 0 || sampleIdx >= t.sampleCount {
		return 0, 0, 0, false
	}
	pos := sort.Search(len(t.stsc), func(i int) bool {
		return t.stsc[i].firstSample > sampleIdx
	}) - 1
	if pos < 0 {
		return 0, 0, 0, false
	}
	e := t.stsc[pos]
	rel := sampleIdx - e.firstSample
	chunkDelta := rel / e.samplesPerChunk
	chunkIdx = (e.firstChunk - 1) + chunkDelta
	chunkFirstSample = e.firstSample + chunkDelta*e.samplesPerChunk
	return chunkIdx, chunkFirstSample, e.samplesPerChunk, true
}

func (t *mp4TrackTable) sampleOffsetAndSize(idx int) (int64, uint32, error) {
	if idx < 0 || uint32(idx) >= t.sampleCount {
		return 0, 0, cmaf.ErrFallback{Reason: "mp4_sample_out_of_range"}
	}
	chunkIdx, chunkFirstSample, _, ok := t.locateSampleChunk(uint32(idx))
	if !ok {
		return 0, 0, cmaf.ErrFallback{Reason: "mp4_invalid_stsc_lookup"}
	}
	base, ok := t.chunkOffset(chunkIdx)
	if !ok {
		return 0, 0, cmaf.ErrFallback{Reason: "mp4_chunk_out_of_range"}
	}
	if t.constSize != 0 {
		off := base + int64(uint32(idx)-chunkFirstSample)*int64(t.constSize)
		return off, t.constSize, nil
	}
	off := base
	for s := int(chunkFirstSample); s < idx; s++ {
		off += int64(t.sampleSizes[s])
	}
	return off, t.sampleSizes[idx], nil
}
