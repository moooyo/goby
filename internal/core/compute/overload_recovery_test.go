package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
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
func TestRemoteWorkerMidStreamDisconnectFailoverAndRecovery(t *testing.T) {
	hw := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendVAAPI,
		Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
	}
	makeRemoteReq := func(sessID, assetID int64, seg int, localInput string) SegmentRequest {
		return SegmentRequest{
			SessionID:      sessID,
			IntentRevision: 1,
			AssetID:        assetID,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "video",
			SegmentIndex:   seg,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
			SourceRangeURL: fmt.Sprintf("http://edge/media/%d/direct", assetID),
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				Input:            localInput,
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				VideoCodec:       "h264",
			},
		}
	}

	t.Run("midstream_disconnect_unpins_and_fails_over_owner_and_peer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("r"), 32))
		if err != nil {
			t.Fatal(err)
		}

		// Mode on w-drop:
		//   0 = healthy
		//   1 = emit init + partial seg, then drop without EOS
		//   2 = emit init + seg N complete, wait on gate, then drop before seg N+1
		var (
			dropMode atomic.Int32
			seg4Done = make(chan struct{})
			dropGate = make(chan struct{})
			seg4Once sync.Once
		)

		srvDrop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var hdr workerwire.WindowJobHeader
			if err := json.Unmarshal([]byte(r.Header.Get(HeaderJobSpec)), &hdr); err != nil {
				http.Error(w, "bad spec", http.StatusBadRequest)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-drop"))
			switch dropMode.Load() {
			case 0:
				for i := range hdr.WindowSegments {
					seg := hdr.StartSegment + i
					writeTestMFSeg(mw, seg, []byte(fmt.Sprintf("w-drop-seg-%d", seg)))
				}
				writeTestMFEOS(mw)
			case 1:
				_ = mw.WriteFrame(mediaframe.Header{
					Type:      mediaframe.TypePart,
					Flags:     mediaframe.FlagVideo,
					SegIndex:  uint32(hdr.StartSegment),
					PartIndex: 0,
				}, []byte("truncated-partial-"))
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				// Drop connection abruptly without FlagFinalPart or TypeEOS.
			case 2:
				writeTestMFSeg(mw, hdr.StartSegment, []byte(fmt.Sprintf("w-drop-seg-%d", hdr.StartSegment)))
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				seg4Once.Do(func() { close(seg4Done) })
				select {
				case <-dropGate:
				case <-r.Context().Done():
				}
				// Drop before emitting hdr.StartSegment+1 (no TypeEOS).
			}
		}))
		defer srvDrop.Close()

		var healthyHits atomic.Int32
		srvHealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var hdr workerwire.WindowJobHeader
			if err := json.Unmarshal([]byte(r.Header.Get(HeaderJobSpec)), &hdr); err != nil {
				http.Error(w, "bad spec", http.StatusBadRequest)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			healthyHits.Add(1)
			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "2")
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-healthy"))
			for i := range hdr.WindowSegments {
				seg := hdr.StartSegment + i
				writeTestMFSeg(mw, seg, []byte(fmt.Sprintf("w-healthy-seg-%d", seg)))
			}
			writeTestMFEOS(mw)
		}))
		defer srvHealthy.Close()

		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
		defer reg.Close()
		// Give w-drop higher FreeSlots initially so Session 1 deterministically pins to w-drop.
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-drop", AdvertiseURL: srvDrop.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 4,
		}); err != nil {
			t.Fatal(err)
		}
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-healthy", AdvertiseURL: srvHealthy.URL, Capabilities: hw, EncodeSlots: 2, FreeSlots: 2,
		}); err != nil {
			t.Fatal(err)
		}

		remote := &RemoteWorkerRunner{
			Registry:         reg,
			Auth:             auth,
			CallerID:         "edge-1",
			Client:           srvHealthy.Client(),
			BatchSegments:    4,
			UnhealthyBackoff: 30 * time.Second,
			BusyBackoff:      50 * time.Millisecond,
		}
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		sched, err := NewScheduler(remote, cache, SchedulerConfig{
			MaxPoolSlots:  4,
			BatchSegments: 4,
			QueueTimeout:  3 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		// Step 1: Clean batch pins Session 1 onto w-drop.
		got0, err := sched.FetchSegment(ctx, makeRemoteReq(1, 10, 0, ""))
		if err != nil || string(got0) != "w-drop-seg-0" {
			t.Fatalf("initial fetch = (%q, %v), want w-drop-seg-0", got0, err)
		}
		waitForCondition(t, 2*time.Second, "batch0 drain", func() bool { return sched.Stats().UsedSlots == 0 })

		// Step 2: w-drop crashes mid-segment after emitting init + partial chunk of seg 8.
		// FetchSegment must unpin w-drop, mark it unhealthy without inflating FreeSlots,
		// and transparently fail over to w-healthy.
		dropMode.Store(1)
		got8, err := sched.FetchSegment(ctx, makeRemoteReq(1, 10, 8, ""))
		if err != nil || string(got8) != "w-healthy-seg-8" {
			t.Fatalf("failover after partial-chunk drop = (%q, %v), want w-healthy-seg-8", got8, err)
		}
		waitForCondition(t, 2*time.Second, "batch8 drain", func() bool { return sched.Stats().UsedSlots == 0 })
		if pinned := remote.lookupPinnedWorker(remoteAffinityKey(makeRemoteReq(1, 10, 8, ""))); pinned != "w-healthy" {
			t.Fatalf("expected session 1 re-pinned to w-healthy after mid-stream crash, got %q", pinned)
		}
		// w-drop must remain excluded by SelectCandidates and its cached FreeSlots must stay 0.
		cands, err := reg.SelectCandidates(ctx, CapabilityRequirement{TargetCodec: "h264", TargetBitDepth: 8})
		if err != nil || len(cands) != 1 || cands[0].WorkerID != "w-healthy" {
			t.Fatalf("SelectCandidates after crash = (%+v, %v), want only w-healthy", cands, err)
		}
		reg.mu.RLock()
		dropCachedSlots := reg.workersCache["w-drop"].FreeSlots
		reg.mu.RUnlock()
		if dropCachedSlots != 0 {
			t.Fatalf("crashed worker FreeSlots was inflated to %d, want 0", dropCachedSlots)
		}

		// Step 3: Simulate w-drop restarting on a new AdvertiseURL with the same WorkerID.
		// Heartbeat with changed AdvertiseURL must immediately clear backoffUntil.
		srvDropRestarted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var hdr workerwire.WindowJobHeader
			_ = json.Unmarshal([]byte(r.Header.Get(HeaderJobSpec)), &hdr)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "4")
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-drop-new"))
			for i := range hdr.WindowSegments {
				seg := hdr.StartSegment + i
				writeTestMFSeg(mw, seg, []byte(fmt.Sprintf("w-drop-restarted-seg-%d", seg)))
			}
			writeTestMFEOS(mw)
		}))
		defer srvDropRestarted.Close()

		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-drop", AdvertiseURL: srvDropRestarted.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 4,
		}); err != nil {
			t.Fatal(err)
		}
		candsAfterRestart, err := reg.SelectCandidates(ctx, CapabilityRequirement{TargetCodec: "h264", TargetBitDepth: 8})
		if err != nil || len(candsAfterRestart) != 2 {
			t.Fatalf("expected restarted worker with new URL to recover immediately, got (%+v, %v)", candsAfterRestart, err)
		}

		// Step 4: Sequential own-stream + shared peer failover when worker dies between seg 20 and seg 21.
		// Re-point w-drop to srvDrop in mode 2 (emits seg 20, blocks, then drops before seg 21).
		dropMode.Store(2)
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-drop", AdvertiseURL: srvDrop.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 4,
		}); err != nil {
			t.Fatal(err)
		}
		// Session 2 starts seg 20 on w-drop (highest FreeSlots).
		got20, err := sched.FetchSegment(ctx, makeRemoteReq(2, 20, 20, ""))
		if err != nil || string(got20) != "w-drop-seg-20" {
			t.Fatalf("session 2 seg 20 = (%q, %v), want w-drop-seg-20", got20, err)
		}
		awaitBatchEvent(t, seg4Done)

		// Both owner Session 2 (Section 1 sequential own-stream) and coalesced Peer Session 3
		// (Section 2) request seg 21 while w-drop is still open, then w-drop disconnects!
		s2Seg21 := make(chan struct {
			data []byte
			err  error
		}, 1)
		s3Seg21 := make(chan struct {
			data []byte
			err  error
		}, 1)
		go func() {
			var buf bytes.Buffer
			_, _, err := sched.StreamSegment(ctx, makeRemoteReq(2, 20, 21, ""), func(c []byte) error {
				buf.Write(c)
				return nil
			})
			s2Seg21 <- struct {
				data []byte
				err  error
			}{buf.Bytes(), err}
		}()
		go func() {
			var buf bytes.Buffer
			_, _, err := sched.StreamSegment(ctx, makeRemoteReq(3, 20, 21, ""), func(c []byte) error {
				buf.Write(c)
				return nil
			})
			s3Seg21 <- struct {
				data []byte
				err  error
			}{buf.Bytes(), err}
		}()
		waitForCondition(t, 2*time.Second, "owner and peer subscribed to active stream", func() bool {
			return sched.Stats().CoalescedWaits > 0
		})
		close(dropGate)

		r2 := awaitBatchEvent(t, s2Seg21)
		r3 := awaitBatchEvent(t, s3Seg21)
		if r2.err != nil || string(r2.data) != "w-healthy-seg-21" {
			t.Fatalf("owner sequential seg 21 failover = (%q, %v), want w-healthy-seg-21", r2.data, r2.err)
		}
		if r3.err != nil || string(r3.data) != "w-healthy-seg-21" {
			t.Fatalf("peer coalesced seg 21 failover = (%q, %v), want w-healthy-seg-21", r3.data, r3.err)
		}

		sched.ReleaseSession(1)
		sched.ReleaseSession(2)
		sched.ReleaseSession(3)
		waitForCondition(t, 2*time.Second, "drain", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
	})

	t.Run("dead_worker_plus_busy_worker_retries_and_succeeds", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("b"), 32))
		if err != nil {
			t.Fatal(err)
		}

		srvDead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		}))
		defer srvDead.Close()

		var busyCalls atomic.Int32
		srvBusy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if busyCalls.Add(1) <= 2 {
				w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonSlotsBusy)
				w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "2")
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-busy"))
			writeTestMFSeg(mw, 0, []byte("recovered-from-busy-seg-0"))
			writeTestMFEOS(mw)
		}))
		defer srvBusy.Close()

		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
		defer reg.Close()
		// w-dead has higher FreeSlots so it is attempted first and fails with 502,
		// followed by w-busy returning 503 slots_busy.
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-dead", AdvertiseURL: srvDead.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 4,
		}); err != nil {
			t.Fatal(err)
		}
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-busy", AdvertiseURL: srvBusy.URL, Capabilities: hw, EncodeSlots: 2, FreeSlots: 2,
		}); err != nil {
			t.Fatal(err)
		}

		remote := &RemoteWorkerRunner{
			Registry:         reg,
			Auth:             auth,
			Client:           srvBusy.Client(),
			BatchSegments:    2,
			UnhealthyBackoff: 30 * time.Second,
			BusyBackoff:      20 * time.Millisecond,
		}
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		sched, err := NewScheduler(remote, cache, SchedulerConfig{
			MaxPoolSlots:  2,
			BatchSegments: 2,
			QueueTimeout:  2 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		got, err := sched.FetchSegment(ctx, makeRemoteReq(55, 55, 0, ""))
		if err != nil || string(got) != "recovered-from-busy-seg-0" {
			t.Fatalf("FetchSegment = (%q, %v), want (recovered-from-busy-seg-0, nil)", got, err)
		}
		if busyCalls.Load() < 3 {
			t.Fatalf("expected busy worker retry until available, got %d calls", busyCalls.Load())
		}
	})

	t.Run("hybrid_midstream_disconnect_falls_back_to_local", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("h"), 32))
		if err != nil {
			t.Fatal(err)
		}

		srvDropAfterInit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-drop"))
			// Drop before emitting any bytes of seg 0.
		}))
		defer srvDropAfterInit.Close()

		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
		defer reg.Close()
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-only", AdvertiseURL: srvDropAfterInit.URL, Capabilities: hw, EncodeSlots: 2, FreeSlots: 2,
		}); err != nil {
			t.Fatal(err)
		}

		var localCalls atomic.Int32
		localRunner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				localCalls.Add(1)
				return emitTestBatch(runCtx, req, 2, 0, nil, emit)
			},
		}
		hybrid := &HybridRunner{
			Remote: &RemoteWorkerRunner{
				Registry:         reg,
				Auth:             auth,
				Client:           srvDropAfterInit.Client(),
				BatchSegments:    2,
				UnhealthyBackoff: 30 * time.Second,
			},
			Local: localRunner,
		}

		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		sched, err := NewScheduler(hybrid, cache, SchedulerConfig{
			MaxPoolSlots:  2,
			BatchSegments: 2,
			QueueTimeout:  2 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		var out bytes.Buffer
		_, _, err = sched.StreamSegment(ctx, makeRemoteReq(70, 70, 0, "/tmp/local.mkv"), func(c []byte) error {
			out.Write(c)
			return nil
		})
		if err != nil || out.String() != "a70-s0" {
			t.Fatalf("StreamSegment hybrid fallback = (%q, %v), want (a70-s0, nil)", out.String(), err)
		}
		if localCalls.Load() != 1 {
			t.Fatalf("local fallback calls = %d, want 1", localCalls.Load())
		}
		sched.ReleaseSession(70)
		waitForCondition(t, 2*time.Second, "drain", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
	})

	t.Run("single_worker_midstream_disconnect_preserves_root_cause_error", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("s"), 32))
		if err != nil {
			t.Fatal(err)
		}

		var soloFail atomic.Bool
		srvDrop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var hdr workerwire.WindowJobHeader
			_ = json.Unmarshal([]byte(r.Header.Get(HeaderJobSpec)), &hdr)
			_, _ = io.Copy(io.Discard, r.Body)
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-solo"))
			if !soloFail.Load() {
				for i := range hdr.WindowSegments {
					seg := hdr.StartSegment + i
					writeTestMFSeg(mw, seg, []byte(fmt.Sprintf("solo-seg-%d", seg)))
				}
				writeTestMFEOS(mw)
				return
			}
			_ = mw.WriteError(0, mediaframe.ErrorPayload{Code: "transcode_error", Message: "gpu device lost"})
		}))
		defer srvDrop.Close()

		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
		defer reg.Close()
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID: "w-solo", AdvertiseURL: srvDrop.URL, Capabilities: hw, EncodeSlots: 2, FreeSlots: 2,
		}); err != nil {
			t.Fatal(err)
		}

		remote := &RemoteWorkerRunner{
			Registry:         reg,
			Auth:             auth,
			Client:           srvDrop.Client(),
			BatchSegments:    2,
			UnhealthyBackoff: 30 * time.Second,
		}
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		sched, err := NewScheduler(remote, cache, SchedulerConfig{
			MaxPoolSlots:  2,
			BatchSegments: 2,
			QueueTimeout:  2 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		// Pin session 80 onto w-solo first, then inject a mid-stream GPU crash.
		if got, err := sched.FetchSegment(ctx, makeRemoteReq(80, 80, 0, "")); err != nil || string(got) != "solo-seg-0" {
			t.Fatalf("prime solo fetch = (%q, %v), want solo-seg-0", got, err)
		}
		waitForCondition(t, 2*time.Second, "prime drain", func() bool { return sched.Stats().UsedSlots == 0 })
		if pinned := remote.lookupPinnedWorker(remoteAffinityKey(makeRemoteReq(80, 80, 0, ""))); pinned != "w-solo" {
			t.Fatalf("expected prime pin to w-solo, got %q", pinned)
		}

		soloFail.Store(true)
		_, err = sched.FetchSegment(ctx, makeRemoteReq(80, 80, 10, ""))
		if err == nil || !strings.Contains(err.Error(), "gpu device lost") {
			t.Fatalf("FetchSegment solo crashed worker err = %v, want error containing 'gpu device lost'", err)
		}
		waitForCondition(t, 2*time.Second, "crash drain", func() bool { return sched.Stats().UsedSlots == 0 })
		if pinned := remote.lookupPinnedWorker(remoteAffinityKey(makeRemoteReq(80, 80, 10, ""))); pinned != "" {
			t.Fatalf("expected crashed w-solo to be unpinned, got %q", pinned)
		}
	})
}

