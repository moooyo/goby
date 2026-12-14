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
