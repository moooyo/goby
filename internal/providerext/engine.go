package providerext

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/literaldial"
)

const (
	// MaxResponseBytes caps every external provider JSON response body (4 MiB).
	MaxResponseBytes = 4 << 20

	maxConcurrent       = 4
	maxSameHostRedirect = 2
	defaultHTTPTimeout  = 30 * time.Second
	dialBudget          = 10 * time.Second
	maxQueryInputLength = 512
	maxIDInputLength    = 256
	maxLangInputLength  = 32
	maxAssetURLLength   = 4096
)

var (
	// ErrInvalidInput indicates invalid caller search or detail parameters.
	ErrInvalidInput = errors.New("invalid provider request input")

	// ErrEndpointNotConfigured indicates the manifest does not define the requested endpoint.
	ErrEndpointNotConfigured = errors.New("provider endpoint is not configured")

	// ErrUnavailable indicates network, DNS, SSRF policy, or upstream HTTP failure.
	ErrUnavailable = errors.New("provider is unavailable")

	// ErrNotFound indicates the upstream provider returned HTTP 404 or no detail object.
	ErrNotFound = errors.New("provider resource not found")

	// ErrUnauthorized indicates the upstream provider rejected credentials (HTTP 401/403).
	ErrUnauthorized = errors.New("provider credentials rejected")

	// ErrRateLimited indicates the upstream provider returned HTTP 429.
	ErrRateLimited = errors.New("provider rate limit exceeded")

	// ErrResponseTooLarge indicates the upstream response exceeded MaxResponseBytes.
	ErrResponseTooLarge = errors.New("provider response exceeds size limit")
)

var globalSlots = make(chan struct{}, maxConcurrent)

// SearchRequest holds normalized inputs for a declarative provider search call.
type SearchRequest struct {
	Query    string
	Year     int
	Language string
}

// DetailRequest holds normalized inputs for a declarative provider detail lookup.
type DetailRequest struct {
	ExternalID string
	Language   string
}

// MetadataRecord is the normalized, host-sanitized output of Search and FetchDetail.
type MetadataRecord struct {
	ProviderID    string   `json:"provider_id"`
	ExternalID    string   `json:"external_id"`
	Title         string   `json:"title"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Overview      string   `json:"overview,omitempty"`
	Year          int      `json:"year,omitempty"`
	Rating        float64  `json:"rating,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	PosterURL     string   `json:"poster_url,omitempty"`
	BackdropURL   string   `json:"backdrop_url,omitempty"`
}

type lookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

type engineOptions struct {
	transport http.RoundTripper // test-only hook; production always uses hardened literaldial transport
	lookup    lookupFunc
	dial      literaldial.DialFunc
	now       func() time.Time
	slots     chan struct{}
}

// Engine executes declarative GET provider requests with SSRF protection,
// rate limiting, bounded concurrency, and allowlisted asset URL filtering.
type Engine struct {
	manifest     Manifest
	allowedHosts map[string]struct{}
	secrets      map[string]string
	limiter      *tokenBucket
	slots        chan struct{}
	httpClient   *http.Client
}

// NewEngine validates manifest and constructs an SSRF-hardened Engine.
// Only secrets declared in manifest.Secrets are retained.
func NewEngine(manifest Manifest, secrets map[string]string) (*Engine, error) {
	return newEngineWithOptions(manifest, secrets, engineOptions{})
}

