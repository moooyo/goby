package server

import (
	"context"
	"strings"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	nativeHLSPilotSegmentSeconds = 3
	nativeHLSPilotMaxDuration    = 90 * 60 * media.TicksPerSecond
	nativeHLSPilotManifestLimit  = transcode.MaxPlaylistBytes * 7 / 8
)

// Only vary the segmentation of an already authorized software AVC plan. In
// particular, Transcode can also mean video copy with audio re-encoding.
func (h *hlsRuntime) withNativeHLS3SPilot(ctx context.Context, play library.PlaySession, decision playback.ConversionDecision, start int64, token string) playback.ConversionDecision {
	if start != 0 || decision.ExternalText.MSE || !decision.ExternalText.MatchesOutput(decision) {
		return decision
	}
	plan := *decision.Plan
	if !h.canOfferStartupAttempt(ctx, play, plan, start) || plan.SegmentSeconds != 6 || plan.VideoCodec != "h264" ||
		planUsesHardware(plan) || plan.DurationTicks > nativeHLSPilotMaxDuration {
		return decision
	}
	plan.SegmentSeconds = nativeHLSPilotSegmentSeconds
	if transcode.ValidatePlan(plan) != nil || !nativeHLSPilotManifestFits(play, plan, token) {
		return decision
	}
	// The copied plan becomes part of the registration and producer keys.
	// Neither an issued URL nor its one-shot recovery can change it.
	decision.Plan = &plan
	return decision
}

func nativeHLSPilotManifestFits(play library.PlaySession, plan transcode.Plan, token string) bool {
	// Use the same escaped segment URL as the response, using fixed-width
	// placeholders for the registration and producer IDs minted later. Round
	// up the segment count from the full source, not a resume position.
	id := strings.Repeat("0", 32)
	session := &hlsSession{id: id, key: hlsKey{scope: playbackScopeForSession(play), plan: plan}}
	const segment = "segment-000000.ts" // All pilot segment numbers fit in six digits.
	child := hlsProducerArtifactURL(session, "Videos", segment, token, 0, id)
	if !validHLSManifestURL(child) {
		return false
	}
	const segmentTicks = nativeHLSPilotSegmentSeconds * media.TicksPerSecond
	count := (plan.DurationTicks + segmentTicks - 1) / segmentTicks
	// Budget the per-entry EXTINF line and newline, plus room for manifest
	// headers and the start hint. Keep headroom below the actual rewrite cap.
	return count <= transcode.MaxPlaylistSegments && 512+count*int64(len(child)+32) <= nativeHLSPilotManifestLimit
}
