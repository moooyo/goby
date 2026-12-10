package ffmpeg

import (
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidSpec indicates a malformed or unsupported FFmpeg transcode specification.
var ErrInvalidSpec = errors.New("ffmpeg: invalid spec")

const (
	// MaxInlineBurnSubtitleBytes caps inlined text subtitle payloads sent inside
	// WindowTranscodeSpec for remote-safe burn-in (4 MiB).
	MaxInlineBurnSubtitleBytes = 4 << 20

	defaultGridDurationMS    int64 = 4000
	defaultChunkDurationMS   int64 = 500
	defaultSegmentDurationMS int64 = 4000
	defaultVideoBitrateBPS   int64 = 4_000_000
	defaultAACBitrateBPS     int64 = 192_000
	defaultOpusBitrateBPS    int64 = 128_000
	defaultAudioChannels           = 2
	defaultAudioSampleRate         = 48000
	defaultThreads                 = 2

	minGridDurationMS    int64 = 500
	maxGridDurationMS    int64 = 30_000
	minChunkDurationMS   int64 = 100
	minSegmentDurationMS int64 = 500
	maxSegmentDurationMS int64 = 30_000
	maxDurationMS        int64 = 30 * 24 * 60 * 60 * 1000
	minVideoBitrateBPS   int64 = 64_000
	maxVideoBitrateBPS   int64 = 200_000_000
	minAudioBitrateBPS   int64 = 8_000
	maxAudioBitrateBPS   int64 = 1_024_000
	maxVideoDimension          = 8192
	maxAudioChannels           = 8
	maxStreamIndex             = 4095
	maxThreads                 = 64

	defaultDRIDevice  = "/dev/dri/renderD128"
	defaultCUDADevice = "0"
)

var allowedInputFormats = map[string]struct{}{
	"matroska":   {},
	"webm":       {},
	"mp4":        {},
	"mov":        {},
	"mpegts":     {},
	"mpeg":       {},
	"avi":        {},
	"asf":        {},
	"flv":        {},
	"ogg":        {},
	"aac":        {},
	"ac3":        {},
	"eac3":       {},
	"dts":        {},
	"truehd":     {},
	"flac":       {},
	"mp3":        {},
	"wav":        {},
	"h264":       {},
	"hevc":       {},
	"av1":        {},
	"ivf":        {},
	"mpegvideo":  {},
}

var allowedAudioSampleRates = map[int]struct{}{
	8000:  {},
	11025: {},
	12000: {},
	16000: {},
	22050: {},
	24000: {},
	32000: {},
	44100: {},
	48000: {},
	64000: {},
	88200: {},
	96000: {},
}

var allowedSubtitleExtractCodecs = map[string]struct{}{
	"copy":   {},
	"webvtt": {},
	"srt":    {},
	"subrip": {},
	"ass":    {},
	"ssa":    {},
	"sup":    {},
}

var allowedBitmapSubtitleCodecs = map[string]struct{}{
	"pgs":               {},
	"hdmv_pgs_subtitle": {},
	"dvdsub":            {},
	"dvd_subtitle":      {},
	"vobsub":            {},
	"dvbsub":            {},
	"dvb_subtitle":      {},
}

// AudioTranscodeSpec configures Tier 2 Demuxed Hybrid Audio-Only CMAF
// transcoding. Video is served via pure-Go remux while only the incompatible
// audio track is transcoded into fragmented MP4 CMAF segments on pipe:1.
type AudioTranscodeSpec struct {
	Input             string
	InputFormat       string
	AudioStreamIndex  int
	AudioCodec        string // "aac" or "opus"
	Channels          int    // defaults to 2
	BitrateBPS        int64  // defaults to 192000 (aac) or 128000 (opus)
	SampleRate        int    // defaults to 48000
	StartMS           int64
	PreRollMS         int64
	DurationMS        int64 // optional; 0 streams until EOF
	SegmentDurationMS int64 // defaults to 4000
	Threads           int   // defaults to 2
}

// WindowTranscodeSpec configures Tier 3 Windowed Deterministic-Grid CMAF
// transcoding to pipe:1, identical for local execution and remote workers.
type WindowTranscodeSpec struct {
	Input            string
	InputFormat      string
	VideoStreamIndex int
	AudioStreamIndex int // < 0 or empty AudioCodec disables audio
	StartMS          int64
	PreRollMS        int64
	DurationMS       int64 // optional; 0 streams continuously forward
	GridDurationMS   int64 // defaults to 4000
	ChunkDurationMS  int64 // optional progressive CMAF fragment duration in ms; 0 defaults to 500 when GridDurationMS >= 2000, < 0 disables chunking

	VideoCodec      string // "h264", "hevc", or "av1"
	TargetWidth     int    // optional even width; requires TargetHeight
	TargetHeight    int    // optional even height; requires TargetWidth
	VideoBitrateBPS int64  // defaults to 4000000
	TargetBitDepth  int    // 8 or 10; defaults to 8

	SourceCodec      string
	SourceBitDepth   int    // 8, 10, or 12; defaults to 8
	SourceChroma     string // "420", "422", "444"; defaults to "420"
	SourceHDR        string // "", "sdr", "hdr10", "hlg", "dolbyvision"
	SourceInterlaced bool
	PreserveHDR      bool // when true on HDR10/HLG sources, preserve BT.2020 10-bit HDR instead of tone-mapping to SDR

	AudioCodec      string // "", "copy", "aac", or "opus"
	AudioChannels   int
	AudioBitrateBPS int64
	AudioSampleRate int

	BurnSubtitlePath        string
	BurnSubtitleData        []byte // optional inlined text subtitle bytes (<= MaxInlineBurnSubtitleBytes) for remote-safe burn-in
	BurnSubtitleExt         string // optional text subtitle extension (".srt", ".vtt", ".ass", ".ssa") for BurnSubtitleData
	BurnSubtitleStreamIndex int    // input stream index for bitmap subtitle burn-in when BurnSubtitleCodec is set
	BurnSubtitleCodec       string // e.g. "pgs", "dvdsub" for bitmap overlay burn-in
	Hardware                HardwareMatrix
	Threads                 int // defaults to 2
}

// ProgressiveSpec configures protocol-neutral single-stream progressive
// fallback from StartMS to pipe:1.
type ProgressiveSpec struct {
	Input            string
	InputFormat      string
	Container        string // "mp4", "mkv", or "webm"
	VideoStreamIndex int    // < 0 disables video
	AudioStreamIndex int    // < 0 disables audio
	StartMS          int64
	DurationMS       int64

	VideoCodec      string // "", "copy", "h264", "hevc", "av1", or "vp9"
	TargetWidth     int
	TargetHeight    int
	VideoBitrateBPS int64
	TargetBitDepth  int

	SourceCodec      string
	SourceBitDepth   int
	SourceChroma     string
	SourceHDR        string
	SourceInterlaced bool

	AudioCodec      string // "", "copy", "aac", or "opus"
	AudioChannels   int
	AudioBitrateBPS int64
	AudioSampleRate int

	BurnSubtitlePath string
	Hardware         HardwareMatrix
	Threads          int
}

// SubtitleExtractTrack describes one embedded subtitle output in a single-pass
// extraction run.
type SubtitleExtractTrack struct {
	StreamIndex int
	Codec       string // defaults to "copy" ("copy", "webvtt", "srt", "subrip", "ass", "ssa", "sup")
	OutputPath  string
}

// AttachmentExtractTarget describes one embedded attachment (for example an
// ASS font) dumped via FFmpeg -dump_attachment in the same sequential pass.
type AttachmentExtractTarget struct {
	StreamIndex int
	OutputPath  string
}

// SubtitleExtractSpec configures single-pass MKV embedded subtitle and
// attachment extraction.
type SubtitleExtractSpec struct {
	Input              string
	InputFormat        string
	Tracks             []SubtitleExtractTrack
	Attachments        []AttachmentExtractTarget
	DumpAttachmentsDir string // when set, emit -dump_attachment:t "" before -i (caller sets cmd.Dir)
	Threads            int
}

// Validate validates an AudioTranscodeSpec.
func (s AudioTranscodeSpec) Validate() error {
	if err := validateInputSource(s.Input); err != nil {
		return err
	}
	if err := validateInputFormat(s.InputFormat); err != nil {
		return err
	}
	if s.AudioStreamIndex < 0 || s.AudioStreamIndex > maxStreamIndex {
		return invalidSpec("audio stream index")
	}
	codec := strings.ToLower(strings.TrimSpace(s.AudioCodec))
	if codec != "aac" && codec != "opus" {
		return invalidSpec("unsupported audio codec %q", s.AudioCodec)
	}
	if err := validateAudioParams(codec, s.Channels, s.BitrateBPS, s.SampleRate); err != nil {
		return err
	}
	if err := validateTiming(s.StartMS, s.PreRollMS, s.DurationMS); err != nil {
		return err
	}
	if s.SegmentDurationMS < 0 || (s.SegmentDurationMS > 0 && (s.SegmentDurationMS < minSegmentDurationMS || s.SegmentDurationMS > maxSegmentDurationMS)) {
		return invalidSpec("segment duration ms")
	}
	if err := validateThreads(s.Threads); err != nil {
		return err
	}
	return nil
}

// Validate validates a WindowTranscodeSpec.
func (s WindowTranscodeSpec) Validate() error {
	if err := validateInputSource(s.Input); err != nil {
		return err
	}
	if err := validateInputFormat(s.InputFormat); err != nil {
		return err
	}
	if s.VideoStreamIndex < 0 || s.VideoStreamIndex > maxStreamIndex {
		return invalidSpec("video stream index")
	}
	if s.AudioStreamIndex < -1 || s.AudioStreamIndex > maxStreamIndex {
		return invalidSpec("audio stream index")
	}
	if err := validateTiming(s.StartMS, s.PreRollMS, s.DurationMS); err != nil {
		return err
	}
	if s.GridDurationMS < 0 || (s.GridDurationMS > 0 && (s.GridDurationMS < minGridDurationMS || s.GridDurationMS > maxGridDurationMS)) {
		return invalidSpec("grid duration ms")
	}
	if s.ChunkDurationMS > 0 && (s.ChunkDurationMS < minChunkDurationMS || s.ChunkDurationMS > maxGridDurationMS) {
		return invalidSpec("chunk duration ms")
	}

	vcodec := normalizeCodec(s.VideoCodec)
	if vcodec != "h264" && vcodec != "hevc" && vcodec != "av1" {
		return invalidSpec("unsupported video codec %q", s.VideoCodec)
	}
	if err := validateVideoTarget(vcodec, s.TargetWidth, s.TargetHeight, s.VideoBitrateBPS, s.TargetBitDepth); err != nil {
		return err
	}
	if err := validateSourceVideo(s.SourceBitDepth, s.SourceChroma, s.SourceHDR); err != nil {
		return err
	}

	acodec := strings.ToLower(strings.TrimSpace(s.AudioCodec))
	hasAudio := s.AudioStreamIndex >= 0 && acodec != ""
	if hasAudio {
		if s.AudioStreamIndex == s.VideoStreamIndex {
			return invalidSpec("video and audio stream indexes must differ")
		}
		if acodec != "copy" && acodec != "aac" && acodec != "opus" {
			return invalidSpec("unsupported audio codec %q", s.AudioCodec)
		}
		if acodec != "copy" {
			if err := validateAudioParams(acodec, s.AudioChannels, s.AudioBitrateBPS, s.AudioSampleRate); err != nil {
				return err
			}
		}
	}

	if err := validateOptionalPath(s.BurnSubtitlePath, "burn subtitle path"); err != nil {
		return err
	}
	if len(s.BurnSubtitleData) > MaxInlineBurnSubtitleBytes {
		return invalidSpec("burn subtitle data exceeds %d byte cap", MaxInlineBurnSubtitleBytes)
	}
	if s.BurnSubtitleExt != "" {
		if _, ok := normalizeInlineBurnSubtitleExt(s.BurnSubtitleExt); !ok {
			return invalidSpec("unsupported inline burn subtitle extension %q", s.BurnSubtitleExt)
		}
	}
	if s.BurnSubtitleStreamIndex < -1 || s.BurnSubtitleStreamIndex > maxStreamIndex {
		return invalidSpec("burn subtitle stream index")
	}
	burnCodec := strings.ToLower(strings.TrimSpace(s.BurnSubtitleCodec))
	if burnCodec != "" {
		if s.BurnSubtitlePath != "" || len(s.BurnSubtitleData) > 0 {
			return invalidSpec("burn subtitle path/data and bitmap subtitle codec are mutually exclusive")
		}
		if _, ok := allowedBitmapSubtitleCodecs[burnCodec]; !ok {
			return invalidSpec("unsupported bitmap burn subtitle codec %q", s.BurnSubtitleCodec)
		}
		if s.BurnSubtitleStreamIndex < 0 {
			return invalidSpec("bitmap burn subtitle codec requires non-negative burn subtitle stream index")
		}
		if s.BurnSubtitleStreamIndex == s.VideoStreamIndex {
			return invalidSpec("video and burn subtitle stream indexes must differ")
		}
		if hasAudio && s.BurnSubtitleStreamIndex == s.AudioStreamIndex {
			return invalidSpec("audio and burn subtitle stream indexes must differ")
		}
	}
	if err := validateHardwareMatrix(s.Hardware); err != nil {
		return err
	}
	if err := validateThreads(s.Threads); err != nil {
		return err
	}
	return nil
}

// Validate validates a ProgressiveSpec.
func (s ProgressiveSpec) Validate() error {
	if err := validateInputSource(s.Input); err != nil {
		return err
	}
	if err := validateInputFormat(s.InputFormat); err != nil {
		return err
	}
	container := strings.ToLower(strings.TrimSpace(s.Container))
	if container != "mp4" && container != "mkv" && container != "webm" {
		return invalidSpec("unsupported container %q", s.Container)
	}
	if s.VideoStreamIndex < -1 || s.VideoStreamIndex > maxStreamIndex {
		return invalidSpec("video stream index")
	}
	if s.AudioStreamIndex < -1 || s.AudioStreamIndex > maxStreamIndex {
		return invalidSpec("audio stream index")
	}
	if err := validateTiming(s.StartMS, 0, s.DurationMS); err != nil {
		return err
	}

	vcodec := strings.ToLower(strings.TrimSpace(s.VideoCodec))
	if vcodec != "" && vcodec != "copy" {
		vcodec = normalizeCodec(vcodec)
	}
	acodec := strings.ToLower(strings.TrimSpace(s.AudioCodec))

	hasVideo := s.VideoStreamIndex >= 0 && vcodec != ""
	hasAudio := s.AudioStreamIndex >= 0 && acodec != ""
	if !hasVideo && !hasAudio {
		return invalidSpec("at least one video or audio stream is required")
	}
	if vcodec != "" && s.VideoStreamIndex < 0 {
		return invalidSpec("video codec requires non-negative video stream index")
	}
	if acodec != "" && s.AudioStreamIndex < 0 {
		return invalidSpec("audio codec requires non-negative audio stream index")
	}
	if hasVideo && hasAudio && s.VideoStreamIndex == s.AudioStreamIndex {
		return invalidSpec("video and audio stream indexes must differ")
	}

	if hasVideo {
		switch container {
		case "mp4":
			if vcodec != "copy" && vcodec != "h264" && vcodec != "hevc" && vcodec != "av1" {
				return invalidSpec("unsupported mp4 video codec %q", s.VideoCodec)
			}
		case "mkv":
			if vcodec != "copy" && vcodec != "h264" && vcodec != "hevc" && vcodec != "av1" && vcodec != "vp9" {
				return invalidSpec("unsupported mkv video codec %q", s.VideoCodec)
			}
		case "webm":
			if vcodec != "copy" && vcodec != "vp9" && vcodec != "av1" {
				return invalidSpec("unsupported webm video codec %q", s.VideoCodec)
			}
		}
		if vcodec != "copy" {
			if err := validateVideoTarget(vcodec, s.TargetWidth, s.TargetHeight, s.VideoBitrateBPS, s.TargetBitDepth); err != nil {
				return err
			}
			if err := validateSourceVideo(s.SourceBitDepth, s.SourceChroma, s.SourceHDR); err != nil {
				return err
			}
		}
	}

	if hasAudio {
		switch container {
		case "webm":
			if acodec != "copy" && acodec != "opus" {
				return invalidSpec("unsupported webm audio codec %q", s.AudioCodec)
			}
		default:
			if acodec != "copy" && acodec != "aac" && acodec != "opus" {
				return invalidSpec("unsupported audio codec %q", s.AudioCodec)
			}
		}
		if acodec != "copy" {
			if err := validateAudioParams(acodec, s.AudioChannels, s.AudioBitrateBPS, s.AudioSampleRate); err != nil {
				return err
			}
		}
	}

	if err := validateOptionalPath(s.BurnSubtitlePath, "burn subtitle path"); err != nil {
		return err
	}
	if err := validateHardwareMatrix(s.Hardware); err != nil {
		return err
	}
	if err := validateThreads(s.Threads); err != nil {
		return err
	}
	return nil
}

// Validate validates a SubtitleExtractSpec.
func (s SubtitleExtractSpec) Validate() error {
	if err := validateInputSource(s.Input); err != nil {
		return err
	}
	if err := validateInputFormat(s.InputFormat); err != nil {
		return err
	}
	if len(s.Tracks) == 0 && len(s.Attachments) == 0 && strings.TrimSpace(s.DumpAttachmentsDir) == "" {
		return invalidSpec("at least one subtitle track or attachment target is required")
	}
	if err := validateOptionalPath(s.DumpAttachmentsDir, "dump attachments dir"); err != nil {
		return err
	}
	for i, tr := range s.Tracks {
		if tr.StreamIndex < 0 || tr.StreamIndex > maxStreamIndex {
			return invalidSpec("track %d stream index", i)
		}
		codec := strings.ToLower(strings.TrimSpace(tr.Codec))
		if codec == "" {
			codec = "copy"
		}
		if _, ok := allowedSubtitleExtractCodecs[codec]; !ok {
			return invalidSpec("track %d unsupported subtitle codec %q", i, tr.Codec)
		}
		if err := validateRequiredOutputPath(tr.OutputPath, fmt.Sprintf("track %d output path", i)); err != nil {
			return err
		}
	}
	for i, att := range s.Attachments {
		if att.StreamIndex < 0 || att.StreamIndex > maxStreamIndex {
			return invalidSpec("attachment %d stream index", i)
		}
		if err := validateRequiredOutputPath(att.OutputPath, fmt.Sprintf("attachment %d output path", i)); err != nil {
			return err
		}
	}
	if err := validateThreads(s.Threads); err != nil {
		return err
	}
	return nil
}

func invalidSpec(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSpec, fmt.Sprintf(format, args...))
}

