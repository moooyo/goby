package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	hlsGeneratedWindowProducer = -2
	hlsGeneratedWindowGrace    = 5 * time.Second
)

type hlsGeneratedWindowGraph struct {
	endpoint        transcode.GeneratedSourceEndpointCertificate
	timeline        transcode.Timeline
	basePlan        transcode.Plan
	clockVersion    uint8
	fallback        bool
	published       bool
	slots           map[int]hlsGeneratedWindowBinding
	initialization  *hlsGeneratedWindowBudgetHistory
	zeroRange       transcode.GeneratedSourceRange
	tailRange       transcode.GeneratedSourceRange
	hasSourceRanges bool
	sourceCacheKey    hlsGeneratedWindowSourceCacheKey
	sourceCacheable   bool
	hasLastServedSlot bool
	lastServedSlot    int
	prefetchSlot      int
	prefetchCancel    context.CancelFunc
}

// A binding contains proof for one closed immutable job, independently of its
// logical admission URI. Its artifact identity fences later cached opens; the
// source certificate and the private worker's outer source fence are separate.
type hlsGeneratedWindowBinding struct {
	producer           hlsProducer
	sharedKey          string
	sharedGen          uint64
	plan               transcode.Plan
	closure            transcode.GeneratedWindowClosure
	artifactName       string
	artifactIdentity   string
	artifactNames      [transcode.MaxHLSRenditions]string
	artifactIdentities [transcode.MaxHLSRenditions]string
	artifacts          hlsGeneratedWindowArtifactSet
	nativeEmission     transcode.GeneratedFMP4NativeEmission
	redirectedUntil    time.Time
	redirectPin        *transcode.ReadHandle
	redirectPins       [transcode.MaxHLSRenditions]*transcode.ReadHandle
	initializationPins [transcode.MaxHLSRenditions]*transcode.ReadHandle
}

type hlsGeneratedWindowJobs interface {
	GeneratedWindowInputEvidence(context.Context, transcode.Scope, string) ([transcode.MaxHLSRenditions]transcode.GeneratedInputEvidence, error)
	HLSClock(context.Context, transcode.Scope, string, int) (transcode.HLSMuxClock, error)
}

// measureOrReuseGeneratedSourceRange reuses immutable source-range proofs
// already established during graph preparation or prior slot admissions for the
// exact same endpoint.SourceIdentity (rechecked before and after closure).
// On a cold tail slot, MeasureGeneratedMP4SourceTail subsumes MeasureGeneratedSourceRange
// in a single ffprobe invocation rather than probing the tail twice.
func (h *hlsRuntime) measureOrReuseGeneratedSourceRange(ctx context.Context, graph *hlsGeneratedWindowGraph, source *os.File, endpoint transcode.GeneratedSourceEndpointCertificate, plan transcode.Plan, sourceInfo media.Info, requireTail bool) (transcode.GeneratedSourceRange, error) {
	if graph != nil && graph.endpoint.SourceIdentity == endpoint.SourceIdentity {
		if plan.HLS.Window.EndTicks == endpoint.DurationTicks && graph.hasSourceRanges &&
			graph.tailRange.StartTicks == plan.StartTicks && graph.tailRange.EndTicks == plan.HLS.Window.EndTicks {
			return graph.tailRange, nil
		}
		if !requireTail && plan.HLS.Window.StartNumber == 0 && graph.hasSourceRanges &&
			graph.zeroRange.StartTicks == plan.StartTicks && graph.zeroRange.EndTicks == plan.HLS.Window.EndTicks {
			return graph.zeroRange, nil
		}
		if !requireTail && h.windowSourceCache != nil && graph.sourceCacheable {
			if cached, ok := h.windowSourceCache.lookupSlotRange(graph.sourceCacheKey, plan.HLS.Window.StartNumber, plan.StartTicks, plan.HLS.Window.EndTicks); ok {
				return cached, nil
			}
		}
	}
	var coverage transcode.GeneratedSourceRange
	var err error
	if requireTail {
		coverage, err = transcode.MeasureGeneratedMP4SourceTail(ctx, h.server.cfg.FFprobePath, source, plan, endpoint)
	} else {
		coverage, err = transcode.MeasureGeneratedSourceRange(ctx, h.server.cfg.FFprobePath, source, plan, sourceInfo.FormatStartTicks)
	}
	if err != nil {
		return transcode.GeneratedSourceRange{}, err
	}
	if graph != nil && h.windowSourceCache != nil && graph.sourceCacheable && graph.endpoint.SourceIdentity == endpoint.SourceIdentity {
		h.windowSourceCache.rememberSlotRange(graph.sourceCacheKey, plan.HLS.Window.StartNumber, coverage)
	}
	return coverage, nil
}

