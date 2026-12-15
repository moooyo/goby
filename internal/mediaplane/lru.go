package mediaplane

import (
	"container/list"
	"sync"
)

type lruNode[K comparable, V any] struct {
	key   K
	value V
	size  int64
}

// entryLRU is a thread-safe, entry-count-bounded LRU cache.
type entryLRU[K comparable, V any] struct {
	mu      sync.Mutex
	maxEnts int
	items   map[K]*list.Element
	order   *list.List
}

func newEntryLRU[K comparable, V any](maxEntries int) *entryLRU[K, V] {
	if maxEntries < 1 {
		maxEntries = 1
	}
	return &entryLRU[K, V]{
		maxEnts: maxEntries,
		items:   make(map[K]*list.Element, min(maxEntries, 64)),
		order:   list.New(),
	}
}

func (c *entryLRU[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*lruNode[K, V]).value, true
}

func (c *entryLRU[K, V]) Put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*lruNode[K, V]).value = value
		c.order.MoveToFront(el)
		return
	}
	el := c.order.PushFront(&lruNode[K, V]{key: key, value: value})
	c.items[key] = el
	for c.order.Len() > c.maxEnts {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		delete(c.items, back.Value.(*lruNode[K, V]).key)
	}
}

// byteLRU is a thread-safe LRU cache bounded by entry count and total byte weight.
type byteLRU[K comparable, V any] struct {
	mu             sync.Mutex
	maxEntries     int
	maxBytes       int64
	keepAtLeastOne bool
	curBytes       int64
	items          map[K]*list.Element
	order          *list.List
}

func newByteLRU[K comparable, V any](maxEntries int, maxBytes int64, keepAtLeastOne bool) *byteLRU[K, V] {
	if maxEntries < 1 {
		maxEntries = 1
	}
	return &byteLRU[K, V]{
		maxEntries:     maxEntries,
		maxBytes:       maxBytes,
		keepAtLeastOne: keepAtLeastOne,
		items:          make(map[K]*list.Element, min(maxEntries, 64)),
		order:          list.New(),
	}
}

func (c *byteLRU[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		var zero V
		return zero, false
	}
	c.order.MoveToFront(el)
	return el.Value.(*lruNode[K, V]).value, true
}

func (c *byteLRU[K, V]) Put(key K, value V, sizeBytes int64) {
	if sizeBytes < 0 {
		sizeBytes = 0
	}
	if !c.keepAtLeastOne && c.maxBytes > 0 && sizeBytes > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		node := el.Value.(*lruNode[K, V])
		c.curBytes -= node.size
		node.value = value
		node.size = sizeBytes
		c.curBytes += sizeBytes
		c.order.MoveToFront(el)
	} else {
		el := c.order.PushFront(&lruNode[K, V]{key: key, value: value, size: sizeBytes})
		c.items[key] = el
		c.curBytes += sizeBytes
	}
	minEntries := 0
	if c.keepAtLeastOne {
		minEntries = 1
	}
	for (c.order.Len() > c.maxEntries || (c.maxBytes > 0 && c.curBytes > c.maxBytes)) && c.order.Len() > minEntries {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.order.Remove(back)
		node := back.Value.(*lruNode[K, V])
		delete(c.items, node.key)
		c.curBytes -= node.size
	}
}

func (c *byteLRU[K, V]) UsedBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.curBytes
}
