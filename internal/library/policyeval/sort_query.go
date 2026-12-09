package policyeval

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// SeriesDisplayOrderUnmappedRank sorts unmapped episodes in an explicitly
	// selected alternate order after all admitted provider ordinals.
	SeriesDisplayOrderUnmappedRank = "2147483647"

	// MaxQueryLimit caps the page size accepted by item queries.
	MaxQueryLimit = 1000
	// DefaultQueryLimit is applied when a query leaves Limit at zero.
	DefaultQueryLimit = 100
	// MaxFilterValues caps multi-value filter slices (genre/tag/studio/person/album IDs).
	MaxFilterValues = 1024
	// MaxEntityFilterNameBytes caps a single entity filter name in bytes.
	MaxEntityFilterNameBytes = 65536
	// MaxPrefixBoundBytes caps name/artist prefix filter strings.
	MaxPrefixBoundBytes = 256
	// MaxExcludeItemTypes caps the ExcludeItemTypes slice length.
	MaxExcludeItemTypes = 32
	// MaxFilterYears caps the Years filter slice length.
	MaxFilterYears = 256
	// MaxExtendedVideoTypes caps the ExtendedVideoTypes slice length.
	MaxExtendedVideoTypes = 5
)

var canonicalItemTypes = map[string]string{
	"collectionfolder": "CollectionFolder",
	"folder":           "Folder",
	"movie":            "Movie",
	"series":           "Series",
	"season":           "Season",
	"episode":          "Episode",
	"video":            "Video",
	"audio":            "Audio",
	"musicalbum":       "MusicAlbum",
	"musicartist":      "MusicArtist",
	"playlist":         "Playlist",
	"boxset":           "BoxSet",
	"musicvideo":       "MusicVideo",
	"trailer":          "Trailer",
}

var canonicalMediaTypes = map[string]string{
	"audio": "Audio",
	"video": "Video",
}

var canonicalExtendedVideoTypes = map[string]string{
	"none":          "None",
	"hdr10":         "Hdr10",
	"hdr10plus":     "Hdr10Plus",
	"hyperloggamma": "HyperLogGamma",
	"dolbyvision":   "DolbyVision",
}

// ValidSeriesDisplayOrder reports whether value is one of the supported series
// episode display orders (Aired, Dvd, Absolute).
func ValidSeriesDisplayOrder(value string) bool {
	return value == "Aired" || value == "Dvd" || value == "Absolute"
}

// SeriesDisplayOrderRankSQL builds the CASE expression resolving an episode's
// alternate-order ordinal or sentinel unmapped rank.
func SeriesDisplayOrderRankSQL(order, ordinal string) string {
	return "(CASE WHEN " + order + " IN ('Dvd','Absolute') THEN COALESCE(" + ordinal + "," + SeriesDisplayOrderUnmappedRank + ") END)"
}

// SeriesDisplayOrderFallbackSQL returns value only when rank is NULL (aired order).
func SeriesDisplayOrderFallbackSQL(rank, value string) string {
	return "(CASE WHEN " + rank + " IS NULL THEN " + value + " END)"
}

// SeriesDisplayOrderSequenceSQL builds the ORDER BY clause shared by series
// traversal and episode browsing.
func SeriesDisplayOrderSequenceSQL(rank, season, episode, name, id, direction string) string {
	clauses := []string{
		"NULLIF(" + rank + "," + SeriesDisplayOrderUnmappedRank + ") " + direction + " NULLS LAST",
		SeriesDisplayOrderFallbackSQL(rank, season) + " " + direction + " NULLS LAST",
		SeriesDisplayOrderFallbackSQL(rank, episode) + " " + direction + " NULLS LAST",
		SeriesDisplayOrderFallbackSQL(rank, name) + " " + direction + " NULLS LAST",
		id + " " + direction,
	}
	return strings.Join(clauses, ", ")
}

// SeriesDisplayOrderBrowseQuery reports whether an item browse query should
// honor a series' configured alternate display order.
func SeriesDisplayOrderBrowseQuery(parentID string, includeItemTypes []string, sortBy string) bool {
	if parentID == "" || len(includeItemTypes) != 1 || includeItemTypes[0] != "Episode" {
		return false
	}
	field, _, _ := strings.Cut(sortBy, ",")
	return field == "SortName" || field == "IndexNumber" || field == "ParentIndexNumber"
}

// NavigationNumberSQL builds a guarded JSONB numeric extraction expression.
func NavigationNumberSQL(object, field string) string {
	return "(CASE WHEN jsonb_typeof(" + object + "->'" + field + "')='number' THEN (" + object + "->>'" + field + "')::numeric END)"
}

// MusicArtistSortSQL emits the scalar subquery selecting an item's first
// effective music artist or album-artist display name for sorting and prefix
// bounds. role must be a package-owned constant ("Artist" or "AlbumArtist").
func MusicArtistSortSQL(role, effectiveMusicAlbumArtistItemSQL string) string {
	owner, group := "i.id", "1"
	if role == "AlbumArtist" {
		owner, group = effectiveMusicAlbumArtistItemSQL, "2"
	}
	return `(SELECT lower(association.display_name) FROM item_entities association
			JOIN catalog_entities entity ON entity.id=association.entity_id
			WHERE association.item_id=` + owner + ` AND entity.kind='MusicArtist'
			AND association.credit_group=` + group + ` AND association.credit_type=` + SQLString(role) + `
			ORDER BY association.position,entity.id LIMIT 1)`
}

