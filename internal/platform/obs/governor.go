package obs

import (
	"net/http"
	"runtime"
	"runtime/metrics"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/platform/pg"
)

// Governor keeps background admission separate from foreground work.
// Expensive pressure samples are taken only by competing background claimants,
// never on the per-block data path. Existing work drains under its own lease.
type Governor struct {
	pools         *pg.Pools
	mediaRequests atomic.Int64
	nextSample    atomic.Int64
	constrained   atomic.Bool
	previous      func(int) int
}

func NewGovernor(pools *pg.Pools, previous func(int) int) *Governor {
	return &Governor{pools: pools, previous: previous}
}

func (g *Governor) Media(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mediaRequests.Add(1)
		defer g.mediaRequests.Add(-1)
		next.ServeHTTP(w, r)
	})
}

func (g *Governor) Limit(maxJobs int) int {
	if g.previous != nil {
		maxJobs = min(maxJobs, g.previous(maxJobs))
	}
	if maxJobs <= 1 {
		return 1
	}
	cores := runtime.GOMAXPROCS(0)
	active := g.mediaRequests.Load()
	if active >= int64(cores)*16 {
		return 1
	}
	now := time.Now().UnixNano()
	if next := g.nextSample.Load(); next <= now && g.nextSample.CompareAndSwap(next, now+int64(250*time.Millisecond)) {
		g.constrained.Store(g.saturated())
	}
	if g.constrained.Load() {
		return 1
	}
	if active > 0 {
		return max(1, min(maxJobs, cores/2))
	}
	return maxJobs
}

func (g *Governor) saturated() bool {
	if g.pools != nil && g.pools.Foreground != nil {
		stats := g.pools.Foreground.Stat()
		if stats.MaxConns() > 0 && int64(stats.AcquiredConns())*4 >= int64(stats.MaxConns())*3 {
			return true
		}
	}
	samples := [...]metrics.Sample{{Name: "/gc/gomemlimit:bytes"}, {Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(samples[:])
	limit, total, released := samples[0].Value.Uint64(), samples[1].Value.Uint64(), samples[2].Value.Uint64()
	return total > released && total-released >= limit-limit/8
}
