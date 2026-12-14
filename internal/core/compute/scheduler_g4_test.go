package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// g4GatedRunner deterministically gates progressive segment emission so G4/E7
// tests never rely on wall-clock sleeps to synchronize mid-segment events.
type g4GatedRunner struct {
	starts atomic.Int64
	active atomic.Int64

	// onStart is invoked for each RunStreamFrames call.
	onStart func(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error
}

func (r *g4GatedRunner) RunStreamFrames(
	ctx context.Context,
	req SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	r.starts.Add(1)
	r.active.Add(1)
	defer r.active.Add(-1)
	return r.onStart(ctx, req, emitPart)
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestG4_E7_OwnerSeeksMidSegmentRemainingSubscriberCompletesAndTrimsLookahead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxSlots int
	}{
		{name: "two_slots", maxSlots: 2},
		{name: "single_slot_bounded_fair_progress", maxSlots: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cache, err := segcache.NewRingStore(16<<20, "")
			if err != nil {
				t.Fatalf("NewRingStore: %v", err)
			}

			chunk0 := []byte("seg0-part0-")
			chunk1 := []byte("seg0-part1")
			seg10Payload := []byte("seg10-complete")

			seg0Chunk1Gate := make(chan struct{})
			seg0Exited := make(chan struct{})
			var seg0RunCanceled atomic.Bool
			var seg0EmittedAfterZero atomic.Int32

			runner := &g4GatedRunner{
				onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
					if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
						return err
					}
					if req.SegmentIndex == 0 {
						defer close(seg0Exited)
						if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
							return err
						}
						select {
						case <-seg0Chunk1Gate:
						case <-runCtx.Done():
							seg0RunCanceled.Store(true)
							return runCtx.Err()
						}
						if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true); err != nil {
							return err
						}
						// If lookahead is properly trimmed, emitPart(0, ..., true) returned
						// errBatchComplete and we never reach seg 1..5.
						for seg := 1; seg <= 5; seg++ {
							seg0EmittedAfterZero.Add(1)
							if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("seg%d", seg)), true); err != nil {
								return err
							}
						}
						return nil
					}
					return emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, seg10Payload, true)
				},
			}

			sched, err := NewScheduler(runner, cache, SchedulerConfig{
				MaxPoolSlots:      tc.maxSlots,
				QueueTimeout:      3 * time.Second,
				SeekDebounce:      -1,
				LookaheadSegments: 6,
				IdleTimeout:       30 * time.Second,
			})
			if err != nil {
				t.Fatalf("NewScheduler: %v", err)
			}
			defer func() { _ = sched.Close() }()

			reqA := SegmentRequest{
				SessionID:      101,
				AssetID:        9001,
				MediaRevision:  1,
				ProfileHash:    "1080p-h264",
				Track:          "muxed",
				SegmentIndex:   0,
				GridDurationMS: 4000,
				Mode:           ModeWindowCMAF,
			}
			reqB := reqA
			reqB.SessionID = 202

			aChunk0 := make(chan struct{}, 1)
			aSeg0Done := make(chan error, 1)
			go func() {
				_, _, serr := sched.StreamSegment(ctx, reqA, func(chunk []byte) error {
					select {
					case aChunk0 <- struct{}{}:
					default:
					}
					return nil
				})
				aSeg0Done <- serr
			}()

			select {
			case <-aChunk0:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for viewer A chunk 0")
			}

			bChunk0 := make(chan struct{}, 1)
			type streamRes struct {
				data []byte
				err  error
			}
			bDone := make(chan streamRes, 1)
			go func() {
				var buf bytes.Buffer
				_, _, serr := sched.StreamSegment(ctx, reqB, func(chunk []byte) error {
					buf.Write(chunk)
					select {
					case bChunk0 <- struct{}{}:
					default:
					}
					return nil
				})
				bDone <- streamRes{data: buf.Bytes(), err: serr}
			}()

			select {
			case <-bChunk0:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for viewer B chunk 0")
			}

			if starts := runner.starts.Load(); starts != 1 {
				t.Fatalf("expected 1 runner start before seek, got %d", starts)
			}

			// Viewer A (the initiating owner) seeks to seg 10 mid-segment!
			seekReq := reqA
			seekReq.SegmentIndex = 10
			aSeekDone := make(chan streamRes, 1)
			go func() {
				var buf bytes.Buffer
				_, _, serr := sched.StreamSegment(ctx, seekReq, func(chunk []byte) error {
					buf.Write(chunk)
					return nil
				})
				aSeekDone <- streamRes{data: buf.Bytes(), err: serr}
			}()

			// Viewer A's obsolete seg 0 reader must exit promptly with ErrPreempted.
			select {
			case errA0 := <-aSeg0Done:
				if !errors.Is(errA0, ErrPreempted) {
					t.Fatalf("viewer A obsolete seg 0 err = %v, want ErrPreempted", errA0)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for viewer A obsolete seg 0 reader to exit")
			}

			// With 2 slots, A's seek completes immediately even BEFORE B's seg 0 finishes.
			if tc.maxSlots >= 2 {
				select {
				case resA10 := <-aSeekDone:
					if resA10.err != nil || !bytes.Equal(resA10.data, seg10Payload) {
						t.Fatalf("viewer A seek(10) = (%q, %v), want %q", resA10.data, resA10.err, seg10Payload)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for viewer A seek(10) on second slot")
				}
			}

			// Seg 0 producer must NOT have been canceled while B still needs seg 0.
			if seg0RunCanceled.Load() {
				t.Fatal("owner seek canceled shared seg 0 producer while subscriber B was active")
			}

			// Open chunk 1 gate: B must receive complete seg 0, producer must trim lookahead and exit.
			close(seg0Chunk1Gate)

			wantSeg0 := append(append([]byte(nil), chunk0...), chunk1...)
			select {
			case resB := <-bDone:
				if resB.err != nil || !bytes.Equal(resB.data, wantSeg0) {
					t.Fatalf("viewer B seg 0 = (%q, %v), want %q", resB.data, resB.err, wantSeg0)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for viewer B to finish seg 0")
			}

			select {
			case <-seg0Exited:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for detached seg 0 producer to exit after trimming lookahead")
			}

			if extra := seg0EmittedAfterZero.Load(); extra != 0 {
				t.Fatalf("detached producer encoded %d unneeded lookahead segments after finishing B's seg 0", extra)
			}

			if tc.maxSlots == 1 {
				select {
				case resA10 := <-aSeekDone:
					if resA10.err != nil || !bytes.Equal(resA10.data, seg10Payload) {
						t.Fatalf("viewer A seek(10) on 1-slot pool = (%q, %v), want %q", resA10.data, resA10.err, seg10Payload)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for viewer A seek(10) after B's seg 0 released slot")
				}
			}

			// Complete seg 0 must be cached.
			if got, cerr := cache.Get(ctx, reqA.CacheKey(0)); cerr != nil || !bytes.Equal(got, wantSeg0) {
				t.Fatalf("segcache seg 0 = (%q, %v), want %q", got, cerr, wantSeg0)
			}

			sched.ReleaseSession(reqA.SessionID)
			waitForCondition(t, 2*time.Second, "scheduler drain after ReleaseSession(A)", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0 && runner.active.Load() == 0
			})
		})
	}
}

