package emby

import (
	"slices"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/playback"
)

// --- Emby PlaybackInfo DTOs ---

type flexInt int

func (fi *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*fi = 0
		return nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		*fi = 0
		return nil
	}
	*fi = flexInt(v)
	return nil
}

type embyProfileCondition struct {
	Condition  string `json:"Condition"`
	Property   string `json:"Property"`
	Value      string `json:"Value"`
	IsRequired bool   `json:"IsRequired"`
}

type embyDirectPlayProfile struct {
	Container  string `json:"Container"`
	AudioCodec string `json:"AudioCodec"`
	VideoCodec string `json:"VideoCodec"`
	Type       string `json:"Type"`
}

type embyTranscodingProfile struct {
	Container        string  `json:"Container"`
	Type             string  `json:"Type"`
	VideoCodec       string  `json:"VideoCodec"`
	AudioCodec       string  `json:"AudioCodec"`
	Protocol         string  `json:"Protocol"`
	MaxAudioChannels flexInt `json:"MaxAudioChannels"`
}

type embyCodecProfile struct {
	Type       string                 `json:"Type"`
	Codec      string                 `json:"Codec"`
	Conditions []embyProfileCondition `json:"Conditions"`
}

type embySubtitleProfile struct {
	Format    string `json:"Format"`
	Method    string `json:"Method"`
	Language  string `json:"Language,omitempty"`
	Container string `json:"Container,omitempty"`
}

type embyDeviceProfile struct {
	Name                string                   `json:"Name"`
	MaxStreamingBitrate int64                    `json:"MaxStreamingBitrate"`
	MaxStaticBitrate    int64                    `json:"MaxStaticBitrate"`
	DirectPlayProfiles  []embyDirectPlayProfile  `json:"DirectPlayProfiles"`
	TranscodingProfiles []embyTranscodingProfile `json:"TranscodingProfiles"`
	CodecProfiles       []embyCodecProfile       `json:"CodecProfiles"`
	SubtitleProfiles    []embySubtitleProfile    `json:"SubtitleProfiles"`
}

type playbackInfoRequest struct {
	UserID              string             `json:"UserId"`
	MaxStreamingBitrate int64              `json:"MaxStreamingBitrate"`
	StartTimeTicks      int64              `json:"StartTimeTicks"`
	AudioStreamIndex    *int               `json:"AudioStreamIndex"`
	SubtitleStreamIndex *int               `json:"SubtitleStreamIndex"`
	MediaSourceID       string             `json:"MediaSourceId"`
	IsPlayback          *bool              `json:"IsPlayback"`
	EnableDirectPlay    *bool              `json:"EnableDirectPlay"`
	EnableDirectStream  *bool              `json:"EnableDirectStream"`
	EnableTranscoding   *bool              `json:"EnableTranscoding"`
	DeviceProfile       *embyDeviceProfile `json:"DeviceProfile"`
}

type mediaStreamDto struct {
	Codec                  string `json:"Codec,omitempty"`
	Language               string `json:"Language,omitempty"`
	Title                  string `json:"Title,omitempty"`
	DisplayTitle           string `json:"DisplayTitle,omitempty"`
	Type                   string `json:"Type"` // Video, Audio, Subtitle
	Index                  int32  `json:"Index"`
	IsDefault              bool   `json:"IsDefault"`
	IsForced               bool   `json:"IsForced"`
	IsExternal             bool   `json:"IsExternal"`
	IsTextSubtitleStream   bool   `json:"IsTextSubtitleStream,omitempty"`
	SupportsExternalStream bool   `json:"SupportsExternalStream,omitempty"`
	Height                 int32  `json:"Height,omitempty"`
	Width                  int32  `json:"Width,omitempty"`
	Profile                string `json:"Profile,omitempty"`
	BitDepth               int16  `json:"BitDepth,omitempty"`
	Channels               int16  `json:"Channels,omitempty"`
	ChannelLayout          string `json:"ChannelLayout,omitempty"`
	SampleRate             int32  `json:"SampleRate,omitempty"`
	ColorSpace             string `json:"ColorSpace,omitempty"`
	ColorTransfer          string `json:"ColorTransfer,omitempty"`
	DeliveryMethod         string `json:"DeliveryMethod,omitempty"`
	DeliveryURL            string `json:"DeliveryUrl,omitempty"`
	IsExternalURL          bool   `json:"IsExternalUrl,omitempty"`
}

