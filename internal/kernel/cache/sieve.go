// Package cache provides pure-stdlib, low-contention generic in-memory caches
// shared across Goby core domains.
package cache

import (
	"hash/maphash"
	"sync"
	"sync/atomic"
	"time"
)

// ShardedSIEVE is a bounded, sharded generic SIEVE eviction cache whose read
// hits require only a shared RLock plus a single atomic visited-bit store
// (never taking an exclusive write lock or mutating linked-list pointers on
// read hits).
//
// SIEVE (NSDI '24) uses an intrusive doubly-linked FIFO queue with a moving
// eviction hand. On a cache hit, the entry's atomic visited bit is set to true.
// On eviction (during Put under the shard write lock), the hand scans from tail
// toward head, clearing visited bits and evicting the first unvisited node.
type ShardedSIEVE[K comparable, V any] struct {
	shards    []sieveShard[K, V]
	shardMask uint64
	hashFn    func(K) uint64
	seed      maphash.Seed
}

type sieveNode[K comparable, V any] struct {
	key        K
	value      V
	expiresAt  int64 // UnixNano; 0 means no TTL
	visited    atomic.Bool
	prev, next *sieveNode[K, V]
}

type sieveShard[K comparable, V any] struct {
	mu      sync.RWMutex
	epoch   uint64
	cap     int
	entries map[K]*sieveNode[K, V]
	head    *sieveNode[K, V] // newest insertions
	tail    *sieveNode[K, V] // oldest insertions
	hand    *sieveNode[K, V] // SIEVE eviction hand (walks tail -> head)
	_pad    [16]byte
}

// NewShardedSIEVE constructs a ShardedSIEVE with the given shard count
// (rounded up to a power of two, default 16) and total entry capacity (minimum
// 1 per shard). If hashFn is nil, hash/maphash.Comparable is used.
func NewShardedSIEVE[K comparable, V any](shardCount, totalCapacity int, hashFn func(K) uint64) *ShardedSIEVE[K, V] {
	nShards := nextPow2(shardCount)
	if nShards < 1 {
		nShards = 16
	}
	if totalCapacity < nShards {
		totalCapacity = nShards
	}
	perShard := (totalCapacity + nShards - 1) / nShards
	if perShard < 1 {
		perShard = 1
	}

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
	var h uint64
	if c.hashFn != nil {
		h = c.hashFn(key)
	} else {
		h = maphash.Comparable(c.seed, key)
	}
	return &c.shards[h&c.shardMask]
}

// Get looks up key without acquiring an exclusive lock. If the entry exists
// and is not expired (when nowNano > 0 and the entry has a non-zero TTL), its
// visited bit is set atomically and (value, true) is returned.
func (c *ShardedSIEVE[K, V]) Get(key K, nowNano int64) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	sh := c.shardFor(key)
	sh.mu.RLock()
	node, ok := sh.entries[key]
	if !ok {
		sh.mu.RUnlock()
		var zero V
		return zero, false
	}
	if node.expiresAt > 0 && nowNano > 0 && nowNano >= node.expiresAt {
		sh.mu.RUnlock()
		var zero V
		return zero, false
	}
	if !node.visited.Load() {
		node.visited.Store(true)
	}
	val := node.value
	sh.mu.RUnlock()
	return val, true
}

// Peek returns the cached value without setting the visited bit.
func (c *ShardedSIEVE[K, V]) Peek(key K, nowNano int64) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	sh := c.shardFor(key)
	sh.mu.RLock()
	node, ok := sh.entries[key]
	if !ok || (node.expiresAt > 0 && nowNano > 0 && nowNano >= node.expiresAt) {
		sh.mu.RUnlock()
		var zero V
		return zero, false
	}
	val := node.value
	sh.mu.RUnlock()
	return val, true
}

// GetWithEpoch looks up key without acquiring an exclusive lock and also
// returns the shard's current fencing epoch so callers can avoid caching stale
// results loaded before a concurrent invalidation.
func (c *ShardedSIEVE[K, V]) GetWithEpoch(key K, nowNano int64) (V, uint64, bool) {
	if c == nil {
		var zero V
		return zero, 0, false
	}
	sh := c.shardFor(key)
	sh.mu.RLock()
	epoch := sh.epoch
	node, ok := sh.entries[key]
	if !ok {
		sh.mu.RUnlock()
		var zero V
		return zero, epoch, false
	}
	if node.expiresAt > 0 && nowNano > 0 && nowNano >= node.expiresAt {
		sh.mu.RUnlock()
		var zero V
		return zero, epoch, false
	}
	if !node.visited.Load() {
		node.visited.Store(true)
	}
	val := node.value
	sh.mu.RUnlock()
	return val, epoch, true
}

// PutConditional atomically inspects the shard's epoch and any existing entry
// under the shard write lock. If checkEpoch is true and sh.epoch != expectEpoch,
// PutConditional returns without mutating the cache. Otherwise update(existing,
// exists) decides whether to store the returned (newVal, expiresAtNano).
// Optional onEvict(oldVal) is invoked for any replaced or evicted value.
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
	if len(sh.entries) >= sh.cap {
		if evicted, didEvict := sh.evictOneLocked(); didEvict && onEvict != nil {
			onEvict(evicted)
		}
	}
	node := &sieveNode[K, V]{
		key:       key,
		value:     next,
		expiresAt: exp,
	}
	sh.pushHeadLocked(node)
	sh.entries[key] = node
	return true
}

