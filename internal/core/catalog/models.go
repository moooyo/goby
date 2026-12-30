package catalog

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Standard domain errors returned by the catalog package.
var (
	ErrNotFound          = errors.New("catalog: item not found")
	ErrForbidden         = errors.New("catalog: access denied")
	ErrSearchUnavailable = errors.New("catalog: search engine unavailable")
)

// ItemKind identifies the canonical type of a catalog item.
type ItemKind string

const (
	KindMovie   ItemKind = "movie"
	KindSeries  ItemKind = "series"
	KindSeason  ItemKind = "season"
	KindEpisode ItemKind = "episode"
	KindAlbum   ItemKind = "album"
	KindTrack   ItemKind = "track"
	KindOther   ItemKind = "other"
)

// IsPlayable reports whether items of this kind represent directly playable media.
func (k ItemKind) IsPlayable() bool {
	switch k {
	case KindMovie, KindEpisode, KindTrack, KindOther:
		return true
	default:
		return false
	}
}

// IsContainer reports whether items of this kind aggregate child items in the Euler-Tour tree.
func (k ItemKind) IsContainer() bool {
	switch k {
	case KindSeries, KindSeason, KindAlbum:
		return true
	default:
		return false
	}
}

// LibraryKind identifies the top-level media class of a library.
type LibraryKind string

const (
	LibraryKindMovie LibraryKind = "movie"
	LibraryKindTV    LibraryKind = "tv"
	LibraryKindMusic LibraryKind = "music"
	LibraryKindMixed LibraryKind = "mixed"
)

// OrderingScheme identifies a switchable display ordering for episodic or grouped works.
type OrderingScheme string

const (
	OrderingAired    OrderingScheme = "aired"
	OrderingDVD      OrderingScheme = "dvd"
	OrderingAbsolute OrderingScheme = "absolute"
	OrderingCustom   OrderingScheme = "custom"
)

// SortField identifies a deterministic sort order supported by pre-sorted CQRS shards
// and normalized PostgreSQL 17 indexes.
type SortField string

const (
	SortBySortTitle       SortField = "sort_title"
	SortByAddedAt         SortField = "added_at"
	SortByPremiereDate    SortField = "premiere_date"
	SortByCommunityRating SortField = "community_rating"
)

// VideoRange identifies a high-dynamic-range video transfer or mastering format.
type VideoRange string

const (
	VideoRangeHDR VideoRange = "hdr"
	VideoRangeHLG VideoRange = "hlg"
	VideoRangeDV  VideoRange = "dv"
)

// UserItemSummary holds per-user playstate and computed container progress.
// All timestamps and durations are in milliseconds.
type UserItemSummary struct {
	Watched        bool    `json:"watched"`
	PositionMS     int64   `json:"position_ms"`
	PlayCount      int32   `json:"play_count"`
	Favorite       bool    `json:"favorite"`
	LastPlayedUnix int64   `json:"last_played_unix"` // Unix timestamp in milliseconds
	UnplayedCount  int32   `json:"unplayed_count"`
	PlayedPercent  float32 `json:"played_percent"`
}

