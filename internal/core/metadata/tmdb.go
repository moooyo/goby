package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/netguard"
)

const (
	defaultTMDBBaseURL        = "https://api.themoviedb.org/3"
	defaultTMDBImageBaseURL   = "https://image.tmdb.org/t/p/original"
	defaultTMDBLanguage       = "zh-CN"
	tmdbFallbackLanguage      = "en-US"
	defaultTMDBTimeout        = 15 * time.Second
	defaultTMDBRateLimit      = 4.0 // requests per second
	defaultTMDBMaxRetries     = 3
	defaultTMDBRetryBaseDelay = 500 * time.Millisecond
	maxTMDBRetryAfter         = 30 * time.Second

	maxTMDBJSONBytes    = 2 << 20  // 2 MiB JSON API payload cap
	maxTMDBArtworkBytes = 16 << 20 // 16 MiB artwork download cap (<= maxArtworkBytes)
	maxTMDBCastCount    = 12
)

// TMDBConfig configures the built-in TMDB online metadata scraper.
type TMDBConfig struct {
	// APIKey accepts either a TMDB v3 API key (sent via the api_key query
	// parameter) or a TMDB v4 Read Access Token JWT (sent via Authorization: Bearer).
	APIKey string

	// BaseURL overrides the TMDB v3 REST API endpoint.
	// Defaults to "https://api.themoviedb.org/3".
	BaseURL string

	// ImageBaseURL overrides the TMDB image CDN base URL.
	// Defaults to "https://image.tmdb.org/t/p/original".
	ImageBaseURL string

	// Language sets the default preferred BCP-47 language tag (default "zh-CN").
	// Non-empty ScrapeRequest.Language values override this per request.
	Language string

	// HTTPClient overrides the HTTP client used for API and artwork requests.
	// When nil, a default client with a 15-second timeout is used.
	HTTPClient *http.Client

	// DisableArtwork disables best-effort poster/backdrop/still downloads.
	// Zero value downloads artwork by default.
	DisableArtwork bool

	// RateLimitPerSec sets the token-bucket request rate limit in requests/sec.
	// Zero defaults to 4.0 req/s; a negative value disables rate limiting.
	RateLimitPerSec float64

	// MaxRetries sets the maximum number of HTTP 429 retry attempts.
	// Zero defaults to 3; a negative value disables retries.
	MaxRetries int

	// RetryBaseDelay sets the base backoff delay when HTTP 429 omits Retry-After.
	// Zero defaults to 500ms.
	RetryBaseDelay time.Duration

	// AllowLoopback permits loopback destinations (127.0.0.0/8, ::1, localhost)
	// for local test servers. Loopback is also permitted automatically when
	// BaseURL or ImageBaseURL is explicitly configured to a loopback address.
	AllowLoopback bool

	// BreakerFailureThreshold sets consecutive transient failures before the
	// circuit breaker opens. Zero defaults to 5.
	BreakerFailureThreshold int

	// BreakerCooldown sets how long the circuit breaker stays open before
	// allowing a single half-open probe. Zero defaults to 30s.
	BreakerCooldown time.Duration
}

// TMDBScraper implements Scraper against The Movie Database (TMDB) v3 REST API
// using pure Go stdlib networking with strict SSRF dialing, response size, rate
// limit, circuit breaker, bounded retry, and timeout bounds.
type TMDBScraper struct {
	apiKey                  string
	useBearer               bool
	baseURL                 string
	imageBaseURL            string
	language                string
	client                  *http.Client
	netOpts                 netguard.Options
	disableArtwork          bool
	limiter                 *tokenBucket
	breaker                 *circuitBreaker
	maxRetries              int
	retryBaseDelay          time.Duration
	transientRetryBaseDelay time.Duration
}

var _ Scraper = (*TMDBScraper)(nil)

