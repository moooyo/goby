package server

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/transcode"
)

// Admission work can outlive a cancelled HTTP request while a filesystem or
// repository operation returns. Bound that work independently of request slots.
const maxHLSAdmissions = maxHLSSessions

var errHLSAdmissionStale = errors.New("deduplicated HLS producer retired before attachment")

type hlsAdmissionGate struct {
	slot chan struct{}
	refs int
}

type hlsAdmissionKey struct {
	scope transcode.Scope
	stamp string
}

type hlsProducerKey struct {
	scope transcode.Scope
	id    string
}

// Each attached entry owns a separate lease, even when Ensure reuses one job
// across registrations. released is protected by the runtime's producerMu.
type hlsProducerOwnership struct {
	key        hlsProducerKey
	released   bool
	production bool
}

func (h *hlsRuntime) ownProducer(scope transcode.Scope, id string, first, last int) (hlsProducer, error) {
	key := hlsProducerKey{scope: scope, id: id}
	h.producerMu.Lock()
	defer h.producerMu.Unlock()
	state, err := h.manager.Snapshot(scope, id)
	if errors.Is(err, transcode.ErrJobNotFound) || errors.Is(err, transcode.ErrJobCancelled) {
		return hlsProducer{}, errHLSAdmissionStale
	}
	if err != nil {
		return hlsProducer{}, err
	}
	if state.ProductionSealed {
		return hlsProducer{}, errHLSAdmissionStale
	}
	if state.State != "queued" && state.State != "running" && state.State != "completed" {
		return hlsProducer{}, transcode.ErrJobFailed
	}
	if h.producerOwners == nil {
		h.producerOwners = make(map[hlsProducerKey]int)
	}
	h.producerOwners[key]++
	production := state.State == "queued" || state.State == "running"
	if production {
		if h.producerDemands == nil {
			h.producerDemands = make(map[hlsProducerKey]int)
		}
		h.producerDemands[key]++
	}
	return hlsProducer{id: id, first: first, last: last, ownership: &hlsProducerOwnership{key: key, production: production}}, nil
}

func (h *hlsRuntime) producerReleased(producer hlsProducer) bool {
	if producer.ownership == nil {
		return true
	}
	h.producerMu.Lock()
	released := producer.ownership.released
	h.producerMu.Unlock()
	return released
}

// releaseProducer is idempotent per attached entry. Retiring or evicting one
// registration must not cancel a deduplicated producer still owned by another.
// The independent ownership mutex never acquires session.mu or runtime.mu.
func (h *hlsRuntime) releaseProducer(scope transcode.Scope, producer hlsProducer) {
	key := hlsProducerKey{scope: scope, id: producer.id}
	h.producerMu.Lock()
	defer h.producerMu.Unlock()
	if ownership := producer.ownership; ownership != nil {
		if ownership.released || ownership.key != key {
			return
		}
		ownership.released = true
		endedProduction := ownership.production
		if ownership.production {
			ownership.production = false
			h.producerDemands[key]--
			if h.producerDemands[key] == 0 {
				delete(h.producerDemands, key)
			}
		}
		h.producerOwners[key]--
		if h.producerOwners[key] > 0 {
			if endedProduction && h.producerDemands[key] == 0 {
				h.sealProducerJobLocked(scope, producer.id)
			}
			return
		}
		delete(h.producerOwners, key)
	} else {
		// A descriptor without an attached ownership lease cannot revoke a job.
		return
	}
	_ = h.manager.CancelJob(producer.id, scope)
}

func (h *hlsRuntime) cancelUnattachedProducer(scope transcode.Scope, id string) {
	h.producerMu.Lock()
	defer h.producerMu.Unlock()
	if h.producerOwners[hlsProducerKey{scope: scope, id: id}] == 0 {
		_ = h.manager.CancelJob(id, scope)
	}
}

type hlsAdmission struct {
	first, last       int
	anchorTicks       int64
	anchorEndTicks    int64
	revision          uint64
	spec              transcode.Spec
	request           context.Context
	ctx               context.Context
	cancel            context.CancelFunc
	stopSession       func() bool
	done              chan struct{}
	record            transcode.Record
	err               error
	failure           diagnostics.PlaybackFailure // published by done
	playbackInput     *playbackOwnedInput
	playbackReference *playbackAdmissionReference
	sourceRead        *library.MediaSourceReadIO
	sourceReadError   error
}

