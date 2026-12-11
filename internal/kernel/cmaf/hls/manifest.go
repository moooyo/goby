// Package hls generates RFC 8216 / HLS v7 CMAF master, VOD natural-GOP,
// fixed-grid, and Low-Latency HLS playlists.
package hls

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

const (
	// DefaultGridDurationMS is the default deterministic fixed-grid segment
	// length in milliseconds for Tier 3 windowed transcodes (4.0s).
	DefaultGridDurationMS int64 = 4_000

	// DefaultLLHLSPartTargetMS is the default Low-Latency HLS partial segment
	// target duration in milliseconds (0.500s).
	DefaultLLHLSPartTargetMS int64 = 500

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
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	// Track per-group default index for audio renditions so each group has exactly
	// one DEFAULT=YES rendition per RFC 8216 Section 4.3.4.1.
	audioGroupDefault := make(map[string]int)
	for i, tr := range spec.Audio {
		gid := sanitizeQuotedAttr(tr.GroupID)
		if gid == "" {
			gid = DefaultAudioGroupID
		}
		if _, exists := audioGroupDefault[gid]; !exists {
			audioGroupDefault[gid] = i
		}
		if tr.Default {
			if cur := audioGroupDefault[gid]; !spec.Audio[cur].Default {
				audioGroupDefault[gid] = i
			}
		}
	}

	usedAudioNames := make(map[string]int, len(spec.Audio))
	for i, tr := range spec.Audio {
		gid := sanitizeQuotedAttr(tr.GroupID)
		if gid == "" {
			gid = DefaultAudioGroupID
		}
		name := sanitizeQuotedAttr(tr.Name)
		if name == "" {
			name = fmt.Sprintf("Audio %d", i+1)
		}
		nameKey := gid + "\x00" + name
		usedAudioNames[nameKey]++
		if usedAudioNames[nameKey] > 1 {
			name = fmt.Sprintf("%s (%d)", name, usedAudioNames[nameKey])
		}

		lang := strings.ToLower(sanitizeQuotedAttr(tr.Language))
		if lang == "" {
			lang = "und"
		}
		channels := tr.Channels
		if channels <= 0 {
			channels = 2
		}

		isDef := audioGroupDefault[gid] == i
		defVal := boolToYesNo(isDef)
		autoVal := boolToYesNo(isDef || tr.AutoSelect)

		rawURI := strings.TrimSpace(tr.URI)
		if rawURI == "" {
			rawURI = fmt.Sprintf("audio-%d/main.m3u8", i)
		}
		resolvedURI := resolveManifestURI(rawURI, spec.BasePath, cleanQuery)
		if !ValidManifestURI(resolvedURI) {
			return nil, ErrInvalidManifest
		}

		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=%s,CHANNELS=\"%d\",URI=%q\n",
			gid, name, lang, defVal, autoVal, channels, resolvedURI,
		)
	}

	// Subtitle renditions (external WebVTT / segmented subtitles).
	usedSubNames := make(map[string]int, len(spec.Subtitles))
	hasDefaultSub := make(map[string]bool)
	for i, sub := range spec.Subtitles {
		gid := sanitizeQuotedAttr(sub.GroupID)
		if gid == "" {
			gid = DefaultSubtitleGroupID
		}
		name := sanitizeQuotedAttr(sub.Name)
		if name == "" {
			name = fmt.Sprintf("Subtitle %d", i+1)
		}
		nameKey := gid + "\x00" + name
		usedSubNames[nameKey]++
		if usedSubNames[nameKey] > 1 {
			name = fmt.Sprintf("%s (%d)", name, usedSubNames[nameKey])
		}

		lang := strings.ToLower(sanitizeQuotedAttr(sub.Language))
		if lang == "" {
			lang = "und"
		}

		isDef := sub.Default && !hasDefaultSub[gid]
		if isDef {
			hasDefaultSub[gid] = true
		}
		defVal := boolToYesNo(isDef)
		autoVal := boolToYesNo(isDef || sub.AutoSelect || sub.Forced)
		forcedVal := boolToYesNo(sub.Forced)

		rawURI := strings.TrimSpace(sub.URI)
		if rawURI == "" {
			rawURI = fmt.Sprintf("sub-%d/main.m3u8", i)
		}
		resolvedURI := resolveManifestURI(rawURI, spec.BasePath, cleanQuery)
		if !ValidManifestURI(resolvedURI) {
			return nil, ErrInvalidManifest
		}

		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=%s,FORCED=%s,URI=%q\n",
			gid, name, lang, defVal, autoVal, forcedVal, resolvedURI,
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

		audioGID := sanitizeQuotedAttr(v.AudioGroupID)
		if audioGID == "" && len(spec.Audio) > 0 {
			audioGID = sanitizeQuotedAttr(spec.Audio[0].GroupID)
			if audioGID == "" {
				audioGID = DefaultAudioGroupID
			}
		}
		subGID := sanitizeQuotedAttr(v.SubtitleGroupID)
		if subGID == "" && len(spec.Subtitles) > 0 {
			subGID = sanitizeQuotedAttr(spec.Subtitles[0].GroupID)
			if subGID == "" {
				subGID = DefaultSubtitleGroupID
			}
		}

		var attrs []string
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
		if audioGID != "" && len(spec.Audio) > 0 {
			attrs = append(attrs, fmt.Sprintf("AUDIO=%q", audioGID))
		}
		if subGID != "" && len(spec.Subtitles) > 0 {
			attrs = append(attrs, fmt.Sprintf("SUBTITLES=%q", subGID))
		}

		rawURI := strings.TrimSpace(v.URI)
		if rawURI == "" {
			if len(variants) == 1 {
				rawURI = "video/main.m3u8"
			} else {
				rawURI = fmt.Sprintf("video-%d/main.m3u8", i)
			}
		}
		resolvedURI := resolveManifestURI(rawURI, spec.BasePath, cleanQuery)
		if !ValidManifestURI(resolvedURI) {
			return nil, ErrInvalidManifest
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
	TargetDurationSec int
}

// BuildNaturalGOPPlaylist generates an HLS v7 CMAF VOD media playlist over
// natural keyframe-aligned segments (Tier 1 Remux / Tier 2 Hybrid video track).
func BuildNaturalGOPPlaylist(spec NaturalGOPPlaylistSpec) ([]byte, error) {
	if !ValidManifestURI(spec.InitURI) || spec.SegmentURI == nil || len(spec.Segments) == 0 || spec.StartMS < 0 {
		return nil, ErrInvalidManifest
	}
	if len(spec.Segments) > MaxManifestSegments {
		return nil, ErrManifestLimit
	}

	segments := append([]cmaf.SegmentSpec(nil), spec.Segments...)
	var totalMS int64
	for _, seg := range segments {
		durMS := seg.DurationMS()
		if durMS <= 0 {
			return nil, ErrInvalidManifest
		}
		totalMS += durMS
	}
	if spec.StartMS >= totalMS {
		return nil, ErrInvalidManifest
	}

	targetSec := spec.TargetDurationSec
	computedTarget := TargetDurationSeconds(segments)
	if targetSec <= 0 {
		targetSec = computedTarget
	} else if targetSec < computedTarget {
		return nil, ErrInvalidManifest
	}

	var b strings.Builder
	b.Grow(256 + len(segments)*48)
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n", targetSec)
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", spec.InitURI)
	if spec.StartMS > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=%s,PRECISE=YES\n", FormatDurationMS(spec.StartMS))
	}

	const endList = "#EXT-X-ENDLIST\n"
	for i, seg := range segments {
		segURI := spec.SegmentURI(i, seg)
		if !ValidManifestURI(segURI) {
			return nil, ErrInvalidManifest
		}
		extinf := fmt.Sprintf("#EXTINF:%s,\n", FormatDurationMS(seg.DurationMS()))
		if len(extinf)+len(segURI)+1+len(endList) > MaxManifestBytes-b.Len() {
			return nil, ErrManifestLimit
		}
		b.WriteString(extinf)
		b.WriteString(segURI)
		b.WriteByte('\n')
	}
	b.WriteString(endList)
	return []byte(b.String()), nil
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
	Discontinuity     bool
}

