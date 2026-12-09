package playback

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// DeliveryTier classifies playback execution into the four RFC v1.2 tiers.
type DeliveryTier string

const (
	TierDirectPlay      DeliveryTier = "direct_play"
	TierCMAFRemux       DeliveryTier = "cmaf_remux"
	TierDemuxedHybrid   DeliveryTier = "demuxed_hybrid"
	TierWindowTranscode DeliveryTier = "window_transcode"
)

// SubtitleDelivery describes how a selected subtitle track is delivered.
type SubtitleDelivery string

const (
	SubtitleNone     SubtitleDelivery = "none"
	SubtitleExternal SubtitleDelivery = "external"
	SubtitleBurnIn   SubtitleDelivery = "burn_in"
)

// ClientCapability is the protocol-neutral playback negotiation input
// (replacing Emby's DeviceProfile inside Core).
type ClientCapability struct {
	Containers       []string // e.g. "mp4", "mkv", "webm", "cmaf"
	VideoCodecs      []string // e.g. "h264", "hevc", "av1"
	AudioCodecs      []string // e.g. "aac", "opus", "ac3", "eac3", "flac"
	MaxWidth         int
	MaxHeight        int
	MaxBitrateBPS    int64
	MaxAudioChannels int
	SupportsHDR      bool
	SupportsDV       bool
	Supports10Bit    bool
	ClientASS        bool // e.g. JASSUB WASM or native ASS renderer
	ClientPGS        bool // client-side bitmap PGS decoder
	ClientVTT        bool // standard WebVTT / SRT external text subtitles
	PreferCMAFHLS    bool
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
	Index         int
	Codec         string
	Profile       string
	BitDepth      int
	Chroma        string
	Width         int
	Height        int
	HDR           bool
	DolbyVision   bool
	Interlaced    bool
	BitrateBPS    int64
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
	Asset             AssetDescriptor
	Client            ClientCapability
	PreferredAudioIdx *int
	PreferredSubIdx   *int
	UserMaxBitrateBPS int64
	AllowTranscode    bool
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
func SnapToLadder(srcWidth, srcHeight, maxWidth, maxHeight int, maxBitrateBPS int64) RenditionRung {
	effW := srcWidth
	effH := srcHeight
	if maxWidth > 0 && (effW == 0 || maxWidth < effW) {
		effW = maxWidth
	}
	if maxHeight > 0 && (effH == 0 || maxHeight < effH) {
		effH = maxHeight
	}
	for _, rung := range StandardLadder {
		if effW > 0 && rung.Width > effW {
			continue
		}
		if effH > 0 && rung.Height > effH {
			continue
		}
		if maxBitrateBPS > 0 && rung.BitrateBPS > maxBitrateBPS {
			continue
		}
		return rung
	}
	return StandardLadder[len(StandardLadder)-1]
}

// MediaPlan is the deterministic playback decision produced by Plan.
type MediaPlan struct {
	Tier             DeliveryTier
	ProfileHash      string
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
	TranscodeReason  string
}

// Plan evaluates a protocol-neutral playback request across Tier 0 -> Tier 1 ->
// Tier 2 (Demuxed Hybrid) -> Tier 3 (Windowed Deterministic Transcode).
func Plan(req PlanRequest) (MediaPlan, error) {
	asset := req.Asset
	client := req.Client
	plan := MediaPlan{
		SelectedAudioIdx: -1,
		SelectedSubIdx:   -1,
		SubtitleDelivery: SubtitleNone,
		GridDurationMS:   4000,
	}

	effectiveBitrate := minPositive(client.MaxBitrateBPS, req.UserMaxBitrateBPS)

	// 1. Select audio and subtitle tracks.
	audio := pickAudio(asset.AudioStreams, req.PreferredAudioIdx)
	if audio != nil {
		plan.SelectedAudioIdx = audio.Index
	}
	sub := pickSubtitle(asset.Subtitles, req.PreferredSubIdx)
	if sub != nil {
		plan.SelectedSubIdx = sub.Index
		plan.SubtitleDelivery = negotiateSubtitle(*sub, client)
	}

	video := asset.Video
	needBurnSub := plan.SubtitleDelivery == SubtitleBurnIn
	videoOK := isVideoCompatible(video, client, effectiveBitrate, asset.BitrateBPS) && !needBurnSub
	audioOK := isAudioCompatible(audio, client)
	containerOK := hasCodec(client.Containers, asset.Container)
	cmafContainerOK := isCMAFIndexable(asset.Container) && isCMAFVideoCodec(video)

	// Tier 0: Direct Play (container + video + audio compatible, no burn-in, not forcing CMAF).
	if videoOK && audioOK && containerOK && !client.PreferCMAFHLS {
		plan.Tier = TierDirectPlay
		plan.ProfileHash = "direct"
		if video != nil {
			plan.TargetVideoCodec = normalize(video.Codec)
			plan.TargetWidth = video.Width
			plan.TargetHeight = video.Height
		}
		if audio != nil {
			plan.TargetAudioCodec = normalize(audio.Codec)
			plan.TargetChannels = audio.Channels
		}
		return plan, nil
	}

	// Tier 1: Pure-Go CMAF Remux (video + audio compatible, container indexable in pure Go).
	if videoOK && audioOK && cmafContainerOK && isCMAFAudioCodec(audio) {
		plan.Tier = TierCMAFRemux
		plan.ProfileHash = "cmaf-remux"
		if video != nil {
			plan.TargetVideoCodec = normalize(video.Codec)
			plan.TargetWidth = video.Width
			plan.TargetHeight = video.Height
		}
		if audio != nil {
			plan.TargetAudioCodec = normalize(audio.Codec)
			plan.TargetChannels = audio.Channels
		}
		return plan, nil
	}

	if !req.AllowTranscode {
		return MediaPlan{}, fmt.Errorf("playback: transcoding required but disallowed by user policy")
	}

	// Tier 2: Demuxed Hybrid — Emby's #1 half-transcode case:
	// Video stays 100% Pure-Go CMAF copy (zero FFmpeg), only incompatible audio transcodes.
	if videoOK && cmafContainerOK && audio != nil && !audioOK {
		targetAudio := pickTargetAudioCodec(client)
		targetCh := audio.Channels
		if targetCh <= 0 {
			targetCh = 2
		}
		if client.MaxAudioChannels > 0 && targetCh > client.MaxAudioChannels {
			targetCh = client.MaxAudioChannels
		}
		plan.Tier = TierDemuxedHybrid
		plan.TargetVideoCodec = normalize(video.Codec)
		plan.TargetWidth = video.Width
		plan.TargetHeight = video.Height
		plan.TargetAudioCodec = targetAudio
		plan.TargetChannels = targetCh
		plan.TranscodeReason = "audio_codec_incompatible"
		plan.ProfileHash = buildProfileHash("hybrid", plan.TargetVideoCodec, targetAudio, targetCh, 0, 0, 0, false)
		return plan, nil
	}

	// Tier 3: Windowed Deterministic-Grid CMAF Transcode with canonical ladder snapping.
	srcW, srcH := 1920, 1080
	if video != nil && video.Width > 0 && video.Height > 0 {
		srcW, srcH = video.Width, video.Height
	}
	rung := SnapToLadder(srcW, srcH, client.MaxWidth, client.MaxHeight, effectiveBitrate)
	targetVideo := pickTargetVideoCodec(client)
	targetAudio := pickTargetAudioCodec(client)
	targetCh := 2
	if audio != nil && audio.Channels > 0 {
		targetCh = audio.Channels
	}
	if client.MaxAudioChannels > 0 && targetCh > client.MaxAudioChannels {
		targetCh = client.MaxAudioChannels
	}

	plan.Tier = TierWindowTranscode
	plan.TargetVideoCodec = targetVideo
	plan.TargetAudioCodec = targetAudio
	plan.TargetWidth = rung.Width
	plan.TargetHeight = rung.Height
	plan.TargetBitrateBPS = rung.BitrateBPS
	plan.TargetChannels = targetCh
	if needBurnSub {
		plan.TranscodeReason = "subtitle_burn_in"
	} else if !videoOK {
		plan.TranscodeReason = "video_incompatible_or_bitrate"
	} else {
		plan.TranscodeReason = "container_transcode"
	}
	plan.ProfileHash = buildProfileHash(rung.Name, targetVideo, targetAudio, targetCh, rung.Width, rung.Height, rung.BitrateBPS, needBurnSub)
	return plan, nil
}

func buildProfileHash(label, vcodec, acodec string, channels, w, h int, bps int64, burnSub bool) string {
	raw := fmt.Sprintf("%s|v=%s|a=%s|ch=%d|%dx%d@%d|burn=%t", label, vcodec, acodec, channels, w, h, bps, burnSub)
	sum := sha256.Sum256([]byte(raw))
	return label + "-" + hex.EncodeToString(sum[:6])
}

func pickAudio(streams []AudioStream, preferred *int) *AudioStream {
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
	for i := range streams {
		if streams[i].IsDefault {
			return &streams[i]
		}
	}
	return &streams[0]
}

func pickSubtitle(streams []SubtitleStream, preferred *int) *SubtitleStream {
	if len(streams) == 0 || preferred == nil || *preferred < 0 {
		return nil
	}
	for i := range streams {
		if streams[i].Index == *preferred {
			return &streams[i]
		}
	}
	return nil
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
	case "srt", "subrip", "vtt", "webvtt":
		if client.ClientVTT || client.ClientASS {
			return SubtitleExternal
		}
		return SubtitleBurnIn
	default:
		return SubtitleBurnIn
	}
}