// reserveAdmission is called without session.mu. Registration with workers and
// the closing fence use the same mutex, so Close cannot race an Add with Wait.
// A reference includes gate waiters, preventing removal and replacement of a
// gate while an earlier revision is still completing its cancellation fence.
func (h *hlsRuntime) reserveAdmission(key hlsKey) (*hlsAdmissionGate, error) {
	// Serialize cold revisions of the same playback source. Transport location
	// is absent from manager deduplication, and immutable registered plans can
	// converge after segment-window or execution normalization. None of those
	// differences may split the cancellation fence of an identical manager spec.
	admissionKey := hlsAdmissionKey{scope: key.scope, stamp: key.stamp}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return nil, transcode.ErrManagerClosed
	}
	if h.usesPlaybackOwnership(key.plan) && h.server.playbackStopIntents.blocked(key.scope) {
		return nil, transcode.ErrJobCancelled
	}
	if h.admissions >= maxHLSAdmissions {
		return nil, transcode.ErrBusy
	}
	if h.admissionGates == nil {
		h.admissionGates = make(map[hlsAdmissionKey]*hlsAdmissionGate)
	}
	gate := h.admissionGates[admissionKey]
	if gate == nil {
		gate = &hlsAdmissionGate{slot: make(chan struct{}, 1)}
		h.admissionGates[admissionKey] = gate
	}
	gate.refs++
	h.admissions++
	h.workers.Add(1)
	return gate, nil
}

func (h *hlsRuntime) releaseAdmission(key hlsKey, gate *hlsAdmissionGate) {
	admissionKey := hlsAdmissionKey{scope: key.scope, stamp: key.stamp}
	h.mu.Lock()
	gate.refs--
	if gate.refs == 0 && h.admissionGates[admissionKey] == gate {
		delete(h.admissionGates, admissionKey)
	}
	h.admissions--
	h.mu.Unlock()
	h.workers.Done()
}

// newHLSAdmission is installed with session.mu held. Its context retains the
// initiating request's cancellation and the session's retirement fence.
func newHLSAdmission(ctx context.Context, session *hlsSession, spec transcode.Spec, first, last int) *hlsAdmission {
	session.admissionRevision++
	ctx = transcode.WithPlaybackBufferThrottling(ctx, session.bufferThrottle.enabled, playbackBufferDemandLocked(session))
	work, cancel := context.WithCancel(ctx)
	pending := &hlsAdmission{first: first, last: last, revision: session.admissionRevision, spec: spec, request: ctx, ctx: work, cancel: cancel,
		stopSession: context.AfterFunc(session.ctx, cancel), done: make(chan struct{})}
	if sourceRead := library.MediaSourceReadIOFromContext(ctx); sourceRead != nil {
		pending.sourceRead, pending.sourceReadError = sourceRead.Fork(work)
		if pending.sourceReadError != nil {
			cancel()
		} else {
			pending.ctx = pending.sourceRead.Context(work)
		}
	}
	return pending
}

// runAdmission consumes input in every case. Ensure owns it once called, even
// when admission fails or returns a record together with an error. The gate is
// retained through orphan cancellation, before a replacement can reuse a spec.
func (h *hlsRuntime) runAdmission(session *hlsSession, pending *hlsAdmission, gate *hlsAdmissionGate, input *os.File) {
	defer h.releaseAdmission(session.key, gate)
	defer pending.playbackReference.release()
	defer pending.stopSession()
	defer pending.cancel()
	consumed, inputClosed := false, false
	defer func() {
		if !inputClosed {
			_ = h.closeAdmissionInput(pending, input, consumed)
		}
	}()
	acquired := false
	select {
	case gate.slot <- struct{}{}:
		acquired = true
	case <-pending.ctx.Done():
	}
	if acquired {
		defer func() { <-gate.slot }()
	}
	var record transcode.Record
	var failure diagnostics.PlaybackFailure
	// A coalesced hls1 waiter may join work started by a different route (or
	// see it finish after its initiating request is gone). Capture on the
	// worker regardless of which request will consume the outcome.
	work := diagnostics.WithPlaybackFailureCapture(pending.ctx, &failure)
	err := pending.ctx.Err()
	if acquired && err == nil {
		consumed = true
		if pending.playbackInput != nil {
			record, err = pending.playbackInput.ensure(work, h.manager, pending.spec)
		} else {
			record, err = h.manager.Ensure(work, pending.spec, input)
		}
		if err == transcode.ErrCacheAccountingWaitTimeout {
			// Prove the worker's input and fork retired before publishing a
			// retryable result. Keep the admission gate until publication, and
			// do not cancel pending.ctx (which the waiters also observe) early.
			inputClosed = true
			if closeErr := h.closeAdmissionInput(pending, input, consumed); closeErr != nil {
				err = errors.Join(err, closeErr)
			} else if record.ID != "" {
				err = transcode.ErrOutputUnavailable
			}
			pending.playbackReference.release()
		}
		captureHLSSegmentFailure(work, "hls_producer_admission", err, record.ID)
	}
	// A committed report can arrive while Ensure waits for authority or queue
	// admission. Bind its latest position to the original scheduling policy.
	h.syncPlaybackBufferDemand(session)
	session.mu.Lock()
	current := session.admission == pending && !session.closed && session.ctx.Err() == nil && pending.ctx.Err() == nil
	switch {
	case session.closed || session.ctx.Err() != nil:
		err = transcode.ErrJobNotFound
	case !current && session.admissionRevision != pending.revision &&
		(err == transcode.ErrCacheAccountingWaitTimeout || err == context.Canceled) &&
		transcode.CacheAccountingWaitEnabled(pending.request, pending.spec.Plan):
		err = errHLSAccountingSuperseded
	case !current:
		err = pending.ctx.Err()
		if err == nil {
			err = transcode.ErrJobNotFound
		}
	}
	if err == nil {
		producer, ownershipErr := h.ownProducer(session.key.scope, record.ID, pending.first, pending.last)
		if ownershipErr != nil {
			err = ownershipErr
		} else if !h.makeProducerRoomLocked(session, producer.id) {
			h.releaseProducer(session.key.scope, producer)
			err = transcode.ErrBusy
		} else {
			// Register the new reference before eviction: Ensure may have reused
			// the same completed record already present in the oldest entry.
			session.producers = append(session.producers, producer)
			if transcode.GeneratedHLS(pending.spec.Plan) {
				session.generatedProducerStarted = true
				session.bindStartupCoverageProducerLocked(pending, producer.id)
			}
			session.accessed = time.Now()
		}
	}
	if err != nil && record.ID != "" {
		// No caller may borrow this record between an obsolete creation and its
		// exact cancellation. Other keys and already attached jobs stay usable.
		session.mu.Unlock()
		h.cancelUnattachedProducer(pending.spec.Scope, record.ID)
		session.mu.Lock()
	}
	if session.admission == pending {
		session.admission = nil
	}
	if err != nil {
		if failure.JobID == "" {
			failure.JobID = record.ID
		}
		pending.failure = failure
	}
	pending.record, pending.err = record, err
	close(pending.done)
	session.mu.Unlock()
}

