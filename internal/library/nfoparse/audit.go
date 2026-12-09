package nfoparse

import (
	"bytes"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	// AuditCodeTitleYearDisagreement flags a series NFO whose title and year
	// disagree with its physical directory leaf name.
	AuditCodeTitleYearDisagreement = "title_year_disagreement"
	// AuditCodeSharedDeclaration flags a series NFO disagreement corroborated
	// by another self-consistent physical series directory declaring the same
	// show and provider ID.
	AuditCodeSharedDeclaration = "shared_declaration_disagreement"
)

var (
	auditLeafPattern = regexp.MustCompile(`^(.+) \(([0-9]{4})\)$`)
	auditIMDbPattern = regexp.MustCompile(`^tt[0-9]{7,16}$`)
)

// SeriesAuditWarning describes an advisory series NFO disagreement, not a
// verdict on item identity.
type SeriesAuditWarning struct {
	ItemID              string `json:"ItemId"`
	Code                string `json:"Code"`
	CorroboratingItemID string `json:"CorroboratingItemId,omitempty"`
}

// SeriesAuditClaim captures normalized directory and NFO identity claims for
// cross-series NFO corroboration.
type SeriesAuditClaim struct {
	ItemID, DirectoryID, FileID, DirectoryTitle string
	DirectoryYear, Year                         int
	Titles                                      [2]string
	IDs, DeclaredIDs                            [3]string // IMDb, TMDB, TVDB.
	ConflictingIDs                              bool
}

// ParseSeriesAuditClaim parses a raw <tvshow> NFO document, observes all
// declared provider IDs (including superseded ones) to detect conflicts, and
// constructs a SeriesAuditClaim. Callers may pass a Unicode normalizer (such as
// NFC) or nil.
func ParseSeriesAuditClaim(data []byte, itemID, directoryID, fileID, leaf string, normalizer func(string) string) (SeriesAuditClaim, bool) {
	var seen [3]string
	var conflicting bool
	value, err := ParseWithProviderDeclarations(bytes.NewReader(data), func(key, value string) {
		provider, id := AuditProviderID(key, value)
		if id != "" {
			conflicting = conflicting || seen[provider] != "" && seen[provider] != id
			seen[provider] = id
		}
	})
	if err != nil || value.Kind != KindTVShow {
		return SeriesAuditClaim{}, false
	}
	claim := NewSeriesAuditClaim(itemID, directoryID, fileID, leaf, &value, normalizer)
	claim.DeclaredIDs, claim.ConflictingIDs = seen, conflicting
	return claim, true
}

// NewSeriesAuditClaim extracts a SeriesAuditClaim from a directory leaf name
// and parsed Document. Callers may pass a Unicode normalizer (such as NFC) or nil.
func NewSeriesAuditClaim(itemID, directoryID, fileID, leaf string, doc *Document, normalizer func(string) string) SeriesAuditClaim {
	claim := SeriesAuditClaim{ItemID: itemID, DirectoryID: directoryID, FileID: fileID}
	if parts := auditLeafPattern.FindStringSubmatch(SanitizeAuditTitle(leaf, normalizer)); len(parts) != 0 {
		claim.DirectoryTitle = parts[1]
		claim.DirectoryYear, _ = strconv.Atoi(parts[2])
		if auditLeafPattern.MatchString(claim.DirectoryTitle) {
			claim.DirectoryTitle = ""
		}
		switch strings.ToLower(claim.DirectoryTitle) {
		case "tv", "tv shows", "tvshows", "television", "series", "shows", "unknown", "misc", "剧集", "电视剧", "未知":
			claim.DirectoryTitle = ""
		}
	}
	if doc == nil {
		return claim
	}
	if doc.ProductionYear != nil && (doc.PremiereDate == nil || doc.PremiereDate.Year() == *doc.ProductionYear) {
		claim.Year = *doc.ProductionYear
	}
	claim.Titles = [2]string{SanitizeAuditTitle(doc.Name, normalizer), SanitizeAuditTitle(doc.OriginalTitle, normalizer)}
	for _, provider := range [...]string{"Imdb", "Tmdb", "Tvdb"} {
		if index, id := AuditProviderID(provider, doc.ProviderIDs[provider]); id != "" {
			claim.IDs[index] = id
		}
	}
	return claim
}

