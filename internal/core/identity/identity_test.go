package identity

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func newTestSigner(t *testing.T) *ticket.Signer {
	t.Helper()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return signer
}

func TestUserCreateListAndBcryptAuthenticateResolve(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 10, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 30, "", "mixed", "")
	repo := NewPGRepository(pool)
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	rating := int16(13)
	alice, err := svc.CreateUser(ctx, CreateUserInput{
		Username:          "alice",
		Password:          "s3cr3t-pass!",
		Role:              RoleUser,
		MaxParentalRating: &rating,
		BlockedTags:       []string{" Spoiler ", "HORROR", "horror", ""},
		MaxBitrateBPS:     8_000_000,
		MaxActiveSessions: 2,
		AllowDownload:     true,
		UIPrefs:           map[string]any{"theme": "dark", "show_in_picker": false},
		AllowedLibraries:  []int64{30, 10, 10},
	})
	if err != nil {
		t.Fatalf("CreateUser(alice): %v", err)
	}
	if alice.ID <= 0 || alice.PolicyVersion != 1 {
		t.Fatalf("unexpected user metadata: id=%d policy_version=%d", alice.ID, alice.PolicyVersion)
	}
	if !alice.AllowTranscode || !alice.AllowDownload {
		t.Fatalf("expected AllowTranscode=true AllowDownload=true, got %v/%v", alice.AllowTranscode, alice.AllowDownload)
	}
	if alice.PasswordHash == "" || alice.PasswordHash == "s3cr3t-pass!" {
		t.Fatalf("password must be bcrypt hashed")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(alice.PasswordHash), []byte("s3cr3t-pass!")); err != nil {
		t.Fatalf("stored hash is not valid bcrypt: %v", err)
	}
	if !slices.Equal(alice.AllowedLibraries, []int64{10, 30}) {
		t.Fatalf("AllowedLibraries = %v, want [10 30]", alice.AllowedLibraries)
	}
	if !slices.Equal(alice.BlockedTags, []string{"horror", "spoiler"}) {
		t.Fatalf("BlockedTags = %v, want [horror spoiler]", alice.BlockedTags)
	}
	if !alice.CanAccessLibrary(10) || alice.CanAccessLibrary(20) {
		t.Fatalf("unexpected CanAccessLibrary behavior for regular user")
	}

	// Duplicate username must return ErrConflict.
	if _, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "alice",
		Password: "other-password",
		Role:     RoleUser,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate CreateUser err = %v, want ErrConflict", err)
	}

	admin, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     RoleAdmin,
	})
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	if !admin.IsAdmin() || !admin.CanAccessLibrary(999) {
		t.Fatalf("admin should have unrestricted library access")
	}

	got, err := svc.GetUser(ctx, alice.ID)
	if err != nil || got.Username != "alice" {
		t.Fatalf("GetUser = (%+v, %v)", got, err)
	}
	users, err := svc.ListUsers(ctx)
	if err != nil || len(users) != 2 || users[0].ID != alice.ID || users[1].ID != admin.ID {
		t.Fatalf("ListUsers = (%d users, %v)", len(users), err)
	}

	// Wrong password and unknown user both return ErrUnauthorized.
	if _, _, err := svc.Authenticate(ctx, "alice", "wrong", "Web", "dev-1", "native", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong password err = %v, want ErrUnauthorized", err)
	}
	if _, _, err := svc.Authenticate(ctx, "ghost", "pass", "Web", "dev-1", "native", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unknown user err = %v, want ErrUnauthorized", err)
	}

	// Valid bcrypt login and token resolution.
	rawTok1, principal1, err := svc.Authenticate(ctx, "alice", "s3cr3t-pass!", "Goby Web", "dev-web-1", "native", 2*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate #1: %v", err)
	}
	if rawTok1 == "" || principal1.SessionID <= 0 || principal1.User.ID != alice.ID || principal1.Protocol != "native" {
		t.Fatalf("unexpected principal1: tok=%q principal=%+v", rawTok1, principal1)
	}
	if strings.Contains(rawTok1, "=") {
		t.Fatalf("expected unpadded URL-safe token, got %q", rawTok1)
	}

	resolved, err := svc.ResolveToken(ctx, rawTok1)
	if err != nil {
		t.Fatalf("ResolveToken: %v", err)
	}
	if resolved.User.ID != alice.ID || resolved.SessionID != principal1.SessionID || resolved.DeviceID != "dev-web-1" {
		t.Fatalf("resolved principal mismatch: %+v", resolved)
	}
	if _, err := svc.ResolveToken(ctx, "invalid-token"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("invalid token err = %v, want ErrUnauthorized", err)
	}

	// MaxActiveSessions=2 governs concurrent live playback streams (enforced at
	// playback start), NOT long-lived login tokens — logging in on a 3rd device succeeds.
	_, principal2, err := svc.Authenticate(ctx, "alice", "s3cr3t-pass!", "Apple TV", "dev-tv-1", "emby", 2*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate #2: %v", err)
	}
	rawTok3, _, err := svc.Authenticate(ctx, "alice", "s3cr3t-pass!", "iPhone", "dev-ios-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate #3 should not be blocked by MaxActiveSessions: %v", err)
	}

	// Revoking session 2 works cleanly.
	if err := svc.RevokeSession(ctx, principal2.SessionID); err != nil {
		t.Fatalf("RevokeSession #2: %v", err)
	}

	// Advancing past session 3 expiry causes ResolveToken to reject it while session 1 stays valid.
	advance(90 * time.Minute)
	if _, err := svc.ResolveToken(ctx, rawTok3); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expired token err = %v, want ErrUnauthorized", err)
	}
	if _, err := svc.ResolveToken(ctx, rawTok1); err != nil {
		t.Fatalf("still-valid token rejected: %v", err)
	}
}

func TestSessionRevocationPropagatesAcrossNodesViaBus(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := NewPGRepository(pgtest.Open(t))

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "bob",
		Password: "password123",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	tokA, pA, err := nodeA.Authenticate(ctx, "bob", "password123", "Infuse", "dev-a", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate A: %v", err)
	}
	tokB, pB, err := nodeA.Authenticate(ctx, "bob", "password123", "Web", "dev-b", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate B: %v", err)
	}

	signer := newTestSigner(t)
	reqPath := "/media/assets/77/stream.m3u8"
	ticketStrA, _, err := signer.Sign(ticket.Claims{
		UserID:        user.ID,
		SessionID:     pA.SessionID,
		AssetID:       77,
		MediaRevision: 1,
		PolicyVersion: user.PolicyVersion,
		AllowedPrefix: "/media/assets/77/",
	}, now, 10*time.Minute)
	if err != nil {
		t.Fatalf("Sign A: %v", err)
	}
	ticketStrB, _, err := signer.Sign(ticket.Claims{
		UserID:        user.ID,
		SessionID:     pB.SessionID,
		AssetID:       77,
		MediaRevision: 1,
		PolicyVersion: user.PolicyVersion,
		AllowedPrefix: "/media/assets/77/",
	}, now, 10*time.Minute)
	if err != nil {
		t.Fatalf("Sign B: %v", err)
	}

	claimsA, err := signer.VerifyPath(ticketStrA, reqPath, now)
	if err != nil {
		t.Fatalf("VerifyPath A: %v", err)
	}
	claimsB, err := signer.VerifyPath(ticketStrB, reqPath, now)
	if err != nil {
		t.Fatalf("VerifyPath B: %v", err)
	}

	if nodeB.RevocationCache().IsTicketRevoked(claimsA, now) {
		t.Fatalf("expected claimsA active before revocation")
	}
	if nodeB.RevocationCache().IsTicketRevoked(claimsB, now) {
		t.Fatalf("expected claimsB active before revocation")
	}

	// Revoke session A on Node A -> Node B's RevocationCache immediately rejects claimsA.
	if err := nodeA.RevokeSession(ctx, pA.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if !nodeB.RevocationCache().IsTicketRevoked(claimsA, now) {
		t.Fatalf("peer node B failed to reject revoked session ticket")
	}
	if nodeB.RevocationCache().IsTicketRevoked(claimsB, now) {
		t.Fatalf("peer node B incorrectly rejected unrelated session B ticket")
	}
	if _, err := nodeB.ResolveToken(ctx, tokA); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked bearer token A err = %v, want ErrUnauthorized", err)
	}
	if _, err := nodeB.ResolveToken(ctx, tokB); err != nil {
		t.Fatalf("active bearer token B rejected: %v", err)
	}
}