// closedGeneratedWindow owns the descriptor passed to Ensure separately from
// the source descriptor retained across all source and output observations.
// The caller owns the pending-admission gate and orphan cancellation. This
// helper never publishes a producer lease or converts partial output to success.
func (h *hlsRuntime) closedGeneratedWindow(ctx context.Context, session *hlsSession, graph *hlsGeneratedWindowGraph, source *os.File, endpoint transcode.GeneratedSourceEndpointCertificate, plan transcode.Plan, sourceInfo media.Info) (transcode.Record, hlsGeneratedWindowBinding, error) {
	var record transcode.Record
	var empty hlsGeneratedWindowBinding
	jobs, supported := h.manager.(hlsGeneratedWindowJobs)
	if !supported {
		return record, empty, transcode.ErrUnsupportedTimeline
	}
	if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(source, endpoint); err != nil {
		return record, empty, err
	}
	record, err := h.ensureGeneratedWindowInput(ctx, session, source, plan)
	if err != nil {
		return record, empty, err
	}
	actualPlan := record.Spec.Plan
	semanticPlan := actualPlan
	if plan.ExecutionVersion == 0 && plan.Execution == (transcode.ExecutionOptions{}) {
		semanticPlan.ExecutionVersion, semanticPlan.Execution = 0, transcode.ExecutionOptions{}
	}
	if semanticPlan != plan || record.Spec.Scope != session.key.scope || record.Spec.SourceStamp != session.key.stamp {
		return record, empty, transcode.ErrInvalidPlan
	}
	plan = actualPlan
	if plan.HLS.Window.NativeClockVersion == transcode.GeneratedWindowNativeClockV3 {
		waiter, ok := h.manager.(hlsGeneratedAVWindowWaiter)
		if !ok {
			return record, empty, transcode.ErrUnsupportedTimeline
		}
		terminal, err := waiter.WaitGeneratedWindowCompleted(ctx, session.key.scope, record.ID)
		if err != nil {
			return record, empty, err
		}
		if terminal.State != "completed" || terminal.Spec != record.Spec || terminal.Spec.Plan != plan {
			return record, empty, transcode.ErrOutputUnavailable
		}
		return h.closedGeneratedAVWindow(ctx, session, source, endpoint, plan, terminal, jobs)
	}
	input, err := jobs.GeneratedWindowInputEvidence(ctx, session.key.scope, record.ID)
	if err != nil {
		return record, empty, err
	}
	terminal, err := h.manager.Snapshot(session.key.scope, record.ID)
	if err != nil {
		return record, empty, err
	}
	if terminal.State != "completed" || terminal.Spec != record.Spec || terminal.Spec.Plan != plan {
		return record, empty, transcode.ErrOutputUnavailable
	}
	if plan.HLS.SegmentType == "fmp4" {
		return h.closedGeneratedFMP4Window(ctx, session, graph, source, endpoint, plan, sourceInfo, terminal, input, jobs)
	}
	count, valid := hlsGeneratedWindowVariantCount(plan)
	if !valid {
		return record, empty, transcode.ErrInvalidPlan
	}
	var clocks [transcode.MaxHLSRenditions]transcode.HLSMuxClock
	var outputs [transcode.MaxHLSRenditions]transcode.GeneratedSegmentBounds
	var lists [transcode.MaxHLSRenditions]transcode.MediaPlaylist
	var segments [transcode.MaxHLSRenditions]*transcode.ReadHandle
	binding := hlsGeneratedWindowBinding{plan: plan}
	// Every rendition remains pinned through the shared source observation,
	// every output proof and the final identity fence. A closed primary output
	// cannot stand in for a negotiated variant that is absent or still changing.
	defer func() {
		for _, segment := range segments {
			if segment != nil {
				_ = segment.Close()
			}
		}
	}()
	for index := 0; index < count; index++ {
		clocks[index], err = jobs.HLSClock(ctx, session.key.scope, record.ID, index)
		if err != nil {
			return record, empty, err
		}
		playlist, err := h.manager.Open(ctx, session.key.scope, record.ID, transcode.HLSPlaylistName(index, plan.HLS.RenditionCount))
		if err != nil {
			return record, empty, err
		}
		data, readErr := io.ReadAll(io.LimitReader(playlist, transcode.MaxPlaylistBytes+1))
		closeErr := playlist.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			return record, empty, err
		}
		list, err := transcode.ParseMediaPlaylist(data)
		if err != nil || !list.Ended || !hlsGeneratedWindowVariantArtifact(plan, list, index) {
			return record, empty, transcode.ErrInvalidTimeline
		}
		lists[index] = list
		segments[index], err = h.manager.Open(ctx, session.key.scope, record.ID, list.Segments[0].Name)
		if err != nil {
			return record, empty, err
		}
		stat, err := segments[index].Stat()
		if err != nil {
			return record, empty, err
		}
		identity, err := media.VideoSeekSourceIdentity(stat)
		if err != nil {
			return record, empty, transcode.ErrInvalidInput
		}
		binding.artifactNames[index], binding.artifactIdentities[index] = list.Segments[0].Name, identity
	}
	// Publication probes remain bounded independently of HTTP request slots.
	// Their process permits retain the trusted foreground/background lane.
	select {
	case h.probes <- struct{}{}:
	case <-ctx.Done():
		return record, empty, ctx.Err()
	case <-session.ctx.Done():
		return record, empty, transcode.ErrJobNotFound
	}
	defer func() { <-h.probes }()
	coverage, err := h.measureOrReuseGeneratedSourceRange(ctx, graph, source, endpoint, plan, sourceInfo, false)
	if err != nil {
		return record, empty, err
	}
	if count == 1 {
		outputs[0], err = transcode.MeasureGeneratedWindowSegment(ctx, h.server.cfg.FFprobePath, plan, nil, segments[0].File)
		if err != nil {
			return record, empty, err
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
				bounds, probeErr := transcode.MeasureGeneratedWindowSegment(workCtx, h.server.cfg.FFprobePath, plan, nil, segments[variant].File)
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
			return record, empty, firstErr
		}
	}
	closure, err := transcode.ValidateGeneratedWindowClosure(plan, coverage, input, clocks, outputs, lists)
	if err != nil {
		return record, empty, err
	}
	for index := 0; index < count; index++ {
		after, err := segments[index].Stat()
		if err != nil {
			return record, empty, err
		}
		afterIdentity, err := media.VideoSeekSourceIdentity(after)
		if err != nil || afterIdentity != binding.artifactIdentities[index] {
			return record, empty, transcode.ErrInvalidInput
		}
	}
	if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(source, endpoint); err != nil {
		return record, empty, err
	}
	if err := ctx.Err(); err != nil {
		return record, empty, err
	}
	binding.closure = closure
	binding.artifactName, binding.artifactIdentity = binding.artifactNames[0], binding.artifactIdentities[0]
	return terminal, binding, nil
}