// DeleteAndBumpEpoch removes key and increments its shard epoch to fence
// concurrent in-flight loads. Returns the removed value (if any) and whether
// key was present.
func (c *ShardedSIEVE[K, V]) DeleteAndBumpEpoch(key K) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	sh := c.shardFor(key)
	sh.mu.Lock()
	sh.epoch++
	node, ok := sh.entries[key]
	var prev V
	if ok {
		prev = node.value
		sh.removeLocked(node)
		delete(sh.entries, key)
	}
	sh.mu.Unlock()
	return prev, ok
}

// DeleteIfAndBumpEpoch removes every entry matching pred across all shards and
// increments every shard's epoch. Optional onEvict is called for each removed value.
func (c *ShardedSIEVE[K, V]) DeleteIfAndBumpEpoch(match func(K, V) bool, onEvict func(V)) int {
	if c == nil || match == nil {
		return 0
	}
	removed := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.epoch++
		for k, node := range sh.entries {
			if match(k, node.value) {
				if onEvict != nil {
					onEvict(node.value)
				}
				sh.removeLocked(node)
				delete(sh.entries, k)
				removed++
			}
		}
		sh.mu.Unlock()
	}
	return removed
}

// ClearAndBumpEpoch empties all shards and increments every shard's epoch.
func (c *ShardedSIEVE[K, V]) ClearAndBumpEpoch() {
	if c == nil {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		sh.epoch++
		clear(sh.entries)
		sh.head = nil
		sh.tail = nil
		sh.hand = nil
		sh.mu.Unlock()
	}
}

// Put inserts or replaces key with value and optional expiresAtNano (0 = no TTL).
func (c *ShardedSIEVE[K, V]) Put(key K, value V, expiresAtNano int64) {
	if c == nil {
		return
	}
	sh := c.shardFor(key)
	sh.mu.Lock()
	if node, exists := sh.entries[key]; exists {
		node.value = value
		node.expiresAt = expiresAtNano
		node.visited.Store(true)
		sh.mu.Unlock()
		return
	}
	if len(sh.entries) >= sh.cap {
		sh.evictOneLocked()
	}
	node := &sieveNode[K, V]{
		key:       key,
		value:     value,
		expiresAt: expiresAtNano,
	}
	sh.pushHeadLocked(node)
	sh.entries[key] = node
	sh.mu.Unlock()
}

// PutWithTTL inserts or replaces key with value expiring at now.Add(ttl).
func (c *ShardedSIEVE[K, V]) PutWithTTL(key K, value V, now time.Time, ttl time.Duration) {
	var exp int64
	if ttl > 0 {
		exp = now.Add(ttl).UnixNano()
	}
	c.Put(key, value, exp)
}

// Delete removes key from its shard.
func (c *ShardedSIEVE[K, V]) Delete(key K) bool {
	if c == nil {
		return false
	}
	sh := c.shardFor(key)
	sh.mu.Lock()
	node, ok := sh.entries[key]
	if ok {
		sh.removeLocked(node)
		delete(sh.entries, key)
	}
	sh.mu.Unlock()
	return ok
}

// DeleteIf removes every entry across all shards for which match(key, value)
// returns true, and returns the count of removed entries.
func (c *ShardedSIEVE[K, V]) DeleteIf(match func(K, V) bool) int {
	if c == nil || match == nil {
		return 0
	}
	removed := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		for k, node := range sh.entries {
			if match(k, node.value) {
				sh.removeLocked(node)
				delete(sh.entries, k)
				removed++
			}
		}
		sh.mu.Unlock()
	}
	return removed
}

// Clear empties all shards.
func (c *ShardedSIEVE[K, V]) Clear() {
	if c == nil {
		return
	}
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		clear(sh.entries)
		sh.head = nil
		sh.tail = nil
		sh.hand = nil
		sh.mu.Unlock()
	}
}

// Len returns the total number of entries across all shards.
func (c *ShardedSIEVE[K, V]) Len() int {
	if c == nil {
		return 0
	}
	total := 0
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.RLock()
		total += len(sh.entries)
		sh.mu.RUnlock()
	}
	return total
}

// Cap returns the total nominal capacity across all shards.
func (c *ShardedSIEVE[K, V]) Cap() int {
	if c == nil {
		return 0
	}
	total := 0
	for i := range c.shards {
		total += c.shards[i].cap
	}
	return total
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
	n.prev = nil
	n.next = nil
}

func (sh *sieveShard[K, V]) evictOneLocked() (V, bool) {
	o := sh.hand
	if o == nil {
		o = sh.tail
	}
	if o == nil {
		var zero V
		return zero, false
	}
	for o.visited.Load() {
		o.visited.Store(false)
		o = o.prev
		if o == nil {
			o = sh.tail
		}
	}
	evicted := o.value
	sh.hand = o.prev
	sh.removeLocked(o)
	delete(sh.entries, o.key)
	return evicted, true
}
