package cmaf

import (
	"encoding/binary"
	"io"
	"strings"
)

// MultiAudioTrack describes one indexed audio track within a MultiAudioIndex.
// Config.TrackID is always 1 so each demuxed audio rendition produces an
// independent single-track CMAF stream when CMAFMuxable is true. Non-CMAF
// audio tracks (e.g. TrueHD, DTS/DTS-HD, PCM, Vorbis, MP3) are captured with
// CMAFMuxable = false so Tier 1 Remux excludes them while Demux-at-Edge knows
// about every track in the container.
type MultiAudioTrack struct {
	ContainerTrackIndex int
	TrackNumber         uint64 // Matroska TrackNumber (0 for MP4)
	CodecID             string // raw container codec ID (e.g. "A_TRUEHD", "A_DTS", "A_AAC")
	Title               string // optional container track title (MKV Name 0x536E)
	CMAFMuxable         bool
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
	fileSize              int64
	segDataOffset         int64
	segEndOffset          int64
	timestampScale        uint64
	video                 *mkvTrackInfo
	audios                []*mkvTrackInfo
	subtitles             []SubtitleTrack
	rawHeader             []byte // EBML Header + unknown-size Segment + Info + Tracks
	cues                  []mkvCueEntry
	globalMaxReorderDepth int
	videoReorderShift     int64
}

// MultiAudioIndex holds bounded container metadata and sample/cue tables for
// one optional video track plus N audio tracks (and embedded MKV subtitle tracks)
// from a single MP4 or MKV file.
// Every CMAF-muxable track produces independent single-track (track_ID = 1) CMAF
// init and media segments aligned on the same deterministic timeline origin OriginMS.
type MultiAudioIndex struct {
	Container             string // "mp4" or "mkv"
	DurationMS            int64
	OriginMS              int64 // shared deterministic timeline origin t0 in milliseconds
	VideoTrack            *TrackConfig
	VideoTrackIdx         int // 0-based container track index, or -1 if omitted
	AudioTracks           []MultiAudioTrack
	SubtitleTracks        []SubtitleTrack
	Keyframes             []Keyframe
	GlobalMaxReorderDepth int   // full-file maximum B-frame reorder depth (MKV video)
	VideoReorderShift     int64 // global DTS shift in video timescale units (MKV video)

	memoryBytes int64
	mp4         *mp4MultiAudioIndex
	mkv         *mkvMultiAudioIndex
}

// HasMKVRawHeader reports whether idx holds pre-assembled Matroska header bytes
// (EBML Header + unknown-size Segment + Info + Tracks) for O(1) raw MKV windowing.
func (idx *MultiAudioIndex) HasMKVRawHeader() bool {
	return idx != nil && idx.Container == "mkv" && idx.mkv != nil && len(idx.mkv.rawHeader) > 0 && len(idx.mkv.cues) > 0
}

