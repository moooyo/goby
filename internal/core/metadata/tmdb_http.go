package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/netguard"
)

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
		case isAuthHTTPStatus(resp.StatusCode):
			statusErr = fmt.Errorf("%w: tmdb %s unauthorized (HTTP %d)", ErrProviderAuth, endpoint, resp.StatusCode)
		case resp.StatusCode < 200 || resp.StatusCode >= 300:
			statusErr = fmt.Errorf("tmdb %s: unexpected HTTP %d", endpoint, resp.StatusCode)
		}
		if statusErr != nil {
			status := resp.StatusCode
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if isAuthHTTPStatus(status) {
				s.breaker.RecordFailure()
				recorded = true
			} else if isDeterministicClientHTTPStatus(status) {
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

func (s *TMDBScraper) collectArtwork(
	ctx context.Context,
	req ProviderMetadataRequest,
	slotPaths map[string]string,
) map[string][]byte {
	if s.disableArtwork || len(slotPaths) == 0 {
		return nil
	}
	var out map[string][]byte
	for _, slot := range sortedMapKeys(slotPaths) {
		imgURL, ok := s.artworkURL(slot, slotPaths[slot])
		if !ok {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if req.ResolveCachedArtwork != nil && req.ResolveCachedArtwork(slot, imgURL) {
			continue
		}
		data, ok := s.downloadArtworkURL(ctx, imgURL)
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string][]byte, len(slotPaths))
		}
		out[slot] = data
		if req.ReportDownloadedArtwork != nil {
			req.ReportDownloadedArtwork(slot, imgURL)
		}
	}
	return out
}

func (s *TMDBScraper) artworkURL(slot, rawPath string) (string, bool) {
	imgPath := strings.TrimSpace(rawPath)
	if imgPath == "" ||
		strings.Contains(imgPath, "://") ||
		strings.HasPrefix(imgPath, "//") ||
		strings.Contains(imgPath, "..") {
		return "", false
	}
	imgURL := s.imageBaseForSlot(slot) + "/" + strings.TrimPrefix(imgPath, "/")
	if err := netguard.ValidateURL(imgURL, s.netOpts); err != nil {
		return "", false
	}
	return imgURL, true
}

func (s *TMDBScraper) downloadArtworkURL(ctx context.Context, imgURL string) ([]byte, bool) {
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
