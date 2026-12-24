package ticket

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSignerSignVerifyAndRotate(t *testing.T) {
	k1 := bytes.Repeat([]byte("a"), 32)
	k2 := bytes.Repeat([]byte("b"), 32)
	signer, err := NewSigner(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	tok, claims, err := signer.Sign(Claims{
		UserID:        10,
		SessionID:     20,
		AssetID:       30,
		MediaRevision: 2,
		PolicyVersion: 5,
		AllowedPrefix: "/media/v1/assets/30/",
	}, now, 5*time.Minute)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if claims.KeyEpoch != 1 {
		t.Fatalf("KeyEpoch = %d, want 1", claims.KeyEpoch)
	}

	// Valid path (cold + warm cache hit).
	for i := 0; i < 2; i++ {
		got, err := signer.VerifyPath(tok, "/media/v1/assets/30/cmaf/seg0.m4s", now.Add(time.Minute))
		if err != nil {
			t.Fatalf("VerifyPath(%d): %v", i, err)
		}
		if got.UserID != 10 || got.AssetID != 30 || got.PolicyVersion != 5 {
			t.Fatalf("unexpected claims: %+v", got)
		}
	}

	// Scope mismatch and traversal must be rejected.
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/31/cmaf/seg0.m4s", now.Add(time.Minute)); !errors.Is(err, ErrScopeMismatch) {
		t.Fatalf("expected ErrScopeMismatch, got %v", err)
	}
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/30/../31/seg0.m4s", now.Add(time.Minute)); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("expected ErrInvalidTicket on traversal, got %v", err)
	}

	// Expiry must be enforced even on cached entry.
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/30/cmaf/seg0.m4s", now.Add(6*time.Minute)); !errors.Is(err, ErrExpiredTicket) {
		t.Fatalf("expected ErrExpiredTicket, got %v", err)
	}

	// Key rotation keeping epoch 1 verifies old tokens while minting epoch 2.
	if err := signer.Rotate(KeyRing{ActiveEpoch: 2, Keys: map[uint32][]byte{1: k1, 2: k2}}); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/30/cmaf/seg0.m4s", now.Add(time.Minute)); err != nil {
		t.Fatalf("old epoch should still verify during overlap: %v", err)
	}
	tok2, claims2, err := signer.Sign(Claims{
		UserID:        10,
		SessionID:     20,
		AssetID:       30,
		AllowedPrefix: "/media/v1/assets/30/",
	}, now, 5*time.Minute)
	if err != nil || claims2.KeyEpoch != 2 {
		t.Fatalf("Sign epoch 2: (%+v, %v)", claims2, err)
	}

	// Dropping epoch 1 rejects epoch 1 token while accepting epoch 2 token.
	if err := signer.Rotate(KeyRing{ActiveEpoch: 2, Keys: map[uint32][]byte{2: k2}}); err != nil {
		t.Fatalf("Rotate drop 1: %v", err)
	}
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/30/cmaf/seg0.m4s", now.Add(time.Minute)); !errors.Is(err, ErrUnknownEpoch) {
		t.Fatalf("expected ErrUnknownEpoch, got %v", err)
	}
	if _, err := signer.VerifyPath(tok2, "/media/v1/assets/30/cmaf/seg0.m4s", now.Add(time.Minute)); err != nil {
		t.Fatalf("epoch 2 token should verify: %v", err)
	}
}

func TestExtractQueryParam(t *testing.T) {
	got := ExtractQueryParam("foo=1&ticket=abc.def&bar=2", QueryParam)
	if got != "abc.def" {
		t.Fatalf("got %q, want abc.def", got)
	}
	if got := ExtractQueryParam("a=1&b=2", QueryParam); got != "" {
		t.Fatalf("expected empty, got %q", got)
	}
}

