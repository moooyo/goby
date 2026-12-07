package server

import (
	"context"

	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/transcode"
)

type hlsMetricsReporter interface {
	Metrics() transcode.Metrics
}

// hasPrefetchCapacity ensures background lookahead prefetch leaves at least one
// free slot in the target pool so foreground cold starts and seeks never queue
// behind speculative work.
func (h *hlsRuntime) hasPrefetchCapacity(plan transcode.Plan) bool {
	if h == nil || h.manager == nil {
		return false
	}
	reporter, ok := h.manager.(hlsMetricsReporter)
	if !ok {
		return false
	}
	metrics := reporter.Metrics()
	if transcode.IsRemuxPlan(plan) && metrics.MaxRemuxJobs > 0 {
		return metrics.MaxRemuxJobs-metrics.RemuxRunning >= 2
	}
	return metrics.MaxJobs-metrics.Running >= 2
}

// cancelGeneratedWindowPrefetchLocked cancels an in-flight background lookahead
// prefetch for session. Caller must hold session.mu.
func (h *hlsRuntime) cancelGeneratedWindowPrefetchLocked(session *hlsSession) {
	if session == nil || session.windowGraph == nil {
		return
	}
	graph := session.windowGraph
	if graph.prefetchCancel != nil {
		cancel := graph.prefetchCancel
		graph.prefetchCancel = nil
		graph.prefetchSlot = -1
		cancel()
		if h != nil {
			h.windowMetrics.prefetchCancelled.Add(1)
		}
	}
}

// maybePrefetchNextGeneratedWindowSlot observes a completed logical V3 media
// segment delivery and schedules at most one background lookahead prefetch for
// slot N+1 when sequential Playing progression is confirmed, buffer throttle is
// clear, the target slot is not yet cached, and the conversion pool has spare
// foreground capacity.
func (h *hlsRuntime) maybePrefetchNextGeneratedWindowSlot(session *hlsSession, servedNumber int, initialization bool) {
	if h == nil || session == nil || h.windowSharedCache == nil || h.verify == nil || initialization || servedNumber < 0 {
		return
	}
	if !h.generatedWindowsEnabledForSession(session) {
		return
	}

	session.mu.Lock()
	graph := session.windowGraph
	if session.closed || session.ctx.Err() != nil || graph == nil || graph.fallback || !graph.published {
		session.mu.Unlock()
		return
	}
	// Ignore late sibling-rendition or retry completions slightly behind the
	// current sequential cursor so out-of-order responses never cancel valid
	// forward prefetch work.
	if graph.hasLastServedSlot && servedNumber <= graph.lastServedSlot && graph.lastServedSlot-servedNumber <= 2 {
		session.mu.Unlock()
		return
	}
	sequential := graph.hasLastServedSlot && servedNumber == graph.lastServedSlot+1
	jumped := graph.hasLastServedSlot && servedNumber != graph.lastServedSlot && !sequential
	graph.hasLastServedSlot, graph.lastServedSlot = true, servedNumber
	if jumped {
		h.cancelGeneratedWindowPrefetchLocked(session)
		session.mu.Unlock()
		return
	}
	if !sequential {
		session.mu.Unlock()
		return
	}
	if !session.demand.initialized || session.demand.state != "Playing" || session.demand.paused {
		session.mu.Unlock()
		return
	}
	next := servedNumber + 1
	if next >= len(graph.timeline.Segments) || session.admission != nil || graph.prefetchCancel != nil {
		session.mu.Unlock()
		return
	}
	if _, localCached := graph.slots[next]; localCached {
		session.mu.Unlock()
		return
	}
	nextPlan, err := hlsGeneratedWindowSlotPlan(graph.basePlan, graph.timeline, next)
	if err != nil {
		session.mu.Unlock()
		return
	}
	if throttled, _ := h.bufferThrottleAdmissionLocked(session, nextPlan); throttled {
		session.mu.Unlock()
		return
	}
	sourceIdentity := graph.endpoint.SourceIdentity
	principal := session.principal
	sessionCtx := session.ctx
	session.mu.Unlock()

	if !h.hasPrefetchCapacity(nextPlan) {
		return
	}
	sharedKey, shareable := h.generatedWindowSharedKeyFor(session, sourceIdentity, nextPlan)
	if !shareable {
		return
	}
	existing, flight, active := h.windowSharedCache.TryClaimInflight(sharedKey)
	if existing != nil || active != nil || flight == nil {
		return
	}

	// Reserve worker lifetime under h.mu before touching session.mu so lock
	// ordering stays strictly h.mu -> session.mu and Close() drains cleanly.
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		h.windowSharedCache.FinishInflight(sharedKey, flight)
		return
	}
	h.workers.Add(1)
	h.mu.Unlock()

	prefetchCtx, prefetchCancel := context.WithCancel(sessionCtx)
	session.mu.Lock()
	if session.closed || session.ctx.Err() != nil || session.windowGraph != graph ||
		!graph.published || session.demand.paused || session.admission != nil || graph.prefetchCancel != nil {
		session.mu.Unlock()
		prefetchCancel()
		h.windowSharedCache.FinishInflight(sharedKey, flight)
		h.workers.Done()
		return
	}
	graph.prefetchSlot = next
	graph.prefetchCancel = prefetchCancel
	session.mu.Unlock()

	h.windowMetrics.prefetchTriggered.Add(1)
	go h.runGeneratedWindowPrefetch(session, graph, next, nextPlan, sharedKey, flight, prefetchCtx, prefetchCancel, principal)
}

func (h *hlsRuntime) runGeneratedWindowPrefetch(
	session *hlsSession,
	graph *hlsGeneratedWindowGraph,
	slotNumber int,
	plan transcode.Plan,
	sharedKey hlsruntime.GeneratedWindowSharedKey,
	flight *hlsruntime.GeneratedWindowSharedInflight,
	ctx context.Context,
	cancel context.CancelFunc,
	principal identity.Principal,
) {
	defer h.workers.Done()
	defer h.windowSharedCache.FinishInflight(sharedKey, flight)
	defer cancel()
	defer func() {
		session.mu.Lock()
		if session.windowGraph == graph && graph.prefetchSlot == slotNumber {
			graph.prefetchCancel = nil
			graph.prefetchSlot = -1
		}
		session.mu.Unlock()
	}()

	if ctx.Err() != nil {
		return
	}
	loan, source, err := h.authorizePlaybackSource(ctx, principal, session)
	if err != nil {
		return
	}
	defer func() {
		_ = loan.close()
	}()

	workCtx := loan.context(ctx)
	record, binding, err := h.closedGeneratedWindow(workCtx, session, graph, loan.file, graph.endpoint, plan, playbackMediaInfo(source.Item))
	if err == nil && record.ID != "" {
		if h.publishGeneratedWindowSharedSlot(session.key.scope, sharedKey, record.ID, binding) {
			h.windowMetrics.prefetchCompleted.Add(1)
		}
	}
	// Release the temporary private manager job immediately; the immutable
	// published artifact now lives in windowSharedCache without occupying a
	// per-session producer slot.
	if record.ID != "" {
		h.cancelUnattachedProducer(session.key.scope, record.ID)
	}
}