// ItemSummary is the compact, protocol-neutral CQRS-resident item projection.
// All timestamps and durations are in milliseconds.
type ItemSummary struct {
	ID                 int64           `json:"id"`
	LibraryID          int64           `json:"library_id"`
	Kind               ItemKind        `json:"kind"`
	Title              string          `json:"title"`
	SortTitle          string          `json:"sort_title"`
	OriginalTitle      string          `json:"original_title,omitempty"`
	ReleaseYear        int16           `json:"release_year,omitempty"`
	PremiereDate       string          `json:"premiere_date,omitempty"` // ISO-8601 date YYYY-MM-DD
	ParentalRating     int16           `json:"parental_rating,omitempty"`
	CommunityRating    float32         `json:"community_rating,omitempty"`
	AddedAtUnix        int64           `json:"added_at_unix"` // Unix timestamp in milliseconds
	PosterBlobKey      string          `json:"poster_blob_key,omitempty"`
	BackdropBlobKey    string          `json:"backdrop_blob_key,omitempty"`
	PosterURL          string          `json:"poster_url,omitempty"`
	BackdropURL        string          `json:"backdrop_url,omitempty"`
	DurationMS         int64           `json:"duration_ms,omitempty"`
	SeriesID           int64           `json:"series_id,omitempty"`
	ParentID           int64           `json:"parent_id,omitempty"`
	GroupNum           int32           `json:"group_num,omitempty"`
	ItemNum            int32           `json:"item_num,omitempty"`
	Tags               []string        `json:"tags,omitempty"`
	UserState          UserItemSummary `json:"user_state"`
	addedAtExact       time.Time
	hasCommunityRating bool
}

// MediaStream describes an individual video, audio, or subtitle stream within a MediaAsset.
type MediaStream struct {
	AssetID       int64  `json:"asset_id"`
	StreamIndex   int32  `json:"stream_index"`
	Kind          string `json:"kind"` // video, audio, subtitle
	Codec         string `json:"codec"`
	Profile       string `json:"profile,omitempty"`
	BitDepth      int16  `json:"bit_depth,omitempty"`
	Chroma        string `json:"chroma,omitempty"`
	Width         int32  `json:"width,omitempty"`
	Height        int32  `json:"height,omitempty"`
	ColorSpace    string `json:"color_space,omitempty"`
	ColorTransfer string `json:"color_transfer,omitempty"`
	DVProfile     int16  `json:"dv_profile,omitempty"`
	DVBLCompatID  int16  `json:"-"`
	IsInterlaced  bool   `json:"is_interlaced,omitempty"`
	Channels      int16  `json:"channels,omitempty"`
	ChannelLayout string `json:"channel_layout,omitempty"`
	SampleRate    int32  `json:"sample_rate,omitempty"`
	Language      string `json:"language,omitempty"`
	Title         string `json:"title,omitempty"`
	IsDefault     bool   `json:"is_default,omitempty"`
	IsForced      bool   `json:"is_forced,omitempty"`
	IsExternal    bool   `json:"is_external,omitempty"`
	BlobKey       string `json:"blob_key,omitempty"`
}

// MediaAttachment describes a deduplicated embedded asset attachment (such as an ASS font).
type MediaAttachment struct {
	AssetID  int64  `json:"asset_id"`
	Filename string `json:"filename"`
	MimeType string `json:"mime_type,omitempty"`
	BlobKey  string `json:"blob_key"`
}

// MediaAsset describes a physical media file belonging to a MediaVersion.
type MediaAsset struct {
	ID                      int64             `json:"id"`
	VersionID               int64             `json:"version_id"`
	PartIndex               int32             `json:"part_index"`
	LibraryID               int64             `json:"library_id"`
	RelPath                 string            `json:"rel_path"`
	FileSize                int64             `json:"file_size"`
	MtimeNS                 int64             `json:"mtime_ns"`
	Fingerprint             string            `json:"fingerprint,omitempty"`
	Container               string            `json:"container,omitempty"`
	DurationMS              int64             `json:"duration_ms"`
	BitrateBPS              int64             `json:"bitrate_bps"`
	MediaRevision           int32             `json:"media_revision"`
	Status                  string            `json:"status"`
	ProbeSource             string            `json:"probe_source"`
	Streams                 []MediaStream     `json:"streams,omitempty"`
	Attachments             []MediaAttachment `json:"attachments,omitempty"`
	TimelineAnalysisBlobKey string            `json:"-"`
}

// PlayableSegment maps a MediaVersion part to a physical MediaAsset and optional
// sub-range [StartMS, EndMS) in milliseconds (for multi-episode and multi-part files).
type PlayableSegment struct {
	VersionID   int64  `json:"version_id"`
	PartIndex   int32  `json:"part_index"`
	AssetID     int64  `json:"asset_id"`
	StartMS     int64  `json:"start_ms"`
	EndMS       int64  `json:"end_ms"`
	PlaylistRef string `json:"playlist_ref,omitempty"`
}

