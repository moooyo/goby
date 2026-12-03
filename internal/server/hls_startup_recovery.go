package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/transcode"
)

const (
	nativeHLSStartupRecoveryFeature = "GobyNativeHLSStartupRecoveryV1"
	hlsStartupAttemptQuery          = "GobyHlsStartupAttempt"
	hlsStartupAttemptKey            = "gobyhlsstartupattempt"
	hlsStartupRecoveryTTL           = 6 * time.Second
)

type hlsStartupRecoveryDTO struct {
	ClaimURL string `json:"ClaimUrl"`
}

type hlsStartupAttemptContextKey struct{}

// The current URL binding remains usable for normal media reloads after the
// receipt is consumed or expires. The receipt is never replenished. All fields
// belong to the registration and are guarded by hlsSession.mu.
type hlsStartupAttempt struct {
	id                     string
	start                  int64
	playbackRevision       int64
	firstAdmissionRevision uint64
	negotiation            uint64
	firstAdmission         bool
	claimUntil             time.Time
	claiming               bool
	consumed               bool
	granted                bool
	coverageProducer       string
	coverageUntil          time.Time
}

func hlsStartupRecoveryPlan(plan transcode.Plan) bool {
	return wholeTSAccountingPlan(plan) && plan.HLS.SegmentType == "mpegts" && plan.HLS.RenditionCount == 0 &&
		plan.HLS.Window == (transcode.HLSWindow{}) && plan.Subtitle.Mode == "" && !transcode.HasHLSSubtitles(plan)
}

func (session *hlsSession) initialStartupRecoveryLocked(playbackRevision int64) bool {
	return !session.closed && session.ctx.Err() == nil && session.demand.initialized && session.demand.state == "Prepared" &&
		session.demand.revision == playbackRevision && !session.generatedProducerStarted && len(session.producers) == 0
}

type hlsStartupNegotiationFence struct {
	refs   int
	latest uint64
}

// A Prepared recovery candidate holds its canonical scope through publication.
// This also remembers a newer answer that leaves no HLS registration while the
// older request is verifying its output. Before PreparePlayback authorizes the
// canonical scope, only existing registrations can preserve publication order.
// Non-HLS answers create no entries.
func (h *hlsRuntime) holdStartupNegotiation(scope transcode.Scope) (func(), error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return nil, transcode.ErrManagerClosed
	}
	fence := h.startupNegotiationFences[scope]
	if fence == nil {
		if len(h.startupNegotiationFences) >= maxHLSSessions {
			return nil, transcode.ErrBusy
		}
		if h.startupNegotiationFences == nil {
			h.startupNegotiationFences = make(map[transcode.Scope]*hlsStartupNegotiationFence)
		}
		fence = &hlsStartupNegotiationFence{latest: h.latestStartupNegotiationLocked(scope)}
		h.startupNegotiationFences[scope] = fence
	}
	fence.refs++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		fence.refs--
		if fence.refs == 0 {
			delete(h.startupNegotiationFences, scope)
		}
	}, nil
}

func (h *hlsRuntime) canOfferStartupAttempt(ctx context.Context, play library.PlaySession, plan transcode.Plan, start int64) bool {
	return !h.generatedWindowsEnabledForContext(ctx) && play.State == "Prepared" && start >= 0 && start < plan.DurationTicks && hlsStartupRecoveryPlan(plan)
}

