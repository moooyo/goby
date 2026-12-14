package playstate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
)

func TestPlaybackIDGenerationFormattingAndJSONSerialization(t *testing.T) {
	seen := make(map[int64]struct{}, 1000)
	for range 1000 {
		id, err := NewPlaybackID()
		if err != nil {
			t.Fatalf("NewPlaybackID: %v", err)
		}
		if id < MinPlaybackID || id > MaxPlaybackID {
			t.Fatalf("NewPlaybackID = %d out of [%d, %d]", id, MinPlaybackID, MaxPlaybackID)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate random playback ID %d", id)
		}
		seen[id] = struct{}{}

		formatted := FormatPlaybackID(id)
		parsed, err := ParsePlaybackID(formatted)
		if err != nil || parsed != id {
			t.Fatalf("ParsePlaybackID(%q) = (%d, %v), want (%d, nil)", formatted, parsed, err, id)
		}
	}

	for _, bad := range []string{"", "   ", "0", "-1", "abc", "12.34"} {
		if _, err := ParsePlaybackID(bad); !errors.Is(err, ErrInvalidPlaybackID) {
			t.Fatalf("ParsePlaybackID(%q) err = %v, want ErrInvalidPlaybackID", bad, err)
		}
	}
	if got := FormatPlaybackID(0); got != "" {
		t.Fatalf("FormatPlaybackID(0) = %q, want empty", got)
	}

	// Verify string-serialized JSON wire encoding (`json:"playback_id,string"`).
	pid := int64(2_345_678_901_234)
	raw, err := json.Marshal(ActiveStream{
		PlaybackID: pid,
		SessionID:  42,
		UserID:     7,
		ItemID:     99,
	})
	if err != nil {
		t.Fatalf("marshal ActiveStream: %v", err)
	}
	wantSub := `"playback_id":"2345678901234"`
	if !strings.Contains(string(raw), wantSub) {
		t.Fatalf("ActiveStream JSON %s missing string-serialized %s", string(raw), wantSub)
	}
	var decoded ActiveStream
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ActiveStream: %v", err)
	}
	if decoded.PlaybackID != pid || decoded.SessionID != 42 {
		t.Fatalf("round-trip ActiveStream = %+v, want PlaybackID=%d SessionID=42", decoded, pid)
	}

	receiptRaw, err := json.Marshal(TerminalReceipt{PlaybackID: pid, Reason: StopReasonNormal})
	if err != nil {
		t.Fatalf("marshal TerminalReceipt: %v", err)
	}
	if !strings.Contains(string(receiptRaw), wantSub) {
		t.Fatalf("TerminalReceipt JSON %s missing string-serialized %s", string(receiptRaw), wantSub)
	}
}

func TestPlaybackVsAuthSessionSeparation_E11(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     2 * time.Minute,
	})
	now := time.Unix(1_700_000_000, 0).UTC()

	// Two tabs sharing the exact same auth SessionID=100 play two distinct items.
	tab1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID:     100,
		UserID:            7,
		ItemID:            101,
		AssetID:           501,
		LogicalDurationMS: 1_000_000,
		Tier:              "direct_play",
		Now:               now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback tab1: %v", err)
	}
	tab2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID:     100,
		UserID:            7,
		ItemID:            202,
		AssetID:           502,
		LogicalDurationMS: 1_000_000,
		Tier:              "cmaf_remux",
		Now:               now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("AdmitPlayback tab2: %v", err)
	}
	if tab1.PlaybackID == tab2.PlaybackID {
		t.Fatalf("distinct tabs received identical playback_id %d", tab1.PlaybackID)
	}
	if got := svc.ActiveCountForUser(7, now.Add(2*time.Second)); got != 2 {
		t.Fatalf("ActiveCountForUser = %d, want 2", got)
	}
	if got := len(svc.ActiveStreamsForUser(7, now.Add(2*time.Second))); got != 2 {
		t.Fatalf("len(ActiveStreamsForUser) = %d, want 2", got)
	}

	// Report progress on both tabs independently.
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tab1.PlaybackID, AuthSessionID: 100, UserID: 7, ItemID: 101,
		PositionMS: 30_000, EventSeq: 1, Now: now.Add(5 * time.Second),
	}); !r.Accepted {
		t.Fatalf("tab1 progress rejected: %+v", r)
	}
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tab2.PlaybackID, AuthSessionID: 100, UserID: 7, ItemID: 202,
		PositionMS: 80_000, EventSeq: 1, Now: now.Add(6 * time.Second),
	}); !r.Accepted {
		t.Fatalf("tab2 progress rejected: %+v", r)
	}

	// Stopping tab1 must NOT remove or disturb tab2 even though both share AuthSessionID=100.
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: tab1.PlaybackID, AuthSessionID: 100, UserID: 7, ItemID: 101,
		PositionMS: 35_000, Reason: StopReasonNormal, EventSeq: 2,
		Now: now.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("StopPlayback tab1: %v", err)
	}

	if got := svc.ActiveCountForUser(7, now.Add(11*time.Second)); got != 1 {
		t.Fatalf("ActiveCountForUser after stopping tab1 = %d, want 1", got)
	}
	if svc.HasActivePlayback(tab1.PlaybackID, now.Add(11*time.Second)) {
		t.Fatal("tab1 should no longer be active after StopPlayback")
	}
	if !svc.HasActivePlayback(tab2.PlaybackID, now.Add(11*time.Second)) {
		t.Fatal("tab2 must remain active after stopping sibling tab1")
	}
	st2, ok := svc.GetPlaybackInstance(tab2.PlaybackID, now.Add(11*time.Second))
	if !ok || st2.PositionMS != 80_000 || st2.ItemID != 202 {
		t.Fatalf("tab2 state corrupted after tab1 stop: ok=%v st=%+v", ok, st2)
	}

	// Explicit logout/auth-session cleanup removes remaining tabs bound to AuthSessionID=100.
	if cleared := svc.ClearActiveStreamsByAuthSession(ctx, 100); cleared != 1 {
		t.Fatalf("ClearActiveStreamsByAuthSession(100) = %d, want 1", cleared)
	}
	if got := svc.ActiveCountForUser(7, now.Add(12*time.Second)); got != 0 {
		t.Fatalf("ActiveCountForUser after auth clear = %d, want 0", got)
	}
}

