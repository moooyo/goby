package emby

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strconv"
	"strings"
)

// ErrInvalidID indicates a malformed encoded Emby identifier.
var ErrInvalidID = errors.New("emby: invalid identifier")

const (
	hexDigits    = "0123456789abcdef"
	hexIDLen     = 32
	v1MagicUpper = 0x676f627900010000 // "goby" + version 1

	// Dedicated hex32 magic prefixes keep independent PostgreSQL IDENTITY
	// sequences (catalog_items, collections, libraries, entities) strictly
	// disjoint across ParentId and ItemId routes.
	embyCollectionMagicUpper uint64 = 0x676f627900010002
	embyLibraryMagicUpper    uint64 = 0x676f627900010003
	embyEntityMagicUpper     uint64 = 0x676f627900010004
)

// EncodeHex32 encodes a positive int64 canonical primary key into a
// deterministic, reversible 32-character lowercase hex identifier suitable for
// Emby/Jellyfin clients without requiring any mapping table.
//
// The 128-bit payload stores a fixed versioned prefix in the upper 64 bits and
// an invertible bijective mix of id in the lower 64 bits.
func EncodeHex32(id int64) string {
	var buf [hexIDLen]byte
	AppendHex32(buf[:0], id)
	return string(buf[:])
}

// AppendHex32 appends the 32-character lowercase hex ID for id into dst without
// allocating when cap(dst)-len(dst) >= 32.
func AppendHex32(dst []byte, id int64) []byte {
	var raw [16]byte
	binary.BigEndian.PutUint64(raw[0:8], v1MagicUpper)
	binary.BigEndian.PutUint64(raw[8:16], mix64(uint64(id)))

	var out [hexIDLen]byte
	for i, b := range raw {
		out[i*2] = hexDigits[b>>4]
		out[i*2+1] = hexDigits[b&0x0f]
	}
	return append(dst, out[:]...)
}

func parseRawHex32(s string) ([16]byte, bool) {
	var raw [16]byte
	n := 0
	var hi byte
	haveHi := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '-' {
			continue
		}
		v, ok := fromHexChar(c)
		if !ok {
			return raw, false
		}
		if !haveHi {
			hi = v
			haveHi = true
			continue
		}
		if n >= 16 {
			return raw, false
		}
		raw[n] = (hi << 4) | v
		n++
		haveHi = false
	}
	if haveHi || n != 16 {
		return raw, false
	}
	return raw, true
}

// DecodeHex32 decodes a 32-character hex identifier (with optional hyphen
// separators, case-insensitive) back to its canonical positive int64 primary key.
func DecodeHex32(s string) (int64, error) {
	raw, ok := parseRawHex32(s)
	if !ok || binary.BigEndian.Uint64(raw[0:8]) != v1MagicUpper {
		return 0, ErrInvalidID
	}
	id := int64(unmix64(binary.BigEndian.Uint64(raw[8:16])))
	if id <= 0 {
		return 0, ErrInvalidID
	}
	return id, nil
}

// ParseFlexibleID parses either a canonical positive base-10 int64 ID or an
// Emby 32-char hex ID.
func ParseFlexibleID(s string) (int64, error) {
	if s == "" {
		return 0, ErrInvalidID
	}
	if len(s) >= hexIDLen {
		if id, err := DecodeHex32(s); err == nil {
			return id, nil
		}
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, ErrInvalidID
	}
	return id, nil
}

func encodeTypedHex32(magic uint64, id int64) string {
	var raw [16]byte
	binary.BigEndian.PutUint64(raw[0:8], magic)
	binary.BigEndian.PutUint64(raw[8:16], uint64(id))
	var out [hexIDLen]byte
	for i, b := range raw {
		out[i*2] = hexDigits[b>>4]
		out[i*2+1] = hexDigits[b&0x0f]
	}
	return string(out[:])
}

func decodeTypedHex32(magic uint64, s string) (int64, bool) {
	raw, ok := parseRawHex32(strings.TrimSpace(s))
	if !ok || binary.BigEndian.Uint64(raw[0:8]) != magic {
		return 0, false
	}
	id := int64(binary.BigEndian.Uint64(raw[8:16]))
	return id, id > 0
}

// EncodeLibraryID encodes a positive library ID into the dedicated library
// hex32 namespace disjoint from catalog items, entities, and collections.
func EncodeLibraryID(id int64) string {
	return encodeTypedHex32(embyLibraryMagicUpper, id)
}

// DecodeLibraryID decodes a library hex32 identifier back to its canonical library ID.
func DecodeLibraryID(s string) (int64, bool) {
	return decodeTypedHex32(embyLibraryMagicUpper, s)
}

// EncodeEntityID encodes a positive entity ID (person, genre, studio) into the
// dedicated entity hex32 namespace disjoint from catalog items and libraries.
func EncodeEntityID(id int64) string {
	return encodeTypedHex32(embyEntityMagicUpper, id)
}

// DecodeEntityID decodes an entity hex32 identifier back to its canonical entity ID.
func DecodeEntityID(s string) (int64, bool) {
	return decodeTypedHex32(embyEntityMagicUpper, s)
}

func encodeEmbyCollectionID(id int64) string {
	return encodeTypedHex32(embyCollectionMagicUpper, id)
}

func decodeEmbyCollectionID(s string) (int64, bool) {
	return decodeTypedHex32(embyCollectionMagicUpper, s)
}

func parseEmbyCollectionID(raw string) (int64, error) {
	if id, ok := decodeEmbyCollectionID(raw); ok {
		return id, nil
	}
	return ParseFlexibleID(strings.TrimSpace(raw))
}

// parseOrDerivePlaySessionID parses a Goby-issued hex32/decimal PlaySessionId
// or, for third-party Emby clients that supply their own UUID/opaque string,
// derives a deterministic positive int64 scoped to (userID, authSessionID, raw).
// The third return value is true when the ID was derived rather than parsed.
func parseOrDerivePlaySessionID(raw string, userID, authSessionID int64) (id int64, derived bool, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false, false
	}
	if parsed, err := ParseFlexibleID(raw); err == nil {
		return parsed, false, true
	}
	if len(raw) > 128 {
		return 0, false, false
	}
	var hdr [16]byte
	binary.BigEndian.PutUint64(hdr[0:8], uint64(userID))
	binary.BigEndian.PutUint64(hdr[8:16], uint64(authSessionID))
	h := sha256.New()
	_, _ = h.Write(hdr[:])
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.ToLower(raw)))
	sum := h.Sum(nil)
	out := int64(binary.BigEndian.Uint64(sum[:8]) & 0x7fffffffffffffff)
	if out == 0 {
		out = 1
	}
	return out, true, true
}

// mix64 is a bijective SplitMix64-style permutation over uint64.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// unmix64 is the exact algebraic inverse of mix64.
func unmix64(x uint64) uint64 {
	x ^= x>>31 ^ x>>62
	x *= 0x319642b2d24d8ec3
	x ^= x>>27 ^ x>>54
	x *= 0x96de1b173f119089
	x ^= x>>30 ^ x>>60
	return x
}

func fromHexChar(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
