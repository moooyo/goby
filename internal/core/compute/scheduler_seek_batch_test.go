package compute

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type hookResidentStore struct {
	segcache.Store
	onResident func(segcache.SegmentKey)
}

func (h *hookResidentStore) Resident(key segcache.SegmentKey) bool {
	if h.onResident != nil {
		h.onResident(key)
	}
	return segcache.Resident(h.Store, key)
}

func assertBatchLaneInvariantsLocked(t *testing.T, s *Scheduler) {
	t.Helper()
	indexed := 0
	for laneKey, streams := range s.batchLanes {
		if len(streams) == 0 {
			t.Errorf("empty map retained in batchLanes for %+v", laneKey)
		}
		for sKey := range streams {
			k := sessionStreamKey{sessionID: laneKey.sessionID, streamKey: sKey}
			if _, ok := s.sessionBatches[k]; !ok {
				t.Errorf("batchLanes references missing sessionBatches key %+v", k)
			}
			if gotLane := sessionLaneForTrack(sKey.track); gotLane != laneKey.lane {
				t.Errorf("batchLanes lane mismatch: key=%+v track=%q normalized=%q", laneKey, sKey.track, gotLane)
			}
			indexed++
		}
	}
	if indexed != len(s.sessionBatches) {
		t.Errorf("batchLanes indexed %d streams != sessionBatches len %d", indexed, len(s.sessionBatches))
	}
}

func awaitBatchEvent[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for scheduler event")
		var zero T
		return zero
	}
}