// MediaVersion represents one playable edition/quality variant of a catalog item.
type MediaVersion struct {
	EditionState
	ID        int64             `json:"id"`
	ItemID    int64             `json:"item_id"`
	Label     string            `json:"label"`
	IsDefault bool              `json:"is_default"`
	Assets    []MediaAsset      `json:"assets,omitempty"`
	Segments  []PlayableSegment `json:"segments,omitempty"`
}

// EntityCredit links a person, studio, network, genre, or tag entity to a catalog item.
type EntityCredit struct {
	EntityID      int64  `json:"entity_id"`
	Kind          string `json:"kind"` // person, genre, studio, network, tag
	Name          string `json:"name"`
	Role          string `json:"role,omitempty"`
	CharacterName string `json:"character_name,omitempty"`
	SortOrder     int32  `json:"sort_order"`
	ImageBlobKey  string `json:"image_blob_key,omitempty"`
	ImageURL      string `json:"image_url,omitempty"`
}

// MediaMarker marks a timed segment (intro, credits, chapter, recap) in milliseconds.
type MediaMarker struct {
	AssetID int64  `json:"asset_id"`
	Kind    string `json:"kind"` // intro, credits, chapter, recap
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title,omitempty"`
	Source  string `json:"source,omitempty"`
}

// StagePreviewRecord describes one stage preview clip (curated sidecar or
// auto-generated background preview) cached in DerivedBlobs so Home, Detail,
// and PosterPreview lookups stay strictly hot-plane.
type StagePreviewRecord struct {
	Slug          string `json:"slug"`
	BlobKey       string `json:"blob_key"`
	Size          int64  `json:"size"`
	Source        string `json:"source,omitempty"`
	MediaRevision int32  `json:"media_revision,omitempty"`
	MtimeNS       int64  `json:"mtime_ns,omitempty"`
	ETag          string `json:"etag,omitempty"`
}

// ItemDetail extends ItemSummary with on-demand hydrated rich metadata, media streams,
// entity credits, and timed markers.
//
// Immutability contract: ItemDetail values returned by Service.GetDetail,
// Service.GetDetails, Service.GetDetailStatic, Service.PlaybackSources, and
// Service.Presentation are shallow top-level copies backed by shared immutable
// DetailCache entries. Callers may overwrite top-level fields on their returned
// struct (such as UserState, PosterURL, BackdropURL, or replacing a slice/map
// header), but MUST NOT mutate any nested slice elements, map entries, or
// Versions/Assets/Streams/Attachments/Segments/Entities/Markers in place.
type ItemDetail struct {
	ItemSummary
	Overview      string               `json:"overview,omitempty"`
	Tagline       string               `json:"tagline,omitempty"`
	Genres        []string             `json:"genres,omitempty"`
	Tags          []string             `json:"tags,omitempty"`
	Studios       []string             `json:"studios,omitempty"`
	ExternalIDs   map[string]string    `json:"external_ids,omitempty"`
	Ratings       map[string]float32   `json:"ratings,omitempty"`
	ArtworkURLs   map[string]string    `json:"artwork_urls,omitempty"`
	Versions      []MediaVersion       `json:"versions,omitempty"`
	Entities      []EntityCredit       `json:"entities,omitempty"`
	Markers       []MediaMarker        `json:"markers,omitempty"`
	StagePreviews []StagePreviewRecord `json:"-"`
}

// LibraryView is the compact representation of a library for navigation views.
type LibraryView struct {
	ID              int64          `json:"id"`
	Name            string         `json:"name"`
	Kind            LibraryKind    `json:"kind"`
	ItemCount       int            `json:"item_count"`
	DefaultOrdering OrderingScheme `json:"default_ordering,omitempty"`
}

