package indexer

// Pure-Go MP4/MOV container index builder and MultiAudioIndex dispatcher.

import (
	"encoding/binary"
	"io"
	"math"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func validateIndexArgs(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) error {
	if r == nil || size < 16 {
		return ErrFallback{Reason: "container_too_small"}
	}
	if videoTrackIdx < 0 && len(audioTrackIdxs) == 0 {
		return ErrFallback{Reason: "no_tracks_selected"}
	}

	seen := make(map[int]bool, len(audioTrackIdxs)+1)
	if videoTrackIdx >= 0 {
		seen[videoTrackIdx] = true
	}
	for _, aIdx := range audioTrackIdxs {
		if aIdx < 0 {
			return ErrFallback{Reason: "invalid_audio_track_index"}
		}
		if seen[aIdx] {
			return ErrFallback{Reason: "duplicate_track_index"}
		}
		seen[aIdx] = true
	}
	return nil
}

// IndexMultiAudio parses an MP4/MOV or MKV/WebM container via bounded
// io.ReaderAt calls and indexes videoTrackIdx (pass < 0 to omit video) alongside
// all 0-based audio track indices in audioTrackIdxs.
func IndexMultiAudio(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, error) {
	if err := validateIndexArgs(r, size, videoTrackIdx, audioTrackIdxs); err != nil {
		return nil, err
	}

	var magic [4]byte
	if _, err := readFullAt(r, magic[:], 0); err != nil {
		return nil, ErrFallback{Reason: "container_read_header_failed"}
	}
	if magic[0] == 0x1A && magic[1] == 0x45 && magic[2] == 0xDF && magic[3] == 0xA3 {
		return indexMultiAudioMKV(r, size, videoTrackIdx, audioTrackIdxs)
	}
	return indexMultiAudioMP4(r, size, videoTrackIdx, audioTrackIdxs)
}

// BuildMultiAudioIndex parses an MP4/MOV or MKV/WebM container directly into an
// in-memory *cmaf.MultiAudioIndex and synthesized *cmaf.PrebuiltInits with zero
// goby.idx.v2 binary marshal/unmarshal overhead.
func BuildMultiAudioIndex(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, *PrebuiltInits, error) {
	idx, err := IndexMultiAudio(r, size, videoTrackIdx, audioTrackIdxs)
	if err != nil {
		return nil, nil, err
	}
	prebuilt, err := idx.BuildPrebuiltInits()
	if err != nil {
		return nil, nil, err
	}
	return idx, prebuilt, nil
}

// BuildMP4MultiAudioIndex parses an MP4/MOV container directly into an in-memory
// *cmaf.MultiAudioIndex and synthesized *cmaf.PrebuiltInits.
func BuildMP4MultiAudioIndex(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, *PrebuiltInits, error) {
	if err := validateIndexArgs(r, size, videoTrackIdx, audioTrackIdxs); err != nil {
		return nil, nil, err
	}
	idx, err := indexMultiAudioMP4(r, size, videoTrackIdx, audioTrackIdxs)
	if err != nil {
		return nil, nil, err
	}
	prebuilt, err := idx.BuildPrebuiltInits()
	if err != nil {
		return nil, nil, err
	}
	return idx, prebuilt, nil
}

// BuildMKVMultiAudioIndex parses an MKV/WebM container directly into an in-memory
// *cmaf.MultiAudioIndex and synthesized *cmaf.PrebuiltInits.
func BuildMKVMultiAudioIndex(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, *PrebuiltInits, error) {
	if err := validateIndexArgs(r, size, videoTrackIdx, audioTrackIdxs); err != nil {
		return nil, nil, err
	}
	idx, err := indexMultiAudioMKV(r, size, videoTrackIdx, audioTrackIdxs)
	if err != nil {
		return nil, nil, err
	}
	prebuilt, err := idx.BuildPrebuiltInits()
	if err != nil {
		return nil, nil, err
	}
	return idx, prebuilt, nil
}

// --- MP4 multi-audio indexing ---

func indexMultiAudioMP4(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, error) {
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

	audioSlotByContainerIdx := make(map[int]int, len(audioTrackIdxs))
	for slot, cIdx := range audioTrackIdxs {
		audioSlotByContainerIdx[cIdx] = slot
	}

	var (
		movieTimescale uint32
		movieDuration  uint64
		hasMVHD        bool
		trakIdx        int
		videoTable     *MP4TrackTable
		videoELST      []byte
		audioTables    = make([]*MP4TrackTable, len(audioTrackIdxs))
		audioELSTs     = make([][]byte, len(audioTrackIdxs))
		memUsed        int64
	)

	err := walkMP4Boxes(moov, func(box MP4Box) error {
		switch box.Type {
		case "mvex":
			return ErrFallback{Reason: "mp4_fragmented"}
		case "mvhd":
			ts, dur, ok := parseMVHDBox(box.Payload)
			if !ok {
				return ErrFallback{Reason: "mp4_invalid_mvhd"}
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
			tbl, rawELST, tblMem, err := parseMP4TrakTable(box.Payload, expectedHandler, memUsed)
			if err != nil {
				return err
			}
			memUsed += tblMem
			if memUsed > MaxIndexMemoryBytes {
				return ErrFallback{Reason: "mp4_index_too_large"}
			}
			if wantVideo {
				videoTable = tbl
				videoELST = rawELST
			} else {
				audioTables[audioSlot] = tbl
				audioELSTs[audioSlot] = rawELST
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
	for _, tbl := range audioTables {
		if tbl == nil {
			return nil, ErrFallback{Reason: "audio_track_not_found"}
		}
	}

	if videoTable != nil {
		if err := resolveMP4ELST(videoTable, videoELST, movieTimescale); err != nil {
			return nil, err
		}
	}
	for i, tbl := range audioTables {
		if err := resolveMP4ELST(tbl, audioELSTs[i], movieTimescale); err != nil {
			return nil, err
		}
	}

	var durationMS int64
	if movieDuration > 0 {
		durationMS = RescaleInt64(int64(movieDuration), MillisecondsPerSecond, int64(movieTimescale))
	}
	if videoTable != nil && videoTable.TotalDuration() > 0 {
		vt := RescaleInt64(videoTable.TotalDuration()+videoTable.EditShift(), MillisecondsPerSecond, int64(videoTable.Config().Timescale))
		if vt > durationMS {
			durationMS = vt
		}
	}
	if durationMS <= 0 {
		for _, tbl := range audioTables {
			if tbl.TotalDuration() > 0 {
				at := RescaleInt64(tbl.TotalDuration()+tbl.EditShift(), MillisecondsPerSecond, int64(tbl.Config().Timescale))
				if at > durationMS {
					durationMS = at
				}
			}
		}
	}

	var keyframes []Keyframe
	if videoTable != nil && videoTable.SampleCount() > 0 {
		kfCount := int(videoTable.SampleCount())
		if videoTable.HasSTSS() {
			kfCount = len(videoTable.STSS())
		}
		if kfCount > 0 {
			kfMem := int64(kfCount) * 40
			if memUsed+kfMem > MaxIndexMemoryBytes {
				return nil, ErrFallback{Reason: "mp4_index_too_large"}
			}
			memUsed += kfMem
			keyframes = make([]Keyframe, 0, kfCount)

			videoTS := int64(videoTable.Config().Timescale)
			videoEditShift := videoTable.EditShift()
			videoDTSShift := videoTable.DTSShift()

			appendKF := func(sampleIdx int) error {
				dts := videoTable.DTSAt(sampleIdx)
				cts := int64(videoTable.CTSAt(sampleIdx))
				pts := dts + cts + videoEditShift
				off, _, err := videoTable.SampleOffsetAndSize(sampleIdx)
				if err != nil {
					return err
				}
				keyframes = append(keyframes, Keyframe{
					SampleIndex: sampleIdx,
					PTS:         pts,
					DTS:         dts + videoDTSShift,
					TimeMS:      RescaleInt64(pts, MillisecondsPerSecond, videoTS),
					Offset:      off,
				})
				return nil
			}

			if videoTable.HasSTSS() {
				for _, syncOneBased := range videoTable.STSS() {
					if syncOneBased == 0 || syncOneBased > videoTable.SampleCount() {
						continue
					}
					if err := appendKF(int(syncOneBased - 1)); err != nil {
						return nil, err
					}
				}
			} else {
				for sampleIdx := 0; sampleIdx < int(videoTable.SampleCount()); sampleIdx++ {
					if err := appendKF(sampleIdx); err != nil {
						return nil, err
					}
				}
			}
			// Adjust accounted keyframe memory if any invalid stss entries were skipped.
			if len(keyframes) != kfCount {
				memUsed += int64(len(keyframes)-kfCount) * 40
			}
		}
	}

	var originMS int64
	if len(keyframes) > 0 && keyframes[0].TimeMS > 0 {
		originMS = keyframes[0].TimeMS
	} else if len(keyframes) == 0 && len(audioTables) > 0 && audioTables[0].SampleCount() > 0 {
		firstPTS := audioTables[0].DTSAt(0) + int64(audioTables[0].CTSAt(0)) + audioTables[0].EditShift()
		if firstPTS > 0 {
			originMS = RescaleInt64(firstPTS, MillisecondsPerSecond, int64(audioTables[0].Config().Timescale))
		}
	}

	var audioOut []MultiAudioTrack
	if len(audioTables) > 0 {
		audioOut = make([]MultiAudioTrack, len(audioTables))
		for i, tbl := range audioTables {
			audioOut[i] = MultiAudioTrack{
				ContainerTrackIndex: audioTrackIdxs[i],
				CMAFMuxable:         true,
				Config:              tbl.Config(),
			}
		}
	}

	return cmaf.NewMP4MultiAudioIndex(cmaf.MP4MultiAudioIndexSpec{
		FileSize:       size,
		MovieTimescale: movieTimescale,
		MovieDuration:  movieDuration,
		DurationMS:     durationMS,
		OriginMS:       originMS,
		VideoTrackIdx:  videoTrackIdx,
		VideoTable:     videoTable,
		AudioTracks:    audioOut,
		AudioTables:    audioTables,
		Keyframes:      keyframes,
		MemoryBytes:    memUsed,
	}), nil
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

func parseMP4TrakTable(trak []byte, expectedHandler string, memAlready int64) (*MP4TrackTable, []byte, int64, error) {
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

	err := walkMP4Boxes(trak, func(box MP4Box) error {
		switch box.Type {
		case "tkhd":
			w, h, rot, ok := parseTKHDMatrix(box.Payload)
			if !ok {
				return ErrFallback{Reason: "mp4_invalid_tkhd"}
			}
			hasTKHD, tkhdW, tkhdH, rotated = true, w, h, rot
		case "edts":
			return walkMP4Boxes(box.Payload, func(eb MP4Box) error {
				if eb.Type == "elst" {
					if rawELST != nil {
						return ErrFallback{Reason: "mp4_complex_elst"}
					}
					rawELST = eb.Payload
				}
				return nil
			})
		case "mdia":
			return walkMP4Boxes(box.Payload, func(mb MP4Box) error {
				switch mb.Type {
				case "mdhd":
					ts, dur, l, ok := parseMDHDBox(mb.Payload)
					if !ok {
						return ErrFallback{Reason: "mp4_invalid_mdhd"}
					}
					mdhdTS, mdhdDur, lang = ts, dur, l
				case "hdlr":
					if len(mb.Payload) < 12 {
						return ErrFallback{Reason: "mp4_invalid_hdlr"}
					}
					handlerType = string(mb.Payload[8:12])
				case "minf":
					return walkMP4Boxes(mb.Payload, func(minfBox MP4Box) error {
						if minfBox.Type == "stbl" {
							stblPayload = minfBox.Payload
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
		return nil, nil, 0, err
	}
	if !hasTKHD || len(stblPayload) == 0 || mdhdTS == 0 {
		return nil, nil, 0, ErrFallback{Reason: "mp4_incomplete_trak"}
	}
	if handlerType != expectedHandler {
		if expectedHandler == "vide" {
			return nil, nil, 0, ErrFallback{Reason: "video_track_not_found"}
		}
		return nil, nil, 0, ErrFallback{Reason: "audio_track_not_found"}
	}
	if expectedHandler == "vide" && rotated {
		return nil, nil, 0, ErrFallback{Reason: "mp4_rotated_video"}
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
	err = walkMP4Boxes(stblPayload, func(box MP4Box) error {
		switch box.Type {
		case "stsd":
			stsdPayload = box.Payload
		case "stts":
			sttsPayload = box.Payload
		case "ctts":
			cttsPayload = box.Payload
		case "stss":
			stssPayload = box.Payload
		case "stsc":
			stscPayload = box.Payload
		case "stco":
			stcoPayload = box.Payload
		case "co64":
			co64Payload = box.Payload
		case "stsz":
			stszPayload = box.Payload
		case "stz2":
			return ErrFallback{Reason: "mp4_stz2_unsupported"}
		}
		return nil
	})
	if err != nil {
		return nil, nil, 0, err
	}
	if len(stsdPayload) < 16 || len(sttsPayload) < 8 || len(stscPayload) < 8 || len(stszPayload) < 12 {
		return nil, nil, 0, ErrFallback{Reason: "mp4_incomplete_stbl"}
	}
	if len(stcoPayload) == 0 && len(co64Payload) == 0 {
		return nil, nil, 0, ErrFallback{Reason: "mp4_missing_chunk_offsets"}
	}

	cfg := TrackConfig{
		TrackID:   1,
		Timescale: mdhdTS,
		Duration:  mdhdDur,
		Language:  lang,
	}
	if err := parseSTSDBox(stsdPayload, expectedHandler, &cfg); err != nil {
		return nil, nil, 0, err
	}
	if expectedHandler == "vide" {
		if cfg.Width == 0 {
			cfg.Width = tkhdW
		}
		if cfg.Height == 0 {
			cfg.Height = tkhdH
		}
		if cfg.Width == 0 || cfg.Height == 0 {
			return nil, nil, 0, ErrFallback{Reason: "mp4_missing_video_dimensions"}
		}
	} else {
		cfg.Language = normalizeISO639Lang(cfg.Language)
	}

	spec := cmaf.MP4TrackTableSpec{Config: cfg}
	mem := int64(256 + len(cfg.CodecConfig) + len(cfg.MasteringDisplay) + len(cfg.ContentLightLevel) + len(cfg.DVConfig))

	constSize, sampleCount, sampleSizes, stszMem, err := parseSTSZBox(stszPayload, memAlready+mem)
	if err != nil {
		return nil, nil, 0, err
	}
	spec.ConstSize = constSize
	spec.SampleCount = sampleCount
	spec.SampleSizes = sampleSizes
	mem += stszMem

	if len(co64Payload) > 0 {
		offsets, m, err := parseCO64Box(co64Payload, memAlready+mem)
		if err != nil {
			return nil, nil, 0, err
		}
		spec.CO64 = offsets
		mem += m
	} else {
		offsets, m, err := parseSTCOBox(stcoPayload, memAlready+mem)
		if err != nil {
			return nil, nil, 0, err
		}
		spec.STCO32 = offsets
		mem += m
	}

	stsc, stscMem, err := parseSTSCBox(stscPayload, memAlready+mem)
	if err != nil {
		return nil, nil, 0, err
	}
	spec.STSC = stsc
	mem += stscMem

	stts, sttsMem, err := parseSTTSBox(sttsPayload, memAlready+mem)
	if err != nil {
		return nil, nil, 0, err
	}
	spec.STTS = stts
	mem += sttsMem

	if len(cttsPayload) > 0 {
		ctts, cttsMem, err := parseCTTSBox(cttsPayload, memAlready+mem)
		if err != nil {
			return nil, nil, 0, err
		}
		spec.CTTS = ctts
		mem += cttsMem
	}

	if len(stssPayload) > 0 {
		stss, stssMem, err := parseSTSSBox(stssPayload, memAlready+mem)
		if err != nil {
			return nil, nil, 0, err
		}
		spec.STSS = stss
		spec.HasSTSS = true
		mem += stssMem
	}

	tbl, ckMem, err := cmaf.NewMP4TrackTable(spec, memAlready+mem)
	if err != nil {
		return nil, nil, 0, err
	}
	mem += ckMem

	return tbl, rawELST, mem, nil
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

func resolveMP4ELST(t *MP4TrackTable, rawELST []byte, movieTimescale uint32) error {
	if len(rawELST) == 0 {
		return nil
	}
	b := rawELST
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
		e0, e1 := entries[0], entries[1]
		if e0.mediaTime != -1 || e0.segDur == 0 {
			return ErrFallback{Reason: "mp4_complex_elst"}
		}
		if e1.mediaTime < 0 || e1.mediaRateInt != 1 || e1.mediaRateFrac != 0 {
			return ErrFallback{Reason: "mp4_complex_elst"}
		}
		emptyDelayMedia = RescaleInt64(int64(e0.segDur), int64(t.Config().Timescale), int64(movieTimescale))
		mediaStart = e1.mediaTime
	}

	editShift := emptyDelayMedia - mediaStart
	var dtsShift int64
	var ctsShift int32
	ctts := t.CTTS()
	if editShift >= 0 {
		dtsShift = editShift
		ctsShift = 0
	} else if len(ctts) > 0 {
		minCTTS := ctts[0].Offset
		for _, e := range ctts[1:] {
			if e.Offset < minCTTS {
				minCTTS = e.Offset
			}
		}
		if minCTTS == math.MinInt32 {
			return ErrFallback{Reason: "mp4_invalid_ctts"}
		}
		minShift := -int64(minCTTS)
		if editShift >= minShift {
			dtsShift = 0
			ctsShift = int32(editShift)
		} else {
			ctsShift = int32(minShift)
			dtsShift = editShift - minShift
		}
	} else {
		dtsShift = editShift
		ctsShift = 0
	}
	t.SetEditShifts(editShift, dtsShift, ctsShift)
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
		err := walkMP4Boxes(children, func(child MP4Box) error {
			switch child.Type {
			case "sinf":
				return ErrFallback{Reason: "mp4_encrypted"}
			case "pasp":
				if len(child.Payload) >= 8 {
					cfg.PixelAspect = [2]uint32{
						binary.BigEndian.Uint32(child.Payload[0:4]),
						binary.BigEndian.Uint32(child.Payload[4:8]),
					}
				}
			case "colr":
				if len(child.Payload) >= 10 && string(child.Payload[0:4]) == "nclx" {
					ci := &ColorInfo{
						ColourPrimaries:         binary.BigEndian.Uint16(child.Payload[4:6]),
						TransferCharacteristics: binary.BigEndian.Uint16(child.Payload[6:8]),
						MatrixCoefficients:      binary.BigEndian.Uint16(child.Payload[8:10]),
					}
					if len(child.Payload) >= 11 {
						ci.FullRange = (child.Payload[10] & 0x80) != 0
					}
					cfg.ColorInfo = ci
				}
			case "mdcv":
				if len(child.Payload) >= 24 {
					cfg.MasteringDisplay = append([]byte(nil), child.Payload[:24]...)
				}
			case "clli":
				if len(child.Payload) >= 4 {
					cfg.ContentLightLevel = append([]byte(nil), child.Payload[:4]...)
				}
			case "dvcC", "dvvC", "dvwC":
				if len(child.Payload) >= 4 {
					cfg.DVConfigBoxType = child.Type
					cfg.DVConfig = append([]byte(nil), child.Payload...)
				}
			case "avcC":
				if fourCC != "avc1" && fourCC != "avc3" {
					return ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.Payload) < 7 || child.Payload[0] != 1 {
					return ErrFallback{Reason: "h264_invalid_avcc"}
				}
				cfg.Codec = CodecH264
				cfg.CodecConfig = append([]byte(nil), child.Payload...)
				cfg.NALLengthSize = int(child.Payload[4]&0x03) + 1
				foundCfg = true
			case "hvcC":
				if fourCC != "hvc1" && fourCC != "hev1" && fourCC != "dvh1" && fourCC != "dvhe" {
					return ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.Payload) < 23 || child.Payload[0] != 1 {
					return ErrFallback{Reason: "hevc_invalid_hvcc"}
				}
				cfg.Codec = CodecHEVC
				cfg.CodecConfig = append([]byte(nil), child.Payload...)
				cfg.NALLengthSize = int(child.Payload[21]&0x03) + 1
				if fourCC == "dvh1" || fourCC == "dvhe" {
					cfg.SampleEntryType = "dvh1"
				}
				foundCfg = true
			case "av1C":
				if fourCC != "av01" && fourCC != "dav1" {
					return ErrFallback{Reason: "mp4_unsupported_video_codec"}
				}
				if len(child.Payload) < 4 || child.Payload[0] != 0x81 {
					return ErrFallback{Reason: "av1_invalid_av1c"}
				}
				cfg.Codec = CodecAV1
				cfg.CodecConfig = append([]byte(nil), child.Payload...)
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
			return ErrFallback{Reason: "mp4_unsupported_audio_stsd_version"}
		}
		if childOff > len(entry) {
			return ErrFallback{Reason: "mp4_invalid_audio_stsd"}
		}
		children := entry[childOff:]
		var foundCfg bool
		err := walkMP4Boxes(children, func(child MP4Box) error {
			if child.Type == "sinf" {
				return ErrFallback{Reason: "mp4_encrypted"}
			}
			switch fourCC {
			case "mp4a":
				if child.Type == "esds" {
					asc, objType, ok := parseESDSFullBox(child.Payload)
					if !ok || objType != 0x40 || len(asc) < 2 {
						return ErrFallback{Reason: "mp4_unsupported_audio_codec"}
					}
					cfg.Codec = CodecAAC
					cfg.CodecConfig = asc
					foundCfg = true
				}
			case "Opus":
				if child.Type == "dOps" {
					dops, err := OpusHeadToDOps(child.Payload)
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
				if child.Type == "dac3" {
					if len(child.Payload) < 3 {
						return ErrFallback{Reason: "ac3_invalid_dac3"}
					}
					cfg.Codec = CodecAC3
					cfg.CodecConfig = append([]byte(nil), child.Payload[:3]...)
					foundCfg = true
				}
			case "ec-3":
				if child.Type == "dec3" {
					if len(child.Payload) < 5 {
						return ErrFallback{Reason: "eac3_invalid_dec3"}
					}
					cfg.Codec = CodecEAC3
					cfg.CodecConfig = append([]byte(nil), child.Payload...)
					foundCfg = true
				}
			case "fLaC":
				if child.Type == "dfLa" {
					dfla, err := BuildDFLaPayload(child.Payload)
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

func parseSTSZBox(b []byte, memSoFar int64) (constSize uint32, sampleCount uint32, sizes []uint32, mem int64, err error) {
	if len(b) < 12 {
		return 0, 0, nil, 0, ErrFallback{Reason: "mp4_invalid_stsz"}
	}
	constSize = binary.BigEndian.Uint32(b[4:8])
	sampleCount = binary.BigEndian.Uint32(b[8:12])
	if constSize != 0 || sampleCount == 0 {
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
	if count == 0 {
		return nil, 0, nil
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
	if count == 0 {
		return nil, 0, nil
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

func parseSTSCBox(b []byte, memSoFar int64) ([]MP4STSCEntry, int64, error) {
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
	entries := make([]MP4STSCEntry, count)
	off := 8
	for i := uint32(0); i < count; i++ {
		entries[i] = MP4STSCEntry{
			FirstChunk:      binary.BigEndian.Uint32(b[off : off+4]),
			SamplesPerChunk: binary.BigEndian.Uint32(b[off+4 : off+8]),
		}
		off += 12
	}
	return entries, mem, nil
}

func parseSTTSBox(b []byte, memSoFar int64) ([]MP4STTSEntry, int64, error) {
	if len(b) < 8 {
		return nil, 0, ErrFallback{Reason: "mp4_invalid_stts"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_stts"}
	}
	if memSoFar+int64(count)*8 > MaxIndexMemoryBytes {
		return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
	}
	var entries []MP4STTSEntry
	if count > 0 {
		entries = make([]MP4STTSEntry, 0, count)
	}
	off := 8
	for i := uint32(0); i < count; i++ {
		cnt := binary.BigEndian.Uint32(b[off : off+4])
		delta := binary.BigEndian.Uint32(b[off+4 : off+8])
		off += 8
		if cnt == 0 {
			continue
		}
		entries = append(entries, MP4STTSEntry{Count: cnt, Delta: delta})
	}
	if len(entries) == 0 {
		return nil, 0, nil
	}
	return entries, int64(len(entries)) * 8, nil
}

func parseCTTSBox(b []byte, memSoFar int64) ([]MP4CTTSEntry, int64, error) {
	if len(b) < 8 {
		return nil, 0, ErrFallback{Reason: "mp4_invalid_ctts"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*8 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_ctts"}
	}
	if memSoFar+int64(count)*8 > MaxIndexMemoryBytes {
		return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
	}
	var entries []MP4CTTSEntry
	if count > 0 {
		entries = make([]MP4CTTSEntry, 0, count)
	}
	off := 8
	for i := uint32(0); i < count; i++ {
		cnt := binary.BigEndian.Uint32(b[off : off+4])
		cts := int32(binary.BigEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if cnt == 0 {
			continue
		}
		entries = append(entries, MP4CTTSEntry{Count: cnt, Offset: cts})
	}
	if len(entries) == 0 {
		return nil, 0, nil
	}
	return entries, int64(len(entries)) * 8, nil
}

func parseSTSSBox(b []byte, memSoFar int64) ([]uint32, int64, error) {
	if len(b) < 8 {
		return nil, 0, ErrFallback{Reason: "mp4_invalid_stss"}
	}
	count := binary.BigEndian.Uint32(b[4:8])
	if uint64(len(b)) < 8+uint64(count)*4 {
		return nil, 0, ErrFallback{Reason: "mp4_truncated_stss"}
	}
	if count == 0 {
		return nil, 0, nil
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
