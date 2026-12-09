package playstate

import "time"

const (
	// TimeUpdateMaxBatchSize caps the number of concurrent TimeUpdate heartbeats
	// executed in one bulk UNNEST PostgreSQL statement.
	TimeUpdateMaxBatchSize = 64
	// TimeUpdateEarlyFlushCount wakes the lingering batcher early once enough
	// concurrent requests have accumulated.
	TimeUpdateEarlyFlushCount = 24
	// TimeUpdateCoalescedLinger is the group-commit linger window for predicted
	// coalesced TimeUpdate heartbeats when the batcher is busy.
	TimeUpdateCoalescedLinger = 4 * time.Millisecond
	// TimeUpdateFlushedLinger is the group-commit linger window for predicted
	// fsync-bound user_item_data flushes when the batcher is busy.
	TimeUpdateFlushedLinger = 5 * time.Millisecond
	// TimeUpdateBusyWindow detects concurrent scrubbing bursts vs idle callers.
	TimeUpdateBusyWindow = 40 * time.Millisecond
	// TimeUpdateExpiryFloorGuard is the remaining-TTL threshold above which a
	// TimeUpdate skips updating play_sessions.expires_at.
	TimeUpdateExpiryFloorGuard = 25 * time.Minute
)

// TimeUpdateKey describes the conflict-detection and routing keys of one queued
// TimeUpdate request.
type TimeUpdateKey struct {
	PlaySessionID string
	UserID        string
	ItemID        string
	OmitExpiry    bool
	Cancelled     bool
}

// PartitionResult holds the conflict-free batch selected for immediate
// execution, the remaining deferred requests preserving FIFO order, any
// cancelled requests dropped before execution, and whether every item in Batch
// allows omitting the expires_at update.
type PartitionResult[T any] struct {
	Batch         []T
	Remaining     []T
	Cancelled     []T
	AllOmitExpiry bool
}

// PartitionTimeUpdateBatch selects up to maxBatchSize live, non-conflicting
// requests (distinct PlaySessionID and distinct (UserID, ItemID)) from pending.
// Conflicting or overflow requests remain in Remaining in original order so
// per-session playback_revision ordering and user_item_data locking stay exact.
func PartitionTimeUpdateBatch[T any](pending []T, maxBatchSize int, keyFn func(T) TimeUpdateKey) PartitionResult[T] {
	if len(pending) == 0 {
		return PartitionResult[T]{}
	}
	if maxBatchSize <= 0 {
		maxBatchSize = TimeUpdateMaxBatchSize
	}

	limit := min(len(pending), maxBatchSize)
	batch := make([]T, 0, limit)
	var remaining []T
	var cancelled []T

	type userItemKey struct{ userID, itemID string }
	var seenPlay map[string]struct{}
	var seenUserItem map[userItemKey]struct{}
	if len(pending) > 1 {
		seenPlay = make(map[string]struct{}, limit)
		seenUserItem = make(map[userItemKey]struct{}, limit)
	}

	allOmitExpiry := true
	for _, req := range pending {
		key := keyFn(req)
		if key.Cancelled {
			cancelled = append(cancelled, req)
			continue
		}
		if len(batch) >= maxBatchSize {
			remaining = append(remaining, req)
			continue
		}
		if seenPlay != nil {
			ui := userItemKey{userID: key.UserID, itemID: key.ItemID}
			if _, dupPlay := seenPlay[key.PlaySessionID]; dupPlay {
				remaining = append(remaining, req)
				continue
			}
			if _, dupUI := seenUserItem[ui]; dupUI {
				remaining = append(remaining, req)
				continue
			}
			seenPlay[key.PlaySessionID] = struct{}{}
			seenUserItem[ui] = struct{}{}
		}
		if !key.OmitExpiry {
			allOmitExpiry = false
		}
		batch = append(batch, req)
	}

	return PartitionResult[T]{
		Batch:         batch,
		Remaining:     remaining,
		Cancelled:     cancelled,
		AllOmitExpiry: allOmitExpiry,
	}
}
