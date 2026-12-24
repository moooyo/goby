package mediaplane

import (
	"context"
	"io"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

const (
	parallelLimitHeader           = "X-Goby-Parallel-Limit"
	DefaultMaxDownloadsPerUser    = 4
	defaultMaxBandwidthBuckets    = 16384
	defaultBandwidthBucketIdleTTL = 10 * time.Minute
	defaultBandwidthSweepInterval = 1 * time.Minute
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

// downloadLimiter enforces per-(user, playback) and outer per-user concurrent
// media downloads in memory. Sharding strictly by user keeps both maps under
// the same shard mutex with zero lock-ordering overhead.
type downloadLimiter struct{ shards [32]downloadShard }

type downloadShard struct {
	mu    sync.Mutex
	lanes map[downloadKey]downloadLane
	users map[int64]downloadLane
}

func (d *downloadLimiter) shard(user int64) *downloadShard {
	h := uint64(user) * 0x9e3779b97f4a7c15
	return &d.shards[h>>59]
}

// AdmitMediaHTTP enforces both concurrent-download admission and optional
// per-user token-bucket bandwidth throttling across all media streaming and
// download handlers.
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
	sh := d.shard(key.user)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.lanes == nil {
		sh.lanes = make(map[downloadKey]downloadLane)
	}
	if key.user > 0 && sh.users == nil {
		sh.users = make(map[int64]downloadLane)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		capSession := limit()
		capUser := max(capSession, capSession*2)
		lane := sh.lanes[key]
		var uLane downloadLane
		if key.user > 0 {
			uLane = sh.users[key.user]
		}
		sessionOK := lane.active < capSession
		userOK := key.user <= 0 || uLane.active < capUser
		if sessionOK && userOK {
			lane.active++
			sh.lanes[key] = lane
			if key.user > 0 {
				uLane.active++
				sh.users[key.user] = uLane
			}
			return nil
		}
		if !sessionOK && lane.waiting >= 4 {
			return ErrPoolExhausted
		}
		if !userOK && uLane.waiting >= 4 {
			return ErrPoolExhausted
		}
		var (
			waitCh        chan struct{}
			waitedSession bool
			waitedUser    bool
		)
		if !sessionOK {
			if lane.changed == nil {
				lane.changed = make(chan struct{})
			}
			lane.waiting++
			sh.lanes[key] = lane
			waitCh = lane.changed
			waitedSession = true
		} else {
			if uLane.changed == nil {
				uLane.changed = make(chan struct{})
			}
			uLane.waiting++
			sh.users[key.user] = uLane
			waitCh = uLane.changed
			waitedUser = true
		}
		sh.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-waitCh:
		}
		sh.mu.Lock()
		if waitedSession {
			lane = sh.lanes[key]
			lane.waiting--
			sh.store(key, lane)
		}
		if waitedUser {
			uLane = sh.users[key.user]
			uLane.waiting--
			sh.storeUser(key.user, uLane)
		}
	}
}

func (sh *downloadShard) store(key downloadKey, lane downloadLane) {
	if lane.active == 0 && lane.waiting == 0 {
		delete(sh.lanes, key)
	} else {
		sh.lanes[key] = lane
	}
}

func (sh *downloadShard) storeUser(user int64, lane downloadLane) {
	if lane.active == 0 && lane.waiting == 0 {
		delete(sh.users, user)
	} else {
		sh.users[user] = lane
	}
}

func (d *downloadLimiter) release(key downloadKey) {
	sh := d.shard(key.user)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	lane := sh.lanes[key]
	lane.active--
	if lane.changed != nil {
		close(lane.changed)
		lane.changed = nil
	}
	sh.store(key, lane)
	if key.user > 0 {
		uLane := sh.users[key.user]
		uLane.active--
		if uLane.changed != nil {
			close(uLane.changed)
			uLane.changed = nil
		}
		sh.storeUser(key.user, uLane)
	}
}

// bandwidthLimiter holds bounded per-user token buckets when
// GOBY_MAX_BANDWIDTH_MBPS_PER_USER > 0, lazily evicting idle users and
// capping total buckets to prevent unbounded memory growth under 100k+ users.
type bandwidthLimiter struct {
	mu         sync.Mutex
	buckets    map[int64]*userTokenBucket
	lastSweep  time.Time
	maxBuckets int
	idleTTL    time.Duration
	sweepEvery time.Duration
	now        func() time.Time
}

type userTokenBucket struct {
	mu       sync.Mutex
	rate     float64 // bytes/sec
	burst    float64 // max tokens (1s burst)
	tokens   float64
	last     time.Time
	lastUsed atomic.Int64 // UnixNano updated on bucketFor and wait
	now      func() time.Time
}

func (b *bandwidthLimiter) currentTime() time.Time {
	if b != nil && b.now != nil {
		return b.now()
	}
	return time.Now()
}

func (b *bandwidthLimiter) capLimit() int {
	if b != nil && b.maxBuckets > 0 {
		return b.maxBuckets
	}
	return defaultMaxBandwidthBuckets
}

func (b *bandwidthLimiter) ttl() time.Duration {
	if b != nil && b.idleTTL > 0 {
		return b.idleTTL
	}
	return defaultBandwidthBucketIdleTTL
}

func (b *bandwidthLimiter) sweepInterval() time.Duration {
	if b != nil && b.sweepEvery > 0 {
		return b.sweepEvery
	}
	return defaultBandwidthSweepInterval
}

func (b *bandwidthLimiter) evictIdleLocked(now time.Time) {
	cutoff := now.Add(-b.ttl()).UnixNano()
	for uid, tb := range b.buckets {
		if tb.lastUsed.Load() <= cutoff {
			delete(b.buckets, uid)
		}
	}
	b.lastSweep = now
}

