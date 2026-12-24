// Package hls generates RFC 8216 / HLS v7 CMAF master, VOD natural-GOP,
// and fixed-grid playlists.
package hls

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

const (
	// DefaultGridDurationMS is the default deterministic fixed-grid segment
	// length in milliseconds for Tier 3 windowed transcodes (4.0s).
	DefaultGridDurationMS = cmaf.DefaultSegmentDurationMS

	// DefaultAudioGroupID is the HLS EXT-X-MEDIA GROUP-ID for demuxed audio renditions.
	DefaultAudioGroupID = "audio"

	// DefaultSubtitleGroupID is the HLS EXT-X-MEDIA GROUP-ID for external subtitle renditions.
	DefaultSubtitleGroupID = "subs"

	// DefaultBandwidthBPS is the fallback BANDWIDTH floor (bits/sec) when a
	// rendition does not advertise a measured bitrate.
	DefaultBandwidthBPS int64 = 1_000_000

	// MaxManifestBytes bounds the UTF-8 byte length of any emitted playlist.
	MaxManifestBytes = 2 * 1024 * 1024

	// MaxURLBytes bounds any individual URI reference inside a playlist.
	MaxURLBytes = 8192

	// MaxManifestSegments bounds the maximum number of media segments per VOD playlist.
	MaxManifestSegments = 16_384
)

var (
	// ErrInvalidManifest indicates malformed playlist inputs, non-positive
	// durations, invalid start offsets, or unsafe URI references.
	ErrInvalidManifest = errors.New("cmaf: invalid manifest")

	// ErrManifestLimit indicates that segment count or emitted playlist size
	// exceeded bounded resource caps.
	ErrManifestLimit = errors.New("cmaf: manifest exceeds resource limit")
)

// VideoRendition describes a video variant stream in an HLS v7 CMAF master playlist.
type VideoRendition struct {
	BandwidthBPS    int64
	Width           int
	Height          int
	FrameRate       float64
	Codec           string
	URI             string
	AudioGroupID    string // optional override; defaults to DefaultAudioGroupID when audio tracks exist
	SubtitleGroupID string // optional override; defaults to DefaultSubtitleGroupID when subtitles exist
}

// AudioRendition describes one demuxed audio rendition in an HLS v7 EXT-X-MEDIA audio group.
type AudioRendition struct {
	GroupID      string // optional; defaults to DefaultAudioGroupID
	Name         string
	Language     string
	Channels     int
	BandwidthBPS int64
	Codec        string
	Default      bool
	AutoSelect   bool
	URI          string
}

// SubtitleRendition describes one external subtitle rendition in an HLS v7 EXT-X-MEDIA subtitles group.
type SubtitleRendition struct {
	GroupID    string // optional; defaults to DefaultSubtitleGroupID
	Name       string
	Language   string
	Default    bool
	AutoSelect bool
	Forced     bool
	URI        string
}

// MasterPlaylistSpec defines the inputs for BuildMasterPlaylist.
type MasterPlaylistSpec struct {
	Video     VideoRendition
	Variants  []VideoRendition
	Audio     []AudioRendition
	Subtitles []SubtitleRendition
	BasePath  string
	Query     string
}

