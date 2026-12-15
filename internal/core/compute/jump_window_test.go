package compute

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func TestBoundSoftwareBatch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		batch          int
		audio          int
		mode, backend  string
		duration, want int64
	}{
		{"single_segment", 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 4000},
		{"single_capped", 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 9100, 4000},
		{"shorter_explicit_window", 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 3300, 3300},
		{"sequential_batch_2", 2, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 8000},
		{"sequential_batch_4", 4, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 16000},
		{"sequential_batch_2_shorter_cap", 2, -1, ModeWindowCMAF, hwspec.BackendSoftware, 6000, 6000},
		{"sequential_batch_2_longer_cap", 2, -1, ModeWindowCMAF, hwspec.BackendSoftware, 20000, 8000},
		{"continuous", 0, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"audio", 1, 0, ModeAudioCMAF, hwspec.BackendSoftware, 0, 0},
		{"muxed", 2, 1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"hardware", 2, -1, ModeWindowCMAF, hwspec.BackendVAAPI, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := helperwire.JobStartPayload{Mode: tc.mode, AudioStreamIndex: tc.audio, EncodeBackend: tc.backend, GridDurationMS: 4000, DurationMS: tc.duration, StartMS: 32000}
			boundSoftwareBatch(&p, tc.batch)
			if p.DurationMS != tc.want || p.StartMS != 32000 {
				t.Fatalf("start=%d duration=%d, want 32000/%d", p.StartMS, p.DurationMS, tc.want)
			}
		})
	}
}

// Use a single slot and suspend the first jump while another viewer queues.
// A peer that already subscribed to the next segment must still receive it.
func TestJumpYieldsOnlySpeculativeLookahead(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "no_peer"
		if shared {
			name = "subscribed_peer"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cache, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			started, proceed := make(chan struct{}), make(chan struct{})
			var produced atomic.Int32
			runner := &g4GatedRunner{onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if req.AssetID == 1 {
					if req.SegmentIndex != 10 {
						return errors.New("peer did not share the first batch")
					}
					close(started)
					select {
					case <-proceed:
					case <-runCtx.Done():
						return runCtx.Err()
					}
				}
				for i := range 4 {
					if req.AssetID == 1 {
						produced.Add(1)
					}
					if err := emit(req.SegmentIndex+i, mediaframe.Header{Type: mediaframe.TypePart}, []byte{byte(req.SegmentIndex + i)}, true); err != nil {
						return err
					}
				}
				return nil
			}}
			sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 1, BatchSegments: 4, QueueTimeout: 4 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer sched.Close()
			fetch := func(id, asset int64, idx int, seek bool) <-chan error {
				done := make(chan error, 1)
				go func() {
					req := SegmentRequest{SessionID: id, IntentRevision: 1, AssetID: asset, MediaRevision: 1, Track: "video", Mode: ModeWindowCMAF, ProfileHash: "test", SegmentIndex: idx, SeekByTime: seek, GridDurationMS: 4000, TotalDurationMS: 120000}
					data, err := sched.FetchSegment(ctx, req)
					if err == nil && (len(data) != 1 || data[0] != byte(idx)) {
						err = errors.New("wrong segment delivered")
					}
					done <- err
				}()
				return done
			}
			requests := []<-chan error{fetch(1, 1, 10, true)}
			awaitBatchEvent(t, started)
			if shared {
				requests = append(requests, fetch(2, 1, 11, false))
				waitForCondition(t, time.Second, "peer joins batch", func() bool { return sched.Stats().CoalescedWaits > 0 })
			}
			requests = append(requests, fetch(3, 2, 0, false))
			waitForCondition(t, time.Second, "unrelated viewer queues", func() bool { return sched.fgWaiters.Load() == 1 })
			close(proceed)
			for _, done := range requests {
				if err := awaitBatchEvent(t, done); err != nil {
					t.Fatal(err)
				}
			}
			want := int32(1)
			if shared {
				want = 2
			}
			if n := produced.Load(); n != want {
				t.Fatalf("produced %d jump segments before yielding; want %d", n, want)
			}
		})
	}
}

