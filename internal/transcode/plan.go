// Package transcode runs bounded Linux media conversions for authorized local
// sources. Authentication and source validation belong to the API/catalog layer.
package transcode

import "time"

// Hardware selects decoding and encoding independently. Empty selections use
// software. Supported combinations and device identifiers are validated before
// executing FFmpeg; hardware availability is never inferred from this setting.
type Hardware struct {
	Decode string `json:"Decode,omitempty"`
	Encode string `json:"Encode,omitempty"`
	Device string `json:"Device,omitempty"`
}

// Plan is immutable for a job. Stream indexes refer to the opened original file;
// -1 disables a stream. DurationTicks is the full source duration, and StartTicks
// selects the source-time origin of this output. No token, input path, arbitrary
// FFmpeg argument, or client-provided filter expression belongs in a plan.
type Plan struct {
	// Version zero means that historical execution settings were not recorded.
	// The zero value is omitted on reserialization; it is not a claimed default.
	ExecutionVersion int              `json:"ExecutionVersion,omitempty"`
	Execution        ExecutionOptions `json:"Execution,omitzero"`
	// Empty mode preserves HLS output. Progressive mode produces one append-only
	// audio stream or fragmented MP4 video, subject to the closed runner matrix.
	OutputMode       string       `json:"OutputMode,omitempty"`
	SourceMode       string       `json:"SourceMode,omitempty"`
	HLS              HLSPlan      `json:"HLS,omitempty"`
	VideoFilters     VideoFilters `json:"VideoFilters,omitempty"`
	Subtitle         SubtitlePlan `json:"Subtitle,omitempty"`
	Container        string       `json:"Container"`
	VideoCodec       string       `json:"VideoCodec,omitempty"`
	VideoCopyCodec   string       `json:"VideoCopyCodec,omitempty"`
	VideoProfile     string       `json:"VideoProfile,omitempty"`
	VideoBitDepth    int          `json:"VideoBitDepth,omitempty"`
	AudioCodec       string       `json:"AudioCodec,omitempty"`
	AudioCopyCodec   string       `json:"AudioCopyCodec,omitempty"`
	VideoStreamIndex int          `json:"VideoStreamIndex"`
	AudioStreamIndex int          `json:"AudioStreamIndex"`
	StartTicks       int64        `json:"StartTicks"`
	DurationTicks    int64        `json:"DurationTicks"`
	// Progressive video may retain the normalized source presentation clock so
	// standard clients can interpret an explicitly aligned random-access start.
	CopyTimestamps bool `json:"CopyTimestamps,omitempty"`
	// Progressive video and nonseekable streams use the probed container clock
	// even when a track is disabled. Streaming media, bitmap, and text outputs
	// share this origin. The explicit known bit distinguishes an actual zero
	// origin from a missing timestamp; neither field comes from client arguments.
	SourceFormatStartKnown bool  `json:"SourceFormatStartKnown,omitempty"`
	SourceFormatStartTicks int64 `json:"SourceFormatStartTicks,omitempty"`
	// This bounded private candidate is comparable preparation data, never a
	// completed restart proof. Run must revalidate it against its borrowed source
	// and actual FFmpeg executable before changing the linear decode path.
	VideoSeekCandidate     string  `json:"VideoSeekCandidate,omitempty"`
	VideoCopySeekCandidate string  `json:"VideoCopySeekCandidate,omitempty"`
	Width                  int     `json:"Width,omitempty"`
	Height                 int     `json:"Height,omitempty"`
	FrameRate              float64 `json:"FrameRate,omitempty"`
	VideoBitrate           int64   `json:"VideoBitrate,omitempty"`
	AudioBitrate           int64   `json:"AudioBitrate,omitempty"`
	AudioChannels          int     `json:"AudioChannels,omitempty"`
	// This source fact is retained only by a versioned surround-to-stereo
	// encoding that applies the captured downmix gain. Historical plans omit it.
	SourceAudioChannels    int   `json:"SourceAudioChannels,omitempty"`
	AudioSampleRate        int   `json:"AudioSampleRate,omitempty"`
	AudioBitDepth          int   `json:"AudioBitDepth,omitempty"`
	AudioSourceSampleRate  int   `json:"AudioSourceSampleRate,omitempty"`
	AudioSourceSampleCount int64 `json:"AudioSourceSampleCount,omitempty"`
	// Sample seeking decodes from the beginning and trims in the input sample
	// domain. It is used when the source demuxer cannot establish a precise seek.
	AudioSampleSeek bool `json:"AudioSampleSeek,omitempty"`
	SegmentSeconds  int  `json:"SegmentSeconds"`
	// VOD mode uses explicit source-time cut points and globally stable output
	// numbers. Empty mode retains the measured EVENT output used by the engine.
	SegmentMode         string   `json:"SegmentMode,omitempty"`
	SegmentStartNumber  int      `json:"SegmentStartNumber,omitempty"`
	EndTicks            int64    `json:"EndTicks,omitempty"`
	SegmentTimes        string   `json:"SegmentTimes,omitempty"`
	ReferenceStartTicks int64    `json:"ReferenceStartTicks,omitempty"`
	Hardware            Hardware `json:"Hardware"`
}

