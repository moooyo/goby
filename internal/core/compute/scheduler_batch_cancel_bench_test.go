package compute

import (
	"context"
	"testing"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type cancelLookupBenchRunner struct{}

func (cancelLookupBenchRunner) RunStreamFrames(
	_ context.Context,
	_ SegmentRequest,
	_ func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	return nil
}

// BenchmarkSchedulerCancelLookup4096Sessions measures per-operation cancellation
// lookup cost when maxSessionBatchTrackers (4096) sessions have tracked batches.
// It uses only symbols present on the baseline so it compiles directly before
// and after batchLanes indexing.
func BenchmarkSchedulerCancelLookup4096Sessions(b *testing.B) {
	const numSessions = maxSessionBatchTrackers

	newPopulated := func(b *testing.B) (*Scheduler, []SegmentRequest, []streamIdentity) {
		b.Helper()
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			b.Fatalf("NewRingStore: %v", err)
		}
		sched, err := NewScheduler(cancelLookupBenchRunner{}, cache, SchedulerConfig{
			MaxPoolSlots:  8,
			BatchSegments: 4,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			b.Fatalf("NewScheduler: %v", err)
		}

		reqs := make([]SegmentRequest, numSessions)
		keys := make([]streamIdentity, numSessions)
		sched.mu.Lock()
		for i := 0; i < numSessions; i++ {
			id := int64(i + 1)
			req := SegmentRequest{
				SessionID:       id,
				AssetID:         id,
				MediaRevision:   1,
				ProfileHash:     "1080p-h264",
				Track:           "video",
				SegmentIndex:    2,
				GridDurationMS:  defaultGridDurationMS,
				TotalDurationMS: 600000,
				Mode:            ModeWindowCMAF,
			}
			sKey := streamIdentityFor(req)
			sched.recordBatchWindowLocked(id, sKey, 0, 4, 0)
			reqs[i] = req
			keys[i] = sKey
		}
		sched.mu.Unlock()
		return sched, reqs, keys
	}

	b.Run("ObserveCachedInWindow", func(b *testing.B) {
		sched, reqs, _ := newPopulated(b)
		defer func() { _ = sched.Close() }()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sched.ObserveCachedSegment(reqs[i%numSessions])
		}
		b.StopTimer()
	})

	b.Run("CancelObsoleteAndReinsert", func(b *testing.B) {
		sched, _, keys := newPopulated(b)
		defer func() { _ = sched.Close() }()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx := i % numSessions
			id := int64(idx + 1)
			sKey := keys[idx]
			sched.mu.Lock()
			sched.cancelObsoleteSessionPrefetchesLocked(id, "video", sKey, 100, 0)
			sched.recordBatchWindowLocked(id, sKey, 0, 4, 0)
			sched.mu.Unlock()
		}
		b.StopTimer()
	})

	b.Run("CancelLaneAndReinsert", func(b *testing.B) {
		sched, _, keys := newPopulated(b)
		defer func() { _ = sched.Close() }()

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			idx := i % numSessions
			id := int64(idx + 1)
			sKey := keys[idx]
			sched.mu.Lock()
			sched.cancelSessionPrefetchesForLaneLocked(id, "video")
			sched.recordBatchWindowLocked(id, sKey, 0, 4, 0)
			sched.mu.Unlock()
		}
		b.StopTimer()
	})

	b.Run("DetachLaneUnindexedSession", func(b *testing.B) {
		sched, _, _ := newPopulated(b)
		defer func() { _ = sched.Close() }()

		const targetSessionID = int64(numSessions + 1)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sched.DetachSessionLane(targetSessionID, "video", 0)
		}
		b.StopTimer()
	})
}
