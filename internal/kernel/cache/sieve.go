// Package cache provides pure-stdlib, low-contention generic in-memory caches
// shared across Goby core domains.
package cache

import (
	"hash/maphash"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// WeightedConfig configures a byte-budgeted (and optionally entry-bounded and
// scan-resistant) ShardedSIEVE cache.
type WeightedConfig[K comparable, V any] struct {
	ShardCount        int
	MaxEntries        int                              // optional global entry cap (<= 0 disables entry cap)
	MaxBytes          int64                            // global byte budget across all shards (<= 0 disables byte cap)
	ProtectedMaxBytes int64                            // optional scan-resistant protected byte cap (0 = standard SIEVE)
	KeepAtLeastOne    bool                             // allow a single entry exceeding MaxBytes without rejecting it
	Hash              func(K) uint64                   // optional; defaults to maphash.Comparable
	Weight            func(V) int64                    // computes byte weight of V (required when MaxBytes > 0)
	OnRemove          func(key K, val V, evicted bool) // optional; invoked outside shard locks
}

// ShardedSIEVE is a bounded, sharded generic SIEVE eviction cache whose read
// hits require only a shared RLock plus a single atomic visited-bit store
// (never taking an exclusive write lock or mutating linked-list pointers on
// read hits).
//
// When constructed via NewWeightedShardedSIEVE, ShardedSIEVE enforces a strict
// global byte budget across all shards (0 <= UsedBytes <= MaxBytes) with
// optional scan-resistant protection (ProtectedMaxBytes) so one-shot cold scans
// cannot evict a promoted hot working set.
type ShardedSIEVE[K comparable, V any] struct {
	shards         []sieveShard[K, V]
	shardMask      uint64
	hashFn         func(K) uint64
	seed           maphash.Seed
	weighted       bool
	maxBytes       int64
	maxEntries     int
	protectedCap   int64
	keepAtLeastOne bool
	weightFn       func(V) int64
	onRemove       func(K, V, bool)

	insertSeq      atomic.Uint64
	usedBytes      atomic.Int64
	reservedBytes  atomic.Int64
	protectedBytes atomic.Int64
	totalEntries   atomic.Int64
	evictions      atomic.Uint64
}

type sieveNode[K comparable, V any] struct {
	key        K
	value      V
	weight     int64
	insertSeq  uint64
	expiresAt  int64 // UnixNano; 0 means no TTL
	visited    atomic.Bool
	protected  atomic.Bool
	prev, next *sieveNode[K, V]
}

type sieveShard[K comparable, V any] struct {
	mu           sync.RWMutex
	epoch        uint64
	cap          int
	entries      map[K]*sieveNode[K, V]
	head         *sieveNode[K, V] // newest insertions
	tail         *sieveNode[K, V] // oldest insertions
	hand         *sieveNode[K, V] // SIEVE eviction hand (walks tail -> head)
	oldestSeq    atomic.Uint64    // min insertSeq of an unprotected eviction candidate (0 if none)
	oldestAnySeq atomic.Uint64    // tail insertSeq (0 if shard is empty)
	protCount    atomic.Int32     // number of protected nodes currently in this shard
	hits         atomic.Uint64
	_pad         [8]byte
}

type removedItem[K comparable, V any] struct {
	key K
	val V
}

// NewShardedSIEVE constructs a ShardedSIEVE with the given shard count
// (rounded up to a power of two, default 16) and total entry capacity (minimum
// 1 per shard). If hashFn is nil, hash/maphash.Comparable is used.
func NewShardedSIEVE[K comparable, V any](shardCount, totalCapacity int, hashFn func(K) uint64) *ShardedSIEVE[K, V] {
	nShards := nextPow2(shardCount)
	totalCapacity = max(totalCapacity, nShards)
	perShard := max(1, (totalCapacity+nShards-1)/nShards)

	c := &ShardedSIEVE[K, V]{
		shards:    make([]sieveShard[K, V], nShards),
		shardMask: uint64(nShards - 1),
		hashFn:    hashFn,
		seed:      maphash.MakeSeed(),
	}
	for i := range c.shards {
		c.shards[i] = sieveShard[K, V]{
			cap:     perShard,
			entries: make(map[K]*sieveNode[K, V], min(perShard, 64)),
		}
	}
	return c
}

// NewWeightedShardedSIEVE constructs a globally byte-budgeted (and optionally
// entry-bounded and scan-resistant) ShardedSIEVE cache.
func NewWeightedShardedSIEVE[K comparable, V any](cfg WeightedConfig[K, V]) *ShardedSIEVE[K, V] {
	nShards := nextPow2(cfg.ShardCount)
	protCap := max(int64(0), cfg.ProtectedMaxBytes)
	if cfg.MaxBytes > 0 && protCap > cfg.MaxBytes {
		protCap = cfg.MaxBytes
	}
	c := &ShardedSIEVE[K, V]{
		shards:         make([]sieveShard[K, V], nShards),
		shardMask:      uint64(nShards - 1),
		hashFn:         cfg.Hash,
		seed:           maphash.MakeSeed(),
		weighted:       true,
		maxBytes:       cfg.MaxBytes,
		maxEntries:     cfg.MaxEntries,
		protectedCap:   protCap,
		keepAtLeastOne: cfg.KeepAtLeastOne,
		weightFn:       cfg.Weight,
		onRemove:       cfg.OnRemove,
	}
	initHint := 16
	if cfg.MaxEntries > 0 {
		initHint = min(max(1, (cfg.MaxEntries+nShards-1)/nShards), 64)
	}
	for i := range c.shards {
		c.shards[i] = sieveShard[K, V]{entries: make(map[K]*sieveNode[K, V], initHint)}
	}
	return c
}

func nextPow2(n int) int {
	if n <= 0 {
		return 16
	}
	p := 1
	for p < n && p < 1024 {
		p <<= 1
	}
	return p
}

func (c *ShardedSIEVE[K, V]) shardFor(key K) *sieveShard[K, V] {
	if c.hashFn != nil {
		return &c.shards[c.hashFn(key)&c.shardMask]
	}
	return &c.shards[maphash.Comparable(c.seed, key)&c.shardMask]
}

func (c *ShardedSIEVE[K, V]) weightOf(v V) int64 {
	if c.weightFn == nil {
		return 1
	}
	return max(int64(0), c.weightFn(v))
}

func (c *ShardedSIEVE[K, V]) markNodeVisitedLocked(sh *sieveShard[K, V], node *sieveNode[K, V]) bool {
	if !node.visited.Load() {
		node.visited.Store(true)
	}
	if c.protectedCap > 0 && !node.protected.Load() && node.weight <= c.protectedCap {
		if node.protected.CompareAndSwap(false, true) {
			sh.protCount.Add(1)
			return c.protectedBytes.Add(node.weight) > c.protectedCap
		}
	}
	return false
}

func (c *ShardedSIEVE[K, V]) lookup(key K, nowNano int64, touch bool, shouldVisit func(V) bool) (V, uint64, bool) {
	if c == nil {
		var zero V
		return zero, 0, false
	}
	sh := c.shardFor(key)
	sh.mu.RLock()
	epoch := sh.epoch
	node, ok := sh.entries[key]
	if !ok || (node.expiresAt > 0 && nowNano > 0 && nowNano >= node.expiresAt) {
		sh.mu.RUnlock()
		var zero V
		return zero, epoch, false
	}
	val := node.value
	needDemote := false
	if touch {
		sh.hits.Add(1)
		if shouldVisit == nil || shouldVisit(val) {
			needDemote = c.markNodeVisitedLocked(sh, node)
		}
	}
	sh.mu.RUnlock()
	if needDemote {
		c.demoteProtectedToCap()
	}
	return val, epoch, true
}

// Get looks up key without acquiring an exclusive lock, marking it visited on hit.
func (c *ShardedSIEVE[K, V]) Get(key K, nowNano int64) (V, bool) {
	v, _, ok := c.lookup(key, nowNano, true, nil)
	return v, ok
}

// GetTouch looks up key under a shared RLock, recording a hit and marking it
// visited (and eligible for protected promotion) only when shouldVisit returns true.
func (c *ShardedSIEVE[K, V]) GetTouch(key K, nowNano int64, shouldVisit func(V) bool) (V, bool) {
	v, _, ok := c.lookup(key, nowNano, true, shouldVisit)
	return v, ok
}

// Peek returns the cached value without setting the visited bit or counting a hit.
func (c *ShardedSIEVE[K, V]) Peek(key K, nowNano int64) (V, bool) {
	v, _, ok := c.lookup(key, nowNano, false, nil)
	return v, ok
}

// GetWithEpoch looks up key under a shared RLock and also returns the shard's
// current fencing epoch.
func (c *ShardedSIEVE[K, V]) GetWithEpoch(key K, nowNano int64) (V, uint64, bool) {
	return c.lookup(key, nowNano, true, nil)
}

// PutConditional atomically inspects the shard's epoch and any existing entry
// under the shard write lock.
func (c *ShardedSIEVE[K, V]) PutConditional(
	key K,
	checkEpoch bool,
	expectEpoch uint64,
	update func(cur V, exists bool) (next V, expiresAtNano int64, ok bool),
	onEvict func(old V),
) bool {
	if c == nil || update == nil {
		return false
	}
	sh := c.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if checkEpoch && sh.epoch != expectEpoch {
		return false
	}
	if node, exists := sh.entries[key]; exists {
		next, exp, ok := update(node.value, true)
		if !ok {
			return false
		}
		if onEvict != nil {
			onEvict(node.value)
		}
		node.value = next
		node.expiresAt = exp
		node.visited.Store(true)
		return true
	}
	var zero V
	next, exp, ok := update(zero, false)
	if !ok {
		return false
	}
	if !c.weighted && len(sh.entries) >= sh.cap {
		if _, evicted, didEvict := sh.evictOneLocked(); didEvict {
			c.evictions.Add(1)
			c.totalEntries.Add(-1)
			if onEvict != nil {
				onEvict(evicted)
			}
		}
	}
	node := &sieveNode[K, V]{key: key, value: next, expiresAt: exp}
	sh.pushHeadLocked(node)
	sh.entries[key] = node
	c.totalEntries.Add(1)
	return true
}

// Put inserts or replaces key with value and optional expiresAtNano (0 = no TTL).
func (c *ShardedSIEVE[K, V]) Put(key K, value V, expiresAtNano int64) {
	_ = c.PutEntry(key, value, expiresAtNano)
}

// PutWithTTL inserts or replaces key with value expiring at now.Add(ttl).
func (c *ShardedSIEVE[K, V]) PutWithTTL(key K, value V, now time.Time, ttl time.Duration) {
	var exp int64
	if ttl > 0 {
		exp = now.Add(ttl).UnixNano()
	}
	c.Put(key, value, exp)
}

// PutEntry inserts or replaces key, returning true if admitted into the cache.
func (c *ShardedSIEVE[K, V]) PutEntry(key K, value V, expiresAtNano int64) bool {
	if c == nil {
		return false
	}
	if c.weighted {
		return c.putWeighted(key, value, expiresAtNano)
	}
	sh := c.shardFor(key)
	var (
		hasRemoved bool
		remKey     K
		remVal     V
		remEvicted bool
	)
	sh.mu.Lock()
	if node, exists := sh.entries[key]; exists {
		if c.onRemove != nil {
			hasRemoved, remKey, remVal = true, key, node.value
		}
		node.value = value
		node.expiresAt = expiresAtNano
		node.visited.Store(true)
	} else {
		if len(sh.entries) >= sh.cap {
			if ek, ev, didEvict := sh.evictOneLocked(); didEvict {
				c.evictions.Add(1)
				c.totalEntries.Add(-1)
				if c.onRemove != nil {
					hasRemoved, remKey, remVal, remEvicted = true, ek, ev, true
				}
			}
		}
		node := &sieveNode[K, V]{key: key, value: value, expiresAt: expiresAtNano}
		sh.pushHeadLocked(node)
		sh.entries[key] = node
		c.totalEntries.Add(1)
	}
	sh.mu.Unlock()
	if hasRemoved {
		c.onRemove(remKey, remVal, remEvicted)
	}
	return true
}

func (c *ShardedSIEVE[K, V]) putWeighted(key K, value V, expiresAtNano int64) bool {
	weight := c.weightOf(value)
	if c.maxBytes > 0 && weight > c.maxBytes {
		if !c.keepAtLeastOne {
			return false
		}
		for c.totalEntries.Load() > 0 && c.evictOneGlobal() {
		}
		c.reservedBytes.Add(weight)
	} else if c.maxBytes > 0 && weight > 0 && !c.reserveBytes(weight) {
		return false
	}

	seq := c.insertSeq.Add(1)
	sh := c.shardFor(key)
	var (
		hasOld bool
		oldVal V
	)
	sh.mu.Lock()
	if old, exists := sh.entries[key]; exists {
		oldVal, hasOld = old.value, true
		c.unlinkAndAccountLocked(sh, old)
	}
	node := &sieveNode[K, V]{key: key, value: value, weight: weight, insertSeq: seq, expiresAt: expiresAtNano}
	sh.pushHeadLocked(node)
	sh.entries[key] = node
	c.usedBytes.Add(weight)
	c.totalEntries.Add(1)
	c.refreshSeqsLocked(sh)
	sh.mu.Unlock()

	if hasOld && c.onRemove != nil {
		c.onRemove(key, oldVal, false)
	}
	if c.maxEntries > 0 {
		minEnts := int64(0)
		if c.keepAtLeastOne {
			minEnts = 1
		}
		for c.totalEntries.Load() > int64(c.maxEntries) && c.totalEntries.Load() > minEnts {
			if !c.evictOneGlobal() {
				break
			}
		}
	}
	return true
}

func (c *ShardedSIEVE[K, V]) reserveBytes(n int64) bool {
	for idle := 0; idle < 64; {
		for {
			cur := c.reservedBytes.Load()
			if cur+n > c.maxBytes {
				break
			}
			if c.reservedBytes.CompareAndSwap(cur, cur+n) {
				return true
			}
		}
		if c.evictOneGlobal() {
			idle = 0
			continue
		}
		idle++
		runtime.Gosched()
	}
	return false
}

func (c *ShardedSIEVE[K, V]) lockMinSeqShard(mode int) (*sieveShard[K, V], bool) {
	// mode 0: unprotected candidates (oldestSeq)
	// mode 1: shards with protected nodes (protCount > 0, oldestAnySeq)
	// mode 2: any non-empty shard (oldestAnySeq)
	var (
		skipMask    uint64
		firstVictim = -1
	)
	for range 4 {
		cand := -1
		var minSeq uint64
		for i := range c.shards {
			if i < 64 && skipMask&(uint64(1)<<uint(i)) != 0 {
				continue
			}
			var s uint64
			switch mode {
			case 0:
				s = c.shards[i].oldestSeq.Load()
			case 1:
				if c.shards[i].protCount.Load() <= 0 {
					continue
				}
				s = c.shards[i].oldestAnySeq.Load()
			default:
				s = c.shards[i].oldestAnySeq.Load()
			}
			if s != 0 && (cand < 0 || s < minSeq) {
				minSeq, cand = s, i
			}
		}
		if cand < 0 {
			break
		}
		if firstVictim < 0 {
			firstVictim = cand
		}
		if c.shards[cand].mu.TryLock() {
			return &c.shards[cand], true
		}
		if cand < 64 {
			skipMask |= uint64(1) << uint(cand)
		} else {
			break
		}
	}
	if firstVictim < 0 {
		return nil, false
	}
	sh := &c.shards[firstVictim]
	sh.mu.Lock()
	return sh, true
}

func (c *ShardedSIEVE[K, V]) demoteProtectedToCap() {
	for c.protectedBytes.Load() > c.protectedCap {
		sh, ok := c.lockMinSeqShard(1)
		if !ok {
			return
		}
		demoted := false
		if c.protectedBytes.Load() > c.protectedCap {
			for cur := sh.tail; cur != nil; cur = cur.prev {
				if cur.protected.CompareAndSwap(true, false) {
					sh.protCount.Add(-1)
					cur.visited.Store(false)
					cur.insertSeq = c.insertSeq.Add(1)
					sh.removeLocked(cur)
					sh.pushHeadLocked(cur)
					c.protectedBytes.Add(-cur.weight)
					demoted = true
					break
				}
			}
			c.refreshSeqsLocked(sh)
		}
		sh.mu.Unlock()
		if !demoted {
			hasAny := false
			for i := range c.shards {
				if c.shards[i].protCount.Load() > 0 {
					hasAny = true
					break
				}
			}
			if !hasAny {
				return
			}
		}
	}
}

func (c *ShardedSIEVE[K, V]) evictOneGlobal() bool {
	if c.protectedCap > 0 && c.protectedBytes.Load() > c.protectedCap {
		c.demoteProtectedToCap()
	}
	if c.evictOneFromPhase(false) {
		return true
	}
	return c.protectedCap > 0 && c.evictOneFromPhase(true)
}

func (c *ShardedSIEVE[K, V]) evictOneFromPhase(allowProtected bool) bool {
	mode := 0
	if allowProtected {
		mode = 2
	}
	maxSteps := max(int(c.totalEntries.Load())+len(c.shards)+4, 8)
	for range maxSteps {
		sh, ok := c.lockMinSeqShard(mode)
		if !ok {
			return false
		}
		ek, ev, didEvict := c.evictOneStepLocked(sh, allowProtected)
		sh.mu.Unlock()
		if didEvict {
			if c.onRemove != nil {
				c.onRemove(ek, ev, true)
			}
			return true
		}
	}
	return false
}

func (c *ShardedSIEVE[K, V]) evictOneStepLocked(sh *sieveShard[K, V], allowProtected bool) (K, V, bool) {
	var (
		zeroK K
		zeroV V
	)
	if sh.tail == nil {
		sh.oldestSeq.Store(0)
		sh.oldestAnySeq.Store(0)
		return zeroK, zeroV, false
	}
	if allowProtected {
		o := sh.tail
		ek, ev := o.key, o.value
		c.unlinkAndAccountLocked(sh, o)
		c.evictions.Add(1)
		return ek, ev, true
	}
	for cur := sh.tail; cur != nil; cur = cur.prev {
		if c.protectedCap > 0 && cur.protected.Load() {
			continue
		}
		if cur.visited.Load() {
			cur.visited.Store(false)
			cur.insertSeq = c.insertSeq.Add(1)
			sh.removeLocked(cur)
			sh.pushHeadLocked(cur)
			c.refreshSeqsLocked(sh)
			return zeroK, zeroV, false
		}
		ek, ev := cur.key, cur.value
		c.unlinkAndAccountLocked(sh, cur)
		c.evictions.Add(1)
		return ek, ev, true
	}
	c.refreshSeqsLocked(sh)
	return zeroK, zeroV, false
}

func (c *ShardedSIEVE[K, V]) unlinkAndAccountLocked(sh *sieveShard[K, V], node *sieveNode[K, V]) {
	if node.protected.Swap(false) {
		sh.protCount.Add(-1)
		c.protectedBytes.Add(-node.weight)
	}
	sh.removeLocked(node)
	delete(sh.entries, node.key)
	c.totalEntries.Add(-1)
	if c.weighted {
		c.usedBytes.Add(-node.weight)
		if c.maxBytes > 0 {
			c.reservedBytes.Add(-node.weight)
		}
		c.refreshSeqsLocked(sh)
	}
}

func (c *ShardedSIEVE[K, V]) refreshSeqsLocked(sh *sieveShard[K, V]) {
	if !c.weighted {
		return
	}
	if sh.tail == nil {
		sh.oldestSeq.Store(0)
		sh.oldestAnySeq.Store(0)
		return
	}
	sh.oldestAnySeq.Store(sh.tail.insertSeq)
	if c.protectedCap == 0 {
		sh.oldestSeq.Store(sh.tail.insertSeq)
		return
	}
	var minUnprot uint64
	for cur := sh.tail; cur != nil; cur = cur.prev {
		if !cur.protected.Load() {
			minUnprot = cur.insertSeq
			break
		}
	}
	sh.oldestSeq.Store(minUnprot)
}

func (c *ShardedSIEVE[K, V]) deleteOne(key K, bumpEpoch bool) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	sh := c.shardFor(key)
	var prev V
	sh.mu.Lock()
	if bumpEpoch {
		sh.epoch++
	}
	node, ok := sh.entries[key]
	if ok {
		prev = node.value
		c.unlinkAndAccountLocked(sh, node)
	}
	sh.mu.Unlock()
	if ok && c.onRemove != nil {
		c.onRemove(key, prev, false)
	}
	return prev, ok
}