func hlsGeneratedWindowPlaylistArtifact(plan transcode.Plan, list transcode.MediaPlaylist) bool {
	return hlsGeneratedWindowVariantArtifact(plan, list, 0)
}

func hlsGeneratedWindowVariantCount(plan transcode.Plan) (int, bool) {
	count := plan.HLS.RenditionCount
	if count < 0 || count == 1 || count > transcode.MaxHLSRenditions {
		return 0, false
	}
	if transcode.GeneratedWindowSegmentType(plan) == "mpegts" {
		return max(1, count), true
	}
	if plan.HLS.SegmentType == "fmp4" &&
		(transcode.GeneratedWindowFMP4NativeClockEligible(plan) ||
			plan.HLS.Window.NativeClockVersion == transcode.GeneratedWindowNativeClockV3 && transcode.GeneratedWindowAVNativeClockEligible(plan)) {
		return max(1, count), true
	}
	return 0, false
}

func hlsGeneratedWindowVariantArtifact(plan transcode.Plan, list transcode.MediaPlaylist, variant int) bool {
	count, valid := hlsGeneratedWindowVariantCount(plan)
	if !valid || variant < 0 || variant >= count || plan.HLS.Window.StartNumber < 0 || plan.HLS.Window.StartNumber >= transcode.MaxPlaylistSegments ||
		len(list.Segments) != 1 || list.InitName != "" {
		return false
	}
	prefix := ""
	if plan.HLS.RenditionCount > 0 {
		prefix = fmt.Sprintf("v%d-", variant)
	}
	return list.Segments[0].Name == fmt.Sprintf("%ssegment-%06d.ts", prefix, plan.HLS.Window.StartNumber)
}

