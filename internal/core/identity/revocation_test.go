package identity

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

func TestRevocationCacheDenseAtomicChunkBoundariesAndMonotonicMerge(t *testing.T) {
	rc := NewRevocationCache()
	now := time.Now().UTC()

	// Span chunk boundaries: 1, 4095, 4096, 4097, 8192.
	ids := []int64{1, userChunkSize - 1, userChunkSize, userChunkSize + 1, userChunkSize * 2}
	for _, uid := range ids {
		rc.ApplyUserAuthState(UserAuthState{
			UserID:        uid,
			AuthGen:       2,
			PolicyVersion: 3,
			Disabled:      false,
		})
	}
	if got := rc.UserStateLen(); got != len(ids) {
		t.Fatalf("UserStateLen = %d, want %d", got, len(ids))
	}

	for _, uid := range ids {
		// Stale AuthGen rejected.
		if err := rc.CheckTicket(ticket.Claims{UserID: uid, AuthGen: 1, PolicyVersion: 3}, now); !errors.Is(err, ErrRevoked) {
			t.Fatalf("uid=%d stale AuthGen = %v, want ErrRevoked", uid, err)
		}
		// Stale PolicyVersion rejected.
		if err := rc.CheckTicket(ticket.Claims{UserID: uid, AuthGen: 2, PolicyVersion: 2}, now); !errors.Is(err, ErrRevoked) {
			t.Fatalf("uid=%d stale PolicyVersion = %v, want ErrRevoked", uid, err)
		}
		// Current claims accepted.
		if err := rc.CheckTicket(ticket.Claims{UserID: uid, AuthGen: 2, PolicyVersion: 3}, now); err != nil {
			t.Fatalf("uid=%d valid claims = %v, want nil", uid, err)
		}
	}

	// Same AuthGen latches Disabled=true and max PolicyVersion; older AuthGen ignored.
	rc.ApplyUserAuthState(UserAuthState{UserID: 4096, AuthGen: 2, PolicyVersion: 5, Disabled: true})
	rc.ApplyUserAuthState(UserAuthState{UserID: 4096, AuthGen: 2, PolicyVersion: 1, Disabled: false})
	rc.ApplyUserAuthState(UserAuthState{UserID: 4096, AuthGen: 1, PolicyVersion: 99, Disabled: false})
	if err := rc.CheckTicket(ticket.Claims{UserID: 4096, AuthGen: 2, PolicyVersion: 5}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("disabled user must be revoked, got %v", err)
	}

	// Higher AuthGen re-enables user cleanly.
	rc.ApplyUserAuthState(UserAuthState{UserID: 4096, AuthGen: 3, PolicyVersion: 5, Disabled: false})
	if err := rc.CheckTicket(ticket.Claims{UserID: 4096, AuthGen: 3, PolicyVersion: 5}, now); err != nil {
		t.Fatalf("re-enabled user at higher AuthGen = %v, want nil", err)
	}
	if got := rc.UserStateLen(); got != len(ids) {
		t.Fatalf("UserStateLen changed on updates = %d, want %d", got, len(ids))
	}
}

func TestRevocationCacheOverflowFallbackForHugeIDsAndGenerations(t *testing.T) {
	rc := NewRevocationCache()
	now := time.Now().UTC()

	// 1. UserID >= maxDenseUserID uses overflow map cleanly.
	hugeUID := int64(maxDenseUserID) + 42
	rc.ApplyUserAuthState(UserAuthState{UserID: hugeUID, AuthGen: 5, PolicyVersion: 2})
	if rc.UserStateLen() != 1 {
		t.Fatalf("UserStateLen = %d, want 1", rc.UserStateLen())
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: hugeUID, AuthGen: 4, PolicyVersion: 2}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("hugeUID stale authGen = %v, want ErrRevoked", err)
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: hugeUID, AuthGen: 5, PolicyVersion: 2}, now); err != nil {
		t.Fatalf("hugeUID valid claims = %v, want nil", err)
	}

	// 2. Dense user promoted to overflow when AuthGen exceeds 38-bit packed range.
	rc.ApplyUserAuthState(UserAuthState{UserID: 7, AuthGen: 2, PolicyVersion: 1})
	if rc.UserStateLen() != 2 {
		t.Fatalf("UserStateLen after dense user = %d, want 2", rc.UserStateLen())
	}
	hugeGen := maxPackedAuthGen + 100
	rc.ApplyUserAuthState(UserAuthState{UserID: 7, AuthGen: hugeGen, PolicyVersion: 3})
	if rc.UserStateLen() != 2 {
		t.Fatalf("UserStateLen must not double-count on overflow promotion: got %d, want 2", rc.UserStateLen())
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: 7, AuthGen: hugeGen - 1, PolicyVersion: 3}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("promoted user stale authGen = %v, want ErrRevoked", err)
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: 7, AuthGen: hugeGen, PolicyVersion: 3}, now); err != nil {
		t.Fatalf("promoted user valid claims = %v, want nil", err)
	}

	// 3. Explicit user & policy revocations for hugeUID work and prune cleanly.
	rc.Record(RevocationEntry{Scope: RevocationUser, TargetID: hugeUID, ExpiresAt: now.Add(time.Minute)})
	rc.Record(RevocationEntry{Scope: RevocationPolicy, TargetID: hugeUID, MinEpoch: 9, ExpiresAt: now.Add(time.Minute)})
	if rc.Len() != 2 {
		t.Fatalf("Len = %d, want 2", rc.Len())
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: hugeUID, AuthGen: 5, PolicyVersion: 2}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("hugeUID explicit user revocation failed: %v", err)
	}
	rc.ClearUser(hugeUID)
	if err := rc.CheckTicket(ticket.Claims{UserID: hugeUID, AuthGen: 5, PolicyVersion: 8}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("hugeUID policy revocation failed: %v", err)
	}
	if pruned := rc.PruneExpired(now.Add(2 * time.Minute)); pruned != 1 {
		t.Fatalf("PruneExpired = %d, want 1", pruned)
	}
	if rc.Len() != 0 {
		t.Fatalf("Len after prune = %d, want 0", rc.Len())
	}
}

