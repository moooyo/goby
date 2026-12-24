package playback

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrNoCompatibleEncoder is returned when the intersection of client output
// capabilities and available server encoders is empty.
var ErrNoCompatibleEncoder = errors.New("playback: no compatible encoder")

// DefaultGridDurationMS is the default deterministic transcode segment grid duration.
const DefaultGridDurationMS int64 = 4000

// DeliveryTier classifies playback execution into the four RFC v1.2 tiers.
type DeliveryTier string

const (
	TierDirectPlay      DeliveryTier = "direct_play"
	TierCMAFRemux       DeliveryTier = "cmaf_remux"
	TierDemuxedHybrid   DeliveryTier = "demuxed_hybrid"
	TierWindowTranscode DeliveryTier = "window_transcode"
)

// TrackAction describes the execution action chosen for an individual media track.
type TrackAction string

const (
	TrackActionNone      TrackAction = "none"
	TrackActionDirect    TrackAction = "direct"
	TrackActionCopy      TrackAction = "copy"
	TrackActionWasm      TrackAction = "wasm"
	TrackActionTranscode TrackAction = "transcode"
)

// SubtitleDelivery describes how a selected subtitle track is delivered.
type SubtitleDelivery string

const (
	SubtitleNone     SubtitleDelivery = "none"
	SubtitleExternal SubtitleDelivery = "external"
	SubtitleBurnIn   SubtitleDelivery = "burn_in"
)

// ContainerProfile describes one valid container + video codec + audio codec
// combination supported for Direct Play without Cartesian-product false positives.
type ContainerProfile struct {
	Containers  []string
	VideoCodecs []string
	AudioCodecs []string
}

// CodecConstraint describes per-codec capability limits overriding the global
// flat capability fields when present for a normalized codec name.
type CodecConstraint struct {
	MaxWidth         int
	MaxHeight        int
	MaxBitDepth      int
	MaxAudioChannels int
	SupportsHDR      bool
	SupportsDV       bool
}

// ClientCapability is the protocol-neutral playback negotiation input;
// protocol adapters translate wire profiles into ClientCapability at the edge.
type ClientCapability struct {
	Containers              []string `json:"containers,omitempty"`               // e.g. "mp4", "mkv", "webm", "cmaf"
	VideoCodecs             []string `json:"video_codecs,omitempty"`             // e.g. "h264", "hevc", "av1"
	AudioCodecs             []string `json:"audio_codecs,omitempty"`             // e.g. "aac", "opus", "ac3", "eac3", "flac"
	ClientWasmAudioCodecs   []string `json:"client_wasm_audio_codecs,omitempty"` // e.g. "truehd", "mlp", "dts", "ac3", "eac3" decoded client-side via WASM->FLAC CMAF
	MaxWidth                int      `json:"max_width,omitempty"`
	MaxHeight               int      `json:"max_height,omitempty"`
	MaxBitrateBPS           int64    `json:"max_bitrate_bps,omitempty"`
	MaxAudioChannels        int      `json:"max_audio_channels,omitempty"`
	SupportsHDR             bool     `json:"supports_hdr,omitempty"`
	SupportsDV              bool     `json:"supports_dv,omitempty"`
	Supports10Bit           bool     `json:"supports_10bit,omitempty"`
	ClientASS               bool     `json:"client_ass,omitempty"`    // e.g. JASSUB WASM or native ASS renderer
	ClientPGS               bool     `json:"client_pgs,omitempty"`    // client-side bitmap PGS decoder
	ClientVobSub            bool     `json:"client_vobsub,omitempty"` // client-side bitmap DVD VobSub decoder
	ClientVTT               bool     `json:"client_vtt,omitempty"`    // standard WebVTT / SRT external text subtitles
	PreferCMAFHLS           bool     `json:"prefer_cmaf_hls,omitempty"`
	SupportsDirectRanges    bool     `json:"supports_direct_ranges,omitempty"`
	PreferParallelBuffering bool     `json:"prefer_parallel_buffering,omitempty"`
	// RequireAudioSelection forbids Direct Play on multi-audio assets (including
	// zero-transcode fallback) when the receiver cannot reliably select among
	// embedded audio tracks in native file playback (e.g. Chrome without audioTracks).
	RequireAudioSelection bool `json:"require_audio_selection,omitempty"`

	DirectPlayProfiles []ContainerProfile         `json:"-"`
	VideoConstraints   map[string]CodecConstraint `json:"-"` // keyed by normalized codec name, e.g. "h264", "hevc", "av1"
	AudioConstraints   map[string]CodecConstraint `json:"-"` // keyed by normalized codec name, e.g. "aac", "eac3", "opus"

	// TranscodeVideoCodecs and TranscodeAudioCodecs declare receiver output codec
	// support for CMAF/HLS remux, hybrid, and transcode delivery independently of
	// DirectPlayProfiles / direct container playback. When non-empty, output
	// planning intersects against these lists instead of direct VideoCodecs/AudioCodecs.
	TranscodeVideoCodecs      []string `json:"-"`
	TranscodeAudioCodecs      []string `json:"-"`
	TranscodeMaxAudioChannels int      `json:"-"`

	// Optional explicit transport-method permissions (nil means allowed).
	AllowDirectPlay   *bool `json:"-"`
	AllowDirectStream *bool `json:"-"`
}

// AssetDescriptor is the protocol-neutral technical input describing a playable asset.
type AssetDescriptor struct {
	AssetID       int64
	MediaRevision int32
	Container     string
	DurationMS    int64
	BitrateBPS    int64
	Video         *VideoStream
	AudioStreams  []AudioStream
	Subtitles     []SubtitleStream
}

// VideoStream describes the primary video track.
type VideoStream struct {
	Index        int
	Codec        string
	Profile      string
	BitDepth     int
	Chroma       string
	Width        int
	Height       int
	HDR          bool
	HDR10Plus    bool
	DolbyVision  bool
	DVProfile    int
	DVBLCompatID int
	Interlaced   bool
	BitrateBPS   int64
}

// AudioStream describes one candidate audio track.
type AudioStream struct {
	Index      int
	Codec      string
	Channels   int
	SampleRate int
	Language   string
	Title      string
	IsDefault  bool
	BitrateBPS int64
}

// SubtitleStream describes one candidate subtitle track.
type SubtitleStream struct {
	Index      int
	Codec      string // srt, ass, ssa, vtt, pgs, dvdsub
	Language   string
	Title      string
	IsDefault  bool
	IsForced   bool
	IsExternal bool
}