// NewTMDBScraper constructs a built-in TMDB metadata scraper.
func NewTMDBScraper(cfg TMDBConfig) (*TMDBScraper, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("metadata: tmdb api key is required")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = defaultTMDBBaseURL
	}

	imageBaseURL := strings.TrimRight(strings.TrimSpace(cfg.ImageBaseURL), "/")
	if imageBaseURL == "" {
		imageBaseURL = defaultTMDBImageBaseURL
	}

	allowLoopback := cfg.AllowLoopback || netguard.IsLoopbackURL(baseURL) || netguard.IsLoopbackURL(imageBaseURL)
	netOpts := netguard.Options{
		AllowLoopback: allowLoopback,
		AllowPrivate:  false,
	}
	if err := netguard.ValidateURL(baseURL, netOpts); err != nil {
		return nil, fmt.Errorf("metadata: tmdb base url: %w", err)
	}
	if err := netguard.ValidateURL(imageBaseURL, netOpts); err != nil {
		return nil, fmt.Errorf("metadata: tmdb image base url: %w", err)
	}

	language := strings.TrimSpace(cfg.Language)
	if language == "" {
		language = defaultTMDBLanguage
	}

	client := cfg.HTTPClient
	if client == nil {
		client = netguard.NewSafeHTTPClient(defaultTMDBTimeout, netOpts)
	} else if client.CheckRedirect == nil {
		cp := *client
		cp.CheckRedirect = netguard.DisableRedirects
		client = &cp
	}

	rate := cfg.RateLimitPerSec
	if rate == 0 {
		rate = defaultTMDBRateLimit
	}
	var limiter *tokenBucket
	if rate > 0 {
		burst := max(int(math.Ceil(rate)), 4)
		limiter = newTokenBucket(rate, burst)
	}

	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = defaultTMDBMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}

	retryBaseDelay := cfg.RetryBaseDelay
	transientRetryBaseDelay := cfg.RetryBaseDelay
	if retryBaseDelay <= 0 {
		retryBaseDelay = defaultTMDBRetryBaseDelay
		transientRetryBaseDelay = defaultTransientRetryBaseDelay
	}

	useBearer := strings.Contains(apiKey, ".") || len(apiKey) >= 64

	return &TMDBScraper{
		apiKey:                  apiKey,
		useBearer:               useBearer,
		baseURL:                 baseURL,
		imageBaseURL:            imageBaseURL,
		language:                language,
		client:                  client,
		netOpts:                 netOpts,
		disableArtwork:          cfg.DisableArtwork,
		limiter:                 limiter,
		breaker:                 newCircuitBreaker(cfg.BreakerFailureThreshold, cfg.BreakerCooldown, nil),
		maxRetries:              maxRetries,
		retryBaseDelay:          retryBaseDelay,
		transientRetryBaseDelay: transientRetryBaseDelay,
	}, nil
}

// Name returns the built-in scraper identifier "tmdb".
func (s *TMDBScraper) Name() string {
	return "tmdb"
}

func (s *TMDBScraper) asMetadataProvider() MetadataProvider {
	return NewTMDBProviderAdapter(s)
}

// Fetch resolves and downloads canonical metadata and best-effort artwork from
// TMDB for movie, series, season, and episode items.
func (s *TMDBScraper) Fetch(
	ctx context.Context,
	req ScrapeRequest,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	kind, err := normalizeTMDBKind(req.Kind)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = s.language
	}

	switch kind {
	case metacodec.KindMovie:
		return s.fetchMovie(ctx, req, lang)
	case metacodec.KindSeries:
		return s.fetchSeries(ctx, req, lang)
	case metacodec.KindSeason:
		return s.fetchSeason(ctx, req, lang)
	case metacodec.KindEpisode:
		return s.fetchEpisode(ctx, req, lang)
	default:
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("tmdb: unsupported kind %q", req.Kind)
	}
}

