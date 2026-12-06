package server

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

type hlsGeneratedWindowOpenedArtifacts struct {
	count              int
	roles              int
	clocks             [transcode.MaxHLSRenditions]transcode.HLSMuxClock
	lists              [transcode.MaxHLSRenditions]transcode.MediaPlaylist
	held               [transcode.MaxHLSRenditions][hlsGeneratedWindowResourcesPerRendition]*transcode.ReadHandle
	identities         [transcode.MaxHLSRenditions][hlsGeneratedWindowResourcesPerRendition]string
	artifactNames      [transcode.MaxHLSRenditions]string
	artifactIdentities [transcode.MaxHLSRenditions]string
	artifacts          hlsGeneratedWindowArtifactSet
}

func (a *hlsGeneratedWindowOpenedArtifacts) close() {
	for _, resources := range a.held {
		for _, handle := range resources {
			if handle != nil {
				_ = handle.Close()
			}
		}
	}
}

func (a *hlsGeneratedWindowOpenedArtifacts) verifyIdentities() error {
	for variant := 0; variant < a.count; variant++ {
		for index := 0; index < a.roles; index++ {
			after, err := a.held[variant][index].Stat()
			if err != nil {
				return err
			}
			afterIdentity, err := media.VideoSeekSourceIdentity(after)
			if err != nil || afterIdentity != a.identities[variant][index] {
				return transcode.ErrInvalidInput
			}
		}
	}
	return nil
}

func (h *hlsRuntime) openGeneratedWindowPublishedArtifacts(ctx context.Context, session *hlsSession, sourceStat os.FileInfo,
	terminalID string, plan transcode.Plan, isFMP4 bool, jobs hlsGeneratedWindowJobs) (*hlsGeneratedWindowOpenedArtifacts, error) {
	count := max(1, plan.HLS.RenditionCount)
	roles := 1
	if isFMP4 {
		roles = hlsGeneratedWindowResourcesPerRendition
	}
	opened := &hlsGeneratedWindowOpenedArtifacts{count: count, roles: roles}
	var stats [transcode.MaxHLSRenditions][hlsGeneratedWindowResourcesPerRendition]os.FileInfo
	ok := false
	defer func() {
		if !ok {
			opened.close()
		}
	}()
	for variant := 0; variant < count; variant++ {
		var err error
		opened.clocks[variant], err = jobs.HLSClock(ctx, session.key.scope, terminalID, variant)
		if err != nil {
			return nil, err
		}
		playlist, err := h.manager.Open(ctx, session.key.scope, terminalID, transcode.HLSPlaylistName(variant, plan.HLS.RenditionCount))
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(playlist, transcode.MaxPlaylistBytes+1))
		closeErr := playlist.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return nil, err
		}
		if len(data) > transcode.MaxPlaylistBytes {
			return nil, transcode.ErrTimelineLimit
		}
		list, err := transcode.ParseMediaPlaylist(data)
		if err != nil {
			return nil, err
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
			return nil, transcode.ErrInvalidTimeline
		}
		opened.lists[variant] = list
		names := []string{mediaName}
		if isFMP4 {
			names = append(names, initName)
		}
		for index, name := range names {
			opened.held[variant][index], err = h.manager.Open(ctx, session.key.scope, terminalID, name)
			if err != nil {
				return nil, err
			}
			stat, err := opened.held[variant][index].Stat()
			if err != nil {
				return nil, err
			}
			identity, err := media.VideoSeekSourceIdentity(stat)
			if err != nil || os.SameFile(stat, sourceStat) {
				return nil, transcode.ErrInvalidInput
			}
			// Identity strings include change times. Also compare physical file
			// identity so one object cannot fill two roles between observations.
			for _, resources := range stats {
				for _, prior := range resources {
					if prior != nil && os.SameFile(stat, prior) {
						return nil, transcode.ErrInvalidInput
					}
				}
			}
			stats[variant][index], opened.identities[variant][index] = stat, identity
		}
		opened.artifactNames[variant], opened.artifactIdentities[variant] = mediaName, opened.identities[variant][0]
	}
	if isFMP4 {
		var err error
		opened.artifacts, err = hlsGeneratedWindowArtifactSetFromPlaylists(terminalID, plan, opened.lists, opened.identities)
		if err != nil {
			return nil, err
		}
	}
	ok = true
	return opened, nil
}

func runGeneratedWindowVariants(ctx context.Context, count int, work func(context.Context, int) error) error {
	if count == 1 {
		return work(ctx, 0)
	}
	workCtx, cancelWork := context.WithCancel(ctx)
	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	for index := 0; index < count; index++ {
		wg.Add(1)
		go func(variant int) {
			defer wg.Done()
			if err := work(workCtx, variant); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
					cancelWork()
				}
				errMu.Unlock()
			}
		}(index)
	}
	wg.Wait()
	cancelWork()
	return firstErr
}

