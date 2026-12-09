package metacodec

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// PlexCodec decodes Plex JSON (MediaContainer.Metadata[0]) and Plex XML
// (<MediaContainer><Video|Directory|Track ...>) metadata exports into
// CanonicalMetadata, and encodes CanonicalMetadata to Plex JSON.
type PlexCodec struct{}

// Name returns the codec identifier "plex".
func (PlexCodec) Name() string { return "plex" }

type plexJSONEnvelope struct {
	MediaContainer *plexJSONContainer `json:"MediaContainer"`
}

type plexJSONContainer struct {
	Size     int            `json:"size"`
	Metadata []plexMetadata `json:"Metadata"`
}

type plexTag struct {
	Tag  string `json:"tag,omitempty" xml:"tag,attr"`
	Role string `json:"role,omitempty" xml:"role,attr"`
}

type plexGUID struct {
	ID string `json:"id" xml:"id,attr"`
}

type plexRating struct {
	Type  string  `json:"type,omitempty" xml:"type,attr"`
	Image string  `json:"image,omitempty" xml:"image,attr"`
	Value float64 `json:"value" xml:"value,attr"`
}

type plexMetadata struct {
	RatingKey             string       `json:"ratingKey,omitempty" xml:"ratingKey,attr"`
	Key                   string       `json:"key,omitempty" xml:"key,attr"`
	GUID                  string       `json:"guid,omitempty" xml:"guid,attr"`
	Type                  string       `json:"type,omitempty" xml:"type,attr"`
	Title                 string       `json:"title,omitempty" xml:"title,attr"`
	TitleSort             string       `json:"titleSort,omitempty" xml:"titleSort,attr"`
	OriginalTitle         string       `json:"originalTitle,omitempty" xml:"originalTitle,attr"`
	Summary               string       `json:"summary,omitempty" xml:"summary,attr"`
	Tagline               string       `json:"tagline,omitempty" xml:"tagline,attr"`
	Year                  int          `json:"year,omitempty" xml:"year,attr"`
	OriginallyAvailableAt string       `json:"originallyAvailableAt,omitempty" xml:"originallyAvailableAt,attr"`
	ContentRating         string       `json:"contentRating,omitempty" xml:"contentRating,attr"`
	Rating                float64      `json:"rating,omitempty" xml:"rating,attr"`
	AudienceRating        float64      `json:"audienceRating,omitempty" xml:"audienceRating,attr"`
	Studio                string       `json:"studio,omitempty" xml:"studio,attr"`
	Index                 *int         `json:"index,omitempty" xml:"index,attr"`
	ParentIndex           *int         `json:"parentIndex,omitempty" xml:"parentIndex,attr"`
	Thumb                 string       `json:"thumb,omitempty" xml:"thumb,attr"`
	Art                   string       `json:"art,omitempty" xml:"art,attr"`
	ClearLogo             string       `json:"clearLogo,omitempty" xml:"clearLogo,attr"`
	Genres                []plexTag    `json:"Genre,omitempty" xml:"Genre"`
	Labels                []plexTag    `json:"Label,omitempty" xml:"Label"`
	Tags                  []plexTag    `json:"Tag,omitempty" xml:"Tag"`
	Directors             []plexTag    `json:"Director,omitempty" xml:"Director"`
	Writers               []plexTag    `json:"Writer,omitempty" xml:"Writer"`
	Roles                 []plexTag    `json:"Role,omitempty" xml:"Role"`
	Guids                 []plexGUID   `json:"Guid,omitempty" xml:"Guid"`
	Ratings               []plexRating `json:"Rating,omitempty" xml:"Rating"`
}

// Decode auto-detects Plex JSON or Plex XML metadata and converts the first
// item inside MediaContainer into CanonicalMetadata.
func (PlexCodec) Decode(r io.Reader) (CanonicalMetadata, error) {
	raw, err := readBounded(r, maxMetadataBytes)
	if err != nil {
		return CanonicalMetadata{}, err
	}

	trimmed := bytes.TrimSpace(raw)
	switch trimmed[0] {
	case '{':
		return decodePlexJSON(trimmed)
	case '<':
		return decodePlexXML(trimmed)
	default:
		return CanonicalMetadata{}, fmt.Errorf("%w: expected Plex JSON or XML", ErrInvalidFormat)
	}
}