// PlanRequest specifies user preferences and constraints for planning playback.
type PlanRequest struct {
	Asset                AssetDescriptor
	Client               ClientCapability
	PreferredAudioIdx    *int
	PreferredSubIdx      *int
	PreferredAudioLang   string
	PreferredSubLang     string
	PreferredSubDisabled bool
	UserMaxBitrateBPS    int64
	AllowTranscode       bool
	// ServerVideoCodecs optionally restricts Tier 3 target video codecs to encoders
	// available on the transcode host (e.g. ["av1"] on free-codec Linux builds).
	// When empty, all standard target codecs ("hevc", "h264", "av1") are allowed.
	ServerVideoCodecs []string
	// GridDurationMS configures the deterministic CMAF transcode grid size in
	// milliseconds. Defaults to DefaultGridDurationMS (2000) when <= 0.
	GridDurationMS int64
	// ForceTranscode skips Tier 0/1/2 (Direct Play, Pure-Go Remux, and Demuxed
	// Hybrid) and plans directly onto Tier 3 deterministic-grid transcode. Used
	// when a client encounters an unindexable container (e.g., cue-less MKV
	// returning HTTP 422 on Tier 1/2 init). Still honors AllowTranscode policy.
	ForceTranscode bool
	// HasSubWindow indicates the asset is being delivered as a logical sub-window
	// [startMS, endMS) of a larger physical file. Disables mixing rebased Tier 3
	// video transcode with unrebased Tier 1 audio copy until timeline rebasing is
	// proven aligned.
	HasSubWindow bool
	// RequireSubtitle forbids silently dropping a selected subtitle track when
	// client rendering is unavailable and burn-in is disallowed by policy.
	RequireSubtitle bool
}

// RenditionRung is one discrete canonical tier on the standard ladder so
// arbitrary client bitrates snap downward into a small number of shareable
// SegmentStore buckets.
type RenditionRung struct {
	Name       string
	Width      int
	Height     int
	BitrateBPS int64
}

// StandardLadder defines the canonical rendition ladder for cross-user segment sharing.
var StandardLadder = []RenditionRung{
	{Name: "2160p-20m", Width: 3840, Height: 2160, BitrateBPS: 20_000_000},
	{Name: "1080p-8m", Width: 1920, Height: 1080, BitrateBPS: 8_000_000},
	{Name: "1080p-4m", Width: 1920, Height: 1080, BitrateBPS: 4_000_000},
	{Name: "720p-3m", Width: 1280, Height: 720, BitrateBPS: 3_000_000},
	{Name: "480p-1500k", Width: 854, Height: 480, BitrateBPS: 1_500_000},
}

// SnapToLadder snaps an arbitrary requested (maxWidth, maxHeight, maxBitrateBPS)
// and source dimensions downward onto the highest canonical rung that fits.
//
// Client ceilings (maxWidth, maxHeight, maxBitrateBPS) are enforced strictly.
// Against source dimensions, a rung is only treated as upscaling (skipped) when
// BOTH width and height exceed the source so widescreen/ultrawide movies such as
// 1920x800 or 3840x1600 remain on their native resolution tier.
func SnapToLadder(srcWidth, srcHeight, maxWidth, maxHeight int, maxBitrateBPS int64) RenditionRung {
	for _, rung := range StandardLadder {
		if (maxWidth > 0 && rung.Width > maxWidth) ||
			(maxHeight > 0 && rung.Height > maxHeight) ||
			(maxBitrateBPS > 0 && rung.BitrateBPS > maxBitrateBPS) {
			continue
		}
		if srcWidth > 0 && srcHeight > 0 && rung.Width > srcWidth && rung.Height > srcHeight {
			continue
		}
		if srcWidth > 0 && srcHeight <= 0 && rung.Width > srcWidth {
			continue
		}
		if srcHeight > 0 && srcWidth <= 0 && rung.Height > srcHeight {
			continue
		}
		return rung
	}
	lowest := StandardLadder[len(StandardLadder)-1]
	if maxBitrateBPS > 0 && maxBitrateBPS < lowest.BitrateBPS {
		const minCapBPS int64 = 64_000
		lowest.BitrateBPS = max(maxBitrateBPS, minCapBPS)
	}
	if maxWidth > 0 && lowest.Width > maxWidth {
		lowest.Width = roundEvenDown(maxWidth)
	}
	if maxHeight > 0 && lowest.Height > maxHeight {
		lowest.Height = roundEvenDown(maxHeight)
	}
	return lowest
}

// FitDimensions computes aspect-ratio-preserving, even-aligned target dimensions
// fitting (srcW, srcH) inside (maxW, maxH) without upscaling beyond the source.
func FitDimensions(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return roundEvenDown(maxW), roundEvenDown(maxH)
	}
	if maxW <= 0 && maxH <= 0 {
		return roundEvenDown(srcW), roundEvenDown(srcH)
	}

	if maxW > 0 && maxH > 0 {
		if srcW <= maxW && srcH <= maxH {
			return roundEvenDown(srcW), roundEvenDown(srcH)
		}
		boundW := roundEvenDown(maxW)
		boundH := roundEvenDown(maxH)
		if int64(srcW)*int64(boundH) >= int64(boundW)*int64(srcH) {
			outW := boundW
			outH := roundEvenRatio(int64(outW)*int64(srcH), int64(srcW))
			if outH > boundH {
				outH = boundH
			}
			return outW, outH
		}
		outH := boundH
		outW := roundEvenRatio(int64(outH)*int64(srcW), int64(srcH))
		if outW > boundW {
			outW = boundW
		}
		return outW, outH
	}

	if maxW > 0 {
		if srcW <= maxW {
			return roundEvenDown(srcW), roundEvenDown(srcH)
		}
		outW := roundEvenDown(maxW)
		outH := roundEvenRatio(int64(outW)*int64(srcH), int64(srcW))
		return outW, outH
	}

	if srcH <= maxH {
		return roundEvenDown(srcW), roundEvenDown(srcH)
	}
	outH := roundEvenDown(maxH)
	outW := roundEvenRatio(int64(outH)*int64(srcW), int64(srcH))
	return outW, outH
}

func roundEvenDown(v int) int {
	if v <= 0 {
		return 0
	}
	if v < 2 {
		return 2
	}
	return v &^ 1
}

func roundEvenRatio(num, den int64) int {
	if num <= 0 || den <= 0 {
		return 2
	}
	units := (num + den) / (2 * den)
	res := int(units * 2)
	if res < 2 {
		return 2
	}
	return res
}