// UserAccess captures the normalized RBAC policy evaluated on every catalog read.
type UserAccess struct {
	UserID            int64
	AllowedLibraries  map[int64]struct{}
	AllLibraries      bool
	MaxParentalRating *int16
	BlockedTags       []string
}

// AllowsLibrary reports whether the user may access the given library.
func (a UserAccess) AllowsLibrary(libraryID int64) bool {
	if a.AllLibraries {
		return true
	}
	_, ok := a.AllowedLibraries[libraryID]
	return ok
}

// HasItemFilters reports whether parental rating or tag restrictions are active.
func (a UserAccess) HasItemFilters() bool {
	return a.MaxParentalRating != nil || len(a.BlockedTags) > 0
}

// AllowsItem reports whether the user is permitted to view the given item.
func (a UserAccess) AllowsItem(item *ItemSummary) bool {
	if item == nil {
		return false
	}
	if !a.AllowsLibrary(item.LibraryID) {
		return false
	}
	if a.MaxParentalRating != nil && item.ParentalRating > *a.MaxParentalRating {
		return false
	}
	if len(a.BlockedTags) > 0 && len(item.Tags) > 0 {
		for _, tag := range item.Tags {
			t := strings.TrimSpace(tag)
			if t == "" {
				continue
			}
			for _, blocked := range a.BlockedTags {
				b := strings.TrimSpace(blocked)
				if b != "" && strings.EqualFold(t, b) {
					return false
				}
			}
		}
	}
	return true
}

// AllowsTags reports whether a tag list passes the user's blocked-tag policy.
func (a UserAccess) AllowsTags(tags []string) bool {
	if len(a.BlockedTags) == 0 || len(tags) == 0 {
		return true
	}
	for _, tag := range tags {
		t := strings.TrimSpace(tag)
		if t == "" {
			continue
		}
		for _, blocked := range a.BlockedTags {
			b := strings.TrimSpace(blocked)
			if b != "" && strings.EqualFold(t, b) {
				return false
			}
		}
	}
	return true
}

// HomeResult aggregates home-screen sections in a protocol-neutral shape.
// Both Resume and NextUp populate UserState.LastPlayedUnix so edge callers can
// O(k)-merge them into a unified Continue Watching shelf.
type HomeResult struct {
	Views  []LibraryView `json:"views"`
	Resume []ItemSummary `json:"resume"`
	NextUp []ItemSummary `json:"next_up"`
	Latest []ItemSummary `json:"latest"`
}

// CatalogFacets holds distinct genre, tag, and release-year facet values
// scoped to authorized libraries and optional item kinds.
type CatalogFacets struct {
	Genres []string `json:"genres"`
	Tags   []string `json:"tags"`
	Years  []int    `json:"years"`
}

// LongTailFilter specifies arbitrary multi-facet filters routed to PostgreSQL 17.
type LongTailFilter struct {
	IDs            []int64
	LibraryIDs     []int64
	Kinds          []ItemKind
	Genres         []string
	Tags           []string
	EntityID       int64
	EntityKind     string
	YearMin        *int16
	YearMax        *int16
	Years          []int16
	NameStartsWith string
	// Pinyin orders by the display title's pinyin group for title sorting.
	// StartLetter is an inclusive seek into this order, not a prefix filter.
	Pinyin      bool
	StartLetter string
	Codec       string
	MinHeight   int32
	MaxHeight   int32
	VideoRange  VideoRange
	// AggregateSeriesHeight matches series with at least one visible episode whose height or video range meets the selected filter.
	AggregateSeriesHeight bool
	Watched               *bool
	Favorite              *bool
	SortBy                SortField
	Desc                  bool
	Offset                int
	Limit                 int
	// Optional keyset cursor pagination fields (activated when AfterID > 0).
	// When SkipTotal is true, COUNT(*) is skipped and total is returned as -1.
	AfterSortKey string
	AfterID      int64
	SkipTotal    bool
}