func TestRevocationCacheZeroAllocsOnSteadyStateUserMutationsAndReads(t *testing.T) {
	rc := NewRevocationCache()
	now := time.Now().UTC()

	// Warm chunk 0 for 1000 users (simulating a populated cache where maps.Clone would be O(N)).
	for uid := int64(1); uid <= 1000; uid++ {
		rc.ApplyUserAuthState(UserAuthState{UserID: uid, AuthGen: 1, PolicyVersion: 1})
	}

	// Steady-state ApplyUserAuthState must perform ZERO allocations (no maps.Clone!).
	var gen int64 = 2
	writeAllocs := testing.AllocsPerRun(100, func() {
		gen++
		rc.ApplyUserAuthState(UserAuthState{UserID: 42, AuthGen: gen, PolicyVersion: 2})
	})
	if writeAllocs != 0 {
		t.Fatalf("steady-state ApplyUserAuthState allocs = %.1f, want 0 (zero maps.Clone)", writeAllocs)
	}

	// Hot CheckTicket must perform ZERO allocations.
	claims := ticket.Claims{UserID: 42, SessionID: 12345, AuthGen: gen, PolicyVersion: 2}
	readAllocs := testing.AllocsPerRun(100, func() {
		if err := rc.CheckTicket(claims, now); err != nil {
			t.Fatalf("unexpected revoke: %v", err)
		}
	})
	if readAllocs != 0 {
		t.Fatalf("hot CheckTicket allocs = %.1f, want 0", readAllocs)
	}
}

func TestRevocationCacheConcurrentAllOpsRace(t *testing.T) {
	rc := NewRevocationCache()
	now := time.Now().UTC()
	var wg sync.WaitGroup

	for w := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 300 {
				uid := int64((worker*1000 + i) % 5000 + 1) // spans 2 dense chunks
				sid := int64((worker*500 + i) % 512 + 1)
				rc.ApplyUserAuthState(UserAuthState{
					UserID:        uid,
					AuthGen:       int64(i/5 + 1),
					PolicyVersion: int32(i/10 + 1),
					Disabled:      i%17 == 0,
				})
				rc.Record(RevocationEntry{
					Scope:     RevocationUser,
					TargetID:  uid,
					ExpiresAt: now.Add(time.Duration(i) * time.Millisecond),
				})
				rc.Record(RevocationEntry{
					Scope:     RevocationPolicy,
					TargetID:  uid,
					MinEpoch:  int32(i/10 + 1),
					ExpiresAt: now.Add(time.Duration(i) * time.Millisecond),
				})
				rc.Record(RevocationEntry{
					Scope:     RevocationSession,
					TargetID:  sid,
					ExpiresAt: now.Add(time.Duration(i) * time.Millisecond),
				})
				if i%25 == 0 {
					rc.ClearUser(uid)
				}
				if i%40 == 0 {
					rc.ReconcileExplicitUsers(map[int64]struct{}{1: {}})
				}
				if i%50 == 0 {
					rc.PruneExpired(now.Add(100 * time.Millisecond))
				}
			}
		}(w)
	}

	for r := range 8 {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			for i := range 1500 {
				uid := int64((reader*97 + i) % 5000 + 1)
				sid := int64((reader*31 + i) % 512 + 1)
				_ = rc.CheckTicket(ticket.Claims{
					UserID:        uid,
					SessionID:     sid,
					AuthGen:       2,
					PolicyVersion: 2,
				}, now.Add(50*time.Millisecond))
			}
		}(r)
	}
	wg.Wait()
}

