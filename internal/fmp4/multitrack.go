package fmp4

import (
	"encoding/binary"
	"io"
	"strings"
)

// MultiAudioTrack describes one indexed audio track within a MultiAudioIndex.
// Config.TrackID is always 1 so each demuxed audio rendition produces an
// independent single-track CMAF stream.
type MultiAudioTrack struct {
	ContainerTrackIndex int
	Config              TrackConfig
}

type mp4MultiAudioIndex struct {
	fileSize       int64
	movieTimescale uint32
	movieDuration  uint64
	video          *mp4TrackTable
	audios         []*mp4TrackTable
}

type mkvMultiAudioIndex struct {
	fileSize       int64
	segDataOffset  int64
	segEndOffset   int64
	timestampScale uint64
	video          *mkvTrackInfo
	audios         []*mkvTrackInfo
	cues           []mkvCueEntry
}

// MultiAudioIndex holds bounded container metadata and sample/cue tables for
// one optional video track plus N audio tracks from a single MP4 or MKV file.
// Every track produces independent single-track (track_ID = 1) CMAF init and
// media segments aligned on the same deterministic timeline origin OriginTicks.
type MultiAudioIndex struct {
	Container     string // "mp4" or "mkv"
	DurationTicks int64
	OriginTicks   int64 // shared deterministic timeline origin t0 in 100ns ticks
	VideoTrack    *TrackConfig
	VideoTrackIdx int // 0-based container track index, or -1 if omitted
	AudioTracks   []MultiAudioTrack
	Keyframes     []Keyframe

	memoryBytes int64
	mp4         *mp4MultiAudioIndex
	mkv         *mkvMultiAudioIndex
}

