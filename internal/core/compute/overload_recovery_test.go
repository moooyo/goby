package compute

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// TestTeardownDetachDoesNotLeakSessionOrSlot verifies that detaching a session
// while a preempted stream is still tearing down (via ReleaseSession,
// ObserveCachedSegment, or peer coalescing) always clears sess.teardownStream
// when the stream exits and never leaks sessions or compute pool slots.
func TestTeardownDetachDoesNotLeakSessionOrSlot(t *testing.T) {
	for _, mode := range []string{"release_session", "observe_cached", "peer_coalesce"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()

			cache, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()

			st1Started := make(chan struct{})
			st1Canceled := make(chan struct{})
			st1ReleaseExit := make(chan struct{})
			peerStarted := make(chan struct{})
			peerGate := make(chan struct{})

			var st1StartOnce, st1CancelOnce, peerOnce sync.Once
			runner := &g4GatedRunner{
				onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
					if req.AssetID == 1 && req.SegmentIndex == 0 {
						st1StartOnce.Do(func() { close(st1Started) })
						<-runCtx.Done()
						st1CancelOnce.Do(func() { close(st1Canceled) })
						<-st1ReleaseExit
						return runCtx.Err()
					}
					if req.AssetID == 2 && req.SegmentIndex == 0 {
						peerOnce.Do(func() { close(peerStarted) })
						if err := emit(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
							return err
						}
						if err := emit(0, mediaframe.Header{Type: mediaframe.TypePart}, []byte("p2-"), false); err != nil {
							return err
						}
						select {
						case <-peerGate:
						case <-runCtx.Done():
							return runCtx.Err()
						}
						return emit(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("end"), true)
					}
					return emitTestBatch(runCtx, req, 1, 0, nil, emit)
				},
			}

			maxSlots := 1
			if mode == "peer_coalesce" {
				maxSlots = 2
			}
			sched, err := NewScheduler(runner, cache, SchedulerConfig{
				MaxPoolSlots:  maxSlots,
				BatchSegments: 1,
				QueueTimeout:  2 * time.Second,
				SeekDebounce:  -1,
				IdleTimeout:   -1,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sched.Close() }()

			// 1. Session 1 starts st1 on (asset 1, seg 0).
			s1Seg0Err := make(chan error, 1)
			go func() {
				_, err := sched.FetchSegment(ctx, testSegReq(1, 1, 0, false))
				s1Seg0Err <- err
			}()
			awaitBatchEvent(t, st1Started)

			// 2. Session 1 seeks to seg 40, placing st1 into sess.teardownStream and
			// waiting on <-st1.done while st1 is held in teardown.
			s1Seek40Err := make(chan error, 1)
			go func() {
				req := testSegReq(1, 1, 40, true)
				req.IntentRevision = 2
				_, err := sched.FetchSegment(ctx, req)
				s1Seek40Err <- err
			}()
			awaitBatchEvent(t, st1Canceled)

			// 3. Detach Session 1 while st1 is still tearing down.
			var peerDone, coalesceDone chan error
			switch mode {
			case "release_session":
				relDone := make(chan struct{})
				go func() {
					sched.ReleaseSession(1)
					close(relDone)
				}()
				waitForCondition(t, 2*time.Second, "seek preempted by ReleaseSession", func() bool {
					select {
					case err := <-s1Seek40Err:
						return errors.Is(err, ErrPreempted)
					default:
						return false
					}
				})
				close(st1ReleaseExit)
				awaitBatchEvent(t, relDone)

			case "observe_cached":
				req50 := testSegReq(1, 1, 50, false)
				req50.IntentRevision = 3
				sched.ObserveCachedSegment(req50)
				if err := awaitBatchEvent(t, s1Seek40Err); !errors.Is(err, ErrPreempted) {
					t.Fatalf("seek 40 err = %v, want ErrPreempted", err)
				}
				close(st1ReleaseExit)

			case "peer_coalesce":
				peerDone = make(chan error, 1)
				go func() {
					got, err := sched.FetchSegment(ctx, testSegReq(2, 2, 0, false))
					if err == nil && string(got) != "p2-end" {
						err = fmt.Errorf("got %q, want p2-end", got)
					}
					peerDone <- err
				}()
				awaitBatchEvent(t, peerStarted)

				coalesceDone = make(chan error, 1)
				go func() {
					req := testSegReq(1, 2, 0, false)
					req.IntentRevision = 3
					got, err := sched.FetchSegment(ctx, req)
					if err == nil && string(got) != "p2-end" {
						err = fmt.Errorf("got %q, want p2-end", got)
					}
					coalesceDone <- err
				}()
				if err := awaitBatchEvent(t, s1Seek40Err); !errors.Is(err, ErrPreempted) {
					t.Fatalf("seek 40 err = %v, want ErrPreempted", err)
				}
				close(st1ReleaseExit)
				close(peerGate)
				if err := awaitBatchEvent(t, peerDone); err != nil {
					t.Fatalf("peer session 2: %v", err)
				}
				if err := awaitBatchEvent(t, coalesceDone); err != nil {
					t.Fatalf("coalesced session 1: %v", err)
				}
				sched.ReleaseSession(2)
			}

			if err := awaitBatchEvent(t, s1Seg0Err); !errors.Is(err, ErrPreempted) {
				t.Fatalf("st1 seg 0 err = %v, want ErrPreempted", err)
			}

			// Session 1 and all slots must drain completely to zero.
			waitForCondition(t, 2*time.Second, "clean drain after teardown detach", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
			})

			// 4. Verify Session 1 can subsequently acquire and cancel a slot without
			// permanently leaking capacity, and another viewer succeeds immediately.
			cCtx, cCancel := context.WithCancel(ctx)
			cCancel()
			reqCancel := testSegReq(1, 3, 0, false)
			reqCancel.IntentRevision = 4
			if _, err := sched.FetchSegment(cCtx, reqCancel); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled request err = %v, want context.Canceled", err)
			}

			got, err := sched.FetchSegment(ctx, testSegReq(9, 9, 0, false))
			if err != nil || string(got) != "a9-s0" {
				t.Fatalf("subsequent viewer = (%q, %v), want (a9-s0, nil)", got, err)
			}
			sched.ReleaseSession(9)
			waitForCondition(t, 2*time.Second, "final drain", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
			})
		})
	}
}

