package catalogmodel

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxSortFields = 8

var canonicalSortFields = map[string]string{
	"sortname":          "SortName",
	"name":              "Name",
	"datecreated":       "DateCreated",
	"indexnumber":       "IndexNumber",
	"productionyear":    "ProductionYear",
	"premieredate":      "PremiereDate",
	"dateplayed":        "DatePlayed",
	"playcount":         "PlayCount",
	"communityrating":   "CommunityRating",
	"runtime":           "Runtime",
	"parentindexnumber": "ParentIndexNumber",
	"album":             "Album",
	"artist":            "Artist",
	"albumartist":       "AlbumArtist",
}

// SortFold performs locale-independent Unicode simple lowercase folding,
// matching PostgreSQL's goby_sort_fold(text). Pure ASCII inputs avoid UTF-8
// rune decoding and do not allocate when already lowercase.
func SortFold(input string) string {
	hasUpper := false
	for i := 0; i < len(input); i++ {
		c := input[i]
		if c >= utf8.RuneSelf {
			return strings.ToLower(input)
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	for i := 0; i < len(input); i++ {
		c := input[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

// GeneratedSortName derives a catalog sort key from name by applying SortFold
// and stripping the first matching whitespace-delimited leading article from
// leadingArticles, matching PostgreSQL's goby_generated_sort_name(name, words, false).
func GeneratedSortName(name string, leadingArticles ...string) string {
	return generatedSortName(name, leadingArticles, false)
}

// GeneratedSortNamePreservingCase derives a catalog sort key like
// GeneratedSortName while preserving the original casing of name, matching
// PostgreSQL's goby_generated_sort_name(name, words, true) for auxiliary items.
func GeneratedSortNamePreservingCase(name string, leadingArticles ...string) string {
	return generatedSortName(name, leadingArticles, true)
}

func generatedSortName(name string, leadingArticles []string, preserveCase bool) string {
	original := name
	if !preserveCase {
		original = SortFold(name)
	}
	if len(leadingArticles) == 0 {
		return original
	}
	candidate := strings.TrimFunc(original, unicode.IsSpace)
	if candidate == "" {
		return original
	}
	candidateRunes := []rune(candidate)
	for _, word := range leadingArticles {
		wordRunes := []rune(word)
		wordLen := len(wordRunes)
		if wordLen == 0 || len(candidateRunes) <= wordLen {
			continue
		}
		if !unicode.IsSpace(candidateRunes[wordLen]) {
			continue
		}
		if SortFold(string(candidateRunes[:wordLen])) != SortFold(word) {
			continue
		}
		remaining := strings.TrimFunc(string(candidateRunes[wordLen:]), unicode.IsSpace)
		if remaining != "" {
			return remaining
		}
	}
	return original
}

// NormalizeSortSpec validates and canonicalizes comma-separated item sort
// fields and sort directions. Empty sortBy defaults to "SortName" and empty
// sortOrder defaults to "ASC".
func NormalizeSortSpec(sortBy, sortOrder string) (string, string, bool) {
	if strings.TrimSpace(sortBy) == "" {
		sortBy = "SortName"
	}
	fields := strings.Split(sortBy, ",")
	if len(fields) > maxSortFields {
		return "", "", false
	}
	seen := make(map[string]bool, len(fields))
	for i, field := range fields {
		canonical := canonicalSortFields[SortFold(strings.TrimSpace(field))]
		if canonical == "" || seen[canonical] {
			return "", "", false
		}
		seen[canonical] = true
		fields[i] = canonical
	}
	if strings.TrimSpace(sortOrder) == "" {
		sortOrder = "ASC"
	}
	directions := strings.Split(sortOrder, ",")
	if len(directions) != 1 && len(directions) != len(fields) {
		return "", "", false
	}
	for i, direction := range directions {
		switch SortFold(strings.TrimSpace(direction)) {
		case "asc", "ascending":
			directions[i] = "ASC"
		case "desc", "descending":
			directions[i] = "DESC"
		default:
			return "", "", false
		}
	}
	return strings.Join(fields, ","), strings.Join(directions, ","), true
}

// SortUsesUserData reports whether a canonical comma-separated sort-field list
// depends on per-user playback history (DatePlayed or PlayCount).
func SortUsesUserData(canonicalSortBy string) bool {
	for _, field := range strings.Split(canonicalSortBy, ",") {
		if field == "DatePlayed" || field == "PlayCount" {
			return true
		}
	}
	return false
}
