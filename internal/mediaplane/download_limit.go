package mediaplane

import (
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

const parallelLimitHeader = "X-Goby-Parallel-Limit"

// ParallelLimit is shared by negotiation and delivery. A player preference is
// never an authorization to open more concurrent reads than the current policy.
func (s *Service) ParallelLimit() int {
	if s == nil {
		return 1
	}
	return s.buffering.Limit()
}

type downloadKey struct {
	user, playback int64
}

type downloadLane struct {
	active  int
	waiting int
	changed chan struct{}
}

// Only a small amount of state lives for the duration of overlapping reads.
// Audio, initialization and subtitles must not queue behind a paused video.
type downloadLimiter struct {
	mu    sync.Mutex
	lanes map[downloadKey]*downloadLane
}

func (s *Service) admitDownload(w http.ResponseWriter, r *http.Request, claims ticket.Claims) (func(), error) {
	w.Header().Set(parallelLimitHeader, strconv.Itoa(s.ParallelLimit()))
	if r.Method == http.MethodHead {
		return func() {}, nil
	}
	key := downloadKey{claims.UserID, claims.PlaybackSession()}
	if err := s.downloads.acquire(r.Context(), key, s.ParallelLimit); err != nil {
		return nil, err
	}
	w.Header().Set(parallelLimitHeader, strconv.Itoa(s.ParallelLimit()))
	return func() { s.downloads.release(key) }, nil
}

func (d *downloadLimiter) acquire(ctx context.Context, key downloadKey, limit func() int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lanes == nil {
		d.lanes = make(map[downloadKey]*downloadLane)
	}
	lane := d.lanes[key]
	if lane == nil {
		lane = &downloadLane{}
		d.lanes[key] = lane
	}
	for {
		if err := ctx.Err(); err != nil {
			if lane.active == 0 && lane.waiting == 0 {
				delete(d.lanes, key)
			}
			return err
		}
		if lane.active < limit() {
			lane.active++
			return nil
		}
		// Allow a full browser window to drain after a runtime downgrade.
		if lane.waiting >= 4 {
			return ErrPoolExhausted
		}
		if lane.changed == nil {
			lane.changed = make(chan struct{})
		}
		changed := lane.changed
		lane.waiting++
		d.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		d.mu.Lock()
		lane.waiting--
	}
}

func (d *downloadLimiter) release(key downloadKey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	lane := d.lanes[key]
	lane.active--
	if lane.changed != nil {
		close(lane.changed)
		lane.changed = nil
	}
	if lane.active == 0 && lane.waiting == 0 {
		delete(d.lanes, key)
	}
}