func (s *TMDBScraper) fetchMovie(
	ctx context.Context,
	req ScrapeRequest,
	lang string,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	movieID, err := s.resolveMovieID(ctx, req, lang)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	endpoint := "/movie/" + url.PathEscape(movieID)
	params := url.Values{}
	params.Set("language", lang)
	params.Set("append_to_response", "credits,external_ids,release_dates")

	var detail tmdbMovieDetail
	if err := s.doJSON(ctx, endpoint, params, &detail); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	title := strings.TrimSpace(detail.Title)
	origTitle := strings.TrimSpace(detail.OriginalTitle)
	if title == "" {
		title = origTitle
	}
	overview := strings.TrimSpace(detail.Overview)
	tagline := strings.TrimSpace(detail.Tagline)

	if overview == "" && !isEnglishLanguage(lang) {
		fbParams := url.Values{}
		fbParams.Set("language", tmdbFallbackLanguage)
		var fallback tmdbMovieDetail
		if fbErr := s.doJSON(ctx, endpoint, fbParams, &fallback); fbErr == nil {
			if overview == "" {
				overview = strings.TrimSpace(fallback.Overview)
			}
			if tagline == "" {
				tagline = strings.TrimSpace(fallback.Tagline)
			}
			if title == "" {
				title = strings.TrimSpace(fallback.Title)
			}
		}
	}

	premiereDate := strings.TrimSpace(detail.ReleaseDate)
	doc := metacodec.CanonicalMetadata{
		Format:         metacodec.FormatTag,
		Version:        metacodec.FormatVersion,
		Kind:           metacodec.KindMovie,
		Title:          title,
		OriginalTitle:  origTitle,
		Overview:       overview,
		Tagline:        tagline,
		PremiereDate:   premiereDate,
		ReleaseYear:    parseTMDBYear(premiereDate),
		ParentalRating: extractMovieParentalRating(detail.ReleaseDates),
		Genres:         extractNamedItems(detail.Genres),
		Studios:        extractNamedItems(detail.ProductionCompanies),
		Entities:       extractTMDBEntities(detail.Credits, nil, nil),
	}
	if detail.VoteAverage > 0 {
		doc.CommunityRating = detail.VoteAverage
		doc.Ratings = map[string]float64{"tmdb": detail.VoteAverage}
	}

	extIDs := make(map[string]string, 2)
	if detail.ID > 0 {
		extIDs["tmdb"] = strconv.Itoa(detail.ID)
	} else {
		extIDs["tmdb"] = movieID
	}
	imdbID := strings.TrimSpace(detail.IMDbID)
	if imdbID == "" && detail.ExternalIDs != nil {
		imdbID = strings.TrimSpace(detail.ExternalIDs.IMDbID)
	}
	if imdbID != "" {
		extIDs["imdb"] = imdbID
	}
	doc.ExternalIDs = extIDs

	artwork := s.collectArtwork(ctx, map[string]string{
		"poster":   detail.PosterPath,
		"backdrop": detail.BackdropPath,
	})
	return doc, artwork, nil
}

func (s *TMDBScraper) fetchSeries(
	ctx context.Context,
	req ScrapeRequest,
	lang string,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	seriesID, err := s.resolveSeriesID(ctx, req, lang)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	endpoint := "/tv/" + url.PathEscape(seriesID)
	params := url.Values{}
	params.Set("language", lang)
	params.Set("append_to_response", "credits,external_ids,content_ratings")

	var detail tmdbSeriesDetail
	if err := s.doJSON(ctx, endpoint, params, &detail); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	title := strings.TrimSpace(detail.Name)
	origTitle := strings.TrimSpace(detail.OriginalName)
	if title == "" {
		title = origTitle
	}
	overview := strings.TrimSpace(detail.Overview)
	tagline := strings.TrimSpace(detail.Tagline)

	if overview == "" && !isEnglishLanguage(lang) {
		fbParams := url.Values{}
		fbParams.Set("language", tmdbFallbackLanguage)
		var fallback tmdbSeriesDetail
		if fbErr := s.doJSON(ctx, endpoint, fbParams, &fallback); fbErr == nil {
			if overview == "" {
				overview = strings.TrimSpace(fallback.Overview)
			}
			if tagline == "" {
				tagline = strings.TrimSpace(fallback.Tagline)
			}
			if title == "" {
				title = strings.TrimSpace(fallback.Name)
			}
		}
	}

	premiereDate := strings.TrimSpace(detail.FirstAirDate)
	doc := metacodec.CanonicalMetadata{
		Format:         metacodec.FormatTag,
		Version:        metacodec.FormatVersion,
		Kind:           metacodec.KindSeries,
		Title:          title,
		OriginalTitle:  origTitle,
		Overview:       overview,
		Tagline:        tagline,
		PremiereDate:   premiereDate,
		ReleaseYear:    parseTMDBYear(premiereDate),
		ParentalRating: extractSeriesParentalRating(detail.ContentRatings),
		Genres:         extractNamedItems(detail.Genres),
		Studios:        extractNamedItems(detail.ProductionCompanies, detail.Networks),
		Entities:       extractTMDBEntities(detail.Credits, nil, nil),
	}
	if detail.VoteAverage > 0 {
		doc.CommunityRating = detail.VoteAverage
		doc.Ratings = map[string]float64{"tmdb": detail.VoteAverage}
	}

	extIDs := make(map[string]string, 3)
	if detail.ID > 0 {
		extIDs["tmdb"] = strconv.Itoa(detail.ID)
	} else {
		extIDs["tmdb"] = seriesID
	}
	if detail.ExternalIDs != nil {
		if imdbID := strings.TrimSpace(detail.ExternalIDs.IMDbID); imdbID != "" {
			extIDs["imdb"] = imdbID
		}
		if detail.ExternalIDs.TVDBID > 0 {
			extIDs["tvdb"] = strconv.Itoa(detail.ExternalIDs.TVDBID)
		}
	}
	doc.ExternalIDs = extIDs

	artwork := s.collectArtwork(ctx, map[string]string{
		"poster":   detail.PosterPath,
		"backdrop": detail.BackdropPath,
	})
	return doc, artwork, nil
}