func (c *ShardedSIEVE[K, V]) deleteIf(match func(K, V) bool, bumpEpoch bool, onEvict func(V)) int {
	if c == nil || match == nil {
		return 0
	}
	removed := 0
	var callbacks []removedItem[K, V]
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		if bumpEpoch {
			sh.epoch++
		}
		for k, node := range sh.entries {
			if match(k, node.value) {
				if onEvict != nil {
					onEvict(node.value)
				}
				if c.onRemove != nil {
					callbacks = append(callbacks, removedItem[K, V]{key: k, val: node.value})
				}
				c.unlinkAndAccountLocked(sh, node)
				removed++
			}
		}
		sh.mu.Unlock()
	}
	for _, it := range callbacks {
		c.onRemove(it.key, it.val, false)
	}
	return removed
}

// Delete removes key from its shard.
func (c *ShardedSIEVE[K, V]) Delete(key K) bool {
	_, ok := c.deleteOne(key, false)
	return ok
}

// DeleteAndBumpEpoch removes key and increments its shard epoch.
func (c *ShardedSIEVE[K, V]) DeleteAndBumpEpoch(key K) (V, bool) {
	return c.deleteOne(key, true)
}

// DeleteIf removes every entry matching match across all shards.
func (c *ShardedSIEVE[K, V]) DeleteIf(match func(K, V) bool) int {
	return c.deleteIf(match, false, nil)
}

