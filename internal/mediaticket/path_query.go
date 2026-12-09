package mediaticket

import (
	"net/url"
	"strings"
)

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// IsSafePath reports whether p is a rooted URL path free of traversal segments
// ("." / ".."), empty double slashes, backslashes, query/fragment delimiters,
// control bytes, and percent-encoded path/NUL delimiters (%2e, %2f, %5c, %00).
func IsSafePath(p string) bool {
	n := len(p)
	if n == 0 || p[0] != '/' {
		return false
	}
	segStart := 1
	for i := 0; i < n; i++ {
		c := p[i]
		switch c {
		case '\\', '?', '#', 0, '\r', '\n':
			return false
		case '/':
			if i > 0 {
				if p[i-1] == '/' {
					return false
				}
				segLen := i - segStart
				if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
					return false
				}
			}
			segStart = i + 1
		case '%':
			if i+2 < n {
				h1 := asciiLowerByte(p[i+1])
				h2 := asciiLowerByte(p[i+2])
				if (h1 == '2' && (h2 == 'e' || h2 == 'f')) || (h1 == '5' && h2 == 'c') || (h1 == '0' && h2 == '0') {
					return false
				}
			}
		}
	}
	segLen := n - segStart
	if (segLen == 1 && p[segStart] == '.') || (segLen == 2 && p[segStart] == '.' && p[segStart+1] == '.') {
		return false
	}
	return true
}

// IsValidItemID reports whether itemID is a bounded, non-empty, single-segment
// identifier safe for embedding into an item-scoped ticket path prefix.
func IsValidItemID(itemID string) bool {
	if itemID == "" || len(itemID) > 128 || strings.TrimSpace(itemID) != itemID {
		return false
	}
	if itemID == "." || itemID == ".." {
		return false
	}
	return !strings.ContainsAny(itemID, "/\\?#%\x00\r\n ")
}

// ValidateItemPathPrefix reports whether pathPrefix is a safe, item-scoped
// media or artwork path prefix belonging to itemID.
func ValidateItemPathPrefix(itemID, pathPrefix string) bool {
	if !IsValidItemID(itemID) || !IsSafePath(pathPrefix) {
		return false
	}
	videoPrefix := "/emby/Videos/" + itemID + "/"
	imagePrefix := "/emby/Items/" + itemID + "/Images/"
	return strings.HasPrefix(pathPrefix, videoPrefix) || strings.HasPrefix(pathPrefix, imagePrefix)
}