func TestPolicyVersionBumpRevokesStaleTicketsAndAcceptsFreshTickets(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 2, "", "mixed", "")
	repo := NewPGRepository(pool)

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username:         "carol",
		Password:         "secret",
		Role:             RoleUser,
		AllowedLibraries: []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	_, principal, err := nodeA.Authenticate(ctx, "carol", "secret", "Web", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	staleClaims := ticket.Claims{
		UserID:        user.ID,
		SessionID:     principal.SessionID,
		AssetID:       501,
		MediaRevision: 1,
		PolicyVersion: 1,
		AllowedPrefix: "/media/assets/501/",
	}
	if nodeB.RevocationCache().IsTicketRevoked(staleClaims, now) {
		t.Fatalf("staleClaims should not be revoked before policy update")
	}

	newBitrate := int64(4_000_000)
	allowTranscode := false
	newLibs := []int64{1}
	updated, err := nodeA.UpdateUserPolicy(ctx, user.ID, PolicyUpdate{
		MaxBitrateBPS:    &newBitrate,
		AllowTranscode:   &allowTranscode,
		AllowedLibraries: &newLibs,
		UIPrefs:          map[string]any{"subtitle_lang": "en"},
	})
	if err != nil {
		t.Fatalf("UpdateUserPolicy: %v", err)
	}
	if updated.PolicyVersion != 2 {
		t.Fatalf("PolicyVersion = %d, want 2", updated.PolicyVersion)
	}
	if updated.MaxBitrateBPS != newBitrate || updated.AllowTranscode != false {
		t.Fatalf("policy fields not updated: %+v", updated)
	}
	if !slices.Equal(updated.AllowedLibraries, []int64{1}) {
		t.Fatalf("AllowedLibraries = %v, want [1]", updated.AllowedLibraries)
	}

	// Node B immediately rejects stale policy_version=1 ticket while accepting fresh policy_version=2 ticket.
	if !nodeB.RevocationCache().IsTicketRevoked(staleClaims, now) {
		t.Fatalf("expected stale policy_version=1 ticket to be revoked on peer node B")
	}
	freshClaims := staleClaims
	freshClaims.PolicyVersion = updated.PolicyVersion
	if nodeB.RevocationCache().IsTicketRevoked(freshClaims, now) {
		t.Fatalf("expected fresh policy_version=2 ticket to be accepted on peer node B")
	}

	// Out-of-order lower epoch broadcast must not downgrade MinEpoch.
	nodeB.RevocationCache().Record(RevocationEntry{
		Scope:     RevocationPolicy,
		TargetID:  user.ID,
		MinEpoch:  1,
		ExpiresAt: now.Add(time.Hour),
	})
	if !nodeB.RevocationCache().IsTicketRevoked(staleClaims, now) {
		t.Fatalf("out-of-order lower MinEpoch downgraded active policy revocation")
	}
}

func TestDisableUserRevokesTicketsAndRejectsAuth(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := NewPGRepository(pgtest.Open(t))

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "dave",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	rawToken, principal, err := nodeA.Authenticate(ctx, "dave", "secret", "Web", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	claims := ticket.Claims{
		UserID:        user.ID,
		SessionID:     principal.SessionID,
		AssetID:       900,
		PolicyVersion: 99,
		AllowedPrefix: "/media/assets/900/",
	}

	if err := nodeA.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}

	if !nodeB.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatalf("expected user-scoped revocation to reject all tickets on peer node B")
	}
	if _, err := nodeB.ResolveToken(ctx, rawToken); !errors.Is(err, ErrDisabled) {
		t.Fatalf("ResolveToken for disabled user = %v, want ErrDisabled", err)
	}
	if _, _, err := nodeB.Authenticate(ctx, "dave", "secret", "Web", "dev-2", "native", time.Hour); !errors.Is(err, ErrDisabled) {
		t.Fatalf("Authenticate for disabled user = %v, want ErrDisabled", err)
	}
	if _, _, err := nodeB.Authenticate(ctx, "dave", "wrong", "Web", "dev-2", "native", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Authenticate disabled user with wrong password = %v, want ErrUnauthorized", err)
	}
}

func TestWarmRevocationsPruneAndConcurrency(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := NewPGRepository(pgtest.Open(t))
	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock), WithRevocationTTL(10*time.Minute))
	defer nodeA.Close()

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "erin",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, sessP, err := nodeA.Authenticate(ctx, "erin", "secret", "Web", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if err := nodeA.RevokeSession(ctx, sessP.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if err := nodeA.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}

	// Cold-started Node B warms its RevocationCache from durable storage.
	nodeB := NewService(repo, WithClock(clock))
	defer nodeB.Close()
	if err := nodeB.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations: %v", err)
	}

	claims := ticket.Claims{UserID: user.ID, SessionID: sessP.SessionID, AssetID: 1, PolicyVersion: 1, AuthGen: 1}
	if !nodeB.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatalf("cold-booted node B should observe warmed revocation")
	}

	// Monotonic disabled UserAuthState stays enforced across restart via WarmRevocations,
	// while in-memory TTL-bounded session revocations prune cleanly on nodeA.
	expiredAt := now.Add(11 * time.Minute)
	if pruned := nodeA.RevocationCache().PruneExpired(expiredAt); pruned != 1 {
		t.Fatalf("PruneExpired = %d, want 1 (session revocation)", pruned)
	}
	if !nodeB.RevocationCache().IsTicketRevoked(claims, expiredAt) {
		t.Fatalf("disabled user must remain revoked past TTL via monotonic UserAuthState")
	}

	// Concurrent stress test for -race.
	cache := NewRevocationCache()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for n := 0; n < 200; n++ {
				cache.Record(RevocationEntry{
					Scope:     RevocationPolicy,
					TargetID:  id + 1,
					MinEpoch:  int32(n + 1),
					ExpiresAt: now.Add(time.Duration(n+1) * time.Second),
				})
			}
		}(int64(i))
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for !stop.Load() {
				_ = cache.IsTicketRevoked(ticket.Claims{
					UserID:        id + 1,
					SessionID:     1,
					AssetID:       1,
					PolicyVersion: 50,
				}, now)
			}
		}(int64(i))
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; n < 50; n++ {
			cache.PruneExpired(now.Add(time.Duration(n) * time.Second))
		}
	}()

	time.Sleep(10 * time.Millisecond)
	stop.Store(true)
	wg.Wait()
}