// BrowseSortKey extracts the canonical sort-key string for keyset cursor
// pagination from item under sortBy.
func BrowseSortKey(sortBy SortField, item ItemSummary) string {
	switch sortBy {
	case SortByAddedAt:
		if !item.addedAtExact.IsZero() {
			return item.addedAtExact.UTC().Format(time.RFC3339Nano)
		}
		return strconv.FormatInt(item.AddedAtUnix, 10)
	case SortByPremiereDate:
		if item.ReleaseYear > 0 {
			return item.PremiereDate + "|" + strconv.Itoa(int(item.ReleaseYear))
		}
		return item.PremiereDate + "|"
	case SortByCommunityRating:
		if !item.hasCommunityRating && item.CommunityRating == 0 {
			return ""
		}
		return strconv.FormatFloat(float64(item.CommunityRating), 'g', -1, 32)
	default: // SortBySortTitle
		return strings.ToLower(item.SortTitle)
	}
}

// EncodeBrowseCursor encodes (sortKey, item.ID) into an opaque URL-safe cursor token.
func EncodeBrowseCursor(sortBy SortField, item ItemSummary) string {
	return encodeBrowseCursor(item.ID, BrowseSortKey(sortBy, item))
}

// EncodePinyinBrowseCursor uses the exact display title used by PostgreSQL's pinyin index.
func EncodePinyinBrowseCursor(item ItemSummary) string {
	const titleSpace = " \t\n\r\f\v"
	title := strings.Trim(item.Title, titleSpace)
	if title == "" {
		title = strings.Trim(item.SortTitle, titleSpace)
	}
	return encodeBrowseCursor(item.ID, title)
}

func encodeBrowseCursor(itemID int64, key string) string {
	if itemID <= 0 {
		return ""
	}
	raw := fmt.Sprintf("%d\x00%s", itemID, key)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeBrowseCursor decodes a cursor token produced by EncodeBrowseCursor.
func DecodeBrowseCursor(cursor string) (sortKey string, id int64, ok bool) {
	if cursor == "" {
		return "", 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", 0, false
	}
	idPart, keyPart, found := strings.Cut(string(raw), "\x00")
	if !found {
		return "", 0, false
	}
	parsedID, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil || parsedID <= 0 {
		return "", 0, false
	}
	return keyPart, parsedID, true
}

// ValidateBrowseCursorKey validates whether afterSortKey is syntactically valid
// for sortBy when AfterID > 0.
func ValidateBrowseCursorKey(sortBy SortField, afterSortKey string) bool {
	switch sortBy {
	case SortByAddedAt:
		_, ok := parseAddedAtCursor(afterSortKey)
		return ok
	case SortByPremiereDate:
		_, _, ok := parsePremiereDateCursor(afterSortKey)
		return ok
	case SortByCommunityRating:
		if afterSortKey == "" {
			return true
		}
		_, err := strconv.ParseFloat(afterSortKey, 32)
		return err == nil
	default:
		return true
	}
}

func parseAddedAtCursor(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func parsePremiereDateCursor(raw string) (premiereDate *time.Time, releaseYear *int16, ok bool) {
	if raw == "" {
		return nil, nil, true
	}
	datePart, yearPart, hasSep := strings.Cut(raw, "|")
	datePart = strings.TrimSpace(datePart)
	yearPart = strings.TrimSpace(yearPart)
	if datePart != "" {
		t, err := time.Parse("2006-01-02", datePart)
		if err != nil {
			return nil, nil, false
		}
		u := t.UTC()
		premiereDate = &u
	}
	if hasSep && yearPart != "" {
		y, err := strconv.ParseInt(yearPart, 10, 16)
		if err != nil {
			return nil, nil, false
		}
		v := int16(y)
		releaseYear = &v
	}
	return premiereDate, releaseYear, true
}
