package server

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

type hlsGeneratedAVWindowWaiter interface {
	WaitGeneratedWindowCompleted(context.Context, transcode.Scope, string) (transcode.Record, error)
}

func isGeneratedWindowSlotPlan(plan transcode.Plan) bool {
	return plan.HLS.Window.RequireInputEvidence || plan.HLS.Window.NativeClockVersion == transcode.GeneratedWindowNativeClockV3
}

func (h *hlsRuntime) generatedAVGraphSourceEvidence(ctx context.Context, session *hlsSession, input *os.File, sourceInfo media.Info, start int64) (*hlsGeneratedWindowGraph, transcode.Plan, error) {
	if input == nil {
		return nil, transcode.Plan{}, transcode.ErrInvalidInput
	}
	stat, err := input.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 {
		return nil, transcode.Plan{}, transcode.ErrInvalidInput
	}
	sourceIdentity, err := media.VideoSeekSourceIdentity(stat)
	if err != nil {
		return nil, transcode.Plan{}, transcode.ErrInvalidInput
	}
	timeline, err := hlsGeneratedAVWindowTimeline(session.key.plan, sourceInfo, sourceIdentity)
	if err != nil {
		return nil, transcode.Plan{}, err
	}
	base := session.key.plan
	if start < 0 || start >= base.DurationTicks {
		return nil, transcode.Plan{}, errHLSRequestInvalid
	}
	slot, found := timeline.SegmentAt(start)
	if !found {
		return nil, transcode.Plan{}, errHLSRequestInvalid
	}
	initial, err := hlsGeneratedWindowSlotPlan(base, timeline, slot.Number)
	if err != nil {
		return nil, transcode.Plan{}, err
	}
	endpoint := transcode.GeneratedSourceEndpointCertificate{
		SourceIdentity:     sourceIdentity,
		StreamIndex:        base.VideoStreamIndex,
		DurationTicks:      base.DurationTicks,
		DurationTicksExact: true,
	}
	if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, endpoint); err != nil {
		return nil, transcode.Plan{}, err
	}
	graph := &hlsGeneratedWindowGraph{
		endpoint:     endpoint,
		timeline:     timeline,
		basePlan:     base,
		clockVersion: transcode.GeneratedWindowNativeClockV3,
		slots:        make(map[int]hlsGeneratedWindowBinding),
	}
	if base.HLS.SegmentType == "fmp4" {
		session.mu.Lock()
		if session.closed || session.ctx.Err() != nil || ctx.Err() != nil {
			session.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, transcode.Plan{}, err
			}
			return nil, transcode.Plan{}, transcode.ErrJobNotFound
		}
		graph.initialization, err = newHLSGeneratedWindowBudgetHistory(&h.initializationBudget, session.id, endpoint.SourceIdentity,
			base, initial.HLS.Window.NativeClockVersion, len(timeline.Segments))
		session.mu.Unlock()
		if err != nil {
			return nil, transcode.Plan{}, err
		}
	}
	return graph, initial, nil
}

func hlsGeneratedAVWindowTimeline(plan transcode.Plan, info media.Info, sourceIdentity string) (transcode.Timeline, error) {
	unsupported := func() (transcode.Timeline, error) { return transcode.Timeline{}, transcode.ErrUnsupportedTimeline }
	if transcode.ValidatePlan(plan) != nil || !transcode.GeneratedWindowAVEligible(plan) ||
		plan.HLS.Window != (transcode.HLSWindow{}) || plan.StartTicks != 0 ||
		plan.DurationTicks <= 0 || info.DurationTicks != plan.DurationTicks ||
		len(sourceIdentity) != 64 || strings.ToLower(sourceIdentity) != sourceIdentity {
		return unsupported()
	}
	if _, err := hex.DecodeString(sourceIdentity); err != nil {
		return unsupported()
	}
	haveVideo := false
	haveAudio := plan.AudioStreamIndex < 0
	haveBurnSubtitle := plan.Subtitle.Mode != "burn" || plan.Subtitle.ExternalTag != ""
	for _, stream := range info.Streams {
		if stream.Index == plan.VideoStreamIndex {
			if haveVideo || stream.CodecType != "video" || stream.IsAttachedPicture || stream.IsExternal {
				return unsupported()
			}
			haveVideo = true
		}
		if plan.AudioStreamIndex >= 0 && stream.Index == plan.AudioStreamIndex {
			if haveAudio || stream.CodecType != "audio" || stream.IsExternal {
				return unsupported()
			}
			if plan.AudioCodec == "copy" && !transcode.GeneratedWindowAudioCopyCodecSupported(strings.ToLower(stream.Codec), plan.HLS.SegmentType) {
				return unsupported()
			}
			haveAudio = true
		}
		if plan.Subtitle.Mode == "burn" && plan.Subtitle.ExternalTag == "" && stream.Index == plan.Subtitle.StreamIndex {
			if haveBurnSubtitle || stream.CodecType != "subtitle" || stream.IsExternal {
				return unsupported()
			}
			haveBurnSubtitle = true
		}
	}
	if !haveVideo || !haveAudio || !haveBurnSubtitle {
		return unsupported()
	}
	timeline, err := transcode.BuildGeneratedAVWindowTimeline(plan.DurationTicks, plan.SegmentSeconds, plan.FrameRate)
	if err != nil {
		return transcode.Timeline{}, err
	}
	for _, slot := range timeline.Segments {
		candidate := plan
		candidate.StartTicks = slot.StartTicks
		candidate.HLS.Window = transcode.HLSWindow{
			EndTicks:           slot.StartTicks + slot.DurationTicks,
			StartNumber:        slot.Number,
			NativeClockVersion: transcode.GeneratedWindowNativeClockV3,
		}
		if !transcode.GeneratedWindowAVNativeClockEligible(candidate) || transcode.ValidatePlan(candidate) != nil {
			return unsupported()
		}
	}
	return timeline, nil
}