// BuildMasterPlaylist generates an RFC 8216 HLS v7 CMAF master playlist supporting
// demuxed video variants, multiple audio renditions, and external subtitle renditions.
func BuildMasterPlaylist(spec MasterPlaylistSpec) ([]byte, error) {
	variants := spec.Variants
	if len(variants) == 0 {
		variants = []VideoRendition{spec.Video}
	}
	cleanQuery := strings.TrimPrefix(strings.TrimSpace(spec.Query), "?")

	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")

	// Track per-group default index for audio renditions so each group has exactly
	// one DEFAULT=YES rendition per RFC 8216 Section 4.3.4.1.
	audioGroupDefault := make(map[string]int)
	for i, tr := range spec.Audio {
		gid := normalizeGroupID(tr.GroupID, DefaultAudioGroupID)
		if cur, exists := audioGroupDefault[gid]; !exists || (tr.Default && !spec.Audio[cur].Default) {
			audioGroupDefault[gid] = i
		}
	}

	usedAudioNames := make(map[string]int, len(spec.Audio))
	for i, tr := range spec.Audio {
		gid := normalizeGroupID(tr.GroupID, DefaultAudioGroupID)
		name := uniqueRenditionName(usedAudioNames, gid, tr.Name, "Audio", i)
		lang := normalizeLanguage(tr.Language)
		channels := tr.Channels
		if channels <= 0 {
			channels = 2
		}
		isDef := audioGroupDefault[gid] == i
		resolvedURI, err := resolveValidatedURI(tr.URI, fmt.Sprintf("audio-%d/main.m3u8", i), spec.BasePath, cleanQuery)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=%s,CHANNELS=\"%d\",URI=%q\n",
			gid, name, lang, boolToYesNo(isDef), boolToYesNo(isDef || tr.AutoSelect), channels, resolvedURI,
		)
	}

	// Subtitle renditions (external WebVTT / segmented subtitles).
	usedSubNames := make(map[string]int, len(spec.Subtitles))
	hasDefaultSub := make(map[string]bool)
	for i, sub := range spec.Subtitles {
		gid := normalizeGroupID(sub.GroupID, DefaultSubtitleGroupID)
		name := uniqueRenditionName(usedSubNames, gid, sub.Name, "Subtitle", i)
		lang := normalizeLanguage(sub.Language)
		isDef := sub.Default && !hasDefaultSub[gid]
		if isDef {
			hasDefaultSub[gid] = true
		}
		resolvedURI, err := resolveValidatedURI(sub.URI, fmt.Sprintf("sub-%d/main.m3u8", i), spec.BasePath, cleanQuery)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=%s,FORCED=%s,URI=%q\n",
			gid, name, lang, boolToYesNo(isDef), boolToYesNo(isDef || sub.AutoSelect || sub.Forced), boolToYesNo(sub.Forced), resolvedURI,
		)
	}

	// Video variant streams.
	for i, v := range variants {
		if v.Width < 0 || v.Height < 0 || (v.Width == 0) != (v.Height == 0) {
			return nil, ErrInvalidManifest
		}
		bw := v.BandwidthBPS
		if bw <= 0 {
			bw = DefaultBandwidthBPS
		}

		var audioGID, subGID string
		if len(spec.Audio) > 0 {
			audioGID = normalizeGroupID(v.AudioGroupID, normalizeGroupID(spec.Audio[0].GroupID, DefaultAudioGroupID))
		}
		if len(spec.Subtitles) > 0 {
			subGID = normalizeGroupID(v.SubtitleGroupID, normalizeGroupID(spec.Subtitles[0].GroupID, DefaultSubtitleGroupID))
		}

		attrs := make([]string, 0, 6)
		attrs = append(attrs, fmt.Sprintf("BANDWIDTH=%d", bw))
		if v.Width > 0 {
			attrs = append(attrs, fmt.Sprintf("RESOLUTION=%dx%d", v.Width, v.Height))
		}
		if v.FrameRate > 0 {
			attrs = append(attrs, fmt.Sprintf("FRAME-RATE=%.3f", v.FrameRate))
		}
		if codecs := buildMasterCodecList(v.Codec, spec.Audio, audioGID, audioGroupDefault); codecs != "" {
			attrs = append(attrs, fmt.Sprintf("CODECS=%q", codecs))
		}
		if audioGID != "" {
			attrs = append(attrs, fmt.Sprintf("AUDIO=%q", audioGID))
		}
		if subGID != "" {
			attrs = append(attrs, fmt.Sprintf("SUBTITLES=%q", subGID))
		}

		fallbackURI := "video/main.m3u8"
		if len(variants) > 1 {
			fallbackURI = fmt.Sprintf("video-%d/main.m3u8", i)
		}
		resolvedURI, err := resolveValidatedURI(v.URI, fallbackURI, spec.BasePath, cleanQuery)
		if err != nil {
			return nil, err
		}

		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:%s\n%s\n", strings.Join(attrs, ","), resolvedURI)
		if b.Len() > MaxManifestBytes {
			return nil, ErrManifestLimit
		}
	}

	return []byte(b.String()), nil
}

// NaturalGOPPlaylistSpec configures BuildNaturalGOPPlaylist for Tier 1 Pure-Go
// CMAF Remux and Tier 2 Demuxed Hybrid tracks.
type NaturalGOPPlaylistSpec struct {
	InitURI           string
	StartMS           int64
	Segments          []cmaf.SegmentSpec
	SegmentURI        func(index int, seg cmaf.SegmentSpec) string
	SegmentURIPrefix  string // optional zero-alloc URI template prefix (e.g. "seg/"); used when SegmentURI == nil
	SegmentURISuffix  string // optional zero-alloc URI template suffix (e.g. ".m4s?ticket=..."); validated once
	TargetDurationSec int
}