// MediaPlan is the deterministic playback decision produced by Plan.
type MediaPlan struct {
	Tier             DeliveryTier
	VideoAction      TrackAction
	AudioAction      TrackAction
	ProfileHash      string
	AudioProfileHash string
	GridDurationMS   int64
	SelectedAudioIdx int
	SelectedSubIdx   int
	SubtitleDelivery SubtitleDelivery
	TargetVideoCodec string
	TargetAudioCodec string
	TargetWidth      int
	TargetHeight     int
	TargetBitrateBPS int64
	TargetChannels   int
	TargetBitDepth   int
	ToneMapSDR       bool
	ClientWasmAudio  bool // true when Tier 1 CMAF remux delivers raw audio packets (.gbra) for client WASM->FLAC decode
	HasSubWindow     bool
	ForceTranscode   bool
	NoAudioCopy      bool // Tier 3 cannot copy companion audio when DirectStream is disabled.
	TranscodeReason  string
}

// Plan evaluates a protocol-neutral playback request across Tier 0 -> Tier 1 ->
// Tier 2 (Demuxed Hybrid) -> Tier 3 (Windowed Deterministic Transcode).
func Plan(req PlanRequest) (MediaPlan, error) {
	asset := req.Asset
	client := req.Client
	gridMS := req.GridDurationMS
	if gridMS <= 0 {
		gridMS = DefaultGridDurationMS
	}
	plan := MediaPlan{
		VideoAction:      TrackActionNone,
		AudioAction:      TrackActionNone,
		SelectedAudioIdx: -1,
		SelectedSubIdx:   -1,
		SubtitleDelivery: SubtitleNone,
		GridDurationMS:   gridMS,
		HasSubWindow:     req.HasSubWindow,
		ForceTranscode:   req.ForceTranscode,
	}

	effectiveBitrate := minPositive(client.MaxBitrateBPS, req.UserMaxBitrateBPS)

	// 1. Select audio and subtitle tracks.
	audio := pickAudioWithLang(asset.AudioStreams, req.PreferredAudioIdx, req.PreferredAudioLang)
	if audio != nil {
		plan.SelectedAudioIdx = audio.Index
	}
	sub := pickSubtitleWithLang(asset.Subtitles, req.PreferredSubIdx, req.PreferredSubLang, req.PreferredSubDisabled)
	if sub != nil {
		plan.SelectedSubIdx = sub.Index
		plan.SubtitleDelivery = negotiateSubtitle(*sub, client)
	}

	video := asset.Video
	needBurnSub := plan.SubtitleDelivery == SubtitleBurnIn
	canDirectPlay := canDirectPlayForRequest(req, asset, client)
	canDirectStream := allowDirectStream(client)

	directVideoOK := isDirectVideoCompatible(video, client, effectiveBitrate, asset.BitrateBPS) && !needBurnSub
	directAudioOK := isDirectAudioCompatible(audio, client)
	containerOK := directPlayContainerComboOK(asset, video, audio, client)

	outputVideoOK := isOutputVideoCompatible(video, client, effectiveBitrate, asset.BitrateBPS) && !needBurnSub
	outputAudioOK := isOutputAudioCompatible(audio, client)
	cmafContainerOK := isCMAFIndexable(asset.Container) && isCMAFVideoCodec(video)

	// Tier 0: Direct Play (direct play allowed, container + video + audio compatible, no burn-in, not forcing CMAF).
	if !req.ForceTranscode && canDirectPlay && directVideoOK && directAudioOK && containerOK {
		plan.Tier = TierDirectPlay
		plan.ProfileHash = "direct"
		if video != nil {
			plan.VideoAction = TrackActionDirect
			plan.TargetVideoCodec = normalize(video.Codec)
			plan.TargetWidth = video.Width
			plan.TargetHeight = video.Height
			plan.TargetBitDepth = resolvedBitDepth(video.BitDepth)
		}
		if audio != nil {
			plan.AudioAction = TrackActionDirect
			plan.TargetAudioCodec = normalize(audio.Codec)
			plan.TargetChannels = audio.Channels
		}
		return plan, nil
	}

	// Tier 1: Pure-Go Zero-Transcode CMAF fMP4 Remux (requires direct stream allowed and output-compatible codecs).
	if !req.ForceTranscode && canDirectStream && outputVideoOK && cmafContainerOK &&
		((outputAudioOK && isCMAFAudioCodec(audio)) ||
			(audio != nil && !outputAudioOK && clientSupportsWasmAudioCodec(client, audio.Codec) && isRawAudioWasmCodec(audio))) {
		plan.Tier = TierCMAFRemux
		plan.ProfileHash = "cmaf-remux"
		if video != nil {
			plan.VideoAction = TrackActionCopy
			plan.TargetVideoCodec = normalize(video.Codec)
			plan.TargetWidth = video.Width
			plan.TargetHeight = video.Height
			plan.TargetBitDepth = resolvedBitDepth(video.BitDepth)
		}
		if audio != nil {
			if outputAudioOK && isCMAFAudioCodec(audio) {
				plan.AudioAction = TrackActionCopy
				plan.TargetAudioCodec = normalize(audio.Codec)
				plan.TargetChannels = audio.Channels
			} else {
				plan.AudioAction = TrackActionWasm
				plan.ClientWasmAudio = true
				plan.TargetAudioCodec = "flac"
				plan.TargetChannels = clampWasmAudioChannels(audio.Channels, client)
			}
		}
		return plan, nil
	}

	if !req.AllowTranscode {
		if !req.ForceTranscode {
			if fallback, ok := planZeroTranscodePassthrough(req, asset, client, gridMS); ok {
				return fallback, nil
			}
		}
		return MediaPlan{}, fmt.Errorf("playback: transcoding required but disallowed by user policy")
	}

	// Audio-only asset (e.g., FLAC/ALAC/DTS/AC-3 music track with no video stream):
	// plan an audio-only transcode without fabricating a video track.
	if video == nil && audio != nil {
		targetAudio, ok := pickTargetAudioCodec(client)
		if !ok {
			return MediaPlan{}, fmt.Errorf("%w: no compatible audio encoder for client output codecs", ErrNoCompatibleEncoder)
		}
		targetCh := audio.Channels
		if targetCh <= 0 {
			targetCh = 2
		}
		if maxCh := effectiveOutputMaxAudioChannels(client, targetAudio); maxCh > 0 && targetCh > maxCh {
			targetCh = maxCh
		}
		plan.Tier = TierWindowTranscode
		plan.VideoAction = TrackActionNone
		plan.AudioAction = TrackActionTranscode
		plan.TargetVideoCodec = ""
		plan.TargetWidth = 0
		plan.TargetHeight = 0
		plan.TargetBitDepth = 0
		plan.TargetBitrateBPS = 0
		plan.TargetAudioCodec = targetAudio
		plan.TargetChannels = targetCh
		if !outputAudioOK {
			plan.TranscodeReason = "audio_codec_incompatible"
		} else {
			plan.TranscodeReason = "container_transcode"
		}
		audioTok := EncodeAudioProfileToken(targetAudio, targetCh, plan.SelectedAudioIdx)
		plan.AudioProfileHash = audioTok
		plan.ProfileHash = audioTok
		return plan, nil
	}

	// Tier 2: Demuxed Hybrid — audio-only transcode fast path:
	// Video stays 100% Pure-Go CMAF copy (zero FFmpeg), only incompatible audio transcodes.
	if !req.ForceTranscode && canDirectStream && outputVideoOK && cmafContainerOK && audio != nil && !outputAudioOK {
		targetAudio, ok := pickTargetAudioCodec(client)
		if !ok {
			return MediaPlan{}, fmt.Errorf("%w: no compatible audio encoder for client output codecs", ErrNoCompatibleEncoder)
		}
		targetCh := audio.Channels
		if targetCh <= 0 {
			targetCh = 2
		}
		if maxCh := effectiveOutputMaxAudioChannels(client, targetAudio); maxCh > 0 && targetCh > maxCh {
			targetCh = maxCh
		}
		plan.Tier = TierDemuxedHybrid
		if video != nil {
			plan.VideoAction = TrackActionCopy
			plan.TargetVideoCodec = normalize(video.Codec)
			plan.TargetWidth = video.Width
			plan.TargetHeight = video.Height
			plan.TargetBitDepth = resolvedBitDepth(video.BitDepth)
		}
		plan.AudioAction = TrackActionTranscode
		plan.TargetAudioCodec = targetAudio
		plan.TargetChannels = targetCh
		plan.TranscodeReason = "audio_codec_incompatible"
		plan.AudioProfileHash = EncodeAudioProfileToken(targetAudio, targetCh, plan.SelectedAudioIdx)
		plan.ProfileHash = EncodeProfileToken(ProfileSpec{
			Label:            "hybrid",
			VideoCodec:       plan.TargetVideoCodec,
			AudioCodec:       targetAudio,
			TargetWidth:      plan.TargetWidth,
			TargetHeight:     plan.TargetHeight,
			VideoBitrateBPS:  0,
			AudioChannels:    targetCh,
			TargetBitDepth:   plan.TargetBitDepth,
			ToneMapSDR:       false,
			SelectedAudioIdx: plan.SelectedAudioIdx,
			BurnSubtitleIdx:  -1,
		})
		return plan, nil
	}

	// Tier 3: Windowed Deterministic-Grid CMAF Transcode with canonical ladder snapping.
	// Video and audio tracks are fully decoupled so users selecting different audio
	// languages share the exact same video ProfileHash and segcache entries.
	srcW, srcH := 1920, 1080
	if video != nil && video.Width > 0 && video.Height > 0 {
		srcW, srcH = video.Width, video.Height
	}
	targetVideo, ok := pickTargetVideoCodec(client, req.ServerVideoCodecs)
	if !ok {
		return MediaPlan{}, fmt.Errorf("%w: no common video codec between client output capabilities and server encoders", ErrNoCompatibleEncoder)
	}

	// Safe per-track copy for compatible audio when video transcodes:
	// only enabled when full-file timeline starts at 0 (!HasSubWindow), container
	// is CMAF-indexable and not forced to transcode (!ForceTranscode), and direct
	// stream remux is permitted.
	canCopyAudio := audio != nil &&
		!req.ForceTranscode &&
		!req.HasSubWindow &&
		canDirectStream &&
		isCMAFIndexable(asset.Container) &&
		outputAudioOK &&
		isCMAFAudioCodec(audio)

	var (
		targetAudio string
		targetCh    int
		audioHash   string
	)
	if audio != nil {
		if canCopyAudio {
			plan.AudioAction = TrackActionCopy
			targetAudio = normalize(audio.Codec)
			targetCh = audio.Channels
			if targetCh <= 0 {
				targetCh = 2
			}
			// Keep a valid fallback audio_profile token for HLS master playlists and
			// incompatible sibling tracks when a server audio encoder intersects.
			if encAudio, encOK := pickTargetAudioCodec(client); encOK {
				encCh := targetCh
				if maxCh := effectiveOutputMaxAudioChannels(client, encAudio); maxCh > 0 && encCh > maxCh {
					encCh = maxCh
				}
				audioHash = EncodeAudioProfileToken(encAudio, encCh, plan.SelectedAudioIdx)
			} else {
				audioHash = EncodeAudioProfileToken("copy", targetCh, plan.SelectedAudioIdx)
			}
		} else {
			encAudio, encOK := pickTargetAudioCodec(client)
			if !encOK {
				return MediaPlan{}, fmt.Errorf("%w: no compatible audio encoder for client output codecs", ErrNoCompatibleEncoder)
			}
			plan.AudioAction = TrackActionTranscode
			targetAudio = encAudio
			targetCh = audio.Channels
			if targetCh <= 0 {
				targetCh = 2
			}
			if maxCh := effectiveOutputMaxAudioChannels(client, targetAudio); maxCh > 0 && targetCh > maxCh {
				targetCh = maxCh
			}
			audioHash = EncodeAudioProfileToken(targetAudio, targetCh, plan.SelectedAudioIdx)
		}
	}

	targetMaxW, targetMaxH := effectiveMaxVideoDims(client, targetVideo)
	rung := SnapToLadder(srcW, srcH, targetMaxW, targetMaxH, effectiveBitrate)
	targetW, targetH := FitDimensions(srcW, srcH, rung.Width, rung.Height)

	targetBitDepth := 8
	if video != nil && video.BitDepth >= 10 && clientSupportsVideo10Bit(client, targetVideo) {
		targetBitDepth = 10
	}
	toneMapSDR := false
	if video != nil {
		if video.DolbyVision {
			canKeepHDR := clientSupportsVideoDV(client, targetVideo) ||
				(clientSupportsVideoHDR(client, targetVideo) && hasHDR10CompatibleBaseLayer(*video))
			toneMapSDR = !canKeepHDR || targetBitDepth < 10
		} else if video.HDR {
			toneMapSDR = !clientSupportsVideoHDR(client, targetVideo) || targetBitDepth < 10
		}
	}

	plan.Tier = TierWindowTranscode
	plan.NoAudioCopy = !canDirectStream
	if video != nil {
		plan.VideoAction = TrackActionTranscode
	}
	plan.TargetVideoCodec = targetVideo
	plan.TargetAudioCodec = targetAudio
	plan.TargetWidth = targetW
	plan.TargetHeight = targetH
	plan.TargetBitrateBPS = rung.BitrateBPS
	plan.TargetChannels = targetCh
	plan.TargetBitDepth = targetBitDepth
	plan.ToneMapSDR = toneMapSDR
	if needBurnSub {
		plan.TranscodeReason = "subtitle_burn_in"
	} else if !outputVideoOK {
		plan.TranscodeReason = "video_incompatible_or_bitrate"
	} else {
		plan.TranscodeReason = "container_transcode"
	}
	burnSubIdx := -1
	if needBurnSub {
		burnSubIdx = plan.SelectedSubIdx
	}
	plan.ProfileHash = EncodeVideoProfileToken(ProfileSpec{
		Label:           rung.Name,
		VideoCodec:      targetVideo,
		TargetWidth:     targetW,
		TargetHeight:    targetH,
		VideoBitrateBPS: rung.BitrateBPS,
		TargetBitDepth:  targetBitDepth,
		ToneMapSDR:      toneMapSDR,
		BurnSubtitleIdx: burnSubIdx,
	})
	plan.AudioProfileHash = audioHash
	return plan, nil
}