func TestSignerTTLConstantsAndClamping(t *testing.T) {
	if DefaultTTL != 6*time.Hour {
		t.Fatalf("DefaultTTL = %v, want %v", DefaultTTL, 6*time.Hour)
	}
	if MaxTTL != 12*time.Hour {
		t.Fatalf("MaxTTL = %v, want %v", MaxTTL, 12*time.Hour)
	}
	if InternalTTL != 5*time.Minute {
		t.Fatalf("InternalTTL = %v, want %v", InternalTTL, 5*time.Minute)
	}

	k1 := bytes.Repeat([]byte("k"), 32)
	signer, err := NewSigner(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	baseClaims := Claims{
		UserID:        1,
		SessionID:     2,
		AssetID:       3,
		AllowedPrefix: "/media/v1/assets/3/",
	}

	// Non-positive TTL defaults to DefaultTTL (6h), surviving long VOD playback.
	for _, ttl := range []time.Duration{0, -time.Minute} {
		tok, gotClaims, err := signer.Sign(baseClaims, now, ttl)
		if err != nil {
			t.Fatalf("Sign(ttl=%v): %v", ttl, err)
		}
		wantExp := now.Add(DefaultTTL).Unix()
		if gotClaims.ExpiresUnix != wantExp {
			t.Fatalf("Sign(ttl=%v) ExpiresUnix = %d, want %d", ttl, gotClaims.ExpiresUnix, wantExp)
		}
		if _, err := signer.VerifyPath(tok, "/media/v1/assets/3/cmaf/seg900.m4s", now.Add(4*time.Hour)); err != nil {
			t.Fatalf("VerifyPath at 4h should succeed for default TTL: %v", err)
		}
		if _, err := signer.VerifyPath(tok, "/media/v1/assets/3/cmaf/seg900.m4s", now.Add(DefaultTTL)); !errors.Is(err, ErrExpiredTicket) {
			t.Fatalf("VerifyPath at DefaultTTL: got %v, want ErrExpiredTicket", err)
		}
	}

	// TTL above MaxTTL is clamped to MaxTTL (12h).
	tokMax, maxClaims, err := signer.Sign(baseClaims, now, 24*time.Hour)
	if err != nil {
		t.Fatalf("Sign(24h): %v", err)
	}
	wantMaxExp := now.Add(MaxTTL).Unix()
	if maxClaims.ExpiresUnix != wantMaxExp {
		t.Fatalf("Sign(24h) ExpiresUnix = %d, want %d", maxClaims.ExpiresUnix, wantMaxExp)
	}
	if _, err := signer.VerifyPath(tokMax, "/media/v1/assets/3/cmaf/seg1.m4s", now.Add(MaxTTL-time.Second)); err != nil {
		t.Fatalf("VerifyPath before MaxTTL should succeed: %v", err)
	}
	if _, err := signer.VerifyPath(tokMax, "/media/v1/assets/3/cmaf/seg1.m4s", now.Add(MaxTTL)); !errors.Is(err, ErrExpiredTicket) {
		t.Fatalf("VerifyPath at MaxTTL: got %v, want ErrExpiredTicket", err)
	}

	// InternalTTL signs short-lived 5-minute tickets for internal worker range URLs.
	tokInt, intClaims, err := signer.Sign(baseClaims, now, InternalTTL)
	if err != nil {
		t.Fatalf("Sign(InternalTTL): %v", err)
	}
	wantIntExp := now.Add(InternalTTL).Unix()
	if intClaims.ExpiresUnix != wantIntExp {
		t.Fatalf("Sign(InternalTTL) ExpiresUnix = %d, want %d", intClaims.ExpiresUnix, wantIntExp)
	}
	if _, err := signer.VerifyPath(tokInt, "/media/v1/assets/3/raw", now.Add(4*time.Minute)); err != nil {
		t.Fatalf("VerifyPath before InternalTTL should succeed: %v", err)
	}
	if _, err := signer.VerifyPath(tokInt, "/media/v1/assets/3/raw", now.Add(InternalTTL)); !errors.Is(err, ErrExpiredTicket) {
		t.Fatalf("VerifyPath at InternalTTL: got %v, want ErrExpiredTicket", err)
	}
}

func TestParseKeyRing(t *testing.T) {
	sec1 := strings.Repeat("1", 32)
	sec2 := "abc:def:" + strings.Repeat("2", 28) // secret containing colons
	sec3 := strings.Repeat("3", 32)

	// Fallback to epoch 1 when rawKeys is empty.
	ring, err := ParseKeyRing("", sec1)
	if err != nil {
		t.Fatalf("ParseKeyRing fallback: %v", err)
	}
	if ring.ActiveEpoch != 1 || len(ring.Keys) != 1 || string(ring.Keys[1]) != sec1 {
		t.Fatalf("unexpected fallback ring: %+v", ring)
	}

	// Multi-epoch selects highest epoch regardless of order.
	ring, err = ParseKeyRing("1:"+sec1+", 3:"+sec3+", 2:"+sec2, "")
	if err != nil {
		t.Fatalf("ParseKeyRing multi: %v", err)
	}
	if ring.ActiveEpoch != 3 || len(ring.Keys) != 3 {
		t.Fatalf("unexpected multi ring: active=%d len=%d", ring.ActiveEpoch, len(ring.Keys))
	}
	if string(ring.Keys[2]) != sec2 {
		t.Fatalf("secret with colons mangled: got %q, want %q", string(ring.Keys[2]), sec2)
	}

	// Error cases.
	for _, tc := range []struct {
		name     string
		raw      string
		fallback string
		wantErr  error
	}{
		{name: "empty_both", raw: "", fallback: "", wantErr: ErrWeakSecret},
		{name: "short_fallback", raw: "", fallback: "short", wantErr: ErrWeakSecret},
		{name: "short_ring_secret", raw: "1:too-short", fallback: "", wantErr: ErrWeakSecret},
		{name: "missing_colon", raw: "invalid-entry", fallback: ""},
		{name: "zero_epoch", raw: "0:" + sec1, fallback: ""},
		{name: "non_numeric_epoch", raw: "abc:" + sec1, fallback: ""},
		{name: "duplicate_epoch", raw: "2:" + sec1 + ",2:" + sec3, fallback: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseKeyRing(tc.raw, tc.fallback)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyPathEvictsExpiredCacheEntry(t *testing.T) {
	k1 := bytes.Repeat([]byte("e"), 32)
	signer, err := NewSigner(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	now := time.Unix(1_700_000_000, 0).UTC()
	tok, _, err := signer.Sign(Claims{
		UserID:        42,
		SessionID:     1,
		AssetID:       99,
		AllowedPrefix: "/media/v1/assets/99/",
	}, now, 2*time.Minute)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	// Populate cache on valid verification.
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/99/seg0.m4s", now.Add(time.Minute)); err != nil {
		t.Fatalf("VerifyPath valid: %v", err)
	}

	sh := &signer.shards[shardIndex(tok)]
	sh.mu.RLock()
	beforeEntries := len(sh.entries)
	sh.mu.RUnlock()
	if beforeEntries != 1 {
		t.Fatalf("expected 1 cached entry before expiry, got entries=%d", beforeEntries)
	}

	// Verifying after expiry must fail with ErrExpiredTicket AND evict from entries.
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/99/seg0.m4s", now.Add(3*time.Minute)); !errors.Is(err, ErrExpiredTicket) {
		t.Fatalf("VerifyPath expired: got %v, want ErrExpiredTicket", err)
	}

	sh.mu.RLock()
	afterEntries := len(sh.entries)
	sh.mu.RUnlock()
	if afterEntries != 0 {
		t.Fatalf("expired entry remained in cache: entries=%d", afterEntries)
	}
}

func TestSignerRingCacheCapacityEvictionAndConcurrentRace(t *testing.T) {
	if cacheShards*shardCap != 16384 {
		t.Fatalf("cache capacity = %d, want 16384", cacheShards*shardCap)
	}
	k1 := bytes.Repeat([]byte("r"), 32)
	k2 := bytes.Repeat([]byte("s"), 32)
	signer, err := NewSigner(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	now := time.Unix(1_750_000_000, 0).UTC()
	// Collect shardCap + 128 distinct tokens that all map to shard 0.
	const overflow = 128
	targetTotal := shardCap + overflow
	tokens := make([]string, 0, targetTotal)
	for i := int64(1); len(tokens) < targetTotal; i++ {
		tok, _, err := signer.Sign(Claims{
			UserID:        1,
			SessionID:     i,
			AssetID:       77,
			AllowedPrefix: "/media/v1/assets/77/",
		}, now, time.Hour)
		if err != nil {
			t.Fatalf("Sign(%d): %v", i, err)
		}
		if shardIndex(tok) == 0 {
			tokens = append(tokens, tok)
		}
	}

	for i, tok := range tokens {
		if _, err := signer.VerifyPath(tok, "/media/v1/assets/77/seg0.m4s", now.Add(time.Minute)); err != nil {
			t.Fatalf("VerifyPath(%d): %v", i, err)
		}
	}

	sh := &signer.shards[0]
	sh.mu.RLock()
	gotLen := len(sh.entries)
	_, oldestStillCached := sh.entries[tokens[0]]
	_, evictedBoundaryCached := sh.entries[tokens[overflow-1]]
	_, keptBoundaryCached := sh.entries[tokens[overflow]]
	_, newestCached := sh.entries[tokens[len(tokens)-1]]
	sh.mu.RUnlock()

	if gotLen != shardCap {
		t.Fatalf("shard 0 len = %d, want %d", gotLen, shardCap)
	}
	if oldestStillCached || evictedBoundaryCached {
		t.Fatalf("expected first %d tokens evicted from ring cache", overflow)
	}
	if !keptBoundaryCached || !newestCached {
		t.Fatalf("expected newest %d tokens retained in ring cache", shardCap)
	}

	// Evicted token must still verify cleanly via HMAC and re-enter cache.
	if _, err := signer.VerifyPath(tokens[0], "/media/v1/assets/77/seg0.m4s", now.Add(time.Minute)); err != nil {
		t.Fatalf("VerifyPath evicted token: %v", err)
	}

	// Concurrent stress under -race: Sign, VerifyPath, expiry eviction, and Rotate.
	done := make(chan struct{})
	const workers = 8
	errCh := make(chan error, workers)
	for w := 0; w < workers; w++ {
		go func(id int) {
			for i := 0; i < 400; i++ {
				tok := tokens[(id*37+i)%len(tokens)]
				if _, err := signer.VerifyPath(tok, "/media/v1/assets/77/seg0.m4s", now.Add(time.Minute)); err != nil {
					errCh <- err
					return
				}
			}
			errCh <- nil
		}(w)
	}
	go func() {
		defer close(done)
		for i := 0; i < 5; i++ {
			_ = signer.Rotate(KeyRing{ActiveEpoch: 2, Keys: map[uint32][]byte{1: k1, 2: k2}})
		}
	}()
	for w := 0; w < workers; w++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent VerifyPath error: %v", err)
		}
	}
	<-done
}

func TestTicketClaimsGrantFieldsRoundTripAndValidation(t *testing.T) {
	signer, err := NewSigner(KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte(strings.Repeat("g", 32))},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Unix(1_730_000_000, 0).UTC()

	want := Claims{
		UserID:         7,
		SessionID:      88,
		AssetID:        101,
		MediaRevision:  3,
		PolicyVersion:  2,
		AuthGen:        5,
		AllowedPrefix:  "/media/v1/assets/101/",
		AllowDirect:    false,
		AllowTranscode: true,
		AllowDownload:  false,
		MaxVideoWidth:  1920,
		MaxVideoHeight: 1080,
		MaxBitrateBPS:  4_000_000,
		AllowedProfile: "1080p-h264-aac-1920x1080-b4000-c2-d8-tm0-a1-sn",
	}
	tok, _, err := signer.Sign(want, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	got, err := signer.VerifyPath(tok, "/media/v1/assets/101/transcode/"+want.AllowedProfile+"/seg/0.m4s", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("VerifyPath: %v", err)
	}
	if got.AuthGen != want.AuthGen ||
		got.AllowDirect != want.AllowDirect ||
		got.AllowTranscode != want.AllowTranscode ||
		got.AllowDownload != want.AllowDownload ||
		got.MaxVideoWidth != want.MaxVideoWidth ||
		got.MaxVideoHeight != want.MaxVideoHeight ||
		got.MaxBitrateBPS != want.MaxBitrateBPS ||
		got.AllowedProfile != want.AllowedProfile {
		t.Fatalf("round-trip grant mismatch: got=%+v want=%+v", got, want)
	}

	// Reject negative auth_gen / grant bounds and unsafe AllowedProfile characters.
	for _, bad := range []Claims{
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", AuthGen: -1},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", MaxVideoWidth: -1},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", MaxVideoHeight: -1},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", MaxBitrateBPS: -100},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", AllowedProfile: "../evil"},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", LibraryID: -1},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", FileSize: -10},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", RelPath: "bad\x00path.mp4"},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", ETag: "\"bad\r\n\""},
		{UserID: 1, AssetID: 1, AllowedPrefix: "/media/v1/assets/1/", Container: "mp4\n"},
	} {
		if _, _, err := signer.Sign(bad, now, time.Minute); !errors.Is(err, ErrInvalidTicket) {
			t.Fatalf("Sign(%+v) = %v, want ErrInvalidTicket", bad, err)
		}
	}
}