// Only a PlaybackInfo publication replaces the initial URL binding. Order
// overlapping negotiations by entry, not by the completion of their separate
// source and hardware checks. Store the order even when the newer output does
// not offer a claim. A registration that already produced media retains its
// normal URL binding.
func (h *hlsRuntime) replaceStartupAttempt(ctx context.Context, negotiation uint64, play library.PlaySession, candidate *hlsSession, start int64) (attemptID string, superseded bool) {
	var id string
	if candidate != nil && h.canOfferStartupAttempt(ctx, play, candidate.key.plan, start) {
		var random [16]byte
		if _, err := rand.Read(random[:]); err == nil {
			id = hex.EncodeToString(random[:])
		}
	}
	scope := playbackScopeForSession(play)
	h.mu.Lock()
	defer h.mu.Unlock()
	// Compare the entire scope before mutating any registration: a newer
	// negotiation can have picked a different output plan for the same play.
	latest := h.latestStartupNegotiationLocked(scope)
	fence := h.startupNegotiationFences[scope]
	if fence != nil {
		latest = max(latest, fence.latest)
	}
	if latest >= negotiation {
		return "", true
	}
	if h.closing || ctx.Err() != nil {
		return "", false
	}
	if fence != nil {
		fence.latest = negotiation
	}
	var issued string
	for _, session := range h.byScope[scope] {
		session.mu.Lock()
		session.startupNegotiation = negotiation
		if attempt := session.startupAttempt; attempt != nil && !session.generatedProducerStarted {
			session.startupAttempt = nil
			if pending := session.admission; pending != nil && hlsStartupID(pending.request) == attempt.id {
				session.admissionRevision++
				pending.cancel()
			}
		}
		if id != "" && session == candidate && session.initialStartupRecoveryLocked(play.PlaybackRevision) &&
			!h.server.correlatedHLSPlaybackStopped(transcode.Spec{Scope: scope, Plan: session.key.plan}) {
			session.startupAttempt = &hlsStartupAttempt{id: id, start: start, playbackRevision: play.PlaybackRevision,
				firstAdmissionRevision: session.admissionRevision + 1, negotiation: negotiation}
			issued = id
		}
		session.mu.Unlock()
	}
	return issued, false
}

// Media cleanup uses the published registrations, not the pending-only fence.
func (h *hlsRuntime) latestStartupNegotiationLocked(scope transcode.Scope) uint64 {
	var latest uint64
	for _, session := range h.byScope[scope] {
		latest = max(latest, session.startupNegotiation)
	}
	return latest
}

func hlsStartupAttemptURL(raw, id string) string {
	return raw + "&" + hlsStartupAttemptQuery + "=" + id
}

func hlsStartupClaimURL(session *hlsSession, id string) string {
	return "/emby/Videos/" + url.PathEscape(session.key.scope.ItemID) + "/hls2/" + session.id + "/startup-recovery/" + id
}

// Only the primary master and the one unbound hls2 playlist bind this
// marker, before entering ordinary source authorization. Other routes cannot
// pick up the binding by copying its query (including the legacy main alias).
func bindHLSStartupURL(ctx context.Context, values map[string]string, hlsID string) (context.Context, error) {
	id, supplied := values[hlsStartupAttemptKey]
	if !supplied {
		return ctx, nil
	}
	if !validHLSStartupID(id) || !validHLSStartupID(hlsID) || values["gobyhlsid"] != hlsID {
		return ctx, library.ErrNotFound
	}
	return context.WithValue(ctx, hlsStartupAttemptContextKey{}, id), nil
}

func hlsStartupID(ctx context.Context) string {
	id, _ := ctx.Value(hlsStartupAttemptContextKey{}).(string)
	return id
}

func (session *hlsSession) checkStartupURL(id string, values map[string]string) error {
	scope := session.key.scope
	if values["playsessionid"] != scope.PlaySessionID || values["deviceid"] != scope.DeviceID || values["mediasourceid"] != scope.SourceID {
		return library.ErrNotFound
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.matchesStartupAttemptLocked(id) || values["starttimeticks"] != strconv.FormatInt(session.startupAttempt.start, 10) {
		return library.ErrNotFound
	}
	return nil
}

func (session *hlsSession) matchesStartupAttemptLocked(id string) bool {
	return id != "" && session.startupAttempt != nil && session.startupAttempt.id == id && !session.closed && session.ctx.Err() == nil
}

func (session *hlsSession) hasStartupAttempt(id string) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.matchesStartupAttemptLocked(id)
}

func (s *Server) acquireHLSArtifactMediaPolicy(ctx context.Context, principal identity.Principal, session *hlsSession) (context.Context, func(), error) {
	id := hlsStartupID(ctx)
	if id == "" {
		return s.acquireMediaPolicy(ctx, principal, session.key.scope)
	}
	return s.playbackPolicyGate().acquireGuarded(ctx, principal, session.key.scope, func() (func(), error) {
		session.mu.Lock()
		if !session.matchesStartupAttemptLocked(id) || s.correlatedHLSPlaybackStopped(transcode.Spec{Scope: session.key.scope, Plan: session.key.plan}) {
			session.mu.Unlock()
			return nil, library.ErrNotFound
		}
		return session.mu.Unlock, nil
	})
}

