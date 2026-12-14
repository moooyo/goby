package playstate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

type recordingLeaseStore struct {
	*MemoryStore
	calls   [][]LeaseHeartbeatUpdate
	onRenew func(context.Context) error
}

func (r *recordingLeaseStore) RenewPlaybackLeases(ctx context.Context, updates []LeaseHeartbeatUpdate) error {
	r.calls = append(r.calls, slices.Clone(updates))
	if r.onRenew != nil {
		if err := r.onRenew(ctx); err != nil {
			return err
		}
	}
	return r.MemoryStore.RenewPlaybackLeases(ctx, updates)
}

type interruptedProgressStore struct {
	*MemoryStore
	interrupt func() error
}

func (s *interruptedProgressStore) UpsertProgressBatch(ctx context.Context, deltas []ProgressDelta) error {
	if s.interrupt != nil {
		return s.interrupt()
	}
	return s.MemoryStore.UpsertProgressBatch(ctx, deltas)
}

func TestProgressRetryPreservesNewerSeekAcrossClockStep(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	store := &interruptedProgressStore{MemoryStore: NewMemoryStore()}
	svc := NewService(store, nil, Config{NodeID: "local"})
	lease, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{UserID: 1, ItemID: 2, AuthSessionID: 3, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	report := PlaybackProgressReport{UserID: 1, ItemID: 2, AuthSessionID: 3, PlaybackID: lease.PlaybackID,
		State: PlaybackStatePresenting, Presented: true, EventSeq: 1, PositionMS: 19000, Now: now.Add(2 * time.Second)}
	if r := svc.ReportPlaybackProgress(ctx, report); !r.Accepted {
		t.Fatal(r)
	}
	failure := errors.New("interrupted progress write")
	store.interrupt = func() error {
		report.Now = now.Add(time.Second)
		report.EventSeq, report.PositionMS = 2, 3000
		if r := svc.ReportPlaybackProgress(ctx, report); !r.Accepted {
			t.Fatal(r)
		}
		return failure
	}
	if err := svc.Flush(ctx); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	store.interrupt = nil
	if err := svc.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	st, ok, err := store.Get(ctx, 1, 2)
	if err != nil || !ok || st.PositionMS != report.PositionMS {
		t.Fatalf("retry overwrote newer seek: %+v %v", st, err)
	}
}

func TestFlushOnlyLocalChangedLeases(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1700000000, 0).UTC()
	store := &recordingLeaseStore{MemoryStore: NewMemoryStore()}
	svc := NewService(store, nil, Config{NodeID: "local", ActiveTTL: time.Minute})
	flush := func() {
		t.Helper()
		if err := svc.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id := int64(1); id <= 32; id++ {
		_, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{PlaybackID: MinPlaybackID + id, UserID: id, AuthSessionID: id, ItemID: id, IntentRevision: 1, Now: now})
		if err != nil {
			t.Fatal(err)
		}
	}
	flush()
	flush()
	if len(store.calls) != 1 || len(store.calls[0]) != 32 {
		t.Fatalf("unexpected initial batches: %d", len(store.calls))
	}
	id := MinPlaybackID + 1
	heartbeat := PlaybackProgressReport{PlaybackID: id, AuthSessionID: 1, UserID: 1, ItemID: 1, State: PlaybackStatePlanned, IntentRevision: 1, Now: now}
	report := func() {
		t.Helper()
		if r := svc.ReportPlaybackProgress(ctx, heartbeat); !r.Accepted {
			t.Fatal(r)
		}
	}
	report()
	flush()
	if len(store.calls) != 1 {
		t.Fatal("identical keepalive caused a renewal")
	}
	heartbeat.Now = now.Add(time.Second)
	report()
	flush()
	if len(store.calls) != 2 || len(store.calls[1]) != 1 || store.calls[1][0].PlaybackID != id || !store.calls[1][0].ExpiresAt.Equal(heartbeat.Now.Add(time.Minute)) {
		t.Fatal("wrong sparse keepalive or expiry")
	}
	if _, ok, _ := store.Get(ctx, 1, 1); ok {
		t.Fatal("planned lease created history")
	}
	heartbeat.State = PlaybackStatePresenting
	heartbeat.Presented = true
	heartbeat.EventSeq = 1
	report()
	heartbeat.State = PlaybackStatePaused
	heartbeat.EventSeq = 2
	report()
	flush()
	if len(store.calls) != 3 || len(store.calls[2]) != 1 || store.calls[2][0].EventSeq != 2 || store.calls[2][0].State != PlaybackStatePaused {
		t.Fatal("same-second changes were lost")
	}
	heartbeat.IntentRevision = 2
	heartbeat.PlanRevision = 2
	heartbeat.EventSeq = 0
	report()
	flush()
	if len(store.calls) != 4 || store.calls[3][0].IntentRevision != 2 || store.calls[3][0].PlanRevision != 2 {
		t.Fatal("revision-only change was lost")
	}
	stale := store.calls[3][0]
	stale.IntentRevision--
	stale.State = PlaybackStateSeeking
	if err := store.MemoryStore.RenewPlaybackLeases(ctx, []LeaseHeartbeatUpdate{stale}); err != nil {
		t.Fatal(err)
	}
	if live, ok, err := store.LookupActivePlaybackLease(ctx, id, heartbeat.Now); err != nil || !ok || live.State != PlaybackStatePaused {
		t.Fatalf("stale intent changed lease: %+v %v", live, err)
	}
	heartbeat.EventSeq = 3
	report()
	svc.pruneActive(now.Add(61 * time.Second))
	if len(svc.active) != 1 || len(svc.dirtyLeases) != 1 {
		t.Fatal("invalid prune boundary")
	}
	svc.pruneActive(now.Add(62 * time.Second))
	flush()
	if len(store.calls) != 4 || len(svc.active) != 0 || len(svc.dirtyLeases) != 0 {
		t.Fatal("expired instance was renewed")
	}
}

