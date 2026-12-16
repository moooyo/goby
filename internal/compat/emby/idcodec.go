package emby

import (
	"encoding/binary"
	"encoding/hex"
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

	// embyCollectionMagicUpper distinguishes collection/playlist hex32 IDs from
	// catalog item and library hex32 IDs (which use v1MagicUpper) so independent
	// PostgreSQL IDENTITY sequences never collide in ParentId or ItemId.
	embyCollectionMagicUpper uint64 = 0x676f627900010002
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

// DecodeHex32 decodes a 32-character hex identifier (with optional hyphen
// separators, case-insensitive) back to its canonical positive int64 primary key.
func DecodeHex32(s string) (int64, error) {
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
			return 0, ErrInvalidID
		}
		if !haveHi {
			hi = v
			haveHi = true
			continue
		}
		if n >= 16 {
			return 0, ErrInvalidID
		}
		raw[n] = (hi << 4) | v
		n++
		haveHi = false
	}
	if haveHi || n != 16 {
		return 0, ErrInvalidID
	}
	if binary.BigEndian.Uint64(raw[0:8]) != v1MagicUpper {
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

func encodeEmbyCollectionID(id int64) string {
	var raw [16]byte
	binary.BigEndian.PutUint64(raw[0:8], embyCollectionMagicUpper)
	binary.BigEndian.PutUint64(raw[8:16], uint64(id))
	return hex.EncodeToString(raw[:])
}

func decodeEmbyCollectionID(s string) (int64, bool) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(s), "-", "")
	if len(cleaned) != hexIDLen {
		return 0, false
	}
	raw, err := hex.DecodeString(cleaned)
	if err != nil || len(raw) != 16 || binary.BigEndian.Uint64(raw[0:8]) != embyCollectionMagicUpper {
		return 0, false
	}
	id := int64(binary.BigEndian.Uint64(raw[8:16]))
	return id, id > 0
}

func parseEmbyCollectionID(raw string) (int64, error) {
	if id, ok := decodeEmbyCollectionID(raw); ok {
		return id, nil
	}
	return ParseFlexibleID(strings.TrimSpace(raw))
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
