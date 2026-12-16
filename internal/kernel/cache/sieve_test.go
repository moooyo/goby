package cache

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestShardedSIEVEBasicAndEviction(t *testing.T) {
	c := NewShardedSIEVE[int, string](1, 3, func(k int) uint64 { return uint64(k) })
	c.Put(1, "a", 0)
	c.Put(2, "b", 0)
	c.Put(3, "c", 0)
	if c.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", c.Len())
	}

	// Mark key 1 as visited so SIEVE skips 1 and evicts unvisited key 2.
	if v, ok := c.Get(1, 0); !ok || v != "a" {
		t.Fatalf("Get(1) = (%q, %v), want (a, true)", v, ok)
	}
	c.Put(4, "d", 0)
	if c.Len() != 3 {
		t.Fatalf("Len() after eviction = %d, want 3", c.Len())
	}
	if _, ok := c.Get(2, 0); ok {
		t.Fatal("expected unvisited key 2 to be evicted")
	}
	if v, ok := c.Get(1, 0); !ok || v != "a" {
		t.Fatalf("expected hot key 1 to survive, got (%q, %v)", v, ok)
	}
	if v, ok := c.Get(4, 0); !ok || v != "d" {
		t.Fatalf("Get(4) = (%q, %v), want (d, true)", v, ok)
	}
}

func TestShardedSIEVETTLAndDeleteIf(t *testing.T) {
	c := NewShardedSIEVE[int, int](4, 32, nil)
	base := time.Unix(1_700_000_000, 0)
	c.PutWithTTL(10, 100, base, 5*time.Second)
	c.PutWithTTL(20, 200, base, 60*time.Second)

	if v, ok := c.Get(10, base.Add(4*time.Second).UnixNano()); !ok || v != 100 {
		t.Fatalf("expected key 10 valid before TTL, got (%d, %v)", v, ok)
	}
	if _, ok := c.Get(10, base.Add(5*time.Second).UnixNano()); ok {
		t.Fatal("expected key 10 expired at TTL")
	}

	removed := c.DeleteIf(func(k, v int) bool { return v >= 200 })
	if removed != 1 {
		t.Fatalf("DeleteIf removed = %d, want 1", removed)
	}
	if _, ok := c.Get(20, base.UnixNano()); ok {
		t.Fatal("expected key 20 deleted")
	}
	c.Clear()
	if c.Len() != 0 {
		t.Fatalf("Len() after Clear = %d, want 0", c.Len())
	}
}

func TestShardedSIEVEConcurrentRace(t *testing.T) {
	c := NewShardedSIEVE[int64, int64](16, 256, func(k int64) uint64 { return uint64(k) * 0x9e3779b97f4a7c15 })
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 2000 {
				k := int64((worker*31 + i) % 300)
				if i%7 == 0 {
					c.Put(k, k*2, 0)
				} else if i%29 == 0 {
					c.Delete(k)
				} else {
					c.Get(k, 0)
				}
			}
		}(g)
	}
	wg.Wait()
	if c.Len() > c.Cap() {
		t.Fatalf("Len %d exceeded Cap %d", c.Len(), c.Cap())
	}
}