func pickAudio(streams []AudioStream, preferred *int) *AudioStream {
	return pickAudioWithLang(streams, preferred, "")
}

func pickAudioWithLang(streams []AudioStream, preferred *int, preferredLang string) *AudioStream {
	if len(streams) == 0 {
		return nil
	}
	if preferred != nil {
		for i := range streams {
			if streams[i].Index == *preferred {
				return &streams[i]
			}
		}
	}
	if wantLang := normalizeLanguage(preferredLang); wantLang != "" {
		var fallback *AudioStream
		for i := range streams {
			if normalizeLanguage(streams[i].Language) != wantLang {
				continue
			}
			if !isCommentaryTitle(streams[i].Title) {
				return &streams[i]
			}
			if fallback == nil {
				fallback = &streams[i]
			}
		}
		if fallback != nil {
			return fallback
		}
	}
	for i := range streams {
		if streams[i].IsDefault {
			return &streams[i]
		}
	}
	return &streams[0]
}

func pickSubtitle(streams []SubtitleStream, preferred *int) *SubtitleStream {
	return pickSubtitleWithLang(streams, preferred, "", false)
}

func pickSubtitleWithLang(streams []SubtitleStream, preferred *int, preferredLang string, disabled bool) *SubtitleStream {
	if len(streams) == 0 {
		return nil
	}
	if preferred != nil {
		if *preferred < 0 {
			return nil
		}
		for i := range streams {
			if streams[i].Index == *preferred {
				return &streams[i]
			}
		}
		return nil
	}
	if disabled {
		return nil
	}
	if raw := strings.ToLower(strings.TrimSpace(preferredLang)); raw == "" || raw == "off" || raw == "none" {
		return nil
	}
	wantLang := normalizeLanguage(preferredLang)
	if wantLang == "" {
		return nil
	}
	var forcedFallback *SubtitleStream
	for i := range streams {
		if normalizeLanguage(streams[i].Language) != wantLang {
			continue
		}
		if !streams[i].IsForced {
			return &streams[i]
		}
		if forcedFallback == nil {
			forcedFallback = &streams[i]
		}
	}
	return forcedFallback
}