func TestRevocationCacheOverflowMigrationFromDensePreservesRevocationAndRaceFree(t *testing.T) {
	now := time.Now().UTC()

	// 1. Fresh cache (overflowCount == 0): user 42 starts disabled in dense slot,
	//    then migrates to overflow via PolicyVersion > maxPackedPolicyVersion.
	rc := NewRevocationCache()
	rc.ApplyUserAuthState(UserAuthState{
		UserID:        42,
		AuthGen:       2,
		PolicyVersion: 1,
		Disabled:      true,
	})
	if rc.overflowCount.Load() != 0 {
		t.Fatalf("expected overflowCount == 0 before migration, got %d", rc.overflowCount.Load())
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: 42, AuthGen: 2, PolicyVersion: 1}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("disabled dense user must be revoked, got %v", err)
	}

	overflowPolicy := maxPackedPolicyVersion + 5
	rc.ApplyUserAuthState(UserAuthState{
		UserID:        42,
		AuthGen:       2,
		PolicyVersion: overflowPolicy,
		Disabled:      false, // same AuthGen must keep Disabled=true monotonically
	})
	if rc.overflowCount.Load() != 1 {
		t.Fatalf("overflowCount after dense migration = %d, want 1", rc.overflowCount.Load())
	}
	if rc.UserStateLen() != 1 {
		t.Fatalf("UserStateLen after dense migration = %d, want 1", rc.UserStateLen())
	}
	if err := rc.CheckTicket(ticket.Claims{UserID: 42, AuthGen: 2, PolicyVersion: overflowPolicy}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("disabled user bypassed after PolicyVersion overflow migration: err=%v, want ErrRevoked", err)
	}

	// 2. Fresh cache (overflowCount == 0): stale AuthGen with overflow PolicyVersion
	//    triggers migration even when merge produces changed=false vs dense state.
	rcStale := NewRevocationCache()
	rcStale.ApplyUserAuthState(UserAuthState{
		UserID:        43,
		AuthGen:       10,
		PolicyVersion: 1,
		Disabled:      true,
	})
	rcStale.ApplyUserAuthState(UserAuthState{
		UserID:        43,
		AuthGen:       1,
		PolicyVersion: maxPackedPolicyVersion + 1,
		Disabled:      false,
	})
	if rcStale.overflowCount.Load() != 1 {
		t.Fatalf("rcStale overflowCount = %d, want 1", rcStale.overflowCount.Load())
	}
	if err := rcStale.CheckTicket(ticket.Claims{UserID: 43, AuthGen: 10, PolicyVersion: 1}, now); !errors.Is(err, ErrRevoked) {
		t.Fatalf("disabled user bypassed after stale-AuthGen overflow migration: err=%v, want ErrRevoked", err)
	}

	// 3. Concurrent lock-free readers must NEVER observe an intermediate bypass
	//    while dense slots migrate into overflowSnap under -race.
	for round := range 20 {
		rcRace := NewRevocationCache()
		uid := int64(100 + round)
		rcRace.ApplyUserAuthState(UserAuthState{
			UserID:        uid,
			AuthGen:       2,
			PolicyVersion: 1,
			Disabled:      true,
		})
		claims := ticket.Claims{UserID: uid, AuthGen: maxPackedAuthGen + 10, PolicyVersion: maxPackedPolicyVersion + 10}
		if err := rcRace.CheckTicket(claims, now); !errors.Is(err, ErrRevoked) {
			t.Fatalf("round %d initial CheckTicket = %v, want ErrRevoked", round, err)
		}

		stop := make(chan struct{})
		var (
			wg        sync.WaitGroup
			bypassErr error
			errOnce   sync.Once
		)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						if err := rcRace.CheckTicket(claims, now); !errors.Is(err, ErrRevoked) {
							errOnce.Do(func() { bypassErr = err })
							return
						}
					}
				}
			}()
		}

		// Concurrent dense updates racing with the overflow migration.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for g := int64(3); g <= 50; g++ {
				rcRace.ApplyUserAuthState(UserAuthState{
					UserID:        uid,
					AuthGen:       g,
					PolicyVersion: 1,
					Disabled:      true,
				})
			}
		}()

		rcRace.ApplyUserAuthState(UserAuthState{
			UserID:        uid,
			AuthGen:       maxPackedAuthGen + 10,
			PolicyVersion: maxPackedPolicyVersion + 10,
			Disabled:      true,
		})

		close(stop)
		wg.Wait()
		if bypassErr != nil {
			t.Fatalf("round %d concurrent reader observed bypass during overflow migration: got %v, want ErrRevoked", round, bypassErr)
		}
		if err := rcRace.CheckTicket(claims, now); !errors.Is(err, ErrRevoked) {
			t.Fatalf("round %d post-migration CheckTicket = %v, want ErrRevoked", round, err)
		}
	}
}
