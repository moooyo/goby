package streamhttp

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
)

// FormatQuotedETag wraps tag in HTTP ETag double quotes.
func FormatQuotedETag(tag string) string {
	return `"` + tag + `"`
}

// SHA256Hex returns the lowercase hexadecimal SHA-256 digest of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SHA256StringHex returns the lowercase hexadecimal SHA-256 digest of s.
func SHA256StringHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// SHA256ETag returns a quoted strong ETag containing the lowercase hex SHA-256
// digest of data.
func SHA256ETag(data []byte) string {
	return strconv.Quote(SHA256Hex(data))
}

// ValidLowerSHA256Hex reports whether value is a 64-character lowercase hex
// SHA-256 digest.
func ValidLowerSHA256Hex(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// MatchETagWeak reports whether header (e.g. an If-None-Match header value)
// matches etag under weak comparison (RFC 9110 Section 8.8.3.2), including
// wildcard "*".
func MatchETagWeak(header, etag string) bool {
	if header == "" || etag == "" {
		return false
	}
	target := strings.TrimPrefix(etag, "W/")
	for _, value := range strings.Split(header, ",") {
		value = strings.TrimSpace(value)
		if value == "*" || strings.TrimPrefix(value, "W/") == target {
			return true
		}
	}
	return false
}

// MatchETagStrong reports whether header (e.g. an If-Match header value)
// matches strong quoted etag under strong comparison (RFC 9110 Section 8.8.3.2),
// including wildcard "*". Weak entity tags ("W/...") never satisfy strong
// comparison.
func MatchETagStrong(header, etag string) bool {
	if header == "" || etag == "" || strings.HasPrefix(etag, "W/") {
		return false
	}
	for _, value := range strings.Split(header, ",") {
		if value = strings.TrimSpace(value); value == "*" || value == etag {
			return true
		}
	}
	return false
}

// IfNoneMatch evaluates all If-None-Match header values in h against etag
// using weak ETag comparison.
func IfNoneMatch(h http.Header, etag string) bool {
	values := h.Values("If-None-Match")
	if len(values) == 0 {
		return false
	}
	return MatchETagWeak(strings.Join(values, ","), etag)
}

// IfMatchStrong evaluates all If-Match header values in h against strong etag.
// It reports whether an If-Match header was present and, if so, whether it matched.
func IfMatchStrong(h http.Header, etag string) (present bool, matched bool) {
	values, ok := h["If-Match"]
	if !ok {
		return false, false
	}
	return true, MatchETagStrong(strings.Join(values, ","), etag)
}