// closedGeneratedFMP4Window proves one normally completed version-two job.
// Every media and initialization reader stays pinned until the shared source
// observation, independent output proofs and final file identities all agree.
// The caller owns admission, producer attachment and initialization history.
func (h *hlsRuntime) closedGeneratedFMP4Window(ctx context.Context, session *hlsSession, graph *hlsGeneratedWindowGraph, source *os.File,
	endpoint transcode.GeneratedSourceEndpointCertificate, plan transcode.Plan, sourceInfo media.Info,
	terminal transcode.Record, input [transcode.MaxHLSRenditions]transcode.GeneratedInputEvidence,
	jobs hlsGeneratedWindowJobs) (transcode.Record, hlsGeneratedWindowBinding, error) {
	var empty hlsGeneratedWindowBinding
	if transcode.ValidatePlan(plan) != nil || plan.HLS.Window.NativeClockVersion != transcode.GeneratedWindowNativeClockV2 ||
		!transcode.GeneratedWindowFMP4NativeClockEligible(plan) {
		return terminal, empty, transcode.ErrInvalidPlan
	}
	if terminal.ID == "" || terminal.State != "completed" || terminal.Spec.Plan != plan ||
		terminal.Spec.Scope != session.key.scope || terminal.Spec.SourceStamp != session.key.stamp {
		return terminal, empty, transcode.ErrOutputUnavailable
	}
	if !sourceInfo.FormatStartKnown || !endpoint.DurationTicksExact || endpoint.DurationTicks != plan.DurationTicks {
		return terminal, empty, transcode.ErrInvalidTimeline
	}
	if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(source, endpoint); err != nil {
		return terminal, empty, err
	}
	sourceStat, err := source.Stat()
	if err != nil {
		return terminal, empty, err
	}
	opened, err := h.openGeneratedWindowPublishedArtifacts(ctx, session, sourceStat, terminal.ID, plan, true, jobs)
	if err != nil {
		return terminal, empty, err
	}
	defer opened.close()
	// Reuse the bounded publication lane and the caller's trusted foreground or
	// background context for every process-backed observation in this proof.
	select {
	case h.probes <- struct{}{}:
	case <-ctx.Done():
		return terminal, empty, ctx.Err()
	case <-session.ctx.Done():
		return terminal, empty, transcode.ErrJobNotFound
	}
	defer func() { <-h.probes }()
	requireTail := plan.HLS.Window.EndTicks == endpoint.DurationTicks
	coverage, err := h.measureOrReuseGeneratedSourceRange(ctx, graph, source, endpoint, plan, sourceInfo, requireTail)
	if err != nil {
		return terminal, empty, err
	}
	var outputs [transcode.MaxHLSRenditions]transcode.GeneratedSegmentBounds
	var native [transcode.MaxHLSRenditions]transcode.GeneratedFMP4NativeClock
	if err := runGeneratedWindowVariants(ctx, opened.count, func(workCtx context.Context, variant int) error {
		initialization, segment := opened.held[variant][1].File, opened.held[variant][0].File
		bounds, probeErr := transcode.MeasureGeneratedWindowSegment(workCtx, h.server.cfg.FFprobePath, plan, initialization, segment)
		if probeErr != nil {
			return probeErr
		}
		clock, clockErr := transcode.MeasureGeneratedFMP4NativeClock(workCtx, plan, initialization, segment)
		if clockErr != nil {
			return clockErr
		}
		outputs[variant], native[variant] = bounds, clock
		return nil
	}); err != nil {
		return terminal, empty, err
	}
	closure, err := transcode.ValidateGeneratedWindowClosure(plan, coverage, input, opened.clocks, outputs, opened.lists)
	if err != nil {
		return terminal, empty, err
	}
	emission, err := transcode.ValidateGeneratedFMP4NativeEmission(plan, opened.clocks, outputs, native)
	if err != nil {
		return terminal, empty, err
	}
	if err := opened.verifyIdentities(); err != nil {
		return terminal, empty, err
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
	binding := hlsGeneratedWindowBinding{
		plan:               plan,
		closure:            closure,
		artifactName:       opened.artifactNames[0],
		artifactIdentity:   opened.artifactIdentities[0],
		artifactNames:      opened.artifactNames,
		artifactIdentities: opened.artifactIdentities,
		artifacts:          opened.artifacts,
		nativeEmission:     emission,
	}
	return terminal, binding, nil
}