func containsCaseInsensitiveASCII(s, lowerSubstr string) bool {
	n := len(lowerSubstr)
	if n == 0 || len(s) < n {
		return false
	}
	for i := 0; i <= len(s)-n; i++ {
		matched := true
		for j := 0; j < n; j++ {
			if asciiLowerByte(s[i+j]) != lowerSubstr[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// ExtractQueryParam inspects a raw URL query string for a case-insensitive
// goby_ticket parameter. It returns (token, present, valid) where present is
// true whenever any goby_ticket query entry was supplied, and valid is true
// only when exactly one non-empty token value is present in a well-formed
// query. Common unescaped query strings take a zero-allocation fast path.
func ExtractQueryParam(rawQuery string) (token string, present bool, valid bool) {
	if rawQuery == "" {
		return "", false, false
	}
	if strings.IndexAny(rawQuery, "%+;") < 0 {
		if !containsCaseInsensitiveASCII(rawQuery, QueryParam) {
			return "", false, false
		}
		var found string
		var count int
		for rest := rawQuery; rest != ""; {
			var pair string
			if idx := strings.IndexByte(rest, '&'); idx >= 0 {
				pair = rest[:idx]
				rest = rest[idx+1:]
			} else {
				pair = rest
				rest = ""
			}
			if pair == "" {
				continue
			}
			key, val, _ := strings.Cut(pair, "=")
			if strings.EqualFold(key, QueryParam) {
				count++
				if count > 1 {
					return "", true, false
				}
				found = val
			}
		}
		if count == 0 {
			return "", false, false
		}
		if strings.TrimSpace(found) == "" {
			return "", true, false
		}
		return found, true, true
	}
	parsed, err := url.ParseQuery(rawQuery)
	if err != nil {
		// Detect whether the malformed query attempted to carry a media ticket.
		if containsCaseInsensitiveASCII(rawQuery, QueryParam+"=") {
			return "", true, false
		}
		return "", false, false
	}
	var values []string
	for name, entries := range parsed {
		if strings.EqualFold(name, QueryParam) {
			values = append(values, entries...)
		}
	}
	if len(values) == 0 {
		return "", false, false
	}
	if len(values) != 1 || strings.TrimSpace(values[0]) == "" {
		return "", true, false
	}
	return values[0], true, true
}

// IsAuthQueryKey reports whether key names a sensitive credential or media
// ticket query parameter that must be stripped before forwarding or logging.
func IsAuthQueryKey(key string) bool {
	key = strings.TrimSpace(key)
	switch len(key) {
	case 5:
		return strings.EqualFold(key, "token")
	case 6:
		return strings.EqualFold(key, "apikey")
	case 7:
		return strings.EqualFold(key, "api_key")
	case 11:
		return strings.EqualFold(key, QueryParam)
	case 12:
		return strings.EqualFold(key, "x-emby-token") || strings.EqualFold(key, "access_token")
	case 13:
		return strings.EqualFold(key, "authorization")
	case 20:
		return strings.EqualFold(key, "x-mediabrowser-token")
	default:
		return false
	}
}

func isAuthPair(pair string) bool {
	if pair == "" {
		return false
	}
	key, _, _ := strings.Cut(pair, "=")
	if IsAuthQueryKey(key) {
		return true
	}
	if strings.IndexAny(key, "%+") >= 0 {
		if unescaped, err := url.QueryUnescape(key); err == nil && IsAuthQueryKey(unescaped) {
			return true
		}
	}
	return false
}

// StripAuthQueryParams removes all credential and media-ticket query parameters
// (case-insensitively, including percent-encoded keys and legacy ';'-separated
// sub-pairs) from rawQuery while preserving all other query parameters in order.
// Clean queries without auth parameters or semicolons return rawQuery unchanged
// with zero heap allocations.
func StripAuthQueryParams(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	hasSemi := strings.IndexByte(rawQuery, ';') >= 0
	if !hasSemi {
		needsStrip := false
		for rest := rawQuery; rest != ""; {
			var pair string
			if idx := strings.IndexByte(rest, '&'); idx >= 0 {
				pair = rest[:idx]
				rest = rest[idx+1:]
			} else {
				pair = rest
				rest = ""
			}
			if isAuthPair(pair) {
				needsStrip = true
				break
			}
		}
		if !needsStrip {
			return rawQuery
		}
	}

	var out strings.Builder
	out.Grow(len(rawQuery))
	for rest := rawQuery; rest != ""; {
		var pair string
		if idx := strings.IndexByte(rest, '&'); idx >= 0 {
			pair = rest[:idx]
			rest = rest[idx+1:]
		} else {
			pair = rest
			rest = ""
		}
		if pair == "" {
			continue
		}
		if hasSemi && strings.IndexByte(pair, ';') >= 0 {
			for subRest := pair; subRest != ""; {
				var sub string
				if idx := strings.IndexByte(subRest, ';'); idx >= 0 {
					sub = subRest[:idx]
					subRest = subRest[idx+1:]
				} else {
					sub = subRest
					subRest = ""
				}
				if sub == "" || isAuthPair(sub) {
					continue
				}
				if out.Len() > 0 {
					out.WriteByte('&')
				}
				out.WriteString(sub)
			}
			continue
		}
		if isAuthPair(pair) {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('&')
		}
		out.WriteString(pair)
	}
	return out.String()
}