// MinFixedGridTailMS is the minimum standalone duration of a trailing fixed-grid
// segment when at least one preceding segment exists. Sub-250ms container tails
// (common when AAC priming padding extends container duration slightly past the
// last video frame) are folded into the final segment so video-only playlists
// never advertise an empty frameless trailing segment.
const MinFixedGridTailMS int64 = 250

// FixedGridSegments computes deterministic fixed-grid cmaf.SegmentSpec entries covering
// [0, durationMS) with grid size gridMS (defaulting to DefaultGridDurationMS).
func FixedGridSegments(durationMS, gridMS int64) ([]cmaf.SegmentSpec, error) {
	if durationMS <= 0 {
		return nil, ErrInvalidManifest
	}
	if gridMS <= 0 {
		gridMS = DefaultGridDurationMS
	}
	count := (durationMS + gridMS - 1) / gridMS
	if count <= 0 || count > MaxManifestSegments {
		return nil, ErrManifestLimit
	}
	if count > 1 && durationMS-(count-1)*gridMS < MinFixedGridTailMS {
		count--
	}
	segs := make([]cmaf.SegmentSpec, count)
	for i := int64(0); i < count; i++ {
		start := i * gridMS
		end := min(start+gridMS, durationMS)
		if i == count-1 {
			end = durationMS
		}
		segs[i] = cmaf.SegmentSpec{StartMS: start, EndMS: end}
	}
	return segs, nil
}