func (b *bandwidthLimiter) evictOldestLocked(targetCap int) {
	if len(b.buckets) <= targetCap {
		return
	}
	type entry struct {
		uid      int64
		lastUsed int64
	}
	all := make([]entry, 0, len(b.buckets))
	for uid, tb := range b.buckets {
		all = append(all, entry{uid: uid, lastUsed: tb.lastUsed.Load()})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].lastUsed != all[j].lastUsed {
			return all[i].lastUsed < all[j].lastUsed
		}
		return all[i].uid < all[j].uid
	})
	evictCount := len(all) - targetCap
	for i := range evictCount {
		delete(b.buckets, all[i].uid)
	}
}

func (b *bandwidthLimiter) bucketFor(userID int64, rateBps int64) *userTokenBucket {
	now := b.currentTime()
	nowNano := now.UnixNano()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buckets == nil {
		b.buckets = make(map[int64]*userTokenBucket)
		b.lastSweep = now
	}
	if tb, ok := b.buckets[userID]; ok {
		tb.lastUsed.Store(nowNano)
		if now.Sub(b.lastSweep) >= b.sweepInterval() {
			b.evictIdleLocked(now)
		}
		return tb
	}

	maxCap := b.capLimit()
	if len(b.buckets) >= maxCap || now.Sub(b.lastSweep) >= b.sweepInterval() {
		b.evictIdleLocked(now)
	}
	if len(b.buckets) >= maxCap {
		// Trim a small batch (1/16th, at least 1) so sustained 100k-user churn stays amortized O(1).
		trimTo := max(0, maxCap-max(1, maxCap/16))
		b.evictOldestLocked(trimTo)
	}

	rate := float64(rateBps)
	burst := max(rate, float64(256<<10))
	tb := &userTokenBucket{
		rate:   rate,
		burst:  burst,
		tokens: burst,
		last:   now,
		now:    b.now,
	}
	tb.lastUsed.Store(nowNano)
	b.buckets[userID] = tb
	return tb
}

func (tb *userTokenBucket) wait(ctx context.Context, n int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n <= 0 || tb == nil || tb.rate <= 0 {
		return nil
	}
	rem := float64(n)
	for rem > 0 {
		tb.mu.Lock()
		now := time.Now()
		if tb.now != nil {
			now = tb.now()
		}
		tb.lastUsed.Store(now.UnixNano())
		if elapsed := now.Sub(tb.last).Seconds(); elapsed > 0 {
			tb.tokens = min(tb.burst, tb.tokens+elapsed*tb.rate)
			tb.last = now
		}
		take := min(rem, tb.burst)
		tb.tokens -= take
		rem -= take
		var waitDur time.Duration
		if tb.tokens < 0 {
			waitDur = time.Duration((-tb.tokens) / tb.rate * float64(time.Second))
		}
		tb.mu.Unlock()

		if waitDur > 0 {
			timer := time.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				timer.Stop()
				tb.refund(int(take))
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	return nil
}

func (tb *userTokenBucket) refund(n int) {
	if n <= 0 || tb == nil || tb.rate <= 0 {
		return
	}
	tb.mu.Lock()
	tb.tokens = min(tb.burst, tb.tokens+float64(n))
	tb.mu.Unlock()
}

type throttledWriterOnly struct {
	io.Writer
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

// ReadFrom preserves kernel sendfile(2) for throttled Direct Play and Arena
// deliveries by unwrapping any caller *io.LimitedReader and pacing transfers
// through the underlying ResponseWriter's io.ReaderFrom in bounded chunks.
func (t *throttledResponseWriter) ReadFrom(src io.Reader) (int64, error) {
	rf, ok := t.ResponseWriter.(io.ReaderFrom)
	if !ok {
		return io.Copy(throttledWriterOnly{t}, src)
	}
	const maxChunk int64 = 256 << 10

	var (
		unwrapped [4]*io.LimitedReader
		numLR     int
		baseSrc   = src
		remaining = int64(-1)
	)
	for numLR < len(unwrapped) {
		lr, isLR := baseSrc.(*io.LimitedReader)
		if !isLR {
			break
		}
		unwrapped[numLR] = lr
		numLR++
		if remaining < 0 || lr.N < remaining {
			remaining = lr.N
		}
		baseSrc = lr.R
	}

	var total int64
	defer func() {
		if total > 0 {
			for i := 0; i < numLR; i++ {
				unwrapped[i].N -= total
				if unwrapped[i].N < 0 {
					unwrapped[i].N = 0
				}
			}
		}
	}()

	for {
		if err := t.ctx.Err(); err != nil {
			return total, err
		}
		chunk := maxChunk
		if remaining >= 0 {
			if remaining == 0 {
				return total, nil
			}
			if chunk > remaining {
				chunk = remaining
			}
			if err := t.bucket.wait(t.ctx, int(chunk)); err != nil {
				return total, err
			}
		}

		lr := io.LimitedReader{R: baseSrc, N: chunk}
		n, err := rf.ReadFrom(&lr)
		total += n
		if remaining >= 0 {
			remaining -= n
			if n < chunk {
				t.bucket.refund(int(chunk - n))
			}
		} else if n > 0 {
			if werr := t.bucket.wait(t.ctx, int(n)); werr != nil {
				if err != nil {
					return total, err
				}
				return total, werr
			}
		}
		if err != nil {
			return total, err
		}
		if n == 0 || lr.N > 0 {
			return total, nil
		}
	}
}

func (t *throttledResponseWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (t *throttledResponseWriter) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}
