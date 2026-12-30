package metadata

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/netguard"
)

const (
	defaultTMDBBaseURL              = "https://api.themoviedb.org/3"
	defaultTMDBPosterImageBaseURL   = "https://image.tmdb.org/t/p/w780"
	defaultTMDBBackdropImageBaseURL = "https://image.tmdb.org/t/p/w1280"
	defaultTMDBSearchImageBaseURL   = "https://image.tmdb.org/t/p/w342"
	defaultTMDBLanguage             = "zh-CN"
	tmdbFallbackLanguage            = "en-US"
	defaultTMDBTimeout              = 15 * time.Second
	defaultTMDBRateLimit            = 4.0 // requests per second
	defaultTMDBMaxRetries           = 3
	defaultTMDBRetryBaseDelay       = 500 * time.Millisecond
	maxTMDBRetryAfter               = 30 * time.Second

	defaultTMDBCacheTTL       = 15 * time.Minute
	maxTMDBSeasonCacheEntries = 512
	maxTMDBSearchCacheEntries = 1024
	maxTMDBIMDbCacheEntries   = 1024

	maxTMDBJSONBytes    = 2 << 20  // 2 MiB JSON API payload cap
	maxTMDBArtworkBytes = 16 << 20 // 16 MiB artwork download cap (<= maxArtworkBytes)
	maxTMDBCastCount    = 12
)

type tmdbSeasonCacheKey struct {
	seriesID  string
	seasonNum int
	lang      string
}

type tmdbCachedSeason struct {
	detail     tmdbSeasonDetail
	episodes   map[int]tmdbEpisodeDetail
	hasDetail  bool
	withExtras bool
}

type tmdbSeasonFlightKey struct {
	season     tmdbSeasonCacheKey
	withExtras bool
}

type tmdbSeasonFlight struct {
	done   chan struct{}
	result tmdbCachedSeason
	err    error
}

type tmdbSearchCacheKey struct {
	kind  string
	query string
	year  int
	lang  string
}

type tmdbCachedID struct {
	id       string
	notFound bool
}

type tmdbIMDbCacheKey struct {
	imdbID string
	lang   string
}

type tmdbCachedFind struct {
	resp     tmdbFindResponse
	notFound bool
}

// TMDBConfig configures the built-in TMDB online metadata scraper.
type TMDBConfig struct {
	// APIKey accepts either a TMDB v3 API key (sent via the api_key query
	// parameter) or a TMDB v4 Read Access Token JWT (sent via Authorization: Bearer).
	APIKey string

	// BaseURL overrides the TMDB v3 REST API endpoint.
	// Defaults to "https://api.themoviedb.org/3".
	BaseURL string

	// ImageBaseURL overrides the TMDB image CDN base URL.
	// When empty, sized TMDB CDN bases are selected per artwork slot
	// (w780 poster/thumb, w1280 backdrop, w342 search preview).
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

// TMDBScraper implements ArtworkMetadataProvider against The Movie Database
// (TMDB) v3 REST API using pure Go stdlib networking with strict SSRF dialing,
// response size, rate limit, circuit breaker, bounded retry, and timeout bounds.
type TMDBScraper struct {
	apiKey                  string
	useBearer               bool
	baseURL                 string
	imageBaseURL            string
	customImageBase         bool
	language                string
	client                  *http.Client
	netOpts                 netguard.Options
	disableArtwork          bool
	limiter                 *tokenBucket
	breaker                 *circuitBreaker
	maxRetries              int
	retryBaseDelay          time.Duration
	transientRetryBaseDelay time.Duration

	seasonCache    *boundedCache[tmdbSeasonCacheKey, tmdbCachedSeason]
	searchCache    *boundedCache[tmdbSearchCacheKey, tmdbCachedID]
	imdbCache      *boundedCache[tmdbIMDbCacheKey, tmdbCachedFind]
	seasonFlightMu sync.Mutex
	seasonFlights  map[tmdbSeasonFlightKey]*tmdbSeasonFlight
}

var (
	_ MetadataProvider        = (*TMDBScraper)(nil)
	_ ArtworkMetadataProvider = (*TMDBScraper)(nil)
)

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
	customImageBase := imageBaseURL != ""
	if !customImageBase {
		imageBaseURL = defaultTMDBPosterImageBaseURL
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
		customImageBase:         customImageBase,
		language:                language,
		client:                  client,
		netOpts:                 netOpts,
		disableArtwork:          cfg.DisableArtwork,
		limiter:                 limiter,
		breaker:                 newCircuitBreaker(cfg.BreakerFailureThreshold, cfg.BreakerCooldown, nil),
		maxRetries:              maxRetries,
		retryBaseDelay:          retryBaseDelay,
		transientRetryBaseDelay: transientRetryBaseDelay,
		seasonCache:             newBoundedCache[tmdbSeasonCacheKey, tmdbCachedSeason](maxTMDBSeasonCacheEntries, defaultTMDBCacheTTL, nil),
		searchCache:             newBoundedCache[tmdbSearchCacheKey, tmdbCachedID](maxTMDBSearchCacheEntries, defaultTMDBCacheTTL, nil),
		imdbCache:               newBoundedCache[tmdbIMDbCacheKey, tmdbCachedFind](maxTMDBIMDbCacheEntries, defaultTMDBCacheTTL, nil),
		seasonFlights:           make(map[tmdbSeasonFlightKey]*tmdbSeasonFlight),
	}, nil
}