func TestWeightedShardedSIEVEGlobalByteBudgetAndSecondChance(t *testing.T) {
	var evictedKeys []int
	c := NewWeightedShardedSIEVE(WeightedConfig[int, []byte]{
		ShardCount: 16,
		MaxBytes:   128,
		Hash:       func(k int) uint64 { return uint64(k) },
		Weight:     func(v []byte) int64 { return int64(len(v)) },
		OnRemove: func(k int, _ []byte, evicted bool) {
			if evicted {
				evictedKeys = append(evictedKeys, k)
			}
		},
	})

	// Keys 0, 1, 2 hash to distinct shards (0, 1, 2).
	c.Put(0, make([]byte, 64), 0)
	c.Put(1, make([]byte, 64), 0)
	// Visit key 0 so it gets a second chance across shards, evicting unvisited key 1.
	if _, ok := c.Get(0, 0); !ok {
		t.Fatal("expected key 0 hit")
	}
	c.Put(2, make([]byte, 64), 0)

	if c.UsedBytes() != 128 || c.Len() != 2 || c.Evictions() != 1 {
		t.Fatalf("unexpected stats: used=%d len=%d evictions=%d", c.UsedBytes(), c.Len(), c.Evictions())
	}
	if _, ok := c.Peek(1, 0); ok {
		t.Fatal("expected unvisited key 1 to be evicted across shards")
	}
	if _, ok := c.Peek(0, 0); !ok {
		t.Fatal("expected visited key 0 to survive across shards")
	}
	if len(evictedKeys) != 1 || evictedKeys[0] != 1 {
		t.Fatalf("OnRemove evicted keys = %v, want [1]", evictedKeys)
	}

	// Oversized entry rejected when KeepAtLeastOne is false.
	if c.PutEntry(99, make([]byte, 256), 0) {
		t.Fatal("expected oversized entry to be rejected")
	}
	if c.UsedBytes() != 128 {
		t.Fatalf("UsedBytes changed after rejected put: %d", c.UsedBytes())
	}
}

func TestWeightedShardedSIEVEKeepAtLeastOneAndMaxEntries(t *testing.T) {
	c := NewWeightedShardedSIEVE(WeightedConfig[int, []byte]{
		ShardCount:     8,
		MaxEntries:     3,
		MaxBytes:       100,
		KeepAtLeastOne: true,
		Weight:         func(v []byte) int64 { return int64(len(v)) },
	})

	for i := range 5 {
		c.Put(i, make([]byte, 20), 0)
	}
	if c.Len() != 3 || c.UsedBytes() != 60 {
		t.Fatalf("MaxEntries bound failed: len=%d used=%d", c.Len(), c.UsedBytes())
	}

	// Single oversized entry allowed when KeepAtLeastOne=true (evicts existing items).
	if !c.PutEntry(999, make([]byte, 250), 0) {
		t.Fatal("expected oversized entry admitted with KeepAtLeastOne=true")
	}
	if c.Len() != 1 || c.UsedBytes() != 250 {
		t.Fatalf("after oversized put: len=%d used=%d", c.Len(), c.UsedBytes())
	}
	if _, ok := c.Get(999, 0); !ok {
		t.Fatal("expected oversized key 999 present")
	}
}

func TestWeightedShardedSIEVEProtectedScanResistance(t *testing.T) {
	const (
		pageSize = int64(64)
		maxBytes = 32 * pageSize // 32 pages
		protCap  = 24 * pageSize // 24 pages protected
		hotPages = 16
	)
	c := NewWeightedShardedSIEVE(WeightedConfig[int, []byte]{
		ShardCount:        64,
		MaxBytes:          maxBytes,
		ProtectedMaxBytes: protCap,
		Hash:              func(k int) uint64 { return uint64(k) * 0x9e3779b97f4a7c15 },
		Weight:            func(v []byte) int64 { return int64(len(v)) },
	})

	// Insert and promote 16 hot pages.
	for i := range hotPages {
		c.Put(i, make([]byte, pageSize), 0)
	}
	for i := range hotPages {
		if _, ok := c.Get(i, 0); !ok {
			t.Fatalf("hot page %d missing", i)
		}
	}
	if got := c.ProtectedBytes(); got != hotPages*pageSize {
		t.Fatalf("ProtectedBytes = %d, want %d", got, hotPages*pageSize)
	}

	// Flood with 200 cold one-shot pages (>6x cache capacity), plus no-visit GetTouch reads.
	for i := 1000; i < 1200; i++ {
		c.Put(i, make([]byte, pageSize), 0)
		_, _ = c.GetTouch(i, 0, func([]byte) bool { return false })
	}

	// All 16 hot pages must still be resident and protected!
	for i := range hotPages {
		if _, ok := c.Peek(i, 0); !ok {
			t.Fatalf("hot page %d was evicted by cold scan", i)
		}
	}
	if c.UsedBytes() > maxBytes {
		t.Fatalf("UsedBytes %d exceeded maxBytes %d", c.UsedBytes(), maxBytes)
	}
	if c.ProtectedBytes() < hotPages*pageSize {
		t.Fatalf("ProtectedBytes %d dropped below %d", c.ProtectedBytes(), hotPages*pageSize)
	}

	// Promoting 20 new hot pages must demote old protected entries to respect protCap.
	for i := 2000; i < 2020; i++ {
		c.Put(i, make([]byte, pageSize), 0)
		_, _ = c.Get(i, 0)
	}
	if got := c.ProtectedBytes(); got > protCap {
		t.Fatalf("ProtectedBytes %d exceeded ProtectedMaxBytes %d", got, protCap)
	}
}