// TestSequentialVsJumpFairnessUnderSaturated2SlotContention verifies that under
// saturated 2-slot contention (1 sequential viewer + 3 jumping viewers), the
// sequential viewer receives bounded 2-segment batches (cutting cold starts and
// queue waits in half) while jumpers stay bounded to 1 segment, with zero
// unconsumed segments and zero ErrPoolBusy rejects.
func TestSequentialVsJumpFairnessUnderSaturated2SlotContention(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	var (
		mu             sync.Mutex
		seqDispatches  int
		jumpDispatches int
		emittedTotal   atomic.Int32
	)
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			mu.Lock()
			if req.AssetID == 1 {
				seqDispatches++
			} else {
				jumpDispatches++
			}
			mu.Unlock()
			return emitTestBatch(runCtx, req, 4, 8*time.Millisecond, func(int) {
				emittedTotal.Add(1)
			}, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		QueueTimeout:  5 * time.Second,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(viewer int) {
			defer wg.Done()
			<-start
			id := int64(viewer + 1)
			targets := []int{20, 4, 32, 12, 28, 8, 36, 16}
			if viewer == 0 {
				targets = []int{0, 1, 2, 3, 4, 5, 6, 7}
			}
			for _, idx := range targets {
				req := testSegReq(id, id, idx, viewer != 0)
				got, ferr := sched.FetchSegment(ctx, req)
				if ferr != nil {
					t.Errorf("viewer %d seg %d: %v", viewer, idx, ferr)
					return
				}
				if want := fmt.Sprintf("a%d-s%d", id, idx); string(got) != want {
					t.Errorf("viewer %d seg %d: got %q want %q", viewer, idx, got, want)
					return
				}
				if viewer != 0 {
					time.Sleep(4 * time.Millisecond)
				}
			}
			sched.ReleaseSessionIntent(id, 1)
		}(w)
	}

	close(start)
	wg.Wait()
	waitForCondition(t, 2*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0
	})

	mu.Lock()
	gotSeqDispatches := seqDispatches
	gotJumpDispatches := jumpDispatches
	mu.Unlock()
	st := sched.Stats()
	if st.PoolBusyRejects != 0 {
		t.Fatalf("unexpected PoolBusyRejects: %+v", st)
	}
	// Sequential viewer requested 8 segments: with 2-segment contended batches,
	// it must complete in <= 4 dispatches (instead of 8 cold starts).
	if gotSeqDispatches > 4 {
		t.Fatalf("sequential viewer suffered %d dispatches for 8 segments (want <= 4)", gotSeqDispatches)
	}
	if gotJumpDispatches != 24 {
		t.Fatalf("jump viewers had %d dispatches, want 24", gotJumpDispatches)
	}
	if got := emittedTotal.Load(); got != 32 {
		t.Fatalf("emitted %d total segments, want exactly 32 (zero unconsumed segments)", got)
	}
}

// TestPerStreamCacheNotificationIsolation verifies that completing a segment or
// launching a producer on stream A wakes only watchers of stream A and never
// triggers spurious wakeups on unrelated stream B.
func TestPerStreamCacheNotificationIsolation(t *testing.T) {
	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	sched, err := NewScheduler(&g4GatedRunner{}, cache, SchedulerConfig{
		MaxPoolSlots: 2,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	streamA := streamIdentityFor(testSegReq(1, 101, 0, false))
	streamB := streamIdentityFor(testSegReq(2, 202, 0, false))

	sched.enterStreamWatch(streamA)
	defer sched.leaveStreamWatch(streamA)
	sched.enterStreamWatch(streamB)
	defer sched.leaveStreamWatch(streamB)

	chA := sched.streamNotifyCh(streamA)
	chB := sched.streamNotifyCh(streamB)

	sched.mu.Lock()
	sched.notifyStreamLocked(streamA)
	sched.mu.Unlock()

	select {
	case <-chA:
	default:
		t.Fatal("expected streamA watcher channel to be notified")
	}
	select {
	case <-chB:
		t.Fatal("streamB watcher was spuriously woken by streamA notification")
	default:
	}

	// Verify leaving watches prunes stream entries cleanly.
	sched.leaveStreamWatch(streamA)
	sched.leaveStreamWatch(streamB)
	sched.mu.RLock()
	remaining := len(sched.streams)
	sched.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 stream entries after unwatch, got %d", remaining)
	}
}