// DeleteIfAndBumpEpoch removes matching entries across all shards and bumps every epoch.
func (c *ShardedSIEVE[K, V]) DeleteIfAndBumpEpoch(match func(K, V) bool, onEvict func(V)) int {
	return c.deleteIf(match, true, onEvict)
}

// Clear empties all shards.
func (c *ShardedSIEVE[K, V]) Clear() { c.clearAll(false) }

// ClearAndBumpEpoch empties all shards and increments every shard's epoch.
func (c *ShardedSIEVE[K, V]) ClearAndBumpEpoch() { c.clearAll(true) }

func (c *ShardedSIEVE[K, V]) clearAll(bumpEpoch bool) {
	if c == nil {
		return
	}
	var callbacks []removedItem[K, V]
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		if bumpEpoch {
			sh.epoch++
		}
		var shBytes, shProt, shEntries int64
		for k, node := range sh.entries {
			if c.onRemove != nil {
				callbacks = append(callbacks, removedItem[K, V]{key: k, val: node.value})
			}
			shBytes += node.weight
			if node.protected.Swap(false) {
				shProt += node.weight
			}
			shEntries++
		}
		clear(sh.entries)
		sh.head, sh.tail, sh.hand = nil, nil, nil
		sh.oldestSeq.Store(0)
		sh.oldestAnySeq.Store(0)
		sh.protCount.Store(0)
		if shProt > 0 {
			c.protectedBytes.Add(-shProt)
		}
		if c.weighted && shBytes > 0 {
			c.usedBytes.Add(-shBytes)
			if c.maxBytes > 0 {
				c.reservedBytes.Add(-shBytes)
			}
		}
		if shEntries > 0 {
			c.totalEntries.Add(-shEntries)
		}
		sh.mu.Unlock()
	}
	for _, it := range callbacks {
		c.onRemove(it.key, it.val, false)
	}
}

