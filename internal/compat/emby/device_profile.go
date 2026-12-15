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
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" || s == `""` {
		*fi = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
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

// translateDeviceProfile maps the four Emby DeviceProfile fields relied on by
// modern players (DirectPlayProfiles, MaxStreamingBitrate, CodecProfiles, and
// SubtitleProfiles) plus HLS TranscodingProfiles into playback.ClientCapability.
func translateDeviceProfile(dp *embyDeviceProfile, req playbackInfoRequest) playback.ClientCapability {
	applyDirectFlags := func(cap *playback.ClientCapability) {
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
	}

	if dp == nil {
		cap := playback.ClientCapability{
			Containers:    []string{"mp4"},
			VideoCodecs:   []string{"h264"},
			AudioCodecs:   []string{"aac"},
			MaxBitrateBPS: req.MaxStreamingBitrate,
			ClientVTT:     true,
		}
		applyDirectFlags(&cap)
		return cap
	}

	cap := playback.ClientCapability{
		MaxBitrateBPS: minPositiveInt64(req.MaxStreamingBitrate, dp.MaxStreamingBitrate),
	}
	if cap.MaxBitrateBPS <= 0 {
		cap.MaxBitrateBPS = dp.MaxStaticBitrate
	}

	var videoDPCount int
	for _, p := range dp.DirectPlayProfiles {
		if p.Type != "" && !strings.EqualFold(p.Type, "Video") {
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

	hasHLSTranscode := false
	for _, tp := range dp.TranscodingProfiles {
		if (tp.Type == "" || strings.EqualFold(tp.Type, "Video")) && strings.EqualFold(strings.TrimSpace(tp.Protocol), "hls") {
			hasHLSTranscode = true
			break
		}
	}
	for _, tp := range dp.TranscodingProfiles {
		if tp.Type != "" && !strings.EqualFold(tp.Type, "Video") {
			continue
		}
		if hasHLSTranscode && !strings.EqualFold(strings.TrimSpace(tp.Protocol), "hls") {
			continue
		}
		cap.TranscodeVideoCodecs = appendUnique(cap.TranscodeVideoCodecs, appendSplitLower(nil, tp.VideoCodec)...)
		cap.TranscodeAudioCodecs = appendUnique(cap.TranscodeAudioCodecs, appendSplitLower(nil, tp.AudioCodec)...)
		if ch := int(tp.MaxAudioChannels); ch > 0 && (cap.TranscodeMaxAudioChannels == 0 || ch < cap.TranscodeMaxAudioChannels) {
			cap.TranscodeMaxAudioChannels = ch
		}
		if strings.EqualFold(strings.TrimSpace(tp.Protocol), "hls") && videoDPCount == 0 {
			cap.PreferCMAFHLS = true
		}
	}

	applyDirectFlags(&cap)

	// Translate CodecProfiles (resolution, bit depth, level, profile, bitrate, HDR/DV, audio channels).
	var globalConstraint playback.CodecConstraint
	var globalDenials codecDenials
	codecDenialMap := make(map[string]*codecDenials)
	for _, cp := range dp.CodecProfiles {
		codecs := appendSplitLower(nil, cp.Codec)
		if len(codecs) == 0 {
			for _, cond := range cp.Conditions {
				applyCodecCondition(&globalConstraint, &cap, "", cond, &globalDenials)
			}
			continue
		}
		cpType := strings.ToLower(strings.TrimSpace(cp.Type))
		var target map[string]playback.CodecConstraint
		switch cpType {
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
				applyCodecCondition(&c, &cap, norm, cond, denials)
			}
			target[norm] = c
		}
	}
	if globalConstraint.MaxWidth > 0 && (cap.MaxWidth == 0 || globalConstraint.MaxWidth < cap.MaxWidth) {
		cap.MaxWidth = globalConstraint.MaxWidth
	}
	if globalConstraint.MaxHeight > 0 && (cap.MaxHeight == 0 || globalConstraint.MaxHeight < cap.MaxHeight) {
		cap.MaxHeight = globalConstraint.MaxHeight
	}
	if globalConstraint.MaxAudioChannels > 0 && (cap.MaxAudioChannels == 0 || globalConstraint.MaxAudioChannels < cap.MaxAudioChannels) {
		cap.MaxAudioChannels = globalConstraint.MaxAudioChannels
	}
	if globalConstraint.SupportsHDR && !globalDenials.denyHDR {
		cap.SupportsHDR = true
	}
	if globalConstraint.SupportsDV && !globalDenials.denyDV {
		cap.SupportsDV = true
	}

	// Translate SubtitleProfiles delivery methods.
	for _, sp := range dp.SubtitleProfiles {
		method := strings.ToLower(strings.TrimSpace(sp.Method))
		if method != "external" && method != "embed" && method != "hls" {
			continue
		}
		if method == "embed" && strings.TrimSpace(sp.Container) != "" && len(cap.Containers) > 0 {
			if !containerListOverlaps(sp.Container, cap.Containers) {
				continue
			}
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

	return cap
}

func applyCodecCondition(dst *playback.CodecConstraint, cap *playback.ClientCapability, codec string, cond embyProfileCondition, denials *codecDenials) {
	prop := strings.ToLower(strings.TrimSpace(cond.Property))
	op := strings.ToLower(strings.TrimSpace(cond.Condition))
	val := strings.TrimSpace(cond.Value)
	switch prop {
	case "width":
		if w := parseConditionUpperBound(op, val); w > 0 && (dst.MaxWidth == 0 || w < dst.MaxWidth) {
			dst.MaxWidth = w
		}
	case "height":
		if h := parseConditionUpperBound(op, val); h > 0 && (dst.MaxHeight == 0 || h < dst.MaxHeight) {
			dst.MaxHeight = h
		}
	case "audiochannels":
		if ch := parseConditionUpperBound(op, val); ch > 0 && (dst.MaxAudioChannels == 0 || ch < dst.MaxAudioChannels) {
			dst.MaxAudioChannels = ch
		} else if op == "notequals" {
			for _, tok := range splitPipeOrCommaLower(val) {
				if parsePositiveInt(tok) == 8 && (dst.MaxAudioChannels == 0 || dst.MaxAudioChannels > 6) {
					dst.MaxAudioChannels = 6
				}
			}
		}
	case "videobitdepth":
		if op == "notequals" {
			if slices.Contains(splitPipeOrCommaLower(val), "10") {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
			return
		}
		if bd := parseConditionMaxInt(op, val); bd > 0 {
			if bd < 10 {
				denials.deny10Bit = true
			}
			if dst.MaxBitDepth == 0 || bd < dst.MaxBitDepth {
				dst.MaxBitDepth = bd
			}
		}
	case "videolevel":
		if maxW, maxH, ok := parseVideoLevelResolutionCeiling(codec, op, val); ok {
			if maxW > 0 && (dst.MaxWidth == 0 || maxW < dst.MaxWidth) {
				dst.MaxWidth = maxW
			}
			if maxH > 0 && (dst.MaxHeight == 0 || maxH < dst.MaxHeight) {
				dst.MaxHeight = maxH
			}
		}
	case "videoprofile":
		switch op {
		case "equals", "equalsany":
			if profileListAllows10Bit(val) {
				if !denials.deny10Bit && dst.MaxBitDepth == 0 {
					dst.MaxBitDepth = 10
				}
			} else if val != "" {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
		case "notequals":
			if profileListAllows10Bit(val) {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
		}
	case "videobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			cap.MaxBitrateBPS = minPositiveInt64(cap.MaxBitrateBPS, bps)
		}
	case "audiobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			if ch := audioChannelsForBitrate(bps); ch > 0 && (dst.MaxAudioChannels == 0 || ch < dst.MaxAudioChannels) {
				dst.MaxAudioChannels = ch
			}
		}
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
	if hasHDR && !denials.denyHDR {
		*supportsHDR = true
	}
	if hasDV && !denials.denyDV {
		*supportsDV = true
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

func minPositiveInt64(a, b int64) int64 {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func normalizeEmbyCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "avc", "x264", "h264", "h.264":
		return "h264"
	case "h265", "h.265", "x265", "hevc":
		return "hevc"
	case "av01", "av1":
		return "av1"
	case "ac-3", "ac3":
		return "ac3"
	case "e-ac-3", "ec-3", "eac3":
		return "eac3"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

func containerListOverlaps(csv string, active []string) bool {
	if len(active) == 0 {
		return true
	}
	for _, c := range splitPipeOrCommaLower(csv) {
		if slices.Contains(active, c) {
			return true
		}
		if (c == "mkv" || c == "matroska") && (slices.Contains(active, "mkv") || slices.Contains(active, "matroska")) {
			return true
		}
	}
	return false
}

func splitPipeOrCommaLower(raw string) []string {
	return strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool {
		return r == '|' || r == ',' || r == ' ' || r == '\t'
	})
}

func profileListAllows10Bit(val string) bool {
	for _, tok := range splitPipeOrCommaLower(val) {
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

func parseVideoLevelResolutionCeiling(codec, op, val string) (maxW, maxH int, ok bool) {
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
	switch codec {
	case "h264", "":
		switch {
		case lvl <= 31:
			return 1280, 720, true
		case lvl <= 42:
			return 1920, 1080, true
		case lvl <= 52:
			return 3840, 2160, true
		}
	case "hevc":
		switch {
		case lvl <= 123:
			return 1920, 1080, true
		case lvl <= 156:
			return 3840, 2160, true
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
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parseConditionUpperBound(op, val string) int {
	switch op {
	case "lessthanequal", "equals":
		return parsePositiveInt(val)
	case "lessthan":
		if n := parsePositiveInt(val); n > 1 {
			return n - 1
		}
	}
	return 0
}

func parseConditionUpperBoundInt64(op, val string) int64 {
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
	switch op {
	case "lessthanequal", "equals":
		return parsePositiveInt(val)
	case "lessthan":
		if n := parsePositiveInt(val); n > 1 {
			return n - 1
		}
	case "equalsany":
		best := 0
		for _, tok := range splitPipeOrCommaLower(val) {
			if n := parsePositiveInt(tok); n > best {
				best = n
			}
		}
		return best
	}
	return 0
}