func TestTokenCacheRevalidatesAfterTTLWhenRevocationExpired(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	repo := NewPGRepository(pgtest.Open(t))
	// Node A and Node B share the repository without a bus (or after revocation expiry).
	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock), WithRevocationTTL(12*time.Hour+time.Minute))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock), WithRevocationTTL(12*time.Hour+time.Minute))
	defer nodeB.Close()

	if DefaultTokenCacheTTL >= DefaultRevocationTTL {
		t.Fatalf("DefaultTokenCacheTTL (%v) must be strictly less than DefaultRevocationTTL (%v)", DefaultTokenCacheTTL, DefaultRevocationTTL)
	}

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "frank",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Long-lived 30-day session.
	tokDisable, _, err := nodeA.Authenticate(ctx, "frank", "secret", "Web", "dev-1", "native", DefaultSessionTTL)
	if err != nil {
		t.Fatalf("Authenticate #1: %v", err)
	}
	tokRevoke, sessRevoke, err := nodeA.Authenticate(ctx, "frank", "secret", "TV", "dev-2", "emby", DefaultSessionTTL)
	if err != nil {
		t.Fatalf("Authenticate #2: %v", err)
	}

	// Populate Node B's tokenCache for both sessions.
	if _, err := nodeB.ResolveToken(ctx, tokDisable); err != nil {
		t.Fatalf("initial ResolveToken(tokDisable): %v", err)
	}
	if _, err := nodeB.ResolveToken(ctx, tokRevoke); err != nil {
		t.Fatalf("initial ResolveToken(tokRevoke): %v", err)
	}

	// Revoke session #2 and disable user on Node A (Node B has no bus and empty RevocationCache).
	if err := nodeA.RevokeSession(ctx, sessRevoke.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if err := nodeA.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}

	// Even if TouchSession runs within the TTL window, cachedUntil MUST NOT be extended.
	advance(30 * time.Second)
	if _, err := nodeB.ResolveToken(ctx, tokDisable); err != nil {
		t.Fatalf("expected cached hit before tokenCacheTTL, got %v", err)
	}

	// Advance past DefaultTokenCacheTTL (5m total) — even with empty/expired RevocationCache,
	// Node B MUST evict the stale entry, revalidate against repo, and reject both sessions.
	advance(DefaultTokenCacheTTL)
	if nodeB.RevocationCache().Len() != 0 {
		t.Fatalf("expected empty RevocationCache on Node B for this test")
	}
	if _, err := nodeB.ResolveToken(ctx, tokDisable); !errors.Is(err, ErrDisabled) {
		t.Fatalf("ResolveToken(tokDisable) after tokenCacheTTL = %v, want ErrDisabled", err)
	}
	if _, err := nodeB.ResolveToken(ctx, tokRevoke); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveToken(tokRevoke) after tokenCacheTTL = %v, want ErrUnauthorized", err)
	}

	// Also simulate the exact 12h1m revocation-expiry resurrection scenario:
	// Warm revocations, advance past DefaultRevocationTTL + prune, verify disabled user cannot resurrect.
	if err := nodeB.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations: %v", err)
	}
	advance(DefaultRevocationTTL + time.Minute)
	memPruned, _, err := nodeA.PruneExpired(ctx)
	if err != nil {
		t.Fatalf("PruneExpired: %v", err)
	}
	if memPruned < 1 {
		t.Fatalf("expected >=1 in-memory session revocation pruned, got mem=%d", memPruned)
	}
	if _, err := nodeB.ResolveToken(ctx, tokDisable); !errors.Is(err, ErrDisabled) {
		t.Fatalf("ResolveToken after revocation expiry = %v, want ErrDisabled", err)
	}
}

func TestTokenCacheLRUPromotionAndCleanDelete(t *testing.T) {
	c := newTokenCacheWithCapacity(3)

	// Force all keys onto shard 0 (first byte = 0) so eviction happens deterministically.
	mkKey := func(id byte) [32]byte {
		var k [32]byte
		k[0] = 0
		k[1] = id
		return k
	}
	mkEntry := func(uid int64) cachedSession {
		return cachedSession{
			principal:   Principal{User: User{ID: uid}, SessionID: uid},
			expiresAt:   time.Now().Add(time.Hour),
			cachedUntil: time.Now().Add(time.Minute),
		}
	}

	k1, k2, k3, k4, k5 := mkKey(1), mkKey(2), mkKey(3), mkKey(4), mkKey(5)
	c.put(k1, mkEntry(1))
	c.put(k2, mkEntry(2))
	c.put(k3, mkEntry(3))

	// Promote k1 to MRU; k2 becomes the true LRU.
	if got, ok := c.get(k1); !ok || got.principal.User.ID != 1 {
		t.Fatalf("get(k1) = (%+v, %v), want uid=1", got, ok)
	}

	// Inserting k4 must evict k2 (true LRU), NOT k1.
	c.put(k4, mkEntry(4))
	if _, ok := c.get(k2); ok {
		t.Fatalf("expected k2 (LRU) to be evicted")
	}
	if _, ok := c.get(k1); !ok {
		t.Fatalf("expected promoted hot key k1 to remain cached")
	}
	if _, ok := c.get(k3); !ok {
		t.Fatalf("expected k3 to remain cached")
	}
	if _, ok := c.get(k4); !ok {
		t.Fatalf("expected k4 to remain cached")
	}

	// Deleting k3 must remove both map entry and list element with zero drift.
	c.delete(k3)
	mapLen, listLen := c.stats()
	if mapLen != 2 || listLen != 2 {
		t.Fatalf("after delete(k3): mapLen=%d listLen=%d, want 2/2", mapLen, listLen)
	}

	// Inserting k5 should fit without evicting k1 or k4.
	c.put(k5, mkEntry(5))
	mapLen, listLen = c.stats()
	if mapLen != 3 || listLen != 3 {
		t.Fatalf("after put(k5): mapLen=%d listLen=%d, want 3/3", mapLen, listLen)
	}
	if _, ok := c.get(k1); !ok {
		t.Fatalf("expected k1 to remain after put(k5) into freed slot")
	}
	if _, ok := c.get(k4); !ok {
		t.Fatalf("expected k4 to remain after put(k5) into freed slot")
	}

	// Repeated put/delete cycles must never leak list entries.
	for i := byte(10); i < 110; i++ {
		k := mkKey(i)
		c.put(k, mkEntry(int64(i)))
		c.delete(k)
	}
	mapLen, listLen = c.stats()
	if mapLen != listLen || listLen > 3 {
		t.Fatalf("list drift after churn: mapLen=%d listLen=%d", mapLen, listLen)
	}
}

func TestServicePruneLoopAndEnableUser(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	repo := NewPGRepository(pgtest.Open(t))
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock), WithRevocationTTL(5*time.Minute))

	user, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "grace",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, principal, err := svc.Authenticate(ctx, "grace", "secret", "Web", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	if err := svc.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	claims := ticket.Claims{UserID: user.ID, SessionID: principal.SessionID, PolicyVersion: user.PolicyVersion}
	if !svc.RevocationCache().IsTicketRevoked(claims, clock()) {
		t.Fatalf("expected disabled user ticket revoked")
	}

	// Re-enabling user clears the local user revocation block and allows auth/resolve again.
	if err := svc.EnableUser(ctx, user.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	if svc.RevocationCache().IsTicketRevoked(claims, clock()) {
		t.Fatalf("expected re-enabled user ticket to no longer be blocked locally")
	}
	if _, err := svc.ResolveToken(ctx, tok); err != nil {
		t.Fatalf("ResolveToken after EnableUser: %v", err)
	}

	// Record an expiring session revocation and verify background prune loop cleans it up.
	if err := svc.RevokeSession(ctx, principal.SessionID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	if svc.RevocationCache().Len() == 0 {
		t.Fatalf("expected active session revocation in cache")
	}

	advance(6 * time.Minute)
	svc.StartPruneLoop(ctx, 5*time.Millisecond)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if svc.RevocationCache().Len() == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if svc.RevocationCache().Len() != 0 {
		t.Fatalf("background prune loop did not prune expired revocation")
	}
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestPruneExpiredSessions(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	pool := pgtest.Open(t)
	repo := NewPGRepository(pool)
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	_, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "heidi",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	expiredTok1, expiredP1, err := svc.Authenticate(ctx, "heidi", "secret", "Web", "dev-1", "native", 10*time.Minute)
	if err != nil {
		t.Fatalf("Authenticate #1: %v", err)
	}
	expiredTok2, expiredP2, err := svc.Authenticate(ctx, "heidi", "secret", "TV", "dev-2", "emby", 20*time.Minute)
	if err != nil {
		t.Fatalf("Authenticate #2: %v", err)
	}
	activeTok, activeP, err := svc.Authenticate(ctx, "heidi", "secret", "Mobile", "dev-3", "native", 2*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate #3: %v", err)
	}

	// Before expiry, pruning must leave all 3 sessions intact.
	if _, dbPruned, err := svc.PruneExpired(ctx); err != nil || dbPruned != 0 {
		t.Fatalf("initial PruneExpired = (dbPruned=%d, err=%v), want 0/nil", dbPruned, err)
	}

	// Advance past the first two sessions' TTL while keeping the third active.
	advance(30 * time.Minute)
	_, dbPruned, err := svc.PruneExpired(ctx)
	if err != nil {
		t.Fatalf("PruneExpired: %v", err)
	}
	if dbPruned != 2 {
		t.Fatalf("PruneExpired dbPruned = %d, want 2", dbPruned)
	}

	rows, err := pool.Query(ctx, `SELECT id FROM auth_sessions`)
	if err != nil {
		t.Fatalf("query auth_sessions: %v", err)
	}
	defer rows.Close()
	remaining := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan auth_sessions: %v", err)
		}
		remaining[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows auth_sessions: %v", err)
	}

	if remaining[expiredP1.SessionID] || remaining[expiredP2.SessionID] {
		t.Fatalf("expired sessions were not removed from PostgreSQL (exp1=%v exp2=%v)", remaining[expiredP1.SessionID], remaining[expiredP2.SessionID])
	}
	if !remaining[activeP.SessionID] || len(remaining) != 1 {
		t.Fatalf("unexpected remaining session rows: hasActive=%v count=%d", remaining[activeP.SessionID], len(remaining))
	}

	if _, err := svc.ResolveToken(ctx, expiredTok1); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveToken(expiredTok1) = %v, want ErrUnauthorized", err)
	}
	if _, err := svc.ResolveToken(ctx, expiredTok2); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ResolveToken(expiredTok2) = %v, want ErrUnauthorized", err)
	}
	resolved, err := svc.ResolveToken(ctx, activeTok)
	if err != nil || resolved.SessionID != activeP.SessionID {
		t.Fatalf("active session should remain valid after prune: resolved=%+v err=%v", resolved, err)
	}

	// A second prune pass with no newly expired sessions must be a no-op.
	if _, dbPruned, err := svc.PruneExpired(ctx); err != nil || dbPruned != 0 {
		t.Fatalf("second PruneExpired = (dbPruned=%d, err=%v), want 0/nil", dbPruned, err)
	}
}

