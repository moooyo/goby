package mediaticket

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRoundTripAndTTLBounds(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	signer, err := NewSigner()
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.Now = func() time.Time { return baseTime }

	want := Claims{
		SessionID:  "sess-123",
		UserID:     "user-456",
		ItemID:     "item-789",
		PathPrefix: "/emby/Videos/item-789/",
	}

	for _, ttl := range []time.Duration{MinTTL, 5 * time.Minute, DefaultTTL, MaxTTL} {
		token, issued, err := signer.IssueWithClaims(want, ttl)
		if err != nil {
			t.Fatalf("IssueWithClaims(ttl=%v): %v", ttl, err)
		}
		got, err := signer.Verify(token, baseTime)
		if err != nil {
			t.Fatalf("Verify(ttl=%v): %v", ttl, err)
		}
		if got != issued ||
			got.SessionID != want.SessionID || got.UserID != want.UserID ||
			got.ItemID != want.ItemID || got.PathPrefix != want.PathPrefix ||
			got.ExpiresUnix != baseTime.Add(ttl).Unix() {
			t.Fatalf("round-trip claims mismatch: got %+v, issued %+v, want %+v", got, issued, want)
		}
	}

	for _, badTTL := range []time.Duration{-time.Second, 0, 999 * time.Millisecond, MaxTTL + time.Second, time.Hour} {
		if _, err := signer.Issue(want, badTTL); !errors.Is(err, ErrInvalidTTL) {
			t.Fatalf("Issue(badTTL=%v): err = %v, want ErrInvalidTTL", badTTL, err)
		}
	}

	// Invalid claims rejected.
	for _, bad := range []Claims{
		{SessionID: "", ItemID: "item-1", PathPrefix: "/emby/Videos/item-1/"},
		{SessionID: "sess-1", ItemID: " ", PathPrefix: "/emby/Videos/item-1/"},
		{SessionID: "sess-1", ItemID: "item-1", PathPrefix: "relative/path"},
		{SessionID: "sess-1", ItemID: "item-1", PathPrefix: "/emby/Videos/../secret/"},
	} {
		if _, err := signer.Issue(bad, DefaultTTL); !errors.Is(err, ErrInvalidClaim) {
			t.Fatalf("Issue(%+v): err = %v, want ErrInvalidClaim", bad, err)
		}
	}

	// Nil signer safety.
	var nilSigner *Signer
	if _, err := nilSigner.Issue(want, DefaultTTL); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilSigner.Issue err = %v, want ErrInvalid", err)
	}
	if _, err := nilSigner.Verify("abc.def", baseTime); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nilSigner.Verify err = %v, want ErrInvalid", err)
	}
	if _, ok := nilSigner.CachedClaims("abc.def"); ok {
		t.Fatal("nilSigner.CachedClaims returned true")
	}
}

func TestTamperAndKeyRotationRejection(t *testing.T) {
	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	signerA, err := NewSigner()
	if err != nil {
		t.Fatalf("NewSigner A: %v", err)
	}
	signerA.Now = func() time.Time { return baseTime }

	signerB, err := NewSigner()
	if err != nil {
		t.Fatalf("NewSigner B: %v", err)
	}
	keyA := signerA.Key()
	keyB := signerB.Key()
	if bytes.Equal(keyA[:], keyB[:]) {
		t.Fatal("two CSPRNG signers generated identical keys")
	}

	token, err := signerA.Issue(Claims{
		SessionID:  "sess-1",
		UserID:     "user-1",
		ItemID:     "item-1",
		PathPrefix: "/emby/Videos/item-1/",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	if _, err := signerB.Verify(token, baseTime); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Verify with rotated key: err = %v, want ErrInvalid", err)
	}

	payloadB64, sigB64, _ := strings.Cut(token, ".")

	rawPayload, _ := base64.RawURLEncoding.DecodeString(payloadB64)
	tamperedPayload := strings.Replace(string(rawPayload), "item-1", "item-2", 1)
	tamperedToken := base64.RawURLEncoding.EncodeToString([]byte(tamperedPayload)) + "." + sigB64
	if _, err := signerA.Verify(tamperedToken, baseTime); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Verify tampered payload: err = %v, want ErrInvalid", err)
	}

	rawSig, _ := base64.RawURLEncoding.DecodeString(sigB64)
	rawSig[len(rawSig)-1] ^= 0x01
	tamperedSigToken := payloadB64 + "." + base64.RawURLEncoding.EncodeToString(rawSig)
	if _, err := signerA.Verify(tamperedSigToken, baseTime); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Verify tampered signature: err = %v, want ErrInvalid", err)
	}

	for _, malformed := range []string{
		"",
		payloadB64,
		"." + sigB64,
		payloadB64 + ".",
		token + ".extra",
		payloadB64 + "." + sigB64 + "=",
		payloadB64 + "." + base64.RawURLEncoding.EncodeToString(rawSig[:16]),
		strings.Repeat("a", maxTokenLen+1),
	} {
		if _, err := signerA.Verify(malformed, baseTime); !errors.Is(err, ErrInvalid) {
			t.Fatalf("Verify(%q): err = %v, want ErrInvalid", malformed, err)
		}
	}
}

