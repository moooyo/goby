package mpegts

import (
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
)

// BuildTSMasterPlaylist generates an RFC 8216 HLS v3 master playlist for muxed
// MPEG-TS delivery (no EXT-X-MAP or HLS v7 fMP4 extensions).
func BuildTSMasterPlaylist(spec hls.MasterPlaylistSpec) ([]byte, error) {
	variants := spec.Variants
	if len(variants) == 0 {
		variants = []hls.VideoRendition{spec.Video}
	}
	cleanQuery := strings.TrimPrefix(strings.TrimSpace(spec.Query), "?")

	// Determine optional default audio codec to append when a variant only lists a video codec.
	defaultAudioCodec := ""
	for _, a := range spec.Audio {
		c := strings.TrimSpace(a.Codec)
		if c == "" {
			continue
		}
		if defaultAudioCodec == "" || a.Default {
			defaultAudioCodec = c
			if a.Default {
				break
			}
		}
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:3\n")

	for i, v := range variants {
		if v.Width < 0 || v.Height < 0 || (v.Width == 0) != (v.Height == 0) {
			return nil, hls.ErrInvalidManifest
		}
		bw := v.BandwidthBPS
		if bw <= 0 {
			bw = hls.DefaultBandwidthBPS
		}

		var attrs []string
		attrs = append(attrs, fmt.Sprintf("BANDWIDTH=%d", bw))
		if v.Width > 0 {
			attrs = append(attrs, fmt.Sprintf("RESOLUTION=%dx%d", v.Width, v.Height))
		}
		if v.FrameRate > 0 {
			attrs = append(attrs, fmt.Sprintf("FRAME-RATE=%.3f", v.FrameRate))
		}
		codecs := sanitizeCodecList(v.Codec, defaultAudioCodec)
		if codecs != "" {
			attrs = append(attrs, fmt.Sprintf("CODECS=%q", codecs))
		}

		rawURI := strings.TrimSpace(v.URI)
		if rawURI == "" {
			if len(variants) == 1 {
				rawURI = "none/main.m3u8"
			} else {
				rawURI = fmt.Sprintf("variant-%d/main.m3u8", i)
			}
		}
		resolvedURI := resolveTSURI(rawURI, spec.BasePath, cleanQuery)
		if !hls.ValidManifestURI(resolvedURI) {
			return nil, hls.ErrInvalidManifest
		}

		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:%s\n%s\n", strings.Join(attrs, ","), resolvedURI)
		if b.Len() > hls.MaxManifestBytes {
			return nil, hls.ErrManifestLimit
		}
	}

	return []byte(b.String()), nil
}

// BuildTSMediaPlaylist generates an HLS v3 VOD media playlist referencing
// self-contained MPEG-TS segments (no EXT-X-MAP).
func BuildTSMediaPlaylist(segments []cmaf.SegmentSpec, segURI func(index int) string) ([]byte, error) {
	if len(segments) == 0 || segURI == nil {
		return nil, hls.ErrInvalidManifest
	}
	if len(segments) > hls.MaxManifestSegments {
		return nil, hls.ErrManifestLimit
	}
	for _, seg := range segments {
		if seg.DurationMS() <= 0 {
			return nil, hls.ErrInvalidManifest
		}
	}

	targetSec := hls.TargetDurationSeconds(segments)
	if targetSec < 1 {
		targetSec = 1
	}

	var b strings.Builder
	b.Grow(256 + len(segments)*48)
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", targetSec)

	const endList = "#EXT-X-ENDLIST\n"
	for i, seg := range segments {
		uri := segURI(i)
		if !hls.ValidManifestURI(uri) {
			return nil, hls.ErrInvalidManifest
		}
		extinf := fmt.Sprintf("#EXTINF:%s,\n", hls.FormatDurationMS(seg.DurationMS()))
		if len(extinf)+len(uri)+1+len(endList) > hls.MaxManifestBytes-b.Len() {
			return nil, hls.ErrManifestLimit
		}
		b.WriteString(extinf)
		b.WriteString(uri)
		b.WriteByte('\n')
	}
	b.WriteString(endList)
	return []byte(b.String()), nil
}

func sanitizeCodecList(videoCodec, audioCodec string) string {
	vc := sanitizeAttr(videoCodec)
	ac := sanitizeAttr(audioCodec)
	if vc != "" && ac != "" && !strings.Contains(vc, ",") {
		return vc + "," + ac
	}
	if vc != "" {
		return vc
	}
	return ac
}

func sanitizeAttr(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\"", "")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

func resolveTSURI(rawURI, basePath, cleanQuery string) string {
	uri := strings.TrimSpace(rawURI)
	base := strings.TrimSpace(basePath)
	if base != "" && !strings.HasPrefix(uri, "/") && !strings.Contains(uri, "://") {
		if !strings.HasSuffix(base, "/") {
			base += "/"
		}
		uri = base + uri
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