func (s *Server) retireHLSAuthorizationFailure(ctx context.Context, session *hlsSession) {
	if id := hlsStartupID(ctx); id != "" {
		s.retireHLSStartupFailure(ctx, session, id, true)
		return
	}
	s.hls.retire(session)
}

// A tagged failure may retire only while it still owns the current binding.
// A permanent denial also releases that scope's current policy quota; an
// ordinary startup failure releases only its unused, unshared lease. Do not
// queue a scope-wide callback that could later cancel a PlaybackInfo replacement.
func (s *Server) retireHLSStartupFailure(ctx context.Context, session *hlsSession, id string, permanent bool) {
	h := s.hls
	h.mu.Lock()
	defer h.mu.Unlock()
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.matchesStartupAttemptLocked(id) || s.correlatedHLSPlaybackStopped(transcode.Spec{Scope: session.key.scope, Plan: session.key.plan}) {
		return
	}
	retire := permanent
	expected := mediaPolicyContextLease(ctx)
	// An older already-started output keeps its URL. Only the newest
	// negotiation may retire the potentially shared scope lease.
	ownsPolicy := session.startupAttempt.negotiation == h.latestStartupNegotiationLocked(session.key.scope)
	if ownsPolicy && (permanent || expected != nil) {
		policy := s.playbackPolicyGate()
		policy.mu.Lock()
		if permanent {
			if key, _, err := mediaPolicyIdentity(session.principal, session.key.scope); err == nil {
				if lease := policy.leases[key]; lease != nil && lease.scope == session.key.scope {
					policy.retireLocked(lease)
				}
			}
		} else if lease := policy.leases[expected.key]; lease == expected && lease.scope == session.key.scope && !lease.delivered && lease.refs <= 1 {
			policy.retireLocked(lease)
			retire = true
		}
		policy.mu.Unlock()
	}
	if retire {
		h.retireLocked(session)
	}
}

func (attempt *hlsStartupAttempt) currentOutcomeLocked(session *hlsSession) bool {
	return attempt.firstAdmission && session.admission == nil && session.admissionRevision == attempt.firstAdmissionRevision &&
		session.initialStartupRecoveryLocked(attempt.playbackRevision)
}

// Only the primary, bound GET installs the context marker. Its first worker
// must have run under that same binding; a coalesced alias or work predating the
// PlaybackInfo publication cannot donate a retry. Multiple waiters can see the
// same clean result, but cannot move the deadline or undo consumption.
func (s *Server) recordHLSStartupReceipt(request, work context.Context, session *hlsSession, timeout hlsAccountingTimeout) {
	id := hlsStartupID(work)
	if id == "" {
		return
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	attempt := session.startupAttempt
	lease := mediaPolicyContextLease(work)
	if attempt == nil || attempt.id != id || timeout.revision != attempt.firstAdmissionRevision ||
		!attempt.claimUntil.IsZero() || !attempt.currentOutcomeLocked(session) || request.Err() != nil ||
		lease == nil || lease.ctx.Err() != nil || s.correlatedHLSPlaybackStopped(transcode.Spec{Scope: session.key.scope, Plan: session.key.plan}) {
		return
	}
	attempt.claimUntil = time.Now().Add(hlsStartupRecoveryTTL)
}

func validHLSStartupID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Server) validHLSStartupReceiptLocked(ctx context.Context, session *hlsSession, attempt *hlsStartupAttempt) bool {
	return !attempt.consumed && time.Now().Before(attempt.claimUntil) && attempt.currentOutcomeLocked(session) && ctx.Err() == nil &&
		!s.correlatedHLSPlaybackStopped(transcode.Spec{Scope: session.key.scope, Plan: session.key.plan})
}

// A single request does the fresh source check for this receipt. Contending
// claims do not borrow media slots or amplify that source read. The claimant
// only reads the immutable deadline and revision outside the session lock.
func (s *Server) beginHLSStartupClaim(ctx context.Context, session *hlsSession, id string) *hlsStartupAttempt {
	session.mu.Lock()
	defer session.mu.Unlock()
	attempt := session.startupAttempt
	if attempt == nil || attempt.id != id || attempt.claiming || !s.validHLSStartupReceiptLocked(ctx, session, attempt) {
		return nil
	}
	attempt.claiming = true
	return attempt
}

