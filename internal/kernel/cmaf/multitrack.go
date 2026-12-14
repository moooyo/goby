package cmaf

import (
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
// media segment (styp + one or more bounded moof/traf + mdat pairs) for a
// demuxed video or audio track using DefaultFragmentBudget().
func BuildSingleTrackMediaSegment(seq uint32, track SegmentTrack) ([]byte, error) {
	return BuildSingleTrackMediaSegmentWithBudget(seq, track, DefaultFragmentBudget())
}

// BuildSingleTrackMediaSegmentWithBudget constructs a single-track (track_ID = 1)
// CMAF media segment bounded by budget.
func BuildSingleTrackMediaSegmentWithBudget(seq uint32, track SegmentTrack, budget FragmentBudget) ([]byte, error) {
	track.TrackID = 1
	return BuildMediaSegmentWithBudget(seq, []SegmentTrack{track}, budget)
}

// BuildSingleTrackMediaSegmentFragments plans and emits bounded atomic single-track
// (track_ID = 1) CMAF fragments progressively via emit.
func BuildSingleTrackMediaSegmentFragments(
	seq uint32,
	track SegmentTrack,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	track.TrackID = 1
	return BuildMediaSegmentFragments(seq, []SegmentTrack{track}, budget, emit)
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
		targetStartDTS := RescaleInt64(seg.StartMS, int64(video.cfg.Timescale), MillisecondsPerSecond) - video.editShift
		vStart = video.sampleAtDTS(targetStartDTS)
		if seg.EndMS > seg.StartMS {
			targetEndDTS := RescaleInt64(seg.EndMS, int64(video.cfg.Timescale), MillisecondsPerSecond) - video.editShift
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
	tracks, err := readMKVTrackSegment(idx.mkv, idx.DurationMS, r, seg, video, audio)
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