func TestWeightedShardedSIEVEConcurrentRace(t *testing.T) {
	const maxBytes = int64(64 << 10)
	var removed atomic.Int64
	c := NewWeightedShardedSIEVE(WeightedConfig[int64, []byte]{
		ShardCount:        64,
		MaxBytes:          maxBytes,
		ProtectedMaxBytes: (maxBytes * 3) / 4,
		Hash:              func(k int64) uint64 { return uint64(k) * 0x9e3779b97f4a7c15 },
		Weight:            func(v []byte) int64 { return int64(len(v)) },
		OnRemove: func(_ int64, _ []byte, _ bool) {
			removed.Add(1)
		},
	})

	var wg sync.WaitGroup
	for g := range 12 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			payload := make([]byte, 1024)
			for i := range 1500 {
				k := int64((worker*19 + i) % 180)
				switch {
				case i%5 == 0:
					c.Put(k, payload, 0)
				case i%31 == 0:
					c.Delete(k)
				case i%47 == 0:
					_, _ = c.GetTouch(k, 0, func([]byte) bool { return i%2 == 0 })
				default:
					_, _ = c.Get(k, 0)
				}
				if used := c.UsedBytes(); used > maxBytes {
					t.Errorf("UsedBytes %d exceeded maxBytes %d", used, maxBytes)
				}
			}
		}(g)
	}
	wg.Wait()

	c.Clear()
	if c.Len() != 0 || c.UsedBytes() != 0 || c.ProtectedBytes() != 0 {
		t.Fatalf("after Clear: len=%d used=%d prot=%d", c.Len(), c.UsedBytes(), c.ProtectedBytes())
	}
	if removed.Load() == 0 {
		t.Fatal("expected OnRemove callbacks to fire")
	}
}

func BenchmarkShardedSIEVEParallelHotRead(b *testing.B) {
	c := NewShardedSIEVE[int64, int64](64, 4096, func(k int64) uint64 { return uint64(k) * 0x9e3779b97f4a7c15 })
	for i := int64(0); i < 1024; i++ {
		c.Put(i, i, 0)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			// All goroutines hit the exact same popular key (worst case for mutex LRU).
			_, _ = c.Get(42, 0)
		}
	})
}

func BenchmarkWeightedShardedSIEVEParallelHotRead(b *testing.B) {
	c := NewWeightedShardedSIEVE(WeightedConfig[int64, []byte]{
		ShardCount:        64,
		MaxBytes:          64 << 20,
		ProtectedMaxBytes: 48 << 20,
		Hash:              func(k int64) uint64 { return uint64(k) * 0x9e3779b97f4a7c15 },
		Weight:            func(v []byte) int64 { return int64(len(v)) },
	})
	page := make([]byte, 64<<10)
	for i := int64(0); i < 256; i++ {
		c.Put(i, page, 0)
	}
	_, _ = c.Get(42, 0)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, _ = c.Get(42, 0)
		}
	})
}
