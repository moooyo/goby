package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/netguard"
)

const (
	defaultHTTPProviderTimeout  = 10 * time.Second
	maxHTTPProviderJSONBytes    = 2 << 20  // 2 MiB JSON response cap
	maxHTTPProviderArtworkBytes = 16 << 20 // 16 MiB artwork download cap (<= maxArtworkBytes)
	maxTMDBSearchCandidates     = 20
)

var (
	// ErrUnknownProvider is returned when a requested metadata provider is not registered.
	ErrUnknownProvider = errors.New("metadata: unknown provider")
)

// ProviderSearchRequest supplies protocol-neutral search criteria to a metadata provider.
type ProviderSearchRequest struct {
	Query       string            `json:"query"`
	Kind        string            `json:"kind,omitempty"`
	Year        int               `json:"year,omitempty"`
	Language    string            `json:"language,omitempty"`
	ExternalIDs map[string]string `json:"external_ids,omitempty"`
}

// ProviderCandidate describes one candidate match returned by a metadata provider search.
type ProviderCandidate struct {
	Provider      string  `json:"provider"`
	ExternalID    string  `json:"external_id"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title,omitempty"`
	Year          int     `json:"year,omitempty"`
	Overview      string  `json:"overview,omitempty"`
	PosterURL     string  `json:"poster_url,omitempty"`
	Kind          string  `json:"kind,omitempty"`
	Confidence    float64 `json:"confidence,omitempty"`
}

// ProviderMetadataRequest requests a full canonical goby.meta.v1 document for a
// specific external identifier from a metadata provider.
type ProviderMetadataRequest struct {
	ExternalID string `json:"external_id"`
	Kind       string `json:"kind,omitempty"`
	Title      string `json:"title,omitempty"`
	Year       int    `json:"year,omitempty"`
	Language   string `json:"language,omitempty"`
}

