package metacodec

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestRegistryDefaultAndCustom(t *testing.T) {
	reg := DefaultRegistry()

	wantNames := []string{"emby_nfo", "goby", "plex"}
	if got := reg.Names(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("DefaultRegistry().Names() = %v, want %v", got, wantNames)
	}

	for _, name := range []string{"goby", "GOBY", "emby_nfo", "Plex"} {
		c, ok := reg.Get(name)
		if !ok || c == nil {
			t.Fatalf("expected codec %q to be registered", name)
		}
	}

	if _, ok := reg.Get("nonexistent"); ok {
		t.Fatal("expected unknown codec lookup to return false")
	}
	if err := reg.Register(nil); err == nil {
		t.Fatal("expected error registering nil codec")
	}
}

func TestGobyCodecRoundTrip(t *testing.T) {
	codec := GobyCodec{}
	input := CanonicalMetadata{
		Format:          FormatTag,
		Version:         FormatVersion,
		Kind:            KindMovie,
		CanonicalKey:    "tmdb:movie:550",
		Title:           "Fight Club",
		SortTitle:       "Fight Club",
		OriginalTitle:   "Fight Club",
		Overview:        "An insomniac office worker forms an underground club.",
		Tagline:         "Mischief. Mayhem. Soap.",
		ReleaseYear:     1999,
		PremiereDate:    "1999-10-15",
		ParentalRating:  "R",
		CommunityRating: 8.4,
		Orderings: []Ordering{
			{Scheme: OrderingAired, GroupNum: 1, ItemNum: 1},
		},
		Genres:  []string{"Drama", "Thriller"},
		Tags:    []string{"cult", "psychological"},
		Studios: []string{"20th Century Fox", "Regency Enterprises"},
		ExternalIDs: map[string]string{
			"imdb": "tt0137523",
			"tmdb": "550",
		},
		Ratings: map[string]float64{
			"imdb": 8.8,
			"tmdb": 8.4,
		},
		Entities: []EntityRef{
			{Kind: EntityPerson, Name: "David Fincher", Role: "director"},
			{Kind: EntityPerson, Name: "Brad Pitt", Role: "actor", Character: "Tyler Durden", SortOrder: 1},
		},
		Artwork: map[string]string{
			"poster":   "sha256:poster1",
			"backdrop": "sha256:backdrop1",
		},
		Extra: map[string]any{
			"collection": "Fincher Classics",
			"runtime_m":  float64(139),
		},
	}

	var buf bytes.Buffer
	if err := codec.Encode(&buf, input); err != nil {
		t.Fatalf("Encode failed: %v", err)
	}

	decoded, err := codec.Decode(&buf)
	if err != nil {
		t.Fatalf("Decode failed: %v", err)
	}

	if !reflect.DeepEqual(decoded, input) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", decoded, input)
	}
}

func TestGobyCodecRejectsInvalidAndOversizedInputs(t *testing.T) {
	codec := GobyCodec{}

	cases := []struct {
		name    string
		payload string
		wantErr error
	}{
		{
			name:    "empty",
			payload: "   \n\t ",
			wantErr: ErrEmptyPayload,
		},
		{
			name:    "malformed json",
			payload: `{"format":"goby.meta.v1"`,
			wantErr: ErrInvalidFormat,
		},
		{
			name:    "unknown field",
			payload: `{"format":"goby.meta.v1","version":1,"kind":"movie","bogus":true}`,
			wantErr: ErrInvalidFormat,
		},
		{
			name:    "trailing data",
			payload: `{"format":"goby.meta.v1","version":1,"kind":"movie"}{"extra":1}`,
			wantErr: ErrInvalidFormat,
		},
		{
			name:    "wrong format tag",
			payload: `{"format":"other.v1","version":1,"kind":"movie"}`,
			wantErr: ErrInvalidFormat,
		},
		{
			name:    "unsupported version",
			payload: `{"format":"goby.meta.v1","version":99,"kind":"movie"}`,
			wantErr: ErrUnsupportedVersion,
		},
		{
			name:    "invalid kind",
			payload: `{"format":"goby.meta.v1","version":1,"kind":"podcast"}`,
			wantErr: ErrInvalidFormat,
		},
		{
			name:    "invalid ordering scheme",
			payload: `{"format":"goby.meta.v1","version":1,"kind":"episode","orderings":[{"scheme":"chronological"}]}`,
			wantErr: ErrInvalidFormat,
		},
		{
			name:    "invalid entity kind",
			payload: `{"format":"goby.meta.v1","version":1,"kind":"movie","entities":[{"kind":"alien","name":"ET"}]}`,
			wantErr: ErrInvalidFormat,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := codec.Decode(strings.NewReader(tc.payload))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Decode(%s) error = %v, want %v", tc.name, err, tc.wantErr)
			}
		})
	}

	t.Run("oversized payload", func(t *testing.T) {
		big := `{"format":"goby.meta.v1","version":1,"kind":"movie","overview":"` +
			strings.Repeat("a", maxMetadataBytes+10) + `"}`
		_, err := codec.Decode(strings.NewReader(big))
		if !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("oversized Decode error = %v, want %v", err, ErrPayloadTooLarge)
		}
	})
}

