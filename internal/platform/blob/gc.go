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
	GraceRetained  int
	Deleted        int
	ReclaimedBytes int64
}

// MarkAndSweep walks store and deletes only blobs that are absent from liveKeys
// AND strictly older than now.Add(-gracePeriod). Live blobs and blobs within the
// grace window are never modified or deleted.
//
// When gracePeriod <= 0, DefaultGCGracePeriod (7 days) is enforced.
// When now is zero, time.Now().UTC() is used.
func MarkAndSweep(ctx context.Context, store Store, liveKeys map[string]struct{}, now time.Time, gracePeriod time.Duration) (GCResult, error) {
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

	cutoff := now.Add(-gracePeriod)
	var res GCResult

	err := store.Walk(ctx, func(info BlobInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		res.Scanned++

		if _, live := liveKeys[info.Key]; live {
			res.LiveRetained++
			return nil
		}
		if !info.ModTime.Before(cutoff) {
			res.GraceRetained++
			return nil
		}

		if err := store.Delete(ctx, info.Key); err != nil {
			if errors.Is(err, ErrNotFound) {
				// Already reclaimed concurrently; continue sweep.
				return nil
			}
			return err
		}
		res.Deleted++
		res.ReclaimedBytes += info.Size
		return nil
	})
	return res, err
}