// BuildFixedGridPlaylist generates a complete HLS v7 CMAF VOD media playlist
// deterministically from spec.DurationMS on a fixed grid (default 4,000 ms) in
// 0ms without probing keyframes or spawning FFmpeg.
func BuildFixedGridPlaylist(spec FixedGridPlaylistSpec) ([]byte, error) {
	if spec.DurationMS <= 0 || spec.StartMS < 0 || spec.StartMS >= spec.DurationMS || spec.SegmentURI == nil {
		return nil, ErrInvalidManifest
	}
	if spec.PerSegmentInitURI == nil && !ValidManifestURI(spec.InitURI) {
		return nil, ErrInvalidManifest
	}

	gridMS := spec.GridMS
	if gridMS <= 0 {
		gridMS = DefaultGridDurationMS
	}
	segments, err := FixedGridSegments(spec.DurationMS, gridMS)
	if err != nil {
		return nil, err
	}

	targetSec := TargetDurationSeconds(segments)

	var b strings.Builder
	b.Grow(256 + len(segments)*56)
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n", targetSec)
	if spec.PerSegmentInitURI == nil {
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", spec.InitURI)
	}
	if spec.StartMS > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=%s,PRECISE=YES\n", FormatDurationMS(spec.StartMS))
	}

	const endList = "#EXT-X-ENDLIST\n"
	for i, seg := range segments {
		durMS := seg.DurationMS()
		segURI := spec.SegmentURI(i, seg.StartMS, durMS)
		if !ValidManifestURI(segURI) {
			return nil, ErrInvalidManifest
		}
		var entry strings.Builder
		if spec.Discontinuity && i > 0 {
			entry.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if spec.PerSegmentInitURI != nil {
			initURI := spec.PerSegmentInitURI(i)
			if !ValidManifestURI(initURI) {
				return nil, ErrInvalidManifest
			}
			fmt.Fprintf(&entry, "#EXT-X-MAP:URI=%q\n", initURI)
		}
		fmt.Fprintf(&entry, "#EXTINF:%s,\n%s\n", FormatDurationMS(durMS), segURI)

		if entry.Len()+len(endList) > MaxManifestBytes-b.Len() {
			return nil, ErrManifestLimit
		}
		b.WriteString(entry.String())
	}
	b.WriteString(endList)
	return []byte(b.String()), nil
}

// LLHLSPartSpec describes one completed partial CMAF media segment (#EXT-X-PART).
type LLHLSPartSpec struct {
	DurationMS  int64
	URI         string
	Independent bool
}

// LLHLSSegmentSpec describes one parent segment slot in an LL-HLS playlist.
type LLHLSSegmentSpec struct {
	DurationMS int64
	URI        string
	Complete   bool
	Parts      []LLHLSPartSpec
}

// LLHLSPlaylistSpec configures BuildLLHLSPlaylist for RFC 8216bis / HLS v7+.
type LLHLSPlaylistSpec struct {
	InitURI           string
	TargetDurationSec int
	PartTargetMS      int64
	PartHoldBackMS    int64
	MediaSequence     int
	StartMS           int64
	Segments          []LLHLSSegmentSpec
	PreloadHintURI    string
	EndList           bool
}