func TestEmbyNFOCodecMovieRoundTrip(t *testing.T) {
	codec := EmbyNFOCodec{}
	movie := CanonicalMetadata{
		Format:          FormatTag,
		Version:         FormatVersion,
		Kind:            KindMovie,
		Title:           "Blade Runner 2049",
		SortTitle:       "Blade Runner 2049",
		OriginalTitle:   "Blade Runner 2049",
		Overview:        "A young blade runner discovers a long-buried secret.",
		Tagline:         "The key to the future is finally unearthed.",
		ReleaseYear:     2017,
		PremiereDate:    "2017-10-04",
		ParentalRating:  "R",
		CommunityRating: 8.0,
		Genres:          []string{"Science Fiction", "Drama"},
		Tags:            []string{"cyberpunk", "noir"},
		Studios:         []string{"Alcon Entertainment", "Columbia Pictures"},
		ExternalIDs: map[string]string{
			"imdb": "tt1856101",
			"tmdb": "335984",
		},
		Ratings: map[string]float64{
			"imdb": 8.0,
			"tmdb": 7.6,
		},
		Entities: []EntityRef{
			{Kind: EntityPerson, Name: "Denis Villeneuve", Role: "director"},
			{Kind: EntityPerson, Name: "Hampton Fancher", Role: "writer"},
			{Kind: EntityPerson, Name: "Ryan Gosling", Role: "actor", Character: "K", SortOrder: 0},
			{Kind: EntityPerson, Name: "Harrison Ford", Role: "actor", Character: "Rick Deckard", SortOrder: 1},
		},
		Artwork: map[string]string{
			"backdrop": "https://example.com/fanart.jpg",
			"poster":   "https://example.com/poster.jpg",
		},
	}

	var buf bytes.Buffer
	if err := codec.Encode(&buf, movie); err != nil {
		t.Fatalf("Encode movie NFO failed: %v", err)
	}

	xmlStr := buf.String()
	if !strings.Contains(xmlStr, "<movie>") || !strings.Contains(xmlStr, "<tmdbid>335984</tmdbid>") {
		t.Fatalf("unexpected encoded NFO XML:\n%s", xmlStr)
	}

	decoded, err := codec.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Decode movie NFO failed: %v", err)
	}
	if !reflect.DeepEqual(decoded, movie) {
		t.Fatalf("movie NFO round-trip mismatch:\ngot:  %#v\nwant: %#v", decoded, movie)
	}
}