func (s *TMDBScraper) imageBaseForSlot(slot string) string {
	if s.customImageBase {
		return s.imageBaseURL
	}
	switch slot {
	case "backdrop":
		return defaultTMDBBackdropImageBaseURL
	case "search_poster":
		return defaultTMDBSearchImageBaseURL
	default:
		return defaultTMDBPosterImageBaseURL
	}
}

// Name returns the built-in provider identifier "tmdb".
func (s *TMDBScraper) Name() string {
	return "tmdb"
}

// Search queries TMDB's search API and maps results to protocol-neutral ProviderCandidates.
func (s *TMDBScraper) Search(ctx context.Context, req ProviderSearchRequest) ([]ProviderCandidate, error) {
	if s == nil {
		return nil, errors.New("metadata: nil tmdb provider")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, errors.New("metadata: tmdb search query is required")
	}

	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = s.language
	}

	rawKind := strings.ToLower(strings.TrimSpace(req.Kind))
	var (
		endpoint    string
		defaultKind string
		params      = url.Values{}
	)
	params.Set("query", query)
	params.Set("language", lang)

	switch rawKind {
	case metacodec.KindMovie:
		endpoint = "/search/movie"
		defaultKind = metacodec.KindMovie
		if req.Year > 0 {
			params.Set("year", strconv.Itoa(req.Year))
		}
	case metacodec.KindSeries, "tv", "tvshow", "show", metacodec.KindSeason, metacodec.KindEpisode:
		endpoint = "/search/tv"
		defaultKind = metacodec.KindSeries
		if req.Year > 0 {
			params.Set("first_air_date_year", strconv.Itoa(req.Year))
		}
	case "":
		endpoint = "/search/multi"
	default:
		return nil, fmt.Errorf("tmdb: unsupported search kind %q", req.Kind)
	}

	var resp tmdbSearchResponse
	if err := s.doJSON(ctx, endpoint, params, &resp); err != nil {
		return nil, err
	}

	candidates := make([]ProviderCandidate, 0, min(len(resp.Results), maxTMDBSearchCandidates))
	for i, r := range resp.Results {
		if len(candidates) >= maxTMDBSearchCandidates {
			break
		}
		if r.ID <= 0 {
			continue
		}

		kind := defaultKind
		if kind == "" {
			switch strings.ToLower(strings.TrimSpace(r.MediaType)) {
			case "movie":
				kind = metacodec.KindMovie
			case "tv":
				kind = metacodec.KindSeries
			case "":
				if strings.TrimSpace(r.Title) != "" || strings.TrimSpace(r.ReleaseDate) != "" {
					kind = metacodec.KindMovie
				} else if strings.TrimSpace(r.Name) != "" || strings.TrimSpace(r.FirstAirDate) != "" {
					kind = metacodec.KindSeries
				} else {
					continue
				}
			default:
				// Skip non-media entities such as "person".
				continue
			}
		}

		var title, origTitle string
		var year int
		if kind == metacodec.KindSeries {
			title = strings.TrimSpace(r.Name)
			origTitle = strings.TrimSpace(r.OriginalName)
			year = parseTMDBYear(r.FirstAirDate)
		} else {
			title = strings.TrimSpace(r.Title)
			origTitle = strings.TrimSpace(r.OriginalTitle)
			year = parseTMDBYear(r.ReleaseDate)
		}
		if title == "" {
			title = origTitle
		}
		if title == "" {
			continue
		}

		var posterURL string
		if p := strings.TrimSpace(r.PosterPath); p != "" &&
			!strings.Contains(p, "://") &&
			!strings.HasPrefix(p, "//") &&
			!strings.Contains(p, "..") {
			posterURL = s.imageBaseForSlot("search_poster") + "/" + strings.TrimPrefix(p, "/")
		}

		candidates = append(candidates, ProviderCandidate{
			Provider:      s.Name(),
			ExternalID:    strconv.Itoa(r.ID),
			Title:         title,
			OriginalTitle: origTitle,
			Year:          year,
			Overview:      strings.TrimSpace(r.Overview),
			PosterURL:     posterURL,
			Kind:          kind,
			Confidence:    scoreTMDBCandidate(title, origTitle, year, query, req.Year, i),
		})
	}
	return candidates, nil
}

