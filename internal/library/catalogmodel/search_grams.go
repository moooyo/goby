package catalogmodel

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxSearchGrams caps the distinct 2-rune bigrams emitted for the PostgreSQL
	// goby_search_grams(text) GIN index prefilter.
	MaxSearchGrams = 32

	// MaxSearchTermBytes bounds accepted search terms across catalog queries.
	MaxSearchTermBytes = 1024
)

var likeLiteralEscaper = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

// SearchGrams extracts up to MaxSearchGrams distinct lowercased 2-rune bigrams
// for the PostgreSQL goby_search_grams(text) GIN index prefilter when every
// rune in input has a 1-to-1 lowercase mapping (preserving exact ILIKE
// semantics for all ASCII, CJK, punctuation, and standard Latin terms).
//
// It returns nil when input has fewer than 2 runes, contains invalid UTF-8, or
// includes a rune whose lowercase folding is locale-sensitive or non-1:1.
func SearchGrams(input string) []string {
	runes := []rune(input)
	if len(runes) < 2 {
		return nil
	}
	lowered := make([]rune, len(runes))
	for i, r := range runes {
		if r < utf8.RuneSelf {
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			lowered[i] = r
			continue
		}
		switch r {
		case 'İ', 'ı', 'ß', 'ſ', 'K':
			return nil
		}
		lr := unicode.ToLower(r)
		if lr == unicode.ReplacementChar || len([]rune(strings.ToLower(string(r)))) != 1 {
			return nil
		}
		lowered[i] = lr
	}
	capHint := min(len(lowered)-1, MaxSearchGrams)
	seen := make(map[string]struct{}, capHint)
	grams := make([]string, 0, capHint)
	for i := 0; i < len(lowered)-1 && len(grams) < MaxSearchGrams; i++ {
		g := string(lowered[i : i+2])
		if _, dup := seen[g]; dup {
			continue
		}
		seen[g] = struct{}{}
		grams = append(grams, g)
	}
	return grams
}

// NormalizeSearchTerm validates that term is valid UTF-8, NUL-free, and within
// MaxSearchTermBytes before returning its whitespace-trimmed form.
func NormalizeSearchTerm(term string) (string, bool) {
	if len(term) > MaxSearchTermBytes || !utf8.ValidString(term) || strings.ContainsRune(term, '\x00') {
		return "", false
	}
	return strings.TrimSpace(term), true
}

// EscapeLikeLiteral escapes backslash, percent, and underscore metacharacters
// for PostgreSQL LIKE/ILIKE patterns paired with ESCAPE '\'.
func EscapeLikeLiteral(value string) string {
	if !strings.ContainsAny(value, `\%_`) {
		return value
	}
	return likeLiteralEscaper.Replace(value)
}

// LikeContainsPattern builds an escaped substring LIKE/ILIKE pattern ("%...%").
func LikeContainsPattern(value string) string {
	return "%" + EscapeLikeLiteral(value) + "%"
}

// LikePrefixPattern builds an escaped prefix LIKE/ILIKE pattern ("...%").
func LikePrefixPattern(value string) string {
	return EscapeLikeLiteral(value) + "%"
}
