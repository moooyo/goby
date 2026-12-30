package metadata

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/metacodec"
)

func normalizeTMDBKind(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", metacodec.KindMovie:
		return metacodec.KindMovie, nil
	case metacodec.KindSeries, "tv", "tvshow", "show":
		return metacodec.KindSeries, nil
	case metacodec.KindSeason:
		return metacodec.KindSeason, nil
	case metacodec.KindEpisode:
		return metacodec.KindEpisode, nil
	default:
		return "", fmt.Errorf("tmdb: unsupported kind %q", raw)
	}
}

func isEnglishLanguage(lang string) bool {
	low := strings.ToLower(strings.TrimSpace(lang))
	return low == "en" || strings.HasPrefix(low, "en-") || strings.HasPrefix(low, "en_")
}

func lookupExternalID(ids map[string]string, keys ...string) string {
	if len(ids) == 0 {
		return ""
	}
	for _, key := range keys {
		if v := strings.TrimSpace(ids[key]); v != "" {
			return v
		}
		for k, v := range ids {
			if strings.EqualFold(strings.TrimSpace(k), key) {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func parseTMDBYear(dateStr string) int {
	s := strings.TrimSpace(dateStr)
	if len(s) < 4 {
		return 0
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y <= 0 {
		return 0
	}
	return y
}

func pickBestTMDBSearchResult(results []tmdbSearchResult, wantTitle string, wantYear int) (tmdbSearchResult, bool) {
	if len(results) == 0 {
		return tmdbSearchResult{}, false
	}
	target := strings.TrimSpace(wantTitle)
	bestIdx := 0
	bestScore := -1

	for i, r := range results {
		titleMatch := false
		if target != "" {
			titleMatch = strings.EqualFold(strings.TrimSpace(r.Title), target) ||
				strings.EqualFold(strings.TrimSpace(r.OriginalTitle), target) ||
				strings.EqualFold(strings.TrimSpace(r.Name), target) ||
				strings.EqualFold(strings.TrimSpace(r.OriginalName), target)
		}
		yearMatch := false
		if wantYear > 0 {
			yearMatch = parseTMDBYear(r.ReleaseDate) == wantYear ||
				parseTMDBYear(r.FirstAirDate) == wantYear
		}

		score := 0
		switch {
		case titleMatch && yearMatch:
			score = 3
		case titleMatch:
			score = 2
		case yearMatch:
			score = 1
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestScore <= 0 {
		return tmdbSearchResult{}, false
	}
	return results[bestIdx], true
}

func extractNamedItems(lists ...[]tmdbNamedItem) []string {
	var (
		out  []string
		seen map[string]struct{}
	)
	for _, list := range lists {
		for _, item := range list {
			name := strings.TrimSpace(item.Name)
			if name == "" {
				continue
			}
			key := strings.ToLower(name)
			if seen == nil {
				seen = make(map[string]struct{}, len(list))
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

func extractTMDBEntities(
	credits *tmdbCredits,
	extraCrew []tmdbCrewMember,
	extraGuestStars []tmdbCastMember,
) []metacodec.EntityRef {
	var (
		allCrew []tmdbCrewMember
		cast    []tmdbCastMember
		guests  []tmdbCastMember
	)
	if credits != nil {
		allCrew = append(allCrew, credits.Crew...)
		cast = append(cast, credits.Cast...)
		guests = append(guests, credits.GuestStars...)
	}
	allCrew = append(allCrew, extraCrew...)
	guests = append(guests, extraGuestStars...)

	var entities []metacodec.EntityRef

	seenDirectors := make(map[string]struct{})
	seenWriters := make(map[string]struct{})
	var writers []metacodec.EntityRef

	for _, c := range allCrew {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		norm := strings.ToLower(name)
		job := strings.ToLower(strings.TrimSpace(c.Job))
		dept := strings.ToLower(strings.TrimSpace(c.Department))

		if job == "director" {
			if _, dup := seenDirectors[norm]; !dup {
				seenDirectors[norm] = struct{}{}
				entities = append(entities, metacodec.EntityRef{
					Kind: metacodec.EntityPerson,
					Name: name,
					Role: "director",
				})
			}
		}
		if dept == "writing" || job == "writer" || job == "screenplay" || job == "story" || job == "teleplay" {
			if _, dup := seenWriters[norm]; !dup {
				seenWriters[norm] = struct{}{}
				writers = append(writers, metacodec.EntityRef{
					Kind: metacodec.EntityPerson,
					Name: name,
					Role: "writer",
				})
			}
		}
	}
	entities = append(entities, writers...)

	slices.SortStableFunc(cast, func(a, b tmdbCastMember) int {
		switch {
		case a.Order < b.Order:
			return -1
		case a.Order > b.Order:
			return 1
		default:
			return 0
		}
	})

	seenActors := make(map[string]struct{}, maxTMDBCastCount)
	actorCount := 0
	appendActors := func(members []tmdbCastMember) {
		for _, m := range members {
			if actorCount >= maxTMDBCastCount {
				return
			}
			name := strings.TrimSpace(m.Name)
			if name == "" {
				continue
			}
			norm := strings.ToLower(name)
			if _, dup := seenActors[norm]; dup {
				continue
			}
			seenActors[norm] = struct{}{}
			entities = append(entities, metacodec.EntityRef{
				Kind:      metacodec.EntityPerson,
				Name:      name,
				Role:      "actor",
				Character: strings.TrimSpace(m.Character),
				SortOrder: actorCount,
			})
			actorCount++
		}
	}
	appendActors(cast)
	appendActors(guests)

	return entities
}

type tmdbNamedItem struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type tmdbCastMember struct {
	Name      string `json:"name"`
	Character string `json:"character"`
	Order     int    `json:"order"`
}

type tmdbCrewMember struct {
	Name       string `json:"name"`
	Department string `json:"department"`
	Job        string `json:"job"`
}

type tmdbCredits struct {
	Cast       []tmdbCastMember `json:"cast"`
	Crew       []tmdbCrewMember `json:"crew"`
	GuestStars []tmdbCastMember `json:"guest_stars"`
}

func extractMovieParentalRating(rd *tmdbReleaseDates) string {
	if rd == nil || len(rd.Results) == 0 {
		return ""
	}
	var usFallback string
	for _, region := range rd.Results {
		if !strings.EqualFold(strings.TrimSpace(region.ISO3166_1), "US") {
			continue
		}
		for _, item := range region.ReleaseDates {
			cert := normalizeTMDBParentalRating(item.Certification)
			if cert == "" {
				continue
			}
			if item.Type == 3 {
				return cert
			}
			if usFallback == "" {
				usFallback = cert
			}
		}
		if usFallback != "" {
			return usFallback
		}
	}
	for _, region := range rd.Results {
		for _, item := range region.ReleaseDates {
			if cert := normalizeTMDBParentalRating(item.Certification); cert != "" {
				return cert
			}
		}
	}
	return ""
}

func extractSeriesParentalRating(cr *tmdbContentRatings) string {
	if cr == nil || len(cr.Results) == 0 {
		return ""
	}
	for _, r := range cr.Results {
		if strings.EqualFold(strings.TrimSpace(r.ISO3166_1), "US") {
			if rating := normalizeTMDBParentalRating(r.Rating); rating != "" {
				return rating
			}
		}
	}
	for _, r := range cr.Results {
		if rating := normalizeTMDBParentalRating(r.Rating); rating != "" {
			return rating
		}
	}
	return ""
}

func normalizeTMDBParentalRating(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	for _, prefix := range []string{"RATED ", "USA-", "US-", "US:"} {
		s = strings.TrimPrefix(s, prefix)
	}
	s = strings.TrimSpace(s)
	switch s {
	case "G", "U", "ALL":
		return "G"
	case "PG":
		return "PG"
	case "PG-13", "PG13", "12A":
		return "PG-13"
	case "R", "15":
		return "R"
	case "NC-17", "NC17":
		return "NC-17"
	case "TV-Y", "TVY":
		return "TV-Y"
	case "TV-Y7", "TVY7":
		return "TV-Y7"
	case "TV-Y7-FV":
		return "TV-Y7-FV"
	case "TV-G", "TVG":
		return "TV-G"
	case "TV-PG", "TVPG":
		return "TV-PG"
	case "TV-14", "TV14":
		return "TV-14"
	case "TV-MA", "TVMA":
		return "TV-MA"
	case "NR", "NOT RATED", "UNRATED":
		return ""
	default:
		return s
	}
}

type tmdbReleaseDateEntry struct {
	Certification string `json:"certification"`
	Type          int    `json:"type"`
}

type tmdbReleaseDateRegion struct {
	ISO3166_1    string                 `json:"iso_3166_1"`
	ReleaseDates []tmdbReleaseDateEntry `json:"release_dates"`
}

type tmdbReleaseDates struct {
	Results []tmdbReleaseDateRegion `json:"results"`
}

type tmdbContentRatingEntry struct {
	ISO3166_1 string `json:"iso_3166_1"`
	Rating    string `json:"rating"`
}

type tmdbContentRatings struct {
	Results []tmdbContentRatingEntry `json:"results"`
}

type tmdbExternalIDs struct {
	IMDbID string `json:"imdb_id"`
	TVDBID int    `json:"tvdb_id"`
}

type tmdbMovieDetail struct {
	ID                  int               `json:"id"`
	Title               string            `json:"title"`
	OriginalTitle       string            `json:"original_title"`
	Overview            string            `json:"overview"`
	Tagline             string            `json:"tagline"`
	ReleaseDate         string            `json:"release_date"`
	VoteAverage         float64           `json:"vote_average"`
	IMDbID              string            `json:"imdb_id"`
	PosterPath          string            `json:"poster_path"`
	BackdropPath        string            `json:"backdrop_path"`
	Genres              []tmdbNamedItem   `json:"genres"`
	ProductionCompanies []tmdbNamedItem   `json:"production_companies"`
	Credits             *tmdbCredits      `json:"credits"`
	ExternalIDs         *tmdbExternalIDs  `json:"external_ids"`
	ReleaseDates        *tmdbReleaseDates `json:"release_dates"`
}

type tmdbSeriesDetail struct {
	ID                  int                 `json:"id"`
	Name                string              `json:"name"`
	OriginalName        string              `json:"original_name"`
	Overview            string              `json:"overview"`
	Tagline             string              `json:"tagline"`
	FirstAirDate        string              `json:"first_air_date"`
	VoteAverage         float64             `json:"vote_average"`
	PosterPath          string              `json:"poster_path"`
	BackdropPath        string              `json:"backdrop_path"`
	Genres              []tmdbNamedItem     `json:"genres"`
	ProductionCompanies []tmdbNamedItem     `json:"production_companies"`
	Networks            []tmdbNamedItem     `json:"networks"`
	Credits             *tmdbCredits        `json:"credits"`
	ExternalIDs         *tmdbExternalIDs    `json:"external_ids"`
	ContentRatings      *tmdbContentRatings `json:"content_ratings"`
}

type tmdbSeasonDetail struct {
	ID           int                 `json:"id"`
	Name         string              `json:"name"`
	Overview     string              `json:"overview"`
	AirDate      string              `json:"air_date"`
	SeasonNumber int                 `json:"season_number"`
	VoteAverage  float64             `json:"vote_average"`
	PosterPath   string              `json:"poster_path"`
	Episodes     []tmdbEpisodeDetail `json:"episodes"`
	Credits      *tmdbCredits        `json:"credits"`
	ExternalIDs  *tmdbExternalIDs    `json:"external_ids"`
}

type tmdbEpisodeDetail struct {
	ID            int              `json:"id"`
	Name          string           `json:"name"`
	Overview      string           `json:"overview"`
	AirDate       string           `json:"air_date"`
	SeasonNumber  int              `json:"season_number"`
	EpisodeNumber int              `json:"episode_number"`
	VoteAverage   float64          `json:"vote_average"`
	StillPath     string           `json:"still_path"`
	Crew          []tmdbCrewMember `json:"crew"`
	GuestStars    []tmdbCastMember `json:"guest_stars"`
	Credits       *tmdbCredits     `json:"credits"`
	ExternalIDs   *tmdbExternalIDs `json:"external_ids"`
}

type tmdbSearchResult struct {
	ID            int     `json:"id"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title"`
	Name          string  `json:"name"`
	OriginalName  string  `json:"original_name"`
	Overview      string  `json:"overview"`
	PosterPath    string  `json:"poster_path"`
	MediaType     string  `json:"media_type"`
	ReleaseDate   string  `json:"release_date"`
	FirstAirDate  string  `json:"first_air_date"`
	VoteAverage   float64 `json:"vote_average"`
	Popularity    float64 `json:"popularity"`
}

type tmdbSearchResponse struct {
	Results []tmdbSearchResult `json:"results"`
}

type tmdbFindSeasonResult struct {
	ID           int `json:"id"`
	ShowID       int `json:"show_id"`
	SeasonNumber int `json:"season_number"`
}

type tmdbFindEpisodeResult struct {
	ID            int `json:"id"`
	ShowID        int `json:"show_id"`
	SeasonNumber  int `json:"season_number"`
	EpisodeNumber int `json:"episode_number"`
}

type tmdbFindResponse struct {
	MovieResults     []tmdbSearchResult      `json:"movie_results"`
	TVResults        []tmdbSearchResult      `json:"tv_results"`
	TVSeasonResults  []tmdbFindSeasonResult  `json:"tv_season_results"`
	TVEpisodeResults []tmdbFindEpisodeResult `json:"tv_episode_results"`
}
