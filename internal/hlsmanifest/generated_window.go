package hlsmanifest

import (
	"fmt"
	"strings"
)

const (
	// SegmentTypeMPEGTS identifies MPEG-TS HLS v3 generated-window playlists.
	SegmentTypeMPEGTS = "mpegts"
	// SegmentTypeFMP4 identifies fragmented-MP4 HLS v7 generated-window playlists.
	SegmentTypeFMP4 = "fmp4"
)

// GeneratedWindowSpec holds the validated timeline, segment format, and URI
// builders required to render an immutable full-source VOD playlist for a
// generated window graph.
type GeneratedWindowSpec struct {
	SegmentType        string
	TargetDuration     int
	TotalDurationTicks int64
	StartTicks         int64
	Segments           []Segment
	SegmentURL         func(number int) string
	InitURL            func(number int) string
}

// GeneratedWindowPlaylist renders an immutable full-source VOD playlist where
// every logical slot starts its own discontinuity epoch (and EXT-X-MAP for
// fMP4) so no private window ENDLIST or URI rewrite is ever exposed.
func GeneratedWindowPlaylist(spec GeneratedWindowSpec) ([]byte, error) {
	if len(spec.Segments) == 0 || spec.TargetDuration <= 0 || spec.StartTicks < 0 ||
		spec.StartTicks >= spec.TotalDurationTicks || spec.SegmentURL == nil {
		return nil, ErrInvalid
	}
	if len(spec.Segments) > MaxSegments {
		return nil, ErrInvalid
	}
	version := 3
	switch spec.SegmentType {
	case SegmentTypeMPEGTS:
	case SegmentTypeFMP4:
		version = 7
		if spec.InitURL == nil {
			return nil, ErrInvalid
		}
	default:
		return nil, ErrInvalid
	}

	segments := append([]Segment(nil), spec.Segments...)
	var body strings.Builder
	fmt.Fprintf(&body, "#EXTM3U\n#EXT-X-VERSION:%d\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-INDEPENDENT-SEGMENTS\n", version)
	fmt.Fprintf(&body, "#EXT-X-TARGETDURATION:%d\n", spec.TargetDuration)
	if spec.StartTicks > 0 {
		fmt.Fprintf(&body, "#EXT-X-START:TIME-OFFSET=%d.%07d,PRECISE=YES\n", spec.StartTicks/TicksPerSecond, spec.StartTicks%TicksPerSecond)
	}
	const endList = "#EXT-X-ENDLIST\n"
	var end int64
	for number, slot := range segments {
		if slot.Number != number || slot.StartTicks != end || slot.DurationTicks <= 0 || slot.DurationTicks > spec.TotalDurationTicks-end {
			return nil, ErrInvalid
		}
		child := spec.SegmentURL(number)
		if !ValidURL(child) {
			return nil, ErrInvalid
		}
		// Every slot starts a separately closed encoder/mux epoch. Declaring
		// the discontinuity in the immutable VOD avoids later URI rewrites.
		body.WriteString("#EXT-X-DISCONTINUITY\n")
		if spec.SegmentType == SegmentTypeFMP4 {
			initializationURL := spec.InitURL(number)
			if !ValidURL(initializationURL) {
				return nil, ErrInvalid
			}
			// The map and media share this exact logical slot and rendition.
			// A neighboring slot's initialization cannot supply its epoch.
			fmt.Fprintf(&body, "#EXT-X-MAP:URI=\"%s\"\n", initializationURL)
		}
		fmt.Fprintf(&body, "#EXTINF:%d.%07d,\n%s\n", slot.DurationTicks/TicksPerSecond, slot.DurationTicks%TicksPerSecond, child)
		end += slot.DurationTicks
		if body.Len() > MaxManifestBytes-len(endList) {
			return nil, ErrLimit
		}
	}
	if end != spec.TotalDurationTicks {
		return nil, ErrInvalid
	}
	body.WriteString(endList)
	return []byte(body.String()), nil
}