func TestPreMintedPlaybackIDAndExplicitRenegotiateDistinction(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     2 * time.Minute,
	})
	now := time.Unix(1_700_000_000, 0).UTC()

	// 1. Explicit renegotiate for an unknown playback_id must fail with ErrPlaybackNotFound.
	unknownID, err := NewPlaybackID()
	if err != nil {
		t.Fatalf("NewPlaybackID: %v", err)
	}
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:  unknownID,
		Renegotiate: true,
		UserID:      7,
		ItemID:      42,
		Now:         now,
	}); !errors.Is(err, ErrPlaybackNotFound) {
		t.Fatalf("Renegotiate unknown ID err = %v, want ErrPlaybackNotFound", err)
	}

	// 2. Fresh admission with a pre-minted NewPlaybackID() (used to sign media tickets before admission).
	preMinted, err := NewPlaybackID()
	if err != nil {
		t.Fatalf("NewPlaybackID: %v", err)
	}
	admitted, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        preMinted,
		Renegotiate:       false,
		AuthSessionID:     55,
		UserID:            7,
		ItemID:            42,
		AssetID:           99,
		LogicalDurationMS: 600_000,
		IntentRevision:    1,
		MaxActiveSessions: 1,
		Now:               now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback(pre-minted): %v", err)
	}
	if admitted.PlaybackID != preMinted || admitted.PlanRevision != 1 || admitted.LogicalDurationMS != 600_000 {
		t.Fatalf("unexpected pre-minted admit result: %+v", admitted)
	}
	if admitted.State != PlaybackStatePlanned {
		t.Fatalf("initial admitted state = %q, want planned", admitted.State)
	}

	// 3. Idempotent retry of the same pre-minted ID must NOT consume a second slot.
	retried, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        preMinted,
		Renegotiate:       false,
		AuthSessionID:     55,
		UserID:            7,
		ItemID:            42,
		AssetID:           99,
		LogicalDurationMS: 600_000,
		MaxActiveSessions: 1,
		Now:               now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("retry pre-minted AdmitPlayback: %v", err)
	}
	if !retried.Deduplicated || retried.PlaybackID != preMinted {
		t.Fatalf("expected Deduplicated=true for pre-minted retry, got %+v", retried)
	}

	// 4. Another user cannot hijack the pre-minted ID.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:  preMinted,
		Renegotiate: false,
		UserID:      8,
		ItemID:      42,
		Now:         now.Add(2 * time.Second),
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("wrong-user AdmitPlayback err = %v, want ErrPlaybackMismatch", err)
	}

	// 5. Confirm presentation, then explicitly renegotiate track/asset while at cap=1.
	if conf, err := svc.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
		PlaybackID: preMinted, AuthSessionID: 55, UserID: 7, ItemID: 42, IntentRevision: 2, Now: now.Add(3 * time.Second),
	}); err != nil || !conf.Accepted {
		t.Fatalf("ConfirmPlaybackPresented = (%+v, %v)", conf, err)
	}

	// Stale intent revision on explicit renegotiation is rejected.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:     preMinted,
		Renegotiate:    true,
		AuthSessionID:  55,
		UserID:         7,
		ItemID:         42,
		IntentRevision: 1,
		Now:            now.Add(4 * time.Second),
	}); !errors.Is(err, ErrStaleIntentRevision) {
		t.Fatalf("stale renegotiate err = %v, want ErrStaleIntentRevision", err)
	}

	reneg, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:        preMinted,
		Renegotiate:       true,
		AuthSessionID:     55,
		UserID:            7,
		ItemID:            42,
		AssetID:           100,
		IntentRevision:    3,
		MaxActiveSessions: 1,
		Now:               now.Add(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("explicit renegotiate: %v", err)
	}
	if !reneg.Renegotiated || reneg.PlanRevision != 2 || reneg.AssetID != 100 || reneg.State != PlaybackStatePresenting {
		t.Fatalf("unexpected renegotiate result: %+v", reneg)
	}

	// 6. After terminal stop, neither fresh pre-minted nor explicit renegotiate can revive the instance.
	if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: preMinted, AuthSessionID: 55, UserID: 7, ItemID: 42, PositionMS: 100_000,
		Reason: StopReasonNormal, Now: now.Add(10 * time.Second),
	}); err != nil {
		t.Fatalf("StopPlayback: %v", err)
	}
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID: preMinted, Renegotiate: true, AuthSessionID: 55, UserID: 7, ItemID: 42, Now: now.Add(11 * time.Second),
	}); !errors.Is(err, ErrPlaybackTerminal) {
		t.Fatalf("renegotiate after stop err = %v, want ErrPlaybackTerminal", err)
	}
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID: preMinted, Renegotiate: false, AuthSessionID: 55, UserID: 7, ItemID: 42, Now: now.Add(11 * time.Second),
	}); !errors.Is(err, ErrPlaybackTerminal) {
		t.Fatalf("fresh admit after stop err = %v, want ErrPlaybackTerminal", err)
	}
}

func TestPerUserAdmissionCreateOpDedupeAndStrictUnavailable(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     30 * time.Second,
	})
	now := time.Unix(1_700_000_000, 0).UTC()

	// Admit 2 sessions (cap = 2).
	a1, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		CreateOpID: "create-1", UserID: 7, ItemID: 1, MaxActiveSessions: 2, Now: now,
	})
	if err != nil {
		t.Fatalf("admit 1: %v", err)
	}
	a2, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		CreateOpID: "create-2", UserID: 7, ItemID: 2, MaxActiveSessions: 2, Now: now,
	})
	if err != nil {
		t.Fatalf("admit 2: %v", err)
	}

	// Retry of create-1 at full cap must deduplicate without consuming a 3rd slot.
	a1Retry, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		CreateOpID: "create-1", UserID: 7, ItemID: 1, MaxActiveSessions: 2, Now: now.Add(time.Second),
	})
	if err != nil || !a1Retry.Deduplicated || a1Retry.PlaybackID != a1.PlaybackID {
		t.Fatalf("create-1 retry = (%+v, %v), want Deduplicated PlaybackID=%d", a1Retry, err, a1.PlaybackID)
	}

	// 3rd distinct create hits ErrConcurrencyLimit.
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		CreateOpID: "create-3", UserID: 7, ItemID: 3, MaxActiveSessions: 2, Now: now.Add(time.Second),
	}); !errors.Is(err, ErrConcurrencyLimit) {
		t.Fatalf("3rd admit err = %v, want ErrConcurrencyLimit", err)
	}

	// Releasing a2 frees a slot without creating user_item_state.
	if !svc.ReleasePlayback(ctx, a2.PlaybackID) {
		t.Fatal("ReleasePlayback(a2) = false, want true")
	}
	if _, ok, _ := store.Get(ctx, 7, 2); ok {
		t.Fatal("ReleasePlayback must not create user_item_state")
	}
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		CreateOpID: "create-3", UserID: 7, ItemID: 3, MaxActiveSessions: 2, Now: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("admit after release: %v", err)
	}

	// StrictAdmission reports ErrAdmissionUnavailable on store failure (never silently falls back).
	store.SetAdmissionError(errors.New("pg primary unreachable"))
	if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 4, MaxActiveSessions: 5, StrictAdmission: true, Now: now.Add(3 * time.Second),
	}); !errors.Is(err, ErrAdmissionUnavailable) {
		t.Fatalf("strict admission store err = %v, want ErrAdmissionUnavailable", err)
	}
	store.SetAdmissionError(nil)

	// Legacy store without PlaybackInstanceStore also rejects StrictAdmission.
	legacySvc := NewService(&legacyOnlyStore{data: make(map[userItemKey]ItemState)}, nil, Config{NodeID: "n1"})
	if _, err := legacySvc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 1, StrictAdmission: true, Now: now,
	}); !errors.Is(err, ErrAdmissionUnavailable) {
		t.Fatalf("legacy store StrictAdmission err = %v, want ErrAdmissionUnavailable", err)
	}
}

