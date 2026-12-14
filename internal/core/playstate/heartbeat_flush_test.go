package playstate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type recordingHeartbeatFlushStore struct {
	*MemoryStore
	mu          sync.Mutex
	calls       int
	lastDeltas  []ProgressDelta
	lastLeases  []LeaseHeartbeatUpdate
	onFlush     func(ctx context.Context, deltas []ProgressDelta, leases []LeaseHeartbeatUpdate) (progressErr, leaseErr error)
	progressErr error
	leaseErr    error
}

func (r *recordingHeartbeatFlushStore) FlushHeartbeats(
	ctx context.Context,
	deltas []ProgressDelta,
	leases []LeaseHeartbeatUpdate,
) (progressErr, leaseErr error) {
	r.mu.Lock()
	r.calls++
	r.lastDeltas = slices.Clone(deltas)
	r.lastLeases = slices.Clone(leases)
	hook := r.onFlush
	pErr := r.progressErr
	lErr := r.leaseErr
	r.mu.Unlock()

	if hook != nil {
		return hook(ctx, deltas, leases)
	}
	if pErr == nil && len(deltas) > 0 {
		pErr = r.MemoryStore.UpsertProgressBatch(ctx, deltas)
	}
	if lErr == nil && len(leases) > 0 {
		lErr = r.MemoryStore.RenewPlaybackLeases(ctx, leases)
	}
	return pErr, lErr
}

func TestServiceFlushUsesHeartbeatFlushStoreAndRetries(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1_700_000_000, 0).UTC()
	store := &recordingHeartbeatFlushStore{MemoryStore: NewMemoryStore()}
	svc := NewService(store, nil, Config{NodeID: "local", ActiveTTL: time.Minute})

	// Idle flush performs zero store I/O.
	if err := svc.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if store.calls != 0 {
		t.Fatalf("idle flush invoked store %d times", store.calls)
	}

	lease, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
		PlaybackID:     MinPlaybackID + 1,
		UserID:         1,
		AuthSessionID:  1,
		ItemID:         1,
		IntentRevision: 1,
		Now:            now,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:     lease.PlaybackID,
		AuthSessionID:  1,
		UserID:         1,
		ItemID:         1,
		IntentRevision: 1,
		PlanRevision:   1,
		EventSeq:       1,
		PositionMS:     12_000,
		State:          PlaybackStatePresenting,
		Presented:      true,
		Now:            now.Add(time.Second),
	}); !r.Accepted {
		t.Fatalf("report rejected: %+v", r)
	}

	// Progress-only failure retries only progress, not lease.
	pFail := errors.New("progress failed")
	store.progressErr = pFail
	if err := svc.Flush(ctx); !errors.Is(err, pFail) {
		t.Fatalf("expected progress failure, got %v", err)
	}
	if store.calls != 1 || len(store.lastDeltas) != 1 || len(store.lastLeases) != 1 {
		t.Fatalf("unexpected first combined flush: calls=%d deltas=%d leases=%d", store.calls, len(store.lastDeltas), len(store.lastLeases))
	}

	store.progressErr = nil
	if err := svc.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if store.calls != 2 || len(store.lastDeltas) != 1 || len(store.lastLeases) != 0 {
		t.Fatalf("expected progress-only retry, got calls=%d deltas=%d leases=%d", store.calls, len(store.lastDeltas), len(store.lastLeases))
	}

	// Lease-only failure retries only lease, not progress.
	if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
		PlaybackID:     lease.PlaybackID,
		AuthSessionID:  1,
		UserID:         1,
		ItemID:         1,
		IntentRevision: 1,
		PlanRevision:   1,
		EventSeq:       2,
		PositionMS:     24_000,
		State:          PlaybackStateSeeking,
		Presented:      true,
		Now:            now.Add(2 * time.Second),
	}); !r.Accepted {
		t.Fatalf("report 2 rejected: %+v", r)
	}
	lFail := errors.New("lease failed")
	store.leaseErr = lFail
	if err := svc.Flush(ctx); !errors.Is(err, lFail) {
		t.Fatalf("expected lease failure, got %v", err)
	}
	store.leaseErr = nil
	if err := svc.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if store.calls != 4 || len(store.lastDeltas) != 0 || len(store.lastLeases) != 1 || store.lastLeases[0].EventSeq != 2 {
		t.Fatalf("expected lease-only retry, got calls=%d deltas=%d leases=%+v", store.calls, len(store.lastDeltas), store.lastLeases)
	}

	st, ok, err := store.Get(ctx, 1, 1)
	if err != nil || !ok || st.PositionMS != 24_000 {
		t.Fatalf("unexpected persisted state: %+v %v %v", st, ok, err)
	}
}