func validateInputSource(input string) error {
	if input == "" {
		return invalidSpec("empty input")
	}
	if strings.HasPrefix(input, "-") {
		return invalidSpec("input must not start with '-'")
	}
	if strings.ContainsAny(input, "\x00\r\n") {
		return invalidSpec("input contains control characters")
	}
	return nil
}

func validateRequiredOutputPath(path, label string) error {
	if path == "" {
		return invalidSpec("empty %s", label)
	}
	if strings.HasPrefix(path, "-") {
		return invalidSpec("%s must not start with '-'", label)
	}
	if strings.ContainsAny(path, "\x00\r\n") {
		return invalidSpec("%s contains control characters", label)
	}
	return nil
}

func normalizeInlineBurnSubtitleExt(ext string) (string, bool) {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(ext), ".")) {
	case "srt", "subrip":
		return ".srt", true
	case "vtt", "webvtt":
		return ".vtt", true
	case "ass":
		return ".ass", true
	case "ssa":
		return ".ssa", true
	default:
		return "", false
	}
}

func validateOptionalPath(path, label string) error {
	if path == "" {
		return nil
	}
	if strings.ContainsAny(path, "\x00\r\n") {
		return invalidSpec("%s contains control characters", label)
	}
	return nil
}

func validateInputFormat(format string) error {
	if format == "" {
		return nil
	}
	if _, ok := allowedInputFormats[strings.ToLower(strings.TrimSpace(format))]; !ok {
		return invalidSpec("unsupported input format %q", format)
	}
	return nil
}

