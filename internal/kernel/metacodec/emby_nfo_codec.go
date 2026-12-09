package metacodec

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// EmbyNFOCodec decodes and encodes Emby/Kodi XML NFO documents (<movie>,
// <tvshow>, <season>, and <episodedetails>).
type EmbyNFOCodec struct{}

// Name returns the codec identifier "emby_nfo".
func (EmbyNFOCodec) Name() string { return "emby_nfo" }

type nfoDocument struct {
	XMLName       xml.Name
	Title         string        `xml:"title,omitempty"`
	SortTitle     string        `xml:"sorttitle,omitempty"`
	OriginalTitle string        `xml:"originaltitle,omitempty"`
	Plot          string        `xml:"plot,omitempty"`
	Outline       string        `xml:"outline,omitempty"`
	Tagline       string        `xml:"tagline,omitempty"`
	Year          string        `xml:"year,omitempty"`
	Premiered     string        `xml:"premiered,omitempty"`
	Aired         string        `xml:"aired,omitempty"`
	ReleaseDate   string        `xml:"releasedate,omitempty"`
	MPAA          string        `xml:"mpaa,omitempty"`
	Rating        string        `xml:"rating,omitempty"`
	Ratings       *nfoRatings   `xml:"ratings,omitempty"`
	Season        string        `xml:"season,omitempty"`
	Episode       string        `xml:"episode,omitempty"`
	SeasonNumber  string        `xml:"seasonnumber,omitempty"`
	Genres        []string      `xml:"genre,omitempty"`
	Tags          []string      `xml:"tag,omitempty"`
	Studios       []string      `xml:"studio,omitempty"`
	UniqueIDs     []nfoUniqueID `xml:"uniqueid,omitempty"`
	TMDBID        string        `xml:"tmdbid,omitempty"`
	IMDBID        string        `xml:"imdbid,omitempty"`
	TVDBID        string        `xml:"tvdbid,omitempty"`
	Directors     []string      `xml:"director,omitempty"`
	Writers       []string      `xml:"writer,omitempty"`
	Credits       []string      `xml:"credits,omitempty"`
	Actors        []nfoActor    `xml:"actor,omitempty"`
	Thumbs        []nfoThumb    `xml:"thumb,omitempty"`
	Fanart        *nfoFanart    `xml:"fanart,omitempty"`
}

type nfoUniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type nfoRatings struct {
	Items []nfoRatingItem `xml:"rating"`
}

type nfoRatingItem struct {
	Name    string `xml:"name,attr"`
	Max     int    `xml:"max,attr,omitempty"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:"value"`
}

type nfoActor struct {
	Name  string `xml:"name"`
	Role  string `xml:"role,omitempty"`
	Order string `xml:"order,omitempty"`
}

type nfoThumb struct {
	Aspect string `xml:"aspect,attr,omitempty"`
	Value  string `xml:",chardata"`
}

type nfoFanart struct {
	Thumbs []nfoThumb `xml:"thumb"`
}