type mediaSourceDto struct {
	Protocol               string           `json:"Protocol"`
	ID                     string           `json:"Id"`
	Path                   string           `json:"Path,omitempty"`
	Type                   string           `json:"Type"`
	Container              string           `json:"Container,omitempty"`
	Size                   int64            `json:"Size,omitempty"`
	Name                   string           `json:"Name,omitempty"`
	RunTimeTicks           int64            `json:"RunTimeTicks,omitempty"`
	Bitrate                int64            `json:"Bitrate,omitempty"`
	SupportsDirectPlay     bool             `json:"SupportsDirectPlay"`
	SupportsDirectStream   bool             `json:"SupportsDirectStream"`
	SupportsTranscoding    bool             `json:"SupportsTranscoding"`
	DirectStreamURL        string           `json:"DirectStreamUrl,omitempty"`
	TranscodingURL         string           `json:"TranscodingUrl,omitempty"`
	TranscodingSubProtocol string           `json:"TranscodingSubProtocol,omitempty"`
	TranscodingContainer   string           `json:"TranscodingContainer,omitempty"`
	DefaultAudioStreamIdx  *int             `json:"DefaultAudioStreamIndex,omitempty"`
	DefaultSubStreamIdx    *int             `json:"DefaultSubtitleStreamIndex,omitempty"`
	MediaStreams           []mediaStreamDto `json:"MediaStreams,omitempty"`
}

type playbackInfoResponse struct {
	MediaSources  []mediaSourceDto `json:"MediaSources"`
	PlaySessionID string           `json:"PlaySessionId"`
}

type codecDenials struct {
	deny10Bit bool
	denyHDR   bool
	denyDV    bool
}

func isVideoProfileType(t string) bool {
	return t == "" || strings.EqualFold(t, "Video")
}

// translateDeviceProfile maps the four Emby DeviceProfile fields relied on by
// modern players (DirectPlayProfiles, MaxStreamingBitrate, CodecProfiles, and
// SubtitleProfiles) plus HLS TranscodingProfiles into playback.ClientCapability.
func translateDeviceProfile(dp *embyDeviceProfile, req playbackInfoRequest) playback.ClientCapability {
	var cap playback.ClientCapability
	if dp == nil {
		cap = playback.ClientCapability{
			Containers:    []string{"mp4"},
			VideoCodecs:   []string{"h264"},
			AudioCodecs:   []string{"aac"},
			MaxBitrateBPS: req.MaxStreamingBitrate,
			ClientVTT:     true,
		}
	} else {
		clampMinPositive(&cap.MaxBitrateBPS, req.MaxStreamingBitrate)
		clampMinPositive(&cap.MaxBitrateBPS, dp.MaxStreamingBitrate)
		if cap.MaxBitrateBPS <= 0 {
			cap.MaxBitrateBPS = dp.MaxStaticBitrate
		}

		videoDPCount := translateDirectPlayProfiles(&cap, dp.DirectPlayProfiles)
		translateTranscodingProfiles(&cap, dp.TranscodingProfiles, videoDPCount)
		translateCodecProfiles(&cap, dp.CodecProfiles)
		translateSubtitleProfiles(&cap, dp.SubtitleProfiles)
	}

	if req.EnableDirectPlay != nil {
		v := *req.EnableDirectPlay
		cap.AllowDirectPlay = &v
		if !v {
			cap.PreferCMAFHLS = true
		}
	}
	if req.EnableDirectStream != nil {
		v := *req.EnableDirectStream
		cap.AllowDirectStream = &v
	}
	return cap
}

func translateDirectPlayProfiles(cap *playback.ClientCapability, profiles []embyDirectPlayProfile) int {
	videoDPCount := 0
	for _, p := range profiles {
		if !isVideoProfileType(p.Type) {
			continue
		}
		videoDPCount++
		containers := appendSplitLower(nil, p.Container)
		videoCodecs := appendSplitLower(nil, p.VideoCodec)
		if len(videoCodecs) == 0 && len(containers) > 0 {
			videoCodecs = []string{"h264", "hevc", "av1", "vp9"}
		}
		audioCodecs := appendSplitLower(nil, p.AudioCodec)
		if len(audioCodecs) == 0 && len(containers) > 0 {
			audioCodecs = []string{"aac", "opus", "ac3", "eac3", "flac", "mp3"}
		}
		if len(containers) > 0 || len(videoCodecs) > 0 || len(audioCodecs) > 0 {
			cap.DirectPlayProfiles = append(cap.DirectPlayProfiles, playback.ContainerProfile{
				Containers:  containers,
				VideoCodecs: videoCodecs,
				AudioCodecs: audioCodecs,
			})
		}
		cap.Containers = appendUnique(cap.Containers, containers...)
		cap.VideoCodecs = appendUnique(cap.VideoCodecs, videoCodecs...)
		cap.AudioCodecs = appendUnique(cap.AudioCodecs, audioCodecs...)
	}
	return videoDPCount
}