func TestSchedulerSeekByTimeSingleSegmentThenResumesNormalBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name      string
		startSeg  int
		versioned bool
	}{
		{name: "versioned_repeated_seek_seg_10", startSeg: 10, versioned: true},
		{name: "versioned_repeated_seek_seg_0", startSeg: 0, versioned: true},
		{name: "unversioned_cold_seek_seg_0", startSeg: 0, versioned: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startSeg := tc.startSeg
			cache, err := segcache.NewRingStore(16<<20, "")
			if err != nil {
				t.Fatalf("NewRingStore: %v", err)
			}

			var (
				mu         sync.Mutex
				dispatched []SegmentRequest
				emitted    []int
			)
			runner := &g4GatedRunner{
				onStart: func(_ context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
					mu.Lock()
					dispatched = append(dispatched, req)
					mu.Unlock()
					if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
						return err
					}
					limit := 4
					if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
						limit = req.MaxBatchSegments
					}
					for seg := req.SegmentIndex; seg < req.SegmentIndex+limit; seg++ {
						if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("seg-%d", seg)), true); err != nil {
							return err
						}
						mu.Lock()
						emitted = append(emitted, seg)
						mu.Unlock()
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

			baseReq := SegmentRequest{
				SessionID:       401,
				AssetID:         7001 + int64(startSeg),
				MediaRevision:   1,
				ProfileHash:     "1080p",
				Track:           "video",
				SegmentIndex:    startSeg,
				GridDurationMS:  4000,
				TotalDurationMS: 40 * 4000,
				Mode:            ModeWindowCMAF,
				SeekByTime:      true,
			}

			if tc.versioned {
				// Prime the lane with an initial versioned jump so the tested jump is a repeated seek.
				primeReq := baseReq
				primeReq.IntentRevision = 1
				primeReq.SegmentIndex = 25
				if _, err := sched.FetchSegment(ctx, primeReq); err != nil {
					t.Fatalf("FetchSegment(prime seg 25): %v", err)
				}
				waitForCondition(t, 2*time.Second, "prime batch exits", func() bool {
					st := sched.Stats()
					return st.ActiveStreams == 0 && st.UsedSlots == 0
				})
				mu.Lock()
				dispatched = nil
				emitted = nil
				mu.Unlock()
				baseReq.IntentRevision = 2
			}

			// 1. Explicit time jump produces only the target segment and records no batch tracker.
			got, err := sched.FetchSegment(ctx, baseReq)
			if err != nil {
				t.Fatalf("FetchSegment(SeekByTime seg %d): %v", startSeg, err)
			}
			if string(got) != fmt.Sprintf("seg-%d", startSeg) {
				t.Fatalf("got %q, want seg-%d", got, startSeg)
			}
			waitForCondition(t, 2*time.Second, "single-segment stream exits", func() bool {
				st := sched.Stats()
				return st.ActiveStreams == 0 && st.UsedSlots == 0
			})

			mu.Lock()
			if len(dispatched) != 1 || dispatched[0].MaxBatchSegments != 1 {
				t.Fatalf("seek dispatch = %+v, want 1 dispatch with MaxBatchSegments=1", dispatched)
			}
			if len(emitted) != 1 || emitted[0] != startSeg {
				t.Fatalf("seek emitted = %v, want [%d]", emitted, startSeg)
			}
			mu.Unlock()

			if segcache.Resident(cache, baseReq.CacheKey(startSeg+1)) {
				t.Fatalf("segment %d should not be pre-encoded by SeekByTime jump to %d", startSeg+1, startSeg)
			}

			sched.mu.RLock()
			batchCount := len(sched.sessionBatches)
			assertBatchLaneInvariantsLocked(t, sched)
			sched.mu.RUnlock()
			if batchCount != 0 {
				t.Fatalf("SeekByTime recorded %d sessionBatches entries, want 0", batchCount)
			}

			// 2. First numbered miss (startSeg+1) resumes normal 4-segment batching and records the batch window.
			nextReq := baseReq
			nextReq.SeekByTime = false
			nextReq.SegmentIndex = startSeg + 1
			gotNext, err := sched.FetchSegment(ctx, nextReq)
			if err != nil {
				t.Fatalf("FetchSegment(numbered seg %d): %v", startSeg+1, err)
			}
			if string(gotNext) != fmt.Sprintf("seg-%d", startSeg+1) {
				t.Fatalf("got %q, want seg-%d", gotNext, startSeg+1)
			}
			waitForCondition(t, 2*time.Second, "normal batch completes through startSeg+4", func() bool {
				return segcache.Resident(cache, baseReq.CacheKey(startSeg+4)) && sched.Stats().ActiveStreams == 0
			})

			mu.Lock()
			if len(dispatched) != 2 || dispatched[1].MaxBatchSegments != 0 || dispatched[1].SegmentIndex != startSeg+1 {
				t.Fatalf("numbered dispatch = %+v, want seg=%d MaxBatchSegments=0", dispatched, startSeg+1)
			}
			mu.Unlock()

			sKey := streamIdentityFor(nextReq)
			sched.mu.RLock()
			bt := sched.sessionBatches[sessionStreamKey{sessionID: nextReq.SessionID, streamKey: sKey}]
			if bt == nil || bt.batchStart != startSeg+1 || bt.batchLen != 4 {
				sched.mu.RUnlock()
				t.Fatalf("batchTracker after normal batch = %+v, want batchStart=%d batchLen=4", bt, startSeg+1)
			}
			assertBatchLaneInvariantsLocked(t, sched)
			sched.mu.RUnlock()

			// 3. Reaching 50% watermark (startSeg+3) triggers background prefetch of [startSeg+5..startSeg+8].
			wmReq := nextReq
			wmReq.SegmentIndex = startSeg + 3
			if _, err := sched.FetchSegment(ctx, wmReq); err != nil {
				t.Fatalf("FetchSegment(watermark seg %d): %v", wmReq.SegmentIndex, err)
			}
			waitForCondition(t, 2*time.Second, "watermark prefetch fills startSeg+5", func() bool {
				return segcache.Resident(cache, baseReq.CacheKey(startSeg+5))
			})
		})
	}
}