// BuildNaturalGOPPlaylist generates an HLS v7 CMAF VOD media playlist over
// natural keyframe-aligned segments (Tier 1 Remux / Tier 2 Hybrid video track).
func BuildNaturalGOPPlaylist(spec NaturalGOPPlaylistSpec) ([]byte, error) {
	useTemplate := spec.SegmentURI == nil
	if !ValidManifestURI(spec.InitURI) || len(spec.Segments) == 0 || spec.StartMS < 0 {
		return nil, ErrInvalidManifest
	}
	if len(spec.Segments) > MaxManifestSegments {
		return nil, ErrManifestLimit
	}
	if useTemplate && !validSegmentURITemplate(spec.SegmentURIPrefix, spec.SegmentURISuffix, len(spec.Segments)) {
		return nil, ErrInvalidManifest
	}

	var totalMS, maxDurMS int64
	for _, seg := range spec.Segments {
		durMS := seg.DurationMS()
		if durMS <= 0 {
			return nil, ErrInvalidManifest
		}
		totalMS += durMS
		if durMS > maxDurMS {
			maxDurMS = durMS
		}
	}
	if spec.StartMS >= totalMS {
		return nil, ErrInvalidManifest
	}

	targetSec := spec.TargetDurationSec
	computedTarget := int(max(int64(1), (maxDurMS+cmaf.MillisecondsPerSecond/2)/cmaf.MillisecondsPerSecond))
	if targetSec <= 0 {
		targetSec = computedTarget
	} else if targetSec < computedTarget {
		return nil, ErrInvalidManifest
	}

	return writeVODMediaPlaylist(vodMediaPlaylistConfig{
		targetDurationSec: targetSec,
		startMS:           spec.StartMS,
		initURI:           spec.InitURI,
		segments:          spec.Segments,
		segmentURI:        spec.SegmentURI,
		segURIPrefix:      spec.SegmentURIPrefix,
		segURISuffix:      spec.SegmentURISuffix,
	})
}

// FixedGridPlaylistSpec configures BuildFixedGridPlaylist for Tier 3 Windowed
// Deterministic Transcode manifests generated in 0ms purely from DurationMS.
type FixedGridPlaylistSpec struct {
	DurationMS        int64
	GridMS            int64
	StartMS           int64
	InitURI           string
	PerSegmentInitURI func(index int) string
	SegmentURI        func(index int, startMS, durMS int64) string
	SegmentURIPrefix  string // optional zero-alloc URI template prefix (e.g. "seg/"); used when SegmentURI == nil
	SegmentURISuffix  string // optional zero-alloc URI template suffix (e.g. ".m4s?ticket=..."); validated once
	Discontinuity     bool
}

// BuildFixedGridPlaylist generates a complete HLS v7 CMAF VOD media playlist
// deterministically from spec.DurationMS on a fixed grid (default 4,000 ms) in
// 0ms without probing keyframes or spawning FFmpeg.
func BuildFixedGridPlaylist(spec FixedGridPlaylistSpec) ([]byte, error) {
	useTemplate := spec.SegmentURI == nil
	if spec.DurationMS <= 0 || spec.StartMS < 0 || spec.StartMS >= spec.DurationMS {
		return nil, ErrInvalidManifest
	}
	if spec.PerSegmentInitURI == nil && !ValidManifestURI(spec.InitURI) {
		return nil, ErrInvalidManifest
	}

	schedule := cmaf.NewFixedGridSchedule(spec.DurationMS, spec.GridMS)
	count := int(schedule.Count())
	if count > MaxManifestSegments {
		return nil, ErrManifestLimit
	}
	if count <= 0 {
		return nil, ErrInvalidManifest
	}
	if useTemplate && !validSegmentURITemplate(spec.SegmentURIPrefix, spec.SegmentURISuffix, count) {
		return nil, ErrInvalidManifest
	}

	firstSeg, _ := schedule.SegmentAt(0)
	maxDurMS := firstSeg.DurationMS()
	if count > 1 {
		lastSeg, _ := schedule.SegmentAt(int64(count - 1))
		if d := lastSeg.DurationMS(); d > maxDurMS {
			maxDurMS = d
		}
	}
	targetSec := int(max(int64(1), (maxDurMS+cmaf.MillisecondsPerSecond/2)/cmaf.MillisecondsPerSecond))

	var segURIFn func(index int, seg cmaf.SegmentSpec) string
	if spec.SegmentURI != nil {
		segURIFn = func(index int, seg cmaf.SegmentSpec) string {
			return spec.SegmentURI(index, seg.StartMS, seg.DurationMS())
		}
	}
	return writeVODMediaPlaylist(vodMediaPlaylistConfig{
		targetDurationSec: targetSec,
		startMS:           spec.StartMS,
		initURI:           spec.InitURI,
		perSegmentInitURI: spec.PerSegmentInitURI,
		discontinuity:     spec.Discontinuity,
		fixedSchedule:     schedule,
		fixedCount:        count,
		segmentURI:        segURIFn,
		segURIPrefix:      spec.SegmentURIPrefix,
		segURISuffix:      spec.SegmentURISuffix,
	})
}

