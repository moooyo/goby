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

func BenchmarkAppendHex32(b *testing.B) {
	var buf [32]byte
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = AppendHex32(buf[:0], int64(i+1))
	}
}
