package blob

import (
	"context"
	"errors"
	"time"
)

// DefaultGCGracePeriod is the RFC v1.2 7-day grace window protecting freshly
// written in-flight blobs and uncommitted transactions from reclamation.
const DefaultGCGracePeriod = 7 * 24 * time.Hour

// GCResult summarizes one Mark-and-Sweep garbage collection pass.
type GCResult struct {
	Scanned        int
	LiveRetained   int
	PinnedRetained int
	GraceRetained  int
	Deleted        int
	ReclaimedBytes int64
}

// minGracePeriodProvider is an internal interface implemented by stores (such as
// S3Store) whose deduplication refresh window requires a minimum GC grace period.
type minGracePeriodProvider interface {
	minGCGracePeriod() time.Duration
}

// MarkAndSweep walks store and deletes only blobs that are absent from liveKeys
// AND strictly older than now.Add(-gracePeriod). Live blobs and blobs within the
// grace window are never modified or deleted.
//
// When store implements ConditionalDeleter, MarkAndSweep uses DeleteIfOlderThan
// to re-verify the blob's current ModTime before unlinking so a blob concurrently
// re-uploaded between Walk and Delete is never lost.
//
// When gracePeriod <= 0, DefaultGCGracePeriod (7 days) is enforced.
// When now is zero, time.Now().UTC() is used.
func MarkAndSweep(ctx context.Context, store Store, liveKeys map[string]struct{}, now time.Time, gracePeriod time.Duration) (GCResult, error) {
	return sweep(ctx, store, func(key string) (bool, error) { _, live := liveKeys[key]; return live, nil }, now, gracePeriod)
}

func sweep(ctx context.Context, store Store, contains func(string) (bool, error), now time.Time, gracePeriod time.Duration) (GCResult, error) {
	if store == nil {
		return GCResult{}, errors.New("blob: nil store")
	}
	if err := ctx.Err(); err != nil {
		return GCResult{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if gracePeriod <= 0 {
		gracePeriod = DefaultGCGracePeriod
	}
	if provider, ok := store.(minGracePeriodProvider); ok {
		if minGrace := provider.minGCGracePeriod(); minGrace > gracePeriod {
			gracePeriod = minGrace
		}
	}

	cutoff := now.Add(-gracePeriod)
	pinner, hasPinner := store.(GCPinner)
	var pinnedKeys map[string]struct{}
	if hasPinner {
		var err error
		pinnedKeys, err = pinner.PinnedKeys(ctx, now)
		if err != nil {
			return GCResult{}, err
		}
	}
	condPinDel, hasCondPinDel := store.(conditionalPinDeleter)
	condDel, hasCondDel := store.(ConditionalDeleter)
	var res GCResult

	err := store.Walk(ctx, func(info BlobInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		res.Scanned++

		live, err := contains(info.Key)
		if err != nil {
			return err
		}
		if live {
			res.LiveRetained++
			return nil
		}
		if _, pinned := pinnedKeys[info.Key]; pinned {
			res.PinnedRetained++
			return nil
		}
		if !info.ModTime.Before(cutoff) {
			res.GraceRetained++
			return nil
		}

		if hasCondPinDel {
			deleted, pinned, err := condPinDel.deleteIfOlderThanAndUnpinned(ctx, info.Key, cutoff, now)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					return nil
				}
				return err
			}
			if pinned {
				res.PinnedRetained++
				return nil
			}
			if !deleted {
				res.GraceRetained++
				return nil
			}
		} else {
			if hasPinner {
				latestPinned, err := pinner.PinnedKeys(ctx, now)
				if err != nil {
					return err
				}
				if _, pinned := latestPinned[info.Key]; pinned {
					res.PinnedRetained++
					return nil
				}
			}
			if hasCondDel {
				deleted, err := condDel.DeleteIfOlderThan(ctx, info.Key, cutoff)
				if err != nil {
					if errors.Is(err, ErrNotFound) {
						// Already reclaimed concurrently; continue sweep.
						return nil
					}
					return err
				}
				if !deleted {
					// Concurrently refreshed by Put between Walk and Delete; retain safely.
					res.GraceRetained++
					return nil
				}
			} else {
				if err := store.Delete(ctx, info.Key); err != nil {
					if errors.Is(err, ErrNotFound) {
						// Already reclaimed concurrently; continue sweep.
						return nil
					}
					return err
				}
			}
		}
		res.Deleted++
		res.ReclaimedBytes += info.Size
		return nil
	})
	return res, err
}