func scoreTMDBCandidate(title, origTitle string, year int, query string, wantYear int, rank int) float64 {
	titleMatch := strings.EqualFold(title, query) || (origTitle != "" && strings.EqualFold(origTitle, query))
	yearMatch := wantYear > 0 && year == wantYear
	switch {
	case titleMatch && yearMatch:
		return 1.0
	case titleMatch:
		return 0.85
	case yearMatch:
		return 0.70
	default:
		score := 0.60 - float64(rank)*0.03
		if score < 0.10 {
			score = 0.10
		}
		return score
	}
}

// Fetch resolves canonical metadata from TMDB without downloading artwork.
func (s *TMDBScraper) Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	doc, _, err := s.fetch(ctx, req, false)
	return doc, err
}

// FetchWithArtwork resolves and downloads canonical metadata and best-effort
// artwork from TMDB for movie, series, season, and episode items.
func (s *TMDBScraper) FetchWithArtwork(
	ctx context.Context,
	req ProviderMetadataRequest,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	return s.fetch(ctx, req, true)
}

func (s *TMDBScraper) fetch(
	ctx context.Context,
	req ProviderMetadataRequest,
	wantArtwork bool,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if s == nil {
		return metacodec.CanonicalMetadata{}, nil, errors.New("metadata: nil tmdb provider")
	}
	if err := ctx.Err(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	kind, err := normalizeTMDBKind(req.Kind)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	if extID := strings.TrimSpace(req.ExternalID); extID != "" {
		hadExternalIDs := len(req.ExternalIDs) > 0
		merged := maps.Clone(req.ExternalIDs)
		if merged == nil {
			merged = make(map[string]string, 2)
		}
		if lookupExternalID(merged, "tmdb") == "" {
			merged["tmdb"] = extID
		}
		if (!hadExternalIDs || kind == metacodec.KindSeries) && lookupExternalID(merged, "tmdb_series") == "" {
			merged["tmdb_series"] = extID
		}
		req.ExternalIDs = merged
	}

	lang := strings.TrimSpace(req.Language)
	if lang == "" {
		lang = s.language
	}

	var (
		doc     metacodec.CanonicalMetadata
		artwork map[string][]byte
	)
	switch kind {
	case metacodec.KindMovie:
		doc, artwork, err = s.fetchMovie(ctx, req, lang, wantArtwork)
	case metacodec.KindSeries:
		doc, artwork, err = s.fetchSeries(ctx, req, lang, wantArtwork)
	case metacodec.KindSeason:
		doc, artwork, err = s.fetchSeason(ctx, req, lang, wantArtwork)
	case metacodec.KindEpisode:
		doc, artwork, err = s.fetchEpisode(ctx, req, lang, wantArtwork)
	default:
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("tmdb: unsupported kind %q", req.Kind)
	}
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if err := doc.Validate(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("metadata: tmdb returned invalid canonical metadata: %w", err)
	}
	return doc, artwork, nil
}

func (s *TMDBScraper) fetchMovie(
	ctx context.Context,
	req ProviderMetadataRequest,
	lang string,
	wantArtwork bool,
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

	var artwork map[string][]byte
	if wantArtwork {
		artwork = s.collectArtwork(ctx, req, map[string]string{
			"poster":   detail.PosterPath,
			"backdrop": detail.BackdropPath,
		})
	}
	return doc, artwork, nil
}

func (s *TMDBScraper) fetchSeries(
	ctx context.Context,
	req ProviderMetadataRequest,
	lang string,
	wantArtwork bool,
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

	var artwork map[string][]byte
	if wantArtwork {
		artwork = s.collectArtwork(ctx, req, map[string]string{
			"poster":   detail.PosterPath,
			"backdrop": detail.BackdropPath,
		})
	}
	return doc, artwork, nil
}

func (s *TMDBScraper) loadSeasonDetail(
	ctx context.Context,
	seriesID string,
	seasonNum int,
	lang string,
	withExtras bool,
) (tmdbCachedSeason, error) {
	cacheKey := tmdbSeasonCacheKey{
		seriesID:  seriesID,
		seasonNum: seasonNum,
		lang:      strings.ToLower(strings.TrimSpace(lang)),
	}
	if cached, ok := s.seasonCache.Get(cacheKey); ok {
		if !cached.hasDetail || !withExtras || cached.withExtras {
			return cached, nil
		}
	}

	flightKey := tmdbSeasonFlightKey{season: cacheKey, withExtras: withExtras}
	for {
		if err := ctx.Err(); err != nil {
			return tmdbCachedSeason{}, err
		}
		s.seasonFlightMu.Lock()
		if s.seasonFlights == nil {
			s.seasonFlights = make(map[tmdbSeasonFlightKey]*tmdbSeasonFlight)
		}
		if existing, active := s.seasonFlights[flightKey]; active {
			s.seasonFlightMu.Unlock()
			select {
			case <-existing.done:
				if errors.Is(existing.err, context.Canceled) && ctx.Err() == nil {
					continue
				}
				return existing.result, existing.err
			case <-ctx.Done():
				return tmdbCachedSeason{}, ctx.Err()
			}
		}
		flight := &tmdbSeasonFlight{done: make(chan struct{})}
		s.seasonFlights[flightKey] = flight
		s.seasonFlightMu.Unlock()

		res, err := s.fetchSeasonDetailUncached(ctx, seriesID, seasonNum, lang, withExtras, cacheKey)
		flight.result = res
		flight.err = err
		close(flight.done)

		s.seasonFlightMu.Lock()
		if s.seasonFlights[flightKey] == flight {
			delete(s.seasonFlights, flightKey)
		}
		s.seasonFlightMu.Unlock()
		return res, err
	}
}

func (s *TMDBScraper) fetchSeasonDetailUncached(
	ctx context.Context,
	seriesID string,
	seasonNum int,
	lang string,
	withExtras bool,
	cacheKey tmdbSeasonCacheKey,
) (tmdbCachedSeason, error) {
	endpoint := fmt.Sprintf("/tv/%s/season/%d", url.PathEscape(seriesID), seasonNum)
	params := url.Values{}
	params.Set("language", lang)
	if withExtras {
		params.Set("append_to_response", "credits,external_ids")
	}

	var detail tmdbSeasonDetail
	if err := s.doJSON(ctx, endpoint, params, &detail); err != nil {
		if errors.Is(err, ErrNotFound) {
			miss := tmdbCachedSeason{hasDetail: false}
			s.seasonCache.Put(cacheKey, miss)
			return miss, nil
		}
		return tmdbCachedSeason{}, err
	}

	var epMap map[int]tmdbEpisodeDetail
	if len(detail.Episodes) > 0 {
		epMap = make(map[int]tmdbEpisodeDetail, len(detail.Episodes))
		for _, ep := range detail.Episodes {
			if ep.EpisodeNumber > 0 {
				epMap[ep.EpisodeNumber] = ep
			}
		}
	}
	res := tmdbCachedSeason{
		detail:     detail,
		episodes:   epMap,
		hasDetail:  true,
		withExtras: withExtras,
	}
	// Do not downgrade an already-cached full season response with a fallback-only fetch.
	if existing, ok := s.seasonCache.Get(cacheKey); !ok || !existing.hasDetail || !existing.withExtras || withExtras {
		s.seasonCache.Put(cacheKey, res)
	}
	return res, nil
}

func (s *TMDBScraper) fetchSeason(
	ctx context.Context,
	req ProviderMetadataRequest,
	lang string,
	wantArtwork bool,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if req.SeasonNumber < 0 {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: tmdb season_number must be non-negative", ErrInvalidScrapeTarget)
	}

	seriesID, seasonNum, err := s.resolveSeasonTarget(ctx, req, lang)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	cached, err := s.loadSeasonDetail(ctx, seriesID, seasonNum, lang, true)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if !cached.hasDetail {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: tmdb /tv/%s/season/%d returned HTTP 404", ErrNotFound, url.PathEscape(seriesID), seasonNum)
	}
	detail := cached.detail

	title := strings.TrimSpace(detail.Name)
	overview := strings.TrimSpace(detail.Overview)

	if overview == "" && !isEnglishLanguage(lang) {
		if fb, fbErr := s.loadSeasonDetail(ctx, seriesID, seasonNum, tmdbFallbackLanguage, false); fbErr == nil && fb.hasDetail {
			if overview == "" {
				overview = strings.TrimSpace(fb.detail.Overview)
			}
			if title == "" {
				title = strings.TrimSpace(fb.detail.Name)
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

	var artwork map[string][]byte
	if wantArtwork {
		artwork = s.collectArtwork(ctx, req, map[string]string{
			"poster": detail.PosterPath,
		})
	}
	return doc, artwork, nil
}

func (s *TMDBScraper) fetchEpisode(
	ctx context.Context,
	req ProviderMetadataRequest,
	lang string,
	wantArtwork bool,
) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if req.SeasonNumber < 0 {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: tmdb season_number must be non-negative", ErrInvalidScrapeTarget)
	}
	if req.EpisodeNumber <= 0 && lookupExternalID(req.ExternalIDs, "imdb") == "" {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: tmdb episode_number must be positive", ErrInvalidScrapeTarget)
	}

	seriesID, seasonNum, episodeNum, err := s.resolveEpisodeTarget(ctx, req, lang)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if episodeNum <= 0 {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("%w: tmdb episode_number must be positive", ErrInvalidScrapeTarget)
	}

	var (
		detail     tmdbEpisodeDetail
		fromSeason bool
	)
	cachedSeason, err := s.loadSeasonDetail(ctx, seriesID, seasonNum, lang, true)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if cachedSeason.hasDetail {
		if ep, ok := cachedSeason.episodes[episodeNum]; ok {
			detail = ep
			fromSeason = true
		}
	}

	endpoint := fmt.Sprintf("/tv/%s/season/%d/episode/%d", url.PathEscape(seriesID), seasonNum, episodeNum)
	if !fromSeason {
		params := url.Values{}
		params.Set("language", lang)
		params.Set("append_to_response", "credits,external_ids")
		if err := s.doJSON(ctx, endpoint, params, &detail); err != nil {
			return metacodec.CanonicalMetadata{}, nil, err
		}
	}

	title := strings.TrimSpace(detail.Name)
	overview := strings.TrimSpace(detail.Overview)

	if overview == "" && !isEnglishLanguage(lang) {
		if fromSeason {
			if fbSeason, fbErr := s.loadSeasonDetail(ctx, seriesID, seasonNum, tmdbFallbackLanguage, false); fbErr == nil && fbSeason.hasDetail {
				if fbEp, ok := fbSeason.episodes[episodeNum]; ok {
					if overview == "" {
						overview = strings.TrimSpace(fbEp.Overview)
					}
					if title == "" {
						title = strings.TrimSpace(fbEp.Name)
					}
				}
			}
		} else {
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

	var artwork map[string][]byte
	if wantArtwork {
		artwork = s.collectArtwork(ctx, req, map[string]string{
			"thumb": detail.StillPath,
		})
	}
	return doc, artwork, nil
}

func (s *TMDBScraper) resolveMovieID(ctx context.Context, req ProviderMetadataRequest, lang string) (string, error) {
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

	return s.searchMovieID(ctx, req.Title, req.Year, lang)
}

func (s *TMDBScraper) searchMovieID(ctx context.Context, rawTitle string, year int, lang string) (string, error) {
	title := strings.TrimSpace(rawTitle)
	if title == "" {
		return "", fmt.Errorf("%w: tmdb movie scrape requires tmdb id, imdb id, or title", ErrNotFound)
	}

	cacheKey := tmdbSearchCacheKey{
		kind:  metacodec.KindMovie,
		query: strings.ToLower(title),
		year:  year,
		lang:  strings.ToLower(strings.TrimSpace(lang)),
	}
	if cached, ok := s.searchCache.Get(cacheKey); ok {
		if cached.notFound {
			return "", fmt.Errorf("%w: tmdb movie search %q returned no results", ErrNotFound, title)
		}
		return cached.id, nil
	}

	params := url.Values{}
	params.Set("query", title)
	params.Set("language", lang)
	if year > 0 {
		params.Set("year", strconv.Itoa(year))
	}

	var resp tmdbSearchResponse
	if err := s.doJSON(ctx, "/search/movie", params, &resp); err != nil {
		if errors.Is(err, ErrNotFound) {
			s.searchCache.Put(cacheKey, tmdbCachedID{notFound: true})
		}
		return "", err
	}
	best, ok := pickBestTMDBSearchResult(resp.Results, title, year)
	if !ok || best.ID <= 0 {
		s.searchCache.Put(cacheKey, tmdbCachedID{notFound: true})
		return "", fmt.Errorf("%w: tmdb movie search %q returned no results", ErrNotFound, title)
	}
	id := strconv.Itoa(best.ID)
	s.searchCache.Put(cacheKey, tmdbCachedID{id: id})
	return id, nil
}

func (s *TMDBScraper) resolveSeriesID(ctx context.Context, req ProviderMetadataRequest, lang string) (string, error) {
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

	return s.searchTVSeriesID(ctx, req.Title, req.Year, lang)
}

func (s *TMDBScraper) resolveSeasonTarget(
	ctx context.Context,
	req ProviderMetadataRequest,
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

	seriesID, err = s.searchTVSeriesID(ctx, req.Title, req.Year, lang)
	if err != nil {
		return "", 0, err
	}
	return seriesID, seasonNum, nil
}

func (s *TMDBScraper) resolveEpisodeTarget(
	ctx context.Context,
	req ProviderMetadataRequest,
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

	seriesID, err = s.searchTVSeriesID(ctx, req.Title, req.Year, lang)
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

	cacheKey := tmdbSearchCacheKey{
		kind:  metacodec.KindSeries,
		query: strings.ToLower(title),
		year:  year,
		lang:  strings.ToLower(strings.TrimSpace(lang)),
	}
	if cached, ok := s.searchCache.Get(cacheKey); ok {
		if cached.notFound {
			return "", fmt.Errorf("%w: tmdb tv search %q returned no results", ErrNotFound, title)
		}
		return cached.id, nil
	}

	params := url.Values{}
	params.Set("query", title)
	params.Set("language", lang)
	if year > 0 {
		params.Set("first_air_date_year", strconv.Itoa(year))
	}

	var resp tmdbSearchResponse
	if err := s.doJSON(ctx, "/search/tv", params, &resp); err != nil {
		if errors.Is(err, ErrNotFound) {
			s.searchCache.Put(cacheKey, tmdbCachedID{notFound: true})
		}
		return "", err
	}
	best, ok := pickBestTMDBSearchResult(resp.Results, title, year)
	if !ok || best.ID <= 0 {
		s.searchCache.Put(cacheKey, tmdbCachedID{notFound: true})
		return "", fmt.Errorf("%w: tmdb tv search %q returned no results", ErrNotFound, title)
	}
	id := strconv.Itoa(best.ID)
	s.searchCache.Put(cacheKey, tmdbCachedID{id: id})
	return id, nil
}

func (s *TMDBScraper) findByIMDb(ctx context.Context, imdbID, lang string) (tmdbFindResponse, error) {
	cacheKey := tmdbIMDbCacheKey{
		imdbID: strings.ToLower(strings.TrimSpace(imdbID)),
		lang:   strings.ToLower(strings.TrimSpace(lang)),
	}
	if cached, ok := s.imdbCache.Get(cacheKey); ok {
		if cached.notFound {
			return tmdbFindResponse{}, fmt.Errorf("%w: tmdb /find/%s returned HTTP 404", ErrNotFound, url.PathEscape(imdbID))
		}
		return cached.resp, nil
	}

	endpoint := "/find/" + url.PathEscape(imdbID)
	params := url.Values{}
	params.Set("external_source", "imdb_id")
	if lang != "" {
		params.Set("language", lang)
	}
	var resp tmdbFindResponse
	if err := s.doJSON(ctx, endpoint, params, &resp); err != nil {
		if errors.Is(err, ErrNotFound) {
			s.imdbCache.Put(cacheKey, tmdbCachedFind{notFound: true})
		}
		return tmdbFindResponse{}, err
	}
	s.imdbCache.Put(cacheKey, tmdbCachedFind{resp: resp})
	return resp, nil
}
