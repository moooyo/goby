package server

import (
	"github.com/moooyo/goby/internal/hlsmanifest"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	maxHLSManifestBytes    = hlsmanifest.MaxManifestBytes
	maxHLSManifestURLBytes = hlsmanifest.MaxURLBytes
)

var (
	errInvalidHLSManifest = hlsmanifest.ErrInvalid
	errHLSManifestLimit   = hlsmanifest.ErrLimit
)

// hlsMasterPlaylist describes one authorized media playlist. URLs are ASCII URI
// references, so non-ASCII path characters must be percent-encoded. No codec or
// segment-independence claim can be inferred from these arguments.
func hlsMasterPlaylist(mediaURL string, bandwidth int64, width, height int) ([]byte, error) {
	return hlsmanifest.MasterPlaylist(mediaURL, bandwidth, width, height)
}

// hlsVODPlaylist advertises the complete source timeline, even when playback
// starts later. The caller authorizes access and supplies token-bearing child
// URLs; this function neither authenticates nor performs I/O.
func hlsVODPlaylist(timeline transcode.Timeline, startTicks int64, childURL func(transcode.TimelineSegment) string) ([]byte, error) {
	if childURL == nil || len(timeline.Segments) == 0 || timeline.TargetDuration <= 0 || startTicks < 0 {
		return nil, errInvalidHLSManifest
	}
	if len(timeline.Segments) > transcode.MaxTimelineSegments {
		return nil, errHLSManifestLimit
	}
	segments := append([]transcode.TimelineSegment(nil), timeline.Segments...)
	manifestSegments := make([]hlsmanifest.Segment, len(segments))
	for i, seg := range segments {
		manifestSegments[i] = hlsmanifest.Segment{
			Number:        seg.Number,
			StartTicks:    seg.StartTicks,
			DurationTicks: seg.DurationTicks,
		}
	}
	return hlsmanifest.VODPlaylist(
		hlsmanifest.Timeline{TargetDuration: timeline.TargetDuration, Segments: manifestSegments},
		startTicks,
		func(seg hlsmanifest.Segment) string {
			return childURL(segments[seg.Number])
		},
	)
}

// validHLSManifestURL accepts path-relative and single-slash root-relative URI
// references. It preserves the original query bytes, including credentials.
func validHLSManifestURL(value string) bool {
	return hlsmanifest.ValidURL(value)
}

func safeHLSDecodedText(value string) bool {
	return hlsmanifest.SafeDecodedText(value)
}
