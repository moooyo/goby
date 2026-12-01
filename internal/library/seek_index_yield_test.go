package library

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func TestSeekIndexYieldHasAnAbsoluteAgeLimitDespiteContinuousDemand(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	policy := &seekIndexYieldPolicy{}
	grace, limit := now.Add(seekIndexScanGrace), now.Add(seekIndexMaxYield)
	if got := policy.retryAt("smb-a", now, grace, limit); !got.Equal(grace) {
		t.Fatalf("initial quiet window ends at %v, want %v", got, grace)
	}
	for at := grace; !at.After(limit); at = at.Add(seekIndexRecheck) {
		if hint := policy.begin("smb-a", at, at.Add(SeekIndexStartupWindow)); hint == nil {
			t.Fatal("rolling real starts unexpectedly exhausted the hint registry")
		}
		if retry := policy.retryAt("smb-b", at, grace, limit); !retry.IsZero() {
			t.Fatal("one storage domain blocked an independent domain")
		}
		retry := policy.retryAt("smb-a", at, grace, limit)
		if at.Equal(limit) {
			if !retry.IsZero() {
				t.Fatal("active playback renewed the age limit")
			}
		} else if !retry.After(at) || retry.After(limit) {
			t.Fatalf("retry %v not within (%v, %v]", retry, at, limit)
		}
	}
	if retry := policy.retryAt("smb-a", limit, limit.Add(seekIndexScanGrace), limit); !retry.IsZero() {
		t.Fatal("a later scan grace exceeded the original age limit")
	}
}

func TestSeekIndexYieldHintsAreBoundedAndReleaseIsExact(t *testing.T) {
	now := time.Now()
	policy := &seekIndexYieldPolicy{}
	ends := now.Add(time.Second)
	first := policy.begin("unit-a", now, ends)
	peer := policy.begin("unit-a", now, now.Add(time.Hour))
	if first == nil || peer == nil || !first.until.Equal(ends) || !peer.until.Equal(now.Add(SeekIndexStartupWindow)) {
		t.Fatal("hint did not keep its original capped lifetime")
	}
	first.Release()
	first.Release()
	if policy.retryAt("unit-a", now, time.Time{}, now.Add(time.Hour)).IsZero() {
		t.Fatal("one response released another playback's hint")
	}
	peer.Release()
	if !policy.retryAt("unit-a", now, time.Time{}, now.Add(time.Hour)).IsZero() {
		t.Fatal("completed playback still held the seek task")
	}
	for i := 0; i < maxSeekIndexStartups; i++ {
		if policy.begin("unit-a", now, ends) == nil {
			t.Fatal("premature hint capacity limit")
		}
	}
	if policy.begin("unit-b", now, ends) != nil || policy.begin("unit-b", ends, ends) != nil {
		t.Fatal("created an over-capacity or expired hint")
	}
	if policy.begin("unit-b", ends, ends.Add(time.Second)) == nil || len(policy.active) != 1 {
		t.Fatal("reused expired capacity incorrectly")
	}
}

func TestSeekIndexRetryOnlyRequeuesCleanlyRetiredWork(t *testing.T) {
	until := time.Now().Add(time.Second)
	for _, retry := range []seekIndexRetry{{until: until}, {publicationBusy: true}, {until: until, publicationBusy: true}} {
		if got, busy, ok := SeekIndexRetryOutcome(errors.Join(errors.Join(retry, nil), nil)); !ok || !got.Equal(retry.until) || busy != retry.publicationBusy {
			t.Fatal("a joined successful cleanup hid the scheduling outcome")
		}
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded, ErrSourceChanged,
			errSidecarRetirementUnknown, errSidecarRollbackUnknown, media.ErrProcessRetirementUnknown} {
			if _, _, ok := SeekIndexRetryOutcome(errors.Join(retry, cause)); ok {
				t.Fatalf("treated %v as a clean scheduling outcome", cause)
			}
		}
	}
	for _, cause := range []error{nil, seekIndexRetry{}, ErrBusy, errSeekIndexPublicationBusy} {
		if _, _, ok := SeekIndexRetryOutcome(cause); ok {
			t.Fatal("a non-handoff error reached the scheduler")
		}
	}
}