// hlsGeneratedWindowBindingVariant retains the entire closure while selecting
// the one exact artifact identity authorized for a requested rendition. The
// selected copy never lends a redirect pin owned by the registry.
func hlsGeneratedWindowBindingVariant(binding hlsGeneratedWindowBinding, variant int) (hlsGeneratedWindowBinding, bool) {
	if binding.plan.HLS.SegmentType == "fmp4" {
		return hlsGeneratedWindowBindingResource(binding, hlsGeneratedWindowResource{number: planNumber(binding.plan), variant: variant})
	}
	count, valid := hlsGeneratedWindowVariantCount(binding.plan)
	if !valid || variant < 0 || variant >= count {
		return hlsGeneratedWindowBinding{}, false
	}
	name, identity := binding.artifactNames[variant], binding.artifactIdentities[variant]
	if identity == "" || !hlsGeneratedWindowVariantArtifact(binding.plan, transcode.MediaPlaylist{Segments: []transcode.MediaSegment{{Name: name}}}, variant) {
		return hlsGeneratedWindowBinding{}, false
	}
	binding.artifactName, binding.artifactIdentity = name, identity
	binding.redirectPin = nil
	binding.redirectPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
	binding.initializationPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
	return binding, true
}

// MAP and media share the already proved producer, but each role owns its
// separate canonical artifact identity. Neither selection starts production.
func hlsGeneratedWindowBindingResource(binding hlsGeneratedWindowBinding, resource hlsGeneratedWindowResource) (hlsGeneratedWindowBinding, bool) {
	if !resource.initialization && transcode.GeneratedWindowSegmentType(binding.plan) == "mpegts" {
		if resource.number != planNumber(binding.plan) {
			return hlsGeneratedWindowBinding{}, false
		}
		return hlsGeneratedWindowBindingVariant(binding, resource.variant)
	}
	if binding.plan.HLS.SegmentType == "fmp4" && binding.plan.HLS.Window.NativeClockVersion == transcode.GeneratedWindowNativeClockV3 {
		count := max(1, binding.plan.HLS.RenditionCount)
		if binding.closure.NativeClockVersion != transcode.GeneratedWindowNativeClockV3 ||
			!transcode.GeneratedWindowAVNativeClockEligible(binding.plan) ||
			binding.closure.StartTicks != binding.plan.StartTicks || binding.closure.EndTicks != binding.plan.HLS.Window.EndTicks ||
			binding.closure.Number != planNumber(binding.plan) || binding.closure.RenditionCount != count {
			return hlsGeneratedWindowBinding{}, false
		}
		for index := 0; index < transcode.MaxHLSRenditions; index++ {
			out := binding.closure.Output[index]
			if index >= count {
				if out != (transcode.GeneratedSegmentBounds{}) {
					return hlsGeneratedWindowBinding{}, false
				}
			} else if out.InitializationSHA256 == ([32]byte{}) || out.SegmentSHA256 == ([32]byte{}) {
				return hlsGeneratedWindowBinding{}, false
			}
		}
		artifact, valid := binding.artifacts.selectResource(binding.producer.id, binding.plan, resource)
		if !valid {
			return hlsGeneratedWindowBinding{}, false
		}
		binding.artifactName, binding.artifactIdentity = artifact.name, artifact.identity
		binding.redirectPin = nil
		binding.redirectPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
		binding.initializationPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
		return binding, true
	}
	if binding.plan.HLS.SegmentType != "fmp4" || binding.closure.NativeClockVersion != transcode.GeneratedWindowNativeClockV2 ||
		binding.plan.HLS.Window.NativeClockVersion != transcode.GeneratedWindowNativeClockV2 ||
		!transcode.GeneratedWindowFMP4NativeClockEligible(binding.plan) ||
		binding.closure.StartTicks != binding.plan.StartTicks || binding.closure.EndTicks != binding.plan.HLS.Window.EndTicks ||
		binding.closure.Number != planNumber(binding.plan) || binding.closure.RenditionCount != max(1, binding.plan.HLS.RenditionCount) ||
		binding.nativeEmission.StartTicks != binding.plan.StartTicks || binding.nativeEmission.EndTicks != binding.plan.HLS.Window.EndTicks ||
		binding.nativeEmission.RenditionCount != max(1, binding.plan.HLS.RenditionCount) {
		return hlsGeneratedWindowBinding{}, false
	}
	for index := 0; index < transcode.MaxHLSRenditions; index++ {
		initSHA, mediaSHA := binding.nativeEmission.InitializationSHA256[index], binding.nativeEmission.SegmentSHA256[index]
		if index >= binding.nativeEmission.RenditionCount {
			if initSHA != ([32]byte{}) || mediaSHA != ([32]byte{}) || binding.nativeEmission.TrackIDs[index] != 0 ||
				binding.nativeEmission.MediaTimeScales[index] != 0 || binding.closure.Output[index] != (transcode.GeneratedSegmentBounds{}) ||
				binding.closure.Input[index] != (transcode.GeneratedInputEvidence{}) {
				return hlsGeneratedWindowBinding{}, false
			}
		} else if binding.nativeEmission.TrackIDs[index] != 1 || binding.nativeEmission.MediaTimeScales[index] <= 0 ||
			initSHA == ([32]byte{}) || mediaSHA == ([32]byte{}) || binding.closure.Output[index].InitializationSHA256 != initSHA ||
			binding.closure.Output[index].SegmentSHA256 != mediaSHA {
			return hlsGeneratedWindowBinding{}, false
		}
	}
	artifact, valid := binding.artifacts.selectResource(binding.producer.id, binding.plan, resource)
	if !valid {
		return hlsGeneratedWindowBinding{}, false
	}
	return hlsGeneratedWindowBindingArtifact(binding, artifact)
}