func TestEmbyNFOCodecTVShowSeasonEpisode(t *testing.T) {
	codec := EmbyNFOCodec{}

	t.Run("tvshow with BOM and legacy tags", func(t *testing.T) {
		raw := "\xef\xbb\xbf" + `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>Andor</title>
  <sorttitle>Andor</sorttitle>
  <originaltitle>Andor</originaltitle>
  <plot>In an era filled with danger, deception and intrigue, Cassian Andor embarks on a path destined to turn him into a rebel hero.</plot>
  <premiered>2022-09-21</premiered>
  <mpaa>TV-14</mpaa>
  <ratings>
    <rating name="imdb" max="10" default="true"><value>8.4</value></rating>
    <rating name="tmdb" max="10"><value>8.2</value></rating>
  </ratings>
  <genre>Sci-Fi</genre>
  <genre>Drama</genre>
  <genre>Sci-Fi</genre>
  <tag>rebellion</tag>
  <studio>Lucasfilm</studio>
  <uniqueid type="tmdb" default="true">83867</uniqueid>
  <tvdbid>393199</tvdbid>
  <imdbid>tt9253284</imdbid>
  <actor>
    <name>Diego Luna</name>
    <role>Cassian Andor</role>
  </actor>
</tvshow>`

		doc, err := codec.Decode(strings.NewReader(raw))
		if err != nil {
			t.Fatalf("Decode tvshow NFO failed: %v", err)
		}
		if doc.Kind != KindSeries {
			t.Fatalf("Kind = %q, want %q", doc.Kind, KindSeries)
		}
		if doc.ReleaseYear != 2022 {
			t.Fatalf("ReleaseYear = %d, want 2022 (inferred from premiered)", doc.ReleaseYear)
		}
		if doc.CommunityRating != 8.4 {
			t.Fatalf("CommunityRating = %v, want 8.4", doc.CommunityRating)
		}
		if !reflect.DeepEqual(doc.Genres, []string{"Sci-Fi", "Drama"}) {
			t.Fatalf("Genres = %v, want deduplicated [Sci-Fi Drama]", doc.Genres)
		}
		wantIDs := map[string]string{"tmdb": "83867", "tvdb": "393199", "imdb": "tt9253284"}
		if !reflect.DeepEqual(doc.ExternalIDs, wantIDs) {
			t.Fatalf("ExternalIDs = %v, want %v", doc.ExternalIDs, wantIDs)
		}

		var out bytes.Buffer
		if err := codec.Encode(&out, doc); err != nil {
			t.Fatalf("Encode tvshow failed: %v", err)
		}
		redecoded, err := codec.Decode(&out)
		if err != nil {
			t.Fatalf("re-Decode tvshow failed: %v", err)
		}
		if !reflect.DeepEqual(redecoded, doc) {
			t.Fatalf("tvshow round-trip mismatch:\ngot:  %#v\nwant: %#v", redecoded, doc)
		}
	})

	t.Run("episode round-trip including specials season 0", func(t *testing.T) {
		epNFO := `<?xml version="1.0" encoding="utf-8"?>
<episodedetails>
  <title>One Way Out</title>
  <plot>Cassian and Kino Loy lead an escape from Narkina 5.</plot>
  <aired>2022-11-09</aired>
  <season>0</season>
  <episode>10</episode>
  <rating>9.5</rating>
  <director>Toby Haynes</director>
  <credits>Beau Willimon</credits>
  <actor>
    <name>Andy Serkis</name>
    <role>Kino Loy</role>
    <order>2</order>
  </actor>
  <uniqueid type="tvdb">9301234</uniqueid>
</episodedetails>`

		doc, err := codec.Decode(strings.NewReader(epNFO))
		if err != nil {
			t.Fatalf("Decode episode NFO failed: %v", err)
		}
		if doc.Kind != KindEpisode {
			t.Fatalf("Kind = %q, want %q", doc.Kind, KindEpisode)
		}
		wantOrd := []Ordering{{Scheme: OrderingAired, GroupNum: 0, ItemNum: 10}}
		if !reflect.DeepEqual(doc.Orderings, wantOrd) {
			t.Fatalf("Orderings = %#v, want %#v", doc.Orderings, wantOrd)
		}
		if doc.PremiereDate != "2022-11-09" || doc.ReleaseYear != 2022 {
			t.Fatalf("PremiereDate=%q ReleaseYear=%d, want 2022-11-09 / 2022", doc.PremiereDate, doc.ReleaseYear)
		}

		var out bytes.Buffer
		if err := codec.Encode(&out, doc); err != nil {
			t.Fatalf("Encode episode failed: %v", err)
		}
		redecoded, err := codec.Decode(&out)
		if err != nil {
			t.Fatalf("re-Decode episode failed: %v", err)
		}
		if !reflect.DeepEqual(redecoded, doc) {
			t.Fatalf("episode round-trip mismatch:\ngot:  %#v\nwant: %#v", redecoded, doc)
		}
	})

	t.Run("season round-trip", func(t *testing.T) {
		seasonDoc := CanonicalMetadata{
			Format:      FormatTag,
			Version:     FormatVersion,
			Kind:        KindSeason,
			Title:       "Season 2",
			Overview:    "The rebellion intensifies.",
			ReleaseYear: 2025,
			Orderings:   []Ordering{{Scheme: OrderingAired, GroupNum: 2}},
		}
		var out bytes.Buffer
		if err := codec.Encode(&out, seasonDoc); err != nil {
			t.Fatalf("Encode season failed: %v", err)
		}
		redecoded, err := codec.Decode(&out)
		if err != nil {
			t.Fatalf("Decode season failed: %v", err)
		}
		if !reflect.DeepEqual(redecoded, seasonDoc) {
			t.Fatalf("season round-trip mismatch:\ngot:  %#v\nwant: %#v", redecoded, seasonDoc)
		}
	})

	t.Run("malformed and unsupported NFO", func(t *testing.T) {
		if _, err := codec.Decode(strings.NewReader(`<musicvideo><title>X</title></musicvideo>`)); !errors.Is(err, ErrInvalidFormat) {
			t.Fatalf("expected ErrInvalidFormat for unsupported root, got %v", err)
		}
		if _, err := codec.Decode(strings.NewReader(`<movie><title>unclosed`)); !errors.Is(err, ErrInvalidFormat) {
			t.Fatalf("expected ErrInvalidFormat for malformed XML, got %v", err)
		}
		var buf bytes.Buffer
		if err := codec.Encode(&buf, CanonicalMetadata{Kind: KindAlbum}); !errors.Is(err, ErrInvalidFormat) {
			t.Fatalf("expected ErrInvalidFormat encoding album as NFO, got %v", err)
		}
		oversized := "<movie><plot>" + strings.Repeat("x", maxMetadataBytes+10) + "</plot></movie>"
		if _, err := codec.Decode(strings.NewReader(oversized)); !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("expected ErrPayloadTooLarge, got %v", err)
		}
	})
}