func (s *TMDBScraper) fetchSeason(
	ctx context.Context,
	req ScrapeRequest,
	lang string,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if req.SeasonNumber < 0 {
		return metacodec.CanonicalMetadata{}, nil, errors.New("tmdb: season_number must be non-negative")
	}

	seriesID, seasonNum, err := s.resolveSeasonTarget(ctx, req, lang)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	endpoint := fmt.Sprintf("/tv/%s/season/%d", url.PathEscape(seriesID), seasonNum)
	params := url.Values{}
	params.Set("language", lang)
	params.Set("append_to_response", "credits,external_ids")

	var detail tmdbSeasonDetail
	if err := s.doJSON(ctx, endpoint, params, &detail); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	title := strings.TrimSpace(detail.Name)
	overview := strings.TrimSpace(detail.Overview)

	if overview == "" && !isEnglishLanguage(lang) {
		fbParams := url.Values{}
		fbParams.Set("language", tmdbFallbackLanguage)
		var fallback tmdbSeasonDetail
		if fbErr := s.doJSON(ctx, endpoint, fbParams, &fallback); fbErr == nil {
			if overview == "" {
				overview = strings.TrimSpace(fallback.Overview)
			}
			if title == "" {
				title = strings.TrimSpace(fallback.Name)
			}
		}
	}

	resolvedSeason := seasonNum
	if detail.SeasonNumber > 0 {
		resolvedSeason = detail.SeasonNumber
	}

	premiereDate := strings.TrimSpace(detail.AirDate)
	doc := metacodec.CanonicalMetadata{
		Format:       metacodec.FormatTag,
		Version:      metacodec.FormatVersion,
		Kind:         metacodec.KindSeason,
		Title:        title,
		Overview:     overview,
		PremiereDate: premiereDate,
		ReleaseYear:  parseTMDBYear(premiereDate),
		Orderings: []metacodec.Ordering{
			{
				Scheme:   metacodec.OrderingAired,
				GroupNum: resolvedSeason,
			},
		},
		Entities: extractTMDBEntities(detail.Credits, nil, nil),
	}
	if detail.VoteAverage > 0 {
		doc.CommunityRating = detail.VoteAverage
		doc.Ratings = map[string]float64{"tmdb": detail.VoteAverage}
	}

	extIDs := map[string]string{
		"tmdb_series": seriesID,
	}
	if detail.ID > 0 {
		extIDs["tmdb"] = strconv.Itoa(detail.ID)
	}
	if detail.ExternalIDs != nil && detail.ExternalIDs.TVDBID > 0 {
		extIDs["tvdb"] = strconv.Itoa(detail.ExternalIDs.TVDBID)
	}
	doc.ExternalIDs = extIDs

	artwork := s.collectArtwork(ctx, map[string]string{
		"poster": detail.PosterPath,
	})
	return doc, artwork, nil
}

