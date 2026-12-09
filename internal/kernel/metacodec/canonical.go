package metacodec

import (
	"fmt"
	"slices"
	"strings"
)

const (
	// FormatVersion is the current canonical metadata schema version.
	FormatVersion = 1

	// FormatTag is the canonical metadata format identifier.
	FormatTag = "goby.meta.v1"
)

// Canonical item kinds.
const (
	KindMovie   = "movie"
	KindSeries  = "series"
	KindSeason  = "season"
	KindEpisode = "episode"
	KindAlbum   = "album"
	KindTrack   = "track"
	KindOther   = "other"
)

// Canonical episode/item ordering schemes.
const (
	OrderingAired    = "aired"
	OrderingDVD      = "dvd"
	OrderingAbsolute = "absolute"
	OrderingCustom   = "custom"
)

// Canonical entity reference kinds.
const (
	EntityPerson  = "person"
	EntityGenre   = "genre"
	EntityStudio  = "studio"
	EntityNetwork = "network"
	EntityTag     = "tag"
)

// Ordering describes an item's position within a switchable display ordering scheme.
type Ordering struct {
	Scheme   string `json:"scheme"`
	GroupNum int    `json:"group_num,omitempty"`
	ItemNum  int    `json:"item_num,omitempty"`
}

// EntityRef references a normalized related entity (cast, crew, genre, studio, etc.).
type EntityRef struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Role      string `json:"role,omitempty"`
	Character string `json:"character,omitempty"`
	SortOrder int    `json:"sort_order,omitempty"`
}

// CanonicalMetadata is Goby's self-owned protocol-neutral metadata representation (goby.meta.v1).
type CanonicalMetadata struct {
	Format          string             `json:"format"`
	Version         int                `json:"version"`
	Kind            string             `json:"kind"`
	CanonicalKey    string             `json:"canonical_key,omitempty"`
	Title           string             `json:"title,omitempty"`
	SortTitle       string             `json:"sort_title,omitempty"`
	OriginalTitle   string             `json:"original_title,omitempty"`
	Overview        string             `json:"overview,omitempty"`
	Tagline         string             `json:"tagline,omitempty"`
	ReleaseYear     int                `json:"release_year,omitempty"`
	PremiereDate    string             `json:"premiere_date,omitempty"`
	ParentalRating  string             `json:"parental_rating,omitempty"`
	CommunityRating float64            `json:"community_rating,omitempty"`
	Orderings       []Ordering         `json:"orderings,omitempty"`
	Genres          []string           `json:"genres,omitempty"`
	Tags            []string           `json:"tags,omitempty"`
	Studios         []string           `json:"studios,omitempty"`
	ExternalIDs     map[string]string  `json:"external_ids,omitempty"`
	Ratings         map[string]float64 `json:"ratings,omitempty"`
	Entities        []EntityRef        `json:"entities,omitempty"`
	Artwork         map[string]string  `json:"artwork,omitempty"`
	Extra           map[string]any     `json:"extra,omitempty"`
}

// ValidKind reports whether kind is a recognized canonical item kind.
func ValidKind(kind string) bool {
	switch kind {
	case KindMovie, KindSeries, KindSeason, KindEpisode, KindAlbum, KindTrack, KindOther:
		return true
	default:
		return false
	}
}

// ValidOrderingScheme reports whether scheme is a recognized canonical ordering scheme.
func ValidOrderingScheme(scheme string) bool {
	switch scheme {
	case OrderingAired, OrderingDVD, OrderingAbsolute, OrderingCustom:
		return true
	default:
		return false
	}
}

// ValidEntityKind reports whether kind is a recognized canonical entity kind.
func ValidEntityKind(kind string) bool {
	switch kind {
	case EntityPerson, EntityGenre, EntityStudio, EntityNetwork, EntityTag:
		return true
	default:
		return false
	}
}

// Validate checks that doc conforms to the goby.meta.v1 structural invariants.
func (doc CanonicalMetadata) Validate() error {
	if doc.Format != FormatTag {
		return fmt.Errorf("%w: got %q, want %q", ErrInvalidFormat, doc.Format, FormatTag)
	}
	if doc.Version != FormatVersion {
		return fmt.Errorf("%w: got %d, want %d", ErrUnsupportedVersion, doc.Version, FormatVersion)
	}
	if doc.Kind != "" && !ValidKind(doc.Kind) {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidFormat, doc.Kind)
	}
	for i, o := range doc.Orderings {
		if !ValidOrderingScheme(o.Scheme) {
			return fmt.Errorf("%w: orderings[%d] has unknown scheme %q", ErrInvalidFormat, i, o.Scheme)
		}
	}
	for i, e := range doc.Entities {
		if !ValidEntityKind(e.Kind) {
			return fmt.Errorf("%w: entities[%d] has unknown kind %q", ErrInvalidFormat, i, e.Kind)
		}
	}
	return nil
}

// Clone returns a deep copy of doc so callers can mutate slices and maps safely.
func (doc CanonicalMetadata) Clone() CanonicalMetadata {
	out := doc
	out.Orderings = slices.Clone(doc.Orderings)
	out.Genres = slices.Clone(doc.Genres)
	out.Tags = slices.Clone(doc.Tags)
	out.Studios = slices.Clone(doc.Studios)
	out.Entities = slices.Clone(doc.Entities)
	out.ExternalIDs = cloneStringMap(doc.ExternalIDs)
	out.Ratings = cloneFloatMap(doc.Ratings)
	out.Artwork = cloneStringMap(doc.Artwork)
	out.Extra = cloneAnyMap(doc.Extra)
	return out
}

