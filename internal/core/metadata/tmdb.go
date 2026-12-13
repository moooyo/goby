package metadata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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
