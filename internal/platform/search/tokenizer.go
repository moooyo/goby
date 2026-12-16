package search

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/kernel/textfold"
)

const maxPrefixChars = 12

// foldText normalizes input using a zero-overhead ASCII fast path and falls
// back to internal/kernel/textfold for Unicode accents, fullwidth ASCII,
// Latin ligatures, and Traditional->Simplified CJK folding.
func foldText(input string) string {
	if input == "" {
		return ""
	}
	isASCII := true
	needsNorm := false
	lastSpace := true
	for i := 0; i < len(input); i++ {
		c := input[i]
		if c >= 128 {
			isASCII = false
			break
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			lastSpace = false
		} else if c == ' ' && !lastSpace {
			lastSpace = true
		} else {
			needsNorm = true
		}
	}
	if !isASCII {
		return textfold.NormalizeSearchText(input)
	}
	if !needsNorm {
		if lastSpace {
			return strings.TrimRight(input, " ")
		}
		return input
	}

	var b strings.Builder
	b.Grow(len(input))
	lastSpace = true
	for i := 0; i < len(input); i++ {
		c := input[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte(c + ('a' - 'A'))
			lastSpace = false
		} else if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	out := b.String()
	if len(out) > 0 && out[len(out)-1] == ' ' {
		out = out[:len(out)-1]
	}
	return out
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}

// isCJKScript returns true strictly for CJK, Kana, and Hangul ideographic and
// syllabic scripts. Accented Latin runes return false so they are tokenized as
// normal folded word tokens rather than 1-char CJK bigrams.
func isCJKScript(r rune) bool {
	return (r >= 0x3040 && r <= 0x30FF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF)
}

func hasCJKScript(s string) bool {
	if isPureASCII(s) {
		return false
	}
	for _, r := range s {
		if isCJKScript(r) {
			return true
		}
	}
	return false
}

// extractFoldTokensFolded splits already-folded text into alphanumeric word tokens.
func extractFoldTokensFolded(folded string) []string {
	if folded == "" {
		return nil
	}
	if isPureASCII(folded) {
		var out []string
		start := -1
		for i := 0; i < len(folded); i++ {
			c := folded[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
				if start < 0 {
					start = i
				}
			} else if start >= 0 {
				out = append(out, folded[start:i])
				start = -1
			}
		}
		if start >= 0 {
			out = append(out, folded[start:])
		}
		return out
	}

	var out []string
	start := -1
	for i, r := range folded {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out = append(out, folded[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, folded[start:])
	}
	return out
}

// extractCJKBigramsFolded extracts CJK bigrams (or single rune when run length == 1)
// from already-folded text.
func extractCJKBigramsFolded(folded string) []string {
	if folded == "" || isPureASCII(folded) {
		return nil
	}
	var out []string
	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		if len(run) == 1 {
			out = append(out, string(run[0]))
		} else {
			for i := 0; i+1 < len(run); i++ {
				out = append(out, string(run[i:i+2]))
			}
		}
		run = run[:0]
	}
	for _, r := range folded {
		if isCJKScript(r) {
			run = append(run, r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

// takePrefixRunes returns the first up to maxRunes Unicode scalar values of s.
func takePrefixRunes(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// extractEdgePrefixesFolded emits deduplicated edge prefixes (1..=maxPrefixChars)
// for both the full folded string and each individual non-CJK word token so
// type-ahead queries like "matr" match "The Matrix" and "knigh" match "The Dark Knight".
func extractEdgePrefixesFolded(folded string) []string {
	if folded == "" {
		return nil
	}
	seen := make(map[string]struct{}, 24)
	out := make([]string, 0, 24)

	pushPrefixes := func(src string) {
		count := 0
		for i, r := range src {
			if count >= maxPrefixChars {
				break
			}
			end := i + utf8.RuneLen(r)
			count++
			prefix := src[:end]
			if strings.TrimSpace(prefix) == "" {
				continue
			}
			if _, ok := seen[prefix]; !ok {
				seen[prefix] = struct{}{}
				out = append(out, prefix)
			}
		}
	}

	pushPrefixes(folded)
	for _, word := range extractFoldTokensFolded(folded) {
		if !hasCJKScript(word) {
			pushPrefixes(word)
		}
	}
	return out
}

func appendUniqueStrings(dst []string, seen map[string]struct{}, src []string) []string {
	for _, s := range src {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		dst = append(dst, s)
	}
	return dst
}