func TestResetPasswordAndListUserSessions(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	repo := NewPGRepository(pgtest.Open(t))

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "ivan",
		Password: "old-password",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	tokShort, _, err := nodeA.Authenticate(ctx, "ivan", "old-password", "ShortClient", "dev-short", "native", 5*time.Minute)
	if err != nil {
		t.Fatalf("Authenticate short: %v", err)
	}
	tok1, p1, err := nodeA.Authenticate(ctx, "ivan", "old-password", "WebPlayer", "dev-1", "native", 2*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate #1: %v", err)
	}
	advance(2 * time.Minute)
	tok2, p2, err := nodeA.Authenticate(ctx, "ivan", "old-password", "TV", "dev-2", "emby", 2*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate #2: %v", err)
	}

	// Warm nodeB token cache for tok1 and tok2.
	if _, err := nodeB.ResolveToken(ctx, tok1); err != nil {
		t.Fatalf("nodeB ResolveToken(tok1): %v", err)
	}
	if _, err := nodeB.ResolveToken(ctx, tok2); err != nil {
		t.Fatalf("nodeB ResolveToken(tok2): %v", err)
	}

	// Expire tokShort and verify ListUserSessions excludes expired sessions.
	advance(10 * time.Minute)
	_ = tokShort
	sessions, err := nodeA.ListUserSessions(ctx, user.ID)
	if err != nil {
		t.Fatalf("ListUserSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("ListUserSessions len=%d, want 2: %+v", len(sessions), sessions)
	}
	if sessions[0].ID != p2.SessionID || sessions[1].ID != p1.SessionID {
		t.Fatalf("unexpected session ordering: %+v", sessions)
	}
	if _, err := nodeA.ListUserSessions(ctx, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListUserSessions unknown user = %v, want ErrNotFound", err)
	}

	// ResetPassword updates password hash and revokes all active sessions across nodes.
	if err := nodeA.ResetPassword(ctx, user.ID, "new-strong-password"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}

	// Both old cached sessions must be rejected immediately on peer nodeB too.
	if _, err := nodeB.ResolveToken(ctx, tok1); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nodeB ResolveToken(tok1) after ResetPassword = %v, want ErrUnauthorized", err)
	}
	if _, err := nodeB.ResolveToken(ctx, tok2); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("nodeB ResolveToken(tok2) after ResetPassword = %v, want ErrUnauthorized", err)
	}
	// Media capability tickets for old sessions must also be revoked on nodeB.
	if !nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, SessionID: p1.SessionID, PolicyVersion: user.PolicyVersion}, clock()) {
		t.Fatal("expected p1 ticket revoked on peer nodeB after ResetPassword")
	}

	sessionsAfter, err := nodeA.ListUserSessions(ctx, user.ID)
	if err != nil || len(sessionsAfter) != 0 {
		t.Fatalf("expected 0 active sessions after ResetPassword, got len=%d err=%v", len(sessionsAfter), err)
	}

	// Old password fails, new password succeeds immediately.
	if _, _, err := nodeA.Authenticate(ctx, "ivan", "old-password", "Web", "dev-3", "native", time.Hour); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("old password auth = %v, want ErrUnauthorized", err)
	}
	newTok, newP, err := nodeA.Authenticate(ctx, "ivan", "new-strong-password", "Web", "dev-3", "native", time.Hour)
	if err != nil {
		t.Fatalf("new password auth: %v", err)
	}
	if nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, SessionID: newP.SessionID, PolicyVersion: user.PolicyVersion}, clock()) {
		t.Fatal("new session ticket after ResetPassword must NOT be blocked")
	}
	if _, err := nodeB.ResolveToken(ctx, newTok); err != nil {
		t.Fatalf("nodeB ResolveToken(newTok): %v", err)
	}

	if err := nodeA.ResetPassword(ctx, 999999, "abc"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResetPassword unknown user = %v, want ErrNotFound", err)
	}
	if err := nodeA.ResetPassword(ctx, user.ID, ""); err == nil {
		t.Fatal("expected error for empty password in ResetPassword")
	}
}

func TestEnableUserClearsPersistedRevocationAndBroadcastsToPeer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := NewPGRepository(pgtest.Open(t))

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "judy",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Bump policy once so a policy-scoped revocation row also exists in repo.
	allowDL := true
	user, err = nodeA.UpdateUserPolicy(ctx, user.ID, PolicyUpdate{AllowDownload: &allowDL})
	if err != nil {
		t.Fatalf("UpdateUserPolicy: %v", err)
	}

	claims := ticket.Claims{UserID: user.ID, SessionID: 1, PolicyVersion: user.PolicyVersion}

	// DisableUser on nodeA -> both nodeA and peer nodeB revoke the user.
	if err := nodeA.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	if !nodeA.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatal("expected nodeA to revoke user after DisableUser")
	}
	if !nodeB.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatal("expected peer nodeB to revoke user after DisableUser")
	}

	// EnableUser on nodeA -> deletes persisted scope='user' revocation row, clears local
	// cache, and broadcasts clear event so peer nodeB unblocks immediately.
	if err := nodeA.EnableUser(ctx, user.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	if nodeA.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatal("expected nodeA to unblock user after EnableUser")
	}
	if nodeB.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatal("expected peer nodeB to immediately unblock user after EnableUser broadcast")
	}

	// Verify persisted user auth states reflect monotonic unban (Disabled=false, PolicyVersion=2).
	states, err := repo.ListUserAuthStates(ctx)
	if err != nil {
		t.Fatalf("ListUserAuthStates: %v", err)
	}
	if len(states) != 1 || states[0].UserID != user.ID || states[0].Disabled || states[0].PolicyVersion != 2 || states[0].AuthGen != 4 {
		t.Fatalf("unexpected ListUserAuthStates after policy+disable+enable: %+v", states)
	}

	// Simulate node restart: a brand-new nodeC warming from repo must NOT reload the stale ban
	// and MUST still enforce PolicyVersion=2 and AuthGen=4.
	nodeC := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeC.Close()
	if err := nodeC.WarmRevocations(ctx); err != nil {
		t.Fatalf("nodeC WarmRevocations: %v", err)
	}
	if nodeC.RevocationCache().IsTicketRevoked(claims, now) {
		t.Fatal("restarted nodeC reloaded stale user ban after EnableUser")
	}
	stalePolicyClaims := ticket.Claims{UserID: user.ID, SessionID: 1, PolicyVersion: 1, AuthGen: 1}
	if !nodeC.RevocationCache().IsTicketRevoked(stalePolicyClaims, now) {
		t.Fatal("restarted nodeC failed to reject stale policy/auth_gen ticket")
	}
}