// Len returns the total number of entries across all shards.
func (c *ShardedSIEVE[K, V]) Len() int {
	if c == nil {
		return 0
	}
	return max(0, int(c.totalEntries.Load()))
}

// Cap returns the total nominal entry capacity across all shards.
func (c *ShardedSIEVE[K, V]) Cap() int {
	if c == nil {
		return 0
	}
	if c.weighted {
		return c.maxEntries
	}
	total := 0
	for i := range c.shards {
		total += c.shards[i].cap
	}
	return total
}

// Hits returns the cumulative count of cache hits across all shards.
func (c *ShardedSIEVE[K, V]) Hits() uint64 {
	if c == nil {
		return 0
	}
	var total uint64
	for i := range c.shards {
		total += c.shards[i].hits.Load()
	}
	return total
}

// UsedBytes returns the current total byte weight resident across all shards.
func (c *ShardedSIEVE[K, V]) UsedBytes() int64 {
	if c == nil {
		return 0
	}
	return max(int64(0), c.usedBytes.Load())
}

// ProtectedBytes returns the current byte weight of protected hot entries.
func (c *ShardedSIEVE[K, V]) ProtectedBytes() int64 {
	if c == nil {
		return 0
	}
	return max(int64(0), min(c.UsedBytes(), c.protectedBytes.Load()))
}