func TestOrderedProgressRejectionRewindAndPostStopFencing_G7(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     2 * time.Minute,
	})
	now := time.Unix(1_700_000_000, 0).UTC()

	var progressDeltas []ProgressDelta
	svc.OnProgressDelta(func(d ProgressDelta) {
		progressDeltas = append(progressDeltas, d)
	})

	admit, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000,
		IntentRevision: 2, PlanRevision: 2, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}

	// Planned-state keepalive does not emit progress hooks or write user_item_state.
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		State: PlaybackStatePlanned, EventSeq: 1, IntentRevision: 2, PlanRevision: 2,
		Now: now.Add(time.Second),
	}); !r.Accepted {
		t.Fatalf("planned keepalive rejected: %+v", r)
	}
	if len(progressDeltas) != 0 {
		t.Fatalf("planned keepalive emitted %d progress hooks, want 0", len(progressDeltas))
	}

	// Valid presenting progress at seq=2, pos=300s.
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 300_000, EventSeq: 2, IntentRevision: 2, PlanRevision: 2,
		Now: now.Add(5 * time.Second),
	}); !r.Accepted {
		t.Fatalf("seq=2 progress rejected: %+v", r)
	}

	// Duplicate seq=2 and out-of-order seq=1 must be rejected before mutating state.
	for _, seq := range []int64{2, 1} {
		if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
			PositionMS: 999_000, EventSeq: seq, IntentRevision: 2, PlanRevision: 2,
			Now: now.Add(6 * time.Second),
		}); r.Accepted || r.RejectReason != RejectDuplicateSeq {
			t.Fatalf("seq=%d result = %+v, want RejectDuplicateSeq", seq, r)
		}
	}

	// Stale intent revision and stale plan revision rejected.
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 400_000, EventSeq: 3, IntentRevision: 1, PlanRevision: 2,
		Now: now.Add(7 * time.Second),
	}); r.Accepted || r.RejectReason != RejectStaleIntent {
		t.Fatalf("stale intent result = %+v, want RejectStaleIntent", r)
	}
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 400_000, EventSeq: 3, IntentRevision: 2, PlanRevision: 1,
		Now: now.Add(7 * time.Second),
	}); r.Accepted || r.RejectReason != RejectStalePlan {
		t.Fatalf("stale plan result = %+v, want RejectStalePlan", r)
	}

	// Wrong principal rejected.
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 999, ItemID: 42,
		PositionMS: 400_000, EventSeq: 3, IntentRevision: 2, PlanRevision: 2,
		Now: now.Add(7 * time.Second),
	}); r.Accepted || r.RejectReason != RejectPrincipalMismatch {
		t.Fatalf("wrong user result = %+v, want RejectPrincipalMismatch", r)
	}

	// Deliberate rewind at seq=3 (even within same millisecond!) must be accepted (no max-position heuristic).
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 50_000, EventSeq: 3, IntentRevision: 3, PlanRevision: 2,
		Now: now.Add(5 * time.Second),
	}); !r.Accepted {
		t.Fatalf("deliberate rewind rejected: %+v", r)
	}
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	st, ok, _ := store.Get(ctx, 7, 42)
	if !ok || st.PositionMS != 50_000 {
		t.Fatalf("after rewind flush state = (%+v, %v), want PositionMS=50000", st, ok)
	}
	if got := store.GetCount(); got != 1 {
		t.Fatalf("expected 0 DB reads during heartbeats + 1 explicit Get, got %d", got)
	}

	// Commit terminal stop at 120s.
	stopRes, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 120_000, Reason: StopReasonNormal, EventSeq: 4,
		Now: now.Add(15 * time.Second),
	})
	if err != nil {
		t.Fatalf("StopPlayback: %v", err)
	}
	if stopRes.State.PositionMS != 120_000 || stopRes.Receipt.Completed {
		t.Fatalf("unexpected stop result: %+v", stopRes)
	}

	hooksBefore := len(progressDeltas)
	// Delayed progress (both lower seq=3 and runaway timer seq=99) MUST be rejected post-terminal.
	for _, seq := range []int64{3, 99} {
		r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
			PositionMS: 250_000, EventSeq: seq, IntentRevision: 5, PlanRevision: 2,
			Now: now.Add(20 * time.Second),
		})
		if r.Accepted || r.RejectReason != RejectPostTerminal {
			t.Fatalf("post-stop seq=%d result = %+v, want RejectPostTerminal", seq, r)
		}
	}
	if len(progressDeltas) != hooksBefore {
		t.Fatalf("post-stop progress fired hooks (%d -> %d)", hooksBefore, len(progressDeltas))
	}
	if svc.HasActivePlayback(admit.PlaybackID, now.Add(21*time.Second)) {
		t.Fatal("post-stop progress resurrected active stream")
	}
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush after post-stop: %v", err)
	}
	st, _, _ = store.Get(ctx, 7, 42)
	if st.PositionMS != 120_000 {
		t.Fatalf("post-stop flush corrupted PositionMS = %d, want 120000", st.PositionMS)
	}
}