// OrderSQLSpec configures BuildItemOrderSQL with package-owned SQL column
// expressions and canonicalized sort parameters.
type OrderSQLSpec struct {
	SortBy                           string
	SortOrder                        string
	UserParameter                    int
	DisplayRankSQL                   string
	ItemMetadataColumn               string
	PhysicalMusicAlbumIDSQL          string
	EffectiveMusicAlbumArtistItemSQL string
}

// BuildItemOrderSQL compiles canonicalized comma-separated SortBy and SortOrder
// lists into a deterministic PostgreSQL ORDER BY clause with index-friendly
// fast paths for SortName and DateCreated.
func BuildItemOrderSQL(spec OrderSQLSpec) string {
	fields, directions := strings.Split(spec.SortBy, ","), strings.Split(spec.SortOrder, ",")
	clauses := make([]string, 0, len(fields)+2)
	displayRank := spec.DisplayRankSQL
	if displayRank != "" {
		clauses = append(clauses, "NULLIF("+displayRank+","+SeriesDisplayOrderUnmappedRank+") "+directions[0]+" NULLS LAST")
	}
	lastDirection := "ASC"
	for index, field := range fields {
		direction := directions[0]
		if len(directions) > 1 {
			direction = directions[index]
		}
		lastDirection = direction
		column := "lower(i.sort_name)"
		switch field {
		case "Name":
			column = "lower(i.name)"
		case "DateCreated":
			column = "i.created_at"
		case "IndexNumber":
			parentIndex := "i.parent_index_number"
			if displayRank != "" {
				parentIndex = SeriesDisplayOrderFallbackSQL(displayRank, parentIndex)
			}
			clauses = append(clauses, parentIndex+" "+direction)
			column = "i.index_number"
		case "ParentIndexNumber":
			column = "i.parent_index_number"
		case "Album":
			column = `(SELECT lower(music_album.name) FROM items music_album WHERE music_album.id=` + spec.PhysicalMusicAlbumIDSQL + `)`
		case "Artist", "AlbumArtist":
			column = MusicArtistSortSQL(field, spec.EffectiveMusicAlbumArtistItemSQL)
		case "CommunityRating":
			column = NavigationNumberSQL(spec.ItemMetadataColumn, "CommunityRating")
		case "Runtime":
			column = NavigationNumberSQL("i.media", "DurationTicks")
		case "ProductionYear":
			column = "(CASE WHEN jsonb_typeof(" + spec.ItemMetadataColumn + "->'ProductionYear') = 'number' THEN (" + spec.ItemMetadataColumn + "->>'ProductionYear')::numeric END)"
		case "PremiereDate":
			column = "(CASE WHEN jsonb_typeof(" + spec.ItemMetadataColumn + "->'PremiereDate') = 'string' THEN NULLIF(" + spec.ItemMetadataColumn + "->>'PremiereDate', '')::timestamptz END)"
		case "DatePlayed":
			column = fmt.Sprintf("(SELECT data.last_played_at FROM user_item_data data WHERE data.item_id = i.id AND data.user_id = $%d::text)", spec.UserParameter)
		case "PlayCount":
			column = fmt.Sprintf("COALESCE((SELECT data.play_count FROM user_item_data data WHERE data.item_id = i.id AND data.user_id = $%d::text), 0)", spec.UserParameter)
		}
		if displayRank != "" {
			column = SeriesDisplayOrderFallbackSQL(displayRank, column)
			clauses = append(clauses, column+" "+direction+" NULLS LAST")
		} else if column == "lower(i.sort_name)" {
			clauses = append(clauses, `lower(i.sort_name) COLLATE "C" `+direction)
		} else if column == "i.created_at" {
			clauses = append(clauses, "i.created_at "+direction)
		} else {
			clauses = append(clauses, column+" "+direction+" NULLS LAST")
		}
	}
	idTiebreak := "i.id " + lastDirection
	if displayRank == "" && len(fields) == 1 && (fields[0] == "" || fields[0] == "SortName") {
		idTiebreak = `i.id COLLATE "C" ` + lastDirection
	}
	return strings.Join(append(clauses, idTiebreak), ", ")
}

// NormalizeQueryValues validates and deduplicates values against a lowercase
// lookup table of canonical values.
func NormalizeQueryValues(values []string, allowed map[string]string) ([]string, bool) {
	normalized := make([]string, 0, len(values))
	seen := make(map[string]bool, len(values))
	for _, value := range values {
		canonical, ok := allowed[strings.ToLower(strings.TrimSpace(value))]
		if !ok {
			return nil, false
		}
		if !seen[canonical] {
			normalized = append(normalized, canonical)
			seen[canonical] = true
		}
	}
	return normalized, true
}

