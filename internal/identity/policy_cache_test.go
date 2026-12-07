package identity

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func TestParseRuntimePolicyCacheIsolationAndLockout(t *testing.T) {
	rating := 12
	p := DefaultManagedPolicy()
	p.EnabledFolders = []string{"lib-1", "lib-2"}
	p.MaxParentalRating = &rating
	p.AccessSchedules = []AccessSchedule{{DayOfWeek: "Weekday", StartHour: 8, EndHour: 22}}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}

	first, locked1, err := parseRuntimePolicyCached(raw)
	if err != nil || locked1 {
		t.Fatalf("first parse failed: locked=%v err=%v", locked1, err)
	}
	// Mutate every slice and pointer on the returned value; the cache must stay isolated.
	first.EnabledFolders[0] = "tampered"
	*first.MaxParentalRating = 99
	first.AccessSchedules[0].DayOfWeek = "Sunday"

	second, locked2, err := parseRuntimePolicyCached(raw)
	if err != nil || locked2 {
		t.Fatalf("second parse failed: locked=%v err=%v", locked2, err)
	}
	if second.EnabledFolders[0] != "lib-1" || *second.MaxParentalRating != 12 || second.AccessSchedules[0].DayOfWeek != "Weekday" {
		t.Fatalf("cache was mutated by caller: folders=%v rating=%d sched=%v", second.EnabledFolders, *second.MaxParentalRating, second.AccessSchedules)
	}

	// Changing LockedOutDate changes raw bytes and must immediately reflect lockedOut=true.
	lockedRaw := json.RawMessage(`{"EnableMediaPlayback":true,"LockedOutDate":1700000000}`)
	_, locked3, err := parseRuntimePolicyCached(lockedRaw)
	if err != nil || !locked3 {
		t.Fatalf("expected lockedOut=true for nonzero LockedOutDate, got locked=%v err=%v", locked3, err)
	}

	// Empty object fast path must return clean independent defaults.
	def1, locked4, err := parseRuntimePolicyCached(json.RawMessage(`{}`))
	if err != nil || locked4 || !def1.EnableMediaPlayback || !def1.EnableAllFolders {
		t.Fatalf("unexpected default fast path result: %+v locked=%v err=%v", def1, locked4, err)
	}
}

func TestRuntimePolicyBoundedCacheNoCliffEvictionAndSecondChance(t *testing.T) {
	c := newRuntimePolicyBoundedCache(8)
	policy := DefaultManagedPolicy()

	for i := range 8 {
		c.put(fmt.Sprintf(`{"AutoRemoteQuality":%d}`, i), cachedRuntimePolicy{policy: policy})
	}
	if got := c.len(); got != 8 {
		t.Fatalf("len after fill = %d, want 8", got)
	}

	hotKey := []byte(`{"AutoRemoteQuality":0}`)
	if _, hit := c.getBytes(hotKey); !hit {
		t.Fatal("expected hit on hotKey")
	}

	// Insert 2 new entries: cache must stay at exact cap 8 (no cliff clear),
	// and hotKey must survive eviction via Clock second chance.
	c.put(`{"AutoRemoteQuality":8}`, cachedRuntimePolicy{policy: policy})
	c.put(`{"AutoRemoteQuality":9}`, cachedRuntimePolicy{policy: policy})

	if got := c.len(); got != 8 {
		t.Fatalf("len after eviction = %d, want exact cap 8", got)
	}
	if _, hit := c.getBytes(hotKey); !hit {
		t.Fatal("hotKey should survive single-step Clock eviction")
	}
	if _, hit := c.getBytes([]byte(`{"AutoRemoteQuality":1}`)); hit {
		t.Fatal("cold key 1 should have been evicted")
	}
}

func TestRuntimePolicyBoundedCacheZeroAllocHit(t *testing.T) {
	c := newRuntimePolicyBoundedCache(16)
	raw := []byte(`{"EnableMediaPlayback":true,"AutoRemoteQuality":1000}`)
	c.put(string(raw), cachedRuntimePolicy{policy: DefaultManagedPolicy()})
	// Prime visited bit so steady-state hit takes read path.
	if _, hit := c.getBytes(raw); !hit {
		t.Fatal("expected hit")
	}
	allocs := testing.AllocsPerRun(200, func() {
		_, hit := c.getBytes(raw)
		if !hit {
			t.Fatal("expected hit")
		}
	})
	if allocs != 0 {
		t.Fatalf("getBytes allocated %.2f allocs/op on hit, want 0", allocs)
	}
}

func TestParseRuntimePolicyWithLockoutCacheConcurrencyAndBounds(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 80 {
				raw := json.RawMessage(fmt.Sprintf(`{"EnableMediaPlayback":true,"AutoRemoteQuality":%d}`, id*100+i))
				p, locked, err := ParseRuntimePolicyWithLockout(raw)
				if err != nil || locked || !p.EnableMediaPlayback || p.AutoRemoteQuality != id*100+i {
					t.Errorf("ParseRuntimePolicyWithLockout failed: p=%+v locked=%v err=%v", p, locked, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if got := runtimePolicyCache.len(); got > runtimePolicyCacheMaxEntries {
		t.Fatalf("runtimePolicyCache len = %d > max %d", got, runtimePolicyCacheMaxEntries)
	}
}