// Decode parses an Emby/Kodi XML NFO stream into CanonicalMetadata.
func (EmbyNFOCodec) Decode(r io.Reader) (CanonicalMetadata, error) {
	raw, err := readBounded(r, maxMetadataBytes)
	if err != nil {
		return CanonicalMetadata{}, err
	}

	dec := xml.NewDecoder(bytes.NewReader(raw))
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

	kind, ok := nfoRootToKind(root.Name.Local)
	if !ok {
		return CanonicalMetadata{}, fmt.Errorf("%w: unsupported NFO root <%s>", ErrInvalidFormat, root.Name.Local)
	}

	var nfo nfoDocument
	if err := dec.DecodeElement(&nfo, &root); err != nil {
		return CanonicalMetadata{}, fmt.Errorf("%w: %v", ErrInvalidFormat, err)
	}

	doc := CanonicalMetadata{
		Format:         FormatTag,
		Version:        FormatVersion,
		Kind:           kind,
		Title:          strings.TrimSpace(nfo.Title),
		SortTitle:      strings.TrimSpace(nfo.SortTitle),
		OriginalTitle:  strings.TrimSpace(nfo.OriginalTitle),
		Overview:       firstNonEmpty(nfo.Plot, nfo.Outline),
		Tagline:        strings.TrimSpace(nfo.Tagline),
		PremiereDate:   firstNonEmpty(nfo.Premiered, nfo.Aired, nfo.ReleaseDate),
		ParentalRating: strings.TrimSpace(nfo.MPAA),
	}

	if y, ok := parseOptionalInt(nfo.Year); ok && y > 0 {
		doc.ReleaseYear = y
	} else if y, ok := inferYearFromDate(doc.PremiereDate); ok {
		doc.ReleaseYear = y
	}

	if rating, ok := parseOptionalFloat(nfo.Rating); ok {
		doc.CommunityRating = rating
	}
	if nfo.Ratings != nil && len(nfo.Ratings.Items) > 0 {
		ratings := make(map[string]float64, len(nfo.Ratings.Items))
		var defaultRating float64
		var firstRating float64
		haveDefault := false
		haveFirst := false
		for _, item := range nfo.Ratings.Items {
			val, ok := parseOptionalFloat(item.Value)
			if !ok {
				continue
			}
			name := strings.ToLower(strings.TrimSpace(item.Name))
			if name != "" {
				ratings[name] = val
			}
			if !haveFirst {
				firstRating = val
				haveFirst = true
			}
			if item.Default && !haveDefault {
				defaultRating = val
				haveDefault = true
			}
		}
		if len(ratings) > 0 {
			doc.Ratings = ratings
		}
		if doc.CommunityRating == 0 {
			if haveDefault {
				doc.CommunityRating = defaultRating
			} else if haveFirst {
				doc.CommunityRating = firstRating
			}
		}
	}

	switch kind {
	case KindEpisode:
		seasonNum, hasSeason := parseOptionalInt(nfo.Season)
		episodeNum, hasEpisode := parseOptionalInt(nfo.Episode)
		if hasSeason || hasEpisode {
			doc.Orderings = append(doc.Orderings, Ordering{
				Scheme:   OrderingAired,
				GroupNum: seasonNum,
				ItemNum:  episodeNum,
			})
		}
	case KindSeason:
		if sn, ok := parseOptionalInt(firstNonEmpty(nfo.SeasonNumber, nfo.Season)); ok {
			doc.Orderings = append(doc.Orderings, Ordering{
				Scheme:   OrderingAired,
				GroupNum: sn,
			})
		}
	}

	for _, g := range nfo.Genres {
		doc.Genres = appendUnique(doc.Genres, g)
	}
	for _, t := range nfo.Tags {
		doc.Tags = appendUnique(doc.Tags, t)
	}
	for _, s := range nfo.Studios {
		doc.Studios = appendUnique(doc.Studios, s)
	}

	extIDs := make(map[string]string)
	for _, uid := range nfo.UniqueIDs {
		k := strings.ToLower(strings.TrimSpace(uid.Type))
		v := strings.TrimSpace(uid.Value)
		if k != "" && v != "" {
			extIDs[k] = v
		}
	}
	setIfAbsent(extIDs, "tmdb", nfo.TMDBID)
	setIfAbsent(extIDs, "imdb", nfo.IMDBID)
	setIfAbsent(extIDs, "tvdb", nfo.TVDBID)
	if len(extIDs) > 0 {
		doc.ExternalIDs = extIDs
	}

	seenDirectors := make(map[string]struct{})
	for _, d := range nfo.Directors {
		name := strings.TrimSpace(d)
		if name == "" {
			continue
		}
		if _, dup := seenDirectors[name]; dup {
			continue
		}
		seenDirectors[name] = struct{}{}
		doc.Entities = append(doc.Entities, EntityRef{
			Kind: EntityPerson,
			Name: name,
			Role: "director",
		})
	}

	seenWriters := make(map[string]struct{})
	for _, w := range append(nfo.Writers, nfo.Credits...) {
		name := strings.TrimSpace(w)
		if name == "" {
			continue
		}
		if _, dup := seenWriters[name]; dup {
			continue
		}
		seenWriters[name] = struct{}{}
		doc.Entities = append(doc.Entities, EntityRef{
			Kind: EntityPerson,
			Name: name,
			Role: "writer",
		})
	}

	for idx, a := range nfo.Actors {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		order, hasOrder := parseOptionalInt(a.Order)
		if !hasOrder {
			order = idx
		}
		doc.Entities = append(doc.Entities, EntityRef{
			Kind:      EntityPerson,
			Name:      name,
			Role:      "actor",
			Character: strings.TrimSpace(a.Role),
			SortOrder: order,
		})
	}

	artwork := make(map[string]string)
	for _, th := range nfo.Thumbs {
		val := strings.TrimSpace(th.Value)
		if val == "" {
			continue
		}
		aspect := strings.ToLower(strings.TrimSpace(th.Aspect))
		if aspect == "" {
			if kind == KindEpisode {
				aspect = "thumb"
			} else {
				aspect = "poster"
			}
		}
		if _, exists := artwork[aspect]; !exists {
			artwork[aspect] = val
		}
	}
	if nfo.Fanart != nil {
		for _, th := range nfo.Fanart.Thumbs {
			val := strings.TrimSpace(th.Value)
			if val != "" {
				if _, exists := artwork["backdrop"]; !exists {
					artwork["backdrop"] = val
				}
				break
			}
		}
	}
	if len(artwork) > 0 {
		doc.Artwork = artwork
	}

	return doc, nil
}