func TestExpiryAndCacheEviction(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	signer, err := NewSigner()
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.Now = func() time.Time { return baseTime }

	tok, err := signer.Issue(Claims{
		SessionID:  "sess-exp",
		UserID:     "user-exp",
		ItemID:     "item-exp",
		PathPrefix: "/emby/Videos/item-exp/",
	}, 60*time.Second)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}

	if _, err := signer.VerifyPath(tok, "/emby/Videos/item-exp/seg0.m4s", baseTime.Add(59*time.Second)); err != nil {
		t.Fatalf("VerifyPath at t+59s: %v", err)
	}
	if _, cached := signer.CachedClaims(tok); !cached {
		t.Fatal("expected verified token in cache")
	}
	if _, err := signer.VerifyPath(tok, "/emby/Videos/item-exp/seg0.m4s", baseTime.Add(60*time.Second)); !errors.Is(err, ErrExpired) {
		t.Fatalf("VerifyPath at t+60s: err = %v, want ErrExpired", err)
	}
	if _, cached := signer.CachedClaims(tok); cached {
		t.Fatal("expired token was not evicted from cache")
	}
}

func TestSharedSecretAndRawKeyConstructors(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	sharedSecret := []byte(strings.Repeat("replica-secret-0123456789abcdef!", 2))

	ephemeralA, err := NewSignerWithSecret(nil)
	if err != nil {
		t.Fatalf("NewSignerWithSecret(nil): %v", err)
	}
	ephemeralB, err := NewSignerWithSecret([]byte{})
	if err != nil {
		t.Fatalf("NewSignerWithSecret(empty): %v", err)
	}
	keyA, keyB := ephemeralA.Key(), ephemeralB.Key()
	if bytes.Equal(keyA[:], keyB[:]) {
		t.Fatal("empty secrets should generate distinct CSPRNG keys")
	}

	for _, short := range [][]byte{[]byte("x"), []byte(strings.Repeat("s", KeyBytes-1))} {
		if _, err := NewSignerWithSecret(short); !errors.Is(err, ErrSecretTooShort) {
			t.Fatalf("NewSignerWithSecret(len=%d) err = %v, want ErrSecretTooShort", len(short), err)
		}
	}

	s1, err := NewSignerWithSecret(sharedSecret)
	if err != nil {
		t.Fatalf("NewSignerWithSecret s1: %v", err)
	}
	s2, err := NewSignerWithSecret(sharedSecret)
	if err != nil {
		t.Fatalf("NewSignerWithSecret s2: %v", err)
	}
	k1, k2 := s1.Key(), s2.Key()
	if !bytes.Equal(k1[:], k2[:]) {
		t.Fatal("replicas with identical shared secret derived different keys")
	}
	if bytes.Equal(k1[:], sharedSecret[:KeyBytes]) {
		t.Fatal("derived key must use SHA-256 domain separation, not raw secret bytes")
	}

	tok, _, err := s1.IssueAt(Claims{
		SessionID:  "sess-ha",
		UserID:     "user-ha",
		ItemID:     "item-ha",
		PathPrefix: "/emby/Videos/item-ha/",
	}, 5*time.Minute, baseTime)
	if err != nil {
		t.Fatalf("IssueAt: %v", err)
	}
	if _, err := s2.VerifyPath(tok, "/emby/Videos/item-ha/master.m3u8", baseTime.Add(time.Minute)); err != nil {
		t.Fatalf("cross-replica VerifyPath: %v", err)
	}

	if _, err := NewSignerWithKey([]byte("too-short")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("NewSignerWithKey(short) err = %v, want ErrInvalid", err)
	}
	sRaw, err := NewSignerWithKey(k1[:])
	if err != nil {
		t.Fatalf("NewSignerWithKey: %v", err)
	}
	if _, err := sRaw.Verify(tok, baseTime); err != nil {
		t.Fatalf("NewSignerWithKey Verify: %v", err)
	}
}