func isVideoCompatible(v *VideoStream, c ClientCapability, maxBitrate, totalBitrate int64) bool {
	if v == nil {
		return true
	}
	if !hasCodec(c.VideoCodecs, v.Codec) {
		return false
	}
	if v.Interlaced {
		return false
	}
	if v.BitDepth >= 10 && !c.Supports10Bit {
		return false
	}
	if v.DolbyVision && !c.SupportsDV {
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
	srcRate := v.BitrateBPS
	if srcRate <= 0 {
		srcRate = totalBitrate
	}
	if maxBitrate > 0 && srcRate > maxBitrate {
		return false
	}
	return true
}

func isAudioCompatible(a *AudioStream, c ClientCapability) bool {
	if a == nil {
		return true
	}
	if !hasCodec(c.AudioCodecs, a.Codec) {
		return false
	}
	if c.MaxAudioChannels > 0 && a.Channels > c.MaxAudioChannels {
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

func pickTargetVideoCodec(c ClientCapability) string {
	for _, want := range []string{"hevc", "h264", "av1"} {
		if hasCodec(c.VideoCodecs, want) {
			return want
		}
	}
	return "h264"
}

func pickTargetAudioCodec(c ClientCapability) string {
	for _, want := range []string{"aac", "opus"} {
		if hasCodec(c.AudioCodecs, want) {
			return want
		}
	}
	return "aac"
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