func TestPlexCodecJSONAndXML(t *testing.T) {
	codec := PlexCodec{}

	t.Run("JSON round-trip for movie", func(t *testing.T) {
		doc := CanonicalMetadata{
			Format:          FormatTag,
			Version:         FormatVersion,
			Kind:            KindMovie,
			CanonicalKey:    "plex://movie/5d776825880197001ec9038e",
			Title:           "Dune",
			SortTitle:       "Dune",
			OriginalTitle:   "Dune: Part One",
			Overview:        "Paul Atreides travels to the most dangerous planet in the universe.",
			Tagline:         "It begins.",
			ReleaseYear:     2021,
			PremiereDate:    "2021-10-22",
			ParentalRating:  "PG-13",
			CommunityRating: 8.0,
			Genres:          []string{"Adventure", "Sci-Fi"},
			Tags:            []string{"4K", "HDR"},
			Studios:         []string{"Legendary Pictures"},
			ExternalIDs: map[string]string{
				"imdb": "tt1160419",
				"tmdb": "438631",
			},
			Ratings: map[string]float64{
				"audience": 8.9,
				"critic":   8.3,
			},
			Entities: []EntityRef{
				{Kind: EntityPerson, Name: "Denis Villeneuve", Role: "director"},
				{Kind: EntityPerson, Name: "Jon Spaihts", Role: "writer"},
				{Kind: EntityPerson, Name: "Timothée Chalamet", Role: "actor", Character: "Paul Atreides", SortOrder: 0},
				{Kind: EntityPerson, Name: "Rebecca Ferguson", Role: "actor", Character: "Lady Jessica", SortOrder: 1},
			},
			Artwork: map[string]string{
				"backdrop": "/library/metadata/42/art/1",
				"logo":     "/library/metadata/42/clearLogo/1",
				"poster":   "/library/metadata/42/thumb/1",
			},
		}

		var buf bytes.Buffer
		if err := codec.Encode(&buf, doc); err != nil {
			t.Fatalf("Plex Encode failed: %v", err)
		}
		decoded, err := codec.Decode(&buf)
		if err != nil {
			t.Fatalf("Plex JSON Decode failed: %v", err)
		}
		if !reflect.DeepEqual(decoded, doc) {
			t.Fatalf("Plex JSON round-trip mismatch:\ngot:  %#v\nwant: %#v", decoded, doc)
		}
	})

	t.Run("XML import for episode Video", func(t *testing.T) {
		plexXML := `<?xml version="1.0" encoding="UTF-8"?>
<MediaContainer size="1">
  <Video ratingKey="7001" guid="com.plexapp.agents.thetvdb://81189/5/14?lang=en"
         type="episode" title="Ozymandias" titleSort="Ozymandias"
         summary="Everyone copes with radically changed circumstances."
         year="2013" originallyAvailableAt="2013-09-15"
         contentRating="TV-MA" rating="9.9" studio="AMC"
         parentIndex="5" index="14"
         thumb="/library/metadata/7001/thumb/1" art="/library/metadata/7001/art/1">
    <Genre tag="Crime"/>
    <Genre tag="Drama"/>
    <Label tag="favorite"/>
    <Director tag="Rian Johnson"/>
    <Writer tag="Moira Walley-Beckett"/>
    <Role tag="Bryan Cranston" role="Walter White"/>
    <Guid id="imdb://tt2301451"/>
    <Guid id="tmdb://62161"/>
  </Video>
</MediaContainer>`

		doc, err := codec.Decode(strings.NewReader(plexXML))
		if err != nil {
			t.Fatalf("Plex XML Video Decode failed: %v", err)
		}
		if doc.Kind != KindEpisode {
			t.Fatalf("Kind = %q, want %q", doc.Kind, KindEpisode)
		}
		wantOrd := []Ordering{{Scheme: OrderingAired, GroupNum: 5, ItemNum: 14}}
		if !reflect.DeepEqual(doc.Orderings, wantOrd) {
			t.Fatalf("Orderings = %#v, want %#v", doc.Orderings, wantOrd)
		}
		wantIDs := map[string]string{"imdb": "tt2301451", "tmdb": "62161", "tvdb": "81189"}
		if !reflect.DeepEqual(doc.ExternalIDs, wantIDs) {
			t.Fatalf("ExternalIDs = %v, want %v", doc.ExternalIDs, wantIDs)
		}
		if doc.Artwork["thumb"] != "/library/metadata/7001/thumb/1" || doc.Artwork["backdrop"] != "/library/metadata/7001/art/1" {
			t.Fatalf("unexpected episode Artwork: %v", doc.Artwork)
		}

		// Encode to Plex JSON and re-decode.
		var buf bytes.Buffer
		if err := codec.Encode(&buf, doc); err != nil {
			t.Fatalf("Plex Encode episode failed: %v", err)
		}
		redecoded, err := codec.Decode(&buf)
		if err != nil {
			t.Fatalf("Plex re-Decode episode failed: %v", err)
		}
		if !reflect.DeepEqual(redecoded, doc) {
			t.Fatalf("Plex episode round-trip mismatch:\ngot:  %#v\nwant: %#v", redecoded, doc)
		}
	})

	t.Run("XML import for show Directory", func(t *testing.T) {
		plexXML := `<MediaContainer size="1">
  <Directory ratingKey="100" guid="plex://show/abc123" type="show"
             title="Severance" originallyAvailableAt="2022-02-18"
             contentRating="TV-MA" audienceRating="8.7" studio="Apple TV+">
    <Genre tag="Thriller"/>
    <Guid id="tmdb://95396"/>
  </Directory>
</MediaContainer>`

		doc, err := codec.Decode(strings.NewReader(plexXML))
		if err != nil {
			t.Fatalf("Plex XML Directory Decode failed: %v", err)
		}
		if doc.Kind != KindSeries {
			t.Fatalf("Kind = %q, want %q", doc.Kind, KindSeries)
		}
		if doc.CanonicalKey != "plex://show/abc123" {
			t.Fatalf("CanonicalKey = %q, want plex://show/abc123", doc.CanonicalKey)
		}
		if doc.ReleaseYear != 2022 {
			t.Fatalf("ReleaseYear = %d, want 2022", doc.ReleaseYear)
		}
		if doc.CommunityRating != 8.7 || doc.Ratings["audience"] != 8.7 {
			t.Fatalf("unexpected ratings: community=%v ratings=%v", doc.CommunityRating, doc.Ratings)
		}
	})

	t.Run("rejects malformed and oversized Plex payloads", func(t *testing.T) {
		badInputs := []string{
			`{}`,
			`{"MediaContainer":{"size":0,"Metadata":[]}}`,
			`{"MediaContainer":{"size":1,"Metadata":[{"title":"A"}]}}{"trailing":1}`,
			`<WrongRoot/>`,
			`<MediaContainer size="0"></MediaContainer>`,
			`<MediaContainer><Video title="unclosed`,
			`not json or xml`,
		}
		for _, in := range badInputs {
			if _, err := codec.Decode(strings.NewReader(in)); !errors.Is(err, ErrInvalidFormat) {
				t.Fatalf("Decode(%q) error = %v, want %v", in, err, ErrInvalidFormat)
			}
		}

		oversized := `{"MediaContainer":{"size":1,"Metadata":[{"summary":"` +
			strings.Repeat("z", maxMetadataBytes+10) + `"}]}}`
		if _, err := codec.Decode(strings.NewReader(oversized)); !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("oversized Plex Decode error = %v, want %v", err, ErrPayloadTooLarge)
		}
	})
}

