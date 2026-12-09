// Package nfoparse provides pure, bounded, stdlib-only Kodi/Emby XML NFO
// parsing, provider-ID normalization, date/rating/credit sanitization,
// projection helpers, and series NFO audit corroboration with zero OS,
// database, or HTTP dependencies.
package nfoparse

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// MaxNFOBytes bounds the raw input size accepted for a single NFO document.
	MaxNFOBytes = 2 * 1024 * 1024
	// MaxXMLDepth bounds XML nesting depth including the root element.
	MaxXMLDepth = 64
	// MaxElements bounds total XML start elements per NFO document.
	MaxElements = 16_384
	// MaxAttributes bounds attributes per XML element.
	MaxAttributes = 64
	// MaxFieldBytes bounds direct text or attribute value length in UTF-8 bytes.
	MaxFieldBytes = 64 * 1024
	// MaxNameBytes bounds catalog-indexed title and sort-title UTF-8 bytes.
	MaxNameBytes = 1024
	// MaxEntries bounds per-collection entries (genres, tags, studios, people, provider IDs).
	MaxEntries = 1024

	maxProviderKey = 64
	maxProviderID  = 256
)

const (
	KindMovie      = "movie"
	KindTVShow     = "tvshow"
	KindEpisode    = "episodedetails"
	KindSeason     = "season"
	KindMusicVideo = "musicvideo"
	KindAlbum      = "album"
	KindArtist     = "artist"
)

// Encoding identifies the detected wire encoding of an NFO document.
type Encoding string

const (
	EncodingUTF8    Encoding = "UTF-8"
	EncodingUTF16LE Encoding = "UTF-16LE"
	EncodingUTF16BE Encoding = "UTF-16BE"
)

// MatchesDeclaration reports whether an XML declaration encoding label agrees
// with the detected wire encoding.
func (enc Encoding) MatchesDeclaration(label string) bool {
	return strings.EqualFold(label, string(enc)) || enc != EncodingUTF8 && strings.EqualFold(label, "UTF-16")
}

// Document contains parsed local descriptive NFO values without filesystem or
// network data. Field names and JSON tags match Goby's stored local-metadata
// contract.
type Document struct {
	Kind, Name, SortName, OriginalTitle, Overview, OfficialRating string
	DisplayOrder                                                  string `json:"DisplayOrder,omitempty"`
	ProductionYear                                                *int
	PremiereDate                                                  *time.Time
	EndDate                                                       *time.Time
	Status                                                        *string
	IndexNumber, ParentIndexNumber                                *int
	AirsBeforeSeasonNumber, AirsAfterSeasonNumber                 *int
	AirsBeforeEpisodeNumber                                       *int
	CommunityRating                                               *float64
	ProviderIDs                                                   map[string]string
	Genres, Tags, Studios                                         []string
	People                                                        []Person
	Album                                                         string   `json:"Album,omitempty"`
	Artists                                                       []string `json:"Artists,omitempty"`
	AlbumArtists                                                  []string `json:"AlbumArtists,omitempty"`
}

// Person represents a local cast or crew credit. SortOrder preserves explicit
// zero-based ordering.
type Person struct {
	Name, Role, Type string
	SortOrder        *int
}

// EpisodePair identifies two adjacent episodes in the same physical season.
// Callers must obtain it from the media binding, never from the sidecar.
type EpisodePair struct {
	Season, First, Last int
}

// UniqueIDNFO is the typed XML model for a Kodi/Emby <uniqueid> element.
type UniqueIDNFO struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

// ActorNFO is the typed XML model for a Kodi/Emby <actor> credit element.
type ActorNFO struct {
	Name  string `xml:"name"`
	Role  string `xml:"role,omitempty"`
	Order string `xml:"order,omitempty"`
}

// MovieNFO is the typed XML model for a Kodi/Emby <movie> NFO document.
type MovieNFO struct {
	XMLName       xml.Name      `xml:"movie"`
	Title         string        `xml:"title,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	MPAA          string        `xml:"mpaa,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Aired         string        `xml:"aired,omitempty"`
	Rating        string        `xml:"rating,omitempty"`
	IMDbID        string        `xml:"imdbid,omitempty"`
	TMDBID        string        `xml:"tmdbid,omitempty"`
	TVDBID        string        `xml:"tvdbid,omitempty"`
	UniqueIDs     []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
	Actors        []ActorNFO    `xml:"actor,omitempty"`
	Directors     []string      `xml:"director,omitempty"`
	Writers       []string      `xml:"writer,omitempty"`
	Credits       []string      `xml:"credits,omitempty"`
}

// TVShowNFO is the typed XML model for a Kodi/Emby <tvshow> NFO document.
type TVShowNFO struct {
	XMLName       xml.Name      `xml:"tvshow"`
	Title         string        `xml:"title,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	MPAA          string        `xml:"mpaa,omitempty"`
	Status        string        `xml:"status,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Aired         string        `xml:"aired,omitempty"`
	EndDate       string        `xml:"enddate,omitempty"`
	Rating        string        `xml:"rating,omitempty"`
	IMDbID        string        `xml:"imdbid,omitempty"`
	TMDBID        string        `xml:"tmdbid,omitempty"`
	TVDBID        string        `xml:"tvdbid,omitempty"`
	UniqueIDs     []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
	Actors        []ActorNFO    `xml:"actor,omitempty"`
	Directors     []string      `xml:"director,omitempty"`
	Writers       []string      `xml:"writer,omitempty"`
	Credits       []string      `xml:"credits,omitempty"`
}