// Stop and a new media admission contend with this final check. Neither an
// expired nor a superseded receipt permits media work; even a successful
// claimant must use the original authenticated GET under normal admission.
func (s *Server) finishHLSStartupClaim(ctx context.Context, session *hlsSession, attempt *hlsStartupAttempt, consume bool) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.startupAttempt != attempt || !attempt.claiming {
		return false
	}
	if !consume {
		attempt.claiming = false
		return false
	}
	if !s.validHLSStartupReceiptLocked(ctx, session, attempt) {
		return false
	}
	attempt.consumed = true
	return true
}

func (s *Server) claimHLSStartupRecovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	principal := r.Context().Value(principalKey).(identity.Principal)
	playlistID, attemptID := r.PathValue("PlaylistId"), r.PathValue("AttemptId")
	h := s.hls
	if principal.IsApplicationKey() || r.URL.RawQuery != "" || r.URL.ForceQuery || r.ContentLength != 0 ||
		!validHLSStartupID(playlistID) || !validHLSStartupID(attemptID) || h == nil || !h.enter() {
		s.hlsError(w, r, library.ErrNotFound)
		return
	}
	defer h.requests.Done()
	// Do not take a delivery slot or extend the registration/media lease.
	session, err := h.lookup(playlistID, principal, r.PathValue("Id"), false)
	if err != nil {
		s.hlsError(w, r, err)
		return
	}
	receipt := s.beginHLSStartupClaim(r.Context(), session, attemptID)
	if receipt == nil {
		s.hlsError(w, r, library.ErrNotFound)
		return
	}
	defer s.finishHLSStartupClaim(r.Context(), session, receipt, false)
	ctx, cancel := context.WithDeadline(r.Context(), receipt.claimUntil)
	defer cancel()
	stop := context.AfterFunc(session.ctx, cancel)
	defer stop()
	scope := session.key.scope
	// The narrow A/V-only plan has no manifest or burn subtitles to authorize.
	// Reopen and close the proved source without a media loan, producer
	// reference, throttle update or delivery touch.
	check := func(current library.PlaybackMediaAuthorization) error {
		if err := s.validateHLSPlaybackAuthorization(current, scope, session.key.plan, true); err != nil {
			return err
		}
		if current.Play.State != "Prepared" || current.Play.PlaybackRevision != receipt.playbackRevision || current.Source.ETag != session.key.stamp {
			return library.ErrNotFound
		}
		if !principalPlanBitrateAllowed(current.Principal, current.Source, session.key.plan) {
			return library.ErrForbidden
		}
		return nil
	}
	file, opened, err := s.library.AuthorizePlaybackMediaForChecked(ctx, principal, scope.PlaySessionID, scope.ItemID, scope.SourceID, false, check)
	if err == nil {
		err = file.Close()
	}
	if err == nil {
		// Permission can change while the file is opening. Spend the receipt
		// under the fresh catalog authority, after I/O and before replying.
		err = s.library.CompletePlaybackMediaAuthorization(ctx, principal, scope.PlaySessionID, opened.Source,
			func(current library.PlaybackMediaAuthorization) error {
				if err := check(current); err != nil {
					return err
				}
				if !s.finishHLSStartupClaim(ctx, session, receipt, true) {
					return library.ErrNotFound
				}
				return nil
			})
	}
	if err != nil {
		switch {
		case errors.Is(err, identity.ErrUnauthorized), errors.Is(err, library.ErrForbidden):
		case errors.Is(err, library.ErrSourceChanged), errors.Is(ctx.Err(), context.DeadlineExceeded):
			err = library.ErrNotFound
		case errors.Is(err, library.ErrBusy):
			err = transcode.ErrBusy
		}
		s.hlsError(w, r, err)
		return
	}
	// Only the successfully completed authority transaction arms the optional
	// playlist wait. Consumption alone can survive a failed transaction.
	session.mu.Lock()
	if session.matchesStartupAttemptLocked(attemptID) && receipt.currentOutcomeLocked(session) && ctx.Err() == nil {
		receipt.granted = true
	}
	session.mu.Unlock()
	jsonResponse(w, http.StatusOK, struct {
		RetryAfterMS int `json:"RetryAfterMs"`
	}{RetryAfterMS: 1000})
}