func TestTicketClaimsDirectRouteRoundTripAndHelper(t *testing.T) {
	signer, err := NewSigner(KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte(strings.Repeat("r", 32))},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Unix(1_730_000_000, 0).UTC()

	wantETag := DirectETag(42, 3, 1048576)
	if wantETag != `"a42-r3-100000"` {
		t.Fatalf("DirectETag = %q, want %q", wantETag, `"a42-r3-100000"`)
	}
	want := Claims{
		UserID:        9,
		SessionID:     18,
		AssetID:       42,
		LibraryID:     5,
		RelPath:       "Movies/Arrival (2016)/Arrival.mkv",
		FileSize:      1048576,
		ETag:          wantETag,
		Container:     "mkv",
		MediaRevision: 3,
		AllowedPrefix: "/media/v1/assets/42/",
		AllowDirect:   true,
	}
	if !want.HasDirectRoute(42) || want.HasDirectRoute(43) || want.HasDirectRoute(0) {
		t.Fatalf("unexpected HasDirectRoute results for %+v", want)
	}
	if (Claims{AssetID: 42, LibraryID: 5, MediaRevision: 3}).HasDirectRoute(42) {
		t.Fatal("HasDirectRoute must require non-empty RelPath")
	}
	if (Claims{AssetID: 42, RelPath: "a.mp4", MediaRevision: 3}).HasDirectRoute(42) {
		t.Fatal("HasDirectRoute must require positive LibraryID")
	}
	if (Claims{AssetID: 42, LibraryID: 5, RelPath: "a.mp4"}).HasDirectRoute(42) {
		t.Fatal("HasDirectRoute must require positive MediaRevision")
	}

	tok, _, err := signer.Sign(want, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	got, err := signer.VerifyPath(tok, "/media/v1/assets/42/direct", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("VerifyPath: %v", err)
	}
	if !got.HasDirectRoute(42) ||
		got.LibraryID != want.LibraryID ||
		got.RelPath != want.RelPath ||
		got.FileSize != want.FileSize ||
		got.ETag != want.ETag ||
		got.Container != want.Container ||
		got.MediaRevision != want.MediaRevision {
		t.Fatalf("direct route round-trip mismatch: got=%+v want=%+v", got, want)
	}
}

func TestSignerStrictAuthGenEnforcement(t *testing.T) {
	k1 := bytes.Repeat([]byte("s"), 32)
	signer, err := NewSigner(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()

	zeroAG := Claims{
		UserID:        10,
		SessionID:     20,
		AssetID:       30,
		AllowedPrefix: "/media/v1/assets/30/",
	}
	if err := zeroAG.Validate(); err != nil {
		t.Fatalf("Validate(zeroAG) = %v, want nil", err)
	}
	if err := zeroAG.ValidateStrict(); !errors.Is(err, ErrMissingAuthGen) || !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("ValidateStrict(zeroAG) = %v, want ErrMissingAuthGen", err)
	}

	// Mint a legacy zero-AuthGen ticket before enabling strict mode.
	legacyTok, _, err := signer.Sign(zeroAG, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign legacy: %v", err)
	}
	if _, err := signer.VerifyPath(legacyTok, "/media/v1/assets/30/direct", now.Add(time.Minute)); err != nil {
		t.Fatalf("VerifyPath legacy before strict mode: %v", err)
	}

	// Enabling strict mode rejects zero-AuthGen on BOTH Sign and VerifyPath (including cache eviction).
	signer.SetRequireAuthGen(true)
	if _, _, err := signer.Sign(zeroAG, now, time.Hour); !errors.Is(err, ErrMissingAuthGen) {
		t.Fatalf("Sign(zeroAG) under strict mode = %v, want ErrMissingAuthGen", err)
	}
	if _, err := signer.VerifyPath(legacyTok, "/media/v1/assets/30/direct", now.Add(time.Minute)); !errors.Is(err, ErrMissingAuthGen) {
		t.Fatalf("VerifyPath(legacyTok) under strict mode = %v, want ErrMissingAuthGen", err)
	}

	// Non-zero AuthGen passes cleanly under strict mode.
	strictClaims := zeroAG
	strictClaims.AuthGen = 3
	tok, _, err := signer.Sign(strictClaims, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign(strictClaims) = %v", err)
	}
	got, err := signer.VerifyPath(tok, "/media/v1/assets/30/direct", now.Add(time.Minute))
	if err != nil || got.AuthGen != 3 {
		t.Fatalf("VerifyPath(strictClaims) = (%+v, %v), want AuthGen=3", got, err)
	}
}

func TestSignerCacheEpochSkipsStaleStoreAfterRotateOrPolicyChange(t *testing.T) {
	k1 := bytes.Repeat([]byte("a"), 32)
	k2 := bytes.Repeat([]byte("b"), 32)
	signer, err := NewSigner(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	claims := Claims{
		UserID:        1,
		SessionID:     2,
		AssetID:       3,
		AllowedPrefix: "/media/v1/assets/3/",
	}
	tok, signedClaims, err := signer.Sign(claims, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	// Simulate an in-flight VerifyPath capturing epoch before Rotate drops epoch 1.
	staleEpoch := signer.cacheEpoch.Load()
	if err := signer.Rotate(KeyRing{ActiveEpoch: 2, Keys: map[uint32][]byte{2: k2}}); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	signer.storeCache(tok, signedClaims, staleEpoch)
	if _, ok := signer.lookupCache(tok); ok {
		t.Fatal("stale storeCache after Rotate must be ignored")
	}
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/3/direct", now.Add(time.Minute)); !errors.Is(err, ErrUnknownEpoch) {
		t.Fatalf("VerifyPath after Rotate = %v, want ErrUnknownEpoch", err)
	}

	// Simulate an in-flight VerifyPath capturing epoch before SetRequireAuthGen(true).
	if err := signer.Rotate(KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: k1}}); err != nil {
		t.Fatalf("Rotate back: %v", err)
	}
	staleEpoch = signer.cacheEpoch.Load()
	signer.SetRequireAuthGen(true)
	signer.storeCache(tok, signedClaims, staleEpoch)
	if _, ok := signer.lookupCache(tok); ok {
		t.Fatal("stale storeCache after SetRequireAuthGen must be ignored")
	}
	if _, err := signer.VerifyPath(tok, "/media/v1/assets/3/direct", now.Add(time.Minute)); !errors.Is(err, ErrMissingAuthGen) {
		t.Fatalf("VerifyPath after SetRequireAuthGen = %v, want ErrMissingAuthGen", err)
	}
}