// closedGeneratedAVWindow proves one completed NativeClockV3 window job for A/V
// and/or NTSC rational CFR streams across both MPEG-TS and fMP4 (single or ABR).
// Every media and initialization descriptor stays pinned through container framing,
// A/V packet envelope checks, first-frame restartability, and final identity fences.
func (h *hlsRuntime) closedGeneratedAVWindow(ctx context.Context, session *hlsSession, source *os.File,
	endpoint transcode.GeneratedSourceEndpointCertificate, plan transcode.Plan,
	terminal transcode.Record, jobs hlsGeneratedWindowJobs) (transcode.Record, hlsGeneratedWindowBinding, error) {
	var empty hlsGeneratedWindowBinding
	if transcode.ValidatePlan(plan) != nil || plan.HLS.Window.NativeClockVersion != transcode.GeneratedWindowNativeClockV3 ||
		!transcode.GeneratedWindowAVNativeClockEligible(plan) {
		return terminal, empty, transcode.ErrInvalidPlan
	}
	if terminal.ID == "" || terminal.State != "completed" || terminal.Spec.Plan != plan ||
		terminal.Spec.Scope != session.key.scope || terminal.Spec.SourceStamp != session.key.stamp {
		return terminal, empty, transcode.ErrOutputUnavailable
	}
	if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(source, endpoint); err != nil {
		return terminal, empty, err
	}
	sourceStat, err := source.Stat()
	if err != nil {
		return terminal, empty, err
	}
	count := max(1, plan.HLS.RenditionCount)
	isFMP4 := plan.HLS.SegmentType == "fmp4"
	var clocks [transcode.MaxHLSRenditions]transcode.HLSMuxClock
	var outputs [transcode.MaxHLSRenditions]transcode.GeneratedSegmentBounds
	var lists [transcode.MaxHLSRenditions]transcode.MediaPlaylist
	var held [transcode.MaxHLSRenditions][hlsGeneratedWindowResourcesPerRendition]*transcode.ReadHandle
	var stats [transcode.MaxHLSRenditions][hlsGeneratedWindowResourcesPerRendition]os.FileInfo
	var identities [transcode.MaxHLSRenditions][hlsGeneratedWindowResourcesPerRendition]string
	binding := hlsGeneratedWindowBinding{plan: plan}
	defer func() {
		for _, resources := range held {
			for _, handle := range resources {
				if handle != nil {
					_ = handle.Close()
				}
			}
		}
	}()
	for variant := 0; variant < count; variant++ {
		clocks[variant], err = jobs.HLSClock(ctx, session.key.scope, terminal.ID, variant)
		if err != nil {
			return terminal, empty, err
		}
		playlist, err := h.manager.Open(ctx, session.key.scope, terminal.ID, transcode.HLSPlaylistName(variant, plan.HLS.RenditionCount))
		if err != nil {
			return terminal, empty, err
		}
		data, readErr := io.ReadAll(io.LimitReader(playlist, transcode.MaxPlaylistBytes+1))
		closeErr := playlist.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return terminal, empty, err
		}
		if len(data) > transcode.MaxPlaylistBytes {
			return terminal, empty, transcode.ErrTimelineLimit
		}
		list, err := transcode.ParseMediaPlaylist(data)
		if err != nil {
			return terminal, empty, err
		}
		resource := hlsGeneratedWindowResource{number: plan.HLS.Window.StartNumber, variant: variant}
		mediaName := hlsGeneratedWindowExactResourceName(plan, resource)
		var initName string
		if isFMP4 {
			resource.initialization = true
			initName = hlsGeneratedWindowExactResourceName(plan, resource)
		}
		if !list.Ended || len(list.Segments) != 1 || mediaName == "" || list.Segments[0].Name != mediaName ||
			isFMP4 && (initName == "" || list.InitName != initName) || !isFMP4 && list.InitName != "" {
			return terminal, empty, transcode.ErrInvalidTimeline
		}
		lists[variant] = list
		names := []string{mediaName}
		if isFMP4 {
			names = append(names, initName)
		}
		for index, name := range names {
			held[variant][index], err = h.manager.Open(ctx, session.key.scope, terminal.ID, name)
			if err != nil {
				return terminal, empty, err
			}
			stat, err := held[variant][index].Stat()
			if err != nil {
				return terminal, empty, err
			}
			identity, err := media.VideoSeekSourceIdentity(stat)
			if err != nil || os.SameFile(stat, sourceStat) {
				return terminal, empty, transcode.ErrInvalidInput
			}
			for _, resources := range stats {
				for _, prior := range resources {
					if prior != nil && os.SameFile(stat, prior) {
						return terminal, empty, transcode.ErrInvalidInput
					}
				}
			}
			stats[variant][index], identities[variant][index] = stat, identity
		}
		binding.artifactNames[variant], binding.artifactIdentities[variant] = mediaName, identities[variant][0]
	}
	var artifacts hlsGeneratedWindowArtifactSet
	if isFMP4 {
		artifacts, err = hlsGeneratedWindowArtifactSetFromPlaylists(terminal.ID, plan, lists, identities)
		if err != nil {
			return terminal, empty, err
		}
	}
	select {
	case h.probes <- struct{}{}:
	case <-ctx.Done():
		return terminal, empty, ctx.Err()
	case <-session.ctx.Done():
		return terminal, empty, transcode.ErrJobNotFound
	}
	defer func() { <-h.probes }()
	measureVariant := func(workCtx context.Context, variant int) (transcode.GeneratedSegmentBounds, error) {
		var initFile *os.File
		if isFMP4 {
			initFile = held[variant][1].File
		}
		return transcode.MeasureGeneratedAVWindowSegment(workCtx, h.server.cfg.FFprobePath, plan, initFile, held[variant][0].File)
	}
	if count == 1 {
		outputs[0], err = measureVariant(ctx, 0)
		if err != nil {
			return terminal, empty, err
		}
	} else {
		workCtx, cancelWork := context.WithCancel(ctx)
		var firstErr error
		var errMu sync.Mutex
		var wg sync.WaitGroup
		for index := 0; index < count; index++ {
			wg.Add(1)
			go func(variant int) {
				defer wg.Done()
				bounds, probeErr := measureVariant(workCtx, variant)
				if probeErr != nil {
					errMu.Lock()
					if firstErr == nil {
						firstErr = probeErr
						cancelWork()
					}
					errMu.Unlock()
					return
				}
				outputs[variant] = bounds
			}(index)
		}
		wg.Wait()
		cancelWork()
		if firstErr != nil {
			return terminal, empty, firstErr
		}
	}
	closure, err := transcode.ValidateGeneratedAVWindowClosure(plan, clocks, outputs, lists)
	if err != nil {
		return terminal, empty, err
	}
	for variant := 0; variant < count; variant++ {
		roles := 1
		if isFMP4 {
			roles = hlsGeneratedWindowResourcesPerRendition
		}
		for index := 0; index < roles; index++ {
			after, err := held[variant][index].Stat()
			if err != nil {
				return terminal, empty, err
			}
			afterIdentity, err := media.VideoSeekSourceIdentity(after)
			if err != nil || afterIdentity != identities[variant][index] || !os.SameFile(stats[variant][index], after) {
				return terminal, empty, transcode.ErrInvalidInput
			}
		}
	}
	if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(source, endpoint); err != nil {
		return terminal, empty, err
	}
	if err := ctx.Err(); err != nil {
		return terminal, empty, err
	}
	if err := session.ctx.Err(); err != nil {
		return terminal, empty, transcode.ErrJobNotFound
	}
	binding.closure = closure
	if isFMP4 {
		binding.artifacts = artifacts
	}
	binding.artifactName, binding.artifactIdentity = binding.artifactNames[0], binding.artifactIdentities[0]
	return terminal, binding, nil
}
