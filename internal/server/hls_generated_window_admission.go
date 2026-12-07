package server

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

const hlsGeneratedGraphPreparation = -3

// Evidence rejection can select the original presentation before publication.
// Capacity, process failure, cancellation, persistence and source mutation are
// request failures; they cannot permanently demote a supported presentation.
func generatedWindowUnsupported(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, transcode.ErrStart) || errors.Is(err, transcode.ErrInvalidInput) ||
		errors.Is(err, transcode.ErrJobFailed) || errors.Is(err, transcode.ErrJobCancelled) ||
		errors.Is(err, transcode.ErrManagerClosed) || errors.Is(err, transcode.ErrPersistence) ||
		errors.Is(err, transcode.ErrBusy) || errors.Is(err, transcode.ErrQuota) || errors.Is(err, media.ErrProcessRetirementUnknown) {
		return false
	}
	var processFailure *exec.ExitError
	if errors.As(err, &processFailure) {
		return false
	}
	var fileFailure *os.PathError
	var systemFailure syscall.Errno
	if errors.As(err, &fileFailure) || errors.As(err, &systemFailure) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	return errors.Is(err, transcode.ErrUnsupportedTimeline) || errors.Is(err, transcode.ErrInvalidTimeline) ||
		errors.Is(err, transcode.ErrTimelineProbe) || errors.Is(err, transcode.ErrTimelineLimit) || errors.Is(err, transcode.ErrInvalidPlan)
}

// prepareGeneratedWindowGraph borrows the request's source. Its worker retains
// its own source descriptor, admission reference and gate until publication or
// scoped orphan cancellation completes. Competing requests never cancel it.
func (h *hlsRuntime) prepareGeneratedWindowGraph(ctx context.Context, session *hlsSession, input *os.File, sourceInfo media.Info, start int64) (*hlsGeneratedWindowGraph, error) {
	if start < 0 || start >= session.key.plan.DurationTicks {
		return nil, errHLSRequestInvalid
	}
	var gate *hlsAdmissionGate
	retried := false
	defer func() {
		if gate != nil {
			h.releaseAdmission(session.key, gate)
		}
	}()
	for {
		session.mu.Lock()
		if session.closed || ctx.Err() != nil {
			session.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, transcode.ErrJobNotFound
		}
		if graph := session.windowGraph; graph != nil {
			session.mu.Unlock()
			if graph.fallback {
				return nil, nil
			}
			if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, graph.endpoint); err != nil {
				return nil, err
			}
			return graph, nil
		}
		eligible := transcode.GeneratedWindowClosureEligible(session.key.plan) ||
			(transcode.GeneratedWindowAVEligible(session.key.plan) && h.supportsGeneratedAVWindowWaiter())
		segType := transcode.GeneratedWindowSegmentType(session.key.plan)
		if _, supported := h.manager.(hlsGeneratedWindowJobs); !supported ||
			!eligible ||
			(segType != "mpegts" && segType != "fmp4") {
			session.windowGraph = &hlsGeneratedWindowGraph{fallback: true}
			h.windowMetrics.fallbacksIneligible.Add(1)
			session.mu.Unlock()
			return nil, nil
		}
		if len(session.producers) != 0 {
			// A presentation with an already advertised complete-source producer
			// retains that mode for this immutable output revision.
			session.windowGraph = &hlsGeneratedWindowGraph{fallback: true}
			h.windowMetrics.fallbacksProducer.Add(1)
			session.mu.Unlock()
			return nil, nil
		}
		if session.demand.paused {
			session.mu.Unlock()
			return nil, transcode.ErrOutputUnavailable
		}
		if pending := session.admission; pending != nil {
			if pending.first != hlsGeneratedGraphPreparation {
				session.mu.Unlock()
				return nil, transcode.ErrBusy
			}
			session.mu.Unlock()
			if retry, err := waitGeneratedWindowAdmission(ctx, session, pending); err != nil {
				if retry && !retried {
					retried = true
					continue
				}
				return nil, err
			}
			continue
		}
		if gate == nil {
			session.mu.Unlock()
			var err error
			gate, err = h.reserveAdmission(session.key)
			if err != nil {
				return nil, err
			}
			continue
		}
		owned, playbackInput, playbackWorker, err := h.duplicateAdmissionInputLocked(session, input)
		if err != nil {
			session.mu.Unlock()
			return nil, err
		}
		pending := newHLSAdmission(ctx, session, transcode.Spec{Scope: session.key.scope, SourceStamp: session.key.stamp, Plan: session.key.plan}, hlsGeneratedGraphPreparation, hlsGeneratedGraphPreparation)
		pending.installPlaybackInput(playbackInput, playbackWorker)
		segmentTicks, err := transcode.GeneratedWindowSlotDurationTicks(session.key.plan.SegmentSeconds, session.key.plan.FrameRate)
		if err != nil {
			segmentTicks = int64(session.key.plan.SegmentSeconds) * media.TicksPerSecond
		}
		pending.anchorTicks = start / segmentTicks * segmentTicks
		pending.anchorEndTicks = min(pending.anchorTicks+segmentTicks, session.key.plan.DurationTicks)
		session.admission = pending
		session.mu.Unlock()
		workerGate := gate
		gate = nil
		go h.runGeneratedGraphPreparation(session, pending, workerGate, owned, sourceInfo, start)
		if retry, err := waitGeneratedWindowAdmission(ctx, session, pending); err != nil {
			if retry && !retried {
				retried = true
				continue
			}
			return nil, err
		}
	}
}