func hlsGeneratedWindowBindingArtifact(binding hlsGeneratedWindowBinding, artifact hlsGeneratedWindowExactResource) (hlsGeneratedWindowBinding, bool) {
	binding.artifactName, binding.artifactIdentity = artifact.name, artifact.identity
	binding.redirectPin = nil
	binding.redirectPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
	binding.initializationPins = [transcode.MaxHLSRenditions]*transcode.ReadHandle{}
	return binding, true
}

func hlsGeneratedWindowBindingCheckNativeFMP4(binding hlsGeneratedWindowBinding) bool {
	if binding.plan.HLS.SegmentType != "fmp4" || binding.closure.NativeClockVersion != transcode.GeneratedWindowNativeClockV2 ||
		binding.plan.HLS.Window.NativeClockVersion != transcode.GeneratedWindowNativeClockV2 ||
		!transcode.GeneratedWindowFMP4NativeClockEligible(binding.plan) ||
		binding.closure.StartTicks != binding.plan.StartTicks || binding.closure.EndTicks != binding.plan.HLS.Window.EndTicks ||
		binding.closure.Number != planNumber(binding.plan) || binding.closure.RenditionCount != max(1, binding.plan.HLS.RenditionCount) ||
		binding.nativeEmission.StartTicks != binding.plan.StartTicks || binding.nativeEmission.EndTicks != binding.plan.HLS.Window.EndTicks ||
		binding.nativeEmission.RenditionCount != max(1, binding.plan.HLS.RenditionCount) {
		return false
	}
	for index := 0; index < transcode.MaxHLSRenditions; index++ {
		initSHA, mediaSHA := binding.nativeEmission.InitializationSHA256[index], binding.nativeEmission.SegmentSHA256[index]
		if index >= binding.nativeEmission.RenditionCount {
			if initSHA != ([32]byte{}) || mediaSHA != ([32]byte{}) || binding.nativeEmission.TrackIDs[index] != 0 ||
				binding.nativeEmission.MediaTimeScales[index] != 0 || binding.closure.Output[index] != (transcode.GeneratedSegmentBounds{}) ||
				binding.closure.Input[index] != (transcode.GeneratedInputEvidence{}) {
				return false
			}
		} else if binding.nativeEmission.TrackIDs[index] != 1 || binding.nativeEmission.MediaTimeScales[index] <= 0 ||
			initSHA == ([32]byte{}) || mediaSHA == ([32]byte{}) || binding.closure.Output[index].InitializationSHA256 != initSHA ||
			binding.closure.Output[index].SegmentSHA256 != mediaSHA {
			return false
		}
	}
	return true
}

