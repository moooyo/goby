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
type downloadLimiter struct{ shards [32]downloadShard }

type downloadShard struct {
	mu    sync.Mutex
	lanes map[downloadKey]downloadLane
}

func (d *downloadLimiter) shard(key downloadKey) *downloadShard {
	h := uint64(key.user)*0x9e3779b97f4a7c15 ^ uint64(key.playback)*0xbf58476d1ce4e5b9
	return &d.shards[h>>59]
}

func (s *Service) admitDownload(w http.ResponseWriter, r *http.Request, claims ticket.Claims) (func(), error) {
	if r.Method == http.MethodHead {
		w.Header().Set(parallelLimitHeader, strconv.Itoa(s.ParallelLimit()))
		return func() {}, nil
	}
	key := downloadKey{claims.UserID, claims.PlaybackSession()}
	err := s.downloads.acquire(r.Context(), key, s.ParallelLimit)
	w.Header().Set(parallelLimitHeader, strconv.Itoa(s.ParallelLimit()))
	if err != nil {
		return nil, err
	}
	return func() { s.downloads.release(key) }, nil
}

func (d *downloadLimiter) acquire(ctx context.Context, key downloadKey, limit func() int) error {
	sh := d.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.lanes == nil {
		sh.lanes = make(map[downloadKey]downloadLane)
	}
	lane := sh.lanes[key]
	for {
		if err := ctx.Err(); err != nil {
			sh.store(key, lane)
			return err
		}
		if lane.active < limit() {
			lane.active++
			sh.lanes[key] = lane
			return nil
		}
		if lane.waiting >= 4 {
			return ErrPoolExhausted
		}
		if lane.changed == nil {
			lane.changed = make(chan struct{})
		}
		lane.waiting++
		sh.lanes[key] = lane
		sh.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-lane.changed:
		}
		sh.mu.Lock()
		lane = sh.lanes[key]
		lane.waiting--
	}
}

func (sh *downloadShard) store(key downloadKey, lane downloadLane) {
	if lane.active == 0 && lane.waiting == 0 {
		delete(sh.lanes, key)
	} else {
		sh.lanes[key] = lane
	}
}

func (d *downloadLimiter) release(key downloadKey) {
	sh := d.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	lane := sh.lanes[key]
	lane.active--
	if lane.changed != nil {
		close(lane.changed)
		lane.changed = nil
	}
	sh.store(key, lane)
}