func TestG4_E7_OwnerReleaseSessionMidSegmentKeepsProducerAliveForSubscriber(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	chunk0 := []byte("shared-part0-")
	chunk1 := []byte("shared-part1")
	gate := make(chan struct{})
	exited := make(chan struct{})
	var extraEmits atomic.Int32

	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			defer close(exited)
			if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
				return err
			}
			if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
				return err
			}
			select {
			case <-gate:
			case <-runCtx.Done():
				return runCtx.Err()
			}
			if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true); err != nil {
				return err
			}
			extraEmits.Add(1)
			return emitPart(1, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg1"), true)
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      1,
		SeekDebounce:      -1,
		LookaheadSegments: 6,
		IdleTimeout:       30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	reqA := SegmentRequest{
		SessionID: 11, AssetID: 9002, MediaRevision: 1, ProfileHash: "720p", Track: "muxed",
		SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	reqB := reqA
	reqB.SessionID = 22

	aGot0 := make(chan struct{}, 1)
	aErrCh := make(chan error, 1)
	go func() {
		_, _, serr := sched.StreamSegment(ctx, reqA, func([]byte) error {
			select {
			case aGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		aErrCh <- serr
	}()
	<-aGot0

	bGot0 := make(chan struct{}, 1)
	bResCh := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := sched.StreamSegment(ctx, reqB, func(chunk []byte) error {
			buf.Write(chunk)
			select {
			case bGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		bResCh <- struct {
			data []byte
			err  error
		}{data: buf.Bytes(), err: serr}
	}()
	<-bGot0

	// Owner A stops playback mid-segment; ReleaseSession(A) must return promptly
	// without killing the producer needed by B.
	releaseDone := make(chan struct{})
	go func() {
		sched.ReleaseSession(reqA.SessionID)
		close(releaseDone)
	}()

	select {
	case <-releaseDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ReleaseSession(A) blocked on shared producer serving subscriber B")
	}

	select {
	case errA := <-aErrCh:
		if !errors.Is(errA, ErrPreempted) {
			t.Fatalf("stopped owner A err = %v, want ErrPreempted", errA)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stopped owner A reader to exit")
	}

	// Producer must still hold its 1 slot while running for B.
	if st := sched.Stats(); st.UsedSlots != 1 || st.ActiveStreams != 1 {
		t.Fatalf("expected shared producer to keep 1 slot/stream for B, got %+v", st)
	}

	close(gate)

	want := append(append([]byte(nil), chunk0...), chunk1...)
	resB := <-bResCh
	if resB.err != nil || !bytes.Equal(resB.data, want) {
		t.Fatalf("subscriber B result = (%q, %v), want %q", resB.data, resB.err, want)
	}
	<-exited
	if extraEmits.Load() != 0 {
		t.Fatalf("expected detached producer to trim lookahead after seg 0, got %d extra emits", extraEmits.Load())
	}

	waitForCondition(t, 2*time.Second, "drain after subscriber B completes", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0 && runner.active.Load() == 0
	})
}

func TestG4_E7_OwnerSeeksBeforeFirstWriteRemainingSubscriberCompletes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	seg0Started := make(chan struct{}, 1)
	seg0Gate := make(chan struct{})
	seg0Payload := []byte("seg0-after-gate")
	seg10Payload := []byte("seg10-payload")

	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
				return err
			}
			if req.SegmentIndex == 0 {
				select {
				case seg0Started <- struct{}{}:
				default:
				}
				select {
				case <-seg0Gate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				return emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, seg0Payload, true)
			}
			return emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, seg10Payload, true)
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 4,
		IdleTimeout:       -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	reqA := SegmentRequest{
		SessionID: 31, AssetID: 9003, MediaRevision: 1, ProfileHash: "720p", Track: "muxed",
		SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	reqB := reqA
	reqB.SessionID = 32

	aErrCh := make(chan error, 1)
	go func() {
		_, _, serr := sched.StreamSegment(ctx, reqA, func([]byte) error { return nil })
		aErrCh <- serr
	}()
	<-seg0Started

	bResCh := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		d, e := sched.FetchSegment(ctx, reqB)
		bResCh <- struct {
			data []byte
			err  error
		}{data: d, err: e}
	}()

	// Wait until B has registered its coalesced subscription on seg 0.
	waitForCondition(t, 2*time.Second, "viewer B coalesced subscription", func() bool {
		return sched.Stats().CoalescedWaits >= 1
	})

	// Owner A seeks to seg 10 BEFORE any chunk of seg 0 was written.
	seekReq := reqA
	seekReq.SegmentIndex = 10
	got10, err := sched.FetchSegment(ctx, seekReq)
	if err != nil || !bytes.Equal(got10, seg10Payload) {
		t.Fatalf("viewer A seek(10) = (%q, %v), want %q", got10, err, seg10Payload)
	}
	if errA := <-aErrCh; !errors.Is(errA, ErrPreempted) {
		t.Fatalf("viewer A seg 0 err = %v, want ErrPreempted", errA)
	}

	close(seg0Gate)
	resB := <-bResCh
	if resB.err != nil || !bytes.Equal(resB.data, seg0Payload) {
		t.Fatalf("viewer B seg 0 = (%q, %v), want %q", resB.data, resB.err, seg0Payload)
	}
	if starts := runner.starts.Load(); starts != 2 {
		t.Fatalf("expected 2 total runner starts (seg 0 + seg 10), got %d", starts)
	}

	sched.ReleaseSession(reqA.SessionID)
	waitForCondition(t, 2*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
	})
}

func TestG4_SubscriberOnlyDepartureAndLastDepartureLifecycle(t *testing.T) {
	t.Run("subscriber_departure_does_not_harm_owner", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		cache, _ := segcache.NewRingStore(16<<20, "")
		chunk0 := []byte("p0-")
		chunk1 := []byte("p1")
		gate := make(chan struct{})

		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
				_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
				if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
					return err
				}
				select {
				case <-gate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				return emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true)
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: -1})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer func() { _ = sched.Close() }()

		reqA := SegmentRequest{SessionID: 41, AssetID: 9004, MediaRevision: 1, ProfileHash: "720p", Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF}
		reqB := reqA
		reqB.SessionID = 42
		reqC := reqA
		reqC.SessionID = 43

		aGot0 := make(chan struct{}, 1)
		aDone := make(chan struct {
			data []byte
			err  error
		}, 1)
		go func() {
			var buf bytes.Buffer
			_, _, serr := sched.StreamSegment(ctx, reqA, func(c []byte) error {
				buf.Write(c)
				select {
				case aGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			aDone <- struct {
				data []byte
				err  error
			}{buf.Bytes(), serr}
		}()
		<-aGot0

		ctxB, cancelB := context.WithCancel(ctx)
		bGot0 := make(chan struct{}, 1)
		bDone := make(chan error, 1)
		go func() {
			_, _, serr := sched.StreamSegment(ctxB, reqB, func([]byte) error {
				select {
				case bGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			bDone <- serr
		}()
		<-bGot0

		cGot0 := make(chan struct{}, 1)
		cDone := make(chan error, 1)
		go func() {
			_, _, serr := sched.StreamSegment(ctx, reqC, func([]byte) error {
				select {
				case cGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			cDone <- serr
		}()
		<-cGot0

		// Subscriber B cancels ctx; Subscriber C calls ReleaseSession(C).
		cancelB()
		if errB := <-bDone; !errors.Is(errB, context.Canceled) {
			t.Fatalf("subscriber B cancel err = %v, want context.Canceled", errB)
		}
		sched.ReleaseSession(reqC.SessionID)
		if errC := <-cDone; !errors.Is(errC, ErrPreempted) {
			t.Fatalf("subscriber C release err = %v, want ErrPreempted", errC)
		}

		// Owner A must complete seg 0 undisturbed.
		close(gate)
		resA := <-aDone
		want := append(append([]byte(nil), chunk0...), chunk1...)
		if resA.err != nil || !bytes.Equal(resA.data, want) {
			t.Fatalf("owner A = (%q, %v), want %q", resA.data, resA.err, want)
		}

		sched.ReleaseSession(reqA.SessionID)
		waitForCondition(t, 2*time.Second, "drain", func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
	})

	for _, lastExitMode := range []string{"release_session", "cancel_ctx"} {
		t.Run("last_subscriber_departure_"+lastExitMode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cache, _ := segcache.NewRingStore(16<<20, "")
			gate := make(chan struct{})
			runnerCanceled := make(chan struct{})

			runner := &g4GatedRunner{
				onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
					_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
					if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, []byte("partial-p0"), false); err != nil {
						return err
					}
					select {
					case <-gate:
						return emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("p1"), true)
					case <-runCtx.Done():
						close(runnerCanceled)
						return runCtx.Err()
					}
				},
			}

			sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 1, SeekDebounce: -1, IdleTimeout: -1})
			if err != nil {
				t.Fatalf("NewScheduler: %v", err)
			}
			defer func() { _ = sched.Close() }()

			reqA := SegmentRequest{SessionID: 51, AssetID: 9005, MediaRevision: 1, ProfileHash: "720p", Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF}
			reqB := reqA
			reqB.SessionID = 52
			reqC := reqA
			reqC.SessionID = 53

			aGot0 := make(chan struct{}, 1)
			go func() {
				_, _, _ = sched.StreamSegment(ctx, reqA, func([]byte) error {
					select {
					case aGot0 <- struct{}{}:
					default:
					}
					return nil
				})
			}()
			<-aGot0

			bGot0 := make(chan struct{}, 1)
			go func() {
				_, _, _ = sched.StreamSegment(ctx, reqB, func([]byte) error {
					select {
					case bGot0 <- struct{}{}:
					default:
					}
					return nil
				})
			}()
			<-bGot0

			ctxC, cancelC := context.WithCancel(ctx)
			defer cancelC()
			cGot0 := make(chan struct{}, 1)
			cDone := make(chan error, 1)
			go func() {
				_, _, serr := sched.StreamSegment(ctxC, reqC, func([]byte) error {
					select {
					case cGot0 <- struct{}{}:
					default:
					}
					return nil
				})
				cDone <- serr
			}()
			<-cGot0

			// Owner A leaves -> producer stays alive for B and C.
			sched.ReleaseSession(reqA.SessionID)
			// Subscriber B leaves -> producer still stays alive for C.
			sched.ReleaseSession(reqB.SessionID)

			select {
			case <-runnerCanceled:
				t.Fatal("producer canceled prematurely while subscriber C was still active")
			default:
			}
			if st := sched.Stats(); st.UsedSlots != 1 || st.ActiveStreams != 1 {
				t.Fatalf("expected 1 active stream/slot while C remains, got %+v", st)
			}

			// Last subscriber C leaves -> producer MUST cancel immediately without opening gate!
			if lastExitMode == "release_session" {
				sched.ReleaseSession(reqC.SessionID)
				if errC := <-cDone; !errors.Is(errC, ErrPreempted) {
					t.Fatalf("last subscriber C err = %v, want ErrPreempted", errC)
				}
			} else {
				cancelC()
				if errC := <-cDone; !errors.Is(errC, context.Canceled) {
					t.Fatalf("last subscriber C err = %v, want context.Canceled", errC)
				}
			}

			select {
			case <-runnerCanceled:
			case <-time.After(2 * time.Second):
				t.Fatal("producer was not canceled after last subscriber departed")
			}

			// Partial seg 0 MUST NOT be cached.
			if _, cerr := cache.Get(ctx, reqA.CacheKey(0)); cerr == nil {
				t.Fatal("partial seg 0 polluted segcache after last-subscriber cancellation")
			}

			waitForCondition(t, 2*time.Second, "zero slots/streams/sessions after last departure", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0 && runner.active.Load() == 0
			})
		})
	}
}

type noIOCacheGuard struct {
	segcache.Store
	forbidIO atomic.Bool
	ioCalls  atomic.Int64
}

func (g *noIOCacheGuard) Get(ctx context.Context, key segcache.SegmentKey) ([]byte, error) {
	if g.forbidIO.Load() {
		g.ioCalls.Add(1)
	}
	return g.Store.Get(ctx, key)
}

func (g *noIOCacheGuard) Put(ctx context.Context, key segcache.SegmentKey, data []byte) error {
	if g.forbidIO.Load() {
		g.ioCalls.Add(1)
	}
	return g.Store.Put(ctx, key, data)
}

func TestG4_ObserveCachedSegmentSemanticsAndZeroIO(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rawCache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	guardCache := &noIOCacheGuard{Store: rawCache}

	runner := newSyntheticStreamRunner(200, 1*time.Millisecond)
	sched, err := NewScheduler(runner, guardCache, SchedulerConfig{
		MaxPoolSlots:      4,
		SeekDebounce:      -1,
		LookaheadSegments: 4,
		IdleTimeout:       30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	videoReq := SegmentRequest{
		SessionID: 61, AssetID: 9010, MediaRevision: 1, ProfileHash: "1080p", Track: "video",
		SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	audioReq := SegmentRequest{
		SessionID: 61, AssetID: 9010, MediaRevision: 1, ProfileHash: "1080p", Track: "audio-1",
		SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeAudioCMAF,
	}

	if _, err := sched.FetchSegment(ctx, videoReq); err != nil {
		t.Fatalf("FetchSegment(video 0): %v", err)
	}
	if _, err := sched.FetchSegment(ctx, audioReq); err != nil {
		t.Fatalf("FetchSegment(audio 0): %v", err)
	}
	waitForCondition(t, 2*time.Second, "video and audio lookahead pause at seg 4", func() bool {
		return runner.maxEmitted(61) >= 4
	})
	// Wait briefly until both lanes have settled at the lookahead watermark before
	// enabling the strict zero-IO guard around non-waking ObserveCachedSegment calls.
	waitForCondition(t, 2*time.Second, "video seg 4 and audio seg 4 cached", func() bool {
		_, ev := rawCache.Get(ctx, videoReq.CacheKey(4))
		_, ea := rawCache.Get(ctx, audioReq.CacheKey(4))
		return ev == nil && ea == nil
	})

	// 1. init (-1) and SessionID==0 are strict no-ops with zero cache I/O.
	guardCache.forbidIO.Store(true)
	initHit := videoReq
	initHit.SegmentIndex = -1
	sched.ObserveCachedSegment(initHit)
	anonHit := videoReq
	anonHit.SessionID = 0
	anonHit.SegmentIndex = 100
	sched.ObserveCachedSegment(anonHit)
	guardCache.forbidIO.Store(false)
	if calls := guardCache.ioCalls.Load(); calls != 0 {
		t.Fatalf("init/anon ObserveCachedSegment performed %d cache I/O calls, want 0", calls)
	}
	if st := sched.Stats(); st.ActiveStreams != 2 || st.UsedSlots != 2 {
		t.Fatalf("init/anon ObserveCachedSegment must not retire streams: %+v", st)
	}

	// 2. In-window cached segment advances cursor and wakes lookahead without retiring.
	inWin := videoReq
	inWin.SegmentIndex = 2
	sched.ObserveCachedSegment(inWin)
	waitForCondition(t, 2*time.Second, "in-window cursor advance reaches seg 6", func() bool {
		_, err := rawCache.Get(ctx, videoReq.CacheKey(6))
		return err == nil
	})
	if st := sched.Stats(); st.ActiveStreams != 2 || st.UsedSlots != 2 {
		t.Fatalf("in-window ObserveCachedSegment must not retire streams: %+v", st)
	}

	// 3. Far-ahead cached jump on video lane retires ONLY video stream with zero cache I/O,
	// leaving audio lane active.
	guardCache.forbidIO.Store(true)
	farJump := SegmentRequest{
		SessionID: 61, AssetID: 9010, MediaRevision: 1, ProfileHash: "1080p", Track: "video",
		SegmentIndex: 150, GridDurationMS: 4000, Mode: ModeWindowCMAF,
	}
	sched.ObserveCachedSegment(farJump)
	waitForCondition(t, 2*time.Second, "video lane retirement while audio remains", func() bool {
		st := sched.Stats()
		return st.ActiveStreams == 1 && st.UsedSlots == 1
	})

	// 4. Timeline change (different GridDurationMS) on audio lane retires audio stream with zero cache I/O.
	diffTimeline := audioReq
	diffTimeline.GridDurationMS = 2000
	diffTimeline.SegmentIndex = 1
	sched.ObserveCachedSegment(diffTimeline)
	waitForCondition(t, 2*time.Second, "audio lane retirement on timeline change", func() bool {
		st := sched.Stats()
		return st.ActiveStreams == 0 && st.UsedSlots == 0 && st.ActiveSessions == 0
	})
	guardCache.forbidIO.Store(false)

	if calls := guardCache.ioCalls.Load(); calls != 0 {
		t.Fatalf("ObserveCachedSegment performed %d cache I/O calls, want 0", calls)
	}
}

func TestG4_ObserveCachedSegmentProtectsRemainingSubscriber(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, _ := segcache.NewRingStore(16<<20, "")
	chunk0 := []byte("cached-jump-p0-")
	chunk1 := []byte("cached-jump-p1")
	gate := make(chan struct{})
	var extraEmits atomic.Int32

	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
				return err
			}
			select {
			case <-gate:
			case <-runCtx.Done():
				return runCtx.Err()
			}
			if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true); err != nil {
				return err
			}
			extraEmits.Add(1)
			return emitPart(1, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg1"), true)
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 2, SeekDebounce: -1, LookaheadSegments: 6, IdleTimeout: -1})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	reqA := SegmentRequest{SessionID: 71, AssetID: 9011, MediaRevision: 1, ProfileHash: "1080p", Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF}
	reqB := reqA
	reqB.SessionID = 72

	aGot0 := make(chan struct{}, 1)
	aDone := make(chan error, 1)
	go func() {
		_, _, serr := sched.StreamSegment(ctx, reqA, func([]byte) error {
			select {
			case aGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		aDone <- serr
	}()
	<-aGot0

	bGot0 := make(chan struct{}, 1)
	bDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := sched.StreamSegment(ctx, reqB, func(c []byte) error {
			buf.Write(c)
			select {
			case bGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		bDone <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-bGot0

	// Owner A jumps to a far cached segment via ObserveCachedSegment.
	jumpReq := reqA
	jumpReq.SegmentIndex = 500
	sched.ObserveCachedSegment(jumpReq)

	if errA := <-aDone; !errors.Is(errA, ErrPreempted) {
		t.Fatalf("owner A seg 0 err after cached jump = %v, want ErrPreempted", errA)
	}

	close(gate)
	resB := <-bDone
	want := append(append([]byte(nil), chunk0...), chunk1...)
	if resB.err != nil || !bytes.Equal(resB.data, want) {
		t.Fatalf("subscriber B after owner cached jump = (%q, %v), want %q", resB.data, resB.err, want)
	}
	if extraEmits.Load() != 0 {
		t.Fatalf("expected detached producer to trim lookahead, got %d extra emits", extraEmits.Load())
	}
	waitForCondition(t, 2*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
	})
}

func TestG4_SlowReaderDoesNotBlockFastReaderOrHoldDetachedProducerSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, _ := segcache.NewRingStore(16<<20, "")
	chunk0 := []byte("slow-p0-")
	chunk1 := []byte("slow-p1")
	gate := make(chan struct{})

	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
				return err
			}
			select {
			case <-gate:
			case <-runCtx.Done():
				return runCtx.Err()
			}
			if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true); err != nil {
				return err
			}
			// Park in lookahead wait unless owner detaches/trims.
			for seg := 1; seg <= 6; seg++ {
				if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("s%d", seg)), true); err != nil {
					return err
				}
			}
			return nil
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      1,
		SeekDebounce:      -1,
		LookaheadSegments: 6,
		IdleTimeout:       30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	reqA := SegmentRequest{SessionID: 81, AssetID: 9012, MediaRevision: 1, ProfileHash: "1080p", Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF}
	reqB := reqA
	reqB.SessionID = 82

	aGot0 := make(chan struct{}, 1)
	aDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := sched.StreamSegment(ctx, reqA, func(c []byte) error {
			buf.Write(c)
			select {
			case aGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		aDone <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-aGot0

	bBlockedInWrite := make(chan struct{}, 1)
	bUnblockWrite := make(chan struct{})
	bDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		first := true
		_, _, serr := sched.StreamSegment(ctx, reqB, func(c []byte) error {
			buf.Write(c)
			if first {
				first = false
				bBlockedInWrite <- struct{}{}
				<-bUnblockWrite
			}
			return nil
		})
		bDone <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-bBlockedInWrite

	// Release chunk 1 while slow reader B is blocked inside its chunk 0 callback.
	close(gate)

	want := append(append([]byte(nil), chunk0...), chunk1...)
	select {
	case resA := <-aDone:
		if resA.err != nil || !bytes.Equal(resA.data, want) {
			t.Fatalf("fast reader A = (%q, %v), want %q", resA.data, resA.err, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow reader B blocked fast reader A")
	}

	// Owner A stops while slow reader B is STILL blocked inside its callback!
	// Because seg 0 is already emitted, the producer must exit immediately and
	// release its compute slot instead of being held by slow reader B.
	sched.ReleaseSession(reqA.SessionID)
	waitForCondition(t, 2*time.Second, "producer slot release while slow reader B is still blocked", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && runner.active.Load() == 0
	})

	// Unblock slow reader B: it still drains chunk 1 cleanly from its segment ref.
	close(bUnblockWrite)
	resB := <-bDone
	if resB.err != nil || !bytes.Equal(resB.data, want) {
		t.Fatalf("slow reader B after unblock = (%q, %v), want %q", resB.data, resB.err, want)
	}
	waitForCondition(t, 2*time.Second, "session drain after slow reader exits", func() bool {
		return sched.Stats().ActiveSessions == 0
	})
}

func TestG4_WorkerCrashMidSegmentNoPartialCacheNoLeakedSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, _ := segcache.NewRingStore(16<<20, "")
	crashErr := errors.New("simulated worker crash mid-segment")
	gate := make(chan struct{})
	var attempt atomic.Int32

	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			n := attempt.Add(1)
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if n == 1 {
				if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, []byte("partial-before-crash"), false); err != nil {
					return err
				}
				<-gate
				return crashErr
			}
			return emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("healthy-seg0"), true)
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 1, SeekDebounce: -1, IdleTimeout: -1})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	reqA := SegmentRequest{SessionID: 91, AssetID: 9013, MediaRevision: 1, ProfileHash: "720p", Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF}
	reqB := reqA
	reqB.SessionID = 92

	aGot0 := make(chan struct{}, 1)
	aErrCh := make(chan error, 1)
	go func() {
		_, _, serr := sched.StreamSegment(ctx, reqA, func([]byte) error {
			select {
			case aGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		aErrCh <- serr
	}()
	<-aGot0

	bGot0 := make(chan struct{}, 1)
	bErrCh := make(chan error, 1)
	go func() {
		_, _, serr := sched.StreamSegment(ctx, reqB, func([]byte) error {
			select {
			case bGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		bErrCh <- serr
	}()
	<-bGot0

	close(gate)

	if errA := <-aErrCh; !errors.Is(errA, crashErr) {
		t.Fatalf("viewer A crash err = %v, want %v", errA, crashErr)
	}
	if errB := <-bErrCh; !errors.Is(errB, crashErr) {
		t.Fatalf("viewer B crash err = %v, want %v", errB, crashErr)
	}

	if _, cerr := cache.Get(ctx, reqA.CacheKey(0)); cerr == nil {
		t.Fatal("crashed partial seg 0 polluted segcache")
	}

	waitForCondition(t, 2*time.Second, "slot release after worker crash", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
	})

	// Next attempt must succeed using the reclaimed slot and cache the full segment.
	got, err := sched.FetchSegment(ctx, reqA)
	if err != nil || string(got) != "healthy-seg0" {
		t.Fatalf("recovery FetchSegment = (%q, %v), want healthy-seg0", got, err)
	}
}

func TestG4_StalePeerOrderingAndSharedProducerProtection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("rejects_stale_and_duplicate_peer_events_per_lane", func(t *testing.T) {
		sharedBus := bus.NewMemoryBus("cluster")
		defer sharedBus.Close()
		cache, _ := segcache.NewRingStore(16<<20, "")

		runner := newSyntheticStreamRunner(200, 1*time.Millisecond)
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      2,
			SeekDebounce:      -1,
			LookaheadSegments: 4,
			IdleTimeout:       30 * time.Second,
			EventBus:          sharedBus,
			NodeID:            "node-a",
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer func() { _ = sched.Close() }()

		req := SegmentRequest{
			SessionID: 142, AssetID: 9020, MediaRevision: 1, ProfileHash: "1080p", Track: "video",
			SegmentIndex: 50, GridDurationMS: 4000, Mode: ModeWindowCMAF,
		}
		sKeyStr := streamIdentityFor(req).String()

		// Advance peer sequence for (node-b, sess=142, video) to Seq=2.
		publish := func(pe seekPreemptEvent) {
			b, _ := json.Marshal(pe)
			sched.handleSeekPreemptEvent(ctx, bus.Event{Topic: bus.TopicSeekPreempt, Payload: b})
		}
		publish(seekPreemptEvent{
			Op: bus.SeekPreemptOpSeek, NodeID: "node-b", SessionID: 142, Lane: "video", StreamKey: sKeyStr, TargetSegment: 50, Seq: 2,
		})

		// Start local stream at seg 50 on node-a.
		if _, err := sched.FetchSegment(ctx, req); err != nil {
			t.Fatalf("FetchSegment(50): %v", err)
		}
		preemptsBefore := sched.Stats().Preemptions

		// Stale seek (Seq=1), duplicate seek (Seq=2), and stale StopAll (Seq=1)
		// from node-b MUST all be rejected before mutating state.
		publish(seekPreemptEvent{
			Op: bus.SeekPreemptOpSeek, NodeID: "node-b", SessionID: 142, Lane: "video", StreamKey: sKeyStr, TargetSegment: 10, Seq: 1,
		})
		publish(seekPreemptEvent{
			Op: bus.SeekPreemptOpSeek, NodeID: "node-b", SessionID: 142, Lane: "video", StreamKey: sKeyStr, TargetSegment: 90, Seq: 2,
		})
		publish(seekPreemptEvent{
			NodeID: "node-b", SessionID: 142, Seq: 1, Op: bus.SeekPreemptOpStopAll,
		})

		st := sched.Stats()
		if st.ActiveStreams != 1 || st.UsedSlots != 1 || st.Preemptions != preemptsBefore {
			t.Fatalf("stale/duplicate peer events unexpectedly mutated stream: %+v", st)
		}

		// A strictly newer StopAll (Seq=3) MUST be accepted and retire the stream.
		publish(seekPreemptEvent{
			NodeID: "node-b", SessionID: 142, Seq: 3, Op: bus.SeekPreemptOpStopAll,
		})
		waitForCondition(t, 2*time.Second, "newer peer StopAll retires stream", func() bool {
			st := sched.Stats()
			return st.ActiveStreams == 0 && st.UsedSlots == 0 && st.Preemptions == preemptsBefore+1
		})
	})

	t.Run("peer_preempt_hint_does_not_kill_shared_producer_with_other_subscriber", func(t *testing.T) {
		sharedBus := bus.NewMemoryBus("cluster")
		defer sharedBus.Close()
		cache, _ := segcache.NewRingStore(16<<20, "")

		chunk0 := []byte("peer-hint-p0-")
		chunk1 := []byte("peer-hint-p1")
		gate := make(chan struct{})

		runnerA := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
				_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
				if err := emitPart(0, mediaframe.Header{Type: mediaframe.TypePart}, chunk0, false); err != nil {
					return err
				}
				select {
				case <-gate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				return emitPart(0, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, chunk1, true)
			},
		}
		runnerB := newSyntheticStreamRunner(100, 1*time.Millisecond)

		schedA, err := NewScheduler(runnerA, cache, SchedulerConfig{
			MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "node-a",
		})
		if err != nil {
			t.Fatalf("NewScheduler A: %v", err)
		}
		defer func() { _ = schedA.Close() }()

		schedB, err := NewScheduler(runnerB, cache, SchedulerConfig{
			MaxPoolSlots: 2, SeekDebounce: -1, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "node-b",
		})
		if err != nil {
			t.Fatalf("NewScheduler B: %v", err)
		}
		defer func() { _ = schedB.Close() }()

		reqA := SegmentRequest{SessionID: 201, AssetID: 9021, MediaRevision: 1, ProfileHash: "1080p", Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF}
		reqB := reqA
		reqB.SessionID = 202

		aGot0 := make(chan struct{}, 1)
		aDone := make(chan error, 1)
		go func() {
			_, _, serr := schedA.StreamSegment(ctx, reqA, func([]byte) error {
				select {
				case aGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			aDone <- serr
		}()
		<-aGot0

		bGot0 := make(chan struct{}, 1)
		bDone := make(chan struct {
			data []byte
			err  error
		}, 1)
		go func() {
			var buf bytes.Buffer
			_, _, serr := schedA.StreamSegment(ctx, reqB, func(c []byte) error {
				buf.Write(c)
				select {
				case bGot0 <- struct{}{}:
				default:
				}
				return nil
			})
			bDone <- struct {
				data []byte
				err  error
			}{buf.Bytes(), serr}
		}()
		<-bGot0

		// Cross-node StopAll for Session A arrives from node-b!
		schedB.ReleaseSession(reqA.SessionID)

		// Session A's reader on node-a exits with ErrPreempted, while the producer
		// stays alive for Session B!
		select {
		case errA := <-aDone:
			if !errors.Is(errA, ErrPreempted) {
				t.Fatalf("session A err after cross-node release = %v, want ErrPreempted", errA)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for cross-node StopAll to detach session A")
		}

		close(gate)
		resB := <-bDone
		want := append(append([]byte(nil), chunk0...), chunk1...)
		if resB.err != nil || !bytes.Equal(resB.data, want) {
			t.Fatalf("subscriber B after cross-node owner stop = (%q, %v), want %q", resB.data, resB.err, want)
		}

		waitForCondition(t, 2*time.Second, "node-a drain", func() bool {
			st := schedA.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
		})
	})

	t.Run("timeline_separates_streamIdentity_and_preserves_lane_suffix", func(t *testing.T) {
		r4s := SegmentRequest{AssetID: 1, MediaRevision: 1, ProfileHash: "p", Track: "audio-1", GridDurationMS: 4000, Mode: ModeAudioCMAF}
		r2s := r4s
		r2s.GridDurationMS = 2000

		id4 := streamIdentityFor(r4s)
		id2 := streamIdentityFor(r2s)
		if id4 == id2 {
			t.Fatalf("expected distinct streamIdentity for 4s vs 2s timelines: %+v == %+v", id4, id2)
		}
		if id4.String() == id2.String() {
			t.Fatalf("expected distinct String() for 4s vs 2s timelines: %q", id4.String())
		}
		if lane := sessionLaneForStreamKey(id4.String()); lane != "audio" {
			t.Fatalf("sessionLaneForStreamKey(%q) = %q, want audio", id4.String(), lane)
		}
		rVid := r4s
		rVid.Track = "video"
		rVid.Mode = ModeWindowCMAF
		if lane := sessionLaneForStreamKey(streamIdentityFor(rVid).String()); lane != "video" {
			t.Fatalf("sessionLaneForStreamKey(video) = %q, want video", lane)
		}
	})
}

func TestG4_PrefetchStreamProtectsCoalescedSubscriberOnOwnerStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	pfChunk0 := []byte("pf-seg4-p0-")
	pfChunk1 := []byte("pf-seg4-p1")
	pfChunk0Sent := make(chan struct{}, 1)
	pfGate := make(chan struct{})
	pfExited := make(chan struct{})
	var pfExtraEmits atomic.Int32

	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
			if req.SegmentIndex == 0 {
				for seg := 0; seg < 4; seg++ {
					if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("batch0-seg%d", seg)), true); err != nil {
						return err
					}
				}
				return nil
			}
			if req.SegmentIndex == 4 {
				defer close(pfExited)
				if err := emitPart(4, mediaframe.Header{Type: mediaframe.TypePart}, pfChunk0, false); err != nil {
					return err
				}
				select {
				case pfChunk0Sent <- struct{}{}:
				default:
				}
				select {
				case <-pfGate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				if err := emitPart(4, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, pfChunk1, true); err != nil {
					return err
				}
				for seg := 5; seg < 8; seg++ {
					pfExtraEmits.Add(1)
					if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("pf-seg%d", seg)), true); err != nil {
						return err
					}
				}
				return nil
			}
			return nil
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	reqA := SegmentRequest{
		SessionID: 301, AssetID: 9030, MediaRevision: 1, ProfileHash: "1080p", Track: "video",
		SegmentIndex: 0, GridDurationMS: 4000, TotalDurationMS: 20 * 4000, Mode: ModeWindowCMAF,
	}
	if _, err := sched.FetchSegment(ctx, reqA); err != nil {
		t.Fatalf("FetchSegment(0): %v", err)
	}
	waitForCondition(t, 2*time.Second, "batch0 seg 3 cached", func() bool {
		_, cerr := cache.Get(ctx, reqA.CacheKey(3))
		return cerr == nil
	})

	// Reading seg 2 (50% watermark of 4-seg batch) triggers background prefetch at seg 4.
	reqA2 := reqA
	reqA2.SegmentIndex = 2
	if _, err := sched.FetchSegment(ctx, reqA2); err != nil {
		t.Fatalf("FetchSegment(2): %v", err)
	}
	select {
	case <-pfChunk0Sent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background prefetch seg 4 chunk 0")
	}

	// Viewer B joins the in-flight prefetch stream for seg 4.
	reqB := reqA
	reqB.SessionID = 302
	reqB.SegmentIndex = 4
	bGot0 := make(chan struct{}, 1)
	bDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		var buf bytes.Buffer
		_, _, serr := sched.StreamSegment(ctx, reqB, func(c []byte) error {
			buf.Write(c)
			select {
			case bGot0 <- struct{}{}:
			default:
			}
			return nil
		})
		bDone <- struct {
			data []byte
			err  error
		}{buf.Bytes(), serr}
	}()
	<-bGot0

	// Session A stops -> cancels A's prefetch ownership, but MUST NOT truncate Viewer B.
	sched.ReleaseSession(reqA.SessionID)

	close(pfGate)
	resB := <-bDone
	want := append(append([]byte(nil), pfChunk0...), pfChunk1...)
	if resB.err != nil || !bytes.Equal(resB.data, want) {
		t.Fatalf("viewer B on detached prefetch = (%q, %v), want %q", resB.data, resB.err, want)
	}
	<-pfExited
	if extra := pfExtraEmits.Load(); extra != 0 {
		t.Fatalf("detached prefetch emitted %d unneeded segments after B's seg 4", extra)
	}

	waitForCondition(t, 2*time.Second, "drain after detached prefetch", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ActiveSessions == 0
	})
}
