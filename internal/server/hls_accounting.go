package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/transcode"
)

// Published artifacts, generated windows, and HEAD do not perform this
// whole-producer admission. Subtitle proof may need the same media playlist.
func (h *hlsRuntime) waitsForWholeTSAccounting(r *http.Request, session *hlsSession, audioOnly bool, values map[string]string) bool {
	return r.Method == http.MethodGet && !audioOnly && !h.generatedWindowsEnabledForSession(session) && wholeTSAccountingPlan(session.key.plan) &&
		values["gobyhlsproducerid"] == "" && values["gobyhlswindowgraphid"] == ""
}

func wholeTSAccountingPlan(plan transcode.Plan) bool {
	return plan.SourceMode == "" && plan.OutputMode == "" && plan.Container == "ts" && transcode.GeneratedHLS(plan) &&
		(plan.HLS.SegmentType == "" || plan.HLS.SegmentType == "mpegts") && plan.VideoStreamIndex >= 0 && plan.DurationTicks > 0
}

// Only an exact result from a cleanly retired worker carries a revision. Do not
// use errors.As to accept an outcome joined with a later cleanup error.
type hlsAccountingTimeout struct{ revision uint64 }

func (hlsAccountingTimeout) Error() string { return transcode.ErrCacheAccountingWaitTimeout.Error() }
func (hlsAccountingTimeout) Unwrap() error { return transcode.ErrCacheAccountingWaitTimeout }

var errHLSAccountingSuperseded = fmt.Errorf("cache accounting admission superseded: %w", context.Canceled)

func (timeout hlsAccountingTimeout) checkSession(ctx context.Context, session *hlsSession) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if session.closed || session.ctx.Err() != nil {
		return transcode.ErrJobNotFound
	}
	if session.admissionRevision != timeout.revision {
		return errHLSAccountingSuperseded
	}
	return nil
}

// closeHLSAccountingWaitLoan retires the request loan after fresh authority
// was checked. A clean but obsolete result cannot advertise retry or retire
// the new demand. The caller must not close the loan a second time.
func (s *Server) closeHLSAccountingWaitLoan(ctx context.Context, request context.Context, session *hlsSession, loan *hlsPlaybackSource, timeout hlsAccountingTimeout, checked error) (error, bool) {
	spec := transcode.Spec{Scope: session.key.scope, Plan: session.key.plan}
	lease := mediaPolicyContextLease(ctx)
	check := func(ctx context.Context) error {
		if s.correlatedHLSPlaybackStopped(spec) {
			return transcode.ErrJobCancelled
		}
		if lease != nil && lease.ctx.Err() != nil {
			return transcode.ErrJobCancelled
		}
		return timeout.checkSession(ctx, session)
	}
	if checked == nil {
		checked = check(ctx)
	}
	if err := loan.close(); err != nil {
		return errors.Join(transcode.ErrOutputUnavailable, err), false
	}
	// The loan may intentionally cancel ctx during Close. Observe the actual
	// request and the still-independent media lease, Stop, and revision fences.
	if err := check(request); err != nil && (checked == nil || checked == errHLSAccountingSuperseded) {
		checked = err
	}
	if checked != nil {
		return checked, checked == errHLSAccountingSuperseded
	}
	return timeout, true
}

// writeHLSAccountingResult handles only the typed no-job result and its
// supersession. All other failures use the caller's existing rollback policy.
func (s *Server) writeHLSAccountingResult(w http.ResponseWriter, r *http.Request, ctx context.Context, session *hlsSession, loan *hlsPlaybackSource, err error, stage string) bool {
	switch timeout := err.(type) {
	case hlsAccountingTimeout:
		checked := timeout.checkSession(ctx, session)
		if checked == nil {
			principal := r.Context().Value(principalKey).(identity.Principal)
			verified, _, err := s.authorizeHLS(ctx, principal, session.key.scope, session.key.stamp, session.key.plan)
			if permanentHLSError(err) {
				s.retireHLSAuthorizationFailure(ctx, session)
			}
			if err == nil {
				err = closeHLSConsumedSource(ctx, verified)
			}
			checked = err
		}
		err, keepRegistration := s.closeHLSAccountingWaitLoan(ctx, r.Context(), session, loan, timeout, checked)
		if !keepRegistration {
			s.failHLSMediaPolicy(ctx, session)
		}
		var failure diagnostics.PlaybackFailure
		if err == timeout {
			s.recordHLSStartupReceipt(r.Context(), ctx, session, timeout)
			w.Header().Set("Retry-After", "1")
			failure = hlsAccountingTimeoutFailure()
		}
		s.writeHLSError(w, r, err, stage, failure)
		return true
	default:
		if err != errHLSAccountingSuperseded {
			return false
		}
		if closeErr := loan.close(); closeErr != nil {
			s.failHLSMediaPolicy(ctx, session)
			s.writeHLSError(w, r, closeErr, stage, diagnostics.PlaybackFailure{})
		} else if session.ctx.Err() != nil {
			s.hlsError(w, r, transcode.ErrJobNotFound)
		} else {
			s.hlsError(w, r, err)
		}
		return true
	}
}

func hlsAccountingTimeoutFailure() diagnostics.PlaybackFailure {
	return diagnostics.PlaybackFailure{Stage: "hls_cache_accounting", ErrorClass: "accounting_pending"}
}