func validateTiming(startMS, preRollMS, durationMS int64) error {
	if startMS < 0 || startMS > maxDurationMS {
		return invalidSpec("start_ms out of range")
	}
	if preRollMS < 0 || preRollMS > maxDurationMS {
		return invalidSpec("pre_roll_ms out of range")
	}
	if durationMS < 0 || durationMS > maxDurationMS {
		return invalidSpec("duration_ms out of range")
	}
	return nil
}

func validateThreads(threads int) error {
	if threads < 0 || threads > maxThreads {
		return invalidSpec("threads out of range")
	}
	return nil
}

func validateVideoTarget(vcodec string, width, height int, bitrateBPS int64, bitDepth int) error {
	if width < 0 || width > maxVideoDimension || height < 0 || height > maxVideoDimension {
		return invalidSpec("target dimensions out of range")
	}
	if (width == 0) != (height == 0) {
		return invalidSpec("target width and height must both be set or both zero")
	}
	if width%2 != 0 || height%2 != 0 {
		return invalidSpec("target dimensions must be even")
	}
	if bitrateBPS < 0 || (bitrateBPS > 0 && (bitrateBPS < minVideoBitrateBPS || bitrateBPS > maxVideoBitrateBPS)) {
		return invalidSpec("video bitrate out of range")
	}
	if bitDepth != 0 && bitDepth != 8 && bitDepth != 10 {
		return invalidSpec("target bit depth must be 8 or 10")
	}
	if vcodec == "h264" && bitDepth == 10 {
		return invalidSpec("h264 target bit depth must be 8")
	}
	return nil
}