func translateTranscodingProfiles(cap *playback.ClientCapability, profiles []embyTranscodingProfile, videoDPCount int) {
	isHLS := func(tp embyTranscodingProfile) bool {
		return strings.EqualFold(strings.TrimSpace(tp.Protocol), "hls")
	}
	hasHLS := slices.ContainsFunc(profiles, func(tp embyTranscodingProfile) bool {
		return isVideoProfileType(tp.Type) && isHLS(tp)
	})
	for _, tp := range profiles {
		if !isVideoProfileType(tp.Type) || (hasHLS && !isHLS(tp)) {
			continue
		}
		cap.TranscodeVideoCodecs = appendUnique(cap.TranscodeVideoCodecs, appendSplitLower(nil, tp.VideoCodec)...)
		cap.TranscodeAudioCodecs = appendUnique(cap.TranscodeAudioCodecs, appendSplitLower(nil, tp.AudioCodec)...)
		clampMinPositive(&cap.TranscodeMaxAudioChannels, int(tp.MaxAudioChannels))
		if isHLS(tp) && videoDPCount == 0 {
			cap.PreferCMAFHLS = true
		}
	}
}

func translateCodecProfiles(cap *playback.ClientCapability, profiles []embyCodecProfile) {
	var globalConstraint playback.CodecConstraint
	var globalDenials codecDenials
	codecDenialMap := make(map[string]*codecDenials)

	for _, cp := range profiles {
		codecs := appendSplitLower(nil, cp.Codec)
		if len(codecs) == 0 {
			for _, cond := range cp.Conditions {
				applyCodecCondition(&globalConstraint, cap, "", cond, &globalDenials)
			}
			continue
		}
		var target map[string]playback.CodecConstraint
		switch strings.ToLower(strings.TrimSpace(cp.Type)) {
		case "", "video":
			if cap.VideoConstraints == nil {
				cap.VideoConstraints = make(map[string]playback.CodecConstraint)
			}
			target = cap.VideoConstraints
		case "videoaudio", "audio":
			if cap.AudioConstraints == nil {
				cap.AudioConstraints = make(map[string]playback.CodecConstraint)
			}
			target = cap.AudioConstraints
		default:
			continue
		}
		for _, rawCodec := range codecs {
			norm := normalizeEmbyCodec(rawCodec)
			if norm == "" {
				continue
			}
			c := target[norm]
			denials := codecDenialMap[norm]
			if denials == nil {
				denials = &codecDenials{}
				codecDenialMap[norm] = denials
			}
			for _, cond := range cp.Conditions {
				applyCodecCondition(&c, cap, norm, cond, denials)
			}
			target[norm] = c
		}
	}
	clampMinPositive(&cap.MaxWidth, globalConstraint.MaxWidth)
	clampMinPositive(&cap.MaxHeight, globalConstraint.MaxHeight)
	clampMinPositive(&cap.MaxAudioChannels, globalConstraint.MaxAudioChannels)
	if globalConstraint.MaxBitDepth >= 10 && !globalDenials.deny10Bit {
		cap.Supports10Bit = true
	}
	if globalConstraint.SupportsHDR && !globalDenials.denyHDR {
		cap.SupportsHDR = true
	}
	if globalConstraint.SupportsDV && !globalDenials.denyDV {
		cap.SupportsDV = true
	}
	for codec, c := range cap.VideoConstraints {
		denials := codecDenialMap[codec]
		if cap.SupportsHDR && !c.SupportsHDR && (denials == nil || !denials.denyHDR) {
			c.SupportsHDR = true
		}
		if cap.SupportsDV && !c.SupportsDV && (denials == nil || !denials.denyDV) {
			c.SupportsDV = true
		}
		if codec != "h264" && globalConstraint.MaxBitDepth > 0 && c.MaxBitDepth == 0 && (denials == nil || !denials.deny10Bit) {
			c.MaxBitDepth = globalConstraint.MaxBitDepth
		}
		cap.VideoConstraints[codec] = c
	}
}

