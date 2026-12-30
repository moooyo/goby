package storage

import (
	"container/list"
	"sync"
)

const (
	// DefaultHeadWindowCacheBytes bounds total RAM held by HeadWindowCache (32 MiB
	// = 512 files × 64 KiB head windows) so Phase 1 scans overlap cleanly with
	// per-batch Phase 2 AssetLocalIngestSweeper wakes.
	DefaultHeadWindowCacheBytes = 32 << 20
	// MaxHeadWindowEntryBytes caps a single cached file head prefix at 64 KiB.
	MaxHeadWindowEntryBytes = 64 << 10
)

// HeadWindowKey identifies an immutable file head snapshot by library, path,
// exact size, and modification timestamp so modified files never reuse stale bytes.
type HeadWindowKey struct {
	LibraryID int64
	RelPath   string
	Size      int64
	MtimeNS   int64
}

type headWindowEntry struct {
	key  HeadWindowKey
	data []byte
}

// HeadWindowCache is a bounded FIFO one-shot cache passing Phase 1 fingerprint
// head windows (<= 64 KiB) to Phase 2 container probing without re-reading the
// first 64 KiB from NAS/S3/WebDAV.
type HeadWindowCache struct {
	maxBytes int

	mu         sync.Mutex
	entries    map[HeadWindowKey]*list.Element
	order      *list.List
	totalBytes int
}

// NewHeadWindowCache constructs a bounded HeadWindowCache. When maxBytes <= 0,
// DefaultHeadWindowCacheBytes (16 MiB) is used.
func NewHeadWindowCache(maxBytes int) *HeadWindowCache {
	if maxBytes <= 0 {
		maxBytes = DefaultHeadWindowCacheBytes
	}
	return &HeadWindowCache{
		maxBytes: maxBytes,
		entries:  make(map[HeadWindowKey]*list.Element),
		order:    list.New(),
	}
}

// Put stores a copy-owned head prefix slice for key, evicting oldest entries if
// needed to stay within maxBytes. Empty or oversized slices are ignored.
func (c *HeadWindowCache) Put(key HeadWindowKey, data []byte) {
	if c == nil || len(data) == 0 || len(data) > MaxHeadWindowEntryBytes || key.RelPath == "" || key.Size <= 0 {
		return
	}
	if len(data) > c.maxBytes {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if existing, ok := c.entries[key]; ok {
		prev := existing.Value.(*headWindowEntry)
		c.totalBytes -= len(prev.data)
		prev.data = data
		c.totalBytes += len(data)
		c.order.MoveToBack(existing)
	} else {
		elem := c.order.PushBack(&headWindowEntry{key: key, data: data})
		c.entries[key] = elem
		c.totalBytes += len(data)
	}

	for c.totalBytes > c.maxBytes && c.order.Len() > 0 {
		front := c.order.Front()
		c.order.Remove(front)
		ev := front.Value.(*headWindowEntry)
		delete(c.entries, ev.key)
		c.totalBytes -= len(ev.data)
	}
}

// Take atomically pops and returns the cached head window for key so RAM is
// reclaimed immediately once Phase 2 consumes it.
func (c *HeadWindowCache) Take(key HeadWindowKey) ([]byte, bool) {
	if c == nil || key.RelPath == "" || key.Size <= 0 {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.Remove(elem)
	delete(c.entries, key)
	ent := elem.Value.(*headWindowEntry)
	c.totalBytes -= len(ent.data)
	return ent.data, true
}

// Len returns the number of currently cached head windows.
func (c *HeadWindowCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