func (s *TMDBScraper) fetchEpisode(
	ctx context.Context,
	req ScrapeRequest,
	lang string,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if req.SeasonNumber < 0 {
		return metacodec.CanonicalMetadata{}, nil, errors.New("tmdb: season_number must be non-negative")
	}

	seriesID, seasonNum, episodeNum, err := s.resolveEpisodeTarget(ctx, req, lang)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if episodeNum <= 0 {
		return metacodec.CanonicalMetadata{}, nil, errors.New("tmdb: episode_number must be positive")
	}

	endpoint := fmt.Sprintf("/tv/%s/season/%d/episode/%d", url.PathEscape(seriesID), seasonNum, episodeNum)
	params := url.Values{}
	params.Set("language", lang)
	params.Set("append_to_response", "credits,external_ids")

	var detail tmdbEpisodeDetail
	if err := s.doJSON(ctx, endpoint, params, &detail); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	title := strings.TrimSpace(detail.Name)
	overview := strings.TrimSpace(detail.Overview)

	if overview == "" && !isEnglishLanguage(lang) {
		fbParams := url.Values{}
		fbParams.Set("language", tmdbFallbackLanguage)
		var fallback tmdbEpisodeDetail
		if fbErr := s.doJSON(ctx, endpoint, fbParams, &fallback); fbErr == nil {
			if overview == "" {
				overview = strings.TrimSpace(fallback.Overview)
			}
			if title == "" {
				title = strings.TrimSpace(fallback.Name)
			}
		}
	}

	resolvedSeason := seasonNum
	if detail.SeasonNumber > 0 {
		resolvedSeason = detail.SeasonNumber
	}
	resolvedEpisode := episodeNum
	if detail.EpisodeNumber > 0 {
		resolvedEpisode = detail.EpisodeNumber
	}

	premiereDate := strings.TrimSpace(detail.AirDate)
	doc := metacodec.CanonicalMetadata{
		Format:       metacodec.FormatTag,
		Version:      metacodec.FormatVersion,
		Kind:         metacodec.KindEpisode,
		Title:        title,
		Overview:     overview,
		PremiereDate: premiereDate,
		ReleaseYear:  parseTMDBYear(premiereDate),
		Orderings: []metacodec.Ordering{
			{
				Scheme:   metacodec.OrderingAired,
				GroupNum: resolvedSeason,
				ItemNum:  resolvedEpisode,
			},
		},
		Entities: extractTMDBEntities(detail.Credits, detail.Crew, detail.GuestStars),
	}
	if detail.VoteAverage > 0 {
		doc.CommunityRating = detail.VoteAverage
		doc.Ratings = map[string]float64{"tmdb": detail.VoteAverage}
	}

	extIDs := map[string]string{
		"tmdb_series": seriesID,
	}
	if detail.ID > 0 {
		extIDs["tmdb"] = strconv.Itoa(detail.ID)
	}
	if detail.ExternalIDs != nil {
		if imdbID := strings.TrimSpace(detail.ExternalIDs.IMDbID); imdbID != "" {
			extIDs["imdb"] = imdbID
		}
		if detail.ExternalIDs.TVDBID > 0 {
			extIDs["tvdb"] = strconv.Itoa(detail.ExternalIDs.TVDBID)
		}
	}
	doc.ExternalIDs = extIDs

	artwork := s.collectArtwork(ctx, map[string]string{
		"thumb": detail.StillPath,
	})
	return doc, artwork, nil
}

func (s *TMDBScraper) resolveMovieID(ctx context.Context, req ScrapeRequest, lang string) (string, error) {
	if id := lookupExternalID(req.ExternalIDs, "tmdb"); id != "" {
		return id, nil
	}

	if imdbID := lookupExternalID(req.ExternalIDs, "imdb"); imdbID != "" {
		found, err := s.findByIMDb(ctx, imdbID, lang)
		if err != nil {
			return "", err
		}
		if len(found.MovieResults) > 0 && found.MovieResults[0].ID > 0 {
			return strconv.Itoa(found.MovieResults[0].ID), nil
		}
		if strings.TrimSpace(req.Title) == "" {
			return "", fmt.Errorf("%w: tmdb imdb %q matched no movie", ErrNotFound, imdbID)
		}
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		return "", fmt.Errorf("%w: tmdb movie scrape requires tmdb id, imdb id, or title", ErrNotFound)
	}

	params := url.Values{}
	params.Set("query", title)
	params.Set("language", lang)
	if req.ReleaseYear > 0 {
		params.Set("year", strconv.Itoa(req.ReleaseYear))
	}

	var resp tmdbSearchResponse
	if err := s.doJSON(ctx, "/search/movie", params, &resp); err != nil {
		return "", err
	}
	best, ok := pickBestTMDBSearchResult(resp.Results, title, req.ReleaseYear)
	if !ok || best.ID <= 0 {
		return "", fmt.Errorf("%w: tmdb movie search %q returned no results", ErrNotFound, title)
	}
	return strconv.Itoa(best.ID), nil
}

