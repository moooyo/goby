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

type embyContainerProfile struct {
	Type       string                 `json:"Type"`
	Container  string                 `json:"Container"`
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
	ContainerProfiles   []embyContainerProfile   `json:"ContainerProfiles"`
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

// --- PlaybackInfo Handler ---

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
		var videoCodecs []string
		if strings.TrimSpace(p.VideoCodec) == "" && len(containers) > 0 {
			videoCodecs = []string{"h264", "hevc", "av1", "vp9"}
		} else {
			videoCodecs = appendSplitLower(nil, p.VideoCodec)
		}
		var audioCodecs []string
		if strings.TrimSpace(p.AudioCodec) == "" && len(containers) > 0 {
			audioCodecs = []string{"aac", "opus", "ac3", "eac3", "flac", "mp3"}
		} else {
			audioCodecs = appendSplitLower(nil, p.AudioCodec)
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

	// Model TranscodingProfiles (HLS/CMAF output receiver capabilities) separately
	// from DirectPlayProfiles so container-scoped direct codecs (e.g. HEVC in MKV)
	// never leak into HLS remux/transcode output (e.g. H.264-only HLS).
	hasHLSTranscode := false
	for _, tp := range dp.TranscodingProfiles {
		if tp.Type != "" && !strings.EqualFold(tp.Type, "Video") {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(tp.Protocol), "hls") {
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
		if int(tp.MaxAudioChannels) > 0 && (cap.TranscodeMaxAudioChannels == 0 || int(tp.MaxAudioChannels) < cap.TranscodeMaxAudioChannels) {
			cap.TranscodeMaxAudioChannels = int(tp.MaxAudioChannels)
		}
		if strings.EqualFold(strings.TrimSpace(tp.Protocol), "hls") && videoDPCount == 0 {
			cap.PreferCMAFHLS = true
		}
	}

	applyDirectFlags(&cap)

	// Parse ContainerProfiles constraints (container/codec exclusions and limits).
	var globalDenials codecDenials
	for _, cp := range dp.ContainerProfiles {
		if cp.Type != "" && !strings.EqualFold(cp.Type, "Video") {
			continue
		}
		applyContainerProfile(&cap, cp, &globalDenials)
	}

	// Parse CodecProfiles conditions (resolution, bit depth, level, profile, bitrate,
	// interlaced, HDR/DV, NotEquals exclusions, audio channels/bitrate).
	// Codec-specific profiles populate VideoConstraints/AudioConstraints so limits on
	// one codec (e.g. H.264 1080p 8-bit SDR) never leak onto another (e.g. 4K HEVC HDR).
	codecDenialMap := make(map[string]*codecDenials)
	for _, cp := range dp.CodecProfiles {
		codecs := appendSplitLower(nil, cp.Codec)
		if len(codecs) == 0 {
			for _, cond := range cp.Conditions {
				applyGlobalCodecCondition(&cap, cond, &globalDenials)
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
			constraint := target[norm]
			denials := codecDenialMap[norm]
			if denials == nil {
				denials = &codecDenials{}
				codecDenialMap[norm] = denials
			}
			for _, cond := range cp.Conditions {
				applyCodecCondition(&constraint, &cap, norm, cond, denials)
			}
			target[norm] = constraint
		}
	}

	// Parse SubtitleProfiles for client-side ASS / PGS / VTT capabilities,
	// honoring Method, Format, Language, and Container.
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

func appendSplitLower(dst []string, raw string) []string {
	for _, part := range strings.Split(raw, ",") {
		v := strings.ToLower(strings.TrimSpace(part))
		if v == "" {
			continue
		}
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func appendUnique(dst []string, vals ...string) []string {
	for _, v := range vals {
		if !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func minPositiveInt64(a, b int64) int64 {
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func normalizeEmbyCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "avc", "avc1":
		return "h264"
	case "h265", "hvc1", "hev1":
		return "hevc"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

type codecDenials struct {
	denyHDR   bool
	denyDV    bool
	deny10Bit bool
}

func applyContainerProfile(cap *playback.ClientCapability, cp embyContainerProfile, denials *codecDenials) {
	rawContainers := appendSplitLower(nil, cp.Container)
	normContainers := make([]string, 0, len(rawContainers))
	for _, c := range rawContainers {
		if nc := normalizeEmbyContainer(c); nc != "" {
			normContainers = appendUnique(normContainers, nc)
		}
	}

	for _, cond := range cp.Conditions {
		prop := strings.ToLower(strings.TrimSpace(cond.Property))
		op := strings.ToLower(strings.TrimSpace(cond.Condition))
		val := strings.TrimSpace(cond.Value)

		switch {
		case prop == "container" && op == "notequals":
			excluded := splitPipeOrCommaLower(val)
			excludeContainersFromCap(cap, excluded)

		case prop == "videocodec" && op == "notequals":
			excluded := splitPipeOrCommaLower(val)
			excludeVideoCodecsFromCap(cap, normContainers, excluded)

		case prop == "audiocodec" && op == "notequals":
			excluded := splitPipeOrCommaLower(val)
			excludeAudioCodecsFromCap(cap, normContainers, excluded)

		default:
			if len(normContainers) == 0 || len(cap.Containers) == 0 || containerListOverlaps(cp.Container, cap.Containers) {
				applyGlobalCodecCondition(cap, cond, denials)
			}
		}
	}
}

func containerListOverlaps(csv string, active []string) bool {
	for _, tok := range strings.FieldsFunc(csv, func(r rune) bool { return r == ',' || r == '|' }) {
		nc := normalizeEmbyContainer(tok)
		if nc == "" {
			continue
		}
		if nc == "*" {
			return true
		}
		for _, a := range active {
			if normalizeEmbyContainer(a) == nc {
				return true
			}
		}
	}
	return false
}

func splitPipeOrCommaLower(raw string) []string {
	var out []string
	for _, tok := range strings.FieldsFunc(raw, func(r rune) bool { return r == '|' || r == ',' }) {
		if s := strings.ToLower(strings.TrimSpace(tok)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func excludeContainersFromCap(cap *playback.ClientCapability, excluded []string) {
	if len(excluded) == 0 {
		return
	}
	isExcluded := func(c string) bool {
		nc := normalizeEmbyContainer(c)
		for _, ex := range excluded {
			if normalizeEmbyContainer(ex) == nc {
				return true
			}
		}
		return false
	}
	filtered := cap.Containers[:0]
	for _, c := range cap.Containers {
		if !isExcluded(c) {
			filtered = append(filtered, c)
		}
	}
	cap.Containers = filtered

	keptProfiles := cap.DirectPlayProfiles[:0]
	for _, prof := range cap.DirectPlayProfiles {
		keptCont := prof.Containers[:0]
		for _, c := range prof.Containers {
			if !isExcluded(c) {
				keptCont = append(keptCont, c)
			}
		}
		prof.Containers = keptCont
		if len(prof.Containers) > 0 {
			keptProfiles = append(keptProfiles, prof)
		}
	}
	cap.DirectPlayProfiles = keptProfiles
}

func excludeVideoCodecsFromCap(cap *playback.ClientCapability, scopeContainers, excluded []string) {
	if len(excluded) == 0 {
		return
	}
	isExcluded := func(c string) bool {
		nc := normalizeEmbyCodec(c)
		for _, ex := range excluded {
			if normalizeEmbyCodec(ex) == nc {
				return true
			}
		}
		return false
	}
	if len(scopeContainers) == 0 {
		filtered := cap.VideoCodecs[:0]
		for _, c := range cap.VideoCodecs {
			if !isExcluded(c) {
				filtered = append(filtered, c)
			}
		}
		cap.VideoCodecs = filtered

		filteredTC := cap.TranscodeVideoCodecs[:0]
		for _, c := range cap.TranscodeVideoCodecs {
			if !isExcluded(c) {
				filteredTC = append(filteredTC, c)
			}
		}
		cap.TranscodeVideoCodecs = filteredTC
	}
	for i := range cap.DirectPlayProfiles {
		if len(scopeContainers) > 0 && !profileHasAnyContainer(cap.DirectPlayProfiles[i].Containers, scopeContainers) {
			continue
		}
		kept := cap.DirectPlayProfiles[i].VideoCodecs[:0]
		for _, c := range cap.DirectPlayProfiles[i].VideoCodecs {
			if !isExcluded(c) {
				kept = append(kept, c)
			}
		}
		cap.DirectPlayProfiles[i].VideoCodecs = kept
	}
}

func excludeAudioCodecsFromCap(cap *playback.ClientCapability, scopeContainers, excluded []string) {
	if len(excluded) == 0 {
		return
	}
	isExcluded := func(c string) bool {
		nc := normalizeEmbyCodec(c)
		for _, ex := range excluded {
			if normalizeEmbyCodec(ex) == nc {
				return true
			}
		}
		return false
	}
	if len(scopeContainers) == 0 {
		filtered := cap.AudioCodecs[:0]
		for _, c := range cap.AudioCodecs {
			if !isExcluded(c) {
				filtered = append(filtered, c)
			}
		}
		cap.AudioCodecs = filtered

		filteredTC := cap.TranscodeAudioCodecs[:0]
		for _, c := range cap.TranscodeAudioCodecs {
			if !isExcluded(c) {
				filteredTC = append(filteredTC, c)
			}
		}
		cap.TranscodeAudioCodecs = filteredTC
	}
	for i := range cap.DirectPlayProfiles {
		if len(scopeContainers) > 0 && !profileHasAnyContainer(cap.DirectPlayProfiles[i].Containers, scopeContainers) {
			continue
		}
		kept := cap.DirectPlayProfiles[i].AudioCodecs[:0]
		for _, c := range cap.DirectPlayProfiles[i].AudioCodecs {
			if !isExcluded(c) {
				kept = append(kept, c)
			}
		}
		cap.DirectPlayProfiles[i].AudioCodecs = kept
	}
}

func profileHasAnyContainer(profContainers, scopeContainers []string) bool {
	for _, pc := range profContainers {
		npc := normalizeEmbyContainer(pc)
		for _, sc := range scopeContainers {
			if npc == sc {
				return true
			}
		}
	}
	return false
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
				if v := parsePositiveInt(tok); v == 8 && (dst.MaxAudioChannels == 0 || dst.MaxAudioChannels > 6) {
					dst.MaxAudioChannels = 6
				}
			}
		}
	case "videobitdepth":
		if op == "notequals" {
			if excludesBitDepth10(val) {
				denials.deny10Bit = true
				if dst.MaxBitDepth == 0 || dst.MaxBitDepth > 8 {
					dst.MaxBitDepth = 8
				}
			}
			return
		}
		bd := parseConditionMaxInt(op, val)
		if bd > 0 {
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
			} else if strings.TrimSpace(val) != "" {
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
	case "isinterlaced":
		// Progressive-only enforcement is handled by playback.Plan (interlaced video
		// always transcodes); parse cleanly without short-circuiting.
	case "videorangetype":
		applyVideoRangeCondition(&dst.SupportsHDR, &dst.SupportsDV, op, val, denials)
	}
}

func applyGlobalCodecCondition(cap *playback.ClientCapability, cond embyProfileCondition, denials *codecDenials) {
	prop := strings.ToLower(strings.TrimSpace(cond.Property))
	op := strings.ToLower(strings.TrimSpace(cond.Condition))
	val := strings.TrimSpace(cond.Value)
	switch prop {
	case "width":
		if w := parseConditionUpperBound(op, val); w > 0 && (cap.MaxWidth == 0 || w < cap.MaxWidth) {
			cap.MaxWidth = w
		}
	case "height":
		if h := parseConditionUpperBound(op, val); h > 0 && (cap.MaxHeight == 0 || h < cap.MaxHeight) {
			cap.MaxHeight = h
		}
	case "audiochannels":
		if ch := parseConditionUpperBound(op, val); ch > 0 && (cap.MaxAudioChannels == 0 || ch < cap.MaxAudioChannels) {
			cap.MaxAudioChannels = ch
		} else if op == "notequals" {
			for _, tok := range splitPipeOrCommaLower(val) {
				if v := parsePositiveInt(tok); v == 8 && (cap.MaxAudioChannels == 0 || cap.MaxAudioChannels > 6) {
					cap.MaxAudioChannels = 6
				}
			}
		}
	case "videobitdepth":
		if op == "notequals" {
			if excludesBitDepth10(val) {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
			return
		}
		if bd := parseConditionMaxInt(op, val); bd > 0 {
			if bd >= 10 && !denials.deny10Bit {
				cap.Supports10Bit = true
			} else if bd < 10 {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
		}
	case "videolevel":
		if maxW, maxH, ok := parseVideoLevelResolutionCeiling("h264", op, val); ok {
			if maxW > 0 && (cap.MaxWidth == 0 || maxW < cap.MaxWidth) {
				cap.MaxWidth = maxW
			}
			if maxH > 0 && (cap.MaxHeight == 0 || maxH < cap.MaxHeight) {
				cap.MaxHeight = maxH
			}
		}
	case "videoprofile":
		switch op {
		case "equals", "equalsany":
			if profileListAllows10Bit(val) && !denials.deny10Bit {
				cap.Supports10Bit = true
			} else if strings.TrimSpace(val) != "" {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
		case "notequals":
			if profileListAllows10Bit(val) {
				denials.deny10Bit = true
				cap.Supports10Bit = false
			}
		}
	case "videobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			cap.MaxBitrateBPS = minPositiveInt64(cap.MaxBitrateBPS, bps)
		}
	case "audiobitrate":
		if bps := parseConditionUpperBoundInt64(op, val); bps > 0 {
			if ch := audioChannelsForBitrate(bps); ch > 0 && (cap.MaxAudioChannels == 0 || ch < cap.MaxAudioChannels) {
				cap.MaxAudioChannels = ch
			}
		}
	case "isinterlaced":
		// Progressive-only enforcement is handled by playback.Plan.
	case "videorangetype":
		applyVideoRangeCondition(&cap.SupportsHDR, &cap.SupportsDV, op, val, denials)
	}
}

func applyVideoRangeCondition(supportsHDR, supportsDV *bool, op, val string, denials *codecDenials) {
	if op == "notequals" {
		for _, tok := range strings.FieldsFunc(strings.ToUpper(val), func(r rune) bool { return r == '|' || r == ',' }) {
			t := strings.TrimSpace(tok)
			if t == "" {
				continue
			}
			isDV := strings.Contains(t, "DOVI") || strings.Contains(t, "DOLBY")
			if isDV {
				*supportsDV = false
				denials.denyDV = true
				continue
			}
			if strings.Contains(t, "HDR") || strings.Contains(t, "HLG") || strings.Contains(t, "PQ") {
				*supportsHDR = false
				denials.denyHDR = true
			}
		}
		return
	}
	upper := strings.ToUpper(val)
	if (strings.Contains(upper, "HDR") || strings.Contains(upper, "HLG") || strings.Contains(upper, "PQ")) && !denials.denyHDR {
		*supportsHDR = true
	}
	if (strings.Contains(upper, "DOVI") || strings.Contains(upper, "DOLBY")) && !denials.denyDV {
		*supportsDV = true
	}
}

func excludesBitDepth10(val string) bool {
	for _, tok := range splitPipeOrCommaLower(val) {
		if parsePositiveInt(tok) >= 10 {
			return true
		}
	}
	return false
}

func profileListAllows10Bit(val string) bool {
	for _, tok := range splitPipeOrCommaLower(val) {
		if strings.Contains(tok, "10") || strings.Contains(tok, "rext") || tok == "profile 1" || tok == "profile 2" {
			return true
		}
	}
	return false
}

func audioChannelsForBitrate(bps int64) int {
	switch {
	case bps <= 192_000:
		return 2
	case bps <= 384_000:
		return 6
	default:
		return 0
	}
}

func parseVideoLevelResolutionCeiling(codec, op, val string) (maxW, maxH int, ok bool) {
	if op != "lessthanequal" && op != "lessthan" && op != "equals" && op != "equalsany" {
		return 0, 0, false
	}
	maxLvl := 0
	for _, tok := range strings.FieldsFunc(val, func(r rune) bool { return r == '|' || r == ',' }) {
		lvl := parseVideoLevelInt(codec, strings.TrimSpace(tok))
		if lvl > maxLvl {
			maxLvl = lvl
		}
	}
	if maxLvl <= 0 {
		return 0, 0, false
	}
	if op == "lessthan" && maxLvl > 1 {
		maxLvl--
	}

	switch normalizeEmbyCodec(codec) {
	case "hevc":
		switch {
		case maxLvl <= 93:
			return 1280, 720, true
		case maxLvl <= 123:
			return 1920, 1080, true
		case maxLvl <= 153:
			return 3840, 2160, true
		default:
			return 0, 0, false
		}
	default: // h264 and generic
		switch {
		case maxLvl <= 30:
			return 720, 576, true
		case maxLvl <= 31:
			return 1280, 720, true
		case maxLvl <= 42:
			return 1920, 1080, true
		case maxLvl <= 52:
			return 3840, 2160, true
		default:
			return 0, 0, false
		}
	}
}

func parseVideoLevelInt(codec, raw string) int {
	if raw == "" {
		return 0
	}
	if strings.Contains(raw, ".") {
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil || f <= 0 {
			return 0
		}
		if normalizeEmbyCodec(codec) == "hevc" {
			return int(f*30 + 0.5)
		}
		return int(f*10 + 0.5)
	}
	return parsePositiveInt(raw)
}

func parseConditionUpperBound(op, val string) int {
	switch op {
	case "lessthanequal":
		return parsePositiveInt(val)
	case "lessthan":
		if v := parsePositiveInt(val); v > 1 {
			return v - 1
		}
		return 0
	default:
		return 0
	}
}

func parseConditionUpperBoundInt64(op, val string) int64 {
	if op != "lessthanequal" && op != "lessthan" {
		return 0
	}
	v, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	if op == "lessthan" && v > 1 {
		return v - 1
	}
	return v
}

func parseConditionMaxInt(op, val string) int {
	switch op {
	case "lessthanequal":
		return parsePositiveInt(val)
	case "lessthan":
		if v := parsePositiveInt(val); v > 1 {
			return v - 1
		}
		return 0
	case "equals", "equalsany":
		maxVal := 0
		for _, part := range strings.Split(val, "|") {
			if v := parsePositiveInt(strings.TrimSpace(part)); v > maxVal {
				maxVal = v
			}
		}
		return maxVal
	default:
		return 0
	}
}