func TestLogicalDurationEnforcedAndCompletionPolicy_E10(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{NodeID: "node-1", FlushInterval: time.Hour})
	now := time.Unix(1_700_000_000, 0).UTC()

	// E10 witness: 8s episode admitted with LogicalDurationMS=8000; truncated browser reports ended at 2s
	// and even attempts to pass truncated LogicalDurationMS=2000. Server MUST enforce 8000ms and NOT complete.
	admitE10, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 10, LogicalDurationMS: 8_000, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback E10: %v", err)
	}
	svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admitE10.PlaybackID, UserID: 7, ItemID: 10,
		PositionMS: 2_000, EventSeq: 1, Now: now.Add(2 * time.Second),
	})
	resE10, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:        admitE10.PlaybackID,
		UserID:            7,
		ItemID:            10,
		PositionMS:        2_000,
		LogicalDurationMS: 2_000, // truncated browser denominator — must be overridden by lease's 8000ms
		Reason:            StopReasonCompleted,
		EventSeq:          2,
		Now:               now.Add(3 * time.Second),
	})
	if err != nil {
		t.Fatalf("StopPlayback E10: %v", err)
	}
	if resE10.Receipt.Completed || resE10.State.Watched || resE10.State.PlayCount != 0 || resE10.State.PositionMS != 2_000 {
		t.Fatalf("E10 truncated stream falsely completed: %+v", resE10)
	}
	if resE10.Receipt.LogicalDurationMS != 8_000 {
		t.Fatalf("receipt LogicalDurationMS = %d, want server-enforced 8000", resE10.Receipt.LogicalDurationMS)
	}

	// Non-completing reasons (error, aborted, superseded, expired) NEVER auto-complete even at 98%.
	for i, reason := range []StopReason{StopReasonError, StopReasonAborted, StopReasonSuperseded, StopReasonExpired} {
		itemID := int64(20 + i)
		adm, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
			UserID: 7, ItemID: itemID, LogicalDurationMS: 100_000, Now: now,
		})
		if err != nil {
			t.Fatalf("admit %s: %v", reason, err)
		}
		res, err := svc.StopPlayback(ctx, StopPlaybackRequest{
			PlaybackID: adm.PlaybackID, UserID: 7, ItemID: itemID,
			PositionMS: 98_000, Reason: reason, Now: now.Add(10 * time.Second),
		})
		if err != nil {
			t.Fatalf("stop %s: %v", reason, err)
		}
		if res.Receipt.Completed || res.State.Watched || res.State.PlayCount != 0 || res.State.PositionMS != 98_000 {
			t.Fatalf("reason %q must not auto-complete: %+v", reason, res)
		}
	}

	// Unknown duration (0) never auto-completes; preserves resume.
	admUnknown, _ := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{UserID: 7, ItemID: 30, Now: now})
	resUnknown, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admUnknown.PlaybackID, UserID: 7, ItemID: 30,
		PositionMS: 50_000, LogicalDurationMS: 0, Reason: StopReasonCompleted, Now: now.Add(5 * time.Second),
	})
	if err != nil || resUnknown.Receipt.Completed || resUnknown.State.Watched || resUnknown.State.PositionMS != 50_000 {
		t.Fatalf("unknown duration stop = (%+v, %v), want preserved resume without completion", resUnknown, err)
	}

	// Positive control: 8s item finishing at 7.5s with StopReasonCompleted marks watched & play_count=1.
	admControl, _ := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 10, LogicalDurationMS: 8_000, Now: now.Add(20 * time.Second),
	})
	resControl, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admControl.PlaybackID, UserID: 7, ItemID: 10,
		PositionMS: 7_500, Reason: StopReasonCompleted, Now: now.Add(28 * time.Second),
	})
	if err != nil || !resControl.Receipt.Completed || !resControl.State.Watched || resControl.State.PlayCount != 1 || resControl.State.PositionMS != 0 {
		t.Fatalf("positive control completion failed: (%+v, %v)", resControl, err)
	}

	// Padding tolerance on StopReasonCompleted vs short-clip truncation guard.
	if !ShouldAutoComplete(StopReasonCompleted, 8_800, 10_000) {
		t.Fatal("expected 8800/10000 (within 2000ms tolerance and >=80%) to auto-complete")
	}
	if ShouldAutoComplete(StopReasonCompleted, 600, 2_500) {
		t.Fatal("24% short-clip truncation must NOT auto-complete")
	}

	// Unpresented planned instance failing before presentation must not create a history row.
	admPlanFail, _ := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 40, LogicalDurationMS: 100_000, Now: now,
	})
	resPlanFail, err := svc.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admPlanFail.PlaybackID, UserID: 7, ItemID: 40,
		PositionMS: 0, Reason: StopReasonError, Now: now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("unpresented stop: %v", err)
	}
	if resPlanFail.Receipt.StateMutated {
		t.Fatalf("unpresented plan failure should have StateMutated=false: %+v", resPlanFail.Receipt)
	}
	if _, exists, _ := store.Get(ctx, 7, 40); exists {
		t.Fatal("unpresented plan failure must not create user_item_state row")
	}
	if !svc.IsPlaybackTerminal(admPlanFail.PlaybackID) {
		t.Fatal("unpresented stopped instance must still be fenced as terminal")
	}
}

func TestCrossNodeDuplicateStopAndProgressBatchFencing_G7(t *testing.T) {
	ctx := context.Background()
	sharedStore := NewMemoryStore()

	// Part 1: Two nodes sharing one store WITHOUT bus delivery (worst-case network partition / race).
	nodeA := NewService(sharedStore, nil, Config{NodeID: "node-a", FlushInterval: time.Hour})
	nodeB := NewService(sharedStore, nil, Config{NodeID: "node-b", FlushInterval: time.Hour})

	var deltaCountA, deltaCountB atomic.Int64
	nodeA.OnDelta(func(st ItemState) {
		if !st.PartialProgress {
			deltaCountA.Add(1)
		}
	})
	nodeB.OnDelta(func(st ItemState) {
		if !st.PartialProgress {
			deltaCountB.Add(1)
		}
	})

	t0 := time.Unix(1_700_000_000, 0).UTC()
	admit, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: t0,
	})
	if err != nil {
		t.Fatalf("nodeA AdmitPlayback: %v", err)
	}

	// nodeA buffers an in-flight heartbeat with a skewed clock (+20s ahead of nodeB!).
	if r := nodeA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 30_000, EventSeq: 1, Now: t0.Add(20 * time.Second),
	}); !r.Accepted {
		t.Fatalf("nodeA progress rejected: %+v", r)
	}

	// nodeB receives StopPlayback at 95% completion.
	stop1, err := nodeB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:    admit.PlaybackID,
		TerminalOpID:  "term-op-1",
		AuthSessionID: 10,
		UserID:        7,
		ItemID:        42,
		PositionMS:    950_000,
		Reason:        StopReasonNormal,
		EventSeq:      2,
		Now:           t0.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("nodeB StopPlayback: %v", err)
	}
	if stop1.Deduplicated || !stop1.Receipt.Completed || stop1.State.PlayCount != 1 || stop1.State.PositionMS != 0 {
		t.Fatalf("unexpected stop1: %+v", stop1)
	}

	// Client retries exact same stop against nodeA -> MUST deduplicate across PG nodes!
	stop2, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:    admit.PlaybackID,
		TerminalOpID:  "term-op-1",
		AuthSessionID: 10,
		UserID:        7,
		ItemID:        42,
		PositionMS:    950_000,
		Reason:        StopReasonNormal,
		EventSeq:      2,
		Now:           t0.Add(12 * time.Second),
	})
	if err != nil {
		t.Fatalf("nodeA retry StopPlayback: %v", err)
	}
	if !stop2.Deduplicated || stop2.State.PlayCount != 1 || !stop2.State.Watched {
		t.Fatalf("expected deduplicated replay with PlayCount=1, got %+v", stop2)
	}
	if deltaCountA.Load() != 0 || deltaCountB.Load() != 1 {
		t.Fatalf("delta hooks = (nodeA=%d, nodeB=%d), want (0, 1)", deltaCountA.Load(), deltaCountB.Load())
	}

	// Reusing the same TerminalOpID on a DIFFERENT playback instance must fail with ErrTerminalOpConflict.
	otherAdmit, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: t0.Add(12 * time.Second),
	})
	if err != nil {
		t.Fatalf("admit other instance: %v", err)
	}
	if _, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: otherAdmit.PlaybackID, TerminalOpID: "term-op-1", AuthSessionID: 10,
		UserID: 7, ItemID: 42, PositionMS: 950_000, Reason: StopReasonNormal,
		Now: t0.Add(13 * time.Second),
	}); !errors.Is(err, ErrTerminalOpConflict) {
		t.Fatalf("reused TerminalOpID on different instance err = %v, want ErrTerminalOpConflict", err)
	}
	if !nodeA.HasActivePlayback(otherAdmit.PlaybackID, t0.Add(13*time.Second)) {
		t.Fatal("otherAdmit should remain active after ErrTerminalOpConflict")
	}

	// Now simulate an in-flight batch flush directly hitting the store for closed admit.PlaybackID
	// (even with a clock skewed +60s into the future!). Durable terminal receipt MUST fence it.
	if err := sharedStore.UpsertProgressBatch(ctx, []ProgressDelta{{
		UserID:         7,
		ItemID:         42,
		PlaybackID:     admit.PlaybackID,
		OwnerVersion:   admit.OwnerVersion,
		PositionMS:     30_000,
		LastPlayedUnix: t0.Add(60 * time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatalf("UpsertProgressBatch: %v", err)
	}
	finalSt, _, _ := sharedStore.Get(ctx, 7, 42)
	if !finalSt.Watched || finalSt.PlayCount != 1 || finalSt.PositionMS != 0 {
		t.Fatalf("stale progress batch penetrated terminal fence: %+v", finalSt)
	}

	// Part 2: Verify cross-node bus propagates terminal fence to peer node immediately.
	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()
	busA := NewService(sharedStore, sharedBus, Config{NodeID: "bus-a", FlushInterval: time.Hour})
	busB := NewService(sharedStore, sharedBus, Config{NodeID: "bus-b", FlushInterval: time.Hour})
	busA.Start(ctx)
	busB.Start(ctx)
	defer busA.Stop()
	defer busB.Stop()

	admBus, err := busA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 99, LogicalDurationMS: 100_000, Now: t0,
	})
	if err != nil {
		t.Fatalf("busA admit: %v", err)
	}
	if _, err := busB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admBus.PlaybackID, UserID: 7, ItemID: 99,
		PositionMS: 40_000, Reason: StopReasonNormal, Now: t0.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("busB stop: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && !busA.IsPlaybackTerminal(admBus.PlaybackID) {
		time.Sleep(5 * time.Millisecond)
	}
	if !busA.IsPlaybackTerminal(admBus.PlaybackID) {
		t.Fatal("busA did not receive cross-node terminal fence from busB")
	}
	if r := busA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admBus.PlaybackID, UserID: 7, ItemID: 99,
		PositionMS: 55_000, EventSeq: 5, Now: t0.Add(6 * time.Second),
	}); r.Accepted || r.RejectReason != RejectPostTerminal {
		t.Fatalf("busA post-stop progress = %+v, want RejectPostTerminal", r)
	}
}