func newEngineWithOptions(manifest Manifest, secrets map[string]string, opts engineOptions) (*Engine, error) {
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	cloned := manifest.clone()

	allowed := make(map[string]struct{}, len(cloned.AllowedHosts))
	for _, h := range cloned.AllowedHosts {
		allowed[h] = struct{}{}
	}

	filteredSecrets := make(map[string]string, len(cloned.Secrets))
	for _, name := range cloned.Secrets {
		if val, ok := secrets[name]; ok && val != "" {
			if hasControlChar(val) {
				return nil, validationErr("secrets."+name, "secret value must not contain control characters")
			}
			filteredSecrets[name] = val
		}
	}

	transport := opts.transport
	if transport == nil {
		lookup := opts.lookup
		if lookup == nil {
			lookup = net.DefaultResolver.LookupNetIP
		}
		dial := opts.dial
		if dial == nil {
			d := &net.Dialer{KeepAlive: 30 * time.Second}
			dial = d.DialContext
		}
		transport = newHardenedTransport(allowed, lookup, dial)
	}

	slots := opts.slots
	if slots == nil {
		slots = globalSlots
	}

	engine := &Engine{
		manifest:     cloned,
		allowedHosts: allowed,
		secrets:      filteredSecrets,
		limiter:      newTokenBucket(cloned.RateLimitPerSecond, opts.now),
		slots:        slots,
	}
	engine.httpClient = newHardenedHTTPClient(transport, engine.isAllowedHost)
	return engine, nil
}

// Manifest returns a defensive copy of the validated provider manifest.
func (e *Engine) Manifest() Manifest {
	return e.manifest.clone()
}

func (e *Engine) isAllowedHost(host string) bool {
	if host == "" {
		return false
	}
	_, ok := e.allowedHosts[strings.ToLower(host)]
	return ok
}

func newHardenedTransport(allowedHosts map[string]struct{}, lookup lookupFunc, dial literaldial.DialFunc) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  15 * time.Second,
		MaxConnsPerHost:        maxConcurrent,
		MaxIdleConns:           8,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil || port != "443" {
				return nil, ErrUnavailable
			}
			if _, ok := allowedHosts[strings.ToLower(host)]; !ok {
				return nil, ErrUnavailable
			}
			// DNS resolution and every literal dial share one bounded deadline.
			dialCtx, cancel := context.WithTimeout(ctx, dialBudget)
			defer cancel()
			addresses, err := lookup(dialCtx, "ip", host)
			if err != nil || len(addresses) == 0 {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				return nil, ErrUnavailable
			}
			// Reject the entire DNS answer if any returned address is non-public.
			for _, candidate := range addresses {
				if !literaldial.IsPublicAddress(candidate) {
					return nil, ErrUnavailable
				}
			}
			conn, err := literaldial.DialContext(dialCtx, network, addresses, port, dial)
			if err == nil {
				return conn, nil
			}
			if dialCtx.Err() != nil {
				return nil, dialCtx.Err()
			}
			return nil, ErrUnavailable
		},
	}
}

func newHardenedHTTPClient(transport http.RoundTripper, isAllowedHost func(string) bool) *http.Client {
	return &http.Client{
		Transport: transport,
		Timeout:   defaultHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Enforce max 2 same-host allowlisted redirects and 0 cross-host redirects.
			if len(via) == 0 || len(via) > maxSameHostRedirect {
				return ErrUnavailable
			}
			if req.Method != http.MethodGet {
				return ErrUnavailable
			}
			if !isSafeTargetURL(req.URL, isAllowedHost) {
				return ErrUnavailable
			}
			if !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
				return ErrUnavailable
			}
			return nil
		},
	}
}

func isSafeTargetURL(u *url.URL, isAllowedHost func(string) bool) bool {
	if u == nil {
		return false
	}
	if u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Fragment != "" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return isAllowedHost(u.Hostname())
}

// Search executes the manifest's Search endpoint and maps up to MaxJSONPathItems records.
func (e *Engine) Search(ctx context.Context, req SearchRequest) ([]MetadataRecord, error) {
	if e.manifest.Search == nil {
		return nil, ErrEndpointNotConfigured
	}
	if hasControlChar(req.Query) || hasControlChar(req.Language) {
		return nil, ErrInvalidInput
	}
	query := strings.TrimSpace(req.Query)
	if query == "" || len(query) > maxQueryInputLength {
		return nil, ErrInvalidInput
	}
	if req.Year < 0 || req.Year > 9999 {
		return nil, ErrInvalidInput
	}
	lang := strings.TrimSpace(req.Language)
	if len(lang) > maxLangInputLength {
		return nil, ErrInvalidInput
	}

	vars := map[string]string{
		"query": query,
		"lang":  lang,
	}
	if req.Year > 0 {
		vars["year"] = strconv.Itoa(req.Year)
	}

	doc, err := e.executeEndpoint(ctx, e.manifest.Search, vars)
	if err != nil {
		return nil, err
	}

	rawItems := ExtractArray(doc, e.manifest.Search.ResultsPath)
	if len(rawItems) == 0 {
		return nil, nil
	}

	records := make([]MetadataRecord, 0, len(rawItems))
	for _, item := range rawItems {
		records = append(records, e.mapRecord(item, e.manifest.Search.Mapping))
	}
	return records, nil
}