func TestHeartbeatFlushInFlightConcurrentChangesAndRetry(t *testing.T) {
	for _, mode := range []string{"newer", "retry-newer", "stop", "peer", "logout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			now := time.Unix(1_700_000_000, 0).UTC()
			entered, release := make(chan struct{}), make(chan struct{})
			failure := errors.New("flush interrupted")

			store := &recordingHeartbeatFlushStore{MemoryStore: NewMemoryStore()}
			store.onFlush = func(ctx context.Context, deltas []ProgressDelta, leases []LeaseHeartbeatUpdate) (error, error) {
				close(entered)
				select {
				case <-ctx.Done():
					return ctx.Err(), ctx.Err()
				case <-release:
				}
				if mode != "newer" {
					return failure, failure
				}
				return store.MemoryStore.UpsertProgressBatch(ctx, deltas), store.MemoryStore.RenewPlaybackLeases(ctx, leases)
			}

			svc := NewService(store, nil, Config{NodeID: "local", ActiveTTL: time.Minute})
			lease, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
				UserID: 1, ItemID: 2, AuthSessionID: 3, IntentRevision: 1, Now: now,
			})
			if err != nil {
				t.Fatal(err)
			}
			if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
				PlaybackID: lease.PlaybackID, UserID: 1, ItemID: 2, AuthSessionID: 3,
				Presented: true, EventSeq: 1, PositionMS: 10_000, State: PlaybackStatePresenting, Now: now.Add(time.Second),
			}); !r.Accepted {
				t.Fatal(r)
			}

			done := make(chan error, 1)
			go func() { done <- svc.Flush(ctx) }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			switch mode {
			case "newer", "retry-newer":
				if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
					PlaybackID: lease.PlaybackID, UserID: 1, ItemID: 2, AuthSessionID: 3,
					Presented: true, EventSeq: 2, PositionMS: 20_000, State: PlaybackStateSeeking, Now: now.Add(2 * time.Second),
				}); !r.Accepted {
					t.Fatal(r)
				}
			case "stop":
				if _, err := svc.StopPlayback(ctx, StopPlaybackRequest{
					PlaybackID: lease.PlaybackID, UserID: 1, ItemID: 2, AuthSessionID: 3,
					EventSeq: 2, PositionMS: 30_000, Now: now.Add(2 * time.Second),
				}); err != nil {
					t.Fatal(err)
				}
			case "peer":
				key := streamKey{playback: true, id: lease.PlaybackID}
				svc.activeMu.Lock()
				st := svc.active[key]
				st.NodeID = "peer"
				svc.setActiveLocked(key, st)
				svc.activeMu.Unlock()
			case "logout":
				if svc.ClearActiveStreamsByAuthSession(ctx, 3) != 1 {
					t.Fatal("logout missed active stream")
				}
			}

			close(release)
			err = <-done
			if (mode == "newer" && err != nil) || (mode != "newer" && !errors.Is(err, failure)) {
				t.Fatalf("flush err = %v", err)
			}

			store.mu.Lock()
			store.onFlush = nil
			store.mu.Unlock()
			if err := svc.Flush(ctx); err != nil {
				t.Fatal(err)
			}

			switch mode {
			case "newer", "retry-newer":
				st, ok, err := store.Get(ctx, 1, 2)
				if err != nil || !ok || st.PositionMS != 20_000 {
					t.Fatalf("lost newer progress: %+v %v %v", st, ok, err)
				}
				live, ok, err := store.LookupActivePlaybackLease(ctx, lease.PlaybackID, now.Add(2*time.Second))
				if err != nil || !ok || live.EventSeq != 2 || live.State != PlaybackStateSeeking {
					t.Fatalf("lost newer lease state: %+v %v %v", live, ok, err)
				}
			case "stop":
				st, ok, err := store.Get(ctx, 1, 2)
				if err != nil || !ok || st.PositionMS != 30_000 {
					t.Fatalf("retry overwrote stopped state: %+v %v %v", st, ok, err)
				}
				if len(svc.dirtyLeases) != 0 {
					t.Fatalf("retry revived stopped lease")
				}
			case "peer", "logout":
				if len(svc.dirtyLeases) != 0 {
					t.Fatalf("retry revived nonlocal or logged-out lease")
				}
			}
		})
	}
}

