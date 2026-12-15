package cache

import (
	"sync"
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
