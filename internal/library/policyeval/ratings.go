// Package policyeval provides pure, stdlib-only user-policy evaluation,
// parental rating ranking and threshold matching, blocked-tags and unrated-item
// visibility rules, allowed-library resolution, parameterized policy SQL
// builders, and item sort-order / query-clause validation helpers with zero OS,
// database, or HTTP dependencies.
package policyeval

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxLibraryIDInputLimit bounds a batch of requested library IDs.
	MaxLibraryIDInputLimit = 4096
	// MaxLibraryIDBytes caps a single library or subject identifier in bytes.
	MaxLibraryIDBytes = 256
)

// ContentPolicy captures the five content-filtering dimensions of a managed
// user policy without depending on identity or storage packages.
type ContentPolicy struct {
	ExcludedSubFolders         []string
	MaxParentalRating          *int
	AllowTagOrRating           bool
	BlockedTags                []string
	IsTagBlockingModeInclusive bool
	IncludeTags                []string
	BlockUnratedItems          []string
}

// ItemFacts describes an item and its ancestry chain (nearest first) for pure
// in-memory content-policy evaluation.
type ItemFacts struct {
	// Type is the canonical catalog item type (e.g. Movie, Series, Episode, Folder).
	Type string
	// IsTrailer indicates an active trailer extra resource on this item.
	IsTrailer bool
	// AncestorIDs lists item IDs from the item itself up through its parents.
	AncestorIDs []string
	// AncestorPaths lists paths from the item itself up through its parents.
	AncestorPaths []string
	// AncestorTags lists all tags attached to the item or any of its ancestors.
	AncestorTags []string
	// NearestOfficialRating is the nearest non-blank OfficialRating walking up
	// from the item through its ancestors, or empty if unrated.
	NearestOfficialRating string
	// HasPendingLocalMetadata is true when any ancestor has pending NFO ingest
	// or a stale episode pair binding.
	HasPendingLocalMetadata bool
}

// ParentalRatingEntry pairs a canonical uppercase rating label with its numeric
// parental severity rank pinned by metadata-m5b-metadata-editor.json.
type ParentalRatingEntry struct {
	Label string
	Rank  int
}

var parentalRatingTable = []ParentalRatingEntry{
	{"TV-Y", 1},
	{"APPROVED", 1},
	{"G", 1},
	{"E", 1},
	{"EC", 1},
	{"TV-G", 1},
	{"TV-Y7", 3},
	{"TV-Y7-FV", 4},
	{"PG", 5},
	{"TV-PG", 5},
	{"PG-13", 7},
	{"T", 7},
	{"TV-14", 8},
	{"R", 9},
	{"M", 9},
	{"TV-MA", 9},
	{"NC-17", 10},
	{"AO", 15},
	{"RP", 15},
	{"UR", 15},
	{"X", 15},
	{"XXX", 15},
}

var parentalRatingMap = func() map[string]int {
	m := make(map[string]int, len(parentalRatingTable))
	for _, entry := range parentalRatingTable {
		m[entry.Label] = entry.Rank
	}
	return m
}()

// ParentalRatingTable returns a copy of the canonical rating-to-rank table.
func ParentalRatingTable() []ParentalRatingEntry {
	out := make([]ParentalRatingEntry, len(parentalRatingTable))
	copy(out, parentalRatingTable)
	return out
}

// NormalizeOfficialRating trims whitespace and uppercases an OfficialRating
// label, matching SQL upper(btrim(...)).
func NormalizeOfficialRating(rating string) string {
	return strings.ToUpper(strings.TrimSpace(rating))
}

// ParentalRatingRank returns the canonical numeric severity rank for rating.
// Unknown or blank ratings return (0, false) so unknown rating vocabularies
// cannot silently bypass a configured parental ceiling.
func ParentalRatingRank(rating string) (int, bool) {
	normalized := NormalizeOfficialRating(rating)
	if normalized == "" {
		return 0, false
	}
	rank, ok := parentalRatingMap[normalized]
	return rank, ok
}

