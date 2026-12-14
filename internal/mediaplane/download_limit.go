package mediaplane

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

const (
	parallelLimitHeader        = "X-Goby-Parallel-Limit"
	DefaultMaxDownloadsPerUser = 4
)

// ParallelLimit returns the configured per-playback concurrent video download cap.
func (s *Service) ParallelLimit() int {
	if s == nil || s.maxDownloads <= 0 {
		return DefaultMaxDownloadsPerUser
	}
	return s.maxDownloads
}

type downloadKey struct {
	user, playback int64
}

type downloadLane struct {
	active  int
	waiting int
	changed chan struct{}
}

// downloadLimiter enforces per-user/playback concurrent media downloads in memory.
type downloadLimiter struct{ shards [32]downloadShard }

type downloadShard struct {
	mu    sync.Mutex
	lanes map[downloadKey]downloadLane
}

func (d *downloadLimiter) shard(key downloadKey) *downloadShard {
	h := uint64(key.user)*0x9e3779b97f4a7c15 ^ uint64(key.playback)*0xbf58476d1ce4e5b9
	return &d.shards[h>>59]
}

// AdmitMediaHTTP enforces both concurrent-download admission and optional
// per-user token-bucket bandwidth throttling across Native /media/v1/* and Emby
// media streaming/download handlers.
func (s *Service) AdmitMediaHTTP(w http.ResponseWriter, r *http.Request, userID, playbackID int64) (http.ResponseWriter, func(), error) {
	if r.Method == http.MethodHead {
		w.Header().Set(parallelLimitHeader, strconv.Itoa(s.ParallelLimit()))
		return w, func() {}, nil
	}
	key := downloadKey{user: userID, playback: playbackID}
	err := s.downloads.acquire(r.Context(), key, s.ParallelLimit)
	w.Header().Set(parallelLimitHeader, strconv.Itoa(s.ParallelLimit()))
	if err != nil {
		return nil, nil, err
	}
	release := func() { s.downloads.release(key) }
	if s.maxBandwidthBps > 0 {
		bucket := s.bandwidth.bucketFor(userID, s.maxBandwidthBps)
		return &throttledResponseWriter{
			ResponseWriter: w,
			ctx:            r.Context(),
			bucket:         bucket,
		}, release, nil
	}
	return w, release, nil
}

func (s *Service) admitDownload(w http.ResponseWriter, r *http.Request, claims ticket.Claims) (http.ResponseWriter, func(), error) {
	return s.AdmitMediaHTTP(w, r, claims.UserID, claims.PlaybackSession())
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

// bandwidthLimiter holds per-user token buckets when GOBY_MAX_BANDWIDTH_MBPS_PER_USER > 0.
type bandwidthLimiter struct {
	mu      sync.Mutex
	buckets map[int64]*userTokenBucket
}

type userTokenBucket struct {
	mu     sync.Mutex
	rate   float64 // bytes/sec
	burst  float64 // max tokens (1s burst)
	tokens float64
	last   time.Time
}

func (b *bandwidthLimiter) bucketFor(userID int64, rateBps int64) *userTokenBucket {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buckets == nil {
		b.buckets = make(map[int64]*userTokenBucket)
	}
	tb, ok := b.buckets[userID]
	if !ok {
		rate := float64(rateBps)
		burst := max(rate, float64(256<<10))
		tb = &userTokenBucket{
			rate:   rate,
			burst:  burst,
			tokens: burst,
			last:   time.Now(),
		}
		b.buckets[userID] = tb
	}
	return tb
}

func (tb *userTokenBucket) wait(ctx context.Context, n int) error {
	if n <= 0 || tb == nil || tb.rate <= 0 {
		return nil
	}
	rem := float64(n)
	for rem > 0 {
		tb.mu.Lock()
		now := time.Now()
		if elapsed := now.Sub(tb.last).Seconds(); elapsed > 0 {
			tb.tokens = min(tb.burst, tb.tokens+elapsed*tb.rate)
			tb.last = now
		}
		take := min(rem, tb.burst)
		if tb.tokens >= take {
			tb.tokens -= take
			rem -= take
			tb.mu.Unlock()
			continue
		}
		need := take - tb.tokens
		tb.tokens = 0
		rem -= take
		waitDur := time.Duration(need / tb.rate * float64(time.Second))
		tb.mu.Unlock()

		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

type throttledResponseWriter struct {
	http.ResponseWriter
	ctx    context.Context
	bucket *userTokenBucket
}

func (t *throttledResponseWriter) Write(p []byte) (int, error) {
	const maxChunk = 64 << 10
	written := 0
	for len(p) > 0 {
		chunk := p
		if len(chunk) > maxChunk {
			chunk = p[:maxChunk]
		}
		if err := t.bucket.wait(t.ctx, len(chunk)); err != nil {
			return written, err
		}
		n, err := t.ResponseWriter.Write(chunk)
		written += n
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func (t *throttledResponseWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (t *throttledResponseWriter) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}
