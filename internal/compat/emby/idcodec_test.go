package emby

import (
	"math"
	"strings"
	"testing"
)

func TestEncodeDecodeHex32RoundTrip(t *testing.T) {
	cases := []int64{1, 2, 42, 1024, 1<<32 + 7, 1<<53 - 1, math.MaxInt64}
	for _, id := range cases {
		encoded := EncodeHex32(id)
		if len(encoded) != 32 {
			t.Fatalf("EncodeHex32(%d) len = %d, want 32", id, len(encoded))
		}
		got, err := DecodeHex32(encoded)
		if err != nil {
			t.Fatalf("DecodeHex32(%q) error: %v", encoded, err)
		}
		if got != id {
			t.Fatalf("round trip(%d): got %d", id, got)
		}
		// Uppercase and UUID-hyphenated forms must also decode cleanly.
		uuidForm := strings.ToUpper(encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32])
		gotUUID, err := DecodeHex32(uuidForm)
		if err != nil || gotUUID != id {
			t.Fatalf("DecodeHex32(uuid %q) = (%d, %v), want %d", uuidForm, gotUUID, err, id)
		}
	}
}

func TestParseFlexibleID(t *testing.T) {
	hex := EncodeHex32(987654321)
	if id, err := ParseFlexibleID(hex); err != nil || id != 987654321 {
		t.Fatalf("ParseFlexibleID(hex) = (%d, %v)", id, err)
	}
	if id, err := ParseFlexibleID("987654321"); err != nil || id != 987654321 {
		t.Fatalf("ParseFlexibleID(dec) = (%d, %v)", id, err)
	}
	for _, bad := range []string{"", "0", "-5", "not-an-id", strings.Repeat("0", 32), hex + "ff"} {
		if _, err := ParseFlexibleID(bad); err == nil {
			t.Fatalf("ParseFlexibleID(%q) expected error", bad)
		}
	}
}

func TestCollectionIDDisjointFromCatalogID(t *testing.T) {
	colHex := encodeEmbyCollectionID(42)
	itemHex := EncodeHex32(42)
	if colHex == itemHex {
		t.Fatalf("collection ID %q collided with catalog item ID", colHex)
	}
	if got, ok := decodeEmbyCollectionID(colHex); !ok || got != 42 {
		t.Fatalf("decodeEmbyCollectionID(%q) = (%d, %v), want (42, true)", colHex, got, ok)
	}
	if _, ok := decodeEmbyCollectionID(itemHex); ok {
		t.Fatalf("decodeEmbyCollectionID unexpectedly accepted catalog item ID %q", itemHex)
	}
	if _, err := DecodeHex32(colHex); err == nil {
		t.Fatalf("DecodeHex32 unexpectedly accepted collection ID %q", colHex)
	}
	if got, err := parseEmbyCollectionID(colHex); err != nil || got != 42 {
		t.Fatalf("parseEmbyCollectionID(colHex) = (%d, %v), want (42, nil)", got, err)
	}
	if got, err := parseEmbyCollectionID("42"); err != nil || got != 42 {
		t.Fatalf("parseEmbyCollectionID(dec) = (%d, %v), want (42, nil)", got, err)
	}
}

func TestDisjointIDNamespaces(t *testing.T) {
	itemHex := EncodeHex32(42)
	colHex := encodeEmbyCollectionID(42)
	libHex := EncodeLibraryID(42)
	entHex := EncodeEntityID(42)

	all := map[string]string{
		"item":       itemHex,
		"collection": colHex,
		"library":    libHex,
		"entity":     entHex,
	}
	seen := make(map[string]string, len(all))
	for kind, encoded := range all {
		if len(encoded) != hexIDLen {
			t.Fatalf("%s ID %q len = %d, want %d", kind, encoded, len(encoded), hexIDLen)
		}
		if prev, dup := seen[encoded]; dup {
			t.Fatalf("%s ID collided with %s ID: %q", kind, prev, encoded)
		}
		seen[encoded] = kind
	}

	if got, ok := DecodeLibraryID(libHex); !ok || got != 42 {
		t.Fatalf("DecodeLibraryID(%q) = (%d, %v), want (42, true)", libHex, got, ok)
	}
	if got, ok := DecodeEntityID(entHex); !ok || got != 42 {
		t.Fatalf("DecodeEntityID(%q) = (%d, %v), want (42, true)", entHex, got, ok)
	}
	for _, foreign := range []string{itemHex, colHex, entHex} {
		if _, ok := DecodeLibraryID(foreign); ok {
			t.Fatalf("DecodeLibraryID unexpectedly accepted %q", foreign)
		}
	}
	for _, foreign := range []string{itemHex, colHex, libHex} {
		if _, ok := DecodeEntityID(foreign); ok {
			t.Fatalf("DecodeEntityID unexpectedly accepted %q", foreign)
		}
	}
	for _, foreign := range []string{colHex, libHex, entHex} {
		if _, err := DecodeHex32(foreign); err == nil {
			t.Fatalf("DecodeHex32 unexpectedly accepted %q", foreign)
		}
	}

	// Standard third-party UUID PlaySessionId derives deterministically and stays scoped per user/session.
	uuid := "550e8400-e29b-41d4-a716-446655440000"
	id1, derived1, ok1 := parseOrDerivePlaySessionID(uuid, 7, 10)
	id2, derived2, ok2 := parseOrDerivePlaySessionID(strings.ToUpper(uuid), 7, 10)
	idOtherUser, _, ok3 := parseOrDerivePlaySessionID(uuid, 8, 10)
	if !ok1 || !derived1 || !ok2 || !derived2 || id1 <= 0 || id1 != id2 {
		t.Fatalf("parseOrDerivePlaySessionID UUID deterministic check failed: (%d,%v,%v) vs (%d,%v,%v)", id1, derived1, ok1, id2, derived2, ok2)
	}
	if !ok3 || idOtherUser == id1 {
		t.Fatalf("expected distinct derived PlaySessionId across users: got %d vs %d", id1, idOtherUser)
	}
	if parsed, derived, ok := parseOrDerivePlaySessionID(itemHex, 7, 10); !ok || derived || parsed != 42 {
		t.Fatalf("parseOrDerivePlaySessionID(hex32) = (%d, %v, %v), want (42, false, true)", parsed, derived, ok)
	}
}

func BenchmarkAppendHex32(b *testing.B) {
	var buf [32]byte
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = AppendHex32(buf[:0], int64(i+1))
	}
}