// FetchDetail executes the manifest's Detail endpoint and returns one normalized MetadataRecord.
func (e *Engine) FetchDetail(ctx context.Context, req DetailRequest) (MetadataRecord, error) {
	if e.manifest.Detail == nil {
		return MetadataRecord{}, ErrEndpointNotConfigured
	}
	if hasControlChar(req.ExternalID) || hasControlChar(req.Language) {
		return MetadataRecord{}, ErrInvalidInput
	}
	extID := strings.TrimSpace(req.ExternalID)
	if extID == "" || len(extID) > maxIDInputLength {
		return MetadataRecord{}, ErrInvalidInput
	}
	lang := strings.TrimSpace(req.Language)
	if len(lang) > maxLangInputLength {
		return MetadataRecord{}, ErrInvalidInput
	}

	vars := map[string]string{
		"external_id": extID,
		"lang":        lang,
	}

	doc, err := e.executeEndpoint(ctx, e.manifest.Detail, vars)
	if err != nil {
		return MetadataRecord{}, err
	}

	target := doc
	if e.manifest.Detail.ResultsPath != "" {
		vals, _ := resolveJSONPath(doc, e.manifest.Detail.ResultsPath)
		if len(vals) == 0 || vals[0] == nil {
			return MetadataRecord{}, ErrNotFound
		}
		target = vals[0]
	}
	if _, ok := target.(map[string]any); !ok {
		return MetadataRecord{}, ErrNotFound
	}

	rec := e.mapRecord(target, e.manifest.Detail.Mapping)
	if rec.ExternalID == "" {
		rec.ExternalID = extID
	}
	return rec, nil
}

func (e *Engine) executeEndpoint(ctx context.Context, ep *EndpointSpec, vars map[string]string) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	httpReq, err := e.buildRequest(ctx, ep, vars)
	if err != nil {
		return nil, err
	}

	if err := e.limiter.wait(ctx); err != nil {
		return nil, err
	}

	select {
	case e.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-e.slots }()

	resp, err := e.httpClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, ErrNotFound
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, ErrUnauthorized
	case http.StatusTooManyRequests:
		return nil, ErrRateLimited
	default:
		return nil, ErrUnavailable
	}

	if resp.ContentLength > MaxResponseBytes {
		return nil, ErrResponseTooLarge
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	if int64(len(body)) > MaxResponseBytes {
		return nil, ErrResponseTooLarge
	}
	if len(body) == 0 {
		return nil, ErrUnavailable
	}

	var doc any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, ErrUnavailable
	}
	return doc, nil
}