// MKVRawHeader returns the pre-assembled Matroska header prefix bytes, or nil
// for non-MKV indices. Callers must treat the returned slice as read-only.
func (idx *MultiAudioIndex) MKVRawHeader() []byte {
	if idx == nil || idx.mkv == nil {
		return nil
	}
	return idx.mkv.rawHeader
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
func (idx *MultiAudioIndex) Segments(targetDurationMS int64) []SegmentSpec {
	if idx == nil {
		return nil
	}
	totalVideoSamples := 0
	if idx.mp4 != nil && idx.mp4.video != nil {
		totalVideoSamples = int(idx.mp4.video.sampleCount)
	}
	return partitionSegments(idx.Keyframes, idx.OriginMS, idx.DurationMS, totalVideoSamples, targetDurationMS)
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
	if !idx.AudioTracks[audioPos].CMAFMuxable {
		return nil, ErrFallback{Reason: "audio_track_not_cmaf_muxable"}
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
	if !idx.AudioTracks[audioPos].CMAFMuxable {
		return SegmentTrack{}, ErrFallback{Reason: "audio_track_not_cmaf_muxable"}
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

	var durationMS int64
	if movieDuration > 0 {
		durationMS = rescaleInt64(int64(movieDuration), MillisecondsPerSecond, int64(movieTimescale))
	}
	if videoTable != nil && videoTable.totalDuration > 0 {
		vt := rescaleInt64(videoTable.totalDuration+videoTable.editShift, MillisecondsPerSecond, int64(videoTable.cfg.Timescale))
		if vt > durationMS {
			durationMS = vt
		}
	}
	if durationMS <= 0 {
		for _, tbl := range audioTables {
			if tbl.totalDuration > 0 {
				at := rescaleInt64(tbl.totalDuration+tbl.editShift, MillisecondsPerSecond, int64(tbl.cfg.Timescale))
				if at > durationMS {
					durationMS = at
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
				TimeMS:      rescaleInt64(pts, MillisecondsPerSecond, int64(videoTable.cfg.Timescale)),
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
			originMS = rescaleInt64(firstPTS, MillisecondsPerSecond, int64(audioTables[0].cfg.Timescale))
		}
	}

	audioOut := make([]MultiAudioTrack, len(audioTables))
	for i, tbl := range audioTables {
		audioOut[i] = MultiAudioTrack{
			ContainerTrackIndex: audioTrackIdxs[i],
			CMAFMuxable:         true,
			Config:              tbl.cfg,
		}
	}

	idx := &MultiAudioIndex{
		Container:     "mp4",
		DurationMS:    durationMS,
		OriginMS:      originMS,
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
	return buildMP4SegmentTrack(m.video, 1, vStart, videoBufs, false)
}

func (idx *MultiAudioIndex) readMP4AudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mp4
	if m == nil || audioPos < 0 || audioPos >= len(m.audios) || m.audios[audioPos] == nil {
		return SegmentTrack{}, ErrFallback{Reason: "mp4_not_indexed"}
	}
	audio := m.audios[audioPos]
	_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(m.video, seg, idx.DurationMS)
	aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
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
	return buildMP4SegmentTrack(audio, 1, aStart, audioBufs, true)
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
		targetStartDTS := rescaleInt64(seg.StartMS, int64(video.cfg.Timescale), MillisecondsPerSecond) - video.editShift
		vStart = video.sampleAtDTS(targetStartDTS)
		if seg.EndMS > seg.StartMS {
			targetEndDTS := rescaleInt64(seg.EndMS, int64(video.cfg.Timescale), MillisecondsPerSecond) - video.editShift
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
	if memUsed > MaxIndexMemoryBytes {
		return nil, ErrFallback{Reason: "mkv_index_too_large"}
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

	var keyframes []Keyframe
	if videoTrack != nil {
		keyframes = make([]Keyframe, len(cues))
		vTS := int64(videoTrack.cfg.Timescale)
		for i, c := range cues {
			pts := mkvTimeToTimescale(c.cueTime, meta.timestampScale, vTS)
			keyframes[i] = Keyframe{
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

	audioOut := make([]MultiAudioTrack, len(audioTracks))
	for i, a := range audioTracks {
		audioOut[i] = MultiAudioTrack{
			ContainerTrackIndex: resolvedAudioIdxs[i],
			TrackNumber:         a.trackNumber,
			CodecID:             a.codecID,
			Title:               a.title,
			CMAFMuxable:         a.cmafMuxable,
			Config:              a.cfg,
		}
	}

	idx := &MultiAudioIndex{
		Container:             "mkv",
		DurationMS:            durationMS,
		OriginMS:              originMS,
		VideoTrackIdx:         videoTrackIdx,
		AudioTracks:           audioOut,
		SubtitleTracks:        subtitleTracks,
		Keyframes:             keyframes,
		GlobalMaxReorderDepth: globalMaxReorderDepth,
		VideoReorderShift:     videoReorderShift,
		memoryBytes:           memUsed,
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

func (idx *MultiAudioIndex) readMKVVideoSegment(r io.ReaderAt, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mkv
	if m == nil || m.video == nil || len(m.cues) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	return idx.readMKVSingleTrack(r, seg, m.video, nil)
}

func (idx *MultiAudioIndex) readMKVAudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	m := idx.mkv
	if m == nil || audioPos < 0 || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	return idx.readMKVSingleTrack(r, seg, nil, m.audios[audioPos])
}

func (idx *MultiAudioIndex) readMKVSingleTrack(r io.ReaderAt, seg SegmentSpec, video, audio *mkvTrackInfo) (SegmentTrack, error) {
	m := idx.mkv
	view := &Index{
		Container:  "mkv",
		DurationMS: idx.DurationMS,
		mkv: &mkvIndex{
			fileSize:              m.fileSize,
			segDataOffset:         m.segDataOffset,
			segEndOffset:          m.segEndOffset,
			timestampScale:        m.timestampScale,
			video:                 video,
			audio:                 audio,
			cues:                  m.cues,
			globalMaxReorderDepth: m.globalMaxReorderDepth,
			videoReorderShift:     m.videoReorderShift,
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