// generatedWindowBindingLocked requires session.mu. Only a retained complete
// closure and its exact ownership lease authorize the corresponding raw bytes.
func (h *hlsRuntime) generatedWindowBindingLocked(session *hlsSession, id, name string) (hlsGeneratedWindowBinding, bool) {
	graph := session.windowGraph
	if session.closed || graph == nil || graph.fallback || !graph.published {
		return hlsGeneratedWindowBinding{}, false
	}
	for _, binding := range graph.slots {
		if binding.producer.id != id || binding.producer.first != hlsGeneratedWindowProducer || (binding.sharedKey == "" && h.producerReleased(binding.producer)) {
			continue
		}
		count, valid := hlsGeneratedWindowVariantCount(binding.plan)
		if !valid {
			continue
		}
		if binding.plan.HLS.SegmentType == "fmp4" {
			if name == "" {
				if selected, valid := hlsGeneratedWindowBindingResource(binding, hlsGeneratedWindowResource{number: planNumber(binding.plan)}); valid {
					return selected, true
				}
			} else if hlsGeneratedWindowBindingCheckNativeFMP4(binding) {
				if _, artifact, found := binding.artifacts.selectExactName(id, binding.plan, name); found {
					return hlsGeneratedWindowBindingArtifact(binding, artifact)
				}
			}
			continue
		}
		for variant := 0; variant < count; variant++ {
			selected, valid := hlsGeneratedWindowBindingVariant(binding, variant)
			if valid && (name == "" && variant == 0 || name == selected.artifactName) {
				return selected, true
			}
		}
	}
	return hlsGeneratedWindowBinding{}, false
}

func (h *hlsRuntime) generatedWindowSharedKeyFor(session *hlsSession, sourceIdentity string, plan transcode.Plan) (hlsGeneratedWindowSharedKey, bool) {
	if h == nil || h.windowSharedCache == nil || session == nil {
		return hlsGeneratedWindowSharedKey{}, false
	}
	ffmpeg := ""
	if h.server != nil {
		ffmpeg = h.server.cfg.FFmpegPath
	}
	return hlsGeneratedWindowSharedLookupKeyFor(
		session.key.scope.ItemID,
		session.key.scope.SourceID,
		session.key.stamp,
		sourceIdentity,
		plan,
		ffmpeg,
	)
}