// ProviderSubtitleSearchRequest carries protocol-neutral hints to an external
// subtitle provider.
type ProviderSubtitleSearchRequest struct {
	Title       string            `json:"title,omitempty"`
	Year        int               `json:"year,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Season      int               `json:"season,omitempty"`
	Episode     int               `json:"episode,omitempty"`
	Language    string            `json:"language,omitempty"`
	ExternalIDs map[string]string `json:"external_ids,omitempty"`
}

// ProviderSubtitleResult describes a downloadable subtitle candidate returned
// by an external subtitle provider.
type ProviderSubtitleResult struct {
	Provider        string `json:"provider"`
	ID              string `json:"id"`
	Language        string `json:"language"`
	Format          string `json:"format"`
	DownloadURL     string `json:"download_url"`
	Title           string `json:"title,omitempty"`
	HearingImpaired bool   `json:"hearing_impaired,omitempty"`
}

// MetadataProvider abstracts built-in and out-of-process metadata search and
// canonical metadata retrieval.
type MetadataProvider interface {
	Name() string
	Search(ctx context.Context, req ProviderSearchRequest) ([]ProviderCandidate, error)
	Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error)
}

// ArtworkMetadataProvider is an optional extension of MetadataProvider for
// providers that also return raw artwork bytes (keyed by artwork slot such as
// "poster", "backdrop", "still") alongside canonical metadata.
type ArtworkMetadataProvider interface {
	MetadataProvider
	FetchWithArtwork(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, map[string][]byte, error)
}

// SubtitleProvider abstracts out-of-process subtitle candidate discovery.
type SubtitleProvider interface {
	Name() string
	SearchSubtitles(ctx context.Context, req ProviderSubtitleSearchRequest) ([]ProviderSubtitleResult, error)
}

// HTTPProviderConfig configures an out-of-process HTTP/JSON provider speaking
// Goby's /v1/search, /v1/metadata, and /v1/subtitles/search protocol.
type HTTPProviderConfig struct {
	Name                    string
	BaseURL                 string
	Token                   string
	Timeout                 time.Duration
	HTTPClient              *http.Client
	AllowLoopback           bool
	MaxRetries              int           // 0 defaults to 2 transient retries; negative disables retries
	RetryBaseDelay          time.Duration // 0 defaults to 100ms
	BreakerFailureThreshold int           // 0 defaults to 5 consecutive transient failures
	BreakerCooldown         time.Duration // 0 defaults to 30s
}

// HTTPProvider invokes an out-of-process metadata and subtitle provider over
// pure Go stdlib net/http with strict SSRF dialing, scheme, timeout, circuit
// breaker, bounded transient retry, and 2 MiB JSON body caps.
type HTTPProvider struct {
	name           string
	baseURL        string
	token          string
	client         *http.Client
	netOpts        netguard.Options
	breaker        *circuitBreaker
	maxRetries     int
	retryBaseDelay time.Duration
}

var (
	_ MetadataProvider        = (*HTTPProvider)(nil)
	_ ArtworkMetadataProvider = (*HTTPProvider)(nil)
	_ SubtitleProvider        = (*HTTPProvider)(nil)
)

// NewHTTPProvider validates cfg and constructs an HTTPProvider.
func NewHTTPProvider(cfg HTTPProviderConfig) (*HTTPProvider, error) {
	name, err := normalizeProviderName(cfg.Name)
	if err != nil {
		return nil, err
	}
	baseURL, err := validateProviderBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("metadata: provider %q: %w", name, err)
	}
	allowLoopback := cfg.AllowLoopback || netguard.IsLoopbackURL(baseURL)
	netOpts := netguard.Options{
		AllowLoopback: allowLoopback,
		AllowPrivate:  false,
	}
	if err := netguard.ValidateURL(baseURL, netOpts); err != nil {
		return nil, fmt.Errorf("metadata: provider %q: %w", name, err)
	}
	token := strings.TrimSpace(cfg.Token)
	if strings.ContainsAny(token, "\x00\r\n") {
		return nil, fmt.Errorf("metadata: provider %q: token contains control characters", name)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPProviderTimeout
	}
	client := cfg.HTTPClient
	if client == nil {
		client = netguard.NewSafeHTTPClient(timeout, netOpts)
	} else if client.CheckRedirect == nil {
		cp := *client
		cp.CheckRedirect = netguard.DisableRedirects
		client = &cp
	}

	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = defaultTransientMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}
	retryBaseDelay := cfg.RetryBaseDelay
	if retryBaseDelay <= 0 {
		retryBaseDelay = defaultTransientRetryBaseDelay
	}

	return &HTTPProvider{
		name:           name,
		baseURL:        baseURL,
		token:          token,
		client:         client,
		netOpts:        netOpts,
		breaker:        newCircuitBreaker(cfg.BreakerFailureThreshold, cfg.BreakerCooldown, nil),
		maxRetries:     maxRetries,
		retryBaseDelay: retryBaseDelay,
	}, nil
}

// Name returns the normalized provider identifier.
func (p *HTTPProvider) Name() string {
	return p.name
}

// BaseURL returns the validated base URL without a trailing slash.
func (p *HTTPProvider) BaseURL() string {
	return p.baseURL
}

type httpProviderSearchResponse struct {
	Candidates []ProviderCandidate `json:"candidates"`
}

type httpProviderSubtitleResponse struct {
	Results []ProviderSubtitleResult `json:"results"`
}

// Search queries POST <baseURL>/v1/search for candidate metadata matches.
func (p *HTTPProvider) Search(ctx context.Context, req ProviderSearchRequest) ([]ProviderCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var resp httpProviderSearchResponse
	if err := p.doPostJSON(ctx, "/v1/search", req, &resp); err != nil {
		return nil, err
	}
	if len(resp.Candidates) == 0 {
		return []ProviderCandidate{}, nil
	}
	out := make([]ProviderCandidate, len(resp.Candidates))
	for i, c := range resp.Candidates {
		if strings.TrimSpace(c.Provider) == "" {
			c.Provider = p.name
		}
		c.PosterURL = sanitizeExternalHTTPURL(c.PosterURL, p.netOpts)
		out[i] = c
	}
	return out, nil
}

type httpProviderMetadataResponse struct {
	metacodec.CanonicalMetadata
	ArtworkURLs map[string]string `json:"artwork_urls,omitempty"`
}

// Fetch retrieves and strictly validates a goby.meta.v1 document via
// POST <baseURL>/v1/metadata.
func (p *HTTPProvider) Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	resp, err := p.fetchMetadataResponse(ctx, req)
	if err != nil {
		return metacodec.CanonicalMetadata{}, err
	}
	return resp.CanonicalMetadata, nil
}

// FetchWithArtwork retrieves a validated goby.meta.v1 document via
// POST <baseURL>/v1/metadata and downloads any valid external HTTP(S) artwork
// URLs returned in artwork or artwork_urls without following redirects.
func (p *HTTPProvider) FetchWithArtwork(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	resp, err := p.fetchMetadataResponse(ctx, req)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}

	candidates := make(map[string]string, len(resp.Artwork)+len(resp.ArtworkURLs))
	for slot, rawURL := range resp.Artwork {
		if norm := strings.ToLower(strings.TrimSpace(slot)); norm != "" {
			candidates[norm] = rawURL
		}
	}
	for slot, rawURL := range resp.ArtworkURLs {
		if norm := strings.ToLower(strings.TrimSpace(slot)); norm != "" {
			candidates[norm] = rawURL
		}
	}

	var artwork map[string][]byte
	for _, slot := range sortedMapKeys(candidates) {
		if err := ctx.Err(); err != nil {
			return metacodec.CanonicalMetadata{}, nil, err
		}
		data, ok := p.downloadArtwork(ctx, candidates[slot])
		if !ok {
			continue
		}
		if artwork == nil {
			artwork = make(map[string][]byte, len(candidates))
		}
		artwork[slot] = data
	}

	doc := resp.CanonicalMetadata
	doc.Artwork = nil
	return doc, artwork, nil
}

func (p *HTTPProvider) fetchMetadataResponse(ctx context.Context, req ProviderMetadataRequest) (httpProviderMetadataResponse, error) {
	if err := ctx.Err(); err != nil {
		return httpProviderMetadataResponse{}, err
	}
	if strings.TrimSpace(req.ExternalID) == "" {
		return httpProviderMetadataResponse{}, fmt.Errorf("metadata: provider %q: external_id is required", p.name)
	}
	var resp httpProviderMetadataResponse
	if err := p.doPostJSON(ctx, "/v1/metadata", req, &resp); err != nil {
		return httpProviderMetadataResponse{}, err
	}
	if err := resp.CanonicalMetadata.Validate(); err != nil {
		return httpProviderMetadataResponse{}, fmt.Errorf("metadata: provider %q returned invalid canonical metadata: %w", p.name, err)
	}
	return resp, nil
}

func (p *HTTPProvider) downloadArtwork(ctx context.Context, rawURL string) ([]byte, bool) {
	cleanURL := sanitizeExternalHTTPURL(rawURL, p.netOpts)
	if cleanURL == "" {
		return nil, false
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, cleanURL, nil)
	if err != nil {
		return nil, false
	}
	client := p.client
	if client == nil {
		client = netguard.NewSafeHTTPClient(defaultHTTPProviderTimeout, p.netOpts)
	}
	noRedirectClient := *client
	noRedirectClient.CheckRedirect = netguard.DisableRedirects
	resp, err := noRedirectClient.Do(httpReq)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPProviderArtworkBytes+1))
	if err != nil || int64(len(data)) > maxHTTPProviderArtworkBytes {
		return nil, false
	}
	if _, err := DetectImageFormat(data); err != nil {
		return nil, false
	}
	return data, true
}

// SearchSubtitles queries POST <baseURL>/v1/subtitles/search for subtitle matches.
func (p *HTTPProvider) SearchSubtitles(ctx context.Context, req ProviderSubtitleSearchRequest) ([]ProviderSubtitleResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var resp httpProviderSubtitleResponse
	if err := p.doPostJSON(ctx, "/v1/subtitles/search", req, &resp); err != nil {
		return nil, err
	}
	if len(resp.Results) == 0 {
		return []ProviderSubtitleResult{}, nil
	}
	out := make([]ProviderSubtitleResult, len(resp.Results))
	for i, r := range resp.Results {
		if strings.TrimSpace(r.Provider) == "" {
			r.Provider = p.name
		}
		r.DownloadURL = sanitizeExternalHTTPURL(r.DownloadURL, p.netOpts)
		out[i] = r
	}
	return out, nil
}

func (p *HTTPProvider) doPostJSON(ctx context.Context, endpoint string, reqBody any, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.breaker.Allow(); err != nil {
		return fmt.Errorf("metadata: provider %q %s: %w", p.name, endpoint, err)
	}
	recorded := false
	defer func() {
		if !recorded {
			p.breaker.ReleaseProbe()
		}
	}()

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return fmt.Errorf("metadata: provider %q %s: encode request: %w", p.name, endpoint, err)
	}

	for attempt := 0; ; attempt++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+endpoint, bytes.NewReader(payload))
		if err != nil {
			return p.sanitizeError(endpoint, err)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")
		if p.token != "" {
			httpReq.Header.Set("Authorization", "Bearer "+p.token)
		}

		resp, err := p.client.Do(httpReq)
		if err != nil {
			if !isTransientTransportError(err) {
				return p.sanitizeError(endpoint, err)
			}
			if ctx.Err() == nil && attempt < p.maxRetries {
				if sleepErr := sleepContext(ctx, jitteredBackoff(p.retryBaseDelay, attempt)); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						p.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			p.breaker.RecordFailure()
			recorded = true
			return p.sanitizeError(endpoint, err)
		}

		status := resp.StatusCode
		if isTransientHTTPStatus(status) {
			retryAfterHeader := resp.Header.Get("Retry-After")
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if attempt < p.maxRetries {
				delay := jitteredBackoff(p.retryBaseDelay, attempt)
				if status == http.StatusTooManyRequests {
					if ra, ok := parseRetryAfter(retryAfterHeader, time.Now(), maxTransientRetryDelay); ok {
						delay = ra
					}
				}
				if sleepErr := sleepContext(ctx, delay); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						p.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			p.breaker.RecordFailure()
			recorded = true
			return fmt.Errorf("metadata: provider %q %s returned HTTP %d", p.name, endpoint, status)
		}

		if status < 200 || status >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if isDeterministicClientHTTPStatus(status) {
				p.breaker.RecordSuccess()
				recorded = true
			}
			switch status {
			case http.StatusNotFound:
				return fmt.Errorf("%w: provider %q %s returned HTTP 404", ErrNotFound, p.name, endpoint)
			case http.StatusUnauthorized, http.StatusForbidden:
				return fmt.Errorf("metadata: provider %q %s unauthorized (HTTP %d)", p.name, endpoint, status)
			default:
				return fmt.Errorf("metadata: provider %q %s returned HTTP %d", p.name, endpoint, status)
			}
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHTTPProviderJSONBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			if !isTransientTransportError(readErr) {
				return p.sanitizeError(endpoint, readErr)
			}
			if ctx.Err() == nil && attempt < p.maxRetries {
				if sleepErr := sleepContext(ctx, jitteredBackoff(p.retryBaseDelay, attempt)); sleepErr != nil {
					if errors.Is(sleepErr, context.DeadlineExceeded) {
						p.breaker.RecordFailure()
						recorded = true
					}
					return sleepErr
				}
				continue
			}
			p.breaker.RecordFailure()
			recorded = true
			return p.sanitizeError(endpoint, readErr)
		}

		p.breaker.RecordSuccess()
		recorded = true

		if int64(len(body)) > maxHTTPProviderJSONBytes {
			return fmt.Errorf("%w: provider %q %s response exceeds %d byte limit", metacodec.ErrPayloadTooLarge, p.name, endpoint, maxHTTPProviderJSONBytes)
		}
		if len(bytes.TrimSpace(body)) == 0 {
			return fmt.Errorf("%w: provider %q %s returned empty body", metacodec.ErrEmptyPayload, p.name, endpoint)
		}
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("metadata: provider %q %s: decode json: %w", p.name, endpoint, err)
		}
		return nil
	}
}

func sanitizeExternalHTTPURL(raw string, opts netguard.Options) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return ""
	}
	if err := netguard.ValidateURL(raw, opts); err != nil {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.String()
}

func (p *HTTPProvider) sanitizeError(endpoint string, err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	for errors.As(err, &urlErr) && urlErr.Err != nil {
		err = urlErr.Err
	}
	if p.token != "" && strings.Contains(err.Error(), p.token) {
		redacted := strings.ReplaceAll(err.Error(), p.token, "[REDACTED]")
		return fmt.Errorf("metadata: provider %q %s: %s", p.name, endpoint, redacted)
	}
	return fmt.Errorf("metadata: provider %q %s: %w", p.name, endpoint, err)
}

// ParseProviderSpecs parses a comma-separated GOBY_METADATA_PROVIDERS string
// where each entry has the form "name=https://host:port" or
// "name=https://host:port|token".
func ParseProviderSpecs(raw string) ([]HTTPProviderConfig, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	parts := strings.Split(trimmed, ",")
	specs := make([]HTTPProviderConfig, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))

	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			return nil, errors.New("metadata: empty entry in provider specs")
		}
		rawName, rest, ok := strings.Cut(entry, "=")
		if !ok {
			return nil, fmt.Errorf("metadata: invalid provider spec %q (expected name=url[|token])", entry)
		}
		name, err := normalizeProviderName(rawName)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("metadata: duplicate provider name %q", name)
		}

		rawURL, rawToken, hasToken := strings.Cut(rest, "|")
		baseURL, err := validateProviderBaseURL(rawURL)
		if err != nil {
			return nil, fmt.Errorf("metadata: provider %q: %w", name, err)
		}
		token := strings.TrimSpace(rawToken)
		if hasToken && token == "" {
			return nil, fmt.Errorf("metadata: provider %q: empty token after '|'", name)
		}
		if strings.ContainsAny(token, "\x00\r\n") {
			return nil, fmt.Errorf("metadata: provider %q: token contains control characters", name)
		}

		seen[name] = struct{}{}
		specs = append(specs, HTTPProviderConfig{
			Name:    name,
			BaseURL: baseURL,
			Token:   token,
		})
	}
	return specs, nil
}

func normalizeProviderName(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" {
		return "", errors.New("metadata: provider name is required")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		valid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !valid {
			return "", fmt.Errorf("metadata: invalid provider name %q", raw)
		}
	}
	return name, nil
}

func validateProviderBaseURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("base url is required")
	}
	if strings.ContainsAny(s, "\x00\r\n") {
		return "", errors.New("base url contains control characters")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid base url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported url scheme %q (must be http or https)", u.Scheme)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", errors.New("base url must include a host")
	}
	u.Scheme = scheme
	u.RawQuery = ""
	u.Fragment = ""
	normalized := strings.TrimRight(u.String(), "/")
	if err := netguard.ValidateURL(normalized, netguard.Options{
		AllowLoopback: netguard.IsLoopbackURL(normalized),
		AllowPrivate:  false,
	}); err != nil {
		return "", err
	}
	return normalized, nil
}

// TMDBProviderAdapter adapts the built-in *TMDBScraper to implement the
// protocol-neutral MetadataProvider interface for search and re-identification.
type TMDBProviderAdapter struct {
	scraper *TMDBScraper
}

var (
	_ MetadataProvider        = (*TMDBProviderAdapter)(nil)
	_ ArtworkMetadataProvider = (*TMDBProviderAdapter)(nil)
)

// NewTMDBProviderAdapter wraps scraper as a MetadataProvider.
func NewTMDBProviderAdapter(scraper *TMDBScraper) *TMDBProviderAdapter {
	return &TMDBProviderAdapter{scraper: scraper}
}

// Name returns "tmdb".
func (a *TMDBProviderAdapter) Name() string {
	if a == nil || a.scraper == nil {
		return "tmdb"
	}
	return a.scraper.Name()
}

// Search queries TMDB's search API and maps results to protocol-neutral ProviderCandidates.
func (a *TMDBProviderAdapter) Search(ctx context.Context, req ProviderSearchRequest) ([]ProviderCandidate, error) {
	if a == nil || a.scraper == nil {
		return nil, errors.New("metadata: nil tmdb scraper")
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
		lang = a.scraper.language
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
	if err := a.scraper.doJSON(ctx, endpoint, params, &resp); err != nil {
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
			posterURL = a.scraper.imageBaseURL + "/" + strings.TrimPrefix(p, "/")
		}

		candidates = append(candidates, ProviderCandidate{
			Provider:      a.Name(),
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

// Fetch retrieves a validated CanonicalMetadata document from TMDB for req.ExternalID.
func (a *TMDBProviderAdapter) Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	doc, _, err := a.FetchWithArtwork(ctx, req)
	return doc, err
}

// FetchWithArtwork retrieves a validated CanonicalMetadata document and any
// downloaded raw artwork bytes from TMDB for req.ExternalID.
func (a *TMDBProviderAdapter) FetchWithArtwork(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if a == nil || a.scraper == nil {
		return metacodec.CanonicalMetadata{}, nil, errors.New("metadata: nil tmdb scraper")
	}
	if err := ctx.Err(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	extID := strings.TrimSpace(req.ExternalID)
	if extID == "" {
		return metacodec.CanonicalMetadata{}, nil, errors.New("metadata: tmdb external_id is required")
	}

	scrapeReq := ScrapeRequest{
		Kind:        req.Kind,
		Title:       req.Title,
		ReleaseYear: req.Year,
		Language:    req.Language,
		ExternalIDs: map[string]string{
			"tmdb":        extID,
			"tmdb_series": extID,
		},
	}
	doc, artwork, err := a.scraper.Fetch(ctx, scrapeReq)
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	if err := doc.Validate(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("metadata: tmdb returned invalid canonical metadata: %w", err)
	}
	return doc, artwork, nil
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

// providerBridge is implemented by built-in scrapers (such as *TMDBScraper)
// that expose a dedicated MetadataProvider adapter with search support.
type providerBridge interface {
	asMetadataProvider() MetadataProvider
}

// searchableProvider is an optional internal capability check allowing
// SearchProviders fan-out to skip fetch-only bridged scrapers.
type searchableProvider interface {
	supportsSearch() bool
}

func isSearchableProvider(p MetadataProvider) bool {
	if p == nil {
		return false
	}
	if sp, ok := p.(searchableProvider); ok {
		return sp.supportsSearch()
	}
	return true
}

func bridgeScraperToProvider(sc Scraper) MetadataProvider {
	if sc == nil {
		return nil
	}
	if b, ok := sc.(providerBridge); ok {
		return b.asMetadataProvider()
	}
	return &scraperProviderAdapter{scraper: sc}
}

// scraperProviderAdapter bridges any generic Scraper into the unified
// ArtworkMetadataProvider pipeline for re-identification by external ID.
type scraperProviderAdapter struct {
	scraper Scraper
}

var (
	_ MetadataProvider        = (*scraperProviderAdapter)(nil)
	_ ArtworkMetadataProvider = (*scraperProviderAdapter)(nil)
	_ searchableProvider      = (*scraperProviderAdapter)(nil)
)

func (a *scraperProviderAdapter) Name() string {
	if a == nil || a.scraper == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(a.scraper.Name()))
}

func (a *scraperProviderAdapter) supportsSearch() bool {
	return false
}

func (a *scraperProviderAdapter) Search(ctx context.Context, _ ProviderSearchRequest) ([]ProviderCandidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []ProviderCandidate{}, nil
}

func (a *scraperProviderAdapter) Fetch(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, error) {
	doc, _, err := a.FetchWithArtwork(ctx, req)
	return doc, err
}

func (a *scraperProviderAdapter) FetchWithArtwork(ctx context.Context, req ProviderMetadataRequest) (metacodec.CanonicalMetadata, map[string][]byte, error) {
	if a == nil || a.scraper == nil {
		return metacodec.CanonicalMetadata{}, nil, errors.New("metadata: nil scraper")
	}
	if err := ctx.Err(); err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	extID := strings.TrimSpace(req.ExternalID)
	if extID == "" {
		return metacodec.CanonicalMetadata{}, nil, fmt.Errorf("metadata: provider %q: external_id is required", a.Name())
	}
	doc, artwork, err := a.scraper.Fetch(ctx, ScrapeRequest{
		Kind:        req.Kind,
		Title:       req.Title,
		ReleaseYear: req.Year,
		Language:    req.Language,
		ExternalIDs: map[string]string{
			a.Name(): extID,
		},
	})
	if err != nil {
		return metacodec.CanonicalMetadata{}, nil, err
	}
	return doc, artwork, nil
}

