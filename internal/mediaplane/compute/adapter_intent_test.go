package compute

import (
	"context"
	"errors"
	"testing"
	"time"

	corecompute "github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type stubFrameRunner struct{}

func (stubFrameRunner) RunStreamFrames(
	ctx context.Context,
	req corecompute.SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
		return err
	}
	for seg := req.SegmentIndex; seg < req.SegmentIndex+12; seg++ {
		if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg"), true); err != nil {
			return err
		}
	}
	return nil
}

func TestAdapterPropagatesIntentRevisionToSegmentRequest(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{})

	t.Run("window_cmaf_from_ticket_claims", func(t *testing.T) {
		req, err := adapter.BuildSegmentRequest(context.Background(), mediaplane.TranscodeRequest{
			Mode:  mediaplane.TranscodeModeWindowCMAF,
			Track: "video",
			Asset: mediaplane.AssetMeta{AssetID: 55, MediaRevision: 2},
			Claims: ticket.Claims{
				SessionID:      10,
				PlaybackID:     777,
				IntentRevision: 4,
			},
			ProfileHash:   "1080p",
			AudioTrackIdx: -1,
			GridMS:        4000,
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest: %v", err)
		}
		if req.SessionID != 777 || req.IntentRevision != 4 {
			t.Fatalf("got SessionID=%d IntentRevision=%d, want 777, 4", req.SessionID, req.IntentRevision)
		}
	})

	t.Run("audio_cmaf_from_ticket_claims", func(t *testing.T) {
		req, err := adapter.BuildSegmentRequest(context.Background(), mediaplane.TranscodeRequest{
			Mode:  mediaplane.TranscodeModeAudioCMAF,
			Track: "audio-0",
			Asset: mediaplane.AssetMeta{AssetID: 56, MediaRevision: 1},
			Claims: ticket.Claims{
				PlaybackID:     888,
				IntentRevision: 7,
			},
			ProfileHash:   "audio-aac",
			AudioTrackIdx: 0,
			GridMS:        4000,
		})
		if err != nil {
			t.Fatalf("BuildSegmentRequest: %v", err)
		}
		if req.SessionID != 888 || req.IntentRevision != 7 {
			t.Fatalf("got SessionID=%d IntentRevision=%d, want 888, 7", req.SessionID, req.IntentRevision)
		}
	})
}

func TestAdapterObserveCachedSegmentIntentCrossNodeOrdering(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	schedA, err := corecompute.NewScheduler(stubFrameRunner{}, cache, corecompute.SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, LookaheadSegments: 2, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "adapter-node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = schedA.Close() }()

	schedB, err := corecompute.NewScheduler(stubFrameRunner{}, cache, corecompute.SchedulerConfig{
		MaxPoolSlots: 2, SeekDebounce: -1, LookaheadSegments: 2, IdleTimeout: 30 * time.Second, EventBus: sharedBus, NodeID: "adapter-node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer func() { _ = schedB.Close() }()

	adapterA := NewAdapter(AdapterConfig{Scheduler: schedA})
	adapterB := NewAdapter(AdapterConfig{Scheduler: schedB})

	// Start rev=1 stream on node-a via Adapter.EnsureSegment.
	if _, err := adapterA.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode:  mediaplane.TranscodeModeWindowCMAF,
		Track: "video",
		Asset: mediaplane.AssetMeta{AssetID: 61, MediaRevision: 1},
		Claims: ticket.Claims{
			PlaybackID:     9123,
			IntentRevision: 1,
		},
		ProfileHash:   "1080p",
		AudioTrackIdx: -1,
		SegmentIndex:  0,
		GridMS:        4000,
	}); err != nil {
		t.Fatalf("adapterA.EnsureSegment(rev=1): %v", err)
	}
	if st := schedA.Stats(); st.ActiveStreams != 1 || st.UsedSlots != 1 {
		t.Fatalf("expected 1 active stream on node-a, got %+v", st)
	}

	// Forward cached jump at rev=2 on node-b -> retires node-a's rev=1 stream.
	keyJump := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: 4000},
		AssetID:       61,
		MediaRevision: 1,
		ProfileHash:   "1080p",
		Track:         "video",
		Index:         40,
	}
	adapterB.ObserveCachedSegmentIntent(9123, 2, keyJump, mediaplane.TranscodeModeWindowCMAF, nil)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if st := schedA.Stats(); st.ActiveStreams == 0 && st.UsedSlots == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := schedA.Stats(); st.ActiveStreams != 0 || st.UsedSlots != 0 {
		t.Fatalf("node-a did not retire rev=1 stream after adapterB cached jump rev=2: %+v", st)
	}

	// Stale EnsureSegment(rev=1) on node-a after rev=2 MUST return ErrRequestPreempted.
	if _, err := adapterA.EnsureSegment(ctx, mediaplane.TranscodeRequest{
		Mode:  mediaplane.TranscodeModeWindowCMAF,
		Track: "video",
		Asset: mediaplane.AssetMeta{AssetID: 61, MediaRevision: 1},
		Claims: ticket.Claims{
			PlaybackID:     9123,
			IntentRevision: 1,
		},
		ProfileHash:   "1080p",
		AudioTrackIdx: -1,
		SegmentIndex:  50,
		GridMS:        4000,
	}); !errors.Is(err, mediaplane.ErrRequestPreempted) {
		t.Fatalf("stale EnsureSegment(rev=1) err = %v, want ErrRequestPreempted", err)
	}
}

type recordingBatchRunner struct {
	batchSize int
	onRun     func(req corecompute.SegmentRequest)
}