// Encode serializes CanonicalMetadata into an Emby/Kodi XML NFO document.
func (EmbyNFOCodec) Encode(w io.Writer, doc CanonicalMetadata) error {
	if w == nil {
		return errors.New("metacodec: nil writer")
	}

	rootName, ok := kindToNFORoot(doc.Kind)
	if !ok {
		return fmt.Errorf("%w: NFO does not support kind %q", ErrInvalidFormat, doc.Kind)
	}

	nfo := nfoDocument{
		XMLName:       xml.Name{Local: rootName},
		Title:         doc.Title,
		SortTitle:     doc.SortTitle,
		OriginalTitle: doc.OriginalTitle,
		Plot:          doc.Overview,
		Tagline:       doc.Tagline,
		Premiered:     doc.PremiereDate,
		MPAA:          doc.ParentalRating,
		Genres:        doc.Genres,
		Tags:          doc.Tags,
		Studios:       doc.Studios,
	}

	if doc.ReleaseYear > 0 {
		nfo.Year = strconv.Itoa(doc.ReleaseYear)
	}
	if doc.CommunityRating != 0 {
		nfo.Rating = strconv.FormatFloat(doc.CommunityRating, 'f', -1, 64)
	}
	if len(doc.Ratings) > 0 {
		keys := sortedKeys(doc.Ratings)
		items := make([]nfoRatingItem, 0, len(keys))
		for _, k := range keys {
			items = append(items, nfoRatingItem{
				Name:  k,
				Max:   10,
				Value: strconv.FormatFloat(doc.Ratings[k], 'f', -1, 64),
			})
		}
		nfo.Ratings = &nfoRatings{Items: items}
	}

	if ord, found := selectPrimaryOrdering(doc.Orderings); found {
		switch rootName {
		case "episodedetails":
			nfo.Season = strconv.Itoa(ord.GroupNum)
			nfo.Episode = strconv.Itoa(ord.ItemNum)
		case "season":
			nfo.SeasonNumber = strconv.Itoa(ord.GroupNum)
		}
	}

	if len(doc.ExternalIDs) > 0 {
		keys := sortedKeys(doc.ExternalIDs)
		for _, k := range keys {
			v := strings.TrimSpace(doc.ExternalIDs[k])
			if v == "" {
				continue
			}
			nfo.UniqueIDs = append(nfo.UniqueIDs, nfoUniqueID{
				Type:  k,
				Value: v,
			})
			switch k {
			case "tmdb":
				nfo.TMDBID = v
			case "imdb":
				nfo.IMDBID = v
			case "tvdb":
				nfo.TVDBID = v
			}
		}
	}

	for _, e := range doc.Entities {
		if e.Kind != EntityPerson || strings.TrimSpace(e.Name) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(e.Role)) {
		case "director":
			nfo.Directors = append(nfo.Directors, e.Name)
		case "writer":
			nfo.Writers = append(nfo.Writers, e.Name)
		default:
			nfo.Actors = append(nfo.Actors, nfoActor{
				Name:  e.Name,
				Role:  e.Character,
				Order: strconv.Itoa(e.SortOrder),
			})
		}
	}

	if len(doc.Artwork) > 0 {
		keys := sortedKeys(doc.Artwork)
		for _, k := range keys {
			v := strings.TrimSpace(doc.Artwork[k])
			if v == "" {
				continue
			}
			if k == "backdrop" {
				nfo.Fanart = &nfoFanart{Thumbs: []nfoThumb{{Value: v}}}
				continue
			}
			nfo.Thumbs = append(nfo.Thumbs, nfoThumb{
				Aspect: k,
				Value:  v,
			})
		}
	}

	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(nfo); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

func nfoRootToKind(local string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(local)) {
	case "movie":
		return KindMovie, true
	case "tvshow":
		return KindSeries, true
	case "season":
		return KindSeason, true
	case "episodedetails":
		return KindEpisode, true
	default:
		return "", false
	}
}

func kindToNFORoot(kind string) (string, bool) {
	switch kind {
	case "", KindMovie:
		return "movie", true
	case KindSeries:
		return "tvshow", true
	case KindSeason:
		return "season", true
	case KindEpisode:
		return "episodedetails", true
	default:
		return "", false
	}
}

func selectPrimaryOrdering(orderings []Ordering) (Ordering, bool) {
	if len(orderings) == 0 {
		return Ordering{}, false
	}
	for _, o := range orderings {
		if o.Scheme == OrderingAired {
			return o, true
		}
	}
	return orderings[0], true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parseOptionalInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func parseOptionalFloat(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func inferYearFromDate(date string) (int, bool) {
	date = strings.TrimSpace(date)
	if len(date) < 4 {
		return 0, false
	}
	y, err := strconv.Atoi(date[:4])
	if err != nil || y < 1000 || y > 9999 {
		return 0, false
	}
	return y, true
}

func setIfAbsent(m map[string]string, key, rawVal string) {
	val := strings.TrimSpace(rawVal)
	if val == "" {
		return
	}
	if _, exists := m[key]; !exists {
		m[key] = val
	}
}