type vodMediaPlaylistConfig struct {
	targetDurationSec int
	startMS           int64
	initURI           string
	perSegmentInitURI func(index int) string
	discontinuity     bool
	segments          []cmaf.SegmentSpec
	fixedSchedule     cmaf.FixedGridSchedule
	fixedCount        int
	segmentURI        func(index int, seg cmaf.SegmentSpec) string
	segURIPrefix      string
	segURISuffix      string
}

func validSegmentURITemplate(prefix, suffix string, count int) bool {
	if prefix == "" && suffix == "" {
		return false
	}
	// Keep digit interpolation out of query/percent escapes so validating index 0
	// guarantees every index 0..count-1 produces a valid manifest URI.
	if strings.ContainsAny(prefix, "?%") {
		return false
	}
	if !ValidManifestURI(prefix + "0" + suffix) {
		return false
	}
	maxDigits := 1
	for n := max(0, count-1); n >= 10; n /= 10 {
		maxDigits++
	}
	return len(prefix)+maxDigits+len(suffix) <= MaxURLBytes
}

func writeVODMediaPlaylist(cfg vodMediaPlaylistConfig) ([]byte, error) {
	const (
		headerPrefix = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:"
		headerSuffix = "\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n"
		endList      = "#EXT-X-ENDLIST\n"
	)

	count := len(cfg.segments)
	useFixed := count == 0 && cfg.fixedCount > 0
	if useFixed {
		count = cfg.fixedCount
	}

	perSegEst := 56
	if cfg.segmentURI == nil {
		perSegEst = 24 + len(cfg.segURIPrefix) + len(cfg.segURISuffix)
	}
	if cfg.discontinuity {
		perSegEst += 22
	}
	if cfg.perSegmentInitURI != nil {
		perSegEst += 40
	}
	estCap := min(256+len(cfg.initURI)+count*perSegEst, MaxManifestBytes+1)
	buf := make([]byte, 0, estCap)

	buf = append(buf, headerPrefix...)
	buf = strconv.AppendInt(buf, int64(cfg.targetDurationSec), 10)
	buf = append(buf, headerSuffix...)
	if cfg.perSegmentInitURI == nil {
		buf = append(buf, "#EXT-X-MAP:URI="...)
		buf = strconv.AppendQuote(buf, cfg.initURI)
		buf = append(buf, '\n')
	}
	if cfg.startMS > 0 {
		buf = append(buf, "#EXT-X-START:TIME-OFFSET="...)
		buf = appendDurationMS(buf, cfg.startMS)
		buf = append(buf, ",PRECISE=YES\n"...)
	}

	for i := range count {
		var seg cmaf.SegmentSpec
		if useFixed {
			seg, _ = cfg.fixedSchedule.SegmentAt(int64(i))
		} else {
			seg = cfg.segments[i]
		}
		if cfg.discontinuity && i > 0 {
			buf = append(buf, "#EXT-X-DISCONTINUITY\n"...)
		}
		if cfg.perSegmentInitURI != nil {
			initURI := cfg.perSegmentInitURI(i)
			if !ValidManifestURI(initURI) {
				return nil, ErrInvalidManifest
			}
			buf = append(buf, "#EXT-X-MAP:URI="...)
			buf = strconv.AppendQuote(buf, initURI)
			buf = append(buf, '\n')
		}
		buf = append(buf, "#EXTINF:"...)
		buf = appendDurationMS(buf, seg.DurationMS())
		buf = append(buf, ",\n"...)
		if cfg.segmentURI != nil {
			segURI := cfg.segmentURI(i, seg)
			if !ValidManifestURI(segURI) {
				return nil, ErrInvalidManifest
			}
			buf = append(buf, segURI...)
		} else {
			buf = append(buf, cfg.segURIPrefix...)
			buf = strconv.AppendInt(buf, int64(i), 10)
			buf = append(buf, cfg.segURISuffix...)
		}
		buf = append(buf, '\n')
		if len(buf)+len(endList) > MaxManifestBytes {
			return nil, ErrManifestLimit
		}
	}
	buf = append(buf, endList...)
	return buf, nil
}

