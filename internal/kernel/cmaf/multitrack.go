package cmaf

import (
	"fmt"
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
	cues                  []MKVCueEntry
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

// MP4MultiAudioIndexSpec carries assembled MP4 metadata and track tables to
// construct a ready-to-use MultiAudioIndex directly in memory.
type MP4MultiAudioIndexSpec struct {
	FileSize       int64
	MovieTimescale uint32
	MovieDuration  uint64
	DurationMS     int64
	OriginMS       int64
	VideoTrackIdx  int
	VideoTable     *MP4TrackTable
	AudioTracks    []MultiAudioTrack
	AudioTables    []*MP4TrackTable
	Keyframes      []Keyframe
	MemoryBytes    int64
}

// NewMP4MultiAudioIndex constructs a ready-to-use MP4 MultiAudioIndex directly
// from parsed track tables with zero binary serialization round-trip.
func NewMP4MultiAudioIndex(spec MP4MultiAudioIndexSpec) *MultiAudioIndex {
	audioTracks := spec.AudioTracks
	audioTables := spec.AudioTables
	if len(audioTracks) == 0 {
		audioTracks = nil
		audioTables = nil
	}
	keyframes := spec.Keyframes
	if len(keyframes) == 0 {
		keyframes = nil
	}
	idx := &MultiAudioIndex{
		Container:     "mp4",
		DurationMS:    spec.DurationMS,
		OriginMS:      spec.OriginMS,
		VideoTrackIdx: spec.VideoTrackIdx,
		AudioTracks:   audioTracks,
		Keyframes:     keyframes,
		memoryBytes:   spec.MemoryBytes,
		mp4: &mp4MultiAudioIndex{
			fileSize:       spec.FileSize,
			movieTimescale: spec.MovieTimescale,
			movieDuration:  spec.MovieDuration,
			video:          spec.VideoTable,
			audios:         audioTables,
		},
	}
	if spec.VideoTable != nil {
		cfg := spec.VideoTable.cfg
		idx.VideoTrack = &cfg
	}
	return idx
}

// MKVTrackSpec carries per-track Matroska metadata for NewMKVMultiAudioIndex.
type MKVTrackSpec struct {
	Config       TrackConfig
	TrackNumber  uint64
	DefaultDurNs uint64
	CodecID      string
	Title        string
	CMAFMuxable  bool
}

// MKVMultiAudioIndexSpec carries assembled Matroska metadata and cue tables to
// construct a ready-to-use MultiAudioIndex directly in memory.
type MKVMultiAudioIndexSpec struct {
	FileSize              int64
	SegDataOffset         int64
	SegEndOffset          int64
	TimestampScale        uint64
	DurationMS            int64
	OriginMS              int64
	VideoTrackIdx         int
	Video                 *MKVTrackSpec
	AudioTracks           []MultiAudioTrack
	Audios                []MKVTrackSpec
	SubtitleTracks        []SubtitleTrack
	RawHeader             []byte
	Cues                  []MKVCueEntry
	Keyframes             []Keyframe
	GlobalMaxReorderDepth int
	VideoReorderShift     int64
	MemoryBytes           int64
}

// NewMKVMultiAudioIndex constructs a ready-to-use Matroska MultiAudioIndex
// directly from parsed container metadata and cues with zero binary round-trip.
func NewMKVMultiAudioIndex(spec MKVMultiAudioIndexSpec) *MultiAudioIndex {
	var videoInfo *mkvTrackInfo
	var videoCfg *TrackConfig
	if spec.Video != nil {
		cfg := spec.Video.Config
		videoCfg = &cfg
		videoInfo = &mkvTrackInfo{
			cfg:          cfg,
			trackNumber:  spec.Video.TrackNumber,
			defaultDurNs: spec.Video.DefaultDurNs,
			cmafMuxable:  true,
		}
	}
	var audioTracks []MultiAudioTrack
	var audioInfos []*mkvTrackInfo
	if len(spec.AudioTracks) > 0 {
		audioTracks = spec.AudioTracks
		audioInfos = make([]*mkvTrackInfo, len(spec.Audios))
		for i, a := range spec.Audios {
			audioInfos[i] = &mkvTrackInfo{
				cfg:          a.Config,
				trackNumber:  a.TrackNumber,
				defaultDurNs: a.DefaultDurNs,
				codecID:      a.CodecID,
				title:        a.Title,
				cmafMuxable:  a.CMAFMuxable,
			}
		}
	}
	subtitleTracks := spec.SubtitleTracks
	if len(subtitleTracks) == 0 {
		subtitleTracks = nil
	}
	keyframes := spec.Keyframes
	if len(keyframes) == 0 {
		keyframes = nil
	}
	return &MultiAudioIndex{
		Container:             "mkv",
		DurationMS:            spec.DurationMS,
		OriginMS:              spec.OriginMS,
		VideoTrack:            videoCfg,
		VideoTrackIdx:         spec.VideoTrackIdx,
		AudioTracks:           audioTracks,
		SubtitleTracks:        subtitleTracks,
		Keyframes:             keyframes,
		GlobalMaxReorderDepth: spec.GlobalMaxReorderDepth,
		VideoReorderShift:     spec.VideoReorderShift,
		memoryBytes:           spec.MemoryBytes,
		mkv: &mkvMultiAudioIndex{
			fileSize:              spec.FileSize,
			segDataOffset:         spec.SegDataOffset,
			segEndOffset:          spec.SegEndOffset,
			timestampScale:        spec.TimestampScale,
			video:                 videoInfo,
			audios:                audioInfos,
			subtitles:             subtitleTracks,
			rawHeader:             spec.RawHeader,
			cues:                  spec.Cues,
			globalMaxReorderDepth: spec.GlobalMaxReorderDepth,
			videoReorderShift:     spec.VideoReorderShift,
		},
	}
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

// SourceFileSize returns the indexed source container file size in bytes, or 0
// when unavailable.
func (idx *MultiAudioIndex) SourceFileSize() int64 {
	if idx == nil {
		return 0
	}
	if idx.mp4 != nil {
		return idx.mp4.fileSize
	}
	if idx.mkv != nil {
		return idx.mkv.fileSize
	}
	return 0
}

// BuildPrebuiltInits synthesizes single-track (track_ID = 1) CMAF init.mp4
// segments for the indexed video track and all CMAF-muxable audio tracks.
func (idx *MultiAudioIndex) BuildPrebuiltInits() (*PrebuiltInits, error) {
	if idx == nil {
		return nil, ErrFallback{Reason: "nil_index"}
	}
	p := &PrebuiltInits{}
	if idx.VideoTrack != nil {
		vInit, err := idx.BuildVideoInitSegment()
		if err != nil {
			return nil, fmt.Errorf("cmaf: build prebuilt video init: %w", err)
		}
		p.Video = vInit
	}
	if len(idx.AudioTracks) > 0 {
		p.Audios = make([][]byte, len(idx.AudioTracks))
		for i, tr := range idx.AudioTracks {
			if !tr.CMAFMuxable {
				continue
			}
			aInit, err := idx.BuildAudioInitSegment(i)
			if err != nil {
				return nil, fmt.Errorf("cmaf: build prebuilt audio init %d: %w", i, err)
			}
			p.Audios[i] = aInit
		}
	}
	return p, nil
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
	return idx.ReadVideoSegmentWithPolicy(r, seg, DefaultCoalescePolicy())
}

// ReadAudioSegment extracts and normalizes audio-only samples for the audio track
// at 0-based position audioPos in idx.AudioTracks, with TrackID = 1.
func (idx *MultiAudioIndex) ReadAudioSegment(r io.ReaderAt, audioPos int, seg SegmentSpec) (SegmentTrack, error) {
	return idx.ReadAudioSegmentWithPolicy(r, audioPos, seg, DefaultCoalescePolicy())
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
	return idx.BuildVideoMediaSegmentWithPolicy(r, seq, seg, DefaultCoalescePolicy())
}

// BuildAudioMediaSegment reads and muxes a single audio-only media segment (track_ID = 1)
// for the audio track at 0-based position audioPos within idx.AudioTracks.
func (idx *MultiAudioIndex) BuildAudioMediaSegment(r io.ReaderAt, audioPos int, seq uint32, seg SegmentSpec) ([]byte, error) {
	return idx.BuildAudioMediaSegmentWithPolicy(r, audioPos, seq, seg, DefaultCoalescePolicy())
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