// A coalesced caller retains its own input until creation succeeds. If the
// initiating caller abandons that creation, another active caller can retry;
// the shared gate still fences a late result from the abandoned admission.
// A deliberate seek supersession does not retry old demand against a new seek.
func retryHLSAdmission(ctx context.Context, session *hlsSession, pending *hlsAdmission, err error) bool {
	session.mu.Lock()
	current := !session.closed && session.admissionRevision == pending.revision
	session.mu.Unlock()
	return current && ctx.Err() == nil && session.ctx.Err() == nil &&
		(errors.Is(err, errHLSAdmissionStale) || (pending.request.Err() != nil &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))))
}

// Only copy the worker's observation when the caller uses its terminal
// result, so retries cannot report an earlier abandoned attempt.
func captureHLSSegmentAdmission(ctx context.Context, failure diagnostics.PlaybackFailure, err error) {
	diagnostics.CapturePlaybackFailure(ctx, failure)
	captureHLSSegmentFailure(ctx, "hls_segment_admission", err, "")
}

// admissionResult is read only after done publishes the worker's outcome.
func (pending *hlsAdmission) admissionResult(ctx context.Context, session *hlsSession, observation *diagnostics.PlaybackFailure) (transcode.Record, error) {
	err := pending.err
	if err == transcode.ErrCacheAccountingWaitTimeout {
		// Carry the exact revision to HTTP cleanup, which can race a later
		// seek or reauthorization even after this first check succeeds.
		timeout := hlsAccountingTimeout{revision: pending.revision}
		if err := timeout.checkSession(ctx, session); err != nil {
			return transcode.Record{}, err
		}
		err = timeout
	}
	if observation != nil {
		*observation = pending.failure
	}
	return pending.record, err
}

func waitHLSAdmission(ctx context.Context, session *hlsSession, pending *hlsAdmission) (transcode.Record, error) {
	return waitHLSAdmissionObserved(ctx, session, pending, nil)
}

func waitHLSAdmissionObserved(ctx context.Context, session *hlsSession, pending *hlsAdmission, observation *diagnostics.PlaybackFailure) (transcode.Record, error) {
	if err := ctx.Err(); err != nil {
		return transcode.Record{}, err
	}
	select {
	case <-pending.done:
		return pending.admissionResult(ctx, session, observation)
	case <-ctx.Done():
		return transcode.Record{}, ctx.Err()
	case <-session.ctx.Done():
		return transcode.Record{}, transcode.ErrJobNotFound
	case <-pending.ctx.Done():
		// Worker cleanup cancels its context after publishing the result. Prefer
		// that completed result over the cleanup cancellation when both fire.
		select {
		case <-pending.done:
			return pending.admissionResult(ctx, session, observation)
		default:
			if session.ctx.Err() != nil {
				return transcode.Record{}, transcode.ErrJobNotFound
			}
			// A committed seek or pause can cancel a wait-enabled worker
			// before it publishes a result. The obsolete request cannot
			// roll back the media lease for the new demand.
			if transcode.CacheAccountingWaitEnabled(pending.request, pending.spec.Plan) {
				if err := (hlsAccountingTimeout{revision: pending.revision}).checkSession(ctx, session); err != nil {
					return transcode.Record{}, err
				}
			}
			return transcode.Record{}, pending.ctx.Err()
		}
	}
}
