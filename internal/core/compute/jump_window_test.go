package compute

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func TestBoundSoftwareJump(t *testing.T) {
	for _, tc := range []struct {
		name           string
		seek           bool
		batch          int
		audio          int
		mode, backend  string
		duration, want int64
	}{
		{"jump", true, 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 4000},
		{"capped", true, 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 9100, 4000},
		{"part", true, 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 3300, 3300},
		{"numbered", false, 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"continuous", true, 0, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"first", true, 4, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"audio", true, 1, 0, ModeAudioCMAF, hwspec.BackendSoftware, 0, 0},
		{"muxed", true, 1, 1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"hardware", true, 1, -1, ModeWindowCMAF, hwspec.BackendVAAPI, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := helperwire.JobStartPayload{Mode: tc.mode, AudioStreamIndex: tc.audio, EncodeBackend: tc.backend, GridDurationMS: 4000, DurationMS: tc.duration, StartMS: 32000}
			boundSoftwareJump(&p, tc.seek, tc.batch)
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