func TestPathSafetyAndItemPrefixValidation(t *testing.T) {
	safePaths := []string{
		"/",
		"/emby/Videos/item-1/",
		"/emby/Videos/item-1/hls2/p1/video/seg0.m4s",
		"/emby/Items/item-1/Images/Primary",
		"/emby/Videos/item.with.dots/stream.mp4",
	}
	for _, p := range safePaths {
		if !IsSafePath(p) {
			t.Fatalf("IsSafePath(%q) = false, want true", p)
		}
	}

	unsafePaths := []string{
		"",
		"emby/Videos/item-1/",
		"/emby/Videos//item-1/",
		"/emby/Videos/./item-1/",
		"/emby/Videos/../item-1/",
		"/emby/Videos/item-1/.",
		"/emby/Videos/item-1/..",
		"/emby/Videos/item-1/%2e%2e/secret",
		"/emby/Videos/item-1/%2E/secret",
		"/emby/Videos/item-1/%2f/secret",
		"/emby/Videos/item-1/%5C/secret",
		"/emby/Videos/item-1/%00/secret",
		"/emby/Videos/item-1\\secret",
		"/emby/Videos/item-1?a=1",
		"/emby/Videos/item-1#frag",
		"/emby/Videos/item-1\x00",
		"/emby/Videos/item-1\r\n",
	}
	for _, p := range unsafePaths {
		if IsSafePath(p) {
			t.Fatalf("IsSafePath(%q) = true, want false", p)
		}
	}

	// ValidateItemPathPrefix
	if !ValidateItemPathPrefix("movie-99", "/emby/Videos/movie-99/") {
		t.Fatal("expected valid video prefix")
	}
	if !ValidateItemPathPrefix("movie-99", "/emby/Items/movie-99/Images/Primary") {
		t.Fatal("expected valid image prefix")
	}
	for _, tc := range [][2]string{
		{"", "/emby/Videos//"},
		{"..", "/emby/Videos/../"},
		{"movie/99", "/emby/Videos/movie/99/"},
		{"movie-99", "/emby/Videos/movie-100/"},
		{"movie-99", "/emby/Videos/movie-99/../movie-100/"},
		{"movie-99", "/admin/v1/users"},
	} {
		if ValidateItemPathPrefix(tc[0], tc[1]) {
			t.Fatalf("ValidateItemPathPrefix(%q, %q) = true, want false", tc[0], tc[1])
		}
	}

	// Segment-boundary MatchesPath
	c := Claims{PathPrefix: "/emby/Items/item-1/Images/Primary"}
	if !c.MatchesPath("/emby/Items/item-1/Images/Primary") {
		t.Fatal("exact path should match")
	}
	if !c.MatchesPath("/emby/Items/item-1/Images/Primary/0") {
		t.Fatal("child path should match")
	}
	if c.MatchesPath("/emby/Items/item-1/Images/PrimaryEvil") {
		t.Fatal("prefix confusion should not match")
	}
}