// planZeroTranscodePassthrough performs a best-effort Tier 0 / Tier 1 plan when
// AllowTranscode is false and strict compatibility checks did not pass. It never
// enables server-side transcoding or subtitle burn-in and still strictly enforces
// codec, bit-depth, chroma/profile, interlaced, DV Profile 5, and explicit
// operator UserMaxBitrateBPS boundaries, while relaxing soft client hints:
//   - Drops SubtitleBurnIn (falls back to SubtitleNone) instead of failing playback.
//   - Allows 10-bit HDR10 and HDR10-compatible-base-layer DV (P8.1/P7) on SDR
//     displays when the client supports 10-bit decoding for the video codec.
//   - Ignores soft client.MaxWidth / client.MaxHeight / client.MaxBitrateBPS hints.
//   - Allows client-decodable multi-channel audio (e.g. 5.1 AAC/Opus downmixed by browser).
//   - When PreferredAudioIdx is nil, automatically selects a client-compatible
//     audio track (e.g. Track 2 AAC/AC-3 when default Track 1 is TrueHD/DTS).
func planZeroTranscodePassthrough(
	req PlanRequest,
	asset AssetDescriptor,
	client ClientCapability,
	gridMS int64,
) (MediaPlan, bool) {
	video := asset.Video

	plan := MediaPlan{
		VideoAction:      TrackActionNone,
		AudioAction:      TrackActionNone,
		SelectedAudioIdx: -1,
		SelectedSubIdx:   -1,
		SubtitleDelivery: SubtitleNone,
		GridDurationMS:   gridMS,
		HasSubWindow:     req.HasSubWindow,
		ForceTranscode:   req.ForceTranscode,
	}

	// Keep external client-rendered subtitles; drop burn-in rather than failing
	// unless the caller marked the subtitle as strictly required.
	if sub := pickSubtitleWithLang(asset.Subtitles, req.PreferredSubIdx, req.PreferredSubLang, req.PreferredSubDisabled); sub != nil {
		deliv := negotiateSubtitle(*sub, client)
		if deliv == SubtitleBurnIn {
			if req.RequireSubtitle {
				return MediaPlan{}, false
			}
		} else {
			plan.SelectedSubIdx = sub.Index
			plan.SubtitleDelivery = deliv
		}
	}

	fillVideoMeta := func(p *MediaPlan, action TrackAction) {
		if video != nil {
			p.VideoAction = action
			p.TargetVideoCodec = normalize(video.Codec)
			p.TargetWidth = video.Width
			p.TargetHeight = video.Height
			p.TargetBitDepth = resolvedBitDepth(video.BitDepth)
		}
	}
	fillAudioMeta := func(p *MediaPlan, audio *AudioStream, action TrackAction) {
		if audio != nil {
			p.AudioAction = action
			p.SelectedAudioIdx = audio.Index
			p.TargetAudioCodec = normalize(audio.Codec)
			p.TargetChannels = audio.Channels
		}
	}

	// Tier 0: Direct Play candidate.
	if canDirectPlayForRequest(req, asset, client) && isDirectVideoZeroTranscodePlayable(video, client, req.UserMaxBitrateBPS, asset.BitrateBPS) {
		audio, ok := pickZeroTranscodeAudio(asset.AudioStreams, req.PreferredAudioIdx, req.PreferredAudioLang, client, false, func(a *AudioStream) bool {
			return directPlayContainerComboOK(asset, video, a, client)
		})
		if ok && (len(asset.AudioStreams) > 0 || directPlayContainerComboOK(asset, video, nil, client)) {
			plan.Tier = TierDirectPlay
			plan.ProfileHash = "direct"
			fillVideoMeta(&plan, TrackActionDirect)
			fillAudioMeta(&plan, audio, TrackActionDirect)
			return plan, true
		}
	}

	// Tier 1: Pure-Go Zero-Transcode CMAF Remux.
	if allowDirectStream(client) && isCMAFIndexable(asset.Container) && isCMAFVideoCodec(video) && isOutputVideoZeroTranscodePlayable(video, client, req.UserMaxBitrateBPS, asset.BitrateBPS) {
		audio, ok := pickZeroTranscodeAudio(asset.AudioStreams, req.PreferredAudioIdx, req.PreferredAudioLang, client, true, func(a *AudioStream) bool {
			return isCMAFAudioCodec(a)
		})
		if ok {
			plan.Tier = TierCMAFRemux
			plan.ProfileHash = "cmaf-remux"
			fillVideoMeta(&plan, TrackActionCopy)
			fillAudioMeta(&plan, audio, TrackActionCopy)
			return plan, true
		}
		if wasmAudio, wasmOK := pickZeroTranscodeWasmAudio(asset.AudioStreams, req.PreferredAudioIdx, req.PreferredAudioLang, client); wasmOK {
			plan.Tier = TierCMAFRemux
			plan.ProfileHash = "cmaf-remux"
			plan.ClientWasmAudio = true
			fillVideoMeta(&plan, TrackActionCopy)
			if wasmAudio != nil {
				plan.AudioAction = TrackActionWasm
				plan.SelectedAudioIdx = wasmAudio.Index
				plan.TargetAudioCodec = "flac"
				plan.TargetChannels = clampWasmAudioChannels(wasmAudio.Channels, client)
			}
			return plan, true
		}
	}

	return MediaPlan{}, false
}