// MatchesParentalCeiling reports whether rating satisfies a configured
// maxParentalRating ceiling. A blank rating is treated as absent (subject only
// to BlockUnratedItems); a non-blank unknown rating is denied.
func MatchesParentalCeiling(rating string, maxParentalRating *int) bool {
	if maxParentalRating == nil {
		return true
	}
	normalized := NormalizeOfficialRating(rating)
	if normalized == "" {
		return true
	}
	rank, ok := parentalRatingMap[normalized]
	return ok && rank <= *maxParentalRating
}

// IsUnratedMarker reports whether rating is empty or one of the explicit
// unrated sentinel markers (UR, NR, UNRATED, NOT RATED).
func IsUnratedMarker(rating string) bool {
	switch NormalizeOfficialRating(rating) {
	case "", "UR", "NR", "UNRATED", "NOT RATED":
		return true
	default:
		return false
	}
}

// UnratedCategory maps an item type (and optional active trailer extra flag)
// to its BlockUnratedItems policy category.
func UnratedCategory(itemType string, isTrailer bool) string {
	switch itemType {
	case "Movie":
		return "Movie"
	case "Series", "Season", "Episode":
		return "Series"
	case "Audio", "MusicAlbum", "MusicArtist", "MusicVideo":
		return "Music"
	default:
		if isTrailer {
			return "Trailer"
		}
		return "Other"
	}
}

// IsOrganizationalContainer reports whether itemType is a navigable container
// exempt from rating and allow-tag content predicates (children are filtered
// independently).
func IsOrganizationalContainer(itemType string) bool {
	switch itemType {
	case "CollectionFolder", "Folder", "Playlist", "BoxSet":
		return true
	default:
		return false
	}
}

// NormalizeTag normalizes a tag name for case-insensitive trimmed matching,
// matching SQL lower(btrim(value)).
func NormalizeTag(tag string) string {
	return strings.ToLower(strings.TrimSpace(tag))
}

// HasUnrestrictedContent reports whether policy imposes none of the five
// content-filtering restrictions (excluded subfolders, parental rating ceiling,
// unrated item blocks, blocked tags, or required include tags).
func HasUnrestrictedContent(policy ContentPolicy) bool {
	return len(policy.ExcludedSubFolders) == 0 && policy.MaxParentalRating == nil &&
		len(policy.BlockUnratedItems) == 0 && len(policy.BlockedTags) == 0 && len(policy.IncludeTags) == 0
}

// EffectiveDenyTags returns the active tag deny list. When inclusive tag
// blocking mode is enabled, BlockedTags acts as an allow list instead.
func EffectiveDenyTags(policy ContentPolicy) []string {
	if policy.IsTagBlockingModeInclusive || len(policy.BlockedTags) == 0 {
		return nil
	}
	return append([]string(nil), policy.BlockedTags...)
}

// EffectiveAllowTags returns the combined tag allow list (IncludeTags plus
// BlockedTags when IsTagBlockingModeInclusive is set).
func EffectiveAllowTags(policy ContentPolicy) []string {
	allowTags := append([]string{}, policy.IncludeTags...)
	if policy.IsTagBlockingModeInclusive {
		allowTags = append(allowTags, policy.BlockedTags...)
	}
	return allowTags
}

func anyNormalizedTagMatch(itemTags, policyTags []string) bool {
	if len(itemTags) == 0 || len(policyTags) == 0 {
		return false
	}
	wanted := make(map[string]struct{}, len(policyTags))
	for _, tag := range policyTags {
		wanted[NormalizeTag(tag)] = struct{}{}
	}
	for _, tag := range itemTags {
		if _, ok := wanted[NormalizeTag(tag)]; ok {
			return true
		}
	}
	return false
}