func TestConcurrentSameItemOwnershipVersionAndManualUnwatch_G7(t *testing.T) {
	ctx := context.Background()
	sharedStore := NewMemoryStore()
	nodeA := NewService(sharedStore, nil, Config{NodeID: "node-a", FlushInterval: time.Hour})
	nodeB := NewService(sharedStore, nil, Config{NodeID: "node-b", FlushInterval: time.Hour})

	t0 := time.Unix(1_700_000_000, 0).UTC()

	// Tab A (nodeA) opens item 42 first (owner_version=1), plays to 60s with a +10s skewed clock.
	tabA, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: t0,
	})
	if err != nil {
		t.Fatalf("admit tabA: %v", err)
	}
	nodeA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tabA.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 60_000, EventSeq: 1, Now: t0.Add(10 * time.Second),
	})
	if err := nodeA.Flush(ctx); err != nil {
		t.Fatalf("nodeA flush: %v", err)
	}

	// Tab B (nodeB) opens same item 42 later (owner_version=2) and confirms presentation, plays to 200s (clock at t0+2s!).
	tabB, err := nodeB.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: t0.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("admit tabB: %v", err)
	}
	confB, err := nodeB.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
		PlaybackID: tabB.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42, Now: t0.Add(2 * time.Second),
	})
	if err != nil || !confB.Accepted || confB.OwnerVersion <= tabA.OwnerVersion {
		t.Fatalf("ConfirmPlaybackPresented tabB = (%+v, %v), want OwnerVersion > %d", confB, err, tabA.OwnerVersion)
	}
	nodeB.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tabB.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 200_000, EventSeq: 1, Now: t0.Add(2 * time.Second),
	})
	if err := nodeB.Flush(ctx); err != nil {
		t.Fatalf("nodeB flush: %v", err)
	}

	// Verify Tab B took resume ownership despite nodeA's skewed +10s wall clock.
	st, _, _ := sharedStore.Get(ctx, 7, 42)
	if st.PositionMS != 200_000 || st.ResumeOwnerPlaybackID != tabB.PlaybackID {
		t.Fatalf("Tab B failed to take ownership: %+v", st)
	}

	// Superseded Tab A sends stale progress (65s) and stops -> closes Tab A cleanly without moving Tab B's 200s resume!
	nodeA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: tabA.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 65_000, EventSeq: 2, Now: t0.Add(30 * time.Second),
	})
	if err := nodeA.Flush(ctx); err != nil {
		t.Fatalf("nodeA superseded flush: %v", err)
	}
	st, _, _ = sharedStore.Get(ctx, 7, 42)
	if st.PositionMS != 200_000 {
		t.Fatalf("superseded Tab A progress moved Tab B resume point to %d, want 200000", st.PositionMS)
	}
	stopA, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: tabA.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 65_000, Reason: StopReasonNormal, EventSeq: 3, Now: t0.Add(31 * time.Second),
	})
	if err != nil {
		t.Fatalf("stop tabA: %v", err)
	}
	if stopA.Receipt.StateMutated {
		t.Fatalf("superseded Tab A stop must have StateMutated=false: %+v", stopA.Receipt)
	}
	if nodeA.HasActivePlayback(tabA.PlaybackID, t0.Add(32*time.Second)) {
		t.Fatal("superseded Tab A should be closed locally")
	}
	st, _, _ = sharedStore.Get(ctx, 7, 42)
	if st.PositionMS != 200_000 || st.ResumeOwnerPlaybackID != tabB.PlaybackID {
		t.Fatalf("superseded Tab A stop corrupted Tab B resume point: %+v", st)
	}

	// Tab B finishes -> play_count=1, watched=true.
	stopB, err := nodeB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: tabB.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 950_000, Reason: StopReasonCompleted, EventSeq: 2, Now: t0.Add(40 * time.Second),
	})
	if err != nil || !stopB.State.Watched || stopB.State.PlayCount != 1 {
		t.Fatalf("Tab B completion = (%+v, %v)", stopB, err)
	}

	// Independent Favorite + manual Unwatch remain protected.
	if _, err := nodeB.SetFavorite(ctx, 7, 42, true); err != nil {
		t.Fatalf("SetFavorite: %v", err)
	}
	unwatched, err := nodeB.SetWatched(ctx, 7, 42, false, t0.Add(45*time.Second))
	if err != nil || unwatched.Watched || !unwatched.Favorite || unwatched.PlayCount != 1 {
		t.Fatalf("SetWatched(false) = (%+v, %v)", unwatched, err)
	}

	// Intentional replay with new PlaybackID increments play_count to 2 while preserving Favorite.
	replay, err := nodeB.AdmitPlayback(ctx, AdmitPlaybackRequest{
		UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000, Now: t0.Add(50 * time.Second),
	})
	if err != nil {
		t.Fatalf("admit replay: %v", err)
	}
	replayStop, err := nodeB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: replay.PlaybackID, UserID: 7, ItemID: 42,
		PositionMS: 960_000, Reason: StopReasonNormal, Now: t0.Add(60 * time.Second),
	})
	if err != nil {
		t.Fatalf("stop replay: %v", err)
	}
	if !replayStop.State.Watched || !replayStop.State.Favorite || replayStop.State.PlayCount != 2 || replayStop.State.PositionMS != 0 {
		t.Fatalf("replay completion mismatch: %+v", replayStop.State)
	}
}