func TestAuthenticateMissingUserRunsDummyBcrypt(t *testing.T) {
	ctx := context.Background()
	repo := NewPGRepository(pgtest.Open(t))
	// Use cost 10 so real bcrypt verification takes tens of milliseconds, making
	// a missing dummy bcrypt call immediately detectable.
	const testCost = 10
	svc := NewService(repo, WithBcryptCost(testCost))
	defer svc.Close()

	// Warm the cached dummy hash so we measure CompareHashAndPassword itself.
	_ = dummyBcryptHashForCost(testCost)

	if _, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "karl",
		Password: "correct-password",
		Role:     RoleUser,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	t0 := time.Now()
	_, _, err := svc.Authenticate(ctx, "nonexistent-user", "wrong-password", "Web", "dev-1", "native", time.Hour)
	missingDur := time.Since(t0)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Authenticate(missing) err = %v, want ErrUnauthorized", err)
	}

	t1 := time.Now()
	_, _, err = svc.Authenticate(ctx, "karl", "wrong-password", "Web", "dev-1", "native", time.Hour)
	existingDur := time.Since(t1)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("Authenticate(wrong pw) err = %v, want ErrUnauthorized", err)
	}

	// Without dummy bcrypt, missingDur would be < 0.05ms while existingDur is > 30ms.
	// Require missingDur to be at least 25% of existingDur (real bcrypt execution).
	if missingDur < existingDur/4 {
		t.Fatalf("missing-user auth (%v) was far faster than wrong-password auth (%v); dummy bcrypt not executed", missingDur, existingDur)
	}
}

func TestMonotonicAuthGenDisableEnablePeerAndRestart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := NewPGRepository(pgtest.Open(t))

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "liam",
		Password: "secret",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if user.AuthGen != 1 {
		t.Fatalf("initial AuthGen = %d, want 1", user.AuthGen)
	}

	ticketGen1 := ticket.Claims{UserID: user.ID, SessionID: 10, AssetID: 1, PolicyVersion: 1, AuthGen: 1}
	if nodeB.RevocationCache().IsTicketRevoked(ticketGen1, now) {
		t.Fatal("auth_gen=1 ticket must be valid before disable")
	}

	// DisableUser -> auth_gen=2, disabled=true.
	if err := nodeA.DisableUser(ctx, user.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	u2, err := nodeA.GetUser(ctx, user.ID)
	if err != nil || u2.AuthGen != 2 || !u2.Disabled {
		t.Fatalf("after DisableUser: user=(%+v, %v), want AuthGen=2 Disabled=true", u2, err)
	}
	if !nodeA.RevocationCache().IsTicketRevoked(ticketGen1, now.Add(48*time.Hour)) {
		t.Fatal("disabled user ticket must stay revoked even 48h later (zero TTL blind spot)")
	}
	if !nodeB.RevocationCache().IsTicketRevoked(ticketGen1, now.Add(48*time.Hour)) {
		t.Fatal("peer nodeB must keep disabled user ticket revoked 48h later")
	}

	// EnableUser -> auth_gen=3, disabled=false.
	// Old auth_gen=1 ticket MUST STAY REVOKED, while new auth_gen=3 ticket is IMMEDIATELY ALLOWED.
	if err := nodeA.EnableUser(ctx, user.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	u3, err := nodeA.GetUser(ctx, user.ID)
	if err != nil || u3.AuthGen != 3 || u3.Disabled {
		t.Fatalf("after EnableUser: user=(%+v, %v), want AuthGen=3 Disabled=false", u3, err)
	}
	ticketGen3 := ticket.Claims{UserID: user.ID, SessionID: 11, AssetID: 1, PolicyVersion: 1, AuthGen: 3}

	for name, svc := range map[string]*Service{"nodeA": nodeA, "nodeB": nodeB} {
		if !svc.RevocationCache().IsTicketRevoked(ticketGen1, now) {
			t.Fatalf("%s: old auth_gen=1 ticket must remain revoked after EnableUser (auth_gen=3)", name)
		}
		if svc.RevocationCache().IsTicketRevoked(ticketGen3, now) {
			t.Fatalf("%s: new auth_gen=3 ticket must be immediately allowed after EnableUser", name)
		}
	}

	// Out-of-order delayed DisableUser (auth_gen=2) must NOT overwrite auth_gen=3.
	nodeB.RevocationCache().ApplyUserAuthState(UserAuthState{
		UserID:        user.ID,
		AuthGen:       2,
		Disabled:      true,
		PolicyVersion: 1,
	})
	if nodeB.RevocationCache().IsTicketRevoked(ticketGen3, now) {
		t.Fatal("out-of-order lower auth_gen=2 event overwrote auth_gen=3 unban state")
	}

	// Cold restart (nodeC): WarmRevocations loads UserAuthState from repository.
	nodeC := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeC.Close()
	if err := nodeC.WarmRevocations(ctx); err != nil {
		t.Fatalf("nodeC WarmRevocations: %v", err)
	}
	if !nodeC.RevocationCache().IsTicketRevoked(ticketGen1, now) {
		t.Fatal("restarted nodeC must reject old auth_gen=1 ticket")
	}
	if nodeC.RevocationCache().IsTicketRevoked(ticketGen3, now) {
		t.Fatal("restarted nodeC must accept fresh auth_gen=3 ticket")
	}
}

func TestAuthGenIncrementsOnPolicyLibraryGrantsResetPasswordAndDelete(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 2, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 5, "", "mixed", "")
	repo := NewPGRepository(pool)

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username:         "mia",
		Password:         "pass-1",
		Role:             RoleUser,
		AllowedLibraries: []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if user.AuthGen != 1 {
		t.Fatalf("AuthGen = %d, want 1", user.AuthGen)
	}

	// 1. UpdateUserPolicy increments auth_gen (1 -> 2) and invalidates gen=1 ticket on peer.
	dl := true
	user, err = nodeA.UpdateUserPolicy(ctx, user.ID, PolicyUpdate{AllowDownload: &dl})
	if err != nil || user.AuthGen != 2 {
		t.Fatalf("UpdateUserPolicy: auth_gen=%d err=%v, want 2", user.AuthGen, err)
	}
	if !nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 1}, now) {
		t.Fatal("gen=1 ticket not revoked after UpdateUserPolicy")
	}
	if nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 2, PolicyVersion: user.PolicyVersion}, now) {
		t.Fatal("gen=2 ticket unexpectedly revoked after UpdateUserPolicy")
	}

	// 2. SetLibraryGrants increments auth_gen (2 -> 3) and invalidates gen=2 ticket on peer.
	user, err = nodeA.SetLibraryGrants(ctx, user.ID, []int64{2, 5})
	if err != nil || user.AuthGen != 3 || !slices.Equal(user.AllowedLibraries, []int64{2, 5}) {
		t.Fatalf("SetLibraryGrants: user=(%+v, %v), want AuthGen=3 AllowedLibraries=[2 5]", user, err)
	}
	if !nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 2, PolicyVersion: user.PolicyVersion}, now) {
		t.Fatal("gen=2 ticket not revoked after SetLibraryGrants")
	}
	if nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 3, PolicyVersion: user.PolicyVersion}, now) {
		t.Fatal("gen=3 ticket unexpectedly revoked after SetLibraryGrants")
	}

	// 3. ResetPassword increments auth_gen (3 -> 4) and invalidates gen=3 ticket (even with SessionID=0).
	if err := nodeA.ResetPassword(ctx, user.ID, "pass-2"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	u4, err := nodeA.GetUser(ctx, user.ID)
	if err != nil || u4.AuthGen != 4 {
		t.Fatalf("GetUser after ResetPassword: auth_gen=%d err=%v, want 4", u4.AuthGen, err)
	}
	if !nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 3, PolicyVersion: u4.PolicyVersion}, now) {
		t.Fatal("gen=3 ticket not revoked after ResetPassword")
	}
	if nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 4, PolicyVersion: u4.PolicyVersion}, now) {
		t.Fatal("gen=4 ticket unexpectedly revoked after ResetPassword")
	}

	// 4. DeleteUser increments auth_gen (4 -> 5, disabled=true) and revokes in-memory tickets immediately.
	if err := nodeA.DeleteUser(ctx, user.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if !nodeB.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 4, PolicyVersion: u4.PolicyVersion}, now) {
		t.Fatal("gen=4 ticket not revoked after DeleteUser")
	}
}