// IndexMultiAudio parses an MP4/MOV or MKV/WebM container via bounded
// io.ReaderAt calls and indexes videoTrackIdx (pass < 0 to omit video) alongside
// all 0-based audio track indices in audioTrackIdxs.
func IndexMultiAudio(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, error) {
	if r == nil || size < 16 {
		return nil, ErrFallback{Reason: "container_too_small"}
	}
	if videoTrackIdx < 0 && len(audioTrackIdxs) == 0 {
		return nil, ErrFallback{Reason: "no_tracks_selected"}
	}

	seen := make(map[int]bool, len(audioTrackIdxs)+1)
	if videoTrackIdx >= 0 {
		seen[videoTrackIdx] = true
	}
	for _, aIdx := range audioTrackIdxs {
		if aIdx < 0 {
			return nil, ErrFallback{Reason: "invalid_audio_track_index"}
		}
		if seen[aIdx] {
			return nil, ErrFallback{Reason: "duplicate_track_index"}
		}
		seen[aIdx] = true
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

// BuildVideoOnlyInitSegment constructs an independent single-track (track_ID = 1)
// CMAF initialization segment for a video track.
func BuildVideoOnlyInitSegment(cfg TrackConfig) ([]byte, error) {
	if !cfg.Codec.IsVideo() {
		return nil, ErrFallback{Reason: "init_not_video_codec"}
	}
	cfg.TrackID = 1
	return BuildInitSegment([]TrackConfig{cfg})
}

// BuildAudioOnlyInitSegment constructs an independent single-track (track_ID = 1)
// CMAF initialization segment for an audio track, preserving its ISO-639-2
// language code in mdhd.
func BuildAudioOnlyInitSegment(cfg TrackConfig) ([]byte, error) {
	if !cfg.Codec.IsAudio() {
		return nil, ErrFallback{Reason: "init_not_audio_codec"}
	}
	cfg.TrackID = 1
	cfg.Language = normalizeISO639Lang(cfg.Language)
	return BuildInitSegment([]TrackConfig{cfg})
}

// BuildSingleTrackMediaSegment constructs a single-track (track_ID = 1) CMAF
// media segment (styp + moof/traf + mdat) for a demuxed video or audio track.
func BuildSingleTrackMediaSegment(seq uint32, track SegmentTrack) ([]byte, error) {
	track.TrackID = 1
	return BuildMediaSegment(seq, []SegmentTrack{track})
}

// MemoryBytes returns the approximate in-memory footprint of the parsed index.
func (idx *MultiAudioIndex) MemoryBytes() int64 {
	if idx == nil {
		return 0
	}
	return idx.memoryBytes
}

// Segments partitions the indexed media into deterministic keyframe-aligned
// SegmentSpecs shared across video and all audio tracks.
func (idx *MultiAudioIndex) Segments(targetDurationTicks int64) []SegmentSpec {
	if idx == nil {
		return nil
	}
	if targetDurationTicks <= 0 {
		targetDurationTicks = 4 * TicksPerSecond
	}
	if len(idx.Keyframes) == 0 {
		if idx.DurationTicks <= 0 {
			return nil
		}
		var segs []SegmentSpec
		for t := idx.OriginTicks; t < idx.DurationTicks; t += targetDurationTicks {
			end := t + targetDurationTicks
			if end > idx.DurationTicks {
				end = idx.DurationTicks
			}
			segs = append(segs, SegmentSpec{
				StartTicks: t,
				EndTicks:   end,
			})
		}
		return segs
	}

	totalVideoSamples := 0
	if idx.mp4 != nil && idx.mp4.video != nil {
		totalVideoSamples = int(idx.mp4.video.sampleCount)
	}

	var segs []SegmentSpec
	i := 0
	for i < len(idx.Keyframes) {
		j := i + 1
		for j < len(idx.Keyframes) && idx.Keyframes[j].TimeTicks-idx.Keyframes[i].TimeTicks < targetDurationTicks {
			j++
		}
		spec := SegmentSpec{
			StartVideoSample: idx.Keyframes[i].SampleIndex,
			StartTicks:       idx.Keyframes[i].TimeTicks,
			StartCueIndex:    i,
		}
		if j < len(idx.Keyframes) {
			spec.EndVideoSample = idx.Keyframes[j].SampleIndex
			spec.EndTicks = idx.Keyframes[j].TimeTicks
			spec.EndCueIndex = j
		} else {
			spec.EndVideoSample = totalVideoSamples
			spec.EndTicks = idx.DurationTicks
			if spec.EndTicks < spec.StartTicks {
				spec.EndTicks = spec.StartTicks
			}
			spec.EndCueIndex = len(idx.Keyframes)
		}
		segs = append(segs, spec)
		i = j
	}
	return segs
}

// BuildVideoInitSegment builds the video-only init.mp4 (track_ID = 1).
func (idx *MultiAudioIndex) BuildVideoInitSegment() ([]byte, error) {
	if idx == nil || idx.VideoTrack == nil {
		return nil, ErrFallback{Reason: "video_track_not_found"}
	}
	return BuildVideoOnlyInitSegment(*idx.VideoTrack)
}

// BuildAudioInitSegment builds the audio-only init.mp4 (track_ID = 1) for the
// audio track at 0-based position audioPos within idx.AudioTracks.
func (idx *MultiAudioIndex) BuildAudioInitSegment(audioPos int) ([]byte, error) {
	if idx == nil || audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return nil, ErrFallback{Reason: "audio_track_not_found"}
	}
	return BuildAudioOnlyInitSegment(idx.AudioTracks[audioPos].Config)
}

// ReadVideoSegment extracts and normalizes video-only samples for seg with TrackID = 1.
func (idx *MultiAudioIndex) ReadVideoSegment(r io.ReaderAt, seg SegmentSpec) (SegmentTrack, error) {
	if idx == nil || r == nil {
		return SegmentTrack{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if idx.VideoTrack == nil {
		return SegmentTrack{}, ErrFallback{Reason: "video_track_not_found"}
	}
	switch idx.Container {
	case "mp4":
		return idx.readMP4VideoSegment(r, seg)
	case "mkv":
		return idx.readMKVVideoSegment(r, seg)
	default:
		return SegmentTrack{}, ErrFallback{Reason: "unknown_container"}
	}
}

// ReadAudioSegment extracts and normalizes audio-only samples for the audio track
// at 0-based position audioPos in idx.AudioTracks, with TrackID = 1.
func (idx *MultiAudioIndex) ReadAudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	if idx == nil || r == nil {
		return SegmentTrack{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return SegmentTrack{}, ErrFallback{Reason: "audio_track_not_found"}
	}
	switch idx.Container {
	case "mp4":
		return idx.readMP4AudioSegment(r, audioPos, seg)
	case "mkv":
		return idx.readMKVAudioSegment(r, audioPos, seg)
	default:
		return SegmentTrack{}, ErrFallback{Reason: "unknown_container"}
	}
}

// ReadTrackSegment extracts and normalizes samples for the single track
// identified by its 0-based containerTrackIdx, returning a SegmentTrack with
// TrackID = 1 ready for BuildSingleTrackMediaSegment.
func (idx *MultiAudioIndex) ReadTrackSegment(r io.ReaderAt, containerTrackIdx int, seg SegmentSpec) (SegmentTrack, error) {
	if idx == nil || r == nil {
		return SegmentTrack{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if idx.VideoTrack != nil && containerTrackIdx == idx.VideoTrackIdx {
		return idx.ReadVideoSegment(r, seg)
	}
	for i, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == containerTrackIdx {
			return idx.ReadAudioSegment(r, i, seg)
		}
	}
	return SegmentTrack{}, ErrFallback{Reason: "track_not_found"}
}

// BuildVideoMediaSegment reads and muxes a single video-only media segment (track_ID = 1).
func (idx *MultiAudioIndex) BuildVideoMediaSegment(r io.ReaderAt, seq uint32, seg SegmentSpec) ([]byte, error) {
	tr, err := idx.ReadVideoSegment(r, seg)
	if err != nil {
		return nil, err
	}
	return BuildSingleTrackMediaSegment(seq, tr)
}

// BuildAudioMediaSegment reads and muxes a single audio-only media segment (track_ID = 1)
// for the audio track at 0-based position audioPos within idx.AudioTracks.
func (idx *MultiAudioIndex) BuildAudioMediaSegment(r io.ReaderAt, audioPos int, seq uint32, seg SegmentSpec) ([]byte, error) {
	tr, err := idx.ReadAudioSegment(r, audioPos, seg)
	if err != nil {
		return nil, err
	}
	return BuildSingleTrackMediaSegment(seq, tr)
}

// --- MP4 multi-audio indexing & single-track reading ---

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
		videoTable     *mp4TrackTable
		audioTables    = make([]*mp4TrackTable, len(audioTrackIdxs))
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
			if memUsed > MaxIndexMemoryBytes {
				return ErrFallback{Reason: "mp4_index_too_large"}
			}
			// Every demuxed CMAF track uses independent track_ID = 1.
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
		if err := videoTable.resolveELST(movieTimescale); err != nil {
			return nil, err
		}
	}
	for _, tbl := range audioTables {
		if err := tbl.resolveELST(movieTimescale); err != nil {
			return nil, err
		}
	}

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
	if durationTicks <= 0 {
		for _, tbl := range audioTables {
			if tbl.totalDuration > 0 {
				at := rescaleInt64(tbl.totalDuration+tbl.editShift, TicksPerSecond, int64(tbl.cfg.Timescale))
				if at > durationTicks {
					durationTicks = at
				}
			}
		}
	}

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

		appendKF := func(sampleIdx int) error {
			dts := videoTable.dtsAt(sampleIdx)
			cts := int64(videoTable.ctsAt(sampleIdx))
			pts := dts + cts + videoTable.editShift
			off, _, err := videoTable.sampleOffsetAndSize(sampleIdx)
			if err != nil {
				return err
			}
			keyframes = append(keyframes, Keyframe{
				SampleIndex: sampleIdx,
				PTS:         pts,
				DTS:         dts + videoTable.dtsShift,
				TimeTicks:   rescaleInt64(pts, TicksPerSecond, int64(videoTable.cfg.Timescale)),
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

	var originTicks int64
	if len(keyframes) > 0 && keyframes[0].TimeTicks > 0 {
		originTicks = keyframes[0].TimeTicks
	} else if len(keyframes) == 0 && len(audioTables) > 0 && audioTables[0].sampleCount > 0 {
		firstPTS := audioTables[0].dtsAt(0) + int64(audioTables[0].ctsAt(0)) + audioTables[0].editShift
		if firstPTS > 0 {
			originTicks = rescaleInt64(firstPTS, TicksPerSecond, int64(audioTables[0].cfg.Timescale))
		}
	}

	audioOut := make([]MultiAudioTrack, len(audioTables))
	for i, tbl := range audioTables {
		audioOut[i] = MultiAudioTrack{
			ContainerTrackIndex: audioTrackIdxs[i],
			Config:              tbl.cfg,
		}
	}

	idx := &MultiAudioIndex{
		Container:     "mp4",
		DurationTicks: durationTicks,
		OriginTicks:   originTicks,
		VideoTrackIdx: videoTrackIdx,
		AudioTracks:   audioOut,
		Keyframes:     keyframes,
		memoryBytes:   memUsed,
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

func (idx *MultiAudioIndex) readMP4VideoSegment(r io.ReaderAt, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mp4
	if m == nil || m.video == nil {
		return SegmentTrack{}, ErrFallback{Reason: "mp4_not_indexed"}
	}
	vStart, vEnd := selectMP4VideoRange(m.video, seg)
	vCount := vEnd - vStart
	if vCount <= 0 {
		return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
	}

	reqs, err := m.video.appendReadReqs(make([]sampleReadReq, 0, vCount), 0, vStart, vEnd, m.fileSize)
	if err != nil {
		return SegmentTrack{}, err
	}
	videoBufs := make([][]byte, vCount)
	if err := executeCoalescedReads(r, reqs, videoBufs, nil); err != nil {
		return SegmentTrack{}, err
	}

	samples := make([]Sample, vCount)
	baseDTS := m.video.dtsAt(vStart) + m.video.dtsShift
	if baseDTS < 0 {
		baseDTS = 0
	}
	for i := 0; i < vCount; i++ {
		sIdx := vStart + i
		norm, err := NormalizeSample(m.video.cfg, videoBufs[i])
		if err != nil {
			return SegmentTrack{}, err
		}
		samples[i] = Sample{
			Data:      norm,
			Duration:  m.video.durationAt(sIdx),
			CTSOffset: m.video.ctsAt(sIdx) + m.video.ctsShift,
			IsSync:    m.video.isSyncSample(sIdx),
		}
	}
	return SegmentTrack{
		TrackID:             1,
		Codec:               m.video.cfg.Codec,
		BaseMediaDecodeTime: uint64(baseDTS),
		Samples:             samples,
	}, nil
}

func (idx *MultiAudioIndex) readMP4AudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mp4
	if m == nil || audioPos < 0 || audioPos >= len(m.audios) || m.audios[audioPos] == nil {
		return SegmentTrack{}, ErrFallback{Reason: "mp4_not_indexed"}
	}
	audio := m.audios[audioPos]

	winStartTicks := seg.StartTicks
	winEndTicks := seg.EndTicks
	isLastSeg := false

	if m.video != nil && m.video.sampleCount > 0 {
		vStart, vEnd := selectMP4VideoRange(m.video, seg)
		if vEnd == int(m.video.sampleCount) {
			isLastSeg = true
		}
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

	aStart, aEnd := selectMP4AudioRange(audio, winStartTicks, winEndTicks, isLastSeg)
	aCount := aEnd - aStart
	if aCount <= 0 {
		return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
	}

	reqs, err := audio.appendReadReqs(make([]sampleReadReq, 0, aCount), 1, aStart, aEnd, m.fileSize)
	if err != nil {
		return SegmentTrack{}, err
	}
	audioBufs := make([][]byte, aCount)
	if err := executeCoalescedReads(r, reqs, nil, audioBufs); err != nil {
		return SegmentTrack{}, err
	}

	samples := make([]Sample, aCount)
	baseDTS := audio.dtsAt(aStart) + audio.dtsShift
	if baseDTS < 0 {
		baseDTS = 0
	}
	for i := 0; i < aCount; i++ {
		sIdx := aStart + i
		norm, err := NormalizeSample(audio.cfg, audioBufs[i])
		if err != nil {
			return SegmentTrack{}, err
		}
		samples[i] = Sample{
			Data:      norm,
			Duration:  audio.durationAt(sIdx),
			CTSOffset: audio.ctsAt(sIdx) + audio.ctsShift,
			IsSync:    true,
		}
	}
	return SegmentTrack{
		TrackID:             1,
		Codec:               audio.cfg.Codec,
		BaseMediaDecodeTime: uint64(baseDTS),
		Samples:             samples,
	}, nil
}

func selectMP4VideoRange(video *mp4TrackTable, seg SegmentSpec) (int, int) {
	if video == nil || video.sampleCount == 0 {
		return 0, 0
	}
	var vStart, vEnd int
	if seg.EndVideoSample > seg.StartVideoSample {
		vStart = seg.StartVideoSample
		vEnd = seg.EndVideoSample
	} else {
		targetStartDTS := rescaleInt64(seg.StartTicks, int64(video.cfg.Timescale), TicksPerSecond) - video.editShift
		vStart = video.sampleAtDTS(targetStartDTS)
		if seg.EndTicks > seg.StartTicks {
			targetEndDTS := rescaleInt64(seg.EndTicks, int64(video.cfg.Timescale), TicksPerSecond) - video.editShift
			vEnd = video.sampleAtDTS(targetEndDTS)
		} else {
			vEnd = int(video.sampleCount)
		}
	}
	if vStart < 0 {
		vStart = 0
	}
	if vEnd > int(video.sampleCount) {
		vEnd = int(video.sampleCount)
	}
	if vEnd < vStart {
		vEnd = vStart
	}
	return vStart, vEnd
}

// --- MKV multi-audio indexing & single-track reading ---

func indexMultiAudioMKV(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*MultiAudioIndex, error) {
	const initialWindow int64 = 64 << 10
	readLen := min(size, initialWindow)
	win := make([]byte, readLen)
	if _, err := readFullAt(r, win, 0); err != nil {
		return nil, ErrFallback{Reason: "mkv_read_header_failed"}
	}

	pos := 0
	id, elSize, hdrLen, unknown, ok := readEBMLHeader(win, pos)
	if !ok || id != mkvIDHeader || unknown || elSize < 0 || int64(pos+hdrLen)+elSize > int64(len(win)) {
		return nil, ErrFallback{Reason: "mkv_invalid_ebml_header"}
	}
	if !validateMKVDocType(win[pos+hdrLen : pos+hdrLen+int(elSize)]) {
		return nil, ErrFallback{Reason: "mkv_unsupported_doctype"}
	}
	pos += hdrLen + int(elSize)

	segID, segSize, segHdrLen, segUnknown, ok := readEBMLHeader(win, pos)
	if !ok || segID != mkvIDSegment {
		return nil, ErrFallback{Reason: "mkv_missing_segment"}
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
			return nil, ErrFallback{Reason: "mkv_malformed_top_element"}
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
				return nil, ErrFallback{Reason: "mkv_info_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVHeaderElementBytes)
			if !ok {
				return nil, ErrFallback{Reason: "mkv_read_info_failed"}
			}
			infoPayload = p
		case mkvIDTracks:
			if elSz > MaxMKVHeaderElementBytes {
				return nil, ErrFallback{Reason: "mkv_tracks_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVHeaderElementBytes)
			if !ok {
				return nil, ErrFallback{Reason: "mkv_read_tracks_failed"}
			}
			tracksPayload = p
		case mkvIDCues:
			if elSz > MaxMKVCuesBytes {
				return nil, ErrFallback{Reason: "mkv_cues_too_large"}
			}
			p, ok := readWindowOrReader(r, win, payloadOffset, elSz, MaxMKVCuesBytes)
			if !ok {
				return nil, ErrFallback{Reason: "mkv_read_cues_failed"}
			}
			cuesPayload = p
		}
		curOffset = payloadOffset + elSz
	}

	for i := 0; i < len(secondarySeekHeads) && i < 2 && (infoPayload == nil || tracksPayload == nil || cuesPayload == nil); i++ {
		shOff := segDataOffset + secondarySeekHeads[i]
		if sh, err := readEBMLElementPayloadAt(r, segEndOffset, shOff, mkvIDSeekHead, MaxMKVHeaderElementBytes); err == nil {
			parseMKVSeekHead(sh, &seekInfoPos, &seekTracksPos, &seekCuesPos, nil)
		}
	}

	if infoPayload == nil && seekInfoPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekInfoPos, mkvIDInfo, MaxMKVHeaderElementBytes)
		if err != nil {
			return nil, err
		}
		infoPayload = p
	}
	if tracksPayload == nil && seekTracksPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekTracksPos, mkvIDTracks, MaxMKVHeaderElementBytes)
		if err != nil {
			return nil, err
		}
		tracksPayload = p
	}
	if cuesPayload == nil && seekCuesPos >= 0 {
		p, err := readEBMLElementPayloadAt(r, segEndOffset, segDataOffset+seekCuesPos, mkvIDCues, MaxMKVCuesBytes)
		if err != nil {
			return nil, err
		}
		cuesPayload = p
	}
	if cuesPayload == nil {
		p, err := discoverTrailingMKVCues(r, segDataOffset, segEndOffset)
		if err != nil {
			return nil, err
		}
		cuesPayload = p
	}

	if infoPayload == nil {
		return nil, ErrFallback{Reason: "mkv_missing_info"}
	}
	if tracksPayload == nil {
		return nil, ErrFallback{Reason: "mkv_missing_tracks"}
	}
	if cuesPayload == nil {
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}

	timestampScale, durationTicks, err := parseMKVInfoBox(infoPayload)
	if err != nil {
		return nil, err
	}

	videoTrack, audioTracks, err := parseMKVTracksBoxMulti(tracksPayload, timestampScale, videoTrackIdx, audioTrackIdxs)
	if err != nil {
		return nil, err
	}

	// Primary Cues track: video when present, else first audio track.
	cueTrackNum := uint64(0)
	if videoTrack != nil {
		cueTrackNum = videoTrack.trackNumber
	} else if len(audioTracks) > 0 {
		cueTrackNum = audioTracks[0].trackNumber
	}
	cues, err := parseMKVCuesBox(cuesPayload, segDataOffset, segEndOffset, timestampScale, cueTrackNum)
	if err != nil {
		return nil, err
	}
	if len(cues) == 0 {
		return nil, ErrFallback{Reason: "mkv_no_cues"}
	}

	memUsed := int64(len(cues))*24 + int64(len(cues))*40 + 512
	if videoTrack != nil {
		memUsed += int64(len(videoTrack.cfg.CodecConfig))
	}
	for _, a := range audioTracks {
		memUsed += int64(len(a.cfg.CodecConfig)) + 128
	}
	if memUsed > MaxIndexMemoryBytes {
		return nil, ErrFallback{Reason: "mkv_index_too_large"}
	}

	// Populate AC-3 / E-AC-3 codec configs from the first cluster when CodecPrivate is absent.
	clusterOff := firstClusterOffset
	if clusterOff < 0 {
		clusterOff = cues[0].clusterOffset
	}
	for _, a := range audioTracks {
		if a.needFrameConfig {
			if err := populateMKVAudioConfigFromCluster(r, segEndOffset, clusterOff, a); err != nil {
				return nil, err
			}
		}
	}

	var keyframes []Keyframe
	if videoTrack != nil {
		keyframes = make([]Keyframe, len(cues))
		vTS := int64(videoTrack.cfg.Timescale)
		for i, c := range cues {
			pts := mkvTimeToTimescale(c.cueTime, timestampScale, vTS)
			keyframes[i] = Keyframe{
				SampleIndex: i,
				PTS:         pts,
				DTS:         pts,
				TimeTicks:   c.timeTicks,
				Offset:      c.clusterOffset,
			}
		}
	}

	if durationTicks <= 0 && len(cues) > 0 {
		durationTicks = cues[len(cues)-1].timeTicks
	}

	var originTicks int64
	if len(keyframes) > 0 && keyframes[0].TimeTicks > 0 {
		originTicks = keyframes[0].TimeTicks
	} else if len(cues) > 0 && cues[0].timeTicks > 0 {
		originTicks = cues[0].timeTicks
	}

	audioOut := make([]MultiAudioTrack, len(audioTracks))
	for i, a := range audioTracks {
		audioOut[i] = MultiAudioTrack{
			ContainerTrackIndex: audioTrackIdxs[i],
			Config:              a.cfg,
		}
	}

	idx := &MultiAudioIndex{
		Container:     "mkv",
		DurationTicks: durationTicks,
		OriginTicks:   originTicks,
		VideoTrackIdx: videoTrackIdx,
		AudioTracks:   audioOut,
		Keyframes:     keyframes,
		memoryBytes:   memUsed,
		mkv: &mkvMultiAudioIndex{
			fileSize:       size,
			segDataOffset:  segDataOffset,
			segEndOffset:   segEndOffset,
			timestampScale: timestampScale,
			video:          videoTrack,
			audios:         audioTracks,
			cues:           cues,
		},
	}
	if videoTrack != nil {
		cfg := videoTrack.cfg
		idx.VideoTrack = &cfg
	}
	return idx, nil
}

func parseMKVTracksBoxMulti(data []byte, timestampScale uint64, videoTrackIdx int, audioTrackIdxs []int) (*mkvTrackInfo, []*mkvTrackInfo, error) {
	audioSlotByIdx := make(map[int]int, len(audioTrackIdxs))
	for slot, idx := range audioTrackIdxs {
		audioSlotByIdx[idx] = slot
	}

	var (
		entryIdx    int
		videoTrack  *mkvTrackInfo
		audioTracks = make([]*mkvTrackInfo, len(audioTrackIdxs))
		parseErr    error
	)

	ok := walkEBML(data, func(id uint32, payload []byte) bool {
		if id != mkvIDTrackEntry {
			return true
		}
		curIdx := entryIdx
		entryIdx++
		wantVideo := curIdx == videoTrackIdx
		audioSlot, wantAudio := audioSlotByIdx[curIdx]
		if !wantVideo && !wantAudio {
			return true
		}
		tr, err := parseMKVTrackEntryBox(payload, timestampScale, wantVideo)
		if err != nil {
			parseErr = err
			return false
		}
		// Every demuxed CMAF track uses independent track_ID = 1.
		tr.cfg.TrackID = 1
		if wantVideo {
			videoTrack = tr
		} else {
			tr.cfg.Language = normalizeISO639Lang(tr.cfg.Language)
			audioTracks[audioSlot] = tr
		}
		return true
	})
	if parseErr != nil {
		return nil, nil, parseErr
	}
	if !ok {
		return nil, nil, ErrFallback{Reason: "mkv_invalid_tracks"}
	}
	if videoTrackIdx >= 0 && videoTrack == nil {
		return nil, nil, ErrFallback{Reason: "video_track_not_found"}
	}
	for _, a := range audioTracks {
		if a == nil {
			return nil, nil, ErrFallback{Reason: "audio_track_not_found"}
		}
	}
	return videoTrack, audioTracks, nil
}

func (idx *MultiAudioIndex) readMKVVideoSegment(r io.ReaderAt, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mkv
	if m == nil || m.video == nil || len(m.cues) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	view := &Index{
		Container:     "mkv",
		DurationTicks: idx.DurationTicks,
		mkv: &mkvIndex{
			fileSize:       m.fileSize,
			segDataOffset:  m.segDataOffset,
			segEndOffset:   m.segEndOffset,
			timestampScale: m.timestampScale,
			video:          m.video,
			audio:          nil,
			cues:           m.cues,
		},
	}
	tracks, err := view.readMKVSegment(r, seg)
	if err != nil {
		return SegmentTrack{}, err
	}
	if len(tracks) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
	}
	tr := tracks[0]
	tr.TrackID = 1
	return tr, nil
}

func (idx *MultiAudioIndex) readMKVAudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mkv
	if m == nil || audioPos < 0 || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	view := &Index{
		Container:     "mkv",
		DurationTicks: idx.DurationTicks,
		mkv: &mkvIndex{
			fileSize:       m.fileSize,
			segDataOffset:  m.segDataOffset,
			segEndOffset:   m.segEndOffset,
			timestampScale: m.timestampScale,
			video:          nil,
			audio:          m.audios[audioPos],
			cues:           m.cues,
		},
	}
	tracks, err := view.readMKVSegment(r, seg)
	if err != nil {
		return SegmentTrack{}, err
	}
	if len(tracks) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
	}
	tr := tracks[0]
	tr.TrackID = 1
	return tr, nil
}

// iso639TwoToThree maps common ISO-639-1 2-letter primary language subtags to
// ISO-639-2/T 3-letter codes for ISO BMFF mdhd boxes.
var iso639TwoToThree = map[string]string{
	"ar": "ara",
	"cs": "ces",
	"da": "dan",
	"de": "deu",
	"el": "ell",
	"en": "eng",
	"es": "spa",
	"fi": "fin",
	"fr": "fra",
	"he": "heb",
	"hi": "hin",
	"hu": "hun",
	"id": "ind",
	"it": "ita",
	"ja": "jpn",
	"ko": "kor",
	"nl": "nld",
	"no": "nor",
	"pl": "pol",
	"pt": "por",
	"ro": "ron",
	"ru": "rus",
	"sv": "swe",
	"th": "tha",
	"tr": "tur",
	"uk": "ukr",
	"vi": "vie",
	"zh": "zho",
}

// normalizeISO639Lang normalizes an ISO-639-2, ISO-639-1, or BCP-47 language
// tag into a 3-letter lowercase ASCII ISO-639-2 code, defaulting to "und".
func normalizeISO639Lang(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(strings.TrimRight(lang, "\x00")))
	if lang == "" {
		return "und"
	}
	if sep := strings.IndexAny(lang, "-_"); sep > 0 {
		lang = lang[:sep]
	}
	if len(lang) == 2 {
		if mapped, ok := iso639TwoToThree[lang]; ok {
			return mapped
		}
		return "und"
	}
	if len(lang) == 3 &&
		lang[0] >= 'a' && lang[0] <= 'z' &&
		lang[1] >= 'a' && lang[1] <= 'z' &&
		lang[2] >= 'a' && lang[2] <= 'z' {
		return lang
	}
	return "und"
}