func TestActiveCountForUserZeroAllocAt50kStreams_E11(t *testing.T) {
	svc := NewService(NewMemoryStore(), nil, Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     5 * time.Minute,
	})
	now := time.Unix(1_700_000_000, 0).UTC()

	// Seed 50,000 active playback instances across 25,000 users (E11 scenario).
	svc.activeMu.Lock()
	for i := int64(1); i <= 50_000; i++ {
		uid := (i % 25_000) + 1
		pid := MinPlaybackID + i
		svc.setActiveLocked(streamKey{playback: true, id: pid}, ActiveStream{
			PlaybackID: pid,
			SessionID:  uid,
			UserID:     uid,
			ItemID:     i,
			UpdatedAt:  now.Unix(),
		})
	}
	svc.activeMu.Unlock()

	if got := svc.ActiveCountForUser(42, now.Add(time.Second)); got != 2 {
		t.Fatalf("ActiveCountForUser(42) = %d, want 2", got)
	}

	allocs := testing.AllocsPerRun(200, func() {
		if got := svc.ActiveCountForUser(42, now.Add(time.Second)); got != 2 {
			t.Fatalf("unexpected count %d", got)
		}
	})
	if allocs != 0 {
		t.Fatalf("ActiveCountForUser allocated %.1f allocs/op at 50k streams, want 0", allocs)
	}
}

func TestConcurrentProgressAndStopRaceFreedom(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	svc := NewService(store, nil, Config{NodeID: "node-1", FlushInterval: time.Hour})
	now := time.Unix(1_700_000_000, 0).UTC()

	admit, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 77, UserID: 7, ItemID: 42, LogicalDurationMS: 100_000, Now: now,
	})
	if err != nil {
		t.Fatalf("AdmitPlayback: %v", err)
	}

	var wg sync.WaitGroup
	// Concurrent progress reporters.
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 1; i <= 50; i++ {
				svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
					PlaybackID:    admit.PlaybackID,
					AuthSessionID: 77,
					UserID:        7,
					ItemID:        42,
					PositionMS:    int64(i * 1000),
					EventSeq:      int64(worker*100 + i),
					Now:           now.Add(time.Duration(i) * time.Millisecond),
				})
			}
		}(g)
	}
	// Concurrent duplicate stop callers.
	var nonDedupStops atomic.Int64
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, sErr := svc.StopPlayback(ctx, StopPlaybackRequest{
				PlaybackID:    admit.PlaybackID,
				TerminalOpID:  "race-stop",
				AuthSessionID: 77,
				UserID:        7,
				ItemID:        42,
				PositionMS:    95_000,
				Reason:        StopReasonNormal,
				EventSeq:      10_000,
				Now:           now.Add(100 * time.Millisecond),
			})
			if sErr != nil {
				t.Errorf("StopPlayback: %v", sErr)
				return
			}
			if !res.Deduplicated {
				nonDedupStops.Add(1)
			}
		}()
	}
	wg.Wait()

	if nonDedupStops.Load() != 1 {
		t.Fatalf("non-deduplicated stops = %d, want exactly 1", nonDedupStops.Load())
	}
	if err := svc.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if svc.HasActivePlayback(admit.PlaybackID, now.Add(time.Second)) {
		t.Fatal("stopped playback instance remained active after concurrent race")
	}
	st, ok, _ := store.Get(ctx, 7, 42)
	if !ok || !st.Watched || st.PlayCount != 1 || st.PositionMS != 0 {
		t.Fatalf("unexpected final state after concurrent stop race: (%+v, %v)", st, ok)
	}
}