// SeasonNFO is the typed XML model for a Kodi/Emby <season> NFO document.
type SeasonNFO struct {
	XMLName       xml.Name      `xml:"season"`
	Title         string        `xml:"title,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	Season        string        `xml:"season,omitempty"`
	SeasonNumber  string        `xml:"seasonnumber,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Aired         string        `xml:"aired,omitempty"`
	UniqueIDs     []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
}

// EpisodeNFO is the typed XML model for a Kodi/Emby <episodedetails> NFO document.
type EpisodeNFO struct {
	XMLName            xml.Name      `xml:"episodedetails"`
	Title              string        `xml:"title,omitempty"`
	SortTitle          string        `xml:"sorttitle,omitempty"`
	OriginalTitle      string        `xml:"originaltitle,omitempty"`
	Plot               string        `xml:"plot,omitempty"`
	MPAA               string        `xml:"mpaa,omitempty"`
	Season             string        `xml:"season,omitempty"`
	Episode            string        `xml:"episode,omitempty"`
	AirsBeforeSeason   string        `xml:"airsbefore_season,omitempty"`
	AirsAfterSeason    string        `xml:"airsafter_season,omitempty"`
	AirsBeforeEpisode  string        `xml:"airsbefore_episode,omitempty"`
	DisplaySeason      string        `xml:"displayseason,omitempty"`
	DisplayAfterSeason string        `xml:"displayafterseason,omitempty"`
	DisplayEpisode     string        `xml:"displayepisode,omitempty"`
	Year               string        `xml:"year,omitempty"`
	Premiered          string        `xml:"premiered,omitempty"`
	Aired              string        `xml:"aired,omitempty"`
	Rating             string        `xml:"rating,omitempty"`
	IMDbID             string        `xml:"imdbid,omitempty"`
	TMDBID             string        `xml:"tmdbid,omitempty"`
	TVDBID             string        `xml:"tvdbid,omitempty"`
	UniqueIDs          []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres             []string      `xml:"genre,omitempty"`
	Tags               []string      `xml:"tag,omitempty"`
	Studios            []string      `xml:"studio,omitempty"`
	Actors             []ActorNFO    `xml:"actor,omitempty"`
	Directors          []string      `xml:"director,omitempty"`
	Writers            []string      `xml:"writer,omitempty"`
	Credits            []string      `xml:"credits,omitempty"`
}

// MusicVideoNFO is the typed XML model for a Kodi/Emby <musicvideo> NFO document.
type MusicVideoNFO struct {
	XMLName       xml.Name      `xml:"musicvideo"`
	Title         string        `xml:"title,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	Album         string        `xml:"album,omitempty"`
	Artists       []string      `xml:"artist,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Aired         string        `xml:"aired,omitempty"`
	Rating        string        `xml:"rating,omitempty"`
	UniqueIDs     []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
	Directors     []string      `xml:"director,omitempty"`
}

