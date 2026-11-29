package server

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/transcode"
)

func TestHLSStartupRecoveryPlan(t *testing.T) {
	plan := transcode.Plan{Container: "ts", DurationTicks: 10_000_000, HLS: transcode.HLSPlan{SegmentType: "mpegts"}}
	if !hlsStartupRecoveryPlan(plan) {
		t.Fatal("finite single-rendition MPEG-TS should be eligible")
	}
	for name, mutate := range map[string]func(*transcode.Plan){
		"audio":              func(p *transcode.Plan) { p.VideoStreamIndex = -1 },
		"unbounded":          func(p *transcode.Plan) { p.DurationTicks = 0 },
		"stream":             func(p *transcode.Plan) { p.SourceMode = "stream" },
		"progressive":        func(p *transcode.Plan) { p.OutputMode = "progressive" },
		"fmp4":               func(p *transcode.Plan) { p.HLS.SegmentType = "fmp4" },
		"legacy":             func(p *transcode.Plan) { p.HLS.SegmentType = "" },
		"adaptive":           func(p *transcode.Plan) { p.HLS.RenditionCount = 2 },
		"manifest subtitles": func(p *transcode.Plan) { p.HLS.Subtitles.Count = 1 },
		"burn subtitles":     func(p *transcode.Plan) { p.Subtitle.Mode = "burn" },
		"partial window":     func(p *transcode.Plan) { p.HLS.Window.EndTicks = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			candidate := plan
			mutate(&candidate)
			if hlsStartupRecoveryPlan(candidate) {
				t.Fatal("unqualified output should not receive startup recovery")
			}
		})
	}
}

func TestHLSStartupReceiptDoesNotRearm(t *testing.T) {
	request := context.Background()
	work := context.WithValue(request, mediaPolicyLeaseContextKey{}, &mediaPolicyLease{ctx: request})
	work = context.WithValue(work, hlsStartupAttemptContextKey{}, "issued")
	s := &Server{}
	session := &hlsSession{ctx: request, admissionRevision: 3,
		demand:         hlsPlaybackDemand{initialized: true, state: "Prepared", revision: 1},
		startupAttempt: &hlsStartupAttempt{id: "issued", playbackRevision: 1, firstAdmissionRevision: 3}}
	clean := hlsAccountingTimeout{revision: 3}
	claimable := func() bool {
		claim := s.beginHLSStartupClaim(request, session, "issued")
		if claim == nil {
			return false
		}
		s.finishHLSStartupClaim(request, session, claim, false)
		return true
	}
	s.recordHLSStartupReceipt(request, work, session, clean)
	if claimable() {
		t.Fatal("an unrelated worker became a receipt")
	}
	session.startupAttempt.firstAdmission = true
	s.recordHLSStartupReceipt(request, work, session, hlsAccountingTimeout{revision: 2})
	if claimable() {
		t.Fatal("an obsolete clean timeout became a receipt")
	}
	s.recordHLSStartupReceipt(request, work, session, clean)
	if !claimable() {
		t.Fatal("clean first timeout was not claimable")
	}
	deadline := session.startupAttempt.claimUntil
	var consumed atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			s.recordHLSStartupReceipt(request, work, session, clean)
			if claim := s.beginHLSStartupClaim(request, session, "issued"); claim != nil {
				if s.finishHLSStartupClaim(request, session, claim, true) {
					consumed.Add(1)
				}
				s.finishHLSStartupClaim(request, session, claim, false)
			}
		})
	}
	wg.Wait()
	if consumed.Load() != 1 || claimable() || session.startupAttempt.claimUntil != deadline {
		t.Fatal("coalesced results refreshed the deadline or did not consume exactly once")
	}
	session.admissionRevision++
	s.recordHLSStartupReceipt(request, work, session, hlsAccountingTimeout{revision: 4})
	if claimable() {
		t.Fatal("a second admission attempt rearmed recovery")
	}
}

