package fmp4

import (
	"encoding/binary"
	"io"
	"sort"
)

type mp4Index struct {
	fileSize       int64
	movieTimescale uint32
	movieDuration  uint64
	video          *mp4TrackTable
	audio          *mp4TrackTable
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
	firstChunk      uint32 // 1-based
	samplesPerChunk uint32
	firstSample     uint32 // 0-based cumulative sample index at firstChunk
}

type mp4TrackTable struct {
	cfg           TrackConfig
	sampleCount   uint32
	constSize     uint32   // non-zero when stsz has uniform sample size
	sampleSizes   []uint32 // nil when constSize != 0
	stco32        []uint32 // populated when stco is present
	co64          []uint64 // populated when co64 is present
	stsc          []mp4STSCEntry
	stss          []uint32 // 1-based sync sample indices; nil means all samples are sync
	hasSTSS       bool
	stts          []mp4STTSEntry
	sttsCheckpts  []mp4TimeCheckpoint
	ctts          []mp4CTTSEntry
	cttsCheckpts  []mp4CTSCheckpoint
	totalDuration int64

	// Edit list timing adjustments (in track media timescale):
	// effectivePTS(i) = dts(i) + cts(i) + editShift
	// Muxing uses adjDTS(i) = dts(i) + dtsShift, adjCTS(i) = cts(i) + ctsShift,
	// with dtsShift + ctsShift == editShift and adjDTS >= 0 for all emitted samples.
	editShift int64
	dtsShift  int64
	ctsShift  int32
	rawELST   []byte
}

// IndexMP4 parses an ISO BMFF / MP4 / MOV container via bounded io.ReaderAt calls
// and builds an in-memory sample index for the selected 0-based container track
// indices (pass < 0 to omit a video or audio track).
func IndexMP4(r io.ReaderAt, size int64, videoTrackIdx, audioTrackIdx int) (*Index, error) {
	if r == nil || size < 16 {
		return nil, ErrFallback{Reason: "mp4_too_small"}
	}
	if videoTrackIdx < 0 && audioTrackIdx < 0 {
		return nil, ErrFallback{Reason: "no_tracks_selected"}
	}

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
			return nil, ErrFallback{Reason: "mp4_read_header_failed"}
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		hdrLen := int64(8)
		if boxSize == 1 {
			if offset+16 > size {
				return nil, ErrFallback{Reason: "mp4_truncated_box"}
			}
			if n2, err := r.ReadAt(hdr[8:16], offset+8); err != nil && n2 < 8 {
				return nil, ErrFallback{Reason: "mp4_read_header_failed"}
			}
			u := binary.BigEndian.Uint64(hdr[8:16])
			if u < 16 || u > uint64(size-offset) {
				return nil, ErrFallback{Reason: "mp4_invalid_box_size"}
			}
			boxSize = int64(u)
			hdrLen = 16
		} else if boxSize == 0 {
			boxSize = size - offset
		}
		if boxSize < hdrLen || offset+boxSize > size {
			return nil, ErrFallback{Reason: "mp4_invalid_box_size"}
		}

		switch boxType {
		case "moof", "mfra":
			return nil, ErrFallback{Reason: "mp4_fragmented"}
		case "moov":
			if foundMoov {
				return nil, ErrFallback{Reason: "mp4_multiple_moov"}
			}
			payloadSize := boxSize - hdrLen
			if payloadSize <= 0 {
				return nil, ErrFallback{Reason: "mp4_empty_moov"}
			}
			if payloadSize > MaxMP4MoovBytes {
				return nil, ErrFallback{Reason: "mp4_moov_too_large"}
			}
			moovOffset = offset + hdrLen
			moovSize = payloadSize
			foundMoov = true
		}
		offset += boxSize
	}

	if !foundMoov {
		return nil, ErrFallback{Reason: "mp4_no_moov"}
	}

	moov := make([]byte, moovSize)
	if _, err := readFullAt(r, moov, moovOffset); err != nil {
		return nil, ErrFallback{Reason: "mp4_read_moov_failed"}
	}

	return parseMP4MoovIndex(moov, size, videoTrackIdx, audioTrackIdx)
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	n, err := r.ReadAt(buf, off)
	if err == io.EOF && n == len(buf) {
		return n, nil
	}
	return n, err
}