// TestErrPoolBusyRetryHonorsBackoffUnderConcurrentOverload verifies that
// concurrent sessions hitting backend ErrPoolBusy honor exponential backoff
// instead of self-waking via cacheNotify in a zero-delay retry storm, while
// still waking immediately when their own segment lands in segcache.
func TestErrPoolBusyRetryHonorsBackoffUnderConcurrentOverload(t *testing.T) {
	t.Run("no_retry_storm_under_saturation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		var attempts atomic.Int64
		runner := &g4GatedRunner{
			onStart: func(context.Context, SegmentRequest, func(int, mediaframe.Header, []byte, bool) error) error {
				attempts.Add(1)
				return ErrPoolBusy
			},
		}

		const (
			sessions     = 8
			queueTimeout = 220 * time.Millisecond
		)
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  4,
			BatchSegments: 4,
			QueueTimeout:  queueTimeout,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		start := make(chan struct{})
		var wg sync.WaitGroup
		var busyCount atomic.Int32
		for i := range sessions {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				id := int64(100 + idx)
				_, err := sched.FetchSegment(ctx, testSegReq(id, id, 0, false))
				if errors.Is(err, ErrPoolBusy) {
					busyCount.Add(1)
				} else {
					t.Errorf("session %d err = %v, want ErrPoolBusy", id, err)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		waitForCondition(t, 2*time.Second, "drain", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0
		})

		if busyCount.Load() != sessions {
			t.Fatalf("ErrPoolBusy count = %d, want %d", busyCount.Load(), sessions)
		}
		// With 25ms -> 50ms -> 100ms -> 150ms backoff over 220ms, each session runs
		// about five attempts including the final deadline check. A self-amplifying cacheNotify storm would
		// produce hundreds or thousands of attempts.
		gotAttempts := attempts.Load()
		t.Logf("busy attempts=%d", gotAttempts)
		if gotAttempts > int64(sessions*6) {
			t.Fatalf("ErrPoolBusy retry storm detected: %d runner attempts across %d sessions in %v", gotAttempts, sessions, queueTimeout)
		}
		if st := sched.Stats(); st.PoolBusyRejects != sessions {
			t.Fatalf("PoolBusyRejects = %d, want %d", st.PoolBusyRejects, sessions)
		}
	})

	t.Run("wakes_immediately_when_target_cached", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		firstBusy := make(chan struct{}, 1)
		runner := &g4GatedRunner{
			onStart: func(context.Context, SegmentRequest, func(int, mediaframe.Header, []byte, bool) error) error {
				select {
				case firstBusy <- struct{}{}:
				default:
				}
				return ErrPoolBusy
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  2,
			BatchSegments: 4,
			QueueTimeout:  2 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		req := testSegReq(501, 501, 0, false)
		done := make(chan struct {
			data []byte
			err  error
		}, 1)
		go func() {
			d, ferr := sched.FetchSegment(ctx, req)
			done <- struct {
				data []byte
				err  error
			}{d, ferr}
		}()
		awaitBatchEvent(t, firstBusy)
		time.Sleep(5 * time.Millisecond)

		t0 := time.Now()
		if err := cache.Put(ctx, req.CacheKey(0), []byte("warm-peer-seg0")); err != nil {
			t.Fatal(err)
		}
		sched.mu.Lock()
		sched.notifyCacheUpdateLocked()
		sched.mu.Unlock()

		res := awaitBatchEvent(t, done)
		if res.err != nil || string(res.data) != "warm-peer-seg0" {
			t.Fatalf("FetchSegment = (%q, %v), want (warm-peer-seg0, nil)", res.data, res.err)
		}
		if elapsed := time.Since(t0); elapsed > 100*time.Millisecond {
			t.Fatalf("expected immediate cache wakeup, took %v", elapsed)
		}
	})
}

// TestOwnerCancelAndEphemeralSessionReleaseComputeSlotsImmediately verifies
// that canceling an active stream owner's context frees compute slots promptly
// when no peers remain, preserves coalesced peers when shared, and never leaves
// ephemeral (SessionID == 0) continuous streams pinning slots until IdleTimeout.
func TestOwnerCancelAndEphemeralSessionReleaseComputeSlotsImmediately(t *testing.T) {
	t.Run("sole_owner_cancel_frees_slot", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		started := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if req.AssetID == 1 {
					started <- struct{}{}
					<-runCtx.Done()
					canceled <- struct{}{}
					return runCtx.Err()
				}
				return emitTestBatch(runCtx, req, 1, 0, nil, emit)
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots: 1,
			QueueTimeout: 2 * time.Second,
			SeekDebounce: -1,
			IdleTimeout:  -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		ownerCtx, ownerCancel := context.WithCancel(ctx)
		ownerErr := make(chan error, 1)
		go func() {
			_, err := sched.FetchSegment(ownerCtx, testSegReq(10, 1, 0, false))
			ownerErr <- err
		}()
		awaitBatchEvent(t, started)

		waiterDone := make(chan error, 1)
		go func() {
			got, err := sched.FetchSegment(ctx, testSegReq(20, 2, 0, false))
			if err == nil && string(got) != "a2-s0" {
				err = fmt.Errorf("got %q, want a2-s0", got)
			}
			waiterDone <- err
		}()
		waitForCondition(t, 2*time.Second, "waiter queued", func() bool {
			return sched.Stats().ForegroundWaiters == 1
		})

		ownerCancel()
		if err := awaitBatchEvent(t, ownerErr); !errors.Is(err, context.Canceled) {
			t.Fatalf("owner err = %v, want context.Canceled", err)
		}
		awaitBatchEvent(t, canceled)
		if err := awaitBatchEvent(t, waiterDone); err != nil {
			t.Fatalf("waiting viewer after owner cancel: %v", err)
		}
		sched.ReleaseSession(20)
		waitForCondition(t, 2*time.Second, "drain", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
	})

	t.Run("shared_owner_cancel_preserves_coalesced_peer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		gate := make(chan struct{})
		runnerCanceled := make(chan struct{})
		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if err := emit(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
					return err
				}
				if err := emit(0, mediaframe.Header{Type: mediaframe.TypePart}, []byte("p0-"), false); err != nil {
					return err
				}
				select {
				case <-gate:
				case <-runCtx.Done():
					close(runnerCanceled)
					return runCtx.Err()
				}
				if err := emit(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("p1"), true); err != nil {
					return err
				}
				// Continuous runner would normally emit seg 1 if not trimmed.
				return emit(1, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg1"), true)
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots: 1,
			QueueTimeout: 2 * time.Second,
			SeekDebounce: -1,
			IdleTimeout:  -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		ownerCtx, ownerCancel := context.WithCancel(ctx)
		ownerGot0 := make(chan struct{}, 1)
		ownerErr := make(chan error, 1)
		go func() {
			_, _, err := sched.StreamSegment(ownerCtx, testSegReq(30, 3, 0, false), func([]byte) error {
				select {
				case ownerGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			ownerErr <- err
		}()
		awaitBatchEvent(t, ownerGot0)

		peerGot0 := make(chan struct{}, 1)
		peerDone := make(chan struct {
			data []byte
			err  error
		}, 1)
		go func() {
			var buf bytes.Buffer
			_, _, err := sched.StreamSegment(ctx, testSegReq(31, 3, 0, false), func(c []byte) error {
				buf.Write(c)
				select {
				case peerGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			peerDone <- struct {
				data []byte
				err  error
			}{buf.Bytes(), err}
		}()
		awaitBatchEvent(t, peerGot0)

		ownerCancel()
		if err := awaitBatchEvent(t, ownerErr); !errors.Is(err, context.Canceled) {
			t.Fatalf("owner err = %v, want context.Canceled", err)
		}
		select {
		case <-runnerCanceled:
			t.Fatal("shared stream canceled while coalesced peer was still active")
		default:
		}

		close(gate)
		res := awaitBatchEvent(t, peerDone)
		if res.err != nil || string(res.data) != "p0-p1" {
			t.Fatalf("peer result = (%q, %v), want (p0-p1, nil)", res.data, res.err)
		}
		waitForCondition(t, 2*time.Second, "trimmed stream drains after peer completes", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
		if _, cerr := cache.Get(ctx, testSegReq(30, 3, 1, false).CacheKey(1)); cerr == nil {
			t.Fatal("detached shared producer should have trimmed seg 1 after finishing peer's seg 0")
		}
	})

	t.Run("ephemeral_zero_session_releases_continuous_slot", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if err := emit(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
					return err
				}
				for seg := req.SegmentIndex; seg < req.SegmentIndex+10; seg++ {
					if err := emit(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("a%d-s%d", req.AssetID, seg)), true); err != nil {
						return err
					}
				}
				<-runCtx.Done()
				return runCtx.Err()
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      1,
			LookaheadSegments: 2,
			QueueTimeout:      2 * time.Second,
			SeekDebounce:      -1,
			IdleTimeout:       -1, // would pin forever if ephemeral owner were not detached
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		got, err := sched.FetchSegment(ctx, testSegReq(0, 77, 0, false))
		if err != nil || string(got) != "a77-s0" {
			t.Fatalf("ephemeral fetch = (%q, %v), want (a77-s0, nil)", got, err)
		}

		waitForCondition(t, 2*time.Second, "ephemeral stream drains immediately", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
	})
}

// TestPrefetchContentionYieldRaceAndFailedPrefetchRetry exercises concurrent
// prefetch yield vs detach under -race and verifies that a failed prefetch
// resets prefetchedStart so subsequent in-batch segments retry prefetching.
func TestPrefetchContentionYieldRaceAndFailedPrefetchRetry(t *testing.T) {
	t.Run("prefetch_detach_vs_yield_race", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				return emitTestBatch(runCtx, req, 4, 2*time.Millisecond, nil, emit)
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  1,
			BatchSegments: 4,
			QueueTimeout:  4 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		for iter := range 12 {
			assetID := int64(1000 + iter)
			sessID := int64(100 + iter)
			if _, err := sched.FetchSegment(ctx, testSegReq(sessID, assetID, 0, false)); err != nil {
				t.Fatalf("iter %d seg 0: %v", iter, err)
			}
			waitForCondition(t, 2*time.Second, "batch0 cached", func() bool {
				return segcache.Resident(cache, testSegReq(sessID, assetID, 3, false).CacheKey(3)) && sched.Stats().UsedSlots == 0
			})
			// Trigger watermark prefetch on seg 2, concurrently queue a foreground
			// waiter (causing fgWaiters > 0), and release the session (calling detachPrefetch).
			if _, err := sched.FetchSegment(ctx, testSegReq(sessID, assetID, 2, false)); err != nil {
				t.Fatalf("iter %d seg 2: %v", iter, err)
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = sched.FetchSegment(ctx, testSegReq(900+int64(iter), 9000+int64(iter), 0, false))
			}()
			go func() {
				defer wg.Done()
				time.Sleep(time.Millisecond)
				sched.ReleaseSession(sessID)
			}()
			wg.Wait()
			sched.ReleaseSession(900 + int64(iter))
			waitForCondition(t, 2*time.Second, "iter drain", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0
			})
		}
	})

	t.Run("failed_prefetch_resets_mark_for_retry", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		var seg4Calls atomic.Int32
		seg4Failed := make(chan struct{}, 1)
		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if req.SegmentIndex == 4 {
					if seg4Calls.Add(1) == 1 {
						select {
						case seg4Failed <- struct{}{}:
						default:
						}
						return ErrPoolBusy
					}
				}
				return emitTestBatch(runCtx, req, 4, 0, nil, emit)
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  2,
			BatchSegments: 4,
			QueueTimeout:  2 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		if _, err := sched.FetchSegment(ctx, testSegReq(7, 7, 0, false)); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 2*time.Second, "batch0 cached", func() bool {
			return segcache.Resident(cache, testSegReq(7, 7, 3, false).CacheKey(3)) && sched.Stats().UsedSlots == 0
		})

		// Watermark at seg 2 launches prefetch for seg 4, which fails once.
		if _, err := sched.FetchSegment(ctx, testSegReq(7, 7, 2, false)); err != nil {
			t.Fatal(err)
		}
		awaitBatchEvent(t, seg4Failed)
		waitForCondition(t, 2*time.Second, "failed prefetch drained", func() bool {
			return sched.Stats().UsedSlots == 0 && sched.Stats().ActiveStreams == 0
		})

		// Advancing to seg 3 must retry the seg 4 prefetch instead of being stuck on a stale mark.
		if _, err := sched.FetchSegment(ctx, testSegReq(7, 7, 3, false)); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 2*time.Second, "seg 4 cached after retry", func() bool {
			return segcache.Resident(cache, testSegReq(7, 7, 4, false).CacheKey(4))
		})
		if calls := seg4Calls.Load(); calls < 2 {
			t.Fatalf("seg 4 prefetch calls = %d, want >= 2", calls)
		}
	})
}

// TestRemoteWorkerMidStreamDisconnectFailoverAndRecovery injects mid-stream
// remote worker crashes, busy+dead cluster states, and worker endpoint restarts,
// verifying transparent failover, affinity unpinning, slot-hint accuracy, and
// immediate recovery on endpoint change.
