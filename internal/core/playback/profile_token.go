package playback

import (
	"fmt"
	"strconv"
	"strings"
)

// ProfileSpec captures all execution-relevant transcode parameters encoded in
// a stateless, URL-safe canonical ProfileHash token. Any node in a multi-node
// cluster can decode this specification directly from the URL path segment
// with zero node-local state and zero database round trips.
type ProfileSpec struct {
	Label            string
	VideoCodec       string
	AudioCodec       string
	TargetWidth      int
	TargetHeight     int
	VideoBitrateBPS  int64
	AudioChannels    int
	TargetBitDepth   int
	ToneMapSDR       bool
	SelectedAudioIdx int // -1 if no audio track selected
	BurnSubtitleIdx  int // -1 if no subtitle burn-in
}

// RungLabel extracts the canonical height/mode prefix for a ladder rung name
// (e.g. "1080p-8m" -> "1080p", "480p-1500k" -> "480p", "hybrid" -> "hybrid").
func RungLabel(name string, height int) string {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "hybrid" {
		return "hybrid"
	}
	if head, _, ok := strings.Cut(s, "-"); ok {
		s = head
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	if height > 0 {
		return fmt.Sprintf("%dp", height)
	}
	return "custom"
}

// VideoProfile captures the strongly typed video-only parameters of a
// canonical video ProfileHash token.
type VideoProfile struct {
	Label           string
	VideoCodec      string
	TargetWidth     int
	TargetHeight    int
	VideoBitrateBPS int64
	TargetBitDepth  int
	ToneMapSDR      bool
	BurnSubtitleIdx int // -1 if no subtitle burn-in
}

// ToSpec converts a typed VideoProfile into a video-only ProfileSpec.
func (v VideoProfile) ToSpec() ProfileSpec {
	return ProfileSpec{
		Label:            v.Label,
		VideoCodec:       v.VideoCodec,
		TargetWidth:      v.TargetWidth,
		TargetHeight:     v.TargetHeight,
		VideoBitrateBPS:  v.VideoBitrateBPS,
		TargetBitDepth:   v.TargetBitDepth,
		ToneMapSDR:       v.ToneMapSDR,
		SelectedAudioIdx: -1,
		BurnSubtitleIdx:  v.BurnSubtitleIdx,
	}
}

// Encode serializes v into a canonical video-only ProfileHash token.
func (v VideoProfile) Encode() string {
	return EncodeVideoProfileToken(v.ToSpec())
}

// AudioProfile captures the strongly typed audio-only parameters of a
// canonical audio ProfileHash token (`audio-<acodec>-c<ch>-a<idx|n>`).
type AudioProfile struct {
	AudioCodec       string
	AudioChannels    int
	SelectedAudioIdx int // -1 if no audio track selected
}

// ToSpec converts a typed AudioProfile into an audio-only ProfileSpec.
func (a AudioProfile) ToSpec() ProfileSpec {
	return ProfileSpec{
		Label:            "audio",
		AudioCodec:       a.AudioCodec,
		AudioChannels:    a.AudioChannels,
		TargetBitDepth:   8,
		SelectedAudioIdx: a.SelectedAudioIdx,
		BurnSubtitleIdx:  -1,
	}
}

// Encode serializes a into a canonical compact audio ProfileHash token.
func (a AudioProfile) Encode() string {
	return EncodeAudioProfileToken(a.AudioCodec, a.AudioChannels, a.SelectedAudioIdx)
}

// DecodeVideoProfileToken decodes a canonical token carrying video encoding
// parameters (rejecting audio-only tokens).
func DecodeVideoProfileToken(token string) (VideoProfile, bool) {
	spec, ok := DecodeProfileToken(token)
	if !ok || spec.VideoCodec == "" {
		return VideoProfile{}, false
	}
	return VideoProfile{
		Label:           spec.Label,
		VideoCodec:      spec.VideoCodec,
		TargetWidth:     spec.TargetWidth,
		TargetHeight:    spec.TargetHeight,
		VideoBitrateBPS: spec.VideoBitrateBPS,
		TargetBitDepth:  spec.TargetBitDepth,
		ToneMapSDR:      spec.ToneMapSDR,
		BurnSubtitleIdx: spec.BurnSubtitleIdx,
	}, true
}

// DecodeAudioProfileToken decodes a canonical token carrying audio encoding
// parameters (compact `audio-...` or hybrid token with AudioCodec set).
func DecodeAudioProfileToken(token string) (AudioProfile, bool) {
	spec, ok := DecodeProfileToken(token)
	if !ok || spec.AudioCodec == "" {
		return AudioProfile{}, false
	}
	return AudioProfile{
		AudioCodec:       spec.AudioCodec,
		AudioChannels:    spec.AudioChannels,
		SelectedAudioIdx: spec.SelectedAudioIdx,
	}, true
}

// IsVideoOnly reports whether spec describes a video-only rung with no embedded
// audio track parameters.
func (s ProfileSpec) IsVideoOnly() bool {
	return s.VideoCodec != "" && s.AudioCodec == "" && s.SelectedAudioIdx < 0
}

// IsAudioOnly reports whether spec describes an audio-only transcode profile
// with no video encoding parameters.
func (s ProfileSpec) IsAudioOnly() bool {
	return s.VideoCodec == "" && s.AudioCodec != "" &&
		s.TargetWidth == 0 && s.TargetHeight == 0 && s.VideoBitrateBPS == 0
}

// EncodeVideoProfileToken deterministically encodes the video-only parameters
// of spec into a canonical ProfileHash token with AudioCodec="none",
// AudioChannels=0, and SelectedAudioIdx=-1 so sessions choosing different audio
// tracks share the exact same video ProfileHash and segcache keys.
func EncodeVideoProfileToken(spec ProfileSpec) string {
	spec.AudioCodec = ""
	spec.AudioChannels = 0
	spec.SelectedAudioIdx = -1
	return EncodeProfileToken(spec)
}

// EncodeAudioProfileToken deterministically encodes an audio-only transcode
// profile token:
//
//	audio-<acodec>-c<ch>-a<idx|n>
//
// Example: "audio-aac-c2-a1", "audio-opus-c6-an".
func EncodeAudioProfileToken(audioCodec string, channels int, audioIdx int) string {
	acodec := sanitizeTokenCodec(normalize(audioCodec))
	if acodec == "" {
		acodec = "aac"
	}
	ch := max(0, channels)
	aPart := "an"
	if audioIdx >= 0 {
		aPart = "a" + strconv.Itoa(audioIdx)
	}
	return fmt.Sprintf("audio-%s-c%d-%s", acodec, ch, aPart)
}

// EncodeProfileToken deterministically encodes spec into a compact, URL-safe
// ([a-z0-9-]) self-describing ProfileHash token:
//
//	<label>-<vcodec>-<acodec>-<W>x<H>-b<kbps>-c<ch>-d<bd>-tm<0|1>-a<idx|n>-s<idx|n>
//
// Example: "1080p-h264-aac-1920x800-b8000-c2-d8-tm1-a1-sn".
func EncodeProfileToken(spec ProfileSpec) string {
	label := RungLabel(spec.Label, spec.TargetHeight)

	vcodec := sanitizeTokenCodec(normalize(spec.VideoCodec))
	if vcodec == "" {
		vcodec = "none"
	}
	acodec := sanitizeTokenCodec(normalize(spec.AudioCodec))
	if acodec == "" {
		acodec = "none"
	}

	w := max(0, spec.TargetWidth)
	h := max(0, spec.TargetHeight)

	var kbps int64
	if spec.VideoBitrateBPS > 0 {
		kbps = (spec.VideoBitrateBPS + 500) / 1000
		if kbps == 0 {
			kbps = 1
		}
	}

	ch := max(0, spec.AudioChannels)
	bd := spec.TargetBitDepth
	if bd <= 0 {
		bd = 8
	}

	tm := "tm0"
	if spec.ToneMapSDR {
		tm = "tm1"
	}

	aPart := "an"
	if spec.SelectedAudioIdx >= 0 {
		aPart = "a" + strconv.Itoa(spec.SelectedAudioIdx)
	}

	sPart := "sn"
	if spec.BurnSubtitleIdx >= 0 {
		sPart = "s" + strconv.Itoa(spec.BurnSubtitleIdx)
	}

	return fmt.Sprintf("%s-%s-%s-%dx%d-b%d-c%d-d%d-%s-%s-%s",
		label, vcodec, acodec, w, h, kbps, ch, bd, tm, aPart, sPart)
}

// DecodeProfileToken parses a canonical self-describing ProfileHash token
// produced by EncodeProfileToken, EncodeVideoProfileToken, or
// EncodeAudioProfileToken. Returns (ProfileSpec{}, false) if token is not a
// valid canonical profile token.
func DecodeProfileToken(token string) (ProfileSpec, bool) {
	if len(token) == 0 || len(token) > 128 {
		return ProfileSpec{}, false
	}
	parts := strings.Split(token, "-")
	if len(parts) == 4 && parts[0] == "audio" {
		return decodeCompactAudioProfileToken(parts)
	}
	if len(parts) != 10 {
		return ProfileSpec{}, false
	}

	label := parts[0]
	if !isAlphaNumLower(label) {
		return ProfileSpec{}, false
	}

	vcodec := parts[1]
	switch vcodec {
	case "none":
		vcodec = ""
	case "h264", "hevc", "av1", "vp9":
	default:
		return ProfileSpec{}, false
	}

	acodec := parts[2]
	switch acodec {
	case "none":
		acodec = ""
	case "aac", "opus", "copy":
	default:
		return ProfileSpec{}, false
	}

	wStr, hStr, ok := strings.Cut(parts[3], "x")
	if !ok {
		return ProfileSpec{}, false
	}
	w, err := strconv.Atoi(wStr)
	if err != nil || w < 0 || w > 8192 || w%2 != 0 {
		return ProfileSpec{}, false
	}
	h, err := strconv.Atoi(hStr)
	if err != nil || h < 0 || h > 8192 || h%2 != 0 {
		return ProfileSpec{}, false
	}
	if (w == 0) != (h == 0) {
		return ProfileSpec{}, false
	}

	bRaw, ok := strings.CutPrefix(parts[4], "b")
	if !ok || bRaw == "" {
		return ProfileSpec{}, false
	}
	kbps, err := strconv.ParseInt(bRaw, 10, 64)
	if err != nil || kbps < 0 || kbps > 200_000 || (kbps > 0 && kbps < 64) {
		return ProfileSpec{}, false
	}

	cRaw, ok := strings.CutPrefix(parts[5], "c")
	if !ok || cRaw == "" {
		return ProfileSpec{}, false
	}
	ch, err := strconv.Atoi(cRaw)
	if err != nil || ch < 0 || ch > 8 {
		return ProfileSpec{}, false
	}

	dRaw, ok := strings.CutPrefix(parts[6], "d")
	if !ok || dRaw == "" {
		return ProfileSpec{}, false
	}
	bd, err := strconv.Atoi(dRaw)
	if err != nil || (bd != 8 && bd != 10) {
		return ProfileSpec{}, false
	}
	if vcodec == "h264" && bd != 8 {
		return ProfileSpec{}, false
	}

	var toneMap bool
	switch parts[7] {
	case "tm0":
		toneMap = false
	case "tm1":
		toneMap = true
	default:
		return ProfileSpec{}, false
	}

	audioIdx := -1
	if parts[8] != "an" {
		aRaw, ok := strings.CutPrefix(parts[8], "a")
		if !ok || aRaw == "" {
			return ProfileSpec{}, false
		}
		v, err := strconv.Atoi(aRaw)
		if err != nil || v < 0 || v > 4095 {
			return ProfileSpec{}, false
		}
		audioIdx = v
	}

	subIdx := -1
	if parts[9] != "sn" {
		sRaw, ok := strings.CutPrefix(parts[9], "s")
		if !ok || sRaw == "" {
			return ProfileSpec{}, false
		}
		v, err := strconv.Atoi(sRaw)
		if err != nil || v < 0 || v > 4095 {
			return ProfileSpec{}, false
		}
		subIdx = v
	}

	return ProfileSpec{
		Label:            label,
		VideoCodec:       vcodec,
		AudioCodec:       acodec,
		TargetWidth:      w,
		TargetHeight:     h,
		VideoBitrateBPS:  kbps * 1000,
		AudioChannels:    ch,
		TargetBitDepth:   bd,
		ToneMapSDR:       toneMap,
		SelectedAudioIdx: audioIdx,
		BurnSubtitleIdx:  subIdx,
	}, true
}

func decodeCompactAudioProfileToken(parts []string) (ProfileSpec, bool) {
	acodec := parts[1]
	switch acodec {
	case "aac", "opus", "copy":
	default:
		return ProfileSpec{}, false
	}
	cRaw, ok := strings.CutPrefix(parts[2], "c")
	if !ok || cRaw == "" {
		return ProfileSpec{}, false
	}
	ch, err := strconv.Atoi(cRaw)
	if err != nil || ch < 0 || ch > 8 {
		return ProfileSpec{}, false
	}
	audioIdx := -1
	if parts[3] != "an" {
		aRaw, ok := strings.CutPrefix(parts[3], "a")
		if !ok || aRaw == "" {
			return ProfileSpec{}, false
		}
		v, err := strconv.Atoi(aRaw)
		if err != nil || v < 0 || v > 4095 {
			return ProfileSpec{}, false
		}
		audioIdx = v
	}
	return ProfileSpec{
		Label:            "audio",
		VideoCodec:       "",
		AudioCodec:       acodec,
		TargetWidth:      0,
		TargetHeight:     0,
		VideoBitrateBPS:  0,
		AudioChannels:    ch,
		TargetBitDepth:   8,
		ToneMapSDR:       false,
		SelectedAudioIdx: audioIdx,
		BurnSubtitleIdx:  -1,
	}, true
}

func sanitizeTokenCodec(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isAlphaNumLower(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}