// A still-active coalesced request may replace an abandoned initiator, but
// only after its worker has closed the orphan fence. Pause/seek revisions do
// not retry, and callers bound replacement attempts independently.
func waitGeneratedWindowAdmission(ctx context.Context, session *hlsSession, pending *hlsAdmission) (bool, error) {
	_, err := waitHLSAdmission(ctx, session, pending)
	if err == nil || !retryHLSAdmission(ctx, session, pending, err) {
		return false, err
	}
	select {
	case <-pending.done:
		return retryHLSAdmission(ctx, session, pending, err), err
	case <-ctx.Done():
		return false, ctx.Err()
	case <-session.ctx.Done():
		return false, transcode.ErrJobNotFound
	}
}

func (h *hlsRuntime) supportsGeneratedAVWindowWaiter() bool {
	_, ok := h.manager.(hlsGeneratedAVWindowWaiter)
	return ok
}

func (h *hlsRuntime) generatedGraphSourceEvidence(ctx context.Context, session *hlsSession, input *os.File, sourceInfo media.Info, start int64) (*hlsGeneratedWindowGraph, transcode.Plan, error) {
	if !transcode.GeneratedWindowClosureEligible(session.key.plan) && transcode.GeneratedWindowAVEligible(session.key.plan) {
		return h.generatedAVGraphSourceEvidence(ctx, session, input, sourceInfo, start)
	}
	probeSource := func(probeCtx context.Context) (hlsruntime.GeneratedWindowSourceEvidence, error) {
		var empty hlsruntime.GeneratedWindowSourceEvidence
		select {
		case h.probes <- struct{}{}:
		case <-probeCtx.Done():
			return empty, probeCtx.Err()
		case <-session.ctx.Done():
			return empty, transcode.ErrJobNotFound
		}
		defer func() { <-h.probes }()
		endpoint, err := transcode.MeasureGeneratedMP4SourceEndpoint(probeCtx, input, session.key.plan.VideoStreamIndex)
		if err != nil {
			return empty, err
		}
		timeline, err := hlsGeneratedWindowTimeline(session.key.plan, sourceInfo, endpoint)
		if err != nil {
			return empty, err
		}
		base := hlsGeneratedWindowProductionBase(session.key.plan, endpoint)
		zero, err := hlsGeneratedWindowSlotPlan(base, timeline, 0)
		if err != nil {
			return empty, err
		}
		tail, err := hlsGeneratedWindowSlotPlan(base, timeline, len(timeline.Segments)-1)
		if err != nil {
			return empty, err
		}
		var zeroRange, tailRange transcode.GeneratedSourceRange
		if len(timeline.Segments) == 1 {
			// A single-slot movie's tail probe also runs the full source-range
			// validation on slot 0, so one ffprobe invocation proves both.
			tailRange, err = transcode.MeasureGeneratedMP4SourceTail(probeCtx, h.server.cfg.FFprobePath, input, tail, endpoint)
			if err != nil {
				return empty, err
			}
			zeroRange = tailRange
		} else {
			if err := media.RunSourceReadPhase(probeCtx, func(phaseCtx context.Context) error {
				workCtx, cancelWork := context.WithCancel(phaseCtx)
				var zeroErr, tailErr error
				var errMu sync.Mutex
				var firstErr error
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					zeroRange, zeroErr = transcode.MeasureGeneratedSourceRange(workCtx, h.server.cfg.FFprobePath, input, zero, sourceInfo.FormatStartTicks)
					if zeroErr != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = zeroErr
							cancelWork()
						}
						errMu.Unlock()
					}
				}()
				go func() {
					defer wg.Done()
					tailRange, tailErr = transcode.MeasureGeneratedMP4SourceTail(workCtx, h.server.cfg.FFprobePath, input, tail, endpoint)
					if tailErr != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = tailErr
							cancelWork()
						}
						errMu.Unlock()
					}
				}()
				wg.Wait()
				cancelWork()
				return firstErr
			}); err != nil {
				return empty, err
			}
		}
		if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, endpoint); err != nil {
			return empty, err
		}
		return hlsruntime.GeneratedWindowSourceEvidence{
			Endpoint:  endpoint,
			Timeline:  timeline,
			ZeroRange: zeroRange,
			TailRange: tailRange,
		}, nil
	}

	var evidence hlsruntime.GeneratedWindowSourceEvidence
	var cacheKey hlsruntime.GeneratedWindowSourceCacheKey
	var cacheable bool
	var err error
	if h.windowSourceCache != nil && h.server != nil {
		cacheKey, cacheable = hlsruntime.GeneratedWindowSourceCacheKeyFor(input, session.key.plan, sourceInfo, h.server.cfg.FFprobePath)
	}
	if cacheable {
		evidence, err = h.windowSourceCache.GetOrProbe(ctx, cacheKey, probeSource)
		if err != nil {
			return nil, transcode.Plan{}, err
		}
		if err := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, evidence.Endpoint); err != nil {
			h.windowSourceCache.Invalidate(cacheKey)
			return nil, transcode.Plan{}, err
		}
		// Re-check pure in-memory timeline eligibility against this session's
		// exact plan and sourceInfo on every cache hit.
		timeline, err := hlsGeneratedWindowTimeline(session.key.plan, sourceInfo, evidence.Endpoint)
		if err != nil {
			return nil, transcode.Plan{}, err
		}
		evidence.Timeline = timeline
	} else {
		evidence, err = probeSource(ctx)
		if err != nil {
			return nil, transcode.Plan{}, err
		}
	}
	endpoint, timeline := evidence.Endpoint, evidence.Timeline
	if start < 0 || start >= endpoint.DurationTicks {
		return nil, transcode.Plan{}, errHLSRequestInvalid
	}
	base := hlsGeneratedWindowProductionBase(session.key.plan, endpoint)
	slot, found := timeline.SegmentAt(start)
	if !found {
		return nil, transcode.Plan{}, errHLSRequestInvalid
	}
	initial, err := hlsGeneratedWindowSlotPlan(base, timeline, slot.Number)
	if err != nil {
		return nil, transcode.Plan{}, err
	}
	graph := &hlsGeneratedWindowGraph{
		endpoint:        endpoint,
		timeline:        timeline,
		basePlan:        base,
		clockVersion:    initial.HLS.Window.NativeClockVersion,
		slots:           make(map[int]hlsGeneratedWindowBinding),
		zeroRange:       evidence.ZeroRange,
		tailRange:       evidence.TailRange,
		hasSourceRanges: true,
		sourceCacheKey:  cacheKey,
		sourceCacheable: cacheable,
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

func (h *hlsRuntime) runGeneratedGraphPreparation(session *hlsSession, pending *hlsAdmission, gate *hlsAdmissionGate, input *os.File, sourceInfo media.Info, start int64) {
	defer h.releaseAdmission(session.key, gate)
	defer pending.playbackReference.release()
	defer pending.stopSession()
	defer pending.cancel()
	defer h.closeAdmissionInput(pending, input, false)
	acquired := false
	select {
	case gate.slot <- struct{}{}:
		acquired = true
	case <-pending.ctx.Done():
	}
	releaseGateSlot := func() {
		if acquired {
			acquired = false
			<-gate.slot
		}
	}
	defer releaseGateSlot()
	var graph *hlsGeneratedWindowGraph
	attached := false
	defer func() {
		if graph != nil && !attached {
			session.mu.Lock()
			graph.initialization.release()
			session.mu.Unlock()
		}
	}()
	var binding hlsGeneratedWindowBinding
	var record transcode.Record
	usedShared := false
	err := pending.ctx.Err()
	if acquired && err == nil {
		var plan transcode.Plan
		graph, plan, err = h.generatedGraphSourceEvidence(pending.ctx, session, input, sourceInfo, start)
		if err == nil {
			session.mu.Lock()
			pending.anchorTicks, pending.anchorEndTicks = plan.StartTicks, plan.HLS.Window.EndTicks
			session.mu.Unlock()
			sharedKey, shareable := h.generatedWindowSharedKeyFor(session, graph.endpoint.SourceIdentity, plan)
			var sharedEntry *hlsruntime.GeneratedWindowSharedEntry[hlsGeneratedWindowBinding]
			var sharedFlight *hlsruntime.GeneratedWindowSharedInflight
			waitedShared := false
			if shareable {
				for {
					var active *hlsruntime.GeneratedWindowSharedInflight
					sharedEntry, sharedFlight, active = h.windowSharedCache.TryClaimInflight(sharedKey)
					if sharedEntry != nil || sharedFlight != nil || active == nil {
						break
					}
					// Never wait on a shared flight while holding gate.slot: a
					// sibling registration under the same playback key may hold
					// the flight while waiting for this gate.slot.
					releaseGateSlot()
					waitedShared = true
					if waitErr := hlsruntime.WaitSharedInflight(pending.ctx, session.ctx, active.Done()); waitErr != nil {
						err = waitErr
						break
					}
					if !h.windowSharedCache.Has(sharedKey) {
						h.windowMetrics.sharedLeaderHandoffs.Add(1)
					}
					select {
					case gate.slot <- struct{}{}:
						acquired = true
					case <-pending.ctx.Done():
						err = pending.ctx.Err()
					}
					if err != nil {
						break
					}
				}
				if err == nil && sharedEntry != nil {
					if verifyErr := transcode.ValidateGeneratedMP4SourceEndpointIdentity(input, graph.endpoint); verifyErr != nil {
						err = verifyErr
					} else {
						binding = adaptSharedWindowBinding(sharedEntry, plan)
						usedShared = true
						h.windowMetrics.recordSharedHit(plan, waitedShared)
					}
				}
			}
			if err == nil && !usedShared {
				func() {
					defer h.windowSharedCache.FinishInflight(sharedKey, sharedFlight)
					started := time.Now()
					record, binding, err = h.closedGeneratedWindow(pending.ctx, session, graph, input, graph.endpoint, plan, sourceInfo)
					h.windowMetrics.recordSlotProduce(time.Since(started), err)
					if err == nil && shareable && record.ID != "" {
						h.publishGeneratedWindowSharedSlot(session.key.scope, sharedKey, record.ID, binding)
					}
				}()
			}
		}
	}
	session.mu.Lock()
	current := session.admission == pending && session.admissionRevision == pending.revision && !session.closed &&
		session.ctx.Err() == nil && pending.ctx.Err() == nil && !session.demand.paused
	if !current {
		err = pending.ctx.Err()
		if err == nil {
			err = transcode.ErrJobNotFound
		}
	}
	fallback := current && generatedWindowUnsupported(err)
	cleanupHandled := false
	if current && err == nil && (graph == nil || session.windowGraph != nil || (!usedShared && record.ID == "")) {
		err = transcode.ErrJobNotFound
	}
	if current && err == nil {
		err = graph.rememberBinding(session.id, binding)
	}
	if current && err == nil && graph != nil && session.windowGraph == nil {
		if usedShared {
			graph.slots[planNumber(binding.plan)] = binding
			session.windowGraph = graph
			attached = true
			session.accessed = time.Now()
			h.windowMetrics.graphsPrepared.Add(1)
		} else {
			producer, ownershipErr := h.ownProducer(session.key.scope, record.ID, hlsGeneratedWindowProducer, hlsGeneratedWindowProducer)
			if ownershipErr != nil {
				err = ownershipErr
			} else if producer.ownership.production {
				h.releaseProducer(session.key.scope, producer)
				cleanupHandled = true
				err = transcode.ErrOutputUnavailable
			} else {
				binding.producer = producer
				graph.slots[planNumber(binding.plan)] = binding
				session.producers = append(session.producers, producer)
				session.windowGraph = graph
				attached = true
				session.accessed = time.Now()
				h.windowMetrics.graphsPrepared.Add(1)
			}
		}
	}
	if (err != nil || fallback) && record.ID != "" && !cleanupHandled {
		session.mu.Unlock()
		h.cancelUnattachedProducer(pending.spec.Scope, record.ID)
		session.mu.Lock()
	}
	if fallback {
		// Install fallback only after the orphan fence. A concurrent request
		// cannot start a replacement while the private job is still revoking.
		current = session.admission == pending && !session.closed && session.ctx.Err() == nil && pending.ctx.Err() == nil && !session.demand.paused
		if current {
			session.windowGraph = &hlsGeneratedWindowGraph{fallback: true}
			h.windowMetrics.fallbacksEvidence.Add(1)
			err = nil
		} else {
			err = pending.ctx.Err()
			if err == nil {
				err = transcode.ErrJobNotFound
			}
		}
	}
	if session.admission == pending {
		session.admission = nil
	}
	pending.record, pending.err = record, err
	close(pending.done)
	session.mu.Unlock()
}

func planNumber(plan transcode.Plan) int { return plan.HLS.Window.StartNumber }