func TestHLSStartupReceiptExpiryAndInvalidation(t *testing.T) {
	for name, mutate := range map[string]func(*hlsSession){
		"expired":         func(s *hlsSession) { s.startupAttempt.claimUntil = time.Now().Add(-time.Second) },
		"stopped":         func(s *hlsSession) { s.closed = true },
		"new report":      func(s *hlsSession) { s.demand.revision++ },
		"new producer":    func(s *hlsSession) { s.generatedProducerStarted = true },
		"new admission":   func(s *hlsSession) { s.admissionRevision++ },
		"new negotiation": func(s *hlsSession) { s.startupAttempt = &hlsStartupAttempt{id: "another"} },
	} {
		t.Run(name, func(t *testing.T) {
			request := context.Background()
			session := &hlsSession{ctx: request, admissionRevision: 3,
				demand:         hlsPlaybackDemand{initialized: true, state: "Prepared", revision: 1},
				startupAttempt: &hlsStartupAttempt{id: "issued", playbackRevision: 1, firstAdmissionRevision: 3, firstAdmission: true, claimUntil: time.Now().Add(time.Minute)}}
			s := &Server{}
			claim := s.beginHLSStartupClaim(request, session, "issued")
			if claim == nil || s.beginHLSStartupClaim(request, session, "issued") != nil {
				t.Fatal("initial receipt did not have one source-check owner")
			}
			mutate(session)
			if s.finishHLSStartupClaim(request, session, claim, true) {
				t.Fatal("obsolete receipt was consumed")
			}
			s.finishHLSStartupClaim(request, session, claim, false)
			if s.beginHLSStartupClaim(request, session, "issued") != nil {
				t.Fatal("a failed claim revived an invalid receipt")
			}
		})
	}
}

func TestHLSStartupAttemptReplacementCancelsOnlyTaggedAdmission(t *testing.T) {
	ctx := context.Background()
	play := library.PlaySession{ID: "play", AuthSessionID: "auth", ItemID: "movie", MediaSourceID: "source", State: "Prepared"}
	scope := playbackScopeForSession(play)
	session := &hlsSession{id: "registration", ctx: ctx, demand: hlsPlaybackDemand{initialized: true, state: "Prepared"},
		key: hlsKey{scope: scope, plan: transcode.Plan{Container: "ts", DurationTicks: 100, HLS: transcode.HLSPlan{SegmentType: "mpegts"}}}}
	h := &hlsRuntime{server: &Server{}, byScope: map[transcode.Scope]map[string]*hlsSession{scope: {session.id: session}}}
	first, superseded := h.replaceStartupAttempt(ctx, 1, play, session, 0)
	if superseded || !validHLSStartupID(first) {
		t.Fatal("initial attempt ID was not issued")
	}
	tagged := context.WithValue(ctx, hlsStartupAttemptContextKey{}, first)
	pending := newHLSAdmission(tagged, session, transcode.Spec{}, -1, -1)
	defer pending.stopSession()
	defer pending.cancel()
	session.admission = pending
	second, superseded := h.replaceStartupAttempt(ctx, 2, play, session, 1)
	if superseded || !validHLSStartupID(second) || first == second || pending.ctx.Err() == nil || session.admissionRevision <= pending.revision {
		t.Fatal("replacement did not fence the old tagged admission")
	}
	if session.hasStartupAttempt(first) || !session.hasStartupAttempt(second) || session.startupAttempt.start != 1 {
		t.Fatal("replacement published an incorrect URL binding")
	}

	untagged := newHLSAdmission(ctx, session, transcode.Spec{}, -1, -1)
	defer untagged.stopSession()
	defer untagged.cancel()
	session.admission = untagged
	h.replaceStartupAttempt(ctx, 3, play, nil, 0)
	if untagged.ctx.Err() != nil || session.startupAttempt != nil {
		t.Fatal("a non-opted negotiation cancelled unrelated media or retained recovery")
	}
	h.generatedWindowsEnabled = true
	if id, superseded := h.replaceStartupAttempt(ctx, 4, play, session, 0); id != "" || superseded {
		t.Fatal("current generated-window mode did not remain ineligible for whole-producer recovery")
	}
}