// NormalizeItemTypes validates and canonicalizes catalog item types.
func NormalizeItemTypes(values []string) ([]string, bool) {
	return NormalizeQueryValues(values, canonicalItemTypes)
}

// NormalizeMediaTypes validates and canonicalizes media type filter values.
func NormalizeMediaTypes(values []string) ([]string, bool) {
	return NormalizeQueryValues(values, canonicalMediaTypes)
}

// NormalizeExtendedVideoTypes validates and canonicalizes HDR/extended video
// range filter values.
func NormalizeExtendedVideoTypes(values []string) ([]string, bool) {
	return NormalizeQueryValues(values, canonicalExtendedVideoTypes)
}

// NormalizeEntityKind canonicalizes singular or plural catalog entity kinds.
func NormalizeEntityKind(kind string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "genre", "genres":
		return "Genre", true
	case "tag", "tags":
		return "Tag", true
	case "studio", "studios":
		return "Studio", true
	case "person", "persons":
		return "Person", true
	default:
		return "", false
	}
}

// IsCollectionOnlyItemTypes reports whether types is non-empty and contains
// only collection types (Playlist, BoxSet).
func IsCollectionOnlyItemTypes(types []string) bool {
	if len(types) == 0 {
		return false
	}
	for _, kind := range types {
		if kind != "Playlist" && kind != "BoxSet" {
			return false
		}
	}
	return true
}

// ItemTypesExcludeCollections reports whether types is non-empty and contains
// neither Playlist nor BoxSet.
func ItemTypesExcludeCollections(types []string) bool {
	if len(types) == 0 {
		return false
	}
	for _, kind := range types {
		if kind == "Playlist" || kind == "BoxSet" {
			return false
		}
	}
	return true
}

// ValidEntityFilterName reports whether name is a bounded, non-blank, NUL-free
// UTF-8 entity filter string.
func ValidEntityFilterName(name string) bool {
	return len(name) <= MaxEntityFilterNameBytes && utf8.ValidString(name) &&
		strings.TrimSpace(name) != "" && !strings.ContainsRune(name, '\x00')
}

// ValidPrefixBound reports whether value is a bounded, control-free UTF-8
// prefix bound string (empty is valid and means no bound).
func ValidPrefixBound(value string) bool {
	return len(value) <= MaxPrefixBoundBytes && utf8.ValidString(value) &&
		strings.IndexFunc(value, unicode.IsControl) < 0
}

// ValidateYears validates and deduplicates calendar years in [1, 9999].
func ValidateYears(years []int) ([]int, bool) {
	if len(years) > MaxFilterYears {
		return nil, false
	}
	out := make([]int, 0, len(years))
	seen := make(map[int]bool, len(years))
	for _, year := range years {
		if year < 1 || year > 9999 {
			return nil, false
		}
		if !seen[year] {
			out = append(out, year)
			seen[year] = true
		}
	}
	return out, true
}

// ValidateDateRange checks that non-nil timestamps fall within years 1..9999
// and that minDate is not after maxDate.
func ValidateDateRange(minDate, maxDate *time.Time) bool {
	for _, value := range []*time.Time{minDate, maxDate} {
		if value != nil && (value.Year() < 1 || value.Year() > 9999) {
			return false
		}
	}
	if minDate != nil && maxDate != nil && minDate.After(*maxDate) {
		return false
	}
	return true
}

// ValidateCommunityRating checks that a nullable minimum community rating is
// finite and within [0, 10].
func ValidateCommunityRating(rating *float64) bool {
	if rating == nil {
		return true
	}
	return !math.IsNaN(*rating) && !math.IsInf(*rating, 0) && *rating >= 0 && *rating <= 10
}

// ValidatePositiveIDs checks that ids has at most maxCount elements and every
// element is strictly positive.
func ValidatePositiveIDs(ids []int64, maxCount int) bool {
	if len(ids) > maxCount {
		return false
	}
	for _, id := range ids {
		if id <= 0 {
			return false
		}
	}
	return true
}

// ValidateCanonicalDecimalIDs checks that every entry in ids is a canonical
// positive int64 decimal string (no leading zeros, signs, or whitespace).
func ValidateCanonicalDecimalIDs(ids []string, maxCount int) bool {
	if len(ids) > maxCount {
		return false
	}
	for _, value := range ids {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
			return false
		}
	}
	return true
}

// ValidateQueryIdentifiers checks that every ID in ids is a valid bounded
// identifier without whitespace trimming differences or control characters.
func ValidateQueryIdentifiers(ids []string, maxCount int) bool {
	if len(ids) > maxCount {
		return false
	}
	for _, id := range ids {
		if !ValidLibraryIdentifier(id) {
			return false
		}
	}
	return true
}

// DeduplicateItemIDs validates a batch of item IDs (non-blank, <=256 bytes,
// valid UTF-8, no NUL) and returns their first-seen deduplicated order.
func DeduplicateItemIDs(ids []string, maxCount int) ([]string, bool) {
	if len(ids) > maxCount {
		return nil, false
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" || len(id) > MaxLibraryIDBytes || !utf8.ValidString(id) || strings.ContainsRune(id, '\x00') {
			return nil, false
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, true
}