func TestPGStoreV6SQLInvariantsAndNilPoolSafety(t *testing.T) {
	// Verify durable terminal fencing and server-assigned ownership in pgUpsertProgressBatchSQL.
	for _, must := range []string{
		"JOIN catalog_items ci ON ci.id = u.item_id",
		"FROM playback_terminal_receipts ptr",
		"WHERE ptr.playback_id = u.playback_id",
		"resume_owner_playback_id",
		"resume_owner_version",
		"$5::bigint[], $6::bigint[]",
	} {
		if !strings.Contains(pgUpsertProgressBatchSQL, must) {
			t.Errorf("pgUpsertProgressBatchSQL missing %q:\n%s", must, pgUpsertProgressBatchSQL)
		}
	}

	if !strings.Contains(pgSetWatchedTrueSQL, "resume_owner_playback_id") {
		t.Errorf("pgSetWatchedTrueSQL must clear resume_owner_playback_id on position reset")
	}
	for _, must := range []string{"pg_advisory_xact_lock", "'goby_padmit:'"} {
		if !strings.Contains(pgLockUserAdmissionSQL, must) {
			t.Errorf("pgLockUserAdmissionSQL missing %q", must)
		}
	}
	for _, must := range []string{"pg_advisory_xact_lock", "'goby_pstop:'"} {
		if !strings.Contains(pgLockPlaybackStopSQL, must) {
			t.Errorf("pgLockPlaybackStopSQL missing %q", must)
		}
	}
	if !strings.Contains(pgInsertActiveLeaseSQL, "logical_duration_ms") {
		t.Errorf("pgInsertActiveLeaseSQL must persist logical_duration_ms")
	}
	if !strings.Contains(pgGetLeaseForStopSQL, "logical_duration_ms") {
		t.Errorf("pgGetLeaseForStopSQL must return logical_duration_ms for stop enforcement")
	}
	if !strings.Contains(pgGetLeaseForStopSQL, "FOR UPDATE") {
		t.Errorf("pgGetLeaseForStopSQL must lock lease row FOR UPDATE")
	}
	if !strings.Contains(pgFindTerminalReceiptByOpSQL, "terminal_op_id") {
		t.Errorf("pgFindTerminalReceiptByOpSQL must detect terminal_op_id collisions across instances")
	}
	if !strings.Contains(pgInsertTerminalReceiptSQL, "INSERT INTO playback_terminal_receipts") {
		t.Errorf("pgInsertTerminalReceiptSQL missing target table")
	}
	for _, must := range []string{"playback_id, stop_reason", "NULLIF($11::bigint, 0)"} {
		if !strings.Contains(pgInsertPlaybackEventSQL, must) {
			t.Errorf("pgInsertPlaybackEventSQL missing %q", must)
		}
	}
	for _, must := range []string{"playback_id, stop_reason", "$11::bigint[], $12::text[]"} {
		if !strings.Contains(pgInsertPlaybackEventBatchSQL, must) {
			t.Errorf("pgInsertPlaybackEventBatchSQL missing %q", must)
		}
	}

	// Verify nil-pool safety on all PlaybackInstanceStore methods.
	ctx := context.Background()
	store := NewPGStore(nil)
	if _, err := store.AdmitPlaybackLease(ctx, AdmitPlaybackRequest{UserID: 1, ItemID: 2}, time.Now()); !errors.Is(err, ErrAdmissionUnavailable) {
		t.Fatalf("nil-pool AdmitPlaybackLease err = %v, want ErrAdmissionUnavailable", err)
	}
	if _, ok, err := store.LookupActivePlaybackLease(ctx, 1, time.Now()); err != nil || ok {
		t.Fatalf("nil-pool LookupActivePlaybackLease = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := store.ConfirmPlaybackPresented(ctx, 1, 10, 1, 2, time.Now()); !errors.Is(err, ErrAdmissionUnavailable) {
		t.Fatalf("nil-pool ConfirmPlaybackPresented err = %v, want ErrAdmissionUnavailable", err)
	}
	if err := store.RenewPlaybackLeases(ctx, []LeaseHeartbeatUpdate{{PlaybackID: 1, State: PlaybackStatePresenting, ExpiresAt: time.Now()}}); err != nil {
		t.Fatalf("nil-pool RenewPlaybackLeases err = %v, want nil", err)
	}
	if err := store.ReleasePlaybackLease(ctx, 1); err != nil {
		t.Fatalf("nil-pool ReleasePlaybackLease err = %v, want nil", err)
	}
	if _, err := store.CommitPlaybackStop(ctx, StopPlaybackRequest{PlaybackID: 1, UserID: 1, ItemID: 2}, true, 1); !errors.Is(err, ErrAdmissionUnavailable) {
		t.Fatalf("nil-pool CommitPlaybackStop err = %v, want ErrAdmissionUnavailable", err)
	}
	if _, ok, err := store.GetTerminalReceipt(ctx, 1); err != nil || ok {
		t.Fatalf("nil-pool GetTerminalReceipt = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestCrossNodeAuthSessionAndUnknownIDValidation(t *testing.T) {
	ctx := context.Background()
	sharedStore := NewMemoryStore()
	nodeA := NewService(sharedStore, nil, Config{NodeID: "node-a", FlushInterval: time.Hour, ActiveTTL: 2 * time.Minute})
	nodeB := NewService(sharedStore, nil, Config{NodeID: "node-b", FlushInterval: time.Hour, ActiveTTL: 2 * time.Minute})
	now := time.Unix(1_700_000_000, 0).UTC()

	// 1. Unknown/forged PlaybackID on progress and stop must never create active state, receipt, or user_item_state.
	forgedID, _ := NewPlaybackID()
	if r := nodeA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: forgedID, AuthSessionID: 100, UserID: 7, ItemID: 42,
		PositionMS: 50_000, EventSeq: 1, Now: now,
	}); r.Accepted || r.RejectReason != RejectUnknownPlayback {
		t.Fatalf("forged progress = %+v, want RejectUnknownPlayback", r)
	}
	if nodeA.HasActivePlayback(forgedID, now) {
		t.Fatal("forged progress must not create active playback entry")
	}
	if _, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: forgedID, AuthSessionID: 100, UserID: 7, ItemID: 42,
		PositionMS: 95_000, LogicalDurationMS: 100_000, Reason: StopReasonNormal, Now: now,
	}); !errors.Is(err, ErrPlaybackNotFound) {
		t.Fatalf("forged stop err = %v, want ErrPlaybackNotFound", err)
	}
	if _, hasReceipt, _ := nodeA.GetTerminalReceipt(ctx, forgedID); hasReceipt {
		t.Fatal("forged stop must not create terminal receipt")
	}
	if _, hasState, _ := sharedStore.Get(ctx, 7, 42); hasState {
		t.Fatal("forged stop must not create user_item_state")
	}

	// 2. Admit on nodeA bound to AuthSessionID=100; validate cross-node auth_session_id enforcement on nodeB.
	admit, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 100, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000,
		IntentRevision: 2, PlanRevision: 1, Now: now,
	})
	if err != nil {
		t.Fatalf("nodeA AdmitPlayback: %v", err)
	}

	// Different AuthSessionID (200) for same user/item on nodeB must be rejected on progress, confirm, renegotiate, and stop.
	if r := nodeB.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 200, UserID: 7, ItemID: 42,
		PositionMS: 20_000, EventSeq: 1, IntentRevision: 2, Now: now.Add(time.Second),
	}); r.Accepted || r.RejectReason != RejectPrincipalMismatch {
		t.Fatalf("wrong auth_session progress on nodeB = %+v, want RejectPrincipalMismatch", r)
	}
	if conf, err := nodeB.ConfirmPlaybackPresented(ctx, ConfirmPresentedRequest{
		PlaybackID: admit.PlaybackID, AuthSessionID: 200, UserID: 7, ItemID: 42, Now: now.Add(time.Second),
	}); err != nil || conf.Accepted || conf.RejectReason != RejectPrincipalMismatch {
		t.Fatalf("wrong auth_session confirm on nodeB = (%+v, %v), want RejectPrincipalMismatch", conf, err)
	}
	if _, err := nodeB.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID: admit.PlaybackID, Renegotiate: true, AuthSessionID: 200, UserID: 7, ItemID: 42, Now: now.Add(time.Second),
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("wrong auth_session renegotiate on nodeB err = %v, want ErrPlaybackMismatch", err)
	}
	if _, err := nodeB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admit.PlaybackID, AuthSessionID: 200, UserID: 7, ItemID: 42,
		PositionMS: 20_000, Reason: StopReasonNormal, Now: now.Add(time.Second),
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("wrong auth_session stop on nodeB err = %v, want ErrPlaybackMismatch", err)
	}

	// Matching AuthSessionID (100) on nodeB hydrates the lease cleanly and accepts progress!
	if r := nodeB.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 100, UserID: 7, ItemID: 42,
		PositionMS: 45_000, EventSeq: 1, IntentRevision: 2, Now: now.Add(2 * time.Second),
	}); !r.Accepted {
		t.Fatalf("valid cross-node progress on nodeB rejected: %+v", r)
	}

	// Stop on nodeB with matching AuthSessionID=100 succeeds; replay with wrong AuthSessionID=200 fails.
	if _, err := nodeB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admit.PlaybackID, TerminalOpID: "op-auth-check", AuthSessionID: 100,
		UserID: 7, ItemID: 42, PositionMS: 50_000, EventSeq: 2, IntentRevision: 2,
		Reason: StopReasonNormal, Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("valid cross-node stop on nodeB: %v", err)
	}
	if _, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admit.PlaybackID, TerminalOpID: "op-auth-check", AuthSessionID: 200,
		UserID: 7, ItemID: 42, PositionMS: 50_000, EventSeq: 2,
		Reason: StopReasonNormal, Now: now.Add(6 * time.Second),
	}); !errors.Is(err, ErrPlaybackMismatch) {
		t.Fatalf("wrong auth_session stop replay err = %v, want ErrPlaybackMismatch", err)
	}
}