// TargetDurationSeconds computes the minimum valid RFC 8216 EXT-X-TARGETDURATION
// in whole seconds across segments (at least 1 when any positive segment exists).
func TargetDurationSeconds(segments []cmaf.SegmentSpec) int {
	var maxSec int64
	for _, seg := range segments {
		durMS := seg.DurationMS()
		if durMS <= 0 {
			continue
		}
		sec := max(int64(1), (durMS+cmaf.MillisecondsPerSecond/2)/cmaf.MillisecondsPerSecond)
		if sec > maxSec {
			maxSec = sec
		}
	}
	return int(maxSec)
}

func appendDurationMS(dst []byte, ms int64) []byte {
	if ms < 0 {
		ms = 0
	}
	sec := ms / cmaf.MillisecondsPerSecond
	rem := ms % cmaf.MillisecondsPerSecond
	dst = strconv.AppendInt(dst, sec, 10)
	return append(dst, '.', byte('0'+rem/100), byte('0'+(rem/10)%10), byte('0'+rem%10))
}

// FormatDurationMS formats a non-negative duration in milliseconds as
// fixed 3-decimal-place seconds (e.g. 4000 -> "4.000") for EXTINF / EXT-X-START.
func FormatDurationMS(ms int64) string {
	var tmp [24]byte
	return string(appendDurationMS(tmp[:0], ms))
}

// ValidManifestURI validates a path-relative or single-slash root-relative ASCII
// URI reference for safe inclusion in an HLS playlist.
func ValidManifestURI(value string) bool {
	if value == "" || len(value) > MaxURLBytes || strings.ContainsAny(value, "#\\\"<>^`{|}") {
		return false
	}
	for _, char := range value {
		if char <= 0x20 || char >= 0x7f {
			return false
		}
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil || parsed.Opaque != "" || parsed.Fragment != "" || parsed.Path == "" {
		return false
	}
	if !safeDecodedText(parsed.Path) || strings.ContainsAny(parsed.Path, "\\%:") || strings.Contains(parsed.Path, "//") {
		return false
	}
	for _, component := range strings.Split(parsed.Path, "/") {
		if component == "." || component == ".." {
			return false
		}
	}
	query, err := url.QueryUnescape(parsed.RawQuery)
	return err == nil && safeDecodedText(query)
}

func safeDecodedText(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, char := range value {
		if char < 0x20 || (char >= 0x7f && char <= 0x9f) || char == 0xfeff {
			return false
		}
	}
	return true
}

func normalizeGroupID(raw, fallback string) string {
	if gid := sanitizeQuotedAttr(raw); gid != "" {
		return gid
	}
	return fallback
}

func normalizeLanguage(raw string) string {
	if lang := strings.ToLower(sanitizeQuotedAttr(raw)); lang != "" {
		return lang
	}
	return "und"
}

func uniqueRenditionName(used map[string]int, gid, raw, fallbackPrefix string, idx int) string {
	name := sanitizeQuotedAttr(raw)
	if name == "" {
		name = fmt.Sprintf("%s %d", fallbackPrefix, idx+1)
	}
	key := gid + "\x00" + name
	used[key]++
	if used[key] > 1 {
		return fmt.Sprintf("%s (%d)", name, used[key])
	}
	return name
}

func resolveValidatedURI(rawURI, fallbackURI, basePath, cleanQuery string) (string, error) {
	uri := strings.TrimSpace(rawURI)
	if uri == "" {
		uri = fallbackURI
	}
	if basePath != "" && !strings.HasPrefix(uri, "/") {
		uri = basePath + uri
	}
	if cleanQuery != "" {
		if strings.Contains(uri, "?") {
			uri += "&" + cleanQuery
		} else {
			uri += "?" + cleanQuery
		}
	}
	if !ValidManifestURI(uri) {
		return "", ErrInvalidManifest
	}
	return uri, nil
}

func buildMasterCodecList(videoCodec string, audio []AudioRendition, audioGroupID string, groupDefaults map[string]int) string {
	var codecs []string
	seen := make(map[string]bool, len(audio)+1)
	add := func(c string) {
		c = sanitizeQuotedAttr(c)
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		codecs = append(codecs, c)
	}
	add(videoCodec)

	defaultIdx := -1
	if idx, ok := groupDefaults[audioGroupID]; ok {
		defaultIdx = idx
		add(audio[idx].Codec)
	}
	for i, tr := range audio {
		if i == defaultIdx || normalizeGroupID(tr.GroupID, DefaultAudioGroupID) != audioGroupID {
			continue
		}
		add(tr.Codec)
	}
	return strings.Join(codecs, ",")
}

func sanitizeQuotedAttr(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\r', '\n', '\x00':
			continue
		case '"':
			b.WriteByte('\'')
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func boolToYesNo(v bool) string {
	if v {
		return "YES"
	}
	return "NO"
}