// AlbumNFO is the typed XML model for a Kodi/Emby <album> NFO document.
type AlbumNFO struct {
	XMLName       xml.Name      `xml:"album"`
	Title         string        `xml:"title,omitempty"`
	Name          string        `xml:"name,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Rating        string        `xml:"rating,omitempty"`
	UniqueIDs     []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
}

// ArtistNFO is the typed XML model for a Kodi/Emby <artist> NFO document.
type ArtistNFO struct {
	XMLName       xml.Name      `xml:"artist"`
	Name          string        `xml:"name,omitempty"`
	Title         string        `xml:"title,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Rating        string        `xml:"rating,omitempty"`
	UniqueIDs     []UniqueIDNFO `xml:"uniqueid,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
}

type element struct {
	name     xml.Name
	attrs    []xml.Attr
	text     strings.Builder
	children []*element
}

// Parse reads at most MaxNFOBytes plus one overflow byte from r. It does not
// close r. All limits and field errors fail the entire document without partial
// output.
func Parse(r io.Reader) (Document, error) {
	return ParseWithProviderDeclarations(r, nil)
}

// ParseWithProviderDeclarations uses the same acceptance rules as Parse.
// For advisory comparisons, it reports each validated provider declaration
// after normalization, before a later value can supersede it in Document.
// Declarations can be observed before a later error; discard them on error.
func ParseWithProviderDeclarations(r io.Reader, observe func(key, value string)) (Document, error) {
	roots, err := readNFORoots(r, false)
	if err != nil {
		return Document{}, err
	}
	return extractNFOWithProviderDeclarations(roots[0], observe)
}

// ParseEpisode accepts an ordinary episode NFO or a bounded pair of complete
// episode roots with explicit matching numbers. The result reports whether the
// metadata describes both episodes; on failure it contains no partial facts.
func ParseEpisode(r io.Reader, pair EpisodePair) (Document, bool, error) {
	if pair.Season < 0 || pair.Season > 999 || pair.First < 0 || pair.First >= 9999 || pair.Last != pair.First+1 {
		return Document{}, false, fmt.Errorf("invalid physical episode pair")
	}
	roots, err := readNFORoots(r, true)
	if err != nil {
		return Document{}, false, err
	}
	if !episodeNFORoot(roots[0]) {
		return Document{}, false, fmt.Errorf("NFO root is not an episode")
	}
	first, err := extractNFO(roots[0])
	if err != nil || len(roots) == 1 {
		return first, false, err
	}
	second, err := extractNFO(roots[1])
	if err != nil {
		return Document{}, false, err
	}
	if !matchesEpisodeNFO(roots[0], first, pair.Season, pair.First) || !matchesEpisodeNFO(roots[1], second, pair.Season, pair.Last) {
		return Document{}, false, fmt.Errorf("NFO episode pair does not match the physical season and file numbers")
	}
	if first.OfficialRating != second.OfficialRating || !sameNFOTags(first.Tags, second.Tags) {
		return Document{}, false, fmt.Errorf("NFO episode pair has conflicting rating or tag policy")
	}
	if len(first.Genres)+len(second.Genres) > MaxEntries || len(first.Tags)+len(second.Tags) > MaxEntries ||
		len(first.Studios)+len(second.Studios) > MaxEntries || len(first.People)+len(second.People) > MaxEntries ||
		len(first.ProviderIDs)+len(second.ProviderIDs) > MaxEntries {
		return Document{}, false, fmt.Errorf("NFO episode pair exceeds collection limit")
	}
	first.Name = joinNFODescriptiveText(first.Name, second.Name, ",  ")
	first.Overview = joinNFODescriptiveText(first.Overview, second.Overview, "\n\n")
	if len(first.Name) > MaxNameBytes || len(first.Overview) > MaxFieldBytes {
		return Document{}, false, fmt.Errorf("NFO episode pair exceeds combined title or overview limit")
	}
	return first, true, nil
}

// ParseMusicVideo parses a bounded <musicvideo> NFO XML document into a
// Document, supporting album and artist fields in addition to standard scalar
// and collection fields.
func ParseMusicVideo(r io.Reader) (Document, error) {
	roots, err := readNFORoots(r, false)
	if err != nil {
		return Document{}, err
	}
	root := roots[0]
	if root.name.Space != "" || !strings.EqualFold(root.name.Local, KindMusicVideo) {
		return Document{}, fmt.Errorf("NFO metadata: expected musicvideo root")
	}
	doc, err := extractRoot(root, nil, true)
	if err != nil {
		return Document{}, fmt.Errorf("NFO metadata: %w", err)
	}
	return doc, nil
}

// DecodeUTF8Bytes validates wire bytes and decodes only BOM-marked UTF-16.
// UTF-8 BOM is stripped. Invalid UTF-8 or truncated/unpaired UTF-16 returns
// an error.
func DecodeUTF8Bytes(data []byte) ([]byte, Encoding, error) {
	var order binary.ByteOrder
	var enc Encoding
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		order, enc = binary.LittleEndian, EncodingUTF16LE
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		order, enc = binary.BigEndian, EncodingUTF16BE
	default:
		if !utf8.Valid(data) {
			return nil, EncodingUTF8, fmt.Errorf("NFO input must be valid UTF-8 or BOM-marked UTF-16")
		}
		return bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), EncodingUTF8, nil
	}

	data = data[2:]
	if len(data)%2 != 0 {
		return nil, enc, fmt.Errorf("NFO UTF-16 input has a truncated code unit")
	}
	decoded := make([]byte, 0, len(data)/2)
	for len(data) != 0 {
		ch := rune(order.Uint16(data))
		data = data[2:]
		if utf16.IsSurrogate(ch) {
			if len(data) == 0 {
				return nil, enc, fmt.Errorf("NFO UTF-16 input has an unpaired surrogate")
			}
			ch = utf16.DecodeRune(ch, rune(order.Uint16(data)))
			if ch == utf8.RuneError {
				return nil, enc, fmt.Errorf("NFO UTF-16 input has an unpaired surrogate")
			}
			data = data[2:]
		}
		decoded = utf8.AppendRune(decoded, ch)
	}
	return decoded, enc, nil
}

// SeasonMatchesRecovery checks all explicit season numbers in the original
// document. Normal imports intentionally ignore the seasonnumber spelling.
func SeasonMatchesRecovery(data []byte, expected int) bool {
	roots, err := readNFORoots(bytes.NewReader(data), false)
	if err != nil || roots[0].name.Space != "" || !strings.EqualFold(roots[0].name.Local, KindSeason) {
		return false
	}
	for _, field := range roots[0].children {
		name := strings.ToLower(field.name.Local)
		if field.name.Space != "" || name != "season" && name != "seasonnumber" {
			continue
		}
		text, err := scalarText(field)
		if err != nil {
			return false
		}
		number, err := ParseInteger(text, name, 0, math.MaxInt32)
		if err != nil || number == nil || *number != expected {
			return false
		}
	}
	return true
}

// IntegrityFailure classifies only wire/structural damage, not every import
// rejection. Its caller must separately establish a stable, complete read.
// Unsupported encodings, resource limits, and metadata/identity disagreements
// are not permission to replace a document.
func IntegrityFailure(data []byte) string {
	if len(data) == 0 {
		return "empty"
	}
	if len(data) > MaxNFOBytes || bytes.HasPrefix(data, []byte{0xff, 0xfe, 0, 0}) ||
		bytes.HasPrefix(data, []byte{0, 0, 0xfe, 0xff}) ||
		bytes.HasPrefix(data, []byte{0, '<', 0}) || bytes.HasPrefix(data, []byte{'<', 0}) ||
		bytes.HasPrefix(data, []byte{0, 0, 0, '<'}) {
		return ""
	}
	decoded, enc, err := DecodeUTF8Bytes(data)
	if err != nil {
		// The prefix of a UTF-8/ASCII declaration is available even when
		// later bytes are bad. Do not label a known unsupported encoding
		// as corruption merely because it failed UTF-8 validation.
		if enc == EncodingUTF8 && !knownNFOIntegrityDeclaration(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), enc) {
			return ""
		}
		return "malformed"
	}
	if !knownNFOIntegrityDeclaration(decoded, enc) {
		return ""
	}
	// Structural integrity is independent of whether this file is entitled
	// to carry two episode roots, or has accepted fields and numbering.
	_, err = parseXML(decoded, enc, true)
	var syntax *xml.SyntaxError
	if errors.As(err, &syntax) {
		return "malformed"
	}
	return ""
}

// NormalizeSeriesStatus uses the two values declared by the pinned Emby SDK.
// Absence is represented separately by a nil pointer, never by a guessed state.
func NormalizeSeriesStatus(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "continuing":
		return "Continuing", true
	case "ended":
		return "Ended", true
	default:
		return "", false
	}
}

// ProviderKeyEqual matches a known ASCII provider name without allowing a
// Unicode lookalike from an imported identifier to select an adapter.
func ProviderKeyEqual(key, name string) bool {
	return strings.EqualFold(key, name) && !strings.ContainsFunc(key, func(ch rune) bool { return ch > unicode.MaxASCII })
}

// NormalizeProviderKey canonicalizes well-known ASCII provider keys
// (IMDb, TMDB, TVDB, MusicBrainz variants) while preserving unknown keys.
func NormalizeProviderKey(key string) string {
	key = strings.TrimSpace(key)
	switch {
	case ProviderKeyEqual(key, "imdb"):
		return "Imdb"
	case ProviderKeyEqual(key, "tmdb") || ProviderKeyEqual(key, "tmdb-tv"):
		return "Tmdb"
	case ProviderKeyEqual(key, "tvdb"):
		return "Tvdb"
	case ProviderKeyEqual(key, "musicbrainz"):
		return "MusicBrainz"
	case ProviderKeyEqual(key, "musicbrainzrecording"):
		return "MusicBrainzRecording"
	case ProviderKeyEqual(key, "musicbrainzrelease"):
		return "MusicBrainzRelease"
	case ProviderKeyEqual(key, "musicbrainzreleasegroup"):
		return "MusicBrainzReleaseGroup"
	case ProviderKeyEqual(key, "musicbrainzartist"):
		return "MusicBrainzArtist"
	default:
		return key
	}
}

// ValidateLocalProviderID bounds opaque metadata in imported or locked values.
// It does not validate an identifier for an online request.
func ValidateLocalProviderID(key, value string) error {
	if !validProviderText(key, maxProviderKey) {
		return fmt.Errorf("provider key must be bounded nonblank UTF-8 without control characters")
	}
	if !validProviderText(value, maxProviderID) {
		return fmt.Errorf("provider ID must be bounded nonblank UTF-8 without control characters")
	}
	return nil
}

// ParseInteger validates and parses a non-negative ASCII decimal integer within
// [minimum, maximum]. Empty text returns (nil, nil).
func ParseInteger(text, field string, minimum, maximum int64) (*int, error) {
	if text == "" {
		return nil, nil
	}
	for _, character := range text {
		if character < '0' || character > '9' {
			return nil, fmt.Errorf("NFO %s must be a decimal integer", field)
		}
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value < minimum || value > maximum {
		return nil, fmt.Errorf("NFO %s is outside its allowed range", field)
	}
	result := int(value)
	return &result, nil
}

// ParseRating validates and parses a finite unsigned decimal rating in [0, 10].
// Empty text returns (nil, nil).
func ParseRating(text string) (*float64, error) {
	if text == "" {
		return nil, nil
	}
	// Hexadecimal, nonfinite, and signed forms are outside the local contract.
	for _, character := range text {
		if character < '0' || character > '9' {
			if character != '.' {
				return nil, fmt.Errorf("NFO rating must be a decimal number from 0 to 10")
			}
		}
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 10 {
		return nil, fmt.Errorf("NFO rating must be a decimal number from 0 to 10")
	}
	return &value, nil
}

// ParseDate parses a strict ISO date (YYYY-MM-DD) or RFC3339 timestamp with at
// most nanosecond precision, normalized to UTC within years 1..9999.
// Empty text returns (nil, nil).
func ParseDate(text, field string) (*time.Time, error) {
	if text == "" {
		return nil, nil
	}
	if !DateSyntax(text) {
		return nil, fmt.Errorf("NFO %s must be a date or RFC3339 timestamp", field)
	}
	value, err := time.Parse("2006-01-02", text)
	if err != nil {
		value, err = time.Parse(time.RFC3339, text)
	}
	if err != nil || value.Year() < 1 || value.Year() > 9999 {
		return nil, fmt.Errorf("NFO %s must be a valid date or RFC3339 timestamp", field)
	}
	value = value.UTC()
	if value.Year() < 1 || value.Year() > 9999 {
		return nil, fmt.Errorf("NFO %s UTC date is outside its allowed range", field)
	}
	return &value, nil
}

// DateSyntax checks the strict wire shape of YYYY-MM-DD or RFC3339 timestamps
// before invoking time.Parse so malformed offsets or single-digit hours are
// rejected rather than silently normalized.
func DateSyntax(text string) bool {
	if len(text) < 10 || text[4] != '-' || text[7] != '-' ||
		!decimalDigits(text[:4]) || !decimalDigits(text[5:7]) || !decimalDigits(text[8:10]) {
		return false
	}
	if len(text) == 10 {
		return true
	}
	if len(text) < 20 || text[10] != 'T' || text[13] != ':' || text[16] != ':' ||
		!decimalDigits(text[11:13]) || !decimalDigits(text[14:16]) || !decimalDigits(text[17:19]) {
		return false
	}
	zone := len(text) - 1
	if text[zone] != 'Z' {
		zone = len(text) - 6
		if zone < 19 || (text[zone] != '+' && text[zone] != '-') || text[zone+3] != ':' ||
			!decimalDigits(text[zone+1:zone+3]) || !decimalDigits(text[zone+4:]) {
			return false
		}
		hour := (text[zone+1]-'0')*10 + text[zone+2] - '0'
		minute := (text[zone+4]-'0')*10 + text[zone+5] - '0'
		if hour > 23 || minute > 59 {
			return false
		}
	}
	if zone == 19 {
		return true
	}
	return zone >= 21 && zone <= 29 && text[19] == '.' && decimalDigits(text[20:zone])
}

func readNFORoots(r io.Reader, allowEpisodePair bool) ([]*element, error) {
	if r == nil {
		return nil, fmt.Errorf("NFO reader is nil")
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxNFOBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read NFO: %w", err)
	}
	if len(data) > MaxNFOBytes {
		return nil, fmt.Errorf("NFO input exceeds %d bytes", MaxNFOBytes)
	}
	data, encoding, err := DecodeUTF8Bytes(data)
	if err != nil {
		return nil, err
	}
	return parseXML(data, encoding, allowEpisodePair)
}

func extractNFO(root *element) (Document, error) {
	return extractNFOWithProviderDeclarations(root, nil)
}

func extractNFOWithProviderDeclarations(root *element, observe func(key, value string)) (Document, error) {
	result, err := extractRoot(root, observe, false)
	if err != nil {
		return Document{}, fmt.Errorf("NFO metadata: %w", err)
	}
	return result, nil
}

func parseXML(data []byte, encoding Encoding, allowEpisodePair bool) ([]*element, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	// The bytes are already UTF-8. Only an encoding corroborated by the BOM
	// can pass through the decoder's charset hook; it is not a text converter.
	if encoding != EncodingUTF8 {
		decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
			if !encoding.MatchesDeclaration(label) {
				return nil, fmt.Errorf("NFO XML declaration does not match the input encoding")
			}
			return input, nil
		}
	}
	// Keep Strict enabled and Entity unset; there is no external resolver.
	var roots []*element
	var stack []*element
	var elements int
	var contentSeen, invalidPairMarkup bool
	for {
		offset := decoder.InputOffset()
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode NFO XML: %w", err)
		}
		switch token := token.(type) {
		case xml.StartElement:
			contentSeen = true
			elements++
			if elements > MaxElements || len(stack) >= MaxXMLDepth {
				return nil, fmt.Errorf("NFO XML structure exceeds element or depth limit")
			}
			if err := checkAttributes(token); err != nil {
				return nil, err
			}
			if allowEpisodePair {
				for _, attr := range token.Attr {
					// encoding/xml can resolve an illegally emptied prefix as
					// an unqualified name. Do not accept that as pair evidence.
					invalidPairMarkup = invalidPairMarkup || attr.Name.Space == "xmlns" && attr.Value == ""
				}
			}
			node := &element{name: token.Name, attrs: token.Attr}
			if len(stack) == 0 {
				if len(roots) != 0 && (!allowEpisodePair || len(roots) != 1 || !episodeNFORoot(roots[0]) || !episodeNFORoot(node)) {
					return nil, fmt.Errorf("NFO XML has unexpected additional root")
				}
				roots = append(roots, node)
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) == 0 {
				return nil, fmt.Errorf("unexpected NFO XML closing element")
			}
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 {
				if !xmlWhitespace(token) {
					return nil, fmt.Errorf("NFO XML has text outside its root")
				}
				// Whitespace produced by CDATA or an entity is not a valid
				// separator or epilogue between complete episode fragments.
				invalidPairMarkup = invalidPairMarkup || allowEpisodePair && !xmlWhitespace(data[offset:decoder.InputOffset()])
			} else {
				current := stack[len(stack)-1]
				if len(token) > MaxFieldBytes-current.text.Len() {
					return nil, fmt.Errorf("NFO XML text exceeds field limit")
				}
				current.text.Write(token)
			}
			contentSeen = true
		case xml.Directive:
			return nil, fmt.Errorf("NFO XML directives and DOCTYPE are not supported")
		case xml.ProcInst:
			if token.Target != "xml" || contentSeen {
				return nil, fmt.Errorf("NFO XML processing instruction is not supported here")
			}
			if err := checkDeclaration(token.Inst, encoding); err != nil {
				return nil, err
			}
			contentSeen = true
		case xml.Comment:
			contentSeen = true
		}
	}
	if len(roots) == 0 || len(stack) != 0 {
		return nil, fmt.Errorf("NFO XML has no complete root element")
	}
	if len(roots) == 2 && invalidPairMarkup {
		return nil, fmt.Errorf("NFO episode pair has invalid fragment markup")
	}
	return roots, nil
}

func xmlWhitespace(data []byte) bool {
	for _, character := range data {
		if character != ' ' && character != '\t' && character != '\r' && character != '\n' {
			return false
		}
	}
	return true
}

func checkAttributes(token xml.StartElement) error {
	if len(token.Name.Local) > MaxFieldBytes || len(token.Name.Space) > MaxFieldBytes || len(token.Attr) > MaxAttributes {
		return fmt.Errorf("NFO XML name or attributes exceed limit")
	}
	seen := make(map[xml.Name]bool, len(token.Attr))
	for _, attribute := range token.Attr {
		if seen[attribute.Name] {
			return fmt.Errorf("NFO XML has duplicate attributes")
		}
		seen[attribute.Name] = true
		if len(attribute.Name.Local) > MaxFieldBytes || len(attribute.Name.Space) > MaxFieldBytes || len(attribute.Value) > MaxFieldBytes {
			return fmt.Errorf("NFO XML attribute exceeds field limit")
		}
	}
	return nil
}

// Let encoding/xml parse declaration attributes instead of introducing a second
// XML lexer. The XML 1.0 declaration must agree with the detected wire encoding.
func checkDeclaration(data []byte, encoding Encoding) error {
	if len(data) > MaxFieldBytes || bytes.ContainsAny(data, "<>&") {
		return fmt.Errorf("invalid NFO XML declaration")
	}
	decoder := xml.NewDecoder(strings.NewReader("<declaration " + string(data) + "/>"))
	token, err := decoder.Token()
	if err != nil {
		return fmt.Errorf("invalid NFO XML declaration: %w", err)
	}
	start, ok := token.(xml.StartElement)
	if !ok || len(start.Attr) == 0 || start.Attr[0].Name != (xml.Name{Local: "version"}) || start.Attr[0].Value != "1.0" {
		return fmt.Errorf("NFO XML declaration must begin with version 1.0")
	}
	if err := checkAttributes(start); err != nil {
		return err
	}
	standaloneSeen := false
	for _, attribute := range start.Attr[1:] {
		if attribute.Name.Space != "" {
			return fmt.Errorf("invalid NFO XML declaration attribute")
		}
		switch attribute.Name.Local {
		case "encoding":
			if standaloneSeen || !encoding.MatchesDeclaration(attribute.Value) {
				return fmt.Errorf("NFO XML declaration must match the input encoding and precede standalone")
			}
		case "standalone":
			if attribute.Value != "yes" && attribute.Value != "no" {
				return fmt.Errorf("invalid NFO XML standalone declaration")
			}
			standaloneSeen = true
		default:
			return fmt.Errorf("unsupported NFO XML declaration attribute")
		}
	}
	if token, err = decoder.Token(); err != nil {
		return fmt.Errorf("invalid NFO XML declaration: %w", err)
	}
	if _, ok := token.(xml.EndElement); !ok {
		return fmt.Errorf("invalid NFO XML declaration content")
	}
	if _, err = decoder.Token(); err != io.EOF {
		return fmt.Errorf("invalid trailing NFO XML declaration content")
	}
	return nil
}

func knownNFOIntegrityDeclaration(data []byte, enc Encoding) bool {
	if !bytes.HasPrefix(data, []byte("<?xml")) || len(data) <= 5 || !xmlWhitespace(data[5:6]) {
		return true
	}
	declaration, _, found := bytes.Cut(data[5:min(len(data), MaxFieldBytes+5)], []byte("?>"))
	return !found || checkDeclaration(declaration, enc) == nil
}

func extractRoot(root *element, observeProvider func(key, value string), allowMusicVideo bool) (Document, error) {
	result := Document{Kind: strings.ToLower(root.name.Local)}
	if root.name.Space != "" {
		return Document{}, fmt.Errorf("namespaced NFO roots are not supported")
	}
	switch result.Kind {
	case KindMovie, KindTVShow, KindEpisode, KindSeason, KindAlbum, KindArtist:
	case KindMusicVideo:
		if !allowMusicVideo {
			return Document{}, fmt.Errorf("unsupported NFO root")
		}
	default:
		return Document{}, fmt.Errorf("unsupported NFO root")
	}
	if !xmlWhitespace([]byte(root.text.String())) {
		return Document{}, fmt.Errorf("NFO root must contain metadata elements")
	}
	fields := make(map[string]string)
	for _, child := range root.children {
		if child.name.Space != "" {
			continue
		}
		name := strings.ToLower(child.name.Local)
		switch name {
		case "title", "sorttitle", "originaltitle", "plot", "year", "premiered", "aired", "enddate", "rating", "mpaa":
			if err := collectScalar(fields, name, child); err != nil {
				return Document{}, err
			}
		case "album":
			if result.Kind == KindMusicVideo {
				if err := collectScalar(fields, name, child); err != nil {
					return Document{}, err
				}
			}
		case "artist":
			if result.Kind == KindMusicVideo {
				value, err := scalarText(child)
				if err != nil {
					return Document{}, err
				}
				if err := appendUnique(&result.Artists, value); err != nil {
					return Document{}, err
				}
			}
		case "season", "episode":
			// Emby writes -1 season/episode placeholders on a series document.
			// Only levels that use these fields assign or validate a number.
			if result.Kind == KindEpisode || (result.Kind == KindSeason && name == "season") {
				if err := collectScalar(fields, name, child); err != nil {
					return Document{}, err
				}
			}
		case "status":
			if result.Kind == KindTVShow {
				if err := collectScalar(fields, name, child); err != nil {
					return Document{}, err
				}
			}
		case "airsbefore_season", "airsafter_season", "airsbefore_episode", "displayseason", "displayafterseason", "displayepisode":
			if result.Kind == KindEpisode {
				canonical := map[string]string{
					"displayseason":      "airsbefore_season",
					"displayafterseason": "airsafter_season",
					"displayepisode":     "airsbefore_episode",
				}[name]
				if canonical != "" {
					name = canonical
				}
				if err := collectScalar(fields, name, child); err != nil {
					return Document{}, err
				}
			}
		case "name":
			if result.Kind == KindAlbum || result.Kind == KindArtist {
				if err := collectScalar(fields, name, child); err != nil {
					return Document{}, err
				}
			}
		case "genre", "tag", "studio":
			value, err := scalarText(child)
			if err != nil {
				return Document{}, err
			}
			target := &result.Genres
			if name == "tag" {
				target = &result.Tags
			} else if name == "studio" {
				target = &result.Studios
			}
			if err := appendUnique(target, value); err != nil {
				return Document{}, err
			}
		case "uniqueid", "imdbid", "tmdbid", "tvdbid":
			if err := collectProvider(&result, child, name, observeProvider); err != nil {
				return Document{}, err
			}
		case "actor", "director", "writer", "credits":
			person, err := parsePerson(child, name)
			if err != nil {
				return Document{}, err
			}
			if person.Name != "" {
				if len(result.People) >= MaxEntries {
					return Document{}, fmt.Errorf("NFO people exceed collection limit")
				}
				result.People = append(result.People, person)
			}
		}
	}
	result.Name = fields["title"]
	if result.Name == "" {
		result.Name = fields["name"]
	}
	result.SortName = fields["sorttitle"]
	// Catalog names participate in PostgreSQL B-tree indexes. Bound their
	// decoded UTF-8 bytes before a valid NFO can make an entire scan fail.
	if len(result.Name) > MaxNameBytes || len(result.SortName) > MaxNameBytes {
		return Document{}, fmt.Errorf("NFO title and sort title must not exceed %d UTF-8 bytes", MaxNameBytes)
	}
	result.OriginalTitle = fields["originaltitle"]
	result.Overview = fields["plot"]
	result.OfficialRating = fields["mpaa"]
	result.Album = fields["album"]
	var err error
	if result.ProductionYear, err = ParseInteger(fields["year"], "year", 1, 9999); err != nil {
		return Document{}, err
	}
	season, err := ParseInteger(fields["season"], "season", 0, math.MaxInt32)
	if err != nil {
		return Document{}, err
	}
	episode, err := ParseInteger(fields["episode"], "episode", 0, math.MaxInt32)
	if err != nil {
		return Document{}, err
	}
	if result.Kind == KindSeason {
		result.IndexNumber = season
	} else if result.Kind == KindEpisode {
		result.IndexNumber, result.ParentIndexNumber = episode, season
		for _, field := range []struct {
			name   string
			target **int
		}{
			{"airsbefore_season", &result.AirsBeforeSeasonNumber},
			{"airsafter_season", &result.AirsAfterSeasonNumber},
			{"airsbefore_episode", &result.AirsBeforeEpisodeNumber},
		} {
			if *field.target, err = ParseInteger(fields[field.name], field.name, 0, math.MaxInt32); err != nil {
				return Document{}, err
			}
		}
	}
	if fields["status"] != "" {
		status, valid := NormalizeSeriesStatus(fields["status"])
		if !valid {
			return Document{}, fmt.Errorf("NFO status must be Continuing or Ended")
		}
		result.Status = &status
	}
	if result.CommunityRating, err = ParseRating(fields["rating"]); err != nil {
		return Document{}, err
	}
	premiered, err := ParseDate(fields["premiered"], "premiered")
	if err != nil {
		return Document{}, err
	}
	aired, err := ParseDate(fields["aired"], "aired")
	if err != nil {
		return Document{}, err
	}
	result.PremiereDate = premiered
	if premiered == nil {
		result.PremiereDate = aired
	}
	if result.EndDate, err = ParseDate(fields["enddate"], "enddate"); err != nil {
		return Document{}, err
	}
	return result, nil
}

func scalarText(node *element) (string, error) {
	if len(node.children) != 0 {
		return "", fmt.Errorf("NFO scalar fields must contain text only")
	}
	return strings.TrimSpace(node.text.String()), nil
}

func collectScalar(fields map[string]string, name string, node *element) error {
	value, err := scalarText(node)
	if err != nil || value == "" {
		return err
	}
	if previous, exists := fields[name]; exists && previous != value {
		return fmt.Errorf("NFO field %s has conflicting values", name)
	}
	fields[name] = value
	return nil
}

func appendUnique(target *[]string, value string) error {
	if value == "" {
		return nil
	}
	for _, existing := range *target {
		if existing == value {
			return nil
		}
	}
	if len(*target) >= MaxEntries {
		return fmt.Errorf("NFO values exceed collection limit")
	}
	*target = append(*target, value)
	return nil
}

func collectProvider(result *Document, node *element, name string, observe func(key, value string)) error {
	value, err := scalarText(node)
	if err != nil || value == "" || value == "0" {
		return err
	}
	key := strings.TrimSuffix(name, "id")
	if name == "uniqueid" {
		key = ""
		for _, attribute := range node.attrs {
			if attribute.Name.Space == "" && attribute.Name.Local == "type" {
				key = strings.TrimSpace(attribute.Value)
			}
		}
	}
	switch {
	case key == "" || ProviderKeyEqual(key, "default"):
		return nil
	case ProviderKeyEqual(key, "imdb"):
		key = "Imdb"
	case ProviderKeyEqual(key, "tmdb") || ProviderKeyEqual(key, "tmdb-tv"):
		key = "Tmdb"
	case ProviderKeyEqual(key, "tvdb"):
		key = "Tvdb"
	}
	if err := ValidateLocalProviderID(key, value); err != nil {
		return err
	}
	if _, exists := result.ProviderIDs[key]; !exists && len(result.ProviderIDs) >= MaxEntries {
		return fmt.Errorf("NFO providers exceed collection limit")
	}
	if result.ProviderIDs == nil {
		result.ProviderIDs = make(map[string]string)
	}
	if observe != nil {
		observe(key, value)
	}
	// The last non-placeholder value for a normalized key wins, regardless
	// of whether it used the legacy element or the uniqueid spelling.
	result.ProviderIDs[key] = value
	return nil
}

func parsePerson(node *element, name string) (Person, error) {
	person := Person{Type: "Writer"}
	if name == "director" {
		person.Type = "Director"
	} else if name == "actor" {
		person.Type = "Actor"
	}
	if name != "actor" {
		value, err := scalarText(node)
		person.Name = value
		return person, err
	}
	if !xmlWhitespace([]byte(node.text.String())) {
		return Person{}, fmt.Errorf("NFO actor must contain credit fields")
	}
	fields := make(map[string]string)
	for _, child := range node.children {
		if child.name.Space != "" {
			continue
		}
		field := strings.ToLower(child.name.Local)
		if field == "name" || field == "role" || field == "order" {
			if err := collectScalar(fields, field, child); err != nil {
				return Person{}, err
			}
		}
	}
	person.Name, person.Role = fields["name"], fields["role"]
	var err error
	person.SortOrder, err = ParseInteger(fields["order"], "actor order", 0, math.MaxInt32)
	if err != nil {
		return Person{}, err
	}
	if person.Name == "" && (person.Role != "" || person.SortOrder != nil) {
		return Person{}, fmt.Errorf("NFO actor credit requires a name")
	}
	return person, nil
}

func episodeNFORoot(root *element) bool {
	return root.name.Space == "" && strings.EqualFold(root.name.Local, KindEpisode)
}

func matchesEpisodeNFO(root *element, value Document, season, episode int) bool {
	if value.ParentIndexNumber == nil || *value.ParentIndexNumber != season || value.IndexNumber == nil || *value.IndexNumber != episode {
		return false
	}
	var seasons, episodes int
	for _, child := range root.children {
		if child.name.Space != "" {
			continue
		}
		switch strings.ToLower(child.name.Local) {
		case "season":
			seasons++
		case "episode":
			episodes++
		}
	}
	return seasons == 1 && episodes == 1
}

func sameNFOTags(first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	left, right := slices.Clone(first), slices.Clone(second)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func joinNFODescriptiveText(first, second, separator string) string {
	if first == "" {
		return second
	}
	if second == "" {
		return first
	}
	return first + separator + second
}

func validProviderText(value string, maximum int) bool {
	return len(value) <= maximum && utf8.ValidString(value) && strings.TrimSpace(value) != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

func decimalDigits(text string) bool {
	if text == "" {
		return false
	}
	for _, character := range text {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}