func (s *TMDBScraper) resolveSeriesID(ctx context.Context, req ScrapeRequest, lang string) (string, error) {
	if id := lookupExternalID(req.ExternalIDs, "tmdb", "tmdb_series"); id != "" {
		return id, nil
	}

	if imdbID := lookupExternalID(req.ExternalIDs, "imdb"); imdbID != "" {
		found, err := s.findByIMDb(ctx, imdbID, lang)
		if err != nil {
			return "", err
		}
		if len(found.TVResults) > 0 && found.TVResults[0].ID > 0 {
			return strconv.Itoa(found.TVResults[0].ID), nil
		}
		if strings.TrimSpace(req.Title) == "" {
			return "", fmt.Errorf("%w: tmdb imdb %q matched no series", ErrNotFound, imdbID)
		}
	}

	return s.searchTVSeriesID(ctx, req.Title, req.ReleaseYear, lang)
}

func (s *TMDBScraper) resolveSeasonTarget(
	ctx context.Context,
	req ScrapeRequest,
	lang string,
) (seriesID string, seasonNum int, err error) {
	seasonNum = req.SeasonNumber
	if id := lookupExternalID(req.ExternalIDs, "tmdb_series"); id != "" {
		return id, seasonNum, nil
	}

	if imdbID := lookupExternalID(req.ExternalIDs, "imdb"); imdbID != "" {
		found, findErr := s.findByIMDb(ctx, imdbID, lang)
		if findErr != nil {
			return "", 0, findErr
		}
		if len(found.TVSeasonResults) > 0 && found.TVSeasonResults[0].ShowID > 0 {
			hit := found.TVSeasonResults[0]
			if seasonNum == 0 && hit.SeasonNumber > 0 {
				seasonNum = hit.SeasonNumber
			}
			return strconv.Itoa(hit.ShowID), seasonNum, nil
		}
		if len(found.TVResults) > 0 && found.TVResults[0].ID > 0 {
			return strconv.Itoa(found.TVResults[0].ID), seasonNum, nil
		}
		if strings.TrimSpace(req.Title) == "" {
			return "", 0, fmt.Errorf("%w: tmdb imdb %q matched no series or season", ErrNotFound, imdbID)
		}
	}

	seriesID, err = s.searchTVSeriesID(ctx, req.Title, req.ReleaseYear, lang)
	if err != nil {
		return "", 0, err
	}
	return seriesID, seasonNum, nil
}

func (s *TMDBScraper) resolveEpisodeTarget(
	ctx context.Context,
	req ScrapeRequest,
	lang string,
) (seriesID string, seasonNum int, episodeNum int, err error) {
	seasonNum = req.SeasonNumber
	episodeNum = req.EpisodeNumber
	if id := lookupExternalID(req.ExternalIDs, "tmdb_series"); id != "" {
		return id, seasonNum, episodeNum, nil
	}

	if imdbID := lookupExternalID(req.ExternalIDs, "imdb"); imdbID != "" {
		found, findErr := s.findByIMDb(ctx, imdbID, lang)
		if findErr != nil {
			return "", 0, 0, findErr
		}
		if len(found.TVEpisodeResults) > 0 && found.TVEpisodeResults[0].ShowID > 0 {
			hit := found.TVEpisodeResults[0]
			if seasonNum == 0 && hit.SeasonNumber > 0 {
				seasonNum = hit.SeasonNumber
			}
			if episodeNum == 0 && hit.EpisodeNumber > 0 {
				episodeNum = hit.EpisodeNumber
			}
			return strconv.Itoa(hit.ShowID), seasonNum, episodeNum, nil
		}
		if len(found.TVResults) > 0 && found.TVResults[0].ID > 0 {
			return strconv.Itoa(found.TVResults[0].ID), seasonNum, episodeNum, nil
		}
		if strings.TrimSpace(req.Title) == "" {
			return "", 0, 0, fmt.Errorf("%w: tmdb imdb %q matched no episode or series", ErrNotFound, imdbID)
		}
	}

	seriesID, err = s.searchTVSeriesID(ctx, req.Title, req.ReleaseYear, lang)
	if err != nil {
		return "", 0, 0, err
	}
	return seriesID, seasonNum, episodeNum, nil
}

func (s *TMDBScraper) searchTVSeriesID(ctx context.Context, rawTitle string, year int, lang string) (string, error) {
	title := strings.TrimSpace(rawTitle)
	if title == "" {
		return "", fmt.Errorf("%w: tmdb series scrape requires tmdb id, imdb id, or title", ErrNotFound)
	}

	params := url.Values{}
	params.Set("query", title)
	params.Set("language", lang)
	if year > 0 {
		params.Set("first_air_date_year", strconv.Itoa(year))
	}

	var resp tmdbSearchResponse
	if err := s.doJSON(ctx, "/search/tv", params, &resp); err != nil {
		return "", err
	}
	best, ok := pickBestTMDBSearchResult(resp.Results, title, year)
	if !ok || best.ID <= 0 {
		return "", fmt.Errorf("%w: tmdb tv search %q returned no results", ErrNotFound, title)
	}
	return strconv.Itoa(best.ID), nil
}

