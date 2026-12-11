package catalog

import "github.com/moooyo/goby/internal/kernel/textfold"

func normalizeSearchText(s string) string {
	return textfold.NormalizeSearchText(s)
}

func levenshteinWithin(a, b []rune, maxDist int) int {
	return textfold.LevenshteinWithin(a, b, maxDist)
}