func decodePlexJSON(raw []byte) (CanonicalMetadata, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var env plexJSONEnvelope
	if err := dec.Decode(&env); err != nil {
		return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return CanonicalMetadata{}, fmt.Errorf("%w: unexpected trailing JSON data", ErrInvalidFormat)
	}
	if env.MediaContainer == nil || len(env.MediaContainer.Metadata) == 0 {
		return CanonicalMetadata{}, fmt.Errorf("%w: missing MediaContainer.Metadata[0]", ErrInvalidFormat)
	}
	return plexItemToCanonical(env.MediaContainer.Metadata[0]), nil
}

func decodePlexXML(raw []byte) (CanonicalMetadata, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))

	// Locate root element.
	var root xml.StartElement
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return CanonicalMetadata{}, fmt.Errorf("%w: missing XML root element", ErrInvalidFormat)
			}
			return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
		}
		if se, ok := tok.(xml.StartElement); ok {
			root = se
			break
		}
	}
	if root.Name.Local != "MediaContainer" {
		return CanonicalMetadata{}, fmt.Errorf("%w: expected <MediaContainer>, got <%s>", ErrInvalidFormat, root.Name.Local)
	}

	// Find first Video, Directory, or Track element inside MediaContainer.
	var item plexMetadata
	found := false
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "Video", "Directory", "Track":
				if !found {
					if err := dec.DecodeElement(&item, &t); err != nil {
						return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
					}
					found = true
					continue
				}
			}
			if err := dec.Skip(); err != nil {
				return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
			}
		case xml.EndElement:
			if t.Name.Local == root.Name.Local {
				if !found {
					return CanonicalMetadata{}, fmt.Errorf("%w: MediaContainer has no Video/Directory/Track entry", ErrInvalidFormat)
				}
				return plexItemToCanonical(item), nil
			}
		}
	}

	if !found {
		return CanonicalMetadata{}, fmt.Errorf("%w: MediaContainer has no Video/Directory/Track entry", ErrInvalidFormat)
	}
	return plexItemToCanonical(item), nil
}