func TestRevocationCacheFreshnessFuseStrictAuthGenAndReconcileClear(t *testing.T) {
	ctx := context.Background()
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	repo := NewPGRepository(pgtest.Open(t))
	svc := NewService(repo,
		WithBcryptCost(bcrypt.MinCost),
		WithClock(clock),
		WithRequireAuthGen(true),
	)
	defer svc.Close()

	u, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "fuse-user",
		Password: "password123",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	validClaims := ticket.Claims{UserID: u.ID, SessionID: 1, AuthGen: 1, PolicyVersion: 1}
	zeroAGClaims := ticket.Claims{UserID: u.ID, SessionID: 1, AuthGen: 0, PolicyVersion: 1}

	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations: %v", err)
	}
	if err := svc.RevocationCache().CheckTicket(validClaims, clock()); err != nil {
		t.Fatalf("CheckTicket after warm = %v, want nil", err)
	}
	if err := svc.RevocationCache().CheckTicket(zeroAGClaims, clock()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("CheckTicket(AuthGen=0) = %v, want ErrRevoked", err)
	}

	// LoadUserAuthStates clears stale explicit user revocations when !st.Disabled.
	advance(time.Minute)
	rc := svc.RevocationCache()
	rc.Record(RevocationEntry{
		Scope:     RevocationUser,
		TargetID:  u.ID,
		ExpiresAt: clock().Add(time.Hour),
	})
	if err := rc.CheckTicket(validClaims, clock()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected explicit user revocation to block ticket, got %v", err)
	}
	rc.LoadUserAuthStates([]UserAuthState{{
		UserID:        u.ID,
		Disabled:      false,
		AuthGen:       2,
		PolicyVersion: 1,
	}})
	freshClaims := ticket.Claims{UserID: u.ID, SessionID: 1, AuthGen: 2, PolicyVersion: 1}
	if err := rc.CheckTicket(freshClaims, clock()); err != nil {
		t.Fatalf("LoadUserAuthStates(!Disabled) failed to clear stale user revocation: %v", err)
	}
	// Stale auth_gen=1 ticket must STILL be rejected!
	if err := rc.CheckTicket(validClaims, clock()); !errors.Is(err, ErrRevoked) {
		t.Fatalf("expected stale auth_gen=1 ticket to remain rejected, got %v", err)
	}
}

func TestUpdateOwnPreferencesPreservesAuthGenAndRefreshesPeerTokenCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 2, "", "mixed", "")
	repo := NewPGRepository(pool)

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeA.Close()
	nodeB := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer nodeB.Close()
	nodeA.OnRevocation(nodeB.applyRevocation)

	alice, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username:         "alice-prefs",
		Password:         "secret123",
		Role:             RoleUser,
		AllowedLibraries: []int64{1, 2},
		UIPrefs:          map[string]any{"preferred_audio_lang": "eng"},
	})
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username:         "bob-prefs",
		Password:         "secret123",
		Role:             RoleUser,
		AllowedLibraries: []int64{1},
		UIPrefs:          map[string]any{"preferred_audio_lang": "fra"},
	})
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}

	aliceTok1, aliceP1, err := nodeA.Authenticate(ctx, "alice-prefs", "secret123", "web-1", "d1", DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate alice 1: %v", err)
	}
	aliceTok2, _, err := nodeA.Authenticate(ctx, "alice-prefs", "secret123", "web-2", "d2", DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate alice 2: %v", err)
	}
	bobTok, _, err := nodeA.Authenticate(ctx, "bob-prefs", "secret123", "web-bob", "db", DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("Authenticate bob: %v", err)
	}

	// Populate tokenCache on BOTH nodeA and nodeB for all sessions.
	for name, svc := range map[string]*Service{"nodeA": nodeA, "nodeB": nodeB} {
		for _, tok := range []string{aliceTok1, aliceTok2} {
			p, err := svc.ResolveToken(ctx, tok)
			if err != nil {
				t.Fatalf("%s ResolveToken alice: %v", name, err)
			}
			if p.User.UIPrefs["preferred_audio_lang"] != "eng" {
				t.Fatalf("%s initial alice ui_prefs = %+v", name, p.User.UIPrefs)
			}
		}
		if _, err := svc.ResolveToken(ctx, bobTok); err != nil {
			t.Fatalf("%s ResolveToken bob: %v", name, err)
		}
	}

	existingTicket := ticket.Claims{
		UserID:        alice.ID,
		SessionID:     aliceP1.SessionID,
		AssetID:       77,
		AuthGen:       alice.AuthGen,
		PolicyVersion: alice.PolicyVersion,
	}

	// Update Alice's UI preferences on nodeA.
	updated, err := nodeA.UpdateOwnPreferences(ctx, alice.ID, map[string]any{
		"preferred_audio_lang": "jpn",
		"preferred_sub_lang":   "zho",
		"auto_play_next":       false,
	})
	if err != nil {
		t.Fatalf("UpdateOwnPreferences: %v", err)
	}
	if updated.AuthGen != alice.AuthGen {
		t.Fatalf("AuthGen changed on UpdateOwnPreferences: got %d, want %d", updated.AuthGen, alice.AuthGen)
	}
	if updated.PolicyVersion != alice.PolicyVersion {
		t.Fatalf("PolicyVersion changed on UpdateOwnPreferences: got %d, want %d", updated.PolicyVersion, alice.PolicyVersion)
	}
	if !slices.Equal(updated.AllowedLibraries, []int64{1, 2}) {
		t.Fatalf("AllowedLibraries altered by UpdateOwnPreferences: %v", updated.AllowedLibraries)
	}

	// Existing media tickets MUST remain valid on both local and peer nodes,
	// and RevocationCache MUST remain untouched.
	for name, svc := range map[string]*Service{"nodeA": nodeA, "nodeB": nodeB} {
		if svc.RevocationCache().IsTicketRevoked(existingTicket, now) {
			t.Fatalf("%s unexpectedly revoked existing ticket on UpdateOwnPreferences", name)
		}
		if svc.RevocationCache().Len() != 0 || svc.RevocationCache().UserStateLen() != 0 {
			t.Fatalf("%s RevocationCache mutated by UpdateOwnPreferences: ttl=%d userStates=%d",
				name, svc.RevocationCache().Len(), svc.RevocationCache().UserStateLen())
		}
	}

	// Bob's cached session entry must remain intact on both nodes (only Alice's entries evicted).
	for name, svc := range map[string]*Service{"nodeA": nodeA, "nodeB": nodeB} {
		mapLen, listLen := svc.tokens.stats()
		if mapLen != 1 || listLen != 1 {
			t.Fatalf("%s tokenCache after Alice prefs update: mapLen=%d listLen=%d, want 1 (Bob only)", name, mapLen, listLen)
		}
	}

	// ResolveToken on BOTH nodeA and peer nodeB immediately reflects updated UIPrefs.
	for name, svc := range map[string]*Service{"nodeA": nodeA, "nodeB": nodeB} {
		for _, tok := range []string{aliceTok1, aliceTok2} {
			p, err := svc.ResolveToken(ctx, tok)
			if err != nil {
				t.Fatalf("%s ResolveToken alice after prefs update: %v", name, err)
			}
			if p.User.AuthGen != alice.AuthGen || p.User.PolicyVersion != alice.PolicyVersion {
				t.Fatalf("%s ResolveToken returned changed gen/policy: auth_gen=%d policy=%d",
					name, p.User.AuthGen, p.User.PolicyVersion)
			}
			if p.User.UIPrefs["preferred_audio_lang"] != "jpn" ||
				p.User.UIPrefs["preferred_sub_lang"] != "zho" ||
				p.User.UIPrefs["auto_play_next"] != false {
				t.Fatalf("%s ResolveToken stale ui_prefs: %+v", name, p.User.UIPrefs)
			}
		}
		pBob, err := svc.ResolveToken(ctx, bobTok)
		if err != nil || pBob.User.ID != bob.ID || pBob.User.UIPrefs["preferred_audio_lang"] != "fra" {
			t.Fatalf("%s ResolveToken bob corrupted: p=%+v err=%v", name, pBob, err)
		}
	}

	// Clearing a key with nil also preserves AuthGen/PolicyVersion and refreshes peer cache.
	cleared, err := nodeA.UpdateOwnPreferences(ctx, alice.ID, map[string]any{"preferred_sub_lang": nil})
	if err != nil {
		t.Fatalf("UpdateOwnPreferences clear key: %v", err)
	}
	if cleared.AuthGen != alice.AuthGen || cleared.PolicyVersion != alice.PolicyVersion {
		t.Fatalf("clear key bumped auth_gen=%d policy_version=%d", cleared.AuthGen, cleared.PolicyVersion)
	}
	pPeer, err := nodeB.ResolveToken(ctx, aliceTok1)
	if err != nil {
		t.Fatalf("nodeB ResolveToken after clear key: %v", err)
	}
	if _, exists := pPeer.User.UIPrefs["preferred_sub_lang"]; exists {
		t.Fatalf("nodeB still returned cleared ui_prefs key: %+v", pPeer.User.UIPrefs)
	}

	// Standalone service with bus == nil must still refresh local tokenCache immediately.
	standalone := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer standalone.Close()
	if _, err := standalone.ResolveToken(ctx, aliceTok1); err != nil {
		t.Fatalf("standalone ResolveToken warm: %v", err)
	}
	if _, err := standalone.UpdateOwnPreferences(ctx, alice.ID, map[string]any{"theme": "oled"}); err != nil {
		t.Fatalf("standalone UpdateOwnPreferences: %v", err)
	}
	pLocal, err := standalone.ResolveToken(ctx, aliceTok1)
	if err != nil || pLocal.User.UIPrefs["theme"] != "oled" {
		t.Fatalf("standalone ResolveToken did not reflect local ui_prefs update: p=%+v err=%v", pLocal, err)
	}
}

