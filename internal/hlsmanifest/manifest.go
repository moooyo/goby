// Package hlsmanifest provides pure, stdlib-only RFC 8216 HLS playlist
// builders, URL/URI validators, target-duration helpers, generated-window
// VOD formatters, demuxed multi-audio master playlist builders, and segment
// URI rewriters with zero OS, database, HTTP, or transcode runtime coupling.
package hlsmanifest

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"unicode/utf8"
)

const (
	// TicksPerSecond matches Emby/100ns media tick resolution.
	TicksPerSecond int64 = 10_000_000

	// MaxManifestBytes bounds the complete UTF-8 byte length of any emitted playlist.
	MaxManifestBytes = 2 * 1024 * 1024

	// MaxURLBytes bounds any individual URI reference inside a playlist.
	MaxURLBytes = 8192

	// MaxSegments bounds the maximum number of media segments per VOD playlist.
	MaxSegments = 16_384

	// GeneratedWindowGraphQuery is the query parameter carrying the logical
	// generated-window graph identifier on segment and init URIs.
	GeneratedWindowGraphQuery = "GobyHlsWindowGraphId"
)

var (
	// ErrInvalid indicates malformed playlist inputs, non-contiguous timelines,
	// or unsafe URI references.
	ErrInvalid = errors.New("invalid HLS manifest")

	// ErrLimit indicates that segment count or emitted manifest size exceeded
	// bounded resource limits.
	ErrLimit = errors.New("HLS manifest exceeds its resource limit")
)

// Segment describes one contiguous media or subtitle segment on a timeline.
type Segment struct {
	Number        int
	StartTicks    int64
	DurationTicks int64
}

// Timeline describes a bounded, contiguous VOD segment sequence and its
// RFC 8216 EXT-X-TARGETDURATION in whole seconds.
type Timeline struct {
	TargetDuration int
	Segments       []Segment
}

// RoundedSegmentSeconds computes the RFC 8216 section 4.3.3.1 nearest-integer
// duration in seconds for durationTicks without overflow.
func RoundedSegmentSeconds(durationTicks int64) int64 {
	if durationTicks <= 0 {
		return 0
	}
	rounded := durationTicks / TicksPerSecond
	if durationTicks%TicksPerSecond >= TicksPerSecond/2 {
		rounded++
	}
	return rounded
}

// TargetDuration computes the minimum valid RFC 8216 EXT-X-TARGETDURATION
// across segments (at least 1 when any positive-duration segment is present,
// or 0 for an empty slice).
func TargetDuration(segments []Segment) int {
	var maxSec int64
	for _, seg := range segments {
		if seg.DurationTicks <= 0 {
			continue
		}
		sec := RoundedSegmentSeconds(seg.DurationTicks)
		if sec < 1 {
			sec = 1
		}
		if sec > maxSec {
			maxSec = sec
		}
	}
	return int(maxSec)
}

// FormatTicksDuration formats non-negative media ticks as fixed 7-decimal-place
// seconds suitable for EXTINF and EXT-X-START TIME-OFFSET tags.
func FormatTicksDuration(ticks int64) string {
	return fmt.Sprintf("%d.%07d", ticks/TicksPerSecond, ticks%TicksPerSecond)
}

// MasterPlaylist describes one authorized media playlist. URLs are ASCII URI
// references, so non-ASCII path characters must be percent-encoded. No codec or
// segment-independence claim is inferred from these arguments.
func MasterPlaylist(mediaURL string, bandwidth int64, width, height int) ([]byte, error) {
	if !ValidURL(mediaURL) || bandwidth <= 0 || width < 0 || height < 0 || (width == 0) != (height == 0) {
		return nil, ErrInvalid
	}
	var result strings.Builder
	result.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n")
	fmt.Fprintf(&result, "#EXT-X-STREAM-INF:BANDWIDTH=%d", bandwidth)
	if width > 0 {
		fmt.Fprintf(&result, ",RESOLUTION=%dx%d", width, height)
	}
	result.WriteByte('\n')
	result.WriteString(mediaURL)
	result.WriteByte('\n')
	return []byte(result.String()), nil
}