func TestPGStoreCombinedHeartbeatSQLInvariantsAndPGXEncoding(t *testing.T) {
	// Verify nil-pool safety on FlushHeartbeats and UpsertProgressBatch.
	nilStore := NewPGStore(nil)
	if pErr, lErr := nilStore.FlushHeartbeats(context.Background(),
		[]ProgressDelta{{UserID: 1, ItemID: 1, PlaybackID: MinPlaybackID + 1, OwnerVersion: 1, PositionMS: 1000}},
		[]LeaseHeartbeatUpdate{{PlaybackID: MinPlaybackID + 1, State: PlaybackStatePresenting, ExpiresAt: time.Now()}},
	); pErr != nil || lErr != nil {
		t.Fatalf("nil-pool FlushHeartbeats = (%v, %v), want (nil, nil)", pErr, lErr)
	}
	if err := nilStore.UpsertProgressBatch(context.Background(), []ProgressDelta{{UserID: 1, ItemID: 1, PlaybackID: MinPlaybackID + 1}}); err != nil {
		t.Fatalf("nil-pool UpsertProgressBatch = %v, want nil", err)
	}

	// Verify combined heartbeat SQL preserves lease no-op guard, owner guard,
	// terminal receipt fencing, direct UPDATE fast path, and un-updated fallback reporting.
	for _, must := range []string{
		"WITH renewed AS (",
		"UPDATE playback_active_leases pal",
		pgLeaseStateAdvancesSQL,
		"AS owner_ok",
		"UPDATE user_item_state uis",
		"FROM playback_terminal_receipts ptr",
		"WHERE ptr.playback_id = r.playback_id",
		"RETURNING r.playback_id",
		"WHERE (SELECT count(*) FROM updated) < $12::bigint",
		"$11::timestamptz[]",
	} {
		if !strings.Contains(pgFlushCombinedHeartbeatsSQL, must) {
			t.Errorf("pgFlushCombinedHeartbeatsSQL missing %q", must)
		}
	}

	// Verify pgtype.FlatArray[pgtype.Timestamptz] encodes identically to []*time.Time
	// (including NULL entries) in both pgx binary (prepared) and text (simple) modes.
	m := pgtype.NewMap()
	ts1 := time.UnixMilli(1_700_000_001_250).UTC()
	ts2 := time.UnixMilli(1_700_000_002_500).UTC()
	ptrSlice := []*time.Time{&ts1, nil, &ts2}
	flatArr := pgtype.FlatArray[pgtype.Timestamptz]{
		timestamptzFromUnixMilli(ts1.UnixMilli()),
		timestamptzFromUnixMilli(0),
		timestamptzFromTime(ts2),
	}
	for _, tc := range []struct {
		name   string
		oid    uint32
		format int16
	}{
		{name: "binary_prepared", oid: pgtype.TimestamptzArrayOID, format: pgx.BinaryFormatCode},
		{name: "text_simple", oid: 0, format: pgx.TextFormatCode},
	} {
		want, err := m.Encode(tc.oid, tc.format, ptrSlice, []byte{})
		if err != nil {
			t.Fatalf("encode ptrSlice (%s): %v", tc.name, err)
		}
		got, err := m.Encode(tc.oid, tc.format, flatArr, []byte{})
		if err != nil {
			t.Fatalf("encode flatArr (%s): %v", tc.name, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("encoding mismatch (%s):\n got: %q\nwant: %q", tc.name, got, want)
		}
	}
}

func BenchmarkReportPlaybackProgressParallel(b *testing.B) {
	for _, viewers := range []int{1024, 4096} {
		b.Run(fmt.Sprintf("viewers=%d", viewers), func(b *testing.B) {
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0).UTC()
			store := NewMemoryStore()
			svc := NewService(store, nil, Config{NodeID: "bench", ActiveTTL: 90 * time.Second})
			for i := 1; i <= viewers; i++ {
				id := int64(i)
				if _, err := svc.AdmitPlayback(ctx, AdmitPlaybackRequest{
					UserID:            id,
					AuthSessionID:     id,
					ItemID:            id,
					PlaybackID:        MinPlaybackID + id,
					MaxActiveSessions: 1,
					StrictAdmission:   true,
					LogicalDurationMS: 7200000,
					IntentRevision:    1,
					Now:               now,
				}); err != nil {
					b.Fatal(err)
				}
				if r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
					UserID:         id,
					AuthSessionID:  id,
					ItemID:         id,
					PlaybackID:     MinPlaybackID + id,
					IntentRevision: 1,
					PlanRevision:   1,
					EventSeq:       1,
					PositionMS:     1000 + id,
					State:          PlaybackStatePresenting,
					Presented:      true,
					Now:            now.Add(time.Second),
				}); !r.Accepted {
					b.Fatalf("present rejected: %+v", r)
				}
			}
			if err := svc.Flush(ctx); err != nil {
				b.Fatal(err)
			}

			b.ReportAllocs()
			b.ResetTimer()
			for round := 0; round < b.N; round++ {
				seq := int64(round + 2)
				state := PlaybackStatePresenting
				if seq%3 == 0 {
					state = PlaybackStateSeeking
				}
				ts := now.Add(time.Duration(seq) * time.Second)
				var wg sync.WaitGroup
				for w := range 32 {
					wg.Add(1)
					go func(worker int) {
						defer wg.Done()
						for i := worker; i < viewers; i += 32 {
							id := int64(i + 1)
							r := svc.ReportPlaybackProgress(ctx, PlaybackProgressReport{
								UserID:         id,
								AuthSessionID:  id,
								ItemID:         id,
								PlaybackID:     MinPlaybackID + id,
								IntentRevision: 1,
								PlanRevision:   1,
								EventSeq:       seq,
								PositionMS:     seq*1000 + id,
								State:          state,
								Presented:      true,
								Now:            ts,
							})
							if !r.Accepted {
								b.Errorf("round %d viewer %d rejected: %s", round, id, r.RejectReason)
								return
							}
						}
					}(w)
				}
				wg.Wait()
			}
		})
	}
}