func isDirectVideoZeroTranscodePlayable(v *VideoStream, c ClientCapability, userMaxBitrate, totalBitrate int64) bool {
	return isVideoZeroTranscodePlayableWith(v, c, userMaxBitrate, totalBitrate, clientSupportsDirectVideoCodec)
}

func isOutputVideoZeroTranscodePlayable(v *VideoStream, c ClientCapability, userMaxBitrate, totalBitrate int64) bool {
	return isVideoZeroTranscodePlayableWith(v, c, userMaxBitrate, totalBitrate, clientSupportsOutputVideoCodec)
}

func isVideoZeroTranscodePlayableWith(
	v *VideoStream,
	c ClientCapability,
	userMaxBitrate, totalBitrate int64,
	supportsCodec func(ClientCapability, string) bool,
) bool {
	if v == nil {
		return true
	}
	if !supportsCodec(c, v.Codec) {
		return false
	}
	if v.Interlaced || hasUnsupportedChromaOrProfile(v) {
		return false
	}
	if v.BitDepth >= 10 && !clientSupportsVideo10Bit(c, v.Codec) {
		return false
	}
	// DV Profile 5 and legacy unknown DV require true DV support (cannot be mapped via HDR10 base layer).
	// HDR10 and DV Profile 8.1/7 with an HDR10 base layer can be decoded and tone-mapped by 10-bit clients.
	if v.DolbyVision && !clientSupportsVideoDV(c, v.Codec) && !hasHDR10CompatibleBaseLayer(*v) {
		return false
	}
	if userMaxBitrate > 0 {
		srcRate := v.BitrateBPS
		if srcRate <= 0 {
			srcRate = totalBitrate
		}
		if srcRate > userMaxBitrate {
			return false
		}
	}
	return true
}

func pickZeroTranscodeAudio(
	streams []AudioStream,
	preferred *int,
	preferredLang string,
	client ClientCapability,
	forOutput bool,
	deliveryOK func(*AudioStream) bool,
) (*AudioStream, bool) {
	if len(streams) == 0 {
		return nil, true
	}
	supportsCodec := clientSupportsDirectAudioCodec
	strictCompat := isDirectAudioCompatible
	if forOutput {
		supportsCodec = clientSupportsOutputAudioCodec
		strictCompat = isOutputAudioCompatible
	}
	if preferred != nil {
		a := pickAudio(streams, preferred)
		if a == nil || !supportsCodec(client, a.Codec) || !deliveryOK(a) {
			return nil, false
		}
		return a, true
	}

	wantLang := normalizeLanguage(preferredLang)
	betterAudio := func(cand, cur *AudioStream) bool {
		if cur == nil {
			return true
		}
		candLangMatch := wantLang != "" && normalizeLanguage(cand.Language) == wantLang
		curLangMatch := wantLang != "" && normalizeLanguage(cur.Language) == wantLang
		if candLangMatch != curLangMatch {
			return candLangMatch
		}
		return cand.IsDefault && !cur.IsDefault
	}

	// Pass 1: prefer a track that satisfies both codec and MaxAudioChannels (language/default first).
	var bestStrict *AudioStream
	// Pass 2: fallback to any codec-compatible track the client can downmix (language/default first).
	var bestRelaxed *AudioStream
	for i := range streams {
		a := &streams[i]
		if !supportsCodec(client, a.Codec) || !deliveryOK(a) {
			continue
		}
		if strictCompat(a, client) {
			if betterAudio(a, bestStrict) {
				bestStrict = a
			}
		} else if betterAudio(a, bestRelaxed) {
			bestRelaxed = a
		}
	}
	if bestStrict != nil {
		return bestStrict, true
	}
	if bestRelaxed != nil {
		return bestRelaxed, true
	}
	return nil, false
}

func clientSupportsWasmAudioCodec(c ClientCapability, codec string) bool {
	if len(c.ClientWasmAudioCodecs) == 0 {
		return false
	}
	return hasCodec(c.ClientWasmAudioCodecs, codec)
}

func isRawAudioWasmCodec(a *AudioStream) bool {
	if a == nil {
		return false
	}
	switch normalize(a.Codec) {
	case "truehd", "mlp", "dts", "dca", "ac3", "eac3":
		return true
	default:
		return false
	}
}

func clampWasmAudioChannels(srcCh int, c ClientCapability) int {
	ch := srcCh
	if ch <= 0 {
		ch = 2
	}
	if ch > 6 {
		ch = 6
	}
	if c.MaxAudioChannels > 0 && ch > c.MaxAudioChannels {
		ch = c.MaxAudioChannels
	}
	if ch != 6 {
		ch = 2
	}
	return ch
}

func pickZeroTranscodeWasmAudio(streams []AudioStream, preferred *int, preferredLang string, client ClientCapability) (*AudioStream, bool) {
	if len(streams) == 0 || len(client.ClientWasmAudioCodecs) == 0 {
		return nil, false
	}
	if preferred != nil {
		a := pickAudio(streams, preferred)
		if a != nil && clientSupportsWasmAudioCodec(client, a.Codec) && isRawAudioWasmCodec(a) {
			return a, true
		}
		return nil, false
	}
	wantLang := normalizeLanguage(preferredLang)
	var best *AudioStream
	for i := range streams {
		a := &streams[i]
		if !clientSupportsWasmAudioCodec(client, a.Codec) || !isRawAudioWasmCodec(a) {
			continue
		}
		if best == nil {
			best = a
			continue
		}
		aLang := wantLang != "" && normalizeLanguage(a.Language) == wantLang
		bLang := wantLang != "" && normalizeLanguage(best.Language) == wantLang
		if aLang != bLang {
			if aLang {
				best = a
			}
			continue
		}
		if a.IsDefault && !best.IsDefault {
			best = a
		}
	}
	if best != nil {
		return best, true
	}
	return nil, false
}