func TestPeerTerminalPurgeMatchesPlaybackAndItem(t *testing.T) {
	svc := NewService(NewMemoryStore(), nil, Config{NodeID: "local"})
	key := userItemKey{userID: 1, itemID: 2}
	other := userItemKey{userID: 1, itemID: 3}
	svc.pendingProgress[key] = ProgressDelta{PlaybackID: 10}
	svc.pendingProgress[other] = ProgressDelta{PlaybackID: 12}
	msg := ActiveStream{UserID: 1, ItemID: 2, PlaybackID: 11}
	svc.purgePendingForPlayback(msg)
	if len(svc.pendingProgress) != 2 {
		t.Fatal("peer stop purged another tab")
	}
	msg.PlaybackID = 10
	svc.purgePendingForPlayback(msg)
	if len(svc.pendingProgress) != 1 || svc.pendingProgress[other].PlaybackID != 12 {
		t.Fatal("peer stop did not remove just its own progress")
	}
}

func TestLeaseFlushInFlightChangesAndRetry(t *testing.T) {
	for _, mode := range []string{"newer", "retry", "retry-newer", "peer", "stop", "logout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			now := time.Now().UTC().Truncate(time.Second)
			entered, release := make(chan struct{}), make(chan struct{})
			failure := errors.New("renewal interrupted")
			store := &recordingLeaseStore{MemoryStore: NewMemoryStore(), onRenew: func(ctx context.Context) error {
				close(entered)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-release:
				}
				if mode != "newer" {
					return failure
				}
				return nil
			}}
			svc := NewService(store, nil, Config{NodeID: "local"})
			lease, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{UserID: 1, ItemID: 2, AuthSessionID: 3, IntentRevision: 1, Now: now})
			if err != nil {
				t.Fatal(err)
			}
			id := lease.PlaybackID
			done := make(chan error, 1)
			go func() { done <- svc.Flush(ctx) }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			canceled, stop := context.WithCancel(ctx)
			stop()
			if err := svc.Flush(canceled); !errors.Is(err, context.Canceled) {
				t.Fatalf("waiting flush: %v", err)
			}
			switch mode {
			case "newer", "retry-newer":
				result := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{PlaybackID: id, UserID: 1, ItemID: 2, AuthSessionID: 3, Presented: true, EventSeq: 5, State: PlaybackStateSeeking, Now: now.Add(time.Second)})
				if !result.Accepted {
					t.Fatal(result)
				}
			case "peer":
				key := streamKey{playback: true, id: id}
				svc.activeMu.Lock()
				st := svc.active[key]
				st.NodeID = "peer"
				svc.setActiveLocked(key, st)
				svc.activeMu.Unlock()
			case "stop":
				_, err := svc.StopPlayback(ctx, StopPlaybackRequest{PlaybackID: id, UserID: 1, ItemID: 2, AuthSessionID: 3, Now: now})
				if err != nil {
					t.Fatal(err)
				}
			case "logout":
				if svc.ClearActiveStreamsByAuthSession(ctx, 3) != 1 {
					t.Fatal("logout missed lease")
				}
			}
			close(release)
			if err := <-done; (mode == "newer" && err != nil) || (mode != "newer" && !errors.Is(err, failure)) {
				t.Fatalf("flush: %v", err)
			}
			store.onRenew = nil
			for range 2 {
				if err := svc.Flush(ctx); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "newer", "retry-newer", "retry":
				if len(store.calls) != 2 || len(store.calls[1]) != 1 {
					t.Fatalf("wrong renewals: %v", store.calls)
				}
				if mode != "retry" && (store.calls[1][0].EventSeq != 5 || store.calls[1][0].State != PlaybackStateSeeking) {
					t.Fatal("retry lost newer report")
				}
			default:
				if len(store.calls) != 1 || len(svc.dirtyLeases) != 0 {
					t.Fatal("retry revived a released or nonlocal lease")
				}
			}
		})
	}
}