// BuildLLHLSPlaylist generates a spec-compliant Low-Latency HLS (HLS v7+)
// media playlist emitting #EXT-X-SERVER-CONTROL, #EXT-X-PART-INF, #EXT-X-PART,
// finalized parent #EXTINF entries, and #EXT-X-PRELOAD-HINT.
func BuildLLHLSPlaylist(spec LLHLSPlaylistSpec) ([]byte, error) {
	if !ValidManifestURI(spec.InitURI) || spec.MediaSequence < 0 || spec.StartMS < 0 ||
		(len(spec.Segments) == 0 && spec.PreloadHintURI == "") ||
		(!spec.EndList && spec.PreloadHintURI != "" && !ValidManifestURI(spec.PreloadHintURI)) {
		return nil, ErrInvalidManifest
	}
	if len(spec.Segments) > MaxManifestSegments {
		return nil, ErrManifestLimit
	}

	partTargetMS := spec.PartTargetMS
	if partTargetMS <= 0 {
		partTargetMS = DefaultLLHLSPartTargetMS
	}
	var maxSegDurMS, maxPartDurMS int64
	for _, seg := range spec.Segments {
		var partSumMS int64
		for _, p := range seg.Parts {
			if p.DurationMS <= 0 || !ValidManifestURI(p.URI) {
				return nil, ErrInvalidManifest
			}
			partSumMS += p.DurationMS
			maxPartDurMS = max(maxPartDurMS, p.DurationMS)
		}
		if seg.Complete {
			if seg.DurationMS <= 0 || !ValidManifestURI(seg.URI) {
				return nil, ErrInvalidManifest
			}
			maxSegDurMS = max(maxSegDurMS, seg.DurationMS)
		} else {
			maxSegDurMS = max(maxSegDurMS, max(seg.DurationMS, partSumMS))
		}
	}
	partTargetMS = max(partTargetMS, maxPartDurMS)

	partHoldBackMS := spec.PartHoldBackMS
	if partHoldBackMS <= 0 {
		partHoldBackMS = partTargetMS * 3
	} else if partHoldBackMS < partTargetMS*2 {
		return nil, ErrInvalidManifest
	}

	computedTarget := max(1, int(roundedSecondsMS(maxSegDurMS)))
	targetSec := spec.TargetDurationSec
	if targetSec <= 0 {
		targetSec = computedTarget
	} else if targetSec < computedTarget {
		return nil, ErrInvalidManifest
	}

	var b strings.Builder
	b.Grow(384 + len(spec.Segments)*192)
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=%s\n#EXT-X-PART-INF:PART-TARGET=%s\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-MAP:URI=%q\n",
		targetSec, FormatDurationMS(partHoldBackMS), FormatDurationMS(partTargetMS), spec.MediaSequence, spec.InitURI)
	if spec.StartMS > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=%s,PRECISE=YES\n", FormatDurationMS(spec.StartMS))
	}

	const endList = "#EXT-X-ENDLIST\n"
	tail := ""
	if spec.EndList {
		tail = endList
	} else if spec.PreloadHintURI != "" {
		tail = fmt.Sprintf("#EXT-X-PRELOAD-HINT:TYPE=PART,URI=%q\n", spec.PreloadHintURI)
	}
	if b.Len()+len(tail) > MaxManifestBytes {
		return nil, ErrManifestLimit
	}
	for _, seg := range spec.Segments {
		for _, p := range seg.Parts {
			indep := ""
			if p.Independent {
				indep = ",INDEPENDENT=YES"
			}
			line := fmt.Sprintf("#EXT-X-PART:DURATION=%s,URI=%q%s\n", FormatDurationMS(p.DurationMS), p.URI, indep)
			if len(line)+len(tail) > MaxManifestBytes-b.Len() {
				return nil, ErrManifestLimit
			}
			b.WriteString(line)
		}
		if seg.Complete {
			entry := fmt.Sprintf("#EXTINF:%s,\n%s\n", FormatDurationMS(seg.DurationMS), seg.URI)
			if len(entry)+len(tail) > MaxManifestBytes-b.Len() {
				return nil, ErrManifestLimit
			}
			b.WriteString(entry)
		}
	}
	b.WriteString(tail)
	return []byte(b.String()), nil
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
		sec := roundedSecondsMS(durMS)
		if sec < 1 {
			sec = 1
		}
		if sec > maxSec {
			maxSec = sec
		}
	}
	return int(maxSec)
}

func roundedSecondsMS(ms int64) int64 {
	if ms <= 0 {
		return 0
	}
	sec := ms / cmaf.MillisecondsPerSecond
	if ms%cmaf.MillisecondsPerSecond >= cmaf.MillisecondsPerSecond/2 {
		sec++
	}
	return sec
}

// FormatDurationMS formats a non-negative duration in milliseconds as
// fixed 3-decimal-place seconds (e.g. 4000 -> "4.000") for EXTINF / EXT-X-START.
func FormatDurationMS(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	return fmt.Sprintf("%d.%03d", ms/cmaf.MillisecondsPerSecond, ms%cmaf.MillisecondsPerSecond)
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

func resolveManifestURI(rawURI, basePath, cleanQuery string) string {
	uri := rawURI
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
	return uri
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
		if i == defaultIdx {
			continue
		}
		gid := sanitizeQuotedAttr(tr.GroupID)
		if gid == "" {
			gid = DefaultAudioGroupID
		}
		if gid != audioGroupID {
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