func TestSchedulerSeekByTimeDoesNotTruncateInitOrSharedProducer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	seg10Started := make(chan struct{}, 1)
	releaseBatch := make(chan struct{})
	var (
		mu         sync.Mutex
		dispatched []SegmentRequest
	)
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
			mu.Lock()
			dispatched = append(dispatched, req)
			mu.Unlock()
			if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
				return err
			}
			limit := 4
			if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
				limit = req.MaxBatchSegments
			}
			for seg := req.SegmentIndex; seg < req.SegmentIndex+limit; seg++ {
				if seg == 10 {
					if err := emitPart(10, mediaframe.Header{Type: mediaframe.TypePart}, []byte("p0-"), false); err != nil {
						return err
					}
					select {
					case seg10Started <- struct{}{}:
					default:
					}
					select {
					case <-releaseBatch:
					case <-runCtx.Done():
						return runCtx.Err()
					}
					if err := emitPart(10, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("p1"), true); err != nil {
						return err
					}
					continue
				}
				if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("seg-%d", seg)), true); err != nil {
					return err
				}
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

	// 1. init.mp4 (-1) must never be clamped to 1 segment even if SeekByTime were set.
	initReq := SegmentRequest{
		SessionID:       501,
		AssetID:         7101,
		MediaRevision:   1,
		ProfileHash:     "1080p",
		Track:           "video",
		SegmentIndex:    -1,
		GridDurationMS:  4000,
		TotalDurationMS: 40 * 4000,
		Mode:            ModeWindowCMAF,
		SeekByTime:      true,
	}
	if _, err := sched.FetchSegment(ctx, initReq); err != nil {
		t.Fatalf("FetchSegment(init): %v", err)
	}
	waitForCondition(t, 2*time.Second, "init batch emits full [0..3]", func() bool {
		return segcache.Resident(cache, initReq.CacheKey(3)) && sched.Stats().ActiveStreams == 0
	})

	// 2. Shared producer started by Viewer A at seg 10 must not be truncated when Viewer B coalesces via SeekByTime.
	reqA := SegmentRequest{
		SessionID:       502,
		AssetID:         7102,
		MediaRevision:   1,
		ProfileHash:     "1080p",
		Track:           "video",
		SegmentIndex:    10,
		GridDurationMS:  4000,
		TotalDurationMS: 40 * 4000,
		Mode:            ModeWindowCMAF,
	}
	aErrCh := make(chan error, 1)
	go func() {
		_, err := sched.FetchSegment(ctx, reqA)
		aErrCh <- err
	}()
	awaitBatchEvent(t, seg10Started)

	reqB := reqA
	reqB.SessionID = 503
	reqB.SeekByTime = true
	bGotPart0 := make(chan struct{}, 1)
	bErrCh := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		_, _, err := sched.StreamSegment(ctx, reqB, func(chunk []byte) error {
			buf.Write(chunk)
			select {
			case bGotPart0 <- struct{}{}:
			default:
			}
			return nil
		})
		if err == nil && buf.String() != "p0-p1" {
			err = fmt.Errorf("unexpected seg10 bytes %q", buf.String())
		}
		bErrCh <- err
	}()
	awaitBatchEvent(t, bGotPart0)

	close(releaseBatch)
	if err := awaitBatchEvent(t, aErrCh); err != nil {
		t.Fatalf("Viewer A FetchSegment(10): %v", err)
	}
	if err := awaitBatchEvent(t, bErrCh); err != nil {
		t.Fatalf("Viewer B SeekByTime FetchSegment(10): %v", err)
	}
	waitForCondition(t, 2*time.Second, "shared producer finishes full batch [10..13]", func() bool {
		return segcache.Resident(cache, reqA.CacheKey(13)) && sched.Stats().ActiveStreams == 0
	})

	mu.Lock()
	if len(dispatched) != 2 {
		t.Fatalf("expected exactly 2 runner dispatches (init + shared seg 10), got %d", len(dispatched))
	}
	mu.Unlock()
}