// Evictions returns the cumulative count of capacity/byte-budget evictions.
func (c *ShardedSIEVE[K, V]) Evictions() uint64 {
	if c == nil {
		return 0
	}
	return c.evictions.Load()
}

func (sh *sieveShard[K, V]) pushHeadLocked(n *sieveNode[K, V]) {
	n.prev = nil
	n.next = sh.head
	if sh.head != nil {
		sh.head.prev = n
	} else {
		sh.tail = n
	}
	sh.head = n
}

func (sh *sieveShard[K, V]) removeLocked(n *sieveNode[K, V]) {
	if sh.hand == n {
		sh.hand = n.prev
	}
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		sh.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		sh.tail = n.prev
	}
	n.prev, n.next = nil, nil
}

func (sh *sieveShard[K, V]) evictOneLocked() (K, V, bool) {
	o := sh.hand
	if o == nil {
		o = sh.tail
	}
	if o == nil {
		var zeroK K
		var zeroV V
		return zeroK, zeroV, false
	}
	for o.visited.Load() {
		o.visited.Store(false)
		o = o.prev
		if o == nil {
			o = sh.tail
		}
	}
	ek, ev := o.key, o.value
	sh.hand = o.prev
	sh.removeLocked(o)
	delete(sh.entries, o.key)
	return ek, ev, true
}