func TestHLSStartupLateNegotiationCannotReplaceNewerOffer(t *testing.T) {
	ctx := context.Background()
	play := library.PlaySession{ID: "play", AuthSessionID: "auth", ItemID: "movie", MediaSourceID: "source", State: "Prepared"}
	scope := playbackScopeForSession(play)
	plan := transcode.Plan{Container: "ts", DurationTicks: 10, HLS: transcode.HLSPlan{SegmentType: "mpegts"}}
	demand := hlsPlaybackDemand{initialized: true, state: "Prepared"}
	chosen := &hlsSession{id: "new", ctx: ctx, demand: demand, key: hlsKey{scope: scope, plan: plan}}
	otherOutput := &hlsSession{id: "old", ctx: ctx, demand: demand, key: hlsKey{scope: scope, plan: plan}}
	h := &hlsRuntime{server: &Server{}, byScope: map[transcode.Scope]map[string]*hlsSession{scope: {chosen.id: chosen}}}
	id, superseded := h.replaceStartupAttempt(ctx, 2, play, chosen, 1)
	if superseded || !validHLSStartupID(id) {
		t.Fatal("newer negotiation has no offer")
	}
	pending := newHLSAdmission(context.WithValue(ctx, hlsStartupAttemptContextKey{}, id), chosen, transcode.Spec{}, -1, -1)
	defer pending.stopSession()
	defer pending.cancel()
	chosen.admission = pending
	// The older request can register a different output after the newer
	// response, or have no eligible output at all.
	h.byScope[scope][otherOutput.id] = otherOutput
	for _, stale := range []*hlsSession{otherOutput, chosen, nil} {
		if issued, superseded := h.replaceStartupAttempt(ctx, 1, play, stale, 0); issued != "" || !superseded || !chosen.hasStartupAttempt(id) || pending.ctx.Err() != nil {
			t.Fatal("late response replaced or cancelled the current startup")
		}
	}
	h.replaceStartupAttempt(ctx, 3, play, nil, 0)
	if issued, superseded := h.replaceStartupAttempt(ctx, 2, play, chosen, 1); issued != "" || !superseded || chosen.startupAttempt != nil || pending.ctx.Err() == nil {
		t.Fatal("late response revived recovery after a newer non-recoverable negotiation")
	}
}

func TestHLSStartupNegotiationFenceLifetimeAndScope(t *testing.T) {
	ctx := context.Background()
	play := library.PlaySession{ID: "play", AuthSessionID: "auth", ItemID: "movie", MediaSourceID: "source"}
	scope := playbackScopeForSession(play)
	h := &hlsRuntime{}
	first, err := h.holdStartupNegotiation(scope)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.holdStartupNegotiation(scope)
	if err != nil {
		first()
		t.Fatal(err)
	}
	first()
	if len(h.startupNegotiationFences) != 1 {
		t.Fatal("an overlapping request lost its shared fence")
	}
	otherPlay := play
	otherPlay.ID = "other"
	otherAuth := play
	otherAuth.AuthSessionID = "other-auth"
	h.replaceStartupAttempt(ctx, 4, otherPlay, nil, 0)
	h.replaceStartupAttempt(ctx, 3, otherAuth, nil, 0)
	if _, superseded := h.replaceStartupAttempt(ctx, 2, play, nil, 0); superseded || len(h.startupNegotiationFences) != 1 {
		t.Fatal("a different play reference or authentication session interfered with the canonical scope")
	}
	if _, superseded := h.replaceStartupAttempt(ctx, 1, play, nil, 0); !superseded {
		t.Fatal("the older negotiation outlived a newer publication")
	}
	if h.latestStartupNegotiationLocked(scope) != 0 {
		t.Fatal("the pending-only fence affected registered-media cleanup")
	}
	second()
	if len(h.startupNegotiationFences) != 0 {
		t.Fatal("the last overlapping request retained its fence")
	}
}

