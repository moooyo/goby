package metacodec

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestRegistryDefaultAndCustom(t *testing.T) {
	reg := DefaultRegistry()

	wantNames := []string{"emby_nfo"}
	if got := reg.Names(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("DefaultRegistry().Names() = %v, want %v", got, wantNames)
	}

	for _, name := range []string{"emby_nfo", "EMBY_NFO"} {
		c, ok := reg.Get(name)
		if !ok || c == nil {
			t.Fatalf("expected codec %q to be registered", name)
		}
	}

	for _, name := range []string{"plex", "nonexistent"} {
		if _, ok := reg.Get(name); ok {
			t.Fatalf("expected unknown codec lookup %q to return false", name)
		}
	}
	if err := reg.Register(nil); err == nil {
		t.Fatal("expected error registering nil codec")
	}
}

func TestEmbyNFOCodecMovieDecode(t *testing.T) {
	codec := EmbyNFOCodec{}
	movieNFO := `<?xml version="1.0" encoding="utf-8"?>
<movie>
  <title>Blade Runner 2049</title>
  <sorttitle>Blade Runner 2049</sorttitle>
  <originaltitle>Blade Runner 2049</originaltitle>
  <plot>A young blade runner discovers a long-buried secret.</plot>
  <tagline>The key to the future is finally unearthed.</tagline>
  <year>2017</year>
  <premiered>2017-10-04</premiered>
  <mpaa>R</mpaa>
  <rating>8</rating>
  <ratings>
    <rating name="imdb" max="10" default="true"><value>8.0</value></rating>
    <rating name="tmdb" max="10"><value>7.6</value></rating>
  </ratings>
  <genre>Science Fiction</genre>
  <genre>Drama</genre>
  <tag>cyberpunk</tag>
  <tag>noir</tag>
  <studio>Alcon Entertainment</studio>
  <studio>Columbia Pictures</studio>
  <uniqueid type="imdb">tt1856101</uniqueid>
  <uniqueid type="tmdb">335984</uniqueid>
  <tmdbid>335984</tmdbid>
  <imdbid>tt1856101</imdbid>
  <director>Denis Villeneuve</director>
  <writer>Hampton Fancher</writer>
  <actor>
    <name>Ryan Gosling</name>
    <role>K</role>
    <order>0</order>
  </actor>
  <actor>
    <name>Harrison Ford</name>
    <role>Rick Deckard</role>
    <order>1</order>
  </actor>
  <thumb aspect="poster">https://example.com/poster.jpg</thumb>
  <fanart>
    <thumb>https://example.com/fanart.jpg</thumb>
  </fanart>
</movie>`

	want := CanonicalMetadata{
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

	decoded, err := codec.Decode(strings.NewReader(movieNFO))
	if err != nil {
		t.Fatalf("Decode movie NFO failed: %v", err)
	}
	if !reflect.DeepEqual(decoded, want) {
		t.Fatalf("movie NFO decode mismatch:\ngot:  %#v\nwant: %#v", decoded, want)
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
	})

	t.Run("episode decode including specials season 0", func(t *testing.T) {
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
  <thumb>https://example.com/ep10.jpg</thumb>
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
		if doc.CommunityRating != 9.5 {
			t.Fatalf("CommunityRating = %v, want 9.5", doc.CommunityRating)
		}
		wantEntities := []EntityRef{
			{Kind: EntityPerson, Name: "Toby Haynes", Role: "director"},
			{Kind: EntityPerson, Name: "Beau Willimon", Role: "writer"},
			{Kind: EntityPerson, Name: "Andy Serkis", Role: "actor", Character: "Kino Loy", SortOrder: 2},
		}
		if !reflect.DeepEqual(doc.Entities, wantEntities) {
			t.Fatalf("Entities = %#v, want %#v", doc.Entities, wantEntities)
		}
		if doc.Artwork["thumb"] != "https://example.com/ep10.jpg" {
			t.Fatalf("Artwork = %v, want episode thumb", doc.Artwork)
		}
	})

	t.Run("season decode", func(t *testing.T) {
		seasonNFO := `<?xml version="1.0" encoding="utf-8"?>
<season>
  <title>Season 2</title>
  <plot>The rebellion intensifies.</plot>
  <year>2025</year>
  <seasonnumber>2</seasonnumber>
</season>`

		want := CanonicalMetadata{
			Format:      FormatTag,
			Version:     FormatVersion,
			Kind:        KindSeason,
			Title:       "Season 2",
			Overview:    "The rebellion intensifies.",
			ReleaseYear: 2025,
			Orderings:   []Ordering{{Scheme: OrderingAired, GroupNum: 2}},
		}
		decoded, err := codec.Decode(strings.NewReader(seasonNFO))
		if err != nil {
			t.Fatalf("Decode season failed: %v", err)
		}
		if !reflect.DeepEqual(decoded, want) {
			t.Fatalf("season decode mismatch:\ngot:  %#v\nwant: %#v", decoded, want)
		}
	})

	t.Run("malformed, empty, and unsupported NFO", func(t *testing.T) {
		if _, err := codec.Decode(strings.NewReader("   ")); !errors.Is(err, ErrEmptyPayload) {
			t.Fatalf("expected ErrEmptyPayload for whitespace payload, got %v", err)
		}
		if _, err := codec.Decode(strings.NewReader(`<musicvideo><title>X</title></musicvideo>`)); !errors.Is(err, ErrInvalidFormat) {
			t.Fatalf("expected ErrInvalidFormat for unsupported root, got %v", err)
		}
		if _, err := codec.Decode(strings.NewReader(`<movie><title>unclosed`)); !errors.Is(err, ErrInvalidFormat) {
			t.Fatalf("expected ErrInvalidFormat for malformed XML, got %v", err)
		}
		oversized := "<movie><plot>" + strings.Repeat("x", maxMetadataBytes+10) + "</plot></movie>"
		if _, err := codec.Decode(strings.NewReader(oversized)); !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("expected ErrPayloadTooLarge, got %v", err)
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
