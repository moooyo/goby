package server

import (
	"github.com/moooyo/goby/internal/hlsmanifest"
	"github.com/moooyo/goby/internal/transcode"
)

const hlsGeneratedWindowGraphQuery = hlsmanifest.GeneratedWindowGraphQuery

// Logical URIs admit an immutable source slot. Each successful admission
// redirects to a separately bound exact producer URI; it does not advertise
// incomplete bytes or confuse a private window's ENDLIST with this presentation.
func hlsGeneratedWindowManifest(session *hlsSession, graph *hlsGeneratedWindowGraph, resource, token string, start int64, variants ...int) ([]byte, error) {
	if session == nil || graph == nil || graph.fallback || len(graph.timeline.Segments) == 0 || start < 0 || start >= graph.endpoint.DurationTicks {
		return nil, errInvalidHLSManifest
	}
	if len(graph.timeline.Segments) > transcode.MaxPlaylistSegments {
		return nil, errInvalidHLSManifest
	}
	variant := 0
	if len(variants) > 1 {
		return nil, errInvalidHLSManifest
	}
	if len(variants) == 1 {
		variant = variants[0]
	}
	plan := session.key.plan
	if variant < 0 || variant >= max(1, plan.HLS.RenditionCount) {
		return nil, errInvalidHLSManifest
	}
	segmentType := transcode.GeneratedWindowSegmentType(plan)
	segments := make([]hlsmanifest.Segment, len(graph.timeline.Segments))
	for i, slot := range graph.timeline.Segments {
		segments[i] = hlsmanifest.Segment{
			Number:        slot.Number,
			StartTicks:    slot.StartTicks,
			DurationTicks: slot.DurationTicks,
		}
	}
	return hlsmanifest.GeneratedWindowPlaylist(hlsmanifest.GeneratedWindowSpec{
		SegmentType:        segmentType,
		TargetDuration:     graph.timeline.TargetDuration,
		TotalDurationTicks: graph.endpoint.DurationTicks,
		StartTicks:         start,
		Segments:           segments,
		SegmentURL: func(number int) string {
			name := hlsGeneratedWindowResourceName(plan, hlsGeneratedWindowResource{number: number, variant: variant})
			if name == "" {
				return ""
			}
			return hlsmanifest.AppendQueryParam(hlsArtifactURL(session, resource, name, token, start), hlsGeneratedWindowGraphQuery, session.id)
		},
		InitURL: func(number int) string {
			name := hlsGeneratedWindowResourceName(plan, hlsGeneratedWindowResource{number: number, variant: variant, initialization: true})
			if name == "" {
				return ""
			}
			return hlsmanifest.AppendQueryParam(hlsArtifactURL(session, resource, name, token, start), hlsGeneratedWindowGraphQuery, session.id)
		},
	})
}

func (h *hlsRuntime) publishGeneratedWindowGraph(session *hlsSession, graph *hlsGeneratedWindowGraph) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.closed || session.ctx.Err() != nil || session.windowGraph != graph || graph == nil || graph.fallback {
		return false
	}
	if !graph.published {
		graph.published = true
		h.windowMetrics.recordPublished(graph.clockVersion)
	}
	return true
}
