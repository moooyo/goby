package httputil

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxJSONBodyBytes caps JSON request bodies accepted by HTTP edge handlers (1 MiB).
const MaxJSONBodyBytes int64 = 1 << 20

// DefaultJSONReadTimeout bounds how long DecodeJSONBody waits for a slow client
// to finish sending a JSON request body.
const DefaultJSONReadTimeout = 15 * time.Second

// ErrUnsupportedMediaType is returned by DecodeJSONBody when a request carries a
// non-empty Content-Type that is neither application/json nor a +json media type.
var ErrUnsupportedMediaType = errors.New("unsupported media type: expected application/json")

// ExtractBearerToken parses an HTTP Authorization header carrying a Bearer token.
func ExtractBearerToken(authHeader string) (string, bool) {
	authHeader = strings.TrimSpace(authHeader)
	if len(authHeader) < 7 || !strings.EqualFold(authHeader[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(authHeader[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

// WriteJSON marshals payload as UTF-8 JSON and writes status and body to w.
// When the caller has not explicitly set Cache-Control, it defaults to
// "private, no-store" so sensitive JSON responses are never shared-cached.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":{"code":"internal_error","message":"failed to encode response"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// DecodeJSONBody reads up to maxBytes (defaulting to MaxJSONBodyBytes when <= 0)
// from r.Body and unmarshals JSON into dst. When Content-Type is present, it
// must parse as application/json or a +json structured media type; otherwise
// ErrUnsupportedMediaType is returned. When allowEmpty is true, nil or
// whitespace-only bodies return nil without modifying dst.
func DecodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64, allowEmpty bool) error {
	if ct := strings.TrimSpace(r.Header.Get("Content-Type")); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrUnsupportedMediaType, err)
		}
		if mediaType != "application/json" && !strings.HasSuffix(mediaType, "+json") {
			return fmt.Errorf("%w: %s", ErrUnsupportedMediaType, mediaType)
		}
	}
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	if maxBytes <= 0 {
		maxBytes = MaxJSONBodyBytes
	}
	if w != nil {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(DefaultJSONReadTimeout)); err == nil {
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		}
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	return json.Unmarshal(raw, dst)
}

// ParsePositiveID parses a strictly positive base-10 int64 identifier.
func ParsePositiveID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// ParseIntQueryClamped parses an optional integer query parameter and clamps it
// into [minVal, maxVal] (when maxVal > 0). Returns (defaultVal, true) if absent.
func ParseIntQueryClamped(r *http.Request, name string, defaultVal, minVal, maxVal int) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return defaultVal, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, false
	}
	if v < minVal {
		v = minVal
	}
	if maxVal > 0 && v > maxVal {
		v = maxVal
	}
	return v, true
}

// QueryParamCI looks up a query parameter case-insensitively, preferring an exact key match.
func QueryParamCI(q url.Values, name string) string {
	if v := q.Get(name); v != "" {
		return v
	}
	for k, vals := range q {
		if strings.EqualFold(k, name) && len(vals) > 0 {
			return vals[0]
		}
	}
	return ""
}

// QueryInt parses an optional case-insensitive integer query parameter, returning def on absence or error.
func QueryInt(q url.Values, name string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(QueryParamCI(q, name))); err == nil {
		return v
	}
	return def
}

// QueryInt64 parses an optional case-insensitive int64 query parameter, returning def on absence or error.
func QueryInt64(q url.Values, name string, def int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(QueryParamCI(q, name)), 10, 64); err == nil {
		return v
	}
	return def
}

// QueryBoolPtr parses an optional case-insensitive boolean query parameter.
func QueryBoolPtr(q url.Values, name string) *bool {
	if b, err := strconv.ParseBool(strings.TrimSpace(QueryParamCI(q, name))); err == nil {
		return &b
	}
	return nil
}

// QueryIntPtr parses an optional case-insensitive integer query parameter.
func QueryIntPtr(q url.Values, name string) *int {
	if v, err := strconv.Atoi(strings.TrimSpace(QueryParamCI(q, name))); err == nil {
		return &v
	}
	return nil
}