func negotiateSubtitle(sub SubtitleStream, client ClientCapability) SubtitleDelivery {
	c := normalize(sub.Codec)
	switch c {
	case "ass", "ssa":
		if client.ClientASS {
			return SubtitleExternal
		}
		return SubtitleBurnIn
	case "pgs", "hdmv_pgs_subtitle":
		if client.ClientPGS {
			return SubtitleExternal
		}
		return SubtitleBurnIn
	case "vobsub", "dvdsub", "dvd_subtitle":
		if client.ClientVobSub {
			return SubtitleExternal
		}
		return SubtitleBurnIn
	case "srt", "subrip", "vtt", "webvtt":
		if client.ClientVTT || client.ClientASS {
			return SubtitleExternal
		}
		return SubtitleBurnIn
	default:
		return SubtitleBurnIn
	}
}

func directPlayContainerComboOK(asset AssetDescriptor, video *VideoStream, audio *AudioStream, client ClientCapability) bool {
	if len(client.DirectPlayProfiles) == 0 {
		return hasCodec(client.Containers, asset.Container)
	}
	for _, prof := range client.DirectPlayProfiles {
		if !hasCodec(prof.Containers, asset.Container) {
			continue
		}
		if video != nil && !hasCodec(prof.VideoCodecs, video.Codec) {
			continue
		}
		if audio != nil && !hasCodec(prof.AudioCodecs, audio.Codec) {
			continue
		}
		return true
	}
	return false
}

func lookupConstraint(m map[string]CodecConstraint, codec string) (CodecConstraint, bool) {
	if len(m) == 0 {
		return CodecConstraint{}, false
	}
	norm := normalize(codec)
	if norm == "" {
		return CodecConstraint{}, false
	}
	if c, ok := m[norm]; ok {
		return c, true
	}
	for k, v := range m {
		if normalize(k) == norm {
			return v, true
		}
	}
	return CodecConstraint{}, false
}

func allowDirectPlay(c ClientCapability) bool {
	return c.AllowDirectPlay == nil || *c.AllowDirectPlay
}

func canDirectPlayForRequest(req PlanRequest, asset AssetDescriptor, client ClientCapability) bool {
	if req.HasSubWindow {
		return false
	}
	if client.RequireAudioSelection && len(asset.AudioStreams) > 1 {
		return false
	}
	return allowDirectPlay(client) && !client.PreferCMAFHLS
}

func allowDirectStream(c ClientCapability) bool {
	return c.AllowDirectStream == nil || *c.AllowDirectStream
}

func clientSupportsDirectVideoCodec(c ClientCapability, codec string) bool {
	if len(c.VideoCodecs) > 0 {
		return hasCodec(c.VideoCodecs, codec)
	}
	for _, prof := range c.DirectPlayProfiles {
		if hasCodec(prof.VideoCodecs, codec) {
			return true
		}
	}
	return false
}

func clientSupportsOutputVideoCodec(c ClientCapability, codec string) bool {
	if len(c.TranscodeVideoCodecs) > 0 {
		return hasCodec(c.TranscodeVideoCodecs, codec)
	}
	return clientSupportsDirectVideoCodec(c, codec)
}

func clientSupportsDirectAudioCodec(c ClientCapability, codec string) bool {
	if len(c.AudioCodecs) > 0 {
		return hasCodec(c.AudioCodecs, codec)
	}
	for _, prof := range c.DirectPlayProfiles {
		if hasCodec(prof.AudioCodecs, codec) {
			return true
		}
	}
	return false
}

func clientSupportsOutputAudioCodec(c ClientCapability, codec string) bool {
	if len(c.TranscodeAudioCodecs) > 0 {
		return hasCodec(c.TranscodeAudioCodecs, codec)
	}
	return clientSupportsDirectAudioCodec(c, codec)
}

func effectiveMaxVideoDims(c ClientCapability, codec string) (int, int) {
	maxW, maxH := c.MaxWidth, c.MaxHeight
	if vc, ok := lookupConstraint(c.VideoConstraints, codec); ok {
		if vc.MaxWidth > 0 {
			maxW = vc.MaxWidth
		}
		if vc.MaxHeight > 0 {
			maxH = vc.MaxHeight
		}
	}
	return maxW, maxH
}

func effectiveMaxAudioChannels(c ClientCapability, codec string) int {
	if ac, ok := lookupConstraint(c.AudioConstraints, codec); ok && ac.MaxAudioChannels > 0 {
		return ac.MaxAudioChannels
	}
	return c.MaxAudioChannels
}

func effectiveOutputMaxAudioChannels(c ClientCapability, codec string) int {
	maxCh := effectiveMaxAudioChannels(c, codec)
	if c.TranscodeMaxAudioChannels > 0 && (maxCh <= 0 || c.TranscodeMaxAudioChannels < maxCh) {
		maxCh = c.TranscodeMaxAudioChannels
	}
	return maxCh
}

func clientSupportsVideo10Bit(c ClientCapability, codec string) bool {
	if normalize(codec) == "h264" {
		return false
	}
	if vc, ok := lookupConstraint(c.VideoConstraints, codec); ok && vc.MaxBitDepth > 0 {
		return vc.MaxBitDepth >= 10
	}
	return c.Supports10Bit
}

func clientSupportsVideoHDR(c ClientCapability, codec string) bool {
	if vc, ok := lookupConstraint(c.VideoConstraints, codec); ok {
		return vc.SupportsHDR
	}
	return c.SupportsHDR
}

func clientSupportsVideoDV(c ClientCapability, codec string) bool {
	if vc, ok := lookupConstraint(c.VideoConstraints, codec); ok {
		return vc.SupportsDV
	}
	return c.SupportsDV
}

func resolvedBitDepth(bitDepth int) int {
	if bitDepth <= 0 {
		return 8
	}
	return bitDepth
}