func BenchmarkTimestamptzArrayEncode(b *testing.B) {
	const n = 4096
	now := time.Unix(1_700_000_000, 0).UTC()
	m := pgtype.NewMap()

	for _, mode := range []struct {
		name   string
		oid    uint32
		format int16
	}{
		{name: "binary_prepared", oid: pgtype.TimestamptzArrayOID, format: pgx.BinaryFormatCode},
		{name: "text_simple", oid: 0, format: pgx.TextFormatCode},
	} {
		b.Run("ptr_slice/"+mode.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				arr := make([]*time.Time, n)
				for j := range n {
					ts := now.Add(time.Duration(j) * time.Millisecond)
					arr[j] = &ts
				}
				buf, err := m.Encode(mode.oid, mode.format, arr, make([]byte, 0, n*32))
				if err != nil || len(buf) == 0 {
					b.Fatalf("encode failed: %v", err)
				}
			}
		})
		b.Run("flat_array/"+mode.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				arr := make(pgtype.FlatArray[pgtype.Timestamptz], n)
				for j := range n {
					arr[j] = pgtype.Timestamptz{Time: now.Add(time.Duration(j) * time.Millisecond), Valid: true}
				}
				buf, err := m.Encode(mode.oid, mode.format, arr, make([]byte, 0, n*32))
				if err != nil || len(buf) == 0 {
					b.Fatalf("encode failed: %v", err)
				}
			}
		})
	}
}