func TestSegmentFailoverBudget(t *testing.T) {
	for _, mode := range []string{"no_output", "partial_buffer", "partial_stream"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			cache, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			var attempts atomic.Int32
			var sent atomic.Int32
			runner := &g4GatedRunner{onStart: func(_ context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				attempts.Add(1)
				if mode != "no_output" {
					if err := emit(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart}, []byte("part"), false); err != nil {
						return err
					}
				}
				return remoteUnreachableError{err: errors.New("lost worker")}
			}}
			s, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 1, BatchSegments: 1, SeekDebounce: -1, IdleTimeout: -1})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			req := testSegReq(1, 1, 0, false)
			want := int32(3)
			if mode == "partial_stream" {
				want = 1
				_, _, err = s.StreamSegment(ctx, req, func(data []byte) error { sent.Add(1); return nil })
				if sent.Load() != 1 {
					t.Fatalf("stream spliced or lost data: %d", sent.Load())
				}
			} else {
				var data []byte
				data, err = s.FetchSegment(ctx, req)
				if len(data) != 0 {
					t.Fatal("partial buffer escaped")
				}
			}
			if !isRemoteUnreachableError(err) || attempts.Load() != want {
				t.Fatalf("attempts=%d want=%d err=%v", attempts.Load(), want, err)
			}
		})
	}
}