// EvaluateItemContent evaluates the five content-filtering rules of policy
// against item using the exact semantics of ItemPolicySQL.
func EvaluateItemContent(policy ContentPolicy, item ItemFacts) bool {
	if HasUnrestrictedContent(policy) {
		return true
	}
	pendingMatchesAll := policy.MaxParentalRating != nil || len(policy.BlockedTags) != 0 || len(policy.IncludeTags) != 0
	if pendingMatchesAll && item.HasPendingLocalMetadata {
		return false
	}
	if len(policy.ExcludedSubFolders) != 0 {
		for _, id := range item.AncestorIDs {
			if slices.Contains(policy.ExcludedSubFolders, id) {
				return false
			}
		}
		for _, p := range item.AncestorPaths {
			if slices.Contains(policy.ExcludedSubFolders, p) {
				return false
			}
		}
	}
	if denyTags := EffectiveDenyTags(policy); len(denyTags) != 0 {
		if anyNormalizedTagMatch(item.AncestorTags, denyTags) {
			return false
		}
	}
	unratedBlocked := false
	if len(policy.BlockUnratedItems) != 0 {
		category := UnratedCategory(item.Type, item.IsTrailer)
		unratedBlocked = slices.Contains(policy.BlockUnratedItems, category)
		if !pendingMatchesAll && unratedBlocked && item.HasPendingLocalMetadata {
			return false
		}
	}
	if IsOrganizationalContainer(item.Type) {
		return true
	}

	hasRatingCheck := policy.MaxParentalRating != nil || len(policy.BlockUnratedItems) != 0
	ratingOK := true
	if policy.MaxParentalRating != nil {
		ratingOK = ratingOK && MatchesParentalCeiling(item.NearestOfficialRating, policy.MaxParentalRating)
	}
	if len(policy.BlockUnratedItems) != 0 && unratedBlocked {
		ratingOK = ratingOK && !IsUnratedMarker(item.NearestOfficialRating)
	}

	allowTags := EffectiveAllowTags(policy)
	if len(allowTags) == 0 {
		return !hasRatingCheck || ratingOK
	}
	tagsOK := anyNormalizedTagMatch(item.AncestorTags, allowTags)
	if !hasRatingCheck {
		return tagsOK
	}
	if policy.AllowTagOrRating {
		return ratingOK || tagsOK
	}
	return ratingOK && tagsOK
}

// ValidLibraryIdentifier reports whether value is a bounded, trimmed,
// control-character-free UTF-8 library or subject identifier.
func ValidLibraryIdentifier(value string) bool {
	return len(value) > 0 && len(value) <= MaxLibraryIDBytes && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) < 0
}

// HasLibraryAccess reports whether a subject with (allFolders, enabledFolders)
// is granted access to libraryID (excluding special synthetic collection roots,
// which callers handle separately).
func HasLibraryAccess(allFolders bool, enabledFolders []string, libraryID string) bool {
	if allFolders {
		return true
	}
	return slices.Contains(enabledFolders, libraryID)
}

// ResolveAllowedLibraries filters requestedIDs to only the library IDs granted
// by (allFolders, enabledFolders). The returned map is bounded by requestedIDs
// and never leaks unrequested policy entries.
func ResolveAllowedLibraries(allFolders bool, enabledFolders, requestedIDs []string) map[string]bool {
	allowed := make(map[string]bool, len(requestedIDs))
	for _, id := range requestedIDs {
		if _, exists := allowed[id]; !exists {
			allowed[strings.Clone(id)] = allFolders
		}
	}
	if !allFolders {
		for _, id := range enabledFolders {
			if granted, requested := allowed[id]; requested && !granted {
				allowed[strings.Clone(id)] = true
			}
		}
		for id, granted := range allowed {
			if !granted {
				delete(allowed, id)
			}
		}
	}
	return allowed
}

// CanAccessCollection evaluates collection ACL visibility (public, owner,
// explicit share, or administrator).
func CanAccessCollection(isAdmin bool, userID string, isPublic bool, ownerID string, sharedUserIDs []string) bool {
	if isAdmin || isPublic {
		return true
	}
	if userID == "" {
		return false
	}
	return ownerID == userID || slices.Contains(sharedUserIDs, userID)
}