func plexItemToCanonical(item plexMetadata) CanonicalMetadata {
	kind := plexTypeToKind(item.Type)
	doc := CanonicalMetadata{
		Format:          FormatTag,
		Version:         FormatVersion,
		Kind:            kind,
		Title:           strings.TrimSpace(item.Title),
		SortTitle:       strings.TrimSpace(item.TitleSort),
		OriginalTitle:   strings.TrimSpace(item.OriginalTitle),
		Overview:        strings.TrimSpace(item.Summary),
		Tagline:         strings.TrimSpace(item.Tagline),
		ReleaseYear:     item.Year,
		PremiereDate:    strings.TrimSpace(item.OriginallyAvailableAt),
		ParentalRating:  strings.TrimSpace(item.ContentRating),
		CommunityRating: item.Rating,
	}

	if doc.ReleaseYear == 0 {
		if y, ok := inferYearFromDate(doc.PremiereDate); ok {
			doc.ReleaseYear = y
		}
	}

	ratings := make(map[string]float64)
	if item.AudienceRating != 0 {
		ratings["audience"] = item.AudienceRating
		if doc.CommunityRating == 0 {
			doc.CommunityRating = item.AudienceRating
		}
	}
	for _, r := range item.Ratings {
		if r.Value == 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(r.Type))
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(r.Image))
		}
		if key != "" {
			ratings[key] = r.Value
		}
	}
	if len(ratings) > 0 {
		doc.Ratings = ratings
	}

	switch kind {
	case KindEpisode, KindTrack:
		if item.ParentIndex != nil || item.Index != nil {
			doc.Orderings = append(doc.Orderings, Ordering{
				Scheme:   OrderingAired,
				GroupNum: derefInt(item.ParentIndex),
				ItemNum:  derefInt(item.Index),
			})
		}
	case KindSeason:
		if item.Index != nil {
			doc.Orderings = append(doc.Orderings, Ordering{
				Scheme:   OrderingAired,
				GroupNum: *item.Index,
			})
		}
	}

	for _, g := range item.Genres {
		doc.Genres = appendUnique(doc.Genres, g.Tag)
	}
	for _, l := range item.Labels {
		doc.Tags = appendUnique(doc.Tags, l.Tag)
	}
	for _, t := range item.Tags {
		doc.Tags = appendUnique(doc.Tags, t.Tag)
	}
	if studio := strings.TrimSpace(item.Studio); studio != "" {
		doc.Studios = []string{studio}
	}

	extIDs := make(map[string]string)
	for _, g := range item.Guids {
		if provider, id, ok := parsePlexGUID(g.ID); ok {
			extIDs[provider] = id
		}
	}
	if guid := strings.TrimSpace(item.GUID); guid != "" {
		if provider, id, ok := parsePlexGUID(guid); ok {
			if provider == "plex" {
				doc.CanonicalKey = guid
			} else {
				setIfAbsent(extIDs, provider, id)
			}
		} else {
			doc.CanonicalKey = guid
		}
	}
	if len(extIDs) > 0 {
		doc.ExternalIDs = extIDs
	}

	for _, d := range item.Directors {
		if name := strings.TrimSpace(d.Tag); name != "" {
			doc.Entities = append(doc.Entities, EntityRef{
				Kind: EntityPerson,
				Name: name,
				Role: "director",
			})
		}
	}
	for _, wr := range item.Writers {
		if name := strings.TrimSpace(wr.Tag); name != "" {
			doc.Entities = append(doc.Entities, EntityRef{
				Kind: EntityPerson,
				Name: name,
				Role: "writer",
			})
		}
	}
	for idx, role := range item.Roles {
		if name := strings.TrimSpace(role.Tag); name != "" {
			doc.Entities = append(doc.Entities, EntityRef{
				Kind:      EntityPerson,
				Name:      name,
				Role:      "actor",
				Character: strings.TrimSpace(role.Role),
				SortOrder: idx,
			})
		}
	}

	artwork := make(map[string]string)
	if thumb := strings.TrimSpace(item.Thumb); thumb != "" {
		if kind == KindEpisode || kind == KindTrack {
			artwork["thumb"] = thumb
		} else {
			artwork["poster"] = thumb
		}
	}
	if art := strings.TrimSpace(item.Art); art != "" {
		artwork["backdrop"] = art
	}
	if logo := strings.TrimSpace(item.ClearLogo); logo != "" {
		artwork["logo"] = logo
	}
	if len(artwork) > 0 {
		doc.Artwork = artwork
	}

	return doc
}

