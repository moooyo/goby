package cachebus

import (
	"sync"
	"sync/atomic"
)

// CacheStats captures point-in-time occupancy and counters for an in-process cache.
type CacheStats struct {
	Entries       int
	Hits          uint64
	Misses        uint64
	Invalidations uint64
}

type clockCacheSlot[K comparable, V any] struct {
	key      K
	val      V
	occupied bool
}

// ClockCache is a zero-value-ready, concurrency-safe bounded map using Clock
// (second-chance) eviction. Steady-state reads take only an RLock and avoid
// cache-line writes once visited is set; inserts, updates, deletes, and
// single-entry evictions are O(1) amortized with no cliff clears.
type ClockCache[K comparable, V any] struct {
	mu            sync.RWMutex
	index         map[K]int
	slots         []clockCacheSlot[K, V]
	visited       []uint32
	free          []int
	hand          int
	hits          atomic.Uint64
	misses        atomic.Uint64
	invalidations atomic.Uint64
}

// Get retrieves key from the cache, marking its Clock visited bit on hit.
func (c *ClockCache[K, V]) Get(key K) (V, bool) {
	if c == nil {
		var zero V
		return zero, false
	}
	c.mu.RLock()
	idx, ok := c.index[key]
	if !ok {
		c.mu.RUnlock()
		c.misses.Add(1)
		var zero V
		return zero, false
	}
	val := c.slots[idx].val
	if atomic.LoadUint32(&c.visited[idx]) == 0 {
		atomic.StoreUint32(&c.visited[idx], 1)
	}
	c.mu.RUnlock()
	c.hits.Add(1)
	return val, true
}

// Put inserts or updates key while enforcing a bounded capacity of limit entries
// via Clock (second-chance) eviction.
func (c *ClockCache[K, V]) Put(limit int, key K, val V) {
	if c == nil || limit <= 0 {
		return
	}
	c.mu.Lock()
	if c.index == nil {
		initCap := min(limit, 64)
		c.index = make(map[K]int, initCap)
		c.slots = make([]clockCacheSlot[K, V], 0, initCap)
		c.visited = make([]uint32, 0, initCap)
	}
	if idx, exists := c.index[key]; exists {
		c.slots[idx].val = val
		c.visited[idx] = 1
		c.mu.Unlock()
		return
	}
	var idx int
	if n := len(c.free); n > 0 {
		idx = c.free[n-1]
		c.free = c.free[:n-1]
		c.slots[idx] = clockCacheSlot[K, V]{key: key, val: val, occupied: true}
		c.visited[idx] = 0
	} else if len(c.slots) < limit {
		idx = len(c.slots)
		c.slots = append(c.slots, clockCacheSlot[K, V]{key: key, val: val, occupied: true})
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
				if c.slots[idx].occupied {
					delete(c.index, c.slots[idx].key)
				}
				c.slots[idx] = clockCacheSlot[K, V]{key: key, val: val, occupied: true}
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
	c.mu.Unlock()
}

// Delete removes key if present and returns its slot to the free list.
func (c *ClockCache[K, V]) Delete(key K) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if idx, ok := c.index[key]; ok {
		delete(c.index, key)
		c.slots[idx] = clockCacheSlot[K, V]{}
		c.visited[idx] = 0
		c.free = append(c.free, idx)
		c.invalidations.Add(1)
	}
	c.mu.Unlock()
}

// DeleteFunc removes every entry for which match returns true.
func (c *ClockCache[K, V]) DeleteFunc(match func(K, V) bool) {
	if c == nil || match == nil {
		return
	}
	c.mu.Lock()
	var removed uint64
	for key, idx := range c.index {
		if match(key, c.slots[idx].val) {
			delete(c.index, key)
			c.slots[idx] = clockCacheSlot[K, V]{}
			c.visited[idx] = 0
			c.free = append(c.free, idx)
			removed++
		}
	}
	if removed > 0 {
		c.invalidations.Add(removed)
	}
	c.mu.Unlock()
}

// Clear removes all entries and resets internal storage while preserving counters.
func (c *ClockCache[K, V]) Clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(c.index) > 0 {
		c.invalidations.Add(1)
	}
	clear(c.index)
	clear(c.slots)
	c.slots = c.slots[:0]
	c.visited = c.visited[:0]
	c.free = c.free[:0]
	c.hand = 0
	c.mu.Unlock()
}

// Len returns the current number of occupied entries.
func (c *ClockCache[K, V]) Len() int {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	n := len(c.index)
	c.mu.RUnlock()
	return n
}

// Stats returns a point-in-time occupancy and counter snapshot.
func (c *ClockCache[K, V]) Stats() CacheStats {
	if c == nil {
		return CacheStats{}
	}
	c.mu.RLock()
	entries := len(c.index)
	c.mu.RUnlock()
	return CacheStats{
		Entries:       entries,
		Hits:          c.hits.Load(),
		Misses:        c.misses.Load(),
		Invalidations: c.invalidations.Load(),
	}
}