func TestSchedulerMaybePrefetchNextBatchUnlockRelockWindowStaleness(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(sched *Scheduler, req SegmentRequest, sKey streamIdentity)
	}{
		{
			name: "in_place_window_shift_during_unlock",
			mutate: func(sched *Scheduler, req SegmentRequest, sKey streamIdentity) {
				// Advance the existing tracker in-place as if playback jumped to batchStart=20.
				sched.mu.Lock()
				sched.recordBatchWindowLocked(req.SessionID, sKey, 20, 4, req.IntentRevision)
				sched.mu.Unlock()
			},
		},
		{
			name: "tracker_replaced_during_unlock",
			mutate: func(sched *Scheduler, req SegmentRequest, sKey streamIdentity) {
				// Remove and replace the tracker (even at the same batchStart) while unlocked.
				sched.mu.Lock()
				sched.cancelSessionPrefetchesForLaneLocked(req.SessionID, "video")
				sched.recordBatchWindowLocked(req.SessionID, sKey, 0, 4, req.IntentRevision)
				sched.mu.Unlock()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseStore, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatalf("NewRingStore: %v", err)
			}

			probeEntered := make(chan struct{})
			probeRelease := make(chan struct{})
			var hookedOnce atomic.Bool
			hookStore := &hookResidentStore{
				Store: baseStore,
				onResident: func(key segcache.SegmentKey) {
					if key.Index == 4 && hookedOnce.CompareAndSwap(false, true) {
						close(probeEntered)
						select {
						case <-probeRelease:
						case <-t.Context().Done():
						}
					}
				},
			}

			var prefetchStarts atomic.Int32
			runner := &g4GatedRunner{
				onStart: func(_ context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
					prefetchStarts.Add(1)
					return emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("pf"), true)
				},
			}

			sched, err := NewScheduler(runner, hookStore, SchedulerConfig{
				MaxPoolSlots:  2,
				BatchSegments: 4,
				SeekDebounce:  -1,
				IdleTimeout:   -1,
			})
			if err != nil {
				t.Fatalf("NewScheduler: %v", err)
			}
			defer func() { _ = sched.Close() }()

			req := SegmentRequest{
				SessionID:       601,
				IntentRevision:  1,
				AssetID:         7201,
				MediaRevision:   1,
				ProfileHash:     "1080p",
				Track:           "video",
				SegmentIndex:    2,
				GridDurationMS:  4000,
				TotalDurationMS: 40 * 4000,
				Mode:            ModeWindowCMAF,
			}
			sKey := streamIdentityFor(req)
			sched.mu.Lock()
			sched.recordBatchWindowLocked(req.SessionID, sKey, 0, 4, req.IntentRevision)
			sched.mu.Unlock()

			done := make(chan struct{})
			go func() {
				defer close(done)
				sched.maybePrefetchNextBatch(req, sKey)
			}()

			awaitBatchEvent(t, probeEntered)
			tc.mutate(sched, req, sKey)
			close(probeRelease)
			awaitBatchEvent(t, done)

			// Drain any erroneously launched prefetch before checking the runner.
			if err := sched.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if got := prefetchStarts.Load(); got != 0 {
				t.Fatalf("stale prefetch launched %d times after unlock/relock window mutation, want 0", got)
			}
		})
	}
}