// VODPlaylist advertises the complete source timeline, even when playback
// starts later. The caller authorizes access and supplies token-bearing child
// URLs; this function neither authenticates nor performs I/O.
func VODPlaylist(timeline Timeline, startTicks int64, childURL func(Segment) string) ([]byte, error) {
	if childURL == nil || len(timeline.Segments) == 0 || timeline.TargetDuration <= 0 || startTicks < 0 {
		return nil, ErrInvalid
	}
	if len(timeline.Segments) > MaxSegments {
		return nil, ErrLimit
	}
	// A callback may retain the caller's timeline. Snapshot the bounded segment
	// list so callback-side changes cannot invalidate an already checked span.
	segments := append([]Segment(nil), timeline.Segments...)
	var total int64
	for number, segment := range segments {
		if segment.Number != number || segment.StartTicks != total || segment.DurationTicks <= 0 || segment.DurationTicks > math.MaxInt64-total {
			return nil, ErrInvalid
		}
		if RoundedSegmentSeconds(segment.DurationTicks) > int64(timeline.TargetDuration) {
			return nil, ErrInvalid
		}
		total += segment.DurationTicks
	}
	if startTicks >= total {
		return nil, ErrInvalid
	}
	var result strings.Builder
	fmt.Fprintf(&result, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", timeline.TargetDuration)
	if startTicks > 0 {
		// RFC 8216 section 4.3.5.2 defines PRECISE=YES as a request to omit
		// rendered samples before the offset, not an independent-GOP claim.
		fmt.Fprintf(&result, "#EXT-X-START:TIME-OFFSET=%d.%07d,PRECISE=YES\n", startTicks/TicksPerSecond, startTicks%TicksPerSecond)
	}
	const endList = "#EXT-X-ENDLIST\n"
	for _, segment := range segments {
		child := childURL(segment)
		if !ValidURL(child) {
			return nil, ErrInvalid
		}
		boundary := ""
		if segment.Number > 0 {
			// Each TS segment uses a fresh muxer and resets continuity
			// counters. RFC 8216 sections 3 and 4.3.2.3 require the playlist
			// to mark this discontinuity, independently of TS indicators.
			boundary = "#EXT-X-DISCONTINUITY\n"
		}
		duration := fmt.Sprintf("#EXTINF:%d.%07d,\n", segment.DurationTicks/TicksPerSecond, segment.DurationTicks%TicksPerSecond)
		if len(boundary)+len(duration)+len(child)+1+len(endList) > MaxManifestBytes-result.Len() {
			return nil, ErrLimit
		}
		result.WriteString(boundary)
		result.WriteString(duration)
		result.WriteString(child)
		result.WriteByte('\n')
	}
	result.WriteString(endList)
	return []byte(result.String()), nil
}

// SubtitleVODPlaylist renders a bounded RFC 8216 VOD WebVTT subtitle media
// playlist with optional per-segment discontinuity markers.
func SubtitleVODPlaylist(timeline Timeline, discontinuity bool, childURL func(Segment) string) ([]byte, error) {
	if childURL == nil || len(timeline.Segments) == 0 || timeline.TargetDuration <= 0 {
		return nil, ErrInvalid
	}
	if len(timeline.Segments) > MaxSegments {
		return nil, ErrLimit
	}
	segments := append([]Segment(nil), timeline.Segments...)
	var total int64
	for number, segment := range segments {
		if segment.Number != number || segment.StartTicks != total || segment.DurationTicks <= 0 || segment.DurationTicks > math.MaxInt64-total {
			return nil, ErrInvalid
		}
		total += segment.DurationTicks
	}
	var out strings.Builder
	fmt.Fprintf(&out, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", timeline.TargetDuration)
	const endList = "#EXT-X-ENDLIST\n"
	for _, segment := range segments {
		child := childURL(segment)
		if !ValidURL(child) {
			return nil, ErrInvalid
		}
		boundary := ""
		if discontinuity {
			boundary = "#EXT-X-DISCONTINUITY\n"
		}
		duration := fmt.Sprintf("#EXTINF:%d.%07d,\n", segment.DurationTicks/TicksPerSecond, segment.DurationTicks%TicksPerSecond)
		if len(boundary)+len(duration)+len(child)+1+len(endList) > MaxManifestBytes-out.Len() {
			return nil, ErrLimit
		}
		out.WriteString(boundary)
		out.WriteString(duration)
		out.WriteString(child)
		out.WriteByte('\n')
	}
	out.WriteString(endList)
	return []byte(out.String()), nil
}

// ValidURL accepts path-relative and single-slash root-relative URI references.
// It preserves original query bytes, including credentials. ASCII URI text
// avoids playlist whitespace, control characters, and Unicode normalization
// ambiguity; percent-encoded UTF-8 path components remain valid.
func ValidURL(value string) bool {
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
	// Reject encoded separators that reveal traversal after decoding, as well
	// as nested escapes that a proxy or handler could decode a second time.
	if !SafeDecodedText(parsed.Path) || strings.ContainsAny(parsed.Path, "\\%:") || strings.Contains(parsed.Path, "//") {
		return false
	}
	for _, component := range strings.Split(parsed.Path, "/") {
		if component == "." || component == ".." {
			return false
		}
	}
	query, err := url.QueryUnescape(parsed.RawQuery)
	return err == nil && SafeDecodedText(query)
}

// SafeDecodedText reports whether value is valid UTF-8 free of C0/C1 control
// characters and the Unicode BOM.
func SafeDecodedText(value string) bool {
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

// AppendQuery appends a pre-formatted query string (without leading '?') to
// uri using '?' or '&' as appropriate.
func AppendQuery(uri, cleanQuery string) string {
	if cleanQuery == "" {
		return uri
	}
	if strings.Contains(uri, "?") {
		return uri + "&" + cleanQuery
	}
	return uri + "?" + cleanQuery
}

// AppendQueryParam appends a single URL-escaped key=value parameter to rawURL.
func AppendQueryParam(rawURL, key, value string) string {
	return AppendQuery(rawURL, url.QueryEscape(key)+"="+url.QueryEscape(value))
}

// RewritePlaylistURIs rewrites every bare URI line and every quoted URI="..."
// attribute inside #EXT-X-MAP or #EXT-X-MEDIA tags in playlist using rewrite.
// Every rewritten URI is validated with ValidURL before emission.
func RewritePlaylistURIs(playlist string, rewrite func(uri string) (string, error)) (string, error) {
	if rewrite == nil {
		return "", ErrInvalid
	}
	trailingNewline := strings.HasSuffix(playlist, "\n")
	rawLines := strings.Split(strings.TrimSuffix(playlist, "\n"), "\n")
	var out strings.Builder
	out.Grow(len(playlist))
	for i, line := range rawLines {
		trimmed := strings.TrimSuffix(line, "\r")
		if trimmed == "" {
			out.WriteString(trimmed)
		} else if strings.HasPrefix(trimmed, "#") {
			rewritten, err := rewriteTagURIAttr(trimmed, rewrite)
			if err != nil {
				return "", err
			}
			out.WriteString(rewritten)
		} else {
			next, err := rewrite(trimmed)
			if err != nil {
				return "", err
			}
			if !ValidURL(next) {
				return "", ErrInvalid
			}
			out.WriteString(next)
		}
		if i < len(rawLines)-1 || trailingNewline {
			out.WriteByte('\n')
		}
		if out.Len() > MaxManifestBytes {
			return "", ErrLimit
		}
	}
	return out.String(), nil
}

func rewriteTagURIAttr(line string, rewrite func(uri string) (string, error)) (string, error) {
	if !strings.HasPrefix(line, "#EXT-X-MAP:") && !strings.HasPrefix(line, "#EXT-X-MEDIA:") {
		return line, nil
	}
	const needle = `URI="`
	idx := strings.Index(line, needle)
	if idx < 0 {
		return line, nil
	}
	valStart := idx + len(needle)
	endRel := strings.IndexByte(line[valStart:], '"')
	if endRel < 0 {
		return "", ErrInvalid
	}
	valEnd := valStart + endRel
	next, err := rewrite(line[valStart:valEnd])
	if err != nil {
		return "", err
	}
	if !ValidURL(next) {
		return "", ErrInvalid
	}
	return line[:valStart] + next + line[valEnd:], nil
}