func translateSubtitleProfiles(cap *playback.ClientCapability, profiles []embySubtitleProfile) {
	for _, sp := range profiles {
		method := strings.ToLower(strings.TrimSpace(sp.Method))
		if method != "external" && method != "embed" && method != "hls" {
			continue
		}
		if method == "embed" && strings.TrimSpace(sp.Container) != "" && len(cap.Containers) > 0 &&
			!containerListOverlaps(sp.Container, cap.Containers) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(sp.Format)) {
		case "ass", "ssa":
			cap.ClientASS = true
		case "pgs", "pgssub", "hdmv_pgs_subtitle":
			cap.ClientPGS = true
		case "vobsub", "dvdsub", "dvd_subtitle":
			cap.ClientVobSub = true
		case "vtt", "webvtt", "srt", "subrip":
			cap.ClientVTT = true
		}
	}
}

func applyCodecCondition(dst *playback.CodecConstraint, cap *playback.ClientCapability, codec string, cond embyProfileCondition, denials *codecDenials) {
	prop := strings.ToLower(strings.TrimSpace(cond.Property))
	op := strings.ToLower(strings.TrimSpace(cond.Condition))
	val := strings.TrimSpace(cond.Value)
	deny10Bit := func() {
		denials.deny10Bit = true
		clampMinPositive(&dst.MaxBitDepth, 8)
	}

	switch prop {
	case "width":
		clampMinPositive(&dst.MaxWidth, int(parseConditionUpperBound64(op, val)))
	case "height":
		clampMinPositive(&dst.MaxHeight, int(parseConditionUpperBound64(op, val)))
	case "audiochannels":
		if ch := int(parseConditionUpperBound64(op, val)); ch > 0 {
			clampMinPositive(&dst.MaxAudioChannels, ch)
		} else if op == "notequals" {
			for _, tok := range splitListLower(val) {
				if parsePositiveInt(tok) == 8 {
					clampMinPositive(&dst.MaxAudioChannels, 6)
				}
			}
		}
	case "videobitdepth":
		if op == "notequals" {
			if slices.Contains(splitListLower(val), "10") {
				deny10Bit()
			}
			return
		}
		if bd := parseConditionMaxInt(op, val); bd > 0 {
			if bd < 10 {
				denials.deny10Bit = true
			}
			clampMinPositive(&dst.MaxBitDepth, bd)
		}
	case "videolevel":
		if maxW, maxH, ok := parseVideoLevelResolutionCeiling(codec, op, val); ok {
			clampMinPositive(&dst.MaxWidth, maxW)
			clampMinPositive(&dst.MaxHeight, maxH)
		}
	case "videoprofile":
		switch op {
		case "equals", "equalsany":
			if profileListAllows10Bit(val) {
				if !denials.deny10Bit && dst.MaxBitDepth == 0 {
					dst.MaxBitDepth = 10
				}
			} else if val != "" {
				deny10Bit()
			}
		case "notequals":
			if profileListAllows10Bit(val) {
				deny10Bit()
			}
		}
	case "videobitrate":
		clampMinPositive(&cap.MaxBitrateBPS, parseConditionUpperBound64(op, val))
	case "audiobitrate":
		clampMinPositive(&dst.MaxAudioChannels, audioChannelsForBitrate(parseConditionUpperBound64(op, val)))
	case "videorangetype":
		applyVideoRangeCondition(&dst.SupportsHDR, &dst.SupportsDV, op, val, denials)
	}
}

func applyVideoRangeCondition(supportsHDR, supportsDV *bool, op, val string, denials *codecDenials) {
	lower := strings.ToLower(val)
	hasHDR := strings.Contains(lower, "hdr") || strings.Contains(lower, "hlg")
	hasDV := strings.Contains(lower, "dovi") || strings.Contains(lower, "dolby")
	if op == "notequals" {
		if hasDV {
			denials.denyDV = true
			*supportsDV = false
			if !hasHDR && !denials.denyHDR {
				*supportsHDR = true
			}
		}
		if hasHDR {
			denials.denyHDR = true
			*supportsHDR = false
		}
		return
	}
	if (op == "equals" || op == "equalsany") && val != "" {
		if !hasHDR {
			denials.denyHDR = true
			*supportsHDR = false
		}
		if !hasDV {
			denials.denyDV = true
			*supportsDV = false
		}
	}
	if hasHDR && !denials.denyHDR {
		*supportsHDR = true
	}
	if hasDV && !denials.denyDV {
		*supportsDV = true
	}
}

