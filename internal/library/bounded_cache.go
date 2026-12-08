package library

import "github.com/moooyo/goby/internal/cachebus"

// boundedCache is a zero-value-ready, concurrency-safe bounded map using Clock
// (second-chance) eviction backed by cachebus.ClockCache.
type boundedCache[K comparable, V any] struct {
	inner cachebus.ClockCache[K, V]
}

func (c *boundedCache[K, V]) get(key K) (V, bool) {
	return c.inner.Get(key)
}

func (c *boundedCache[K, V]) put(limit int, key K, val V) {
	c.inner.Put(limit, key, val)
}

func (c *boundedCache[K, V]) delete(key K) {
	c.inner.Delete(key)
}

func (c *boundedCache[K, V]) deleteFunc(match func(K, V) bool) {
	c.inner.DeleteFunc(match)
}

func (c *boundedCache[K, V]) clear() {
	c.inner.Clear()
}

func (c *boundedCache[K, V]) len() int {
	return c.inner.Len()
}

func (c *boundedCache[K, V]) stats() CacheStats {
	return c.inner.Stats()
}