func TestStaleStopUnpresentedFalseAndEmbyZeroSeq(t *testing.T) {
	ctx := context.Background()
	sharedStore := NewMemoryStore()
	nodeA := NewService(sharedStore, nil, Config{NodeID: "node-a", FlushInterval: time.Hour, ActiveTTL: 2 * time.Minute})
	nodeB := NewService(sharedStore, nil, Config{NodeID: "node-b", FlushInterval: time.Hour, ActiveTTL: 2 * time.Minute})
	now := time.Unix(1_700_000_000, 0).UTC()

	// 1. Stale stop rejection (older intent_revision, older plan_revision, and event_seq <= accepted),
	//    verified both locally on nodeA and cross-node on nodeB after Flush syncs lease revisions.
	admit, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, LogicalDurationMS: 1_000_000,
		IntentRevision: 3, PlanRevision: 2, Now: now,
	})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if r := nodeA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 100_000, EventSeq: 5, IntentRevision: 3, PlanRevision: 2, Now: now.Add(2 * time.Second),
	}); !r.Accepted {
		t.Fatalf("progress seq=5 rejected: %+v", r)
	}
	if err := nodeA.Flush(ctx); err != nil {
		t.Fatalf("nodeA Flush: %v", err)
	}

	staleCases := []struct {
		name string
		svc  *Service
		req  StopPlaybackRequest
	}{
		{
			name: "local stale intent",
			svc:  nodeA,
			req: StopPlaybackRequest{
				PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
				PositionMS: 100_000, EventSeq: 6, IntentRevision: 2, PlanRevision: 2, Now: now.Add(3 * time.Second),
			},
		},
		{
			name: "local stale plan",
			svc:  nodeA,
			req: StopPlaybackRequest{
				PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
				PositionMS: 100_000, EventSeq: 6, IntentRevision: 3, PlanRevision: 1, Now: now.Add(3 * time.Second),
			},
		},
		{
			name: "local stale event_seq",
			svc:  nodeA,
			req: StopPlaybackRequest{
				PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
				PositionMS: 100_000, EventSeq: 5, IntentRevision: 3, PlanRevision: 2, Now: now.Add(3 * time.Second),
			},
		},
		{
			name: "cross-node stale intent",
			svc:  nodeB,
			req: StopPlaybackRequest{
				PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
				PositionMS: 100_000, EventSeq: 6, IntentRevision: 2, PlanRevision: 2, Now: now.Add(3 * time.Second),
			},
		},
		{
			name: "cross-node stale event_seq",
			svc:  nodeB,
			req: StopPlaybackRequest{
				PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
				PositionMS: 100_000, EventSeq: 4, IntentRevision: 3, PlanRevision: 2, Now: now.Add(3 * time.Second),
			},
		},
	}
	for _, tc := range staleCases {
		if _, err := tc.svc.StopPlayback(ctx, tc.req); !errors.Is(err, ErrStaleStop) {
			t.Fatalf("%s: err = %v, want ErrStaleStop", tc.name, err)
		}
		if _, hasReceipt, _ := tc.svc.GetTerminalReceipt(ctx, admit.PlaybackID); hasReceipt {
			t.Fatalf("%s: stale stop created terminal receipt", tc.name)
		}
		if !nodeA.HasActivePlayback(admit.PlaybackID, now.Add(4*time.Second)) {
			t.Fatalf("%s: stale stop closed active playback", tc.name)
		}
	}

	// Valid stop with EventSeq=6, IntentRevision=3, PlanRevision=2 succeeds.
	if _, err := nodeB.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: admit.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 42,
		PositionMS: 150_000, EventSeq: 6, IntentRevision: 3, PlanRevision: 2,
		Reason: StopReasonNormal, Now: now.Add(5 * time.Second),
	}); err != nil {
		t.Fatalf("valid stop after stale rejections: %v", err)
	}

	// 2. Native Presented=false on unpresented plan with non-zero PositionMS must NEVER write resume.
	presentedFalse := false
	unpres, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 42, PositionMS: 150_000,
		LogicalDurationMS: 1_000_000, Now: now.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("admit unpresented: %v", err)
	}
	resUnpres, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID:    unpres.PlaybackID,
		AuthSessionID: 10,
		UserID:        7,
		ItemID:        42,
		PositionMS:    980_000, // even near-end non-zero position must not write when Presented=false!
		Reason:        StopReasonCompleted,
		Presented:     &presentedFalse,
		Now:           now.Add(11 * time.Second),
	})
	if err != nil {
		t.Fatalf("stop unpresented: %v", err)
	}
	if resUnpres.Receipt.StateMutated || resUnpres.Receipt.Completed {
		t.Fatalf("Presented=false stop mutated state: %+v", resUnpres.Receipt)
	}
	st42, _, _ := sharedStore.Get(ctx, 7, 42)
	if st42.PositionMS != 150_000 || st42.Watched || st42.PlayCount != 0 {
		t.Fatalf("Presented=false stop altered existing resume state: %+v", st42)
	}

	// Unpresented brand-new item must not create any user_item_state row even with non-zero PositionMS.
	unpresNew, _ := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 10, UserID: 7, ItemID: 777, LogicalDurationMS: 100_000, Now: now.Add(12 * time.Second),
	})
	resUnpresNew, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: unpresNew.PlaybackID, AuthSessionID: 10, UserID: 7, ItemID: 777,
		PositionMS: 50_000, Reason: StopReasonNormal, Presented: &presentedFalse, Now: now.Add(13 * time.Second),
	})
	if err != nil || resUnpresNew.Receipt.StateMutated {
		t.Fatalf("unpresented new item stop = (%+v, %v)", resUnpresNew, err)
	}
	if _, exists, _ := sharedStore.Get(ctx, 7, 777); exists {
		t.Fatal("Presented=false stop created user_item_state row for brand-new item")
	}

	// 3. Emby clients sending EventSeq=0 must work seamlessly across multiple progress reports and stop.
	embyAdmit, err := nodeA.AdmitPlayback(ctx, AdmitPlaybackRequest{
		AuthSessionID: 33, UserID: 7, ItemID: 888, LogicalDurationMS: 600_000, Now: now.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatalf("emby admit: %v", err)
	}
	for i, pos := range []int64{30_000, 90_000, 45_000} {
		if r := nodeA.ReportPlaybackProgress(ctx, PlaybackProgressReport{
			PlaybackID: embyAdmit.PlaybackID, AuthSessionID: 33, UserID: 7, ItemID: 888,
			PositionMS: pos, EventSeq: 0, Now: now.Add(time.Duration(21+i) * time.Second),
		}); !r.Accepted {
			t.Fatalf("emby zero-seq progress #%d rejected: %+v", i, r)
		}
	}
	embyStop, err := nodeA.StopPlayback(ctx, StopPlaybackRequest{
		PlaybackID: embyAdmit.PlaybackID, AuthSessionID: 33, UserID: 7, ItemID: 888,
		PositionMS: 580_000, EventSeq: 0, Reason: StopReasonNormal, Now: now.Add(30 * time.Second),
	})
	if err != nil || !embyStop.Receipt.Completed || !embyStop.State.Watched || embyStop.State.PlayCount != 1 {
		t.Fatalf("emby zero-seq stop = (%+v, %v), want completed watched play_count=1", embyStop, err)
	}
}