func parseMP4MoovIndex(moov []byte, fileSize int64, videoTrackIdx, audioTrackIdx int) (*Index, error) {
	var (
		movieTimescale uint32
		movieDuration  uint64
		hasMVHD        bool
		trakIdx        int
		videoTable     *mp4TrackTable
		audioTable     *mp4TrackTable
		memUsed        int64
	)

	err := walkMP4Boxes(moov, func(box mp4Box) error {
		switch box.typ {
		case "mvex":
			return ErrFallback{Reason: "mp4_fragmented"}
		case "mvhd":
			ts, dur, ok := parseMVHDBox(box.payload)
			if !ok {
				return ErrFallback{Reason: "mp4_invalid_mvhd"}
			}
			movieTimescale, movieDuration, hasMVHD = ts, dur, true
		case "trak":
			curIdx := trakIdx
			trakIdx++
			wantVideo := curIdx == videoTrackIdx
			wantAudio := curIdx == audioTrackIdx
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
			if memUsed > MaxIndexMemoryBytes {
				return ErrFallback{Reason: "mp4_index_too_large"}
			}
			if wantVideo {
				tbl.cfg.TrackID = 1
				videoTable = tbl
			} else {
				tbl.cfg.TrackID = 2
				audioTable = tbl
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasMVHD || movieTimescale == 0 {
		return nil, ErrFallback{Reason: "mp4_missing_mvhd"}
	}
	if videoTrackIdx >= 0 && videoTable == nil {
		return nil, ErrFallback{Reason: "video_track_not_found"}
	}
	if audioTrackIdx >= 0 && audioTable == nil {
		return nil, ErrFallback{Reason: "audio_track_not_found"}
	}
	// If audio-only, assign TrackID 1 for clean CMAF init.
	if videoTable == nil && audioTable != nil {
		audioTable.cfg.TrackID = 1
	}

	// Resolve edit lists now that movieTimescale is guaranteed to be known.
	if videoTable != nil {
		if err := videoTable.resolveELST(movieTimescale); err != nil {
			return nil, err
		}
	}
	if audioTable != nil {
		if err := audioTable.resolveELST(movieTimescale); err != nil {
			return nil, err
		}
	}

	// Compute overall duration in 100ns ticks.
	var durationTicks int64
	if movieDuration > 0 {
		durationTicks = rescaleInt64(int64(movieDuration), TicksPerSecond, int64(movieTimescale))
	}
	if videoTable != nil && videoTable.totalDuration > 0 {
		vt := rescaleInt64(videoTable.totalDuration+videoTable.editShift, TicksPerSecond, int64(videoTable.cfg.Timescale))
		if vt > durationTicks {
			durationTicks = vt
		}
	}
	if durationTicks <= 0 && audioTable != nil && audioTable.totalDuration > 0 {
		durationTicks = rescaleInt64(audioTable.totalDuration+audioTable.editShift, TicksPerSecond, int64(audioTable.cfg.Timescale))
	}

	// Build video keyframes table.
	var keyframes []Keyframe
	if videoTable != nil && videoTable.sampleCount > 0 {
		kfCount := int(videoTable.sampleCount)
		if videoTable.hasSTSS {
			kfCount = len(videoTable.stss)
		}
		kfMem := int64(kfCount) * 40
		if memUsed+kfMem > MaxIndexMemoryBytes {
			return nil, ErrFallback{Reason: "mp4_index_too_large"}
		}
		memUsed += kfMem
		keyframes = make([]Keyframe, 0, kfCount)

		if videoTable.hasSTSS {
			for _, syncOneBased := range videoTable.stss {
				if syncOneBased == 0 || syncOneBased > videoTable.sampleCount {
					continue
				}
				idx := int(syncOneBased - 1)
				dts := videoTable.dtsAt(idx)
				cts := int64(videoTable.ctsAt(idx))
				pts := dts + cts + videoTable.editShift
				off, _, err := videoTable.sampleOffsetAndSize(idx)
				if err != nil {
					return nil, err
				}
				keyframes = append(keyframes, Keyframe{
					SampleIndex: idx,
					PTS:         pts,
					DTS:         dts + videoTable.dtsShift,
					TimeTicks:   rescaleInt64(pts, TicksPerSecond, int64(videoTable.cfg.Timescale)),
					Offset:      off,
				})
			}
		} else {
			// No stss box: all video samples are sync samples (all-intra).
			for idx := 0; idx < int(videoTable.sampleCount); idx++ {
				dts := videoTable.dtsAt(idx)
				cts := int64(videoTable.ctsAt(idx))
				pts := dts + cts + videoTable.editShift
				off, _, err := videoTable.sampleOffsetAndSize(idx)
				if err != nil {
					return nil, err
				}
				keyframes = append(keyframes, Keyframe{
					SampleIndex: idx,
					PTS:         pts,
					DTS:         dts + videoTable.dtsShift,
					TimeTicks:   rescaleInt64(pts, TicksPerSecond, int64(videoTable.cfg.Timescale)),
					Offset:      off,
				})
			}
		}
	}

	idx := &Index{
		Container:     "mp4",
		DurationTicks: durationTicks,
		Keyframes:     keyframes,
		memoryBytes:   memUsed,
		mp4: &mp4Index{
			fileSize:       fileSize,
			movieTimescale: movieTimescale,
			movieDuration:  movieDuration,
			video:          videoTable,
			audio:          audioTable,
		},
	}
	if videoTable != nil {
		cfg := videoTable.cfg
		idx.VideoTrack = &cfg
	}
	if audioTable != nil {
		cfg := audioTable.cfg
		idx.AudioTrack = &cfg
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
				return ErrFallback{Reason: "mp4_invalid_tkhd"}
			}
			hasTKHD, tkhdW, tkhdH, rotated = true, w, h, rot
		case "edts":
			return walkMP4Boxes(box.payload, func(eb mp4Box) error {
				if eb.typ == "elst" {
					if rawELST != nil {
						return ErrFallback{Reason: "mp4_complex_elst"}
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
						return ErrFallback{Reason: "mp4_invalid_mdhd"}
					}
					mdhdTS, mdhdDur, lang = ts, dur, l
				case "hdlr":
					if len(mb.payload) < 12 {
						return ErrFallback{Reason: "mp4_invalid_hdlr"}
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
		return nil, 0, ErrFallback{Reason: "mp4_incomplete_trak"}
	}
	if handlerType != expectedHandler {
		if expectedHandler == "vide" {
			return nil, 0, ErrFallback{Reason: "video_track_not_found"}
		}
		return nil, 0, ErrFallback{Reason: "audio_track_not_found"}
	}
	if expectedHandler == "vide" && rotated {
		return nil, 0, ErrFallback{Reason: "mp4_rotated_video"}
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
			return ErrFallback{Reason: "mp4_stz2_unsupported"}
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(stsdPayload) < 16 || len(sttsPayload) < 8 || len(stscPayload) < 8 || len(stszPayload) < 12 {
		return nil, 0, ErrFallback{Reason: "mp4_incomplete_stbl"}
	}
	if len(stcoPayload) == 0 && len(co64Payload) == 0 {
		return nil, 0, ErrFallback{Reason: "mp4_missing_chunk_offsets"}
	}

	cfg := TrackConfig{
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
			return nil, 0, ErrFallback{Reason: "mp4_missing_video_dimensions"}
		}
	}

	tbl := &mp4TrackTable{
		cfg:     cfg,
		rawELST: rawELST,
	}
	mem := int64(256 + len(cfg.CodecConfig))

	// stsz
	constSize, sampleCount, sampleSizes, stszMem, err := parseSTSZBox(stszPayload, memAlready+mem)
	if err != nil {
		return nil, 0, err
	}
	tbl.constSize = constSize
	tbl.sampleCount = sampleCount
	tbl.sampleSizes = sampleSizes
	mem += stszMem

	// stco / co64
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

	// stsc
	stsc, stscMem, err := parseSTSCBox(stscPayload, tbl.chunkCount(), memAlready+mem)
	if err != nil {
		return nil, 0, err
	}
	tbl.stsc = stsc
	mem += stscMem

	// stts + 1024-sample checkpoints
	stts, sttsCk, totalDur, sttsMem, err := parseSTTSBox(sttsPayload, memAlready+mem)
	if err != nil {
		return nil, 0, err
	}
	tbl.stts = stts
	tbl.sttsCheckpts = sttsCk
	tbl.totalDuration = totalDur
	mem += sttsMem

	// ctts + 1024-sample checkpoints (optional)
	if len(cttsPayload) > 0 {
		ctts, cttsCk, cttsMem, err := parseCTTSBox(cttsPayload, memAlready+mem)
		if err != nil {
			return nil, 0, err
		}
		tbl.ctts = ctts
		tbl.cttsCheckpts = cttsCk
		mem += cttsMem
	}

	// stss (optional)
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
		return ErrFallback{Reason: "mp4_invalid_elst"}
	}
	version := b[0]
	entryCount := binary.BigEndian.Uint32(b[4:8])
	if entryCount == 0 {
		return nil
	}
	if entryCount > 2 {
		return ErrFallback{Reason: "mp4_complex_elst"}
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
				return ErrFallback{Reason: "mp4_invalid_elst"}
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
				return ErrFallback{Reason: "mp4_invalid_elst"}
			}
			entries[i] = elstEntry{
				segDur:        binary.BigEndian.Uint64(b[pos : pos+8]),
				mediaTime:     int64(binary.BigEndian.Uint64(b[pos+8 : pos+16])),
				mediaRateInt:  int16(binary.BigEndian.Uint16(b[pos+16 : pos+18])),
				mediaRateFrac: int16(binary.BigEndian.Uint16(b[pos+18 : pos+20])),
			}
			pos += 20
		} else {
			return ErrFallback{Reason: "mp4_invalid_elst"}
		}
	}

	var emptyDelayMedia int64
	var mediaStart int64

	if entryCount == 1 {
		e := entries[0]
		if e.mediaRateInt != 1 || e.mediaRateFrac != 0 || e.mediaTime < 0 {
			return ErrFallback{Reason: "mp4_complex_elst"}
		}
		mediaStart = e.mediaTime
	} else {
		// 2-entry elst: empty edit followed by normal playback entry.
		e0, e1 := entries[0], entries[1]
		if e0.mediaTime != -1 || e0.segDur == 0 {
			return ErrFallback{Reason: "mp4_complex_elst"}
		}
		if e1.mediaTime < 0 || e1.mediaRateInt != 1 || e1.mediaRateFrac != 0 {
			return ErrFallback{Reason: "mp4_complex_elst"}
		}
		emptyDelayMedia = rescaleInt64(int64(e0.segDur), int64(t.cfg.Timescale), int64(movieTimescale))
		mediaStart = e1.mediaTime
	}

	t.editShift = emptyDelayMedia - mediaStart
	if t.editShift >= 0 {
		t.dtsShift = t.editShift
		t.ctsShift = 0
	} else if len(t.ctts) > 0 {
		// Video with B-frame CTS priming: keep tfdt monotonic from 0 and shift CTSOffset.
		t.dtsShift = 0
		t.ctsShift = int32(t.editShift)
	} else {
		// Audio encoder priming (e.g., AAC 1024-sample priming): shift DTS and skip priming samples < 0.
		t.dtsShift = t.editShift
		t.ctsShift = 0
	}
	return nil
}

func parseSTSDBox(b []byte, handlerType string, cfg *TrackConfig) error {
	if len(b) < 16 {
		return ErrFallback{Reason: "mp4_invalid_stsd"}
	}
	entryCount := binary.BigEndian.Uint32(b[4:8])
	if entryCount != 1 {
		return ErrFallback{Reason: "mp4_multi_stsd"}
	}
	entrySize := int(binary.BigEndian.Uint32(b[8:12]))
	fourCC := string(b[12:16])
	if entrySize < 8 || 8+entrySize > len(b) {
		return ErrFallback{Reason: "mp4_invalid_stsd"}
	}
	entry := b[16 : 8+entrySize]

	switch handlerType {
	case "vide":
		if fourCC == "encv" {
			return ErrFallback{Reason: "mp4_encrypted"}
		}
		if len(entry) < 78 {
			return ErrFallback{Reason: "mp4_invalid_video_stsd"}
		}
		cfg.Width = binary.BigEndian.Uint16(entry[24:26])
		cfg.Height = binary.BigEndian.Uint16(entry[26:28])
		children := entry[78:]
		var foundCfg bool
		err := walkMP4Boxes(children, func(child mp4Box) error {
			switch child.typ {
			case "sinf":
				return ErrFallback{Reason: "mp4_encrypted"}
			case "pasp":
				if len(child.payload) >= 8 {
					cfg.PixelAspect = [2]uint32{
						binary.BigEndian.Uint32(child.payload[0:4]),
						binary.BigEndian.Uint32(child.payload[4:8]),
					}
				}
			case "colr":
				if len(child.payload) >= 10 && string(child.payload[0:4]) == "nclx" {
					ci := &ColorInfo{
						ColourPrimaries:         binary.BigEndian.Uint16(child.payload[4:6]),
						TransferCharacteristics: binary.BigEndian.Uint16(child.payload[6:8]),
						MatrixCoefficients:      binary.BigEndian.Uint16(child.payload[8:10]),
					}
					if len(child.payload) >= 11 {
						ci.FullRange = (child.payload[10] & 0x80) != 0
					}
					cfg.ColorInfo = ci
				}
			case "avcC":
				if fourCC != "avc1" && fourCC != "avc3" {
					return ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.payload) < 7 || child.payload[0] != 1 {
					return ErrFallback{Reason: "h264_invalid_avcc"}
				}
				cfg.Codec = CodecH264
				cfg.CodecConfig = append([]byte(nil), child.payload...)
				cfg.NALLengthSize = int(child.payload[4]&0x03) + 1
				foundCfg = true
			case "hvcC":
				if fourCC != "hvc1" && fourCC != "hev1" {
					return ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.payload) < 23 || child.payload[0] != 1 {
					return ErrFallback{Reason: "hevc_invalid_hvcc"}
				}
				cfg.Codec = CodecHEVC
				cfg.CodecConfig = append([]byte(nil), child.payload...)
				cfg.NALLengthSize = int(child.payload[21]&0x03) + 1
				foundCfg = true
			case "av1C":
				if fourCC != "av01" {
					return ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.payload) < 4 || child.payload[0] != 0x81 {
					return ErrFallback{Reason: "av1_invalid_av1c"}
				}
				cfg.Codec = CodecAV1
				cfg.CodecConfig = append([]byte(nil), child.payload...)
				foundCfg = true
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !foundCfg {
			return ErrFallback{Reason: "mp4_unsupported_video_codec"}
		}
		return nil

	case "soun":
		if fourCC == "enca" {
			return ErrFallback{Reason: "mp4_encrypted"}
		}
		if len(entry) < 28 {
			return ErrFallback{Reason: "mp4_invalid_audio_stsd"}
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
				return ErrFallback{Reason: "mp4_invalid_audio_stsd"}
			}
			// SoundSampleEntry v2 carries float64 sample rate at [28:36] and uint32 channels at [36:40].
			srBits := binary.BigEndian.Uint64(entry[28:36])
			if srBits != 0 {
				sr := uint32(float64FromBits(srBits))
				if sr > 0 {
					cfg.SampleRate = sr
				}
			}
			if ch := binary.BigEndian.Uint32(entry[36:40]); ch > 0 && ch <= 64 {
				cfg.Channels = uint16(ch)
			}
			childOff = 64
		default:
			return ErrFallback{Reason: "mp4_unsupported_audio_stsd_version"}
		}
		if childOff > len(entry) {
			return ErrFallback{Reason: "mp4_invalid_audio_stsd"}
		}
		children := entry[childOff:]
		var foundCfg bool
		err := walkMP4Boxes(children, func(child mp4Box) error {
			if child.typ == "sinf" {
				return ErrFallback{Reason: "mp4_encrypted"}
			}
			switch fourCC {
			case "mp4a":
				if child.typ == "esds" {
					asc, objType, ok := parseESDSFullBox(child.payload)
					if !ok || objType != 0x40 || len(asc) < 2 {
						return ErrFallback{Reason: "mp4_unsupported_audio_codec"}
					}
					cfg.Codec = CodecAAC
					cfg.CodecConfig = asc
					foundCfg = true
				}
			case "Opus":
				if child.typ == "dOps" {
					dops, err := OpusHeadToDOps(child.payload)
					if err != nil {
						return err
					}
					cfg.Codec = CodecOpus
					cfg.CodecConfig = dops
					cfg.Channels = uint16(dops[1])
					cfg.SampleRate = 48000
					foundCfg = true
				}
			case "ac-3":
				if child.typ == "dac3" {
					if len(child.payload) < 3 {
						return ErrFallback{Reason: "ac3_invalid_dac3"}
					}
					cfg.Codec = CodecAC3
					cfg.CodecConfig = append([]byte(nil), child.payload[:3]...)
					foundCfg = true
				}
			case "ec-3":
				if child.typ == "dec3" {
					if len(child.payload) < 5 {
						return ErrFallback{Reason: "eac3_invalid_dec3"}
					}
					cfg.Codec = CodecEAC3
					cfg.CodecConfig = append([]byte(nil), child.payload...)
					foundCfg = true
				}
			case "fLaC":
				if child.typ == "dfLa" {
					dfla, err := BuildDFLaPayload(child.payload)
					if err != nil {
						return err
					}
					cfg.Codec = CodecFLAC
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
			return ErrFallback{Reason: "mp4_unsupported_audio_codec"}
		}
		if cfg.SampleRate == 0 {
			cfg.SampleRate = cfg.Timescale
		}
		return nil
	}

	return ErrFallback{Reason: "mp4_unsupported_handler"}
}

func float64FromBits(b uint64) float64 {
	// Avoid importing math just for Float64frombits if needed — actually math is stdlib and clean.
	// Using IEEE 754 decode cleanly via math package in demux_mkv.go; let's keep a local bit-exact helper.
	sign := (b >> 63) & 1
	exp := int((b>>52)&0x7FF) - 1023
	frac := b & ((1 << 52) - 1)
	if exp == 1024 || exp < 0 || sign != 0 {
		return 0
	}
	val := uint64(1)<<52 | frac
	if exp >= 52 {
		return float64(val << uint(exp-52))
	}
	return float64(val >> uint(52-exp))
}

func parseSTSZBox(b []byte, memSoFar int64) (constSize uint32, sampleCount uint32, sizes []uint32, mem int64, err error) {
	if len(b) < 12 {
		return 0, 0, nil, 0, ErrFallback{Reason: "mp4_invalid_stsz"}
	}
	constSize = binary.BigEndian.Uint32(b[4:8])
	sampleCount = binary.BigEndian.Uint32(b[8:12])
	if constSize != 0 {
		return constSize, sampleCount, nil, 0, nil
	}
	if uint64(len(b)) < 12+uint64(sampleCount)*4 {
		return 0, 0, nil, 0, ErrFallback{Reason: "mp4_truncated_stsz"}
	}
	mem = int64(sampleCount) * 4
	if memSoFar+mem > MaxIndexMemoryBytes {
		return 0, 0, nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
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
		return nil, 0, ErrFallback{Reason: "mp4_invalid_stco"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*4 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_stco"}
	}
	mem := int64(count) * 4
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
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
		return nil, 0, ErrFallback{Reason: "mp4_invalid_co64"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_co64"}
	}
	mem := int64(count) * 8
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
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
		return nil, 0, ErrFallback{Reason: "mp4_invalid_stsc"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if count == 0 || uint64(len(b)) < 8+uint64(count)*12 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_stsc"}
	}
	mem := int64(count) * 12
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
	}
	entries := make([]mp4STSCEntry, count)
	off := 8
	var cumSamples uint64
	for i := uint32(0); i < count; i++ {
		firstChunk := binary.BigEndian.Uint32(b[off : off+4])
		spc := binary.BigEndian.Uint32(b[off+4 : off+8])
		off += 12
		if firstChunk == 0 || spc == 0 || (i > 0 && firstChunk <= entries[i-1].firstChunk) {
			return nil, 0, ErrFallback{Reason: "mp4_invalid_stsc"}
		}
		if i > 0 {
			chunksInPrev := uint64(firstChunk - entries[i-1].firstChunk)
			cumSamples += chunksInPrev * uint64(entries[i-1].samplesPerChunk)
		}
		entries[i] = mp4STSCEntry{
			firstChunk:      firstChunk,
			samplesPerChunk: spc,
			firstSample:     uint32(cumSamples),
		}
	}
	_ = chunkCount
	return entries, mem, nil
}

func parseSTTSBox(b []byte, memSoFar int64) ([]mp4STTSEntry, []mp4TimeCheckpoint, int64, int64, error) {
	if len(b) < 8 {
		return nil, nil, 0, 0, ErrFallback{Reason: "mp4_invalid_stts"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, nil, 0, 0, ErrFallback{Reason: "mp4_truncated_stts"}
	}
	mem := int64(count) * 8
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, nil, 0, 0, ErrFallback{Reason: "mp4_index_too_large"}
	}
	entries := make([]mp4STTSEntry, 0, count)
	var checkpoints []mp4TimeCheckpoint
	var curSample uint32
	var curDTS int64
	var nextCk uint32

	off := 8
	for i := uint32(0); i < count; i++ {
		cnt := binary.BigEndian.Uint32(b[off : off+4])
		delta := binary.BigEndian.Uint32(b[off+4 : off+8])
		off += 8
		if cnt == 0 {
			continue
		}
		entryIdx := uint32(len(entries))
		entries = append(entries, mp4STTSEntry{count: cnt, delta: delta})

		// Emit 1024-sample checkpoints covered by this RLE run.
		runEnd := curSample + cnt
		for nextCk < runEnd {
			inRun := nextCk - curSample
			checkpoints = append(checkpoints, mp4TimeCheckpoint{
				sampleIdx:   nextCk,
				entryIdx:    entryIdx,
				entryOffset: inRun,
				cumDTS:      curDTS + int64(inRun)*int64(delta),
			})
			nextCk += MP4TimeCheckpointInterval
			if memSoFar+mem+int64(len(checkpoints))*24 > MaxIndexMemoryBytes {
				return nil, nil, 0, 0, ErrFallback{Reason: "mp4_index_too_large"}
			}
		}
		curSample = runEnd
		curDTS += int64(cnt) * int64(delta)
	}
	mem += int64(len(checkpoints)) * 24
	return entries, checkpoints, curDTS, mem, nil
}

func parseCTTSBox(b []byte, memSoFar int64) ([]mp4CTTSEntry, []mp4CTSCheckpoint, int64, error) {
	if len(b) < 8 {
		return nil, nil, 0, ErrFallback{Reason: "mp4_invalid_ctts"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, nil, 0, ErrFallback{Reason: "mp4_truncated_ctts"}
	}
	mem := int64(count) * 8
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
	}
	entries := make([]mp4CTTSEntry, 0, count)
	var checkpoints []mp4CTSCheckpoint
	var curSample uint32
	var nextCk uint32

	off := 8
	for i := uint32(0); i < count; i++ {
		cnt := binary.BigEndian.Uint32(b[off : off+4])
		cts := int32(binary.BigEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if cnt == 0 {
			continue
		}
		entryIdx := uint32(len(entries))
		entries = append(entries, mp4CTTSEntry{count: cnt, offset: cts})

		runEnd := curSample + cnt
		for nextCk < runEnd {
			checkpoints = append(checkpoints, mp4CTSCheckpoint{
				sampleIdx:   nextCk,
				entryIdx:    entryIdx,
				entryOffset: nextCk - curSample,
			})
			nextCk += MP4TimeCheckpointInterval
			if memSoFar+mem+int64(len(checkpoints))*12 > MaxIndexMemoryBytes {
				return nil, nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
			}
		}
		curSample = runEnd
	}
	mem += int64(len(checkpoints)) * 12
	return entries, checkpoints, mem, nil
}

func parseSTSSBox(b []byte, memSoFar int64) ([]uint32, int64, error) {
	if len(b) < 8 {
		return nil, 0, ErrFallback{Reason: "mp4_invalid_stss"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*4 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_stss"}
	}
	mem := int64(count) * 4
	if memSoFar+mem > MaxIndexMemoryBytes {
		return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
	}
	syncs := make([]uint32, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		syncs[i] = binary.BigEndian.Uint32(b[off : off+4])
		off += 4
	}
	return syncs, mem, nil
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

func (t *mp4TrackTable) sampleSize(idx int) uint32 {
	if t.constSize != 0 {
		return t.constSize
	}
	if idx < 0 || idx >= len(t.sampleSizes) {
		return 0
	}
	return t.sampleSizes[idx]
}

// dtsAt returns the raw decode timestamp (in track timescale) of 0-based sample idx
// in O(1) checkpoint jump + bounded RLE walk.
func (t *mp4TrackTable) dtsAt(idx int) int64 {
	if idx <= 0 || len(t.stts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / MP4TimeCheckpointInterval)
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

// durationAt returns the stts duration of 0-based sample idx.
func (t *mp4TrackTable) durationAt(idx int) uint32 {
	if idx < 0 || len(t.stts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / MP4TimeCheckpointInterval)
	var eIdx, eOff, curSample uint32
	if ckIdx < len(t.sttsCheckpts) {
		ck := t.sttsCheckpts[ckIdx]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	} else if len(t.sttsCheckpts) > 0 {
		ck := t.sttsCheckpts[len(t.sttsCheckpts)-1]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	}
	for int(eIdx) < len(t.stts) {
		avail := t.stts[eIdx].count - eOff
		if uIdx < curSample+avail {
			return t.stts[eIdx].delta
		}
		curSample += avail
		eIdx++
		eOff = 0
	}
	return t.stts[len(t.stts)-1].delta
}

// ctsAt returns the raw ctts composition time offset of 0-based sample idx.
func (t *mp4TrackTable) ctsAt(idx int) int32 {
	if idx < 0 || len(t.ctts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / MP4TimeCheckpointInterval)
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

// sampleAtDTS returns the first sample index whose raw DTS >= targetDTS
// using O(log(N/1024)) binary search on checkpoints + bounded RLE scan.
func (t *mp4TrackTable) sampleAtDTS(targetDTS int64) int {
	if targetDTS <= 0 || t.sampleCount == 0 || len(t.stts) == 0 {
		return 0
	}
	if targetDTS >= t.totalDuration {
		return int(t.sampleCount)
	}
	var eIdx, eOff, curSample uint32
	var dts int64
	if len(t.sttsCheckpts) > 0 {
		ckPos := sort.Search(len(t.sttsCheckpts), func(i int) bool {
			return t.sttsCheckpts[i].cumDTS > targetDTS
		}) - 1
		if ckPos < 0 {
			ckPos = 0
		}
		ck := t.sttsCheckpts[ckPos]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
		dts = ck.cumDTS
	}
	for int(eIdx) < len(t.stts) {
		e := t.stts[eIdx]
		avail := e.count - eOff
		runDur := int64(avail) * int64(e.delta)
		if dts+runDur > targetDTS {
			if e.delta == 0 {
				return int(curSample)
			}
			rem := targetDTS - dts
			step := uint32((rem + int64(e.delta) - 1) / int64(e.delta))
			return int(curSample + step)
		}
		dts += runDur
		curSample += avail
		eIdx++
		eOff = 0
	}
	return int(t.sampleCount)
}

func (t *mp4TrackTable) isSyncSample(idx int) bool {
	if !t.hasSTSS {
		return true
	}
	target := uint32(idx + 1)
	pos := sort.Search(len(t.stss), func(i int) bool {
		return t.stss[i] >= target
	})
	return pos < len(t.stss) && t.stss[pos] == target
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
		return 0, 0, ErrFallback{Reason: "mp4_sample_out_of_range"}
	}
	chunkIdx, chunkFirstSample, _, ok := t.locateSampleChunk(uint32(idx))
	if !ok {
		return 0, 0, ErrFallback{Reason: "mp4_invalid_stsc_lookup"}
	}
	base, ok := t.chunkOffset(chunkIdx)
	if !ok {
		return 0, 0, ErrFallback{Reason: "mp4_chunk_out_of_range"}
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

type sampleReadReq struct {
	trackRole int // 0 = video, 1 = audio
	samplePos int // index into the track's output sample slice
	offset    int64
	size      int
}

func (t *mp4TrackTable) appendReadReqs(reqs []sampleReadReq, role, start, end int, fileSize int64) ([]sampleReadReq, error) {
	if start >= end {
		return reqs, nil
	}
	var curChunk uint32
	var curChunkEndSample uint32
	var curOffset int64
	haveChunk := false

	for i := start; i < end; i++ {
		sz := int(t.sampleSize(i))
		var off int64
		if haveChunk && uint32(i) < curChunkEndSample {
			off = curOffset
			curOffset += int64(sz)
		} else {
			chunkIdx, chunkFirstSample, spc, ok := t.locateSampleChunk(uint32(i))
			if !ok {
				return nil, ErrFallback{Reason: "mp4_invalid_stsc_lookup"}
			}
			base, ok := t.chunkOffset(chunkIdx)
			if !ok {
				return nil, ErrFallback{Reason: "mp4_chunk_out_of_range"}
			}
			off = base
			if t.constSize != 0 {
				off += int64(uint32(i)-chunkFirstSample) * int64(t.constSize)
			} else {
				for s := int(chunkFirstSample); s < i; s++ {
					off += int64(t.sampleSizes[s])
				}
			}
			curChunk = chunkIdx
			curChunkEndSample = chunkFirstSample + spc
			curOffset = off + int64(sz)
			haveChunk = true
		}
		if off < 0 || off+int64(sz) > fileSize {
			return nil, ErrFallback{Reason: "mp4_sample_past_eof"}
		}
		reqs = append(reqs, sampleReadReq{
			trackRole: role,
			samplePos: i - start,
			offset:    off,
			size:      sz,
		})
	}
	_ = curChunk
	return reqs, nil
}

// executeCoalescedReads sorts requests by file offset and merges reads separated
// by <= CoalesceMaxGapBytes (64 KiB) up to CoalesceMaxChunkBytes (256 KiB).
func executeCoalescedReads(r io.ReaderAt, reqs []sampleReadReq, videoBufs, audioBufs [][]byte) error {
	if len(reqs) == 0 {
		return nil
	}
	sort.Slice(reqs, func(i, j int) bool {
		return reqs[i].offset < reqs[j].offset
	})

	i := 0
	for i < len(reqs) {
		batchStart := reqs[i].offset
		batchEnd := batchStart + int64(reqs[i].size)
		j := i + 1
		for j < len(reqs) {
			nextStart := reqs[j].offset
			nextEnd := nextStart + int64(reqs[j].size)
			gap := nextStart - batchEnd
			newEnd := batchEnd
			if nextEnd > newEnd {
				newEnd = nextEnd
			}
			if gap <= CoalesceMaxGapBytes && newEnd-batchStart <= CoalesceMaxChunkBytes {
				batchEnd = newEnd
				j++
			} else {
				break
			}
		}

		chunkLen := int(batchEnd - batchStart)
		if chunkLen == 0 {
			for k := i; k < j; k++ {
				assignSampleBuf(reqs[k], nil, videoBufs, audioBufs)
			}
			i = j
			continue
		}
		buf := make([]byte, chunkLen)
		if _, err := readFullAt(r, buf, batchStart); err != nil {
			return err
		}
		for k := i; k < j; k++ {
			rel := int(reqs[k].offset - batchStart)
			end := rel + reqs[k].size
			// Slice directly into the batch buffer (or empty slice for 0-byte sample).
			assignSampleBuf(reqs[k], buf[rel:end], videoBufs, audioBufs)
		}
		i = j
	}
	return nil
}

func assignSampleBuf(req sampleReadReq, data []byte, videoBufs, audioBufs [][]byte) {
	if req.trackRole == 0 {
		videoBufs[req.samplePos] = data
	} else {
		audioBufs[req.samplePos] = data
	}
}

func (idx *Index) readMP4Segment(r io.ReaderAt, seg SegmentSpec) ([]SegmentTrack, error) {
	m := idx.mp4
	if m == nil {
		return nil, ErrFallback{Reason: "mp4_not_indexed"}
	}

	var vStart, vEnd int
	winStartTicks := seg.StartTicks
	winEndTicks := seg.EndTicks
	isLastSeg := false

	if m.video != nil && m.video.sampleCount > 0 {
		if seg.EndVideoSample > seg.StartVideoSample {
			vStart = seg.StartVideoSample
			vEnd = seg.EndVideoSample
		} else {
			// Locate video sample range from [StartTicks, EndTicks).
			targetStartDTS := rescaleInt64(seg.StartTicks, int64(m.video.cfg.Timescale), TicksPerSecond) - m.video.editShift
			vStart = m.video.sampleAtDTS(targetStartDTS)
			if seg.EndTicks > seg.StartTicks {
				targetEndDTS := rescaleInt64(seg.EndTicks, int64(m.video.cfg.Timescale), TicksPerSecond) - m.video.editShift
				vEnd = m.video.sampleAtDTS(targetEndDTS)
			} else {
				vEnd = int(m.video.sampleCount)
			}
		}
		if vStart < 0 {
			vStart = 0
		}
		if vEnd > int(m.video.sampleCount) {
			vEnd = int(m.video.sampleCount)
		}
		if vEnd == int(m.video.sampleCount) {
			isLastSeg = true
		}
		// Derive exact audio ownership window from the video range if ticks were omitted.
		if vEnd > vStart && winEndTicks <= winStartTicks {
			startPTS := m.video.dtsAt(vStart) + int64(m.video.ctsAt(vStart)) + m.video.editShift
			winStartTicks = rescaleInt64(startPTS, TicksPerSecond, int64(m.video.cfg.Timescale))
			if vEnd < int(m.video.sampleCount) {
				endPTS := m.video.dtsAt(vEnd) + int64(m.video.ctsAt(vEnd)) + m.video.editShift
				winEndTicks = rescaleInt64(endPTS, TicksPerSecond, int64(m.video.cfg.Timescale))
			} else {
				winEndTicks = idx.DurationTicks
			}
		}
	} else if seg.EndTicks >= idx.DurationTicks {
		isLastSeg = true
	}

	var aStart, aEnd int
	if m.audio != nil && m.audio.sampleCount > 0 {
		aStart, aEnd = selectMP4AudioRange(m.audio, winStartTicks, winEndTicks, isLastSeg)
	}

	vCount := max(0, vEnd-vStart)
	aCount := max(0, aEnd-aStart)
	if vCount == 0 && aCount == 0 {
		return nil, ErrFallback{Reason: "segment_empty"}
	}

	reqs := make([]sampleReadReq, 0, vCount+aCount)
	var err error
	if vCount > 0 {
		reqs, err = m.video.appendReadReqs(reqs, 0, vStart, vEnd, m.fileSize)
		if err != nil {
			return nil, err
		}
	}
	if aCount > 0 {
		reqs, err = m.audio.appendReadReqs(reqs, 1, aStart, aEnd, m.fileSize)
		if err != nil {
			return nil, err
		}
	}

	videoBufs := make([][]byte, vCount)
	audioBufs := make([][]byte, aCount)
	if err := executeCoalescedReads(r, reqs, videoBufs, audioBufs); err != nil {
		return nil, err
	}

	tracks := make([]SegmentTrack, 0, 2)

	if vCount > 0 {
		samples := make([]Sample, vCount)
		baseDTS := m.video.dtsAt(vStart) + m.video.dtsShift
		if baseDTS < 0 {
			baseDTS = 0
		}
		for i := 0; i < vCount; i++ {
			sIdx := vStart + i
			norm, err := NormalizeSample(m.video.cfg, videoBufs[i])
			if err != nil {
				return nil, err
			}
			samples[i] = Sample{
				Data:      norm,
				Duration:  m.video.durationAt(sIdx),
				CTSOffset: m.video.ctsAt(sIdx) + m.video.ctsShift,
				IsSync:    m.video.isSyncSample(sIdx),
			}
		}
		tracks = append(tracks, SegmentTrack{
			TrackID:             m.video.cfg.TrackID,
			Codec:               m.video.cfg.Codec,
			BaseMediaDecodeTime: uint64(baseDTS),
			Samples:             samples,
		})
	}

	if aCount > 0 {
		samples := make([]Sample, aCount)
		baseDTS := m.audio.dtsAt(aStart) + m.audio.dtsShift
		if baseDTS < 0 {
			baseDTS = 0
		}
		for i := 0; i < aCount; i++ {
			sIdx := aStart + i
			norm, err := NormalizeSample(m.audio.cfg, audioBufs[i])
			if err != nil {
				return nil, err
			}
			samples[i] = Sample{
				Data:      norm,
				Duration:  m.audio.durationAt(sIdx),
				CTSOffset: m.audio.ctsAt(sIdx) + m.audio.ctsShift,
				IsSync:    true,
			}
		}
		tracks = append(tracks, SegmentTrack{
			TrackID:             m.audio.cfg.TrackID,
			Codec:               m.audio.cfg.Codec,
			BaseMediaDecodeTime: uint64(baseDTS),
			Samples:             samples,
		})
	}

	return tracks, nil
}

// selectMP4AudioRange returns [start, end) audio samples whose effective
// presentation time falls deterministically within [winStartTicks, winEndTicks).
func selectMP4AudioRange(audio *mp4TrackTable, winStartTicks, winEndTicks int64, isLastSeg bool) (int, int) {
	if audio.sampleCount == 0 {
		return 0, 0
	}
	ts := int64(audio.cfg.Timescale)
	approxStartDTS := rescaleInt64(winStartTicks, ts, TicksPerSecond) - audio.editShift
	start := audio.sampleAtDTS(approxStartDTS)
	// Walk back slightly to account for rounding and ensure exact >= winStartTicks boundary.
	for start > 0 {
		prevPTS := audio.dtsAt(start-1) + int64(audio.ctsAt(start-1)) + audio.editShift
		if prevPTS < 0 {
			break
		}
		if rescaleInt64(prevPTS, TicksPerSecond, ts) >= winStartTicks {
			start--
		} else {
			break
		}
	}
	// Advance past any priming samples (PTS < 0) or samples strictly before winStartTicks.
	for start < int(audio.sampleCount) {
		pts := audio.dtsAt(start) + int64(audio.ctsAt(start)) + audio.editShift
		if pts >= 0 && rescaleInt64(pts, TicksPerSecond, ts) >= winStartTicks {
			break
		}
		start++
	}
	if isLastSeg {
		return start, int(audio.sampleCount)
	}

	approxEndDTS := rescaleInt64(winEndTicks, ts, TicksPerSecond) - audio.editShift
	end := audio.sampleAtDTS(approxEndDTS)
	if end < start {
		end = start
	}
	for end > start {
		prevPTS := audio.dtsAt(end-1) + int64(audio.ctsAt(end-1)) + audio.editShift
		if rescaleInt64(prevPTS, TicksPerSecond, ts) >= winEndTicks {
			end--
		} else {
			break
		}
	}
	for end < int(audio.sampleCount) {
		pts := audio.dtsAt(end) + int64(audio.ctsAt(end)) + audio.editShift
		if rescaleInt64(pts, TicksPerSecond, ts) >= winEndTicks {
			break
		}
		end++
	}
	return start, end
}