func TestExtractQueryParamAndStripAuthQueryParams(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		token   string
		present bool
		valid   bool
	}{
		{"", "", false, false},
		{"DeviceId=d1", "", false, false},
		{"goby_ticket=abc.def&DeviceId=d1", "abc.def", true, true},
		{"DeviceId=d1&GOBY_TICKET=abc.def", "abc.def", true, true},
		{"DeviceId=d1&goby_ticket=abc%2Edef", "abc.def", true, true},
		{"goby_ticket=a.b&goby_ticket=c.d", "", true, false},
		{"goby_ticket=", "", true, false},
		{"goby_ticket=a.b;DeviceId=d1", "", true, false},
		{"goby_ticket=%ZZ", "", true, false},
	} {
		gotTok, gotPres, gotVal := ExtractQueryParam(tc.raw)
		if gotTok != tc.token || gotPres != tc.present || gotVal != tc.valid {
			t.Fatalf("ExtractQueryParam(%q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.raw, gotTok, gotPres, gotVal, tc.token, tc.present, tc.valid)
		}
	}

	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"DeviceId=d1&PlaySessionId=p1", "DeviceId=d1&PlaySessionId=p1"},
		{"DeviceId=d1&api_key=secret&PlaySessionId=p1", "DeviceId=d1&PlaySessionId=p1"},
		{"API_KEY=secret&goby_ticket=tok.sig&X-Emby-Token=t&token=x&access_token=y&authorization=z&x-mediabrowser-token=m&apikey=k&Keep=1", "Keep=1"},
		{"DeviceId=d1&%61pi_key=secret&Keep=2", "DeviceId=d1&Keep=2"},
		{"DeviceId=d1;api_key=secret&Keep=3", "DeviceId=d1&Keep=3"},
	} {
		if got := StripAuthQueryParams(tc.raw); got != tc.want {
			t.Fatalf("StripAuthQueryParams(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestConcurrentVerifyAndCacheEvictionRace(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	signer, err := NewSigner()
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.Now = func() time.Time { return baseTime }

	// Issue > total cache capacity (16 * 64 = 1024) to force ring evictions under concurrency.
	const totalTokens = 1200
	tokens := make([]string, totalTokens)
	paths := make([]string, totalTokens)
	for i := 0; i < totalTokens; i++ {
		itemID := fmt.Sprintf("item-%d", i)
		prefix := "/emby/Videos/" + itemID + "/"
		tok, err := signer.Issue(Claims{
			SessionID:  fmt.Sprintf("sess-%d", i),
			UserID:     "user-1",
			ItemID:     itemID,
			PathPrefix: prefix,
		}, 5*time.Minute)
		if err != nil {
			t.Fatalf("Issue(%d): %v", i, err)
		}
		tokens[i] = tok
		paths[i] = prefix + "seg0.m4s"
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < totalTokens; i++ {
				idx := (i + worker*131) % totalTokens
				if _, err := signer.VerifyPath(tokens[idx], paths[idx], baseTime.Add(time.Minute)); err != nil {
					t.Errorf("VerifyPath(%d): %v", idx, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestHotVerifyAndQueryScanZeroAllocs(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	signer, err := NewSigner()
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	signer.Now = func() time.Time { return baseTime }

	tok, err := signer.Issue(Claims{
		SessionID:  "sess-hot",
		UserID:     "user-hot",
		ItemID:     "item-hot",
		PathPrefix: "/emby/Videos/item-hot/",
	}, DefaultTTL)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	rawQuery := "DeviceId=dev-1&" + QueryParam + "=" + tok + "&PlaySessionId=play-1"
	reqPath := "/emby/Videos/item-hot/hls2/s1/multiaudio/video/seg00012.m4s"

	// Warm the verified cache once.
	if _, err := signer.VerifyPath(tok, reqPath, baseTime); err != nil {
		t.Fatalf("warm VerifyPath: %v", err)
	}

	allocs := testing.AllocsPerRun(100, func() {
		extracted, present, valid := ExtractQueryParam(rawQuery)
		if !present || !valid {
			t.Fatal("ExtractQueryParam failed")
		}
		if _, err := signer.VerifyPath(extracted, reqPath, baseTime); err != nil {
			t.Fatalf("VerifyPath failed: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("hot ExtractQueryParam+VerifyPath allocated %.2f allocs/op, want 0", allocs)
	}

	cleanQuery := "DeviceId=dev-1&PlaySessionId=play-1"
	stripAllocs := testing.AllocsPerRun(100, func() {
		if got := StripAuthQueryParams(cleanQuery); got != cleanQuery {
			t.Fatalf("StripAuthQueryParams changed clean query: %q", got)
		}
	})
	if stripAllocs != 0 {
		t.Fatalf("StripAuthQueryParams(clean) allocated %.2f allocs/op, want 0", stripAllocs)
	}
}

func BenchmarkMediaTicketVerifyHot(b *testing.B) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	signer, err := NewSigner()
	if err != nil {
		b.Fatalf("NewSigner: %v", err)
	}
	signer.Now = func() time.Time { return baseTime }

	tok, err := signer.Issue(Claims{
		SessionID:  "sess-bench",
		UserID:     "user-bench",
		ItemID:     "item-bench",
		PathPrefix: "/emby/Videos/item-bench/",
	}, DefaultTTL)
	if err != nil {
		b.Fatalf("Issue: %v", err)
	}
	rawQuery := "DeviceId=dev-1&" + QueryParam + "=" + tok + "&PlaySessionId=play-1"
	reqPath := "/emby/Videos/item-bench/hls2/s1/multiaudio/video/seg00012.m4s"

	// Warm verified cache.
	if _, err := signer.VerifyPath(tok, reqPath, baseTime); err != nil {
		b.Fatalf("warm VerifyPath: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		extracted, present, valid := ExtractQueryParam(rawQuery)
		if !present || !valid {
			b.Fatal("ExtractQueryParam failed")
		}
		if _, err := signer.VerifyPath(extracted, reqPath, baseTime); err != nil {
			b.Fatalf("VerifyPath: %v", err)
		}
	}
}
