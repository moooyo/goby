package server

import (
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	nativeMultiAudioGroupID          = "audio"
	nativeMultiAudioDefaultBandwidth = 1_000_000
)

// NativeVideoRendition describes the demuxed video-only variant for a native
// multi-audio HLS v7 master playlist.
type NativeVideoRendition struct {
	StreamIndex int
	Bandwidth   int64
	Width       int
	Height      int
	FrameRate   float64
	Codec       string
	URI         string
}

// NativeAudioRendition describes one demuxed audio-only rendition in the
// HLS v7 "audio" EXT-X-MEDIA group.
type NativeAudioRendition struct {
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

// nativeMultiAudioEligible reports whether plan and file can be served as a
// demuxed multi-audio CMAF/HLS v7 presentation (1 video + >=2 native fMP4
// audio tracks) without invoking FFmpeg.
func nativeMultiAudioEligible(plan transcode.Plan, file library.MediaFile) bool {
	if !transcode.IsRemuxPlan(plan) {
		return false
	}
	if plan.HLS.SegmentType != "fmp4" ||
		plan.OutputMode != "" ||
		plan.SourceMode != "" ||
		plan.HLS.RenditionCount != 0 ||
		plan.HLS.Window != (transcode.HLSWindow{}) ||
		transcode.HasHLSSubtitles(plan) ||
		plan.Subtitle.Mode == "burn" {
		return false
	}
	if plan.VideoStreamIndex < 0 {
		return false
	}
	if file.Item.Media == nil {
		return false
	}
	if nativeRemuxContainerKind(file) == "" {
		return false
	}

	if plan.VideoCopyCodec != "" && !isSupportedNativeRemuxVideoCodec(plan.VideoCopyCodec) {
		return false
	}
	vStream, ok := findMediaStream(file.Item.Media.Streams, plan.VideoStreamIndex, "video")
	if !ok || vStream.IsAttachedPicture || streamHasDolbyVision(vStream) {
		return false
	}
	if !isSupportedNativeRemuxVideoCodec(vStream.Codec) {
		return false
	}

	audioStreams := nativeMultiAudioEligibleStreams(file)
	if len(audioStreams) < 2 {
		return false
	}
	if plan.AudioStreamIndex >= 0 {
		if plan.AudioCopyCodec != "" && !isSupportedNativeRemuxAudioCodec(plan.AudioCopyCodec) {
			return false
		}
		foundSelected := false
		for _, a := range audioStreams {
			if a.Index == plan.AudioStreamIndex {
				foundSelected = true
				break
			}
		}
		if !foundSelected {
			return false
		}
	}
	return true
}

// nativeMultiAudioEligibleStreams returns all embedded audio streams in file
// whose codecs are supported by the pure-Go CMAF/fMP4 muxer.
func nativeMultiAudioEligibleStreams(file library.MediaFile) []media.Stream {
	if file.Item.Media == nil {
		return nil
	}
	var out []media.Stream
	for _, s := range file.Item.Media.Streams {
		if !strings.EqualFold(s.CodecType, "audio") || s.IsExternal {
			continue
		}
		if !isSupportedNativeRemuxAudioCodec(s.Codec) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// renderNativeMultiAudioMasterPlaylist renders an RFC 8216 HLS v7 master
// playlist referencing independent video-only and per-track audio-only CMAF
// media playlists.
func renderNativeMultiAudioMasterPlaylist(videoTrack NativeVideoRendition, audioTracks []NativeAudioRendition, query string) string {
	return renderNativeMultiAudioMasterPlaylistWithBase(videoTrack, audioTracks, "", query)
}

// renderNativeMultiAudioMasterPlaylistWithBase renders an RFC 8216 HLS v7
// master playlist, prepending basePath to relative rendition URIs when
// non-empty (for example, "hls2/{PlaylistId}/multiaudio/" when served from
// /emby/Videos/{Id}/master.m3u8).
func renderNativeMultiAudioMasterPlaylistWithBase(videoTrack NativeVideoRendition, audioTracks []NativeAudioRendition, basePath, query string) string {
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
		name := sanitizeHLSQuotedAttr(tr.Name)
		if name == "" {
			name = fmt.Sprintf("Audio %d", i+1)
		}
		usedNames[name]++
		if usedNames[name] > 1 {
			name = fmt.Sprintf("%s (%d)", name, usedNames[name])
		}

		lang := strings.ToLower(sanitizeHLSQuotedAttr(tr.Language))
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
		uri := appendHLSQuery(rawURI, cleanQuery)

		fmt.Fprintf(&b,
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%q,NAME=%q,LANGUAGE=%q,DEFAULT=%s,AUTOSELECT=YES,CHANNELS=\"%d\",URI=%q\n",
			nativeMultiAudioGroupID,
			name,
			lang,
			defVal,
			channels,
			uri,
		)
	}

	bw := videoTrack.Bandwidth
	if bw <= 0 {
		bw = nativeMultiAudioDefaultBandwidth
	}

	var attrs []string
	attrs = append(attrs, fmt.Sprintf("BANDWIDTH=%d", bw))
	if videoTrack.Width > 0 && videoTrack.Height > 0 {
		attrs = append(attrs, fmt.Sprintf("RESOLUTION=%dx%d", videoTrack.Width, videoTrack.Height))
	}
	if videoTrack.FrameRate > 0 {
		attrs = append(attrs, fmt.Sprintf("FRAME-RATE=%.3f", videoTrack.FrameRate))
	}
	if codecs := buildMultiAudioCodecList(videoTrack.Codec, audioTracks, defaultIdx); codecs != "" {
		attrs = append(attrs, fmt.Sprintf("CODECS=%q", codecs))
	}
	if len(audioTracks) > 0 {
		attrs = append(attrs, fmt.Sprintf("AUDIO=%q", nativeMultiAudioGroupID))
	}

	videoURI := strings.TrimSpace(videoTrack.URI)
	if videoURI == "" {
		videoURI = "video/main.m3u8"
	}
	if basePath != "" && !strings.HasPrefix(videoURI, "/") {
		videoURI = basePath + videoURI
	}
	videoURI = appendHLSQuery(videoURI, cleanQuery)

	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:%s\n%s\n", strings.Join(attrs, ","), videoURI)
	return b.String()
}

func buildMultiAudioCodecList(videoCodec string, audioTracks []NativeAudioRendition, defaultIdx int) string {
	var codecs []string
	seen := make(map[string]bool, len(audioTracks)+1)
	add := func(c string) {
		c = sanitizeHLSQuotedAttr(c)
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

func sanitizeHLSQuotedAttr(s string) string {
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

func appendHLSQuery(uri, cleanQuery string) string {
	if cleanQuery == "" {
		return uri
	}
	if strings.Contains(uri, "?") {
		return uri + "&" + cleanQuery
	}
	return uri + "?" + cleanQuery
}