func (e *Engine) buildRequest(ctx context.Context, ep *EndpointSpec, vars map[string]string) (*http.Request, error) {
	if ep.Method != http.MethodGet || !e.isAllowedHost(ep.Host) {
		return nil, ErrUnavailable
	}

	expandedPath, err := ExpandPathTemplate(ep.PathTemplate, vars, e.secrets)
	if err != nil {
		return nil, err
	}

	parsedURL, err := url.Parse("https://" + ep.Host + expandedPath)
	if err != nil || !isSafeTargetURL(parsedURL, e.isAllowedHost) ||
		!strings.EqualFold(parsedURL.Hostname(), ep.Host) || parsedURL.RawQuery != "" {
		return nil, ErrUnavailable
	}

	if len(ep.QueryTemplates) > 0 {
		q := make(url.Values, len(ep.QueryTemplates))
		keys := sortedKeys(ep.QueryTemplates)
		for _, k := range keys {
			tpl := ep.QueryTemplates[k]
			val, err := ExpandValueTemplate(tpl, vars, e.secrets)
			if err != nil {
				return nil, err
			}
			// Omit optional query parameters whose template placeholders expanded to empty.
			if val == "" && strings.Contains(tpl, "{{") {
				continue
			}
			q.Set(k, val)
		}
		parsedURL.RawQuery = q.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, ErrUnavailable
	}

	if len(ep.HeaderTemplates) > 0 {
		keys := sortedKeys(ep.HeaderTemplates)
		for _, k := range keys {
			if forbiddenHeaders[strings.ToLower(k)] || !isValidHeaderName(k) {
				return nil, ErrInvalidTemplate
			}
			val, err := ExpandValueTemplate(ep.HeaderTemplates[k], vars, e.secrets)
			if err != nil {
				return nil, err
			}
			req.Header.Set(k, val)
		}
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	return req, nil
}

func (e *Engine) mapRecord(item any, m FieldMapping) MetadataRecord {
	rec := MetadataRecord{
		ProviderID:    e.manifest.ID,
		ExternalID:    strings.TrimSpace(ExtractString(item, m.ExternalID)),
		Title:         strings.TrimSpace(ExtractString(item, m.Title)),
		OriginalTitle: strings.TrimSpace(ExtractString(item, m.OriginalTitle)),
		Overview:      strings.TrimSpace(ExtractString(item, m.Overview)),
		Genres:        ExtractStringSlice(item, m.Genres),
		Tags:          ExtractStringSlice(item, m.Tags),
		PosterURL:     e.sanitizeAssetURL(ExtractString(item, m.PosterURL)),
		BackdropURL:   e.sanitizeAssetURL(ExtractString(item, m.BackdropURL)),
	}
	if y, ok := extractYear(item, m.Year); ok {
		rec.Year = y
	}
	if r, ok := ExtractFloat(item, m.Rating); ok {
		rec.Rating = r
	}
	return rec
}

func extractYear(item any, path string) (int, bool) {
	if path == "" {
		return 0, false
	}
	if y, ok := ExtractInt(item, path); ok {
		if y >= 1800 && y <= 9999 {
			return y, true
		}
		return 0, false
	}
	raw := strings.TrimSpace(ExtractString(item, path))
	if len(raw) >= 4 && isAllDigits(raw[:4]) {
		if len(raw) == 4 || raw[4] == '-' || raw[4] == '/' || raw[4] == 'T' || raw[4] == ' ' {
			y, err := strconv.Atoi(raw[:4])
			if err == nil && y >= 1800 && y <= 9999 {
				return y, true
			}
		}
	}
	return 0, false
}

// sanitizeAssetURL retains only HTTPS URLs on port 443 whose host is in Manifest.AllowedHosts.
func (e *Engine) sanitizeAssetURL(raw string) string {
	if hasControlChar(raw) {
		return ""
	}
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > maxAssetURLLength {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || !isSafeTargetURL(parsed, e.isAllowedHost) {
		return ""
	}
	return raw
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type tokenBucket struct {
	mu         sync.Mutex
	rate       float64
	burst      float64
	tokens     float64
	lastRefill time.Time
	now        func() time.Time
}

func newTokenBucket(ratePerSecond float64, nowFn func() time.Time) *tokenBucket {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &tokenBucket{
		rate:       ratePerSecond,
		burst:      1.0,
		tokens:     1.0,
		lastRefill: nowFn(),
		now:        nowFn,
	}
}

func (tb *tokenBucket) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		tb.mu.Lock()
		now := tb.now()
		if elapsed := now.Sub(tb.lastRefill).Seconds(); elapsed > 0 {
			tb.tokens = min(tb.burst, tb.tokens+elapsed*tb.rate)
			tb.lastRefill = now
		}
		if tb.tokens >= 1.0-1e-12 {
			tb.tokens = max(0, tb.tokens-1.0)
			tb.mu.Unlock()
			return nil
		}
		needed := 1.0 - tb.tokens
		waitDur := time.Duration(math.Ceil((needed / tb.rate) * float64(time.Second)))
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		tb.mu.Unlock()

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		case <-timer.C:
		}
	}
}
