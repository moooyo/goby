// Package cmaftest provides test-only pure-Go MP4/MKV container parsers and
// goby.idx.v2 binary index serializers for unit tests and cross-language Rust
// parity verification. Production goby.idx.v2 index building runs exclusively
// in the resident Rust goby-gpu-helper (enforced by internal/archlint).
package cmaftest

import (
	"io"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

// IndexEncodeOptions controls serialization options for MarshalMultiAudioIndex
// and BuildIndexBlob.
type IndexEncodeOptions struct {
	IncludePrebuiltInits bool
	Flags                uint16
}

// BuiltIndex holds the parsed container metadata and raw sample/cue tables
// produced by the pure-Go test index builder prior to goby.idx.v2 encoding.
type BuiltIndex struct {
	Container             string
	DurationMS            int64
	OriginMS              int64
	VideoTrack            *cmaf.TrackConfig
	VideoTrackIdx         int
	AudioTracks           []cmaf.MultiAudioTrack
	SubtitleTracks        []cmaf.SubtitleTrack
	Keyframes             []cmaf.Keyframe
	GlobalMaxReorderDepth int
	VideoReorderShift     int64

	mp4 *mp4MultiAudioIndex
	mkv *mkvMultiAudioIndex
}

// HasMKVRawHeader reports whether idx holds pre-assembled Matroska header bytes.
func (idx *BuiltIndex) HasMKVRawHeader() bool {
	return idx != nil && idx.Container == "mkv" && idx.mkv != nil && len(idx.mkv.rawHeader) > 0 && len(idx.mkv.cues) > 0
}

// MKVRawHeader returns the pre-assembled Matroska header prefix bytes, or nil
// for non-MKV indices.
func (idx *BuiltIndex) MKVRawHeader() []byte {
	if idx == nil || idx.mkv == nil {
		return nil
	}
	return idx.mkv.rawHeader
}

// BuildVideoInitSegment builds the video-only init.mp4 (track_ID = 1).
func (idx *BuiltIndex) BuildVideoInitSegment() ([]byte, error) {
	if idx == nil || idx.VideoTrack == nil {
		return nil, cmaf.ErrFallback{Reason: "video_track_not_found"}
	}
	return cmaf.BuildVideoOnlyInitSegment(*idx.VideoTrack)
}

// BuildAudioInitSegment builds the audio-only init.mp4 (track_ID = 1) for the
// audio track at 0-based position audioPos within idx.AudioTracks.
func (idx *BuiltIndex) BuildAudioInitSegment(audioPos int) ([]byte, error) {
	if idx == nil || audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return nil, cmaf.ErrFallback{Reason: "audio_track_not_found"}
	}
	if !idx.AudioTracks[audioPos].CMAFMuxable {
		return nil, cmaf.ErrFallback{Reason: "audio_track_not_cmaf_muxable"}
	}
	return cmaf.BuildAudioOnlyInitSegment(idx.AudioTracks[audioPos].Config)
}

// BuildIndex parses an MP4/MOV or MKV/WebM container via bounded io.ReaderAt
// calls into a BuiltIndex suitable for MarshalMultiAudioIndex.
func BuildIndex(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*BuiltIndex, error) {
	return buildIndexCore(r, size, videoTrackIdx, audioTrackIdxs, true)
}

func buildIndexCore(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int, allowNonCMAFAudio bool) (*BuiltIndex, error) {
	if r == nil || size < 16 {
		return nil, cmaf.ErrFallback{Reason: "container_too_small"}
	}
	if videoTrackIdx < 0 && len(audioTrackIdxs) == 0 {
		return nil, cmaf.ErrFallback{Reason: "no_tracks_selected"}
	}

	seen := make(map[int]bool, len(audioTrackIdxs)+1)
	if videoTrackIdx >= 0 {
		seen[videoTrackIdx] = true
	}
	for _, aIdx := range audioTrackIdxs {
		if aIdx < 0 {
			return nil, cmaf.ErrFallback{Reason: "invalid_audio_track_index"}
		}
		if seen[aIdx] {
			return nil, cmaf.ErrFallback{Reason: "duplicate_track_index"}
		}
		seen[aIdx] = true
	}

	var magic [4]byte
	if _, err := readFullAt(r, magic[:], 0); err != nil {
		return nil, cmaf.ErrFallback{Reason: "container_read_header_failed"}
	}
	if magic[0] == 0x1A && magic[1] == 0x45 && magic[2] == 0xDF && magic[3] == 0xA3 {
		return indexMultiAudioMKVCore(r, size, videoTrackIdx, audioTrackIdxs, allowNonCMAFAudio)
	}
	return indexMultiAudioMP4(r, size, videoTrackIdx, audioTrackIdxs)
}

// BuildIndexBlob parses an MP4/MOV or MKV/WebM container and directly
// serializes it into a binary goby.idx.v2 index blob.
func BuildIndexBlob(
	r io.ReaderAt,
	size int64,
	videoTrackIdx int,
	audioTrackIdxs []int,
	sourceMtimeNS int64,
	opts IndexEncodeOptions,
) ([]byte, error) {
	built, err := BuildIndex(r, size, videoTrackIdx, audioTrackIdxs)
	if err != nil {
		return nil, err
	}
	return MarshalMultiAudioIndex(built, sourceMtimeNS, opts)
}

// IndexMultiAudio parses an MP4/MOV or MKV/WebM container, serializes it to
// goby.idx.v2 bytes, and decodes it via cmaf.UnmarshalMultiAudioIndex so tests
// exercise the exact production index representation without exporting builder
// internals from internal/kernel/cmaf.
func IndexMultiAudio(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*cmaf.MultiAudioIndex, error) {
	blob, err := BuildIndexBlob(r, size, videoTrackIdx, audioTrackIdxs, 0, IndexEncodeOptions{})
	if err != nil {
		return nil, err
	}
	idx, _, err := cmaf.UnmarshalMultiAudioIndex(blob, size)
	if err != nil {
		return nil, err
	}
	return idx, nil
}

// IndexMultiAudioMKVStrict parses an MKV/WebM container rejecting non-CMAF
// audio tracks (used by MKV fallback unit tests) and returns a decoded
// *cmaf.MultiAudioIndex via goby.idx.v2 round-trip.
func IndexMultiAudioMKVStrict(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int) (*cmaf.MultiAudioIndex, error) {
	built, err := buildIndexCore(r, size, videoTrackIdx, audioTrackIdxs, false)
	if err != nil {
		return nil, err
	}
	blob, err := MarshalMultiAudioIndex(built, 0, IndexEncodeOptions{})
	if err != nil {
		return nil, err
	}
	idx, _, err := cmaf.UnmarshalMultiAudioIndex(blob, size)
	if err != nil {
		return nil, err
	}
	return idx, nil
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	n, err := r.ReadAt(buf, off)
	if err == io.EOF && n == len(buf) {
		return n, nil
	}
	return n, err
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