func (s *TMDBScraper) findByIMDb(ctx context.Context, imdbID, lang string) (tmdbFindResponse, error) {
	endpoint := "/find/" + url.PathEscape(imdbID)
	params := url.Values{}
	params.Set("external_source", "imdb_id")
	if lang != "" {
		params.Set("language", lang)
	}
	var resp tmdbFindResponse
	if err := s.doJSON(ctx, endpoint, params, &resp); err != nil {
		return tmdbFindResponse{}, err
	}
	return resp, nil
}

func (s *TMDBScraper) doJSON(ctx context.Context, endpoint string, query url.Values, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.breaker.Allow(); err != nil {
		return fmt.Errorf("tmdb %s: %w", endpoint, err)
	}
	recorded := false
	defer func() {
		if !recorded {
			s.breaker.ReleaseProbe()
		}
	}()

	params := make(url.Values, len(query)+1)
	for k, vals := range query {
		params[k] = slices.Clone(vals)
	}
	if !s.useBearer {
		params.Set("api_key", s.apiKey)
	}

	rawURL := s.baseURL + endpoint
	if encoded := params.Encode(); encoded != "" {
		rawURL += "?" + encoded
	}

	maxTransientRetries := min(s.maxRetries, defaultTransientMaxRetries)

	for attempt := 0; ; attempt++ {
		if err := s.limiter.wait(ctx); err != nil {
			return err
		}

		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return s.sanitizeRequestError(endpoint, err)
		}
		httpReq.Header.Set("Accept", "application/json")
		if s.useBearer {
			httpReq.Header.Set("Authorization", "Bearer "+s.apiKey)
		}

		resp, err := s.client.Do(httpReq)
		if err != nil {
			if !isTransientTransportError(err) {
				return s.sanitizeRequestError(endpoint, err)
			}
			if ctx.Err() == nil && attempt < maxTransientRetries {
				if sleepErr := sleepContext(ctx, jitteredBackoff(s.transientRetryBaseDelay, attempt)); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						s.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			s.breaker.RecordFailure()
			recorded = true
			return s.sanitizeRequestError(endpoint, err)
		}

		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfterHeader := resp.Header.Get("Retry-After")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if attempt < s.maxRetries {
				delay := s.computeRetryDelay(retryAfterHeader, attempt)
				if sleepErr := sleepContext(ctx, delay); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						s.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			s.breaker.RecordFailure()
			recorded = true
			return fmt.Errorf("tmdb %s: rate limited (HTTP 429)", endpoint)
		}

		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			status := resp.StatusCode
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if attempt < maxTransientRetries {
				if sleepErr := sleepContext(ctx, jitteredBackoff(s.transientRetryBaseDelay, attempt)); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						s.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			s.breaker.RecordFailure()
			recorded = true
			return fmt.Errorf("tmdb %s: unexpected HTTP %d", endpoint, status)
		}

		var statusErr error
		switch {
		case resp.StatusCode == http.StatusNotFound:
			statusErr = fmt.Errorf("%w: tmdb %s returned HTTP 404", ErrNotFound, endpoint)
		case resp.StatusCode == http.StatusUnauthorized:
			statusErr = fmt.Errorf("tmdb %s: unauthorized (HTTP 401)", endpoint)
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			statusErr = fmt.Errorf("tmdb %s: unexpected HTTP %d", endpoint, resp.StatusCode)
		}
		if statusErr != nil {
			status := resp.StatusCode
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if isDeterministicClientHTTPStatus(status) {
				s.breaker.RecordSuccess()
				recorded = true
			}
			return statusErr
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTMDBJSONBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			if !isTransientTransportError(readErr) {
				return s.sanitizeRequestError(endpoint, readErr)
			}
			if ctx.Err() == nil && attempt < maxTransientRetries {
				if sleepErr := sleepContext(ctx, jitteredBackoff(s.transientRetryBaseDelay, attempt)); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						s.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			s.breaker.RecordFailure()
			recorded = true
			return s.sanitizeRequestError(endpoint, readErr)
		}

		s.breaker.RecordSuccess()
		recorded = true

		if int64(len(body)) > maxTMDBJSONBytes {
			return fmt.Errorf("tmdb %s: response exceeds %d byte limit", endpoint, maxTMDBJSONBytes)
		}

		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("tmdb %s: decode json: %w", endpoint, err)
		}
		return nil
	}
}