// Encode serializes CanonicalMetadata to Plex MediaContainer JSON.
func (PlexCodec) Encode(w io.Writer, doc CanonicalMetadata) error {
	if w == nil {
		return errors.New("metacodec: nil writer")
	}
	if doc.Kind != "" && !ValidKind(doc.Kind) {
		return fmt.Errorf("%w: unknown kind %q", ErrInvalidFormat, doc.Kind)
	}

	item := plexMetadata{
		GUID:                  doc.CanonicalKey,
		Type:                  kindToPlexType(doc.Kind),
		Title:                 doc.Title,
		TitleSort:             doc.SortTitle,
		OriginalTitle:         doc.OriginalTitle,
		Summary:               doc.Overview,
		Tagline:               doc.Tagline,
		Year:                  doc.ReleaseYear,
		OriginallyAvailableAt: doc.PremiereDate,
		ContentRating:         doc.ParentalRating,
		Rating:                doc.CommunityRating,
	}

	if len(doc.Ratings) > 0 {
		keys := sortedKeys(doc.Ratings)
		for _, k := range keys {
			v := doc.Ratings[k]
			if k == "audience" {
				item.AudienceRating = v
				continue
			}
			item.Ratings = append(item.Ratings, plexRating{
				Type:  k,
				Value: v,
			})
		}
	}

	if ord, found := selectPrimaryOrdering(doc.Orderings); found {
		switch doc.Kind {
		case KindEpisode, KindTrack:
			group := ord.GroupNum
			num := ord.ItemNum
			item.ParentIndex = &group
			item.Index = &num
		case KindSeason:
			group := ord.GroupNum
			item.Index = &group
		}
	}

	for _, g := range doc.Genres {
		if s := strings.TrimSpace(g); s != "" {
			item.Genres = append(item.Genres, plexTag{Tag: s})
		}
	}
	for _, t := range doc.Tags {
		if s := strings.TrimSpace(t); s != "" {
			item.Labels = append(item.Labels, plexTag{Tag: s})
		}
	}
	if len(doc.Studios) > 0 {
		item.Studio = doc.Studios[0]
	}

	if len(doc.ExternalIDs) > 0 {
		for _, k := range sortedKeys(doc.ExternalIDs) {
			v := strings.TrimSpace(doc.ExternalIDs[k])
			if v != "" {
				item.Guids = append(item.Guids, plexGUID{ID: k + "://" + v})
			}
		}
	}

	for _, e := range doc.Entities {
		if e.Kind != EntityPerson || strings.TrimSpace(e.Name) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(e.Role)) {
		case "director":
			item.Directors = append(item.Directors, plexTag{Tag: e.Name})
		case "writer":
			item.Writers = append(item.Writers, plexTag{Tag: e.Name})
		default:
			item.Roles = append(item.Roles, plexTag{Tag: e.Name, Role: e.Character})
		}
	}

	if len(doc.Artwork) > 0 {
		if v := strings.TrimSpace(doc.Artwork["poster"]); v != "" {
			item.Thumb = v
		} else if v := strings.TrimSpace(doc.Artwork["thumb"]); v != "" {
			item.Thumb = v
		}
		if v := strings.TrimSpace(doc.Artwork["backdrop"]); v != "" {
			item.Art = v
		}
		if v := strings.TrimSpace(doc.Artwork["logo"]); v != "" {
			item.ClearLogo = v
		}
	}

	env := plexJSONEnvelope{
		MediaContainer: &plexJSONContainer{
			Size:     1,
			Metadata: []plexMetadata{item},
		},
	}

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(env)
}

func plexTypeToKind(plexType string) string {
	switch strings.ToLower(strings.TrimSpace(plexType)) {
	case "movie":
		return KindMovie
	case "show":
		return KindSeries
	case "season":
		return KindSeason
	case "episode":
		return KindEpisode
	case "album":
		return KindAlbum
	case "track":
		return KindTrack
	default:
		return KindOther
	}
}

func kindToPlexType(kind string) string {
	switch kind {
	case KindMovie:
		return "movie"
	case KindSeries:
		return "show"
	case KindSeason:
		return "season"
	case KindEpisode:
		return "episode"
	case KindAlbum:
		return "album"
	case KindTrack:
		return "track"
	default:
		return "other"
	}
}

func parsePlexGUID(raw string) (provider, id string, ok bool) {
	raw = strings.TrimSpace(raw)
	scheme, rest, found := strings.Cut(raw, "://")
	if !found {
		return "", "", false
	}
	if q := strings.IndexByte(rest, '?'); q >= 0 {
		rest = rest[:q]
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", "", false
	}

	scheme = strings.ToLower(strings.TrimSpace(scheme))
	switch scheme {
	case "com.plexapp.agents.imdb", "imdb":
		return "imdb", rest, true
	case "com.plexapp.agents.themoviedb", "tmdb":
		return "tmdb", rest, true
	case "com.plexapp.agents.thetvdb", "tvdb":
		// Legacy tvdb agent GUIDs may look like "12345/1/2"; keep the series ID or whole ID cleanly.
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			if _, err := strconv.Atoi(rest[:slash]); err == nil {
				return "tvdb", rest[:slash], true
			}
		}
		return "tvdb", rest, true
	case "mbid", "musicbrainz":
		return "musicbrainz", rest, true
	case "bangumi", "plex":
		return scheme, rest, true
	default:
		if scheme != "" && !strings.ContainsAny(scheme, " /") {
			return scheme, rest, true
		}
		return "", "", false
	}
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
