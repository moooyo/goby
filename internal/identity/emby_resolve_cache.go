package identity

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	embyResolveCacheLimit = 4096

	runtimeAuthEpochExprSQL = `(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq)`
	readAuthEpochOnlySQL    = `SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq`
)

type embyResolveKey struct {
	tokenDigest [32]byte
	localPeer   bool
}

type embyResolveEntry struct {
	authEpoch          int64
	principal          Principal
	policy             ManagedPolicy
	hasAccessSchedules bool
	expiresAt          time.Time
	lastSeenNano       atomic.Int64
}

type embyResolveSlot struct {
	key      embyResolveKey
	val      *embyResolveEntry
	occupied bool
}

// embyResolveCache is a bounded Clock (second-chance) cache for ordinary Emby
// login credentials verified against runtime_invalidation_epochs_auth_epoch_seq.
// Steady-state lookups take only an RLock and avoid cache-line writes once
// visited is set. A secondary session index lets TouchClientSessionFromAddress
// advance cached last_seen_at without allocating or scanning the cache.
type embyResolveCache struct {
	mu            sync.RWMutex
	index         map[embyResolveKey]int
	bySession     map[string][]*embyResolveEntry
	slots         []embyResolveSlot
	visited       []uint32
	free          []int
	hand          int
	observedAuth  atomic.Int64
	hits          atomic.Uint64
	misses        atomic.Uint64
	invalidations atomic.Uint64
}

func newEmbyResolveCache() *embyResolveCache {
	return &embyResolveCache{}
}

// observedAuthEpoch returns the highest auth_epoch already observed by a
// completed database query before the caller starts its own query.
func (c *embyResolveCache) observedAuthEpoch() int64 {
	if c == nil {
		return 0
	}
	return c.observedAuth.Load()
}

// observeOrPromote enforces linearizable promotion without an extra round-trip:
// beforeObserved must be read BEFORE the caller sends its SQL query. When
// beforeObserved == authEpoch && cleanSnapshot, auth_epoch had already reached
// authEpoch before this query's MVCC snapshot was acquired, and xmin == xmax
// guarantees every transaction with XID < xmax had already committed or aborted
// before the snapshot.
func (c *embyResolveCache) observeOrPromote(beforeObserved, authEpoch int64, cleanSnapshot bool) bool {
	if c == nil || authEpoch <= 0 {
		return false
	}
	for {
		prev := c.observedAuth.Load()
		if authEpoch <= prev {
			break
		}
		if c.observedAuth.CompareAndSwap(prev, authEpoch) {
			break
		}
	}
	return cleanSnapshot && beforeObserved == authEpoch
}

func (c *embyResolveCache) get(key embyResolveKey) (*embyResolveEntry, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.RLock()
	idx, ok := c.index[key]
	if !ok {
		c.mu.RUnlock()
		c.misses.Add(1)
		return nil, false
	}
	val := c.slots[idx].val
	if atomic.LoadUint32(&c.visited[idx]) == 0 {
		atomic.StoreUint32(&c.visited[idx], 1)
	}
	c.mu.RUnlock()
	c.hits.Add(1)
	return val, true
}

func (c *embyResolveCache) put(key embyResolveKey, entry *embyResolveEntry) {
	if c == nil || entry == nil {
		return
	}
	c.mu.Lock()
	if c.index == nil {
		const initCap = 64
		c.index = make(map[embyResolveKey]int, initCap)
		c.bySession = make(map[string][]*embyResolveEntry, initCap)
		c.slots = make([]embyResolveSlot, 0, initCap)
		c.visited = make([]uint32, 0, initCap)
	}
	if idx, exists := c.index[key]; exists {
		c.removeSessionRefLocked(c.slots[idx].val)
		c.slots[idx].val = entry
		c.visited[idx] = 1
		c.addSessionRefLocked(entry)
		c.mu.Unlock()
		return
	}
	var idx int
	if n := len(c.free); n > 0 {
		idx = c.free[n-1]
		c.free = c.free[:n-1]
		c.slots[idx] = embyResolveSlot{key: key, val: entry, occupied: true}
		c.visited[idx] = 0
	} else if len(c.slots) < embyResolveCacheLimit {
		idx = len(c.slots)
		c.slots = append(c.slots, embyResolveSlot{key: key, val: entry, occupied: true})
		c.visited = append(c.visited, 0)
	} else {
		if c.hand >= len(c.slots) {
			c.hand = 0
		}
		for {
			if c.visited[c.hand] == 0 {
				idx = c.hand
				c.hand++
				if c.hand >= len(c.slots) {
					c.hand = 0
				}
				c.removeSessionRefLocked(c.slots[idx].val)
				delete(c.index, c.slots[idx].key)
				c.slots[idx] = embyResolveSlot{key: key, val: entry, occupied: true}
				c.visited[idx] = 0
				break
			}
			c.visited[c.hand] = 0
			c.hand++
			if c.hand >= len(c.slots) {
				c.hand = 0
			}
		}
	}
	c.index[key] = idx
	c.addSessionRefLocked(entry)
	c.mu.Unlock()
}

func (c *embyResolveCache) delete(key embyResolveKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if idx, ok := c.index[key]; ok {
		c.removeSessionRefLocked(c.slots[idx].val)
		delete(c.index, key)
		c.slots[idx] = embyResolveSlot{}
		c.visited[idx] = 0
		c.free = append(c.free, idx)
		c.invalidations.Add(1)
	}
	c.mu.Unlock()
}