type slowCountingTokenRepo struct {
	*PGRepository
	getSessionCalls atomic.Int64
	onLookup        func()
}

func (r *slowCountingTokenRepo) GetSessionByTokenHash(ctx context.Context, tokenHash []byte) (Session, User, error) {
	r.getSessionCalls.Add(1)
	if r.onLookup != nil {
		r.onLookup()
	}
	return r.PGRepository.GetSessionByTokenHash(ctx, tokenHash)
}

func TestResolveTokenSingleflightCoalescesConcurrentColdMisses(t *testing.T) {
	ctx := context.Background()
	const workers = 16

	pool := pgtest.Open(t)
	pgtest.SeedLibrary(t, pool, 1, "", "mixed", "")
	pgtest.SeedLibrary(t, pool, 2, "", "mixed", "")
	base := NewPGRepository(pool)
	repo := &slowCountingTokenRepo{PGRepository: base}
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost))
	defer svc.Close()

	user, err := svc.CreateUser(ctx, CreateUserInput{
		Username:         "sf-user",
		Password:         "secret-pass",
		Role:             RoleUser,
		AllowedLibraries: []int64{1, 2},
		UIPrefs:          map[string]any{"theme": "dark"},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawTok, authP, err := svc.Authenticate(ctx, "sf-user", "secret-pass", "Web", "dev-sf", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	repo.onLookup = func() {
		deadline := time.Now().Add(2 * time.Second)
		for svc.tokenFlight.Coalesced() < workers-1 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			p, err := svc.ResolveToken(ctx, rawTok)
			if err != nil {
				errCh <- err
				return
			}
			if p.User.ID != user.ID || p.SessionID != authP.SessionID || p.User.Username != "sf-user" {
				errCh <- errors.New("principal mismatch")
				return
			}
			// Read returned immutable fields concurrently under -race; callers
			// needing mutation must call User.Clone().
			if p.User.UIPrefs["theme"] != "dark" || !slices.Equal(p.User.AllowedLibraries, []int64{1, 2}) {
				errCh <- errors.New("principal prefs/libraries mismatch")
				return
			}
			cloned := p.User.Clone()
			cloned.UIPrefs["caller"] = idx
			cloned.AllowedLibraries[0] = int64(100 + idx)
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent ResolveToken: %v", err)
	}

	if got := repo.getSessionCalls.Load(); got != 1 {
		t.Fatalf("GetSessionByTokenHash calls = %d, want exactly 1 for %d concurrent cold misses", got, workers)
	}
	if got := svc.tokenFlight.Coalesced(); got != workers-1 {
		t.Fatalf("tokenFlight.Coalesced() = %d, want %d", got, workers-1)
	}

	// Verify cached entry was not mutated by any caller.
	pAfter, err := svc.ResolveToken(ctx, rawTok)
	if err != nil {
		t.Fatalf("warm ResolveToken: %v", err)
	}
	if _, leaked := pAfter.User.UIPrefs["caller"]; leaked {
		t.Fatalf("tokenCache was mutated by concurrent caller: %+v", pAfter.User.UIPrefs)
	}
	if !slices.Equal(pAfter.User.AllowedLibraries, []int64{1, 2}) {
		t.Fatalf("AllowedLibraries mutated: %v", pAfter.User.AllowedLibraries)
	}
	if got := repo.getSessionCalls.Load(); got != 1 {
		t.Fatalf("expected warm hit after singleflight (1 total DB call), got %d", got)
	}
}

type stubExpiresRepo struct {
	Repository
	user      User
	sess      Session
	tokenHash []byte
	lookups   atomic.Int64
}

func (r *stubExpiresRepo) GetUserByUsername(context.Context, string) (User, error) {
	return r.user.Clone(), nil
}

func (r *stubExpiresRepo) CreateSession(_ context.Context, s Session, tokenHash []byte) (Session, error) {
	s.ID = 77
	r.sess = s.Clone()
	r.tokenHash = append([]byte(nil), tokenHash...)
	return r.sess.Clone(), nil
}

func (r *stubExpiresRepo) GetSessionByTokenHash(_ context.Context, tokenHash []byte) (Session, User, error) {
	r.lookups.Add(1)
	if !slices.Equal(tokenHash, r.tokenHash) {
		return Session{}, User{}, ErrNotFound
	}
	return r.sess.Clone(), r.user.Clone(), nil
}

func (r *stubExpiresRepo) TouchSession(context.Context, int64, time.Time) error { return nil }

func TestPrincipalExpiresAtPopulatedInAuthenticateAndResolveToken(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	hash, err := bcrypt.GenerateFromPassword([]byte("secret123"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	repo := &stubExpiresRepo{
		user: User{ID: 11, Username: "alice", PasswordHash: string(hash), Role: RoleUser, AuthGen: 1, PolicyVersion: 1},
	}
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(func() time.Time { return now }))
	defer svc.Close()

	ttl := 2 * time.Hour
	wantExp := now.Add(ttl)

	rawTok, authP, err := svc.Authenticate(ctx, "alice", "secret123", "web", "dev-1", DefaultProtocol, ttl)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if !authP.ExpiresAt.Equal(wantExp) {
		t.Fatalf("Authenticate Principal.ExpiresAt = %v, want %v", authP.ExpiresAt, wantExp)
	}

	// Cold ResolveToken (repo hit) must populate ExpiresAt.
	coldP, err := svc.ResolveToken(ctx, rawTok)
	if err != nil {
		t.Fatalf("cold ResolveToken: %v", err)
	}
	if !coldP.ExpiresAt.Equal(wantExp) || repo.lookups.Load() != 1 {
		t.Fatalf("cold ResolveToken ExpiresAt = %v (lookups=%d), want %v (1)", coldP.ExpiresAt, repo.lookups.Load(), wantExp)
	}

	// Warm ResolveToken (tokenCache hit) must preserve ExpiresAt.
	warmP, err := svc.ResolveToken(ctx, rawTok)
	if err != nil {
		t.Fatalf("warm ResolveToken: %v", err)
	}
	if !warmP.ExpiresAt.Equal(wantExp) || repo.lookups.Load() != 1 {
		t.Fatalf("warm ResolveToken ExpiresAt = %v (lookups=%d), want %v (1)", warmP.ExpiresAt, repo.lookups.Load(), wantExp)
	}
}

type failingBatchTouchRepo struct {
	Repository
	batchCalls  atomic.Int64
	singleCalls atomic.Int64
	batchErr    error
}

func (r *failingBatchTouchRepo) TouchSessionsBatch(context.Context, map[int64]time.Time) error {
	r.batchCalls.Add(1)
	return r.batchErr
}

func (r *failingBatchTouchRepo) TouchSession(context.Context, int64, time.Time) error {
	r.singleCalls.Add(1)
	return nil
}

func TestFlushPendingTouchesBoundsFallbackAndRespectsContext(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// 1. Canceled context after batch failure must perform 0 per-row fallback calls.
	repo1 := &failingBatchTouchRepo{batchErr: context.DeadlineExceeded}
	svc1 := NewService(repo1, WithClock(func() time.Time { return now }))
	for sid := int64(1); sid <= 100; sid++ {
		svc1.recordTouch(sid, now)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := svc1.FlushPendingTouches(canceledCtx); got != 0 {
		t.Fatalf("FlushPendingTouches(canceled) = %d, want 0", got)
	}
	if got := repo1.singleCalls.Load(); got != 0 {
		t.Fatalf("expected 0 fallback TouchSession calls on canceled ctx, got %d", got)
	}

	// 2. Transient batch failure with active ctx must cap fallback writes (<= 64).
	repo2 := &failingBatchTouchRepo{batchErr: errors.New("maintenance pool timeout")}
	svc2 := NewService(repo2, WithClock(func() time.Time { return now }))
	for sid := int64(1); sid <= 200; sid++ {
		svc2.recordTouch(sid, now)
	}
	flushed := svc2.FlushPendingTouches(context.Background())
	if flushed <= 0 || flushed > 64 || repo2.singleCalls.Load() > 64 {
		t.Fatalf("fallback TouchSession not bounded: flushed=%d calls=%d (want 1..64)", flushed, repo2.singleCalls.Load())
	}
}

func TestWarmRevocationsLoadsRecentRevokedSessionsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	cur := now
	clock := func() time.Time { return cur }

	pool := pgtest.Open(t)
	repo := NewPGRepository(pool)
	const revTTL = 12 * time.Hour

	nodeA := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock), WithRevocationTTL(revTTL))
	defer nodeA.Close()

	user, err := nodeA.CreateUser(ctx, CreateUserInput{
		Username: "active-user",
		Password: "password123",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, sessOld, err := nodeA.Authenticate(ctx, "active-user", "password123", "Web", "old", "native", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate old: %v", err)
	}
	_, sessRevoked, err := nodeA.Authenticate(ctx, "active-user", "password123", "Web", "rev", "native", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate revoked: %v", err)
	}
	_, sessActive, err := nodeA.Authenticate(ctx, "active-user", "password123", "Web", "act", "native", 30*24*time.Hour)
	if err != nil {
		t.Fatalf("Authenticate active: %v", err)
	}

	// Revoke sessOld outside the TTL window and sessRevoked within the TTL window.
	if err := repo.RevokeSession(ctx, sessOld.SessionID, now.Add(-2*revTTL)); err != nil {
		t.Fatalf("RevokeSession old: %v", err)
	}
	if err := nodeA.RevokeSession(ctx, sessRevoked.SessionID); err != nil {
		t.Fatalf("RevokeSession recent: %v", err)
	}

	// Cold-start nodeB (user is still enabled with auth_gen=1).
	nodeB := NewService(repo, WithClock(clock), WithRevocationTTL(revTTL))
	defer nodeB.Close()
	if err := nodeB.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations: %v", err)
	}

	revClaims := ticket.Claims{UserID: user.ID, SessionID: sessRevoked.SessionID, AssetID: 1, PolicyVersion: 1, AuthGen: 1}
	actClaims := ticket.Claims{UserID: user.ID, SessionID: sessActive.SessionID, AssetID: 1, PolicyVersion: 1, AuthGen: 1}
	oldClaims := ticket.Claims{UserID: user.ID, SessionID: sessOld.SessionID, AssetID: 1, PolicyVersion: 1, AuthGen: 1}

	if !nodeB.RevocationCache().IsTicketRevoked(revClaims, now) {
		t.Fatalf("recently revoked session %d resurrected after restart warmup", sessRevoked.SessionID)
	}
	if nodeB.RevocationCache().IsTicketRevoked(actClaims, now) {
		t.Fatalf("active session %d was falsely marked revoked after restart warmup", sessActive.SessionID)
	}
	if nodeB.RevocationCache().IsTicketRevoked(oldClaims, now) {
		t.Fatalf("revoked session older than revocationTTL should not be loaded at startup")
	}

	if pruned := nodeB.RevocationCache().PruneExpired(now.Add(revTTL + time.Second)); pruned != 1 {
		t.Fatalf("PruneExpired = %d, want 1 warmed session revocation", pruned)
	}
}

func TestResetPasswordAtomicallyRevokesAllSessionsAndNotifiesHooks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	repo := NewPGRepository(pgtest.Open(t))
	svc := NewService(repo, WithBcryptCost(bcrypt.MinCost), WithClock(clock))
	defer svc.Close()

	user, err := svc.CreateUser(ctx, CreateUserInput{
		Username: "atomic-reset",
		Password: "old-password-123",
		Role:     RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	var tokens []string
	var sessionIDs []int64
	for i := range 3 {
		tok, p, authErr := svc.Authenticate(ctx, "atomic-reset", "old-password-123", "Web", "dev-"+string(rune('1'+i)), "native", time.Hour)
		if authErr != nil {
			t.Fatalf("Authenticate #%d: %v", i, authErr)
		}
		if _, rErr := svc.ResolveToken(ctx, tok); rErr != nil {
			t.Fatalf("warm ResolveToken #%d: %v", i, rErr)
		}
		tokens = append(tokens, tok)
		sessionIDs = append(sessionIDs, p.SessionID)
	}

	var hookMu sync.Mutex
	revokedSessions := make(map[int64]bool)
	var bumpedAuthGen int64
	svc.OnRevocation(func(e RevocationEntry) {
		hookMu.Lock()
		defer hookMu.Unlock()
		if e.Scope == RevocationSession {
			revokedSessions[e.TargetID] = true
		}
		if e.AuthState != nil && e.AuthState.UserID == user.ID {
			bumpedAuthGen = e.AuthState.AuthGen
		}
	})

	if err := svc.ResetPassword(ctx, user.ID, "new-password-456"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}

	active, err := svc.ListUserSessions(ctx, user.ID)
	if err != nil || len(active) != 0 {
		t.Fatalf("ListUserSessions after ResetPassword = (%d, %v), want (0, nil)", len(active), err)
	}
	for i, tok := range tokens {
		if _, rErr := svc.ResolveToken(ctx, tok); !errors.Is(rErr, ErrUnauthorized) {
			t.Fatalf("old token #%d ResolveToken = %v, want ErrUnauthorized", i, rErr)
		}
		if !svc.RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, SessionID: sessionIDs[i], AuthGen: 1, PolicyVersion: 1}, now) {
			t.Fatalf("ticket for session %d must be revoked", sessionIDs[i])
		}
	}

	hookMu.Lock()
	if bumpedAuthGen != 2 {
		t.Fatalf("hook bumpedAuthGen = %d, want 2", bumpedAuthGen)
	}
	for _, sid := range sessionIDs {
		if !revokedSessions[sid] {
			t.Fatalf("OnRevocation hook missed session %d", sid)
		}
	}
	hookMu.Unlock()

	newTok, _, err := svc.Authenticate(ctx, "atomic-reset", "new-password-456", "Web", "dev-new", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate with new password: %v", err)
	}
	if p, err := svc.ResolveToken(ctx, newTok); err != nil || p.User.AuthGen != 2 {
		t.Fatalf("ResolveToken new session = (%+v, %v), want AuthGen=2", p, err)
	}
}