func TestSchedulerPrefetchCancelSharedSubscriberAndNoZombieBatchTracker(t *testing.T) {
	t.Run("shared_subscriber_on_later_seg_leaves_no_zombie_tracker", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}

		pfStarted := make(chan struct{}, 1)
		pfRelease := make(chan struct{})
		pfDone := make(chan struct{})
		var pfExtraEmits atomic.Int32

		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
				_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
				if req.SegmentIndex == 0 {
					for seg := 0; seg < 4; seg++ {
						if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("b0-%d", seg)), true); err != nil {
							return err
						}
					}
					return nil
				}
				if req.SegmentIndex == 4 {
					defer close(pfDone)
					if err := emitPart(4, mediaframe.Header{Type: mediaframe.TypePart}, []byte("pf4-p0"), false); err != nil {
						return err
					}
					select {
					case pfStarted <- struct{}{}:
					default:
					}
					select {
					case <-pfRelease:
					case <-runCtx.Done():
						return runCtx.Err()
					}
					if err := emitPart(4, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("-p1"), true); err != nil {
						return err
					}
					if err := emitPart(5, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("pf5"), true); err != nil {
						return err
					}
					for seg := 6; seg < 8; seg++ {
						pfExtraEmits.Add(1)
						if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("pf%d", seg)), true); err != nil {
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
			SessionID: 701, AssetID: 7301, MediaRevision: 1, ProfileHash: "1080p", Track: "video",
			SegmentIndex: 0, GridDurationMS: 4000, TotalDurationMS: 20 * 4000, Mode: ModeWindowCMAF,
		}
		if _, err := sched.FetchSegment(ctx, reqA); err != nil {
			t.Fatalf("FetchSegment(0): %v", err)
		}
		waitForCondition(t, 2*time.Second, "batch0 seg 3 cached", func() bool {
			return segcache.Resident(cache, reqA.CacheKey(3))
		})

		reqA2 := reqA
		reqA2.SegmentIndex = 2
		if _, err := sched.FetchSegment(ctx, reqA2); err != nil {
			t.Fatalf("FetchSegment(2): %v", err)
		}
		awaitBatchEvent(t, pfStarted)

		// Viewer B subscribes to seg 5 (not seg 4) on A's prefetch stream.
		reqB := reqA
		reqB.SessionID = 702
		reqB.SegmentIndex = 5
		bDone := make(chan struct {
			data []byte
			err  error
		}, 1)
		go func() {
			data, ferr := sched.FetchSegment(ctx, reqB)
			bDone <- struct {
				data []byte
				err  error
			}{data, ferr}
		}()
		waitForCondition(t, 2*time.Second, "viewer B subscribed to prefetch", func() bool {
			return sched.Stats().CoalescedWaits > 0
		})

		// ReleaseSession(A) must return immediately without blocking on Viewer B's stream.
		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			sched.ReleaseSession(reqA.SessionID)
		}()
		select {
		case <-releaseDone:
		case <-time.After(2 * time.Second):
			t.Fatal("ReleaseSession(A) blocked on shared prefetch subscriber B")
		}

		close(pfRelease)
		resB := awaitBatchEvent(t, bDone)
		if resB.err != nil || string(resB.data) != "pf5" {
			t.Fatalf("Viewer B seg 5 = (%q, %v), want (\"pf5\", nil)", resB.data, resB.err)
		}
		awaitBatchEvent(t, pfDone)
		if extra := pfExtraEmits.Load(); extra != 0 {
			t.Fatalf("detached prefetch emitted %d segments beyond B's seg 5, want 0", extra)
		}

		// Detached prefetch emitting seg 4 MUST NOT resurrect a zombie batchTracker for released Session A.
		sched.mu.RLock()
		kA := sessionStreamKey{sessionID: reqA.SessionID, streamKey: streamIdentityFor(reqA)}
		zombieBT := sched.sessionBatches[kA]
		assertBatchLaneInvariantsLocked(t, sched)
		sched.mu.RUnlock()
		if zombieBT != nil {
			t.Fatalf("detached prefetch resurrected zombie batchTracker for released session A: %+v", zombieBT)
		}
	})

	t.Run("release_and_detach_wait_for_exclusive_prefetch_teardown", func(t *testing.T) {
		for _, op := range []string{"ReleaseSession", "DetachSessionLane"} {
			t.Run(op, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				cache, err := segcache.NewRingStore(16<<20, "")
				if err != nil {
					t.Fatalf("NewRingStore: %v", err)
				}

				pfEntered := make(chan struct{}, 1)
				runner := &g4GatedRunner{
					onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
						_ = emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true)
						if req.SegmentIndex == 0 {
							for seg := 0; seg < 4; seg++ {
								if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("b0"), true); err != nil {
									return err
								}
							}
							return nil
						}
						select {
						case pfEntered <- struct{}{}:
						default:
						}
						<-runCtx.Done()
						return runCtx.Err()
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

				req := SegmentRequest{
					SessionID: 710, AssetID: 7310, MediaRevision: 1, ProfileHash: "1080p", Track: "video",
					SegmentIndex: 0, GridDurationMS: 4000, TotalDurationMS: 20 * 4000, Mode: ModeWindowCMAF,
				}
				if _, err := sched.FetchSegment(ctx, req); err != nil {
					t.Fatalf("FetchSegment(0): %v", err)
				}
				waitForCondition(t, 2*time.Second, "batch0 cached", func() bool {
					return segcache.Resident(cache, req.CacheKey(3))
				})
				req2 := req
				req2.SegmentIndex = 2
				if _, err := sched.FetchSegment(ctx, req2); err != nil {
					t.Fatalf("FetchSegment(2): %v", err)
				}
				awaitBatchEvent(t, pfEntered)

				if op == "ReleaseSession" {
					sched.ReleaseSession(req.SessionID)
				} else {
					sched.DetachSessionLane(req.SessionID, "video", 0)
				}

				// Immediately upon return, the exclusive prefetch runner must have exited and released its slot.
				st := sched.Stats()
				if st.UsedSlots != 0 || st.ActiveStreams != 0 {
					t.Fatalf("after %s: UsedSlots=%d ActiveStreams=%d, want 0/0", op, st.UsedSlots, st.ActiveStreams)
				}
				sched.mu.RLock()
				if len(sched.sessionBatches) != 0 || len(sched.batchLanes) != 0 {
					sched.mu.RUnlock()
					t.Fatalf("after %s: sessionBatches=%d batchLanes=%d, want 0/0", op, len(sched.sessionBatches), len(sched.batchLanes))
				}
				sched.mu.RUnlock()
			})
		}
	})
}