func (c *embyResolveCache) addSessionRefLocked(entry *embyResolveEntry) {
	if entry == nil || entry.principal.SessionID == "" {
		return
	}
	sid := entry.principal.SessionID
	c.bySession[sid] = append(c.bySession[sid], entry)
}

func (c *embyResolveCache) removeSessionRefLocked(entry *embyResolveEntry) {
	if entry == nil || entry.principal.SessionID == "" {
		return
	}
	sid := entry.principal.SessionID
	list := c.bySession[sid]
	for i, existing := range list {
		if existing == entry {
			last := len(list) - 1
			list[i] = list[last]
			list[last] = nil
			list = list[:last]
			if len(list) == 0 {
				delete(c.bySession, sid)
			} else {
				c.bySession[sid] = list
			}
			return
		}
	}
}

func (c *embyResolveCache) markSessionTouched(sessionID string, touchedAt time.Time) {
	if c == nil || sessionID == "" {
		return
	}
	nano := touchedAt.UTC().UnixNano()
	c.mu.RLock()
	entries := c.bySession[sessionID]
	for _, entry := range entries {
		for {
			prev := entry.lastSeenNano.Load()
			if nano <= prev {
				break
			}
			if entry.lastSeenNano.CompareAndSwap(prev, nano) {
				break
			}
		}
	}
	c.mu.RUnlock()
}

func cloneEmbyPrincipal(src Principal, peerIP string, lastSeenNano int64) Principal {
	out := src
	out.PeerIP = peerIP
	if lastSeenNano != 0 {
		out.LastSeenAt = time.Unix(0, lastSeenNano).UTC()
	}
	if len(src.User.Policy) != 0 {
		out.User.Policy = json.RawMessage(slices.Clone([]byte(src.User.Policy)))
	}
	if len(src.User.Configuration) != 0 {
		out.User.Configuration = json.RawMessage(slices.Clone([]byte(src.User.Configuration)))
	}
	return out
}

type authEpochResult struct {
	authEpoch int64
	err       error
}

type authEpochBatch struct {
	done chan struct{}
	res  authEpochResult
}

// authEpochVerifier coalesces concurrent auth-epoch checks while preserving
// strict linearizability: any caller that arrives while a check is already in
// flight waits for the NEXT check, which starts strictly after the caller
// arrived and therefore observes every DB commit preceding that arrival.
type authEpochVerifier struct {
	mu        sync.Mutex
	inFlight  bool
	next      *authEpochBatch
	checks    atomic.Uint64
	coalesced atomic.Uint64
}

func (s *Store) queryAuthEpoch(ctx context.Context) authEpochResult {
	if s.authEpochs != nil {
		s.authEpochs.checks.Add(1)
	}
	var res authEpochResult
	var row pgx.Row
	if useIdentityCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, readAuthEpochOnlySQL, pgx.QueryExecModeCacheStatement)
	} else {
		row = s.pool.QueryRow(ctx, readAuthEpochOnlySQL)
	}
	res.err = row.Scan(&res.authEpoch)
	return res
}

func (s *Store) readAuthEpochLinearizable(ctx context.Context) (int64, error) {
	v := s.authEpochs
	if v == nil {
		res := s.queryAuthEpoch(ctx)
		return res.authEpoch, res.err
	}
	v.mu.Lock()
	if !v.inFlight {
		v.inFlight = true
		v.mu.Unlock()
		res := s.queryAuthEpoch(ctx)
		v.mu.Lock()
		pending := v.next
		v.next = nil
		if pending == nil {
			v.inFlight = false
			v.mu.Unlock()
		} else {
			v.mu.Unlock()
			go s.drainAuthEpochBatches(pending)
		}
		return res.authEpoch, res.err
	}
	batch := v.next
	if batch == nil {
		batch = &authEpochBatch{done: make(chan struct{})}
		v.next = batch
	}
	v.mu.Unlock()
	v.coalesced.Add(1)
	select {
	case <-batch.done:
		return batch.res.authEpoch, batch.res.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// ResolveCacheMetrics is a point-in-time snapshot of the Emby credential cache
// and its linearizable auth-epoch verifier.
type ResolveCacheMetrics struct {
	Entries           int
	Capacity          int
	Hits              uint64
	Misses            uint64
	Invalidations     uint64
	ObservedAuthEpoch int64
	EpochChecks       uint64
	EpochCoalesced    uint64
}

func (s *Store) ResolveCacheMetrics() ResolveCacheMetrics {
	if s == nil {
		return ResolveCacheMetrics{}
	}
	out := ResolveCacheMetrics{Capacity: embyResolveCacheLimit}
	if s.embyCache != nil {
		s.embyCache.mu.RLock()
		out.Entries = len(s.embyCache.index)
		s.embyCache.mu.RUnlock()
		out.Hits = s.embyCache.hits.Load()
		out.Misses = s.embyCache.misses.Load()
		out.Invalidations = s.embyCache.invalidations.Load()
		out.ObservedAuthEpoch = s.embyCache.observedAuth.Load()
	}
	if s.authEpochs != nil {
		out.EpochChecks = s.authEpochs.checks.Load()
		out.EpochCoalesced = s.authEpochs.coalesced.Load()
	}
	return out
}

func (s *Store) drainAuthEpochBatches(current *authEpochBatch) {
	v := s.authEpochs
	for current != nil {
		queryCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res := s.queryAuthEpoch(queryCtx)
		cancel()
		current.res = res
		close(current.done)

		v.mu.Lock()
		current = v.next
		v.next = nil
		if current == nil {
			v.inFlight = false
		}
		v.mu.Unlock()
	}
}