func TestHLSStartupNegotiationFenceCapacity(t *testing.T) {
	h := &hlsRuntime{}
	for index := range maxHLSSessions {
		release, err := h.holdStartupNegotiation(transcode.Scope{PlaySessionID: strconv.Itoa(index)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
	if _, err := h.holdStartupNegotiation(transcode.Scope{PlaySessionID: "new"}); !errors.Is(err, transcode.ErrBusy) {
		t.Fatalf("new scope did not respect the fence capacity: %v", err)
	}
	if release, err := h.holdStartupNegotiation(transcode.Scope{PlaySessionID: "0"}); err != nil {
		t.Fatal("an existing scope could not share its fence at capacity")
	} else {
		release()
	}
}

func TestHLSStartupPermanentDenialReleasesOnlyCurrentPolicy(t *testing.T) {
	for _, superseded := range []bool{false, true} {
		name := "current"
		if superseded {
			name = "older published output"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			principal := mediaPolicyTestPrincipal(1)
			scope := mediaPolicyTestScope(principal, "play")
			session := &hlsSession{id: "registration", key: hlsKey{scope: scope}, ctx: ctx, cancel: cancel, principal: principal,
				generatedProducerStarted: true, startupNegotiation: 1, startupAttempt: &hlsStartupAttempt{id: "tagged", negotiation: 1}}
			s := &Server{}
			s.hls = &hlsRuntime{server: s, sessions: map[string]*hlsSession{session.id: session},
				byScope: map[transcode.Scope]map[string]*hlsSession{scope: {session.id: session}}}
			defer s.stopMediaPolicy()
			work, release, err := s.acquireMediaPolicy(ctx, principal, scope)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			s.touchMediaPolicy(work, principal, scope)
			if superseded {
				play := library.PlaySession{ID: scope.PlaySessionID, UserID: scope.UserID, AuthSessionID: scope.AuthSessionID, DeviceID: scope.DeviceID,
					ItemID: scope.ItemID, MediaSourceID: scope.SourceID, State: "Playing"}
				s.hls.replaceStartupAttempt(ctx, 2, play, nil, 0)
			}
			// Initial authority checks do not yet have a request policy lease.
			request := context.WithValue(ctx, hlsStartupAttemptContextKey{}, "tagged")
			s.retireHLSAuthorizationFailure(request, session)
			leaseRetired := mediaPolicyContextLease(work).ctx.Err() != nil
			if session.hasStartupAttempt("tagged") || leaseRetired != !superseded {
				t.Fatal("permanent denial did not retire exactly the owned startup resources")
			}
		})
	}
}

func TestHLSStartupObsoleteAuthorizationAndPolicyFailuresAreInert(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	principal := mediaPolicyTestPrincipal(1)
	scope := mediaPolicyTestScope(principal, "play")
	plan := transcode.Plan{Container: "ts", DurationTicks: 10, HLS: transcode.HLSPlan{SegmentType: "mpegts"}}
	session := &hlsSession{id: "registration", key: hlsKey{scope: scope, plan: plan}, ctx: ctx, cancel: cancel,
		demand: hlsPlaybackDemand{initialized: true, state: "Prepared"}, startupAttempt: &hlsStartupAttempt{id: "old"}}
	s := &Server{}
	s.hls = &hlsRuntime{server: s, sessions: map[string]*hlsSession{session.id: session},
		byScope: map[transcode.Scope]map[string]*hlsSession{scope: {session.id: session}}}
	defer s.stopMediaPolicy()
	old := context.WithValue(ctx, hlsStartupAttemptContextKey{}, "old")
	work, release, err := s.acquireHLSArtifactMediaPolicy(old, principal, session)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	play := library.PlaySession{ID: scope.PlaySessionID, UserID: scope.UserID, AuthSessionID: scope.AuthSessionID, DeviceID: scope.DeviceID,
		ItemID: scope.ItemID, MediaSourceID: scope.SourceID, State: "Prepared"}
	id, superseded := s.hls.replaceStartupAttempt(ctx, 1, play, session, 1)
	if superseded || !validHLSStartupID(id) {
		t.Fatal("replacement did not publish an attempt")
	}
	if _, _, err := s.acquireHLSArtifactMediaPolicy(old, principal, session); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("obsolete request was admitted: %v", err)
	}
	// The old origin may fail during its initial authority check, during
	// readback after getting a lease, or on an ordinary producer error.
	s.retireHLSAuthorizationFailure(old, session)
	s.retireHLSAuthorizationFailure(work, session)
	s.failHLSMediaPolicy(work, session)
	lease := mediaPolicyContextLease(work)
	if !session.hasStartupAttempt(id) || lease.ctx.Err() != nil || lease.failed {
		t.Fatal("obsolete request retired the replacement or altered its shared lease")
	}
	release()

	current := context.WithValue(ctx, hlsStartupAttemptContextKey{}, id)
	work, release, err = s.acquireHLSArtifactMediaPolicy(current, principal, session)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if mediaPolicyContextLease(work) != lease {
		t.Fatal("current startup did not acquire the ordinary existing lease")
	}
	s.failHLSMediaPolicy(work, session)
	if session.hasStartupAttempt(id) || lease.ctx.Err() == nil {
		t.Fatal("current unshared startup did not roll back its own failed delivery")
	}
}