func TestSchedulerBatchLanesIsolationAndCapacity(t *testing.T) {
	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &benchStreamRunner{payload: []byte("seg"), hold: false}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  4,
		BatchSegments: 4,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	t.Run("lane_isolation_and_multi_stream_per_lane", func(t *testing.T) {
		v1 := streamIdentity{assetID: 1, mediaRevision: 1, profileHash: "1080p", track: "video", timeline: segcache.Timeline{GridMS: 4000}, mode: ModeWindowCMAF}
		v2 := streamIdentity{assetID: 2, mediaRevision: 1, profileHash: "720p", track: "video", timeline: segcache.Timeline{GridMS: 4000}, mode: ModeWindowCMAF}
		a0 := streamIdentity{assetID: 1, mediaRevision: 1, profileHash: "aac", track: "audio-0", timeline: segcache.Timeline{GridMS: 4000}, mode: ModeAudioCMAF}
		a1 := streamIdentity{assetID: 1, mediaRevision: 1, profileHash: "aac", track: "audio-1", timeline: segcache.Timeline{GridMS: 4000}, mode: ModeAudioCMAF}

		var v1Canceled, v2Canceled, a0Canceled, s2Canceled atomic.Int32
		sched.mu.Lock()
		sched.recordBatchWindowLocked(1, v1, 0, 4, 1)
		sched.recordBatchWindowLocked(1, v2, 0, 4, 1)
		sched.recordBatchWindowLocked(1, a0, 0, 4, 1)
		sched.recordBatchWindowLocked(1, a1, 0, 4, 1)
		sched.recordBatchWindowLocked(2, v1, 0, 4, 1)
		sched.sessionBatches[sessionStreamKey{sessionID: 1, streamKey: v1}].cancels[1] = func() *activeStream { v1Canceled.Add(1); return nil }
		sched.sessionBatches[sessionStreamKey{sessionID: 1, streamKey: v2}].cancels[2] = func() *activeStream { v2Canceled.Add(1); return nil }
		sched.sessionBatches[sessionStreamKey{sessionID: 1, streamKey: a0}].cancels[3] = func() *activeStream { a0Canceled.Add(1); return nil }
		sched.sessionBatches[sessionStreamKey{sessionID: 2, streamKey: v1}].cancels[4] = func() *activeStream { s2Canceled.Add(1); return nil }
		assertBatchLaneInvariantsLocked(t, sched)
		sched.mu.Unlock()

		// Detaching session 1's video lane cancels both video streams on session 1,
		// preserves session 1's audio lane and session 2's video lane.
		sched.DetachSessionLane(1, "video", 1)

		if v1Canceled.Load() != 1 || v2Canceled.Load() != 1 {
			t.Fatalf("session 1 video cancels = (%d, %d), want (1, 1)", v1Canceled.Load(), v2Canceled.Load())
		}
		if a0Canceled.Load() != 0 || s2Canceled.Load() != 0 {
			t.Fatalf("unexpected cross-lane/session cancels: audio=%d sess2=%d", a0Canceled.Load(), s2Canceled.Load())
		}

		sched.mu.RLock()
		if _, ok := sched.batchLanes[sessionLaneKey{sessionID: 1, lane: "video"}]; ok {
			sched.mu.RUnlock()
			t.Fatal("session 1 video lane was not pruned from batchLanes")
		}
		if len(sched.batchLanes[sessionLaneKey{sessionID: 1, lane: "audio"}]) != 2 {
			sched.mu.RUnlock()
			t.Fatal("session 1 audio lane should retain both audio-0 and audio-1")
		}
		if len(sched.batchLanes[sessionLaneKey{sessionID: 2, lane: "video"}]) != 1 {
			sched.mu.RUnlock()
			t.Fatal("session 2 video lane should be preserved")
		}
		assertBatchLaneInvariantsLocked(t, sched)
		sched.mu.RUnlock()
	})

	t.Run("capacity_evicts_idle_and_protects_active_prefetches", func(t *testing.T) {
		sched2, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  4,
			BatchSegments: 4,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer func() { _ = sched2.Close() }()

		makeKey := func(id int64) sessionStreamKey {
			return sessionStreamKey{
				sessionID: id,
				streamKey: streamIdentity{
					assetID:       id,
					mediaRevision: 1,
					profileHash:   "1080p",
					track:         "video",
					timeline:      segcache.Timeline{GridMS: 4000},
					mode:          ModeWindowCMAF,
				},
			}
		}

		// 1. Fill to maxSessionBatchTrackers with idle trackers -> 4097th evicts 1 idle and keeps invariants.
		sched2.mu.Lock()
		for i := int64(1); i <= maxSessionBatchTrackers; i++ {
			k := makeKey(i)
			if !sched2.addBatchLocked(k, &batchTracker{batchStart: 0, batchLen: 4, prefetchedStart: -1, cancels: make(map[uint64]func() *activeStream)}) {
				sched2.mu.Unlock()
				t.Fatalf("addBatchLocked failed at %d", i)
			}
		}
		extraKey := makeKey(maxSessionBatchTrackers + 1)
		if !sched2.addBatchLocked(extraKey, &batchTracker{batchStart: 0, batchLen: 4, prefetchedStart: -1, cancels: make(map[uint64]func() *activeStream)}) {
			sched2.mu.Unlock()
			t.Fatal("addBatchLocked should evict an idle tracker when at capacity")
		}
		if len(sched2.sessionBatches) != maxSessionBatchTrackers {
			sched2.mu.Unlock()
			t.Fatalf("len(sessionBatches) = %d, want %d", len(sched2.sessionBatches), maxSessionBatchTrackers)
		}
		assertBatchLaneInvariantsLocked(t, sched2)

		// 2. Mark all trackers active (len(cancels) > 0) -> new key must fail without evicting any active tracker.
		for _, bt := range sched2.sessionBatches {
			bt.cancels[1] = func() *activeStream { return nil }
		}
		overflowKey := makeKey(maxSessionBatchTrackers + 2)
		if sched2.addBatchLocked(overflowKey, &batchTracker{batchStart: 0, batchLen: 4, prefetchedStart: -1, cancels: make(map[uint64]func() *activeStream)}) {
			sched2.mu.Unlock()
			t.Fatal("addBatchLocked should refuse insertion when all trackers hold active prefetches")
		}
		if len(sched2.sessionBatches) != maxSessionBatchTrackers {
			sched2.mu.Unlock()
			t.Fatalf("len(sessionBatches) = %d, want %d", len(sched2.sessionBatches), maxSessionBatchTrackers)
		}
		if _, ok := sched2.sessionBatches[overflowKey]; ok {
			sched2.mu.Unlock()
			t.Fatal("overflowKey must not be present in sessionBatches")
		}
		// Replacing an already-present key at full active capacity must succeed without evicting others.
		if !sched2.addBatchLocked(extraKey, sched2.sessionBatches[extraKey]) {
			sched2.mu.Unlock()
			t.Fatal("addBatchLocked on existing key at capacity should succeed")
		}
		assertBatchLaneInvariantsLocked(t, sched2)
		sched2.mu.Unlock()

		// 3. Close clears both sessionBatches and batchLanes.
		if err := sched2.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		sched2.mu.RLock()
		if len(sched2.sessionBatches) != 0 || len(sched2.batchLanes) != 0 {
			sched2.mu.RUnlock()
			t.Fatalf("after Close: sessionBatches=%d batchLanes=%d, want 0/0", len(sched2.sessionBatches), len(sched2.batchLanes))
		}
		sched2.mu.RUnlock()
	})
}