// ApplyWithLocks deterministically merges incoming metadata onto base while
// strictly preserving any field listed in lockedFields. Field names in
// lockedFields are matched case-insensitively (both snake_case and compact
// camelCase equivalents are accepted).
//
// For unlocked fields:
//   - Non-empty scalars and slices from incoming replace base values.
//   - Non-empty maps from incoming are merged onto base maps (incoming keys win).
//   - Empty/zero fields in incoming leave base values intact.
func ApplyWithLocks(base, incoming CanonicalMetadata, lockedFields []string) CanonicalMetadata {
	out := base.Clone()
	if out.Format == "" {
		out.Format = FormatTag
	}
	if out.Version == 0 {
		out.Version = FormatVersion
	}

	locked := make(map[string]struct{}, len(lockedFields))
	for _, f := range lockedFields {
		if norm := normalizeFieldName(f); norm != "" {
			locked[norm] = struct{}{}
		}
	}
	isLocked := func(field string) bool {
		_, ok := locked[field]
		return ok
	}

	if !isLocked("kind") && incoming.Kind != "" {
		out.Kind = incoming.Kind
	}
	if !isLocked("canonical_key") && incoming.CanonicalKey != "" {
		out.CanonicalKey = incoming.CanonicalKey
	}
	if !isLocked("title") && incoming.Title != "" {
		out.Title = incoming.Title
	}
	if !isLocked("sort_title") && incoming.SortTitle != "" {
		out.SortTitle = incoming.SortTitle
	}
	if !isLocked("original_title") && incoming.OriginalTitle != "" {
		out.OriginalTitle = incoming.OriginalTitle
	}
	if !isLocked("overview") && incoming.Overview != "" {
		out.Overview = incoming.Overview
	}
	if !isLocked("tagline") && incoming.Tagline != "" {
		out.Tagline = incoming.Tagline
	}
	if !isLocked("release_year") && incoming.ReleaseYear != 0 {
		out.ReleaseYear = incoming.ReleaseYear
	}
	if !isLocked("premiere_date") && incoming.PremiereDate != "" {
		out.PremiereDate = incoming.PremiereDate
	}
	if !isLocked("parental_rating") && incoming.ParentalRating != "" {
		out.ParentalRating = incoming.ParentalRating
	}
	if !isLocked("community_rating") && incoming.CommunityRating != 0 {
		out.CommunityRating = incoming.CommunityRating
	}
	if !isLocked("orderings") && len(incoming.Orderings) > 0 {
		out.Orderings = slices.Clone(incoming.Orderings)
	}
	if !isLocked("genres") && len(incoming.Genres) > 0 {
		out.Genres = slices.Clone(incoming.Genres)
	}
	if !isLocked("tags") && len(incoming.Tags) > 0 {
		out.Tags = slices.Clone(incoming.Tags)
	}
	if !isLocked("studios") && len(incoming.Studios) > 0 {
		out.Studios = slices.Clone(incoming.Studios)
	}
	if !isLocked("external_ids") && len(incoming.ExternalIDs) > 0 {
		out.ExternalIDs = mergeStringMaps(out.ExternalIDs, incoming.ExternalIDs)
	}
	if !isLocked("ratings") && len(incoming.Ratings) > 0 {
		out.Ratings = mergeFloatMaps(out.Ratings, incoming.Ratings)
	}
	if !isLocked("entities") && len(incoming.Entities) > 0 {
		out.Entities = slices.Clone(incoming.Entities)
	}
	if !isLocked("artwork") && len(incoming.Artwork) > 0 {
		out.Artwork = mergeStringMaps(out.Artwork, incoming.Artwork)
	}
	if !isLocked("extra") && len(incoming.Extra) > 0 {
		out.Extra = mergeAnyMaps(out.Extra, incoming.Extra)
	}

	return out
}

func normalizeFieldName(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	switch s {
	case "canonicalkey":
		return "canonical_key"
	case "sorttitle":
		return "sort_title"
	case "originaltitle":
		return "original_title"
	case "releaseyear", "year":
		return "release_year"
	case "premieredate", "premiered":
		return "premiere_date"
	case "parentalrating", "mpaa":
		return "parental_rating"
	case "communityrating":
		return "community_rating"
	case "externalids":
		return "external_ids"
	default:
		return s
	}
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mergeStringMaps(base, incoming map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(incoming))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range incoming {
		out[k] = v
	}
	return out
}

func cloneFloatMap(m map[string]float64) map[string]float64 {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mergeFloatMaps(base, incoming map[string]float64) map[string]float64 {
	out := make(map[string]float64, len(base)+len(incoming))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range incoming {
		out[k] = v
	}
	return out
}

func cloneAnyMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func mergeAnyMaps(base, incoming map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(incoming))
	for k, v := range base {
		out[k] = cloneAnyValue(v)
	}
	for k, v := range incoming {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return cloneAnyMap(tv)
	case []any:
		if tv == nil {
			return nil
		}
		out := make([]any, len(tv))
		for i, elem := range tv {
			out[i] = cloneAnyValue(elem)
		}
		return out
	case []string:
		return slices.Clone(tv)
	default:
		return v
	}
}

func appendUnique(dst []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" {
		return dst
	}
	if slices.Contains(dst, val) {
		return dst
	}
	return append(dst, val)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