func (s *TMDBScraper) computeRetryDelay(retryAfterHeader string, attempt int) time.Duration {
	if d, ok := parseRetryAfter(retryAfterHeader, time.Now(), maxTMDBRetryAfter); ok {
		return d
	}
	delay := s.retryBaseDelay << min(attempt, 6)
	if delay > maxTMDBRetryAfter {
		delay = maxTMDBRetryAfter
	}
	return delay
}

type tokenBucket struct {
	mu       sync.Mutex
	rate     float64
	capacity float64
	tokens   float64
	last     time.Time
}

func newTokenBucket(ratePerSec float64, burst int) *tokenBucket {
	if ratePerSec <= 0 {
		return nil
	}
	capFloat := float64(max(burst, 1))
	return &tokenBucket{
		rate:     ratePerSec,
		capacity: capFloat,
		tokens:   capFloat,
		last:     time.Now(),
	}
}

func (tb *tokenBucket) wait(ctx context.Context) error {
	if tb == nil {
		return ctx.Err()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		tb.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(tb.last).Seconds()
		if elapsed > 0 {
			tb.tokens = min(tb.capacity, tb.tokens+elapsed*tb.rate)
			tb.last = now
		}
		if tb.tokens >= 1.0 {
			tb.tokens -= 1.0
			tb.mu.Unlock()
			return nil
		}
		need := 1.0 - tb.tokens
		waitDur := time.Duration((need / tb.rate) * float64(time.Second))
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		tb.mu.Unlock()

		if err := sleepContext(ctx, waitDur); err != nil {
			return err
		}
	}
}

func (s *TMDBScraper) collectArtwork(ctx context.Context, slotPaths map[string]string) map[string][]byte {
	if s.disableArtwork || len(slotPaths) == 0 {
		return nil
	}
	var out map[string][]byte
	for _, slot := range sortedMapKeys(slotPaths) {
		rawPath := slotPaths[slot]
		if rawPath == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		data, ok := s.downloadArtwork(ctx, rawPath)
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string][]byte, len(slotPaths))
		}
		out[slot] = data
	}
	return out
}

func (s *TMDBScraper) downloadArtwork(ctx context.Context, rawPath string) ([]byte, bool) {
	imgPath := strings.TrimSpace(rawPath)
	if imgPath == "" ||
		strings.Contains(imgPath, "://") ||
		strings.HasPrefix(imgPath, "//") ||
		strings.Contains(imgPath, "..") {
		return nil, false
	}

	imgURL := s.imageBaseURL + "/" + strings.TrimPrefix(imgPath, "/")
	if err := netguard.ValidateURL(imgURL, s.netOpts); err != nil {
		return nil, false
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, imgURL, nil)
	if err != nil {
		return nil, false
	}

	resp, err := s.client.Do(httpReq)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, false
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTMDBArtworkBytes+1))
	if err != nil || int64(len(data)) > maxTMDBArtworkBytes {
		return nil, false
	}
	if _, err := DetectImageFormat(data); err != nil {
		return nil, false
	}
	return data, true
}

func (s *TMDBScraper) sanitizeRequestError(endpoint string, err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	for errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	msg := err.Error()
	redacted := s.redactSecret(msg)
	if redacted != msg {
		return fmt.Errorf("tmdb %s: %s", endpoint, redacted)
	}
	return fmt.Errorf("tmdb %s: %w", endpoint, err)
}

func (s *TMDBScraper) redactSecret(msg string) string {
	if s.apiKey == "" {
		return msg
	}
	out := strings.ReplaceAll(msg, s.apiKey, "[REDACTED]")
	if escaped := url.QueryEscape(s.apiKey); escaped != s.apiKey {
		out = strings.ReplaceAll(out, escaped, "[REDACTED]")
	}
	return out
}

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
	ID           int              `json:"id"`
	Name         string           `json:"name"`
	Overview     string           `json:"overview"`
	AirDate      string           `json:"air_date"`
	SeasonNumber int              `json:"season_number"`
	VoteAverage  float64          `json:"vote_average"`
	PosterPath   string           `json:"poster_path"`
	Credits      *tmdbCredits     `json:"credits"`
	ExternalIDs  *tmdbExternalIDs `json:"external_ids"`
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