// AuditProviderID validates and canonicalizes an IMDb, TMDB, or TVDB ID for
// series audit corroboration, returning its provider slot index (0, 1, or 2)
// and canonical ID or ("") if opaque/invalid.
func AuditProviderID(provider, id string) (int, string) {
	switch provider {
	case "Imdb":
		if auditIMDbPattern.MatchString(id) && strings.Trim(id[2:], "0") != "" {
			return 0, id
		}
	case "Tmdb":
		return 1, AuditNumericID(id)
	case "Tvdb":
		return 2, AuditNumericID(id)
	}
	return 0, ""
}

// SanitizeAuditTitle collapses whitespace (optionally applying normalizer first)
// and rejects overlong (>1024 bytes) or control-character titles.
func SanitizeAuditTitle(value string, normalizer func(string) string) string {
	if normalizer != nil {
		value = normalizer(value)
	}
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > MaxNameBytes || strings.ContainsFunc(value, unicode.IsControl) {
		return ""
	}
	return value
}

// AuditNumericID canonicalizes a positive base-10 int64 ASCII ID by stripping
// leading zeros, returning "" for zero, negative, signed, non-ASCII, or
// overflowing values.
func AuditNumericID(value string) string {
	if value == "" || len(value) > 19 || strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' }) {
		return ""
	}
	if id, err := strconv.ParseInt(value, 10, 64); err == nil && id > 0 {
		return strconv.FormatInt(id, 10)
	}
	return ""
}

// Comparable reports whether claim carries both a valid directory title/year
// and a valid NFO title/year suitable for disagreement detection.
func (claim SeriesAuditClaim) Comparable() bool {
	return claim.DirectoryID != "" && claim.DirectoryTitle != "" && claim.DirectoryYear >= 1900 && claim.DirectoryYear <= 2100 &&
		claim.Year >= 1900 && claim.Year <= 2100 && (claim.Titles[0] != "" || claim.Titles[1] != "")
}

// HasTitle reports whether title case-insensitively matches either the primary
// or original title in claim.
func (claim SeriesAuditClaim) HasTitle(title string) bool {
	return title != "" && (strings.EqualFold(title, claim.Titles[0]) || strings.EqualFold(title, claim.Titles[1]))
}

// Corroborates reports whether other is an independent, self-consistent series
// directory sharing the same year, title, and at least one comparable provider
// ID with claim without any conflicting provider declarations.
func (claim SeriesAuditClaim) Corroborates(other SeriesAuditClaim) bool {
	if claim.ConflictingIDs || other.ConflictingIDs || claim.DirectoryID == other.DirectoryID || claim.FileID == other.FileID ||
		claim.Year != other.Year || !other.HasTitle(other.DirectoryTitle) ||
		!(other.HasTitle(claim.Titles[0]) || other.HasTitle(claim.Titles[1])) {
		return false
	}
	shared := false
	for provider, id := range claim.IDs {
		if a, b := claim.DeclaredIDs[provider], other.DeclaredIDs[provider]; a != "" && b != "" && a != b {
			return false
		}
		if id == "" || other.IDs[provider] == "" {
			continue
		}
		if id != other.IDs[provider] {
			return false
		}
		shared = true
	}
	return shared
}

// SeriesAuditWarnings computes sorted, scan-order-independent audit warnings
// across a set of freshly observed series claims.
func SeriesAuditWarnings(claims []SeriesAuditClaim) []SeriesAuditWarning {
	warnings := []SeriesAuditWarning{}
	var corroborators []SeriesAuditClaim
	for _, claim := range claims {
		if claim.Comparable() && claim.DirectoryYear == claim.Year && claim.HasTitle(claim.DirectoryTitle) {
			corroborators = append(corroborators, claim)
		}
	}
	for _, claim := range claims {
		if !claim.Comparable() || claim.Year-claim.DirectoryYear >= -1 && claim.Year-claim.DirectoryYear <= 1 || claim.HasTitle(claim.DirectoryTitle) {
			continue
		}
		warning := SeriesAuditWarning{ItemID: claim.ItemID, Code: AuditCodeTitleYearDisagreement}
		for _, other := range corroborators {
			if (warning.CorroboratingItemID == "" || other.ItemID < warning.CorroboratingItemID) && claim.Corroborates(other) {
				warning.Code = AuditCodeSharedDeclaration
				warning.CorroboratingItemID = other.ItemID
			}
		}
		warnings = append(warnings, warning)
	}
	slices.SortFunc(warnings, func(a, b SeriesAuditWarning) int { return strings.Compare(a.ItemID, b.ItemID) })
	return warnings
}
