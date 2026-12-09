package hlsmanifest

import (
	"fmt"
	"strings"
)

const (
	// DefaultAudioGroupID is the HLS EXT-X-MEDIA GROUP-ID for demuxed audio tracks.
	DefaultAudioGroupID = "audio"

	// DefaultBandwidth is the positive fallback BANDWIDTH floor (bits/sec)
	// when a rendition does not advertise a measured bitrate.
	DefaultBandwidth int64 = 1_000_000
)

// VideoRendition describes the demuxed video-only variant for a native
// multi-audio HLS v7 master playlist.
type VideoRendition struct {
	StreamIndex int
	Bandwidth   int64
	Width       int
	Height      int
	FrameRate   float64
	Codec       string
	URI         string
}

// AudioRendition describes one demuxed audio-only rendition in the HLS v7
// EXT-X-MEDIA audio group.
type AudioRendition struct {
	Index       int
	StreamIndex int
	Name        string
	Language    string
	Channels    int
	Bandwidth   int64
	Codec       string
	Default     bool
	URI         string
}

// RenderMultiAudioMasterPlaylist renders an RFC 8216 HLS v7 master playlist
// referencing independent video-only and per-track audio-only CMAF media
// playlists.
func RenderMultiAudioMasterPlaylist(videoTrack VideoRendition, audioTracks []AudioRendition, query string) string {
	return RenderMultiAudioMasterPlaylistWithBase(videoTrack, audioTracks, "", query)
}

// RenderMultiAudioMasterPlaylistWithBase renders an RFC 8216 HLS v7 master
// playlist, prepending basePath to relative rendition URIs when non-empty
// (for example, "hls2/{PlaylistId}/multiaudio/" when served from
// /emby/Videos/{Id}/master.m3u8).
func RenderMultiAudioMasterPlaylistWithBase(videoTrack VideoRendition, audioTracks []AudioRendition, basePath, query string) string {
	cleanQuery := strings.TrimPrefix(strings.TrimSpace(query), "?")

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")

	// Determine the single DEFAULT=YES track (RFC 8216 Section 4.3.4.1).
	defaultIdx := -1
	for i, tr := range audioTracks {
		if tr.Default {
			defaultIdx = i
			break
		}
	}
	if defaultIdx < 0 && len(audioTracks) > 0 {
		defaultIdx = 0
	}

	// If callers left Index unset (all zero) across multiple tracks, fall back
	// to positional indices so every audio URI remains distinct.
	allZeroIndices := len(audioTracks) > 1
	for _, tr := range audioTracks {
		if tr.Index != 0 {
			allZeroIndices = false
			break
		}
	}

	usedNames := make(map[string]int, len(audioTracks))
	for i, tr := range audioTracks {
		uriIdx := tr.Index
		if allZeroIndices {
			uriIdx = i
		}
		name := SanitizeQuotedAttr(tr.Name)
		if name == "" {
			name = fmt.Sprintf("Audio %d", i+1)
		}
		usedNames[name]++
		if usedNames[name] > 1 {
			name = fmt.Sprintf("%s (%d)", name, usedNames[name])
		}

		lang := strings.ToLower(SanitizeQuotedAttr(tr.Language))
		if lang == "" {
			lang = "und"
		}

		channels := tr.Channels
		if channels <= 0 {
			channels = 2
		}

		defVal := "NO"
		if i == defaultIdx {
			defVal = "YES"
		}

		rawURI := strings.TrimSpace(tr.URI)
		if rawURI == "" {
			rawURI = fmt.Sprintf("audio-%d/main.m3u8", uriIdx)
		}
		if basePath != "" && !strings.HasPrefix(rawURI, "/") {
			rawURI = basePath + rawURI
		}
		uri := AppendQuery(rawURI, cleanQuery)

		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,CHANNELS=\"%d\",URI=%q\n",
			DefaultAudioGroupID,
			name,
			lang,
			defVal,
			channels,
			uri,
		)
	}

	attrs := FormatStreamInfAttributes(videoTrack, audioTracks, defaultIdx, DefaultAudioGroupID)

	videoURI := strings.TrimSpace(videoTrack.URI)
	if videoURI == "" {
		videoURI = "video/main.m3u8"
	}
	if basePath != "" && !strings.HasPrefix(videoURI, "/") {
		videoURI = basePath + videoURI
	}
	videoURI = AppendQuery(videoURI, cleanQuery)

	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:%s\n%s\n", attrs, videoURI)
	return b.String()
}

// FormatStreamInfAttributes formats the comma-separated attribute list for an
// #EXT-X-STREAM-INF tag (BANDWIDTH, RESOLUTION, FRAME-RATE, CODECS, AUDIO).
func FormatStreamInfAttributes(videoTrack VideoRendition, audioTracks []AudioRendition, defaultIdx int, audioGroupID string) string {
	bw := videoTrack.Bandwidth
	if bw <= 0 {
		bw = DefaultBandwidth
	}

	var attrs []string
	attrs = append(attrs, fmt.Sprintf("BANDWIDTH=%d", bw))
	if videoTrack.Width > 0 && videoTrack.Height > 0 {
		attrs = append(attrs, fmt.Sprintf("RESOLUTION=%dx%d", videoTrack.Width, videoTrack.Height))
	}
	if videoTrack.FrameRate > 0 {
		attrs = append(attrs, fmt.Sprintf("FRAME-RATE=%.3f", videoTrack.FrameRate))
	}
	if codecs := BuildCodecList(videoTrack.Codec, audioTracks, defaultIdx); codecs != "" {
		attrs = append(attrs, fmt.Sprintf("CODECS=%q", codecs))
	}
	if len(audioTracks) > 0 && audioGroupID != "" {
		attrs = append(attrs, fmt.Sprintf("AUDIO=%q", audioGroupID))
	}
	return strings.Join(attrs, ",")
}

// BuildCodecList produces a deduplicated RFC 6381 CODECS attribute string
// ordered with videoCodec first, then the default audio track, then remaining
// audio tracks.
func BuildCodecList(videoCodec string, audioTracks []AudioRendition, defaultIdx int) string {
	var codecs []string
	seen := make(map[string]bool, len(audioTracks)+1)
	add := func(c string) {
		c = SanitizeQuotedAttr(c)
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		codecs = append(codecs, c)
	}
	add(videoCodec)
	if defaultIdx >= 0 && defaultIdx < len(audioTracks) {
		add(audioTracks[defaultIdx].Codec)
	}
	for i, tr := range audioTracks {
		if i == defaultIdx {
			continue
		}
		add(tr.Codec)
	}
	return strings.Join(codecs, ",")
}

// SanitizeQuotedAttr strips control characters (\r, \n, \x00) and replaces
// double quotes with single quotes so an attribute value cannot break out of
// an HLS quoted-string attribute.
func SanitizeQuotedAttr(s string) string {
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
