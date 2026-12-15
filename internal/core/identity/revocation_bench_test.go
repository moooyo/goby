package identity

import (
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
)

func TestRevocationCacheRCUConcurrentRace(t *testing.T) {
	rc := NewRevocationCache()
	now := time.Now().UTC()
	var wg sync.WaitGroup

	// Concurrent writers updating user states, sessions, policies, and pruning.
	for w := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 400 {
				uid := int64((worker*100 + i) % 128 + 1)
				sid := int64((worker*200 + i) % 256 + 1)
				rc.ApplyUserAuthState(UserAuthState{
					UserID:        uid,
					AuthGen:       int64(i/10 + 1),
					PolicyVersion: int32(i/20 + 1),
					Disabled:      i%19 == 0,
				})
				rc.Record(RevocationEntry{
					Scope:     RevocationSession,
					TargetID:  sid,
					ExpiresAt: now.Add(time.Hour),
				})
				if i%50 == 0 {
					rc.PruneExpired(now)
				}
			}
		}(w)
	}

	// Concurrent lock-free readers checking tickets continuously.
	for r := range 8 {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			for i := range 2000 {
				uid := int64((reader*37 + i) % 128 + 1)
				sid := int64((reader*53 + i) % 256 + 1)
				_ = rc.CheckTicket(ticket.Claims{
					UserID:        uid,
					SessionID:     sid,
					AuthGen:       1,
					PolicyVersion: 1,
				}, now)
			}
		}(r)
	}
	wg.Wait()
}

func BenchmarkRevocationCacheParallelHotRead(b *testing.B) {
	rc := NewRevocationCache()
	now := time.Now().UTC()
	for i := int64(1); i <= 1024; i++ {
		rc.ApplyUserAuthState(UserAuthState{UserID: i, AuthGen: 2, PolicyVersion: 1})
	}
	claims := ticket.Claims{UserID: 42, SessionID: 99999, AuthGen: 2, PolicyVersion: 1}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := rc.CheckTicket(claims, now); err != nil {
				b.Fatalf("unexpected revoke: %v", err)
			}
		}
	})
}

func BenchmarkResolveTokenParallelHotRead(b *testing.B) {
	ctx := context.Background()
	svc := NewService(nil)
	defer svc.Close()

	now := time.Now().UTC()
	rawTok := "bench-hot-bearer-token-0123456789abcdef"
	sum := sha256.Sum256([]byte(rawTok))
	p := Principal{
		User: User{
			ID:               42,
			Username:         "bench-viewer",
			Role:             RoleUser,
			AuthGen:          1,
			PolicyVersion:    1,
			AllowedLibraries: []int64{1, 2, 3},
			BlockedTags:      []string{"nsfw"},
			UIPrefs:          map[string]any{"theme": "dark", "lang": "zh", "subtitle": "chs"},
		},
		SessionID:  777,
		Protocol:   "native",
		DeviceID:   "dev-1",
		ClientName: "Web",
	}
	svc.tokens.put(sum, newCachedSession(p, now.Add(time.Hour), now.Add(DefaultTokenCacheTTL), now))
	if _, err := svc.ResolveToken(ctx, rawTok); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := svc.ResolveToken(ctx, rawTok); err != nil {
				b.Fatalf("ResolveToken: %v", err)
			}
		}
	})
}