func validateSourceVideo(bitDepth int, chroma, hdr string) error {
	if bitDepth != 0 && bitDepth != 8 && bitDepth != 10 && bitDepth != 12 {
		return invalidSpec("source bit depth must be 8, 10, or 12")
	}
	switch normalizeChroma(chroma) {
	case "", Chroma420, Chroma422, Chroma444:
	default:
		return invalidSpec("unsupported source chroma %q", chroma)
	}
	switch normalizeHDR(hdr) {
	case HDRNone, HDR10, HDRHLG, HDRDolbyVision:
	default:
		return invalidSpec("unsupported source HDR mode %q", hdr)
	}
	return nil
}

func validateAudioParams(codec string, channels int, bitrateBPS int64, sampleRate int) error {
	if channels < 0 || channels > maxAudioChannels {
		return invalidSpec("audio channels out of range")
	}
	if bitrateBPS < 0 || (bitrateBPS > 0 && (bitrateBPS < minAudioBitrateBPS || bitrateBPS > maxAudioBitrateBPS)) {
		return invalidSpec("audio bitrate out of range")
	}
	if sampleRate != 0 {
		if _, ok := allowedAudioSampleRates[sampleRate]; !ok {
			return invalidSpec("unsupported audio sample rate %d", sampleRate)
		}
		if codec == "opus" && sampleRate != 48000 && sampleRate != 24000 && sampleRate != 16000 && sampleRate != 12000 && sampleRate != 8000 {
			return invalidSpec("opus requires 8/12/16/24/48 kHz sample rate")
		}
	}
	return nil
}

func validateHardwareMatrix(m HardwareMatrix) error {
	switch normalizeBackend(m.Backend) {
	case BackendSoftware, BackendVAAPI, BackendNVENC, BackendCUDA, BackendQSV, BackendVulkan:
	default:
		return invalidSpec("unsupported hardware backend %q", m.Backend)
	}
	if strings.ContainsAny(m.DevicePath, "\x00\r\n") {
		return invalidSpec("hardware device path contains control characters")
	}
	return nil
}
