package server

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

// hlsGeneratedWindowSubtitleManifest renders an immutable full-source VOD
// WebVTT media playlist aligned to the generated window graph's exact slot
// boundaries and discontinuity markers.
func hlsGeneratedWindowSubtitleManifest(session *hlsSession, graph *hlsGeneratedWindowGraph, resource, token string, start int64, slot int, view playback.HLSSubtitleView) ([]byte, error) {
	if session == nil || graph == nil || graph.fallback || len(graph.timeline.Segments) == 0 || start < 0 || start >= graph.endpoint.DurationTicks {
		return nil, errInvalidHLSManifest
	}
	if _, ok := transcode.HLSSubtitleTrackAt(session.key.plan, slot); !ok {
		return nil, errInvalidHLSManifest
	}
	var out strings.Builder
	fmt.Fprintf(&out, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", graph.timeline.TargetDuration)
	var end int64
	for number, seg := range graph.timeline.Segments {
		if seg.Number != number || seg.StartTicks != end || seg.DurationTicks <= 0 || seg.DurationTicks > graph.endpoint.DurationTicks-end {
			return nil, errInvalidHLSManifest
		}
		raw := hlsArtifactURL(session, resource, hlsSubtitleSegmentName(slot, int64(number)), token, start) +
			"&" + hlsGeneratedWindowGraphQuery + "=" + url.QueryEscape(session.id)
		child := hlsSubtitleURLView(raw, view)
		if !validHLSManifestURL(child) {
			return nil, errInvalidHLSManifest
		}
		out.WriteString("#EXT-X-DISCONTINUITY\n")
		fmt.Fprintf(&out, "#EXTINF:%d.%07d,\n%s\n", seg.DurationTicks/media.TicksPerSecond, seg.DurationTicks%media.TicksPerSecond, child)
		end += seg.DurationTicks
		if out.Len() > maxHLSManifestBytes-len("#EXT-X-ENDLIST\n") {
			return nil, errHLSManifestLimit
		}
	}
	if end != graph.endpoint.DurationTicks || len(graph.timeline.Segments) > transcode.MaxPlaylistSegments {
		return nil, errInvalidHLSManifest
	}
	out.WriteString("#EXT-X-ENDLIST\n")
	return []byte(out.String()), nil
}

// generatedWindowSubtitleManifest returns the generated-window WebVTT media
// playlist when the session is served by a generated window graph. When
// usedGraph is false and err is nil, the caller falls through to the legacy
// producer subtitle timeline.
func (h *hlsRuntime) generatedWindowSubtitleManifest(ctx context.Context, session *hlsSession, input *os.File, sourceInfo media.Info, resource, token string, start int64, slot int, producerID, graphID string, view playback.HLSSubtitleView) (body []byte, usedGraph bool, err error) {
	if producerID != "" {
		if graphID != "" {
			return nil, false, errHLSRequestInvalid
		}
		return nil, false, nil
	}
	if graphID != "" {
		session.mu.Lock()
		graph := session.windowGraph
		owned := graphID == session.id && graph != nil && !graph.fallback && graph.published && !session.closed
		session.mu.Unlock()
		if !owned {
			return nil, true, transcode.ErrJobNotFound
		}
		if start < 0 || start >= graph.endpoint.DurationTicks {
			return nil, true, errHLSRequestInvalid
		}
		if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, graph.endpoint); err != nil {
			return nil, true, err
		}
		body, err := hlsGeneratedWindowSubtitleManifest(session, graph, resource, token, start, slot, view)
		if err != nil {
			return nil, true, err
		}
		h.windowMetrics.subtitleManifests.Add(1)
		return body, true, nil
	}
	if !h.generatedWindowsEnabledForSession(session) || session.key.plan.SourceMode != "" {
		return nil, false, nil
	}
	graph, err := h.prepareGeneratedWindowGraph(ctx, session, input, sourceInfo, start)
	if err != nil {
		return nil, true, err
	}
	if graph == nil {
		return nil, false, nil
	}
	if start < 0 || start >= graph.endpoint.DurationTicks {
		return nil, true, errHLSRequestInvalid
	}
	body, err = hlsGeneratedWindowSubtitleManifest(session, graph, resource, token, start, slot, view)
	if err != nil {
		return nil, true, err
	}
	if ctx.Err() != nil || !h.publishGeneratedWindowGraph(session, graph) {
		return nil, true, transcode.ErrJobNotFound
	}
	h.windowMetrics.subtitleManifests.Add(1)
	return body, true, nil
}

// generatedWindowSubtitleSlot resolves the exact source window and transport
// clock delta for one WebVTT subtitle segment on a generated window graph
// without bootstrapping a complete-source video producer.
func (h *hlsRuntime) generatedWindowSubtitleSlot(ctx context.Context, session *hlsSession, input *os.File, sourceInfo media.Info, start, sequence int64, producerID, graphID string) (window hlsSubtitleWindow, delta int64, usedGraph bool, err error) {
	if producerID != "" {
		if graphID != "" {
			return hlsSubtitleWindow{}, 0, false, errHLSRequestInvalid
		}
		return hlsSubtitleWindow{}, 0, false, nil
	}
	var graph *hlsGeneratedWindowGraph
	if graphID != "" {
		session.mu.Lock()
		candidate := session.windowGraph
		owned := graphID == session.id && candidate != nil && !candidate.fallback && candidate.published && !session.closed
		session.mu.Unlock()
		if !owned {
			return hlsSubtitleWindow{}, 0, true, transcode.ErrJobNotFound
		}
		if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, candidate.endpoint); err != nil {
			return hlsSubtitleWindow{}, 0, true, err
		}
		graph = candidate
	} else {
		if !h.generatedWindowsEnabledForSession(session) || session.key.plan.SourceMode != "" {
			return hlsSubtitleWindow{}, 0, false, nil
		}
		candidate, prepErr := h.prepareGeneratedWindowGraph(ctx, session, input, sourceInfo, start)
		if prepErr != nil {
			return hlsSubtitleWindow{}, 0, true, prepErr
		}
		if candidate == nil {
			return hlsSubtitleWindow{}, 0, false, nil
		}
		if ctx.Err() != nil || !h.publishGeneratedWindowGraph(session, candidate) {
			return hlsSubtitleWindow{}, 0, true, transcode.ErrJobNotFound
		}
		graph = candidate
	}
	if sequence < 0 {
		h.windowMetrics.subtitleSegments.Add(1)
		return hlsSubtitleWindow{}, 0, true, nil
	}
	if sequence >= int64(len(graph.timeline.Segments)) {
		return hlsSubtitleWindow{}, 0, true, transcode.ErrJobNotFound
	}
	seg := graph.timeline.Segments[sequence]
	slotPlan := graph.basePlan
	slotPlan.StartTicks = seg.StartTicks
	// V3 slots anchor post-mux PTS at GeneratedWindowAVOutputOffsetTicks(slotPlan)
	// (+40ms at slot 0 with audio; exact seg.StartTicks for all other slots).
	delta = transcode.GeneratedWindowAVOutputOffsetTicks(slotPlan) - seg.StartTicks
	h.windowMetrics.subtitleSegments.Add(1)
	return hlsSubtitleWindow{
		Start:         seg.StartTicks,
		End:           seg.StartTicks + seg.DurationTicks,
		Discontinuity: true,
	}, delta, true, nil
}