func clampMinPositive[T ~int | ~int64](dst *T, val T) {
	if val > 0 && (*dst == 0 || val < *dst) {
		*dst = val
	}
}

func appendSplitLower(dst []string, raw string) []string {
	for _, part := range strings.Split(raw, ",") {
		if p := strings.ToLower(strings.TrimSpace(part)); p != "" {
			dst = appendUnique(dst, p)
		}
	}
	return dst
}

func appendUnique(dst []string, vals ...string) []string {
	for _, v := range vals {
		if v != "" && !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func splitListLower(raw string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '|' }) {
		if s := strings.ToLower(strings.TrimSpace(part)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

var embyCodecAliases = map[string]string{
	"avc": "h264", "x264": "h264", "h264": "h264", "h.264": "h264",
	"h265": "hevc", "h.265": "hevc", "x265": "hevc", "hevc": "hevc",
	"av01": "av1", "av1": "av1",
	"ac-3": "ac3", "ac3": "ac3",
	"e-ac-3": "eac3", "ec-3": "eac3", "eac3": "eac3",
}

func normalizeEmbyCodec(codec string) string {
	s := strings.ToLower(strings.TrimSpace(codec))
	if norm, ok := embyCodecAliases[s]; ok {
		return norm
	}
	return s
}

func containerListOverlaps(csv string, active []string) bool {
	if len(active) == 0 {
		return true
	}
	for _, c := range splitListLower(csv) {
		if slices.Contains(active, c) {
			return true
		}
		if (c == "mkv" || c == "matroska") && (slices.Contains(active, "mkv") || slices.Contains(active, "matroska")) {
			return true
		}
	}
	return false
}

func profileListAllows10Bit(val string) bool {
	for _, tok := range splitListLower(val) {
		if strings.Contains(tok, "10") || strings.Contains(tok, "profile 2") || tok == "main10" {
			return true
		}
	}
	return false
}

func audioChannelsForBitrate(bps int64) int {
	switch {
	case bps <= 0:
		return 0
	case bps <= 256_000:
		return 2
	case bps <= 768_000:
		return 6
	default:
		return 8
	}
}

type levelCeiling struct {
	maxLevel, width, height int
}

var (
	h264LevelCeilings = []levelCeiling{{31, 1280, 720}, {42, 1920, 1080}, {52, 3840, 2160}}
	hevcLevelCeilings = []levelCeiling{{123, 1920, 1080}, {156, 3840, 2160}}
)

func parseVideoLevelResolutionCeiling(codec, op, val string) (int, int, bool) {
	if op != "lessthanequal" && op != "lessthan" && op != "equals" {
		return 0, 0, false
	}
	lvl := parseVideoLevelInt(codec, val)
	if lvl <= 0 {
		return 0, 0, false
	}
	if op == "lessthan" {
		lvl--
	}
	var table []levelCeiling
	switch codec {
	case "h264", "":
		table = h264LevelCeilings
	case "hevc":
		table = hevcLevelCeilings
	}
	for _, c := range table {
		if lvl <= c.maxLevel {
			return c.width, c.height, true
		}
	}
	return 0, 0, false
}

func parseVideoLevelInt(codec, raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if strings.Contains(s, ".") {
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || f <= 0 {
			return 0
		}
		if codec == "hevc" {
			return int(f*30 + 0.5)
		}
		return int(f*10 + 0.5)
	}
	return parsePositiveInt(s)
}

func parseConditionUpperBound64(op, val string) int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	switch op {
	case "lessthanequal", "equals":
		return n
	case "lessthan":
		if n > 1 {
			return n - 1
		}
	}
	return 0
}

func parseConditionMaxInt(op, val string) int {
	if op == "equalsany" {
		best := 0
		for _, tok := range splitListLower(val) {
			best = max(best, parsePositiveInt(tok))
		}
		return best
	}
	return int(parseConditionUpperBound64(op, val))
}