// hasHDR10CompatibleBaseLayer reports whether a Dolby Vision stream carries an
// HDR10-compatible base layer playable on HDR10-only (non-DV) displays:
//   - Profile 8.1 (DVProfile == 8 with DVBLCompatID == 1, or unspecified 0)
//   - Profile 7 (UHD Blu-ray dual-layer, HDR10 base layer)
//   - Any non-Profile-5 Dolby Vision stream explicitly declaring DVBLCompatID == 1
//
// Legacy/unknown Dolby Vision streams (DolbyVision == true with DVProfile == 0
// and DVBLCompatID == 0) and Profile 5 (IPTPQc2) return false conservatively so
// they require DV support or SDR tone-mapping.
func hasHDR10CompatibleBaseLayer(v VideoStream) bool {
	if !v.DolbyVision || v.DVProfile == 5 {
		return false
	}
	return v.DVBLCompatID == 1 ||
		v.DVProfile == 7 ||
		(v.DVProfile == 8 && v.DVBLCompatID == 0)
}

func isDirectVideoCompatible(v *VideoStream, c ClientCapability, maxBitrate, totalBitrate int64) bool {
	return isVideoCompatibleWith(v, c, maxBitrate, totalBitrate, clientSupportsDirectVideoCodec)
}

func isOutputVideoCompatible(v *VideoStream, c ClientCapability, maxBitrate, totalBitrate int64) bool {
	return isVideoCompatibleWith(v, c, maxBitrate, totalBitrate, clientSupportsOutputVideoCodec)
}

func isVideoCompatibleWith(
	v *VideoStream,
	c ClientCapability,
	maxBitrate, totalBitrate int64,
	supportsCodec func(ClientCapability, string) bool,
) bool {
	if v == nil {
		return true
	}
	if !supportsCodec(c, v.Codec) {
		return false
	}
	if v.Interlaced {
		return false
	}
	if hasUnsupportedChromaOrProfile(v) {
		return false
	}

	if vc, ok := lookupConstraint(c.VideoConstraints, v.Codec); ok {
		if vc.MaxBitDepth > 0 {
			if resolvedBitDepth(v.BitDepth) > vc.MaxBitDepth {
				return false
			}
		} else if v.BitDepth >= 10 && !clientSupportsVideo10Bit(c, v.Codec) {
			return false
		}
		if v.DolbyVision && !vc.SupportsDV && !(vc.SupportsHDR && hasHDR10CompatibleBaseLayer(*v)) {
			return false
		}
		if v.HDR && !vc.SupportsHDR {
			return false
		}
		maxW := vc.MaxWidth
		if maxW == 0 {
			maxW = c.MaxWidth
		}
		maxH := vc.MaxHeight
		if maxH == 0 {
			maxH = c.MaxHeight
		}
		if maxW > 0 && v.Width > maxW {
			return false
		}
		if maxH > 0 && v.Height > maxH {
			return false
		}
	} else {
		if v.BitDepth >= 10 && !clientSupportsVideo10Bit(c, v.Codec) {
			return false
		}
		if v.DolbyVision && !c.SupportsDV && !(c.SupportsHDR && hasHDR10CompatibleBaseLayer(*v)) {
			return false
		}
		if v.HDR && !c.SupportsHDR {
			return false
		}
		if c.MaxWidth > 0 && v.Width > c.MaxWidth {
			return false
		}
		if c.MaxHeight > 0 && v.Height > c.MaxHeight {
			return false
		}
	}

	srcRate := v.BitrateBPS
	if srcRate <= 0 {
		srcRate = totalBitrate
	}
	if maxBitrate > 0 && srcRate > maxBitrate {
		return false
	}
	return true
}

func hasUnsupportedChromaOrProfile(v *VideoStream) bool {
	if v == nil {
		return false
	}
	if ch := strings.ToLower(strings.TrimSpace(v.Chroma)); ch != "" {
		switch ch {
		case "420", "4:2:0", "yuv420p", "yuv420p10le", "yuv420p10be", "yuvj420p", "nv12", "p010", "p010le":
		default:
			if strings.Contains(ch, "422") || strings.Contains(ch, "4:2:2") ||
				strings.Contains(ch, "444") || strings.Contains(ch, "4:4:4") ||
				strings.Contains(ch, "rgb") || strings.Contains(ch, "gbr") {
				return true
			}
		}
	}
	if prof := strings.ToLower(strings.TrimSpace(v.Profile)); prof != "" {
		if strings.Contains(prof, "422") || strings.Contains(prof, "4:2:2") ||
			strings.Contains(prof, "444") || strings.Contains(prof, "4:4:4") ||
			strings.Contains(prof, "hi422") || strings.Contains(prof, "hi444") {
			return true
		}
	}
	return false
}

func isDirectAudioCompatible(a *AudioStream, c ClientCapability) bool {
	if a == nil {
		return true
	}
	if !clientSupportsDirectAudioCodec(c, a.Codec) {
		return false
	}
	maxCh := effectiveMaxAudioChannels(c, a.Codec)
	if maxCh > 0 && a.Channels > maxCh {
		return false
	}
	return true
}

func isOutputAudioCompatible(a *AudioStream, c ClientCapability) bool {
	if a == nil {
		return true
	}
	if !clientSupportsOutputAudioCodec(c, a.Codec) {
		return false
	}
	maxCh := effectiveOutputMaxAudioChannels(c, a.Codec)
	if maxCh > 0 && a.Channels > maxCh {
		return false
	}
	return true
}

func isCMAFIndexable(container string) bool {
	switch normalize(container) {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

func isCMAFVideoCodec(v *VideoStream) bool {
	if v == nil {
		return true
	}
	switch normalize(v.Codec) {
	case "h264", "avc", "hevc", "h265", "av1":
		return true
	default:
		return false
	}
}

func isCMAFAudioCodec(a *AudioStream) bool {
	if a == nil {
		return true
	}
	switch normalize(a.Codec) {
	case "aac", "opus", "ac3", "eac3", "flac":
		return true
	default:
		return false
	}
}

func pickTargetVideoCodec(c ClientCapability, serverCodecs []string) (string, bool) {
	candidates := []string{"hevc", "h264", "av1"}
	for _, want := range candidates {
		if clientSupportsOutputVideoCodec(c, want) && (len(serverCodecs) == 0 || hasCodec(serverCodecs, want)) {
			return want, true
		}
	}
	return "", false
}

func pickTargetAudioCodec(c ClientCapability) (string, bool) {
	for _, want := range []string{"aac", "opus"} {
		if clientSupportsOutputAudioCodec(c, want) {
			return want, true
		}
	}
	return "", false
}

func hasCodec(list []string, target string) bool {
	t := normalize(target)
	if t == "" {
		return false
	}
	return slices.ContainsFunc(list, func(item string) bool {
		return normalize(item) == t
	})
}

func normalize(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "avc", "avc1":
		return "h264"
	case "h265", "hvc1", "hev1":
		return "hevc"
	case "ac-3":
		return "ac3"
	case "ec-3":
		return "eac3"
	case "matroska":
		return "mkv"
	default:
		return s
	}
}

func minPositive(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}