func TestApplyWithLocks(t *testing.T) {
	base := CanonicalMetadata{
		Format:          FormatTag,
		Version:         FormatVersion,
		Kind:            KindMovie,
		CanonicalKey:    "tmdb:movie:550",
		Title:           "Custom Admin Title",
		SortTitle:       "Custom Sort",
		OriginalTitle:   "Fight Club",
		Overview:        "Locked admin overview.",
		Tagline:         "Base tagline",
		ReleaseYear:     1999,
		PremiereDate:    "1999-10-15",
		ParentalRating:  "R",
		CommunityRating: 8.8,
		Orderings:       []Ordering{{Scheme: OrderingAired, GroupNum: 1, ItemNum: 1}},
		Genres:          []string{"Drama"},
		Tags:            []string{"admin-tag"},
		Studios:         []string{"Fox"},
		ExternalIDs:     map[string]string{"imdb": "tt0137523", "bangumi": "keep-me"},
		Ratings:         map[string]float64{"imdb": 8.8},
		Entities:        []EntityRef{{Kind: EntityPerson, Name: "David Fincher", Role: "director"}},
		Artwork:         map[string]string{"poster": "sha256:locked-poster"},
		Extra:           map[string]any{"custom": "keep", "nested": map[string]any{"k": "v"}},
	}

	incoming := CanonicalMetadata{
		Kind:            KindSeries,
		CanonicalKey:    "tmdb:series:999",
		Title:           "Scraped Title",
		SortTitle:       "Scraped Sort",
		OriginalTitle:   "Scraped Original",
		Overview:        "Scraped overview.",
		Tagline:         "Scraped tagline",
		ReleaseYear:     2000,
		PremiereDate:    "2000-01-01",
		ParentalRating:  "PG-13",
		CommunityRating: 7.5,
		Orderings:       []Ordering{{Scheme: OrderingDVD, GroupNum: 2, ItemNum: 3}},
		Genres:          []string{"Action", "Thriller"},
		Tags:            []string{"scraped-tag"},
		Studios:         []string{"New Studio"},
		ExternalIDs:     map[string]string{"tmdb": "550", "imdb": "tt9999999"},
		Ratings:         map[string]float64{"tmdb": 7.5},
		Entities:        []EntityRef{{Kind: EntityPerson, Name: "Brad Pitt", Role: "actor"}},
		Artwork:         map[string]string{"poster": "sha256:new-poster", "backdrop": "sha256:new-backdrop"},
		Extra:           map[string]any{"custom": "overwrite", "added": true},
	}

	locked := []string{
		"TITLE",
		" overview ",
		"Genres",
		"premiere_date",
		"ParentalRating",
		"community_rating",
		"artwork",
		"orderings",
		"extra",
	}

	merged := ApplyWithLocks(base, incoming, locked)

	// Locked fields strictly preserved.
	if merged.Title != base.Title {
		t.Fatalf("locked Title changed: got %q, want %q", merged.Title, base.Title)
	}
	if merged.Overview != base.Overview {
		t.Fatalf("locked Overview changed: got %q, want %q", merged.Overview, base.Overview)
	}
	if !reflect.DeepEqual(merged.Genres, base.Genres) {
		t.Fatalf("locked Genres changed: got %v, want %v", merged.Genres, base.Genres)
	}
	if merged.PremiereDate != base.PremiereDate {
		t.Fatalf("locked PremiereDate changed: got %q, want %q", merged.PremiereDate, base.PremiereDate)
	}
	if merged.ParentalRating != base.ParentalRating {
		t.Fatalf("locked ParentalRating changed: got %q, want %q", merged.ParentalRating, base.ParentalRating)
	}
	if merged.CommunityRating != base.CommunityRating {
		t.Fatalf("locked CommunityRating changed: got %v, want %v", merged.CommunityRating, base.CommunityRating)
	}
	if !reflect.DeepEqual(merged.Artwork, base.Artwork) {
		t.Fatalf("locked Artwork changed: got %v, want %v", merged.Artwork, base.Artwork)
	}
	if !reflect.DeepEqual(merged.Orderings, base.Orderings) {
		t.Fatalf("locked Orderings changed: got %v, want %v", merged.Orderings, base.Orderings)
	}
	if !reflect.DeepEqual(merged.Extra, base.Extra) {
		t.Fatalf("locked Extra changed: got %v, want %v", merged.Extra, base.Extra)
	}

	// Unlocked fields updated from incoming.
	if merged.SortTitle != incoming.SortTitle {
		t.Fatalf("unlocked SortTitle = %q, want %q", merged.SortTitle, incoming.SortTitle)
	}
	if merged.Tagline != incoming.Tagline {
		t.Fatalf("unlocked Tagline = %q, want %q", merged.Tagline, incoming.Tagline)
	}
	if merged.ReleaseYear != incoming.ReleaseYear {
		t.Fatalf("unlocked ReleaseYear = %d, want %d", merged.ReleaseYear, incoming.ReleaseYear)
	}
	if !reflect.DeepEqual(merged.Tags, incoming.Tags) {
		t.Fatalf("unlocked Tags = %v, want %v", merged.Tags, incoming.Tags)
	}
	if !reflect.DeepEqual(merged.Studios, incoming.Studios) {
		t.Fatalf("unlocked Studios = %v, want %v", merged.Studios, incoming.Studios)
	}
	if !reflect.DeepEqual(merged.Entities, incoming.Entities) {
		t.Fatalf("unlocked Entities = %v, want %v", merged.Entities, incoming.Entities)
	}

	// Unlocked maps merge incoming keys onto base without losing unmentioned keys.
	wantIDs := map[string]string{"imdb": "tt9999999", "tmdb": "550", "bangumi": "keep-me"}
	if !reflect.DeepEqual(merged.ExternalIDs, wantIDs) {
		t.Fatalf("unlocked ExternalIDs = %v, want %v", merged.ExternalIDs, wantIDs)
	}
	wantRatings := map[string]float64{"imdb": 8.8, "tmdb": 7.5}
	if !reflect.DeepEqual(merged.Ratings, wantRatings) {
		t.Fatalf("unlocked Ratings = %v, want %v", merged.Ratings, wantRatings)
	}

	// Mutating merged must not alias base or incoming.
	merged.Genres[0] = "MUTATED"
	merged.ExternalIDs["imdb"] = "MUTATED"
	merged.Extra["nested"].(map[string]any)["k"] = "MUTATED"
	if base.Genres[0] != "Drama" {
		t.Fatal("mutating merged.Genres mutated base.Genres")
	}
	if base.ExternalIDs["imdb"] != "tt0137523" || incoming.ExternalIDs["imdb"] != "tt9999999" {
		t.Fatal("mutating merged.ExternalIDs mutated source maps")
	}
	if base.Extra["nested"].(map[string]any)["k"] != "v" {
		t.Fatal("mutating merged.Extra mutated base.Extra")
	}

	// Locking remaining fields protects them as well.
	allLocked := []string{
		"kind", "canonical_key", "title", "sort_title", "original_title",
		"overview", "tagline", "release_year", "premiere_date", "parental_rating",
		"community_rating", "orderings", "genres", "tags", "studios",
		"external_ids", "ratings", "entities", "artwork", "extra",
	}
	fullyProtected := ApplyWithLocks(base, incoming, allLocked)
	if !reflect.DeepEqual(fullyProtected, base) {
		t.Fatalf("all-locked merge altered base:\ngot:  %#v\nwant: %#v", fullyProtected, base)
	}
}
