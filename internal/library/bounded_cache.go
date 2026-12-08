package library

import (
	"sync"
	"sync/atomic"
)

type boundedCacheSlot[K comparable, V any] struct {
	key      K
	val      V
	occupied bool
}

// boundedCache is a zero-value-ready, concurrency-safe bounded map using Clock
// (second-chance) eviction. Steady-state reads take only an RLock and avoid
// cache-line writes once visited is set; inserts, updates, deletes, and
// single-entry evictions are O(1) amortized with no cliff clears.
type boundedCache[K comparable, V any] struct {
	mu      sync.RWMutex
	index   map[K]int
	slots   []boundedCacheSlot[K, V]
	visited []uint32
	free    []int
	hand    int
	hits    atomic.Uint64
	misses  atomic.Uint64
	clears  atomic.Uint64
}

func (c *boundedCache[K, V]) get(key K) (V, bool) {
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

func (c *boundedCache[K, V]) put(limit int, key K, val V) {
	if limit <= 0 {
		return
	}
	c.mu.Lock()
	if c.index == nil {
		initCap := min(limit, 64)
		c.index = make(map[K]int, initCap)
		c.slots = make([]boundedCacheSlot[K, V], 0, initCap)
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
		c.slots[idx] = boundedCacheSlot[K, V]{key: key, val: val, occupied: true}
		c.visited[idx] = 0
	} else if len(c.slots) < limit {
		idx = len(c.slots)
		c.slots = append(c.slots, boundedCacheSlot[K, V]{key: key, val: val, occupied: true})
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
				delete(c.index, c.slots[idx].key)
				c.slots[idx] = boundedCacheSlot[K, V]{key: key, val: val, occupied: true}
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

func (c *boundedCache[K, V]) delete(key K) {
	c.mu.Lock()
	if idx, ok := c.index[key]; ok {
		delete(c.index, key)
		c.slots[idx] = boundedCacheSlot[K, V]{}
		c.visited[idx] = 0
		c.free = append(c.free, idx)
	}
	c.mu.Unlock()
}

func (c *boundedCache[K, V]) deleteFunc(match func(K, V) bool) {
	c.mu.Lock()
	for key, idx := range c.index {
		if match(key, c.slots[idx].val) {
			delete(c.index, key)
			c.slots[idx] = boundedCacheSlot[K, V]{}
			c.visited[idx] = 0
			c.free = append(c.free, idx)
		}
	}
	c.mu.Unlock()
}

func (c *boundedCache[K, V]) clear() {
	c.mu.Lock()
	if len(c.index) > 0 {
		c.clears.Add(1)
	}
	clear(c.index)
	clear(c.slots)
	c.slots = c.slots[:0]
	c.visited = c.visited[:0]
	c.free = c.free[:0]
	c.hand = 0
	c.mu.Unlock()
}

func (c *boundedCache[K, V]) len() int {
	c.mu.RLock()
	n := len(c.index)
	c.mu.RUnlock()
	return n
}

func (c *boundedCache[K, V]) stats() CacheStats {
	c.mu.RLock()
	entries := len(c.index)
	c.mu.RUnlock()
	return CacheStats{
		Entries:       entries,
		Hits:          c.hits.Load(),
		Misses:        c.misses.Load(),
		Invalidations: c.clears.Load(),
	}
}