// Scope fixes every ownership dimension for a conversion. Identifiers are
// correlation metadata supplied only after the caller has been authenticated.
type Scope struct {
	ApplicationKey      bool   `json:"ApplicationKey,omitempty"`
	ApplicationClientID string `json:"ApplicationClientId,omitempty"`
	UserID              string `json:"UserId"`
	AuthSessionID       string `json:"AuthSessionId"`
	DeviceID            string `json:"DeviceId"`
	PlaySessionID       string `json:"PlaySessionId"`
	ItemID              string `json:"ItemId"`
	SourceID            string `json:"SourceId"`
}

type Spec struct {
	Scope       Scope  `json:"Scope"`
	SourceStamp string `json:"SourceStamp"`
	Plan        Plan   `json:"Plan"`
}

// Record is the durable, non-secret status projection. ErrorCode is a bounded
// server-owned classification; raw FFmpeg stderr is not a client-facing error.
type Record struct {
	ID           string
	Spec         Spec
	State        string
	OutputBytes  int64
	ErrorCode    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
	LastAccessAt time.Time
	// ProductionSealed is a transient admission fence, independent of retained
	// artifact readability and the durable terminal status.
	ProductionSealed bool `json:"ProductionSealed,omitempty"`
}

// Progress carries FFmpeg output timing only. It cannot change authoritative
// playback position, watched state, or the requesting user's permissions.
type Progress struct {
	// HLSClock is the first reference packet immediately before container
	// timestamp adjustment. It is private timing evidence, never playback state.
	HLSClock    *HLSMuxClock
	OutputTicks int64
	Bytes       int64
	Ended       bool
	// Ready signals that the progressive writer has verified initial media
	// payload beyond its container headers. It is not a playback-state report.
	Ready bool
}

type RunResult struct {
	ExitCode        int
	StderrTail      string
	ProgressFailure *ProgressFailure
	// ProductionSealSafe proves that cancellation did not hide source mutation,
	// observer failure, incomplete retirement or unsafe private publication.
	ProductionSealSafe bool
	// WindowInputEvidence exists only after all input observers drained and
	// successful process retirement revalidated the unchanged source descriptor.
	WindowInputEvidence *[MaxHLSRenditions]GeneratedInputEvidence
}

// AudioCopyCodecSupported reports whether codec is an accepted explicit
// stream-copied audio codec identifier on Plan.AudioCopyCodec.
func AudioCopyCodecSupported(codec string) bool {
	switch codec {
	case "aac", "mp3", "opus", "ac3", "eac3", "flac":
		return true
	default:
		return false
	}
}

// AudioOutputCodec returns the actual coded audio in the output. Historical
// copy plans predate the explicit source codec and return an empty string
// when AudioCopyCodec is omitted.
func AudioOutputCodec(p Plan) string {
	if p.AudioCodec != "copy" {
		return p.AudioCodec
	}
	return p.AudioCopyCodec
}

// IsRemuxPlan reports whether a conversion plan copies every active media
// stream without re-encoding video or audio.
func IsRemuxPlan(plan Plan) bool {
	videoEncoded := plan.VideoStreamIndex >= 0 && plan.VideoCodec != "" && plan.VideoCodec != "copy"
	audioEncoded := plan.AudioStreamIndex >= 0 && plan.AudioCodec != "" && plan.AudioCodec != "copy"
	return !videoEncoded && !audioEncoded
}