func (h *hlsRuntime) publishGeneratedWindowSharedSlot(scope transcode.Scope, key hlsGeneratedWindowSharedKey, jobID string, binding hlsGeneratedWindowBinding) bool {
	if h == nil || h.windowSharedCache == nil || key.schemaVersion == 0 || jobID == "" {
		return false
	}
	srcJobDir := ""
	if h.server != nil && h.server.activeTranscodingTempPath != "" {
		srcJobDir = filepath.Join(h.server.activeTranscodingTempPath, jobID)
	}
	entry, err := h.windowSharedCache.publish(key, "", binding, srcJobDir, func(name string) (*transcode.ReadHandle, error) {
		return h.manager.TryOpen(scope, jobID, name)
	})
	return err == nil && entry != nil
}

func (h *hlsRuntime) openGeneratedWindowBindingArtifact(ctx context.Context, session *hlsSession, selected hlsGeneratedWindowBinding) (hlsArtifactReader, error) {
	if selected.sharedKey != "" {
		if h == nil || h.windowSharedCache == nil {
			return nil, transcode.ErrOutputUnavailable
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return h.windowSharedCache.open(selected.sharedKey, selected.sharedGen, selected.artifactName, selected.artifactIdentity)
	}
	return h.generatedWindowExactArtifact(ctx, session, selected.producer.id, selected.artifactName)
}

func (h *hlsRuntime) generatedWindowExactArtifact(ctx context.Context, session *hlsSession, id, name string) (*transcode.ReadHandle, error) {
	session.mu.Lock()
	binding, owned := h.generatedWindowBindingLocked(session, id, name)
	session.mu.Unlock()
	if !owned {
		return nil, transcode.ErrJobNotFound
	}
	state, err := h.manager.Snapshot(session.key.scope, id)
	if err != nil {
		return nil, err
	}
	if state.State != "completed" || state.Spec.Plan != binding.plan {
		return nil, transcode.ErrOutputUnavailable
	}
	handle, err := h.manager.TryOpen(session.key.scope, id, name)
	if err != nil {
		return nil, err
	}
	stat, err := handle.Stat()
	if err == nil {
		var identity string
		identity, err = media.VideoSeekSourceIdentity(stat)
		if err == nil && identity != binding.artifactIdentity {
			err = transcode.ErrInvalidInput
		}
	}
	session.mu.Lock()
	current, owned := h.generatedWindowBindingLocked(session, id, name)
	owned = owned && current.artifactIdentity == binding.artifactIdentity && current.closure == binding.closure &&
		current.artifacts == binding.artifacts && current.nativeEmission == binding.nativeEmission
	session.mu.Unlock()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil && !owned {
		err = transcode.ErrJobNotFound
	}
	if err != nil {
		_ = handle.Close()
		return nil, err
	}
	return handle, nil
}

// removeGeneratedWindowBindingsLocked runs with session.mu after producer
// eviction. Proof metadata shares the bounded artifact-lease lifetime.
func (h *hlsRuntime) removeGeneratedWindowBindingsLocked(session *hlsSession) {
	if session.windowGraph == nil {
		return
	}
	for number, binding := range session.windowGraph.slots {
		if h.producerReleased(binding.producer) {
			for _, pin := range binding.initializationPins {
				if pin != nil {
					h.releaseGeneratedWindowPinLocked(session, pin)
				}
			}
			for _, pin := range binding.redirectPins {
				if pin != nil {
					h.releaseGeneratedWindowPinLocked(session, pin)
				}
			}
			if binding.redirectPin != nil {
				h.releaseGeneratedWindowPinLocked(session, binding.redirectPin)
			}
			delete(session.windowGraph.slots, number)
			notifyHLSBufferThrottleLocked(session)
		}
	}
}