func (r *recordingBatchRunner) BatchSize() int { return r.batchSize }

func (r *recordingBatchRunner) RunStreamFrames(
	_ context.Context,
	req corecompute.SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	if r.onRun != nil {
		r.onRun(req)
	}
	if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
		return err
	}
	limit := r.batchSize
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
		limit = req.MaxBatchSegments
	}
	for seg := req.SegmentIndex; seg < req.SegmentIndex+limit; seg++ {
		if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte("seg"), true); err != nil {
			return err
		}
	}
	return nil
}

func TestAdapterPropagatesSeekByTimeWithoutChangingCacheKey(t *testing.T) {
	adapter := NewAdapter(AdapterConfig{})

	for _, tc := range []struct {
		name       string
		mode       string
		track      string
		audioIdx   int
		seekByTime bool
	}{
		{name: "video_seek_true", mode: mediaplane.TranscodeModeWindowCMAF, track: "video", audioIdx: -1, seekByTime: true},
		{name: "video_seek_false", mode: mediaplane.TranscodeModeWindowCMAF, track: "video", audioIdx: -1, seekByTime: false},
		{name: "audio_seek_true", mode: mediaplane.TranscodeModeAudioCMAF, track: "audio-0", audioIdx: 0, seekByTime: true},
		{name: "audio_seek_false", mode: mediaplane.TranscodeModeAudioCMAF, track: "audio-0", audioIdx: 0, seekByTime: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := mediaplane.TranscodeRequest{
				SeekByTime:    tc.seekByTime,
				Mode:          tc.mode,
				Track:         tc.track,
				Asset:         mediaplane.AssetMeta{AssetID: 71, MediaRevision: 3, DurationMS: 60_000},
				Claims:        ticket.Claims{PlaybackID: 555, IntentRevision: 2},
				ProfileHash:   "1080p",
				AudioTrackIdx: tc.audioIdx,
				SegmentIndex:  4,
				GridMS:        4000,
			}
			got, err := adapter.BuildSegmentRequest(context.Background(), base)
			if err != nil {
				t.Fatalf("BuildSegmentRequest: %v", err)
			}
			if got.SeekByTime != tc.seekByTime {
				t.Fatalf("got SeekByTime=%v, want %v", got.SeekByTime, tc.seekByTime)
			}
			other := base
			other.SeekByTime = !tc.seekByTime
			gotOther, err := adapter.BuildSegmentRequest(context.Background(), other)
			if err != nil {
				t.Fatalf("BuildSegmentRequest(other): %v", err)
			}
			if got.CacheKey(4) != gotOther.CacheKey(4) {
				t.Fatalf("CacheKey changed with SeekByTime: %+v vs %+v", got.CacheKey(4), gotOther.CacheKey(4))
			}
		})
	}
}

func TestAdapterSeekByTimeClampsSingleSegmentThenNumberedResumesBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var dispatched []corecompute.SegmentRequest
	runner := &recordingBatchRunner{
		batchSize: 4,
		onRun: func(req corecompute.SegmentRequest) {
			dispatched = append(dispatched, req)
		},
	}
	sched, err := corecompute.NewScheduler(runner, cache, corecompute.SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	adapter := NewAdapter(AdapterConfig{Scheduler: sched})
	makeReq := func(seg int, seekByTime bool, intentRev int64) mediaplane.TranscodeRequest {
		return mediaplane.TranscodeRequest{
			SeekByTime:    seekByTime,
			Mode:          mediaplane.TranscodeModeWindowCMAF,
			Track:         "video",
			Asset:         mediaplane.AssetMeta{AssetID: 72, MediaRevision: 1, DurationMS: 120_000},
			Claims:        ticket.Claims{PlaybackID: 9901, IntentRevision: intentRev},
			ProfileHash:   "1080p",
			AudioTrackIdx: -1,
			SegmentIndex:  seg,
			GridMS:        4000,
		}
	}

	// 1. Prime the lane with an initial versioned jump so the next jump is a repeated seek on the same lane.
	if _, err := adapter.EnsureSegment(ctx, makeReq(20, true, 1)); err != nil {
		t.Fatalf("EnsureSegment(prime seg=20, SeekByTime=true): %v", err)
	}
	// 2. Repeated time-addressed jump to seg 0 clamps to 1 segment.
	if _, err := adapter.EnsureSegment(ctx, makeReq(0, true, 2)); err != nil {
		t.Fatalf("EnsureSegment(seg=0, SeekByTime=true): %v", err)
	}
	if len(dispatched) != 2 || dispatched[1].SegmentIndex != 0 || dispatched[1].MaxBatchSegments != 1 || !dispatched[1].SeekByTime {
		t.Fatalf("repeated seek dispatch = %+v, want seg=0 MaxBatchSegments=1 SeekByTime=true", dispatched)
	}

	// 3. First numbered miss (seg 1) resumes full 4-segment batching through Adapter.StreamSegmentFrames.
	if _, err := adapter.StreamSegmentFrames(ctx, makeReq(1, false, 2), func(mediaframe.Header, []byte) error { return nil }); err != nil {
		t.Fatalf("StreamSegmentFrames(seg=1, SeekByTime=false): %v", err)
	}
	if len(dispatched) != 3 || dispatched[2].SegmentIndex != 1 || dispatched[2].MaxBatchSegments != 0 || dispatched[2].SeekByTime {
		t.Fatalf("numbered dispatch = %+v, want seg=1 MaxBatchSegments=0 SeekByTime=false", dispatched)
	}
}
