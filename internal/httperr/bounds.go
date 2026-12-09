package httperr

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
)

// DefaultJSONBodyLimit is the default maximum byte size for bounded JSON API
// request bodies (1 MiB).
const DefaultJSONBodyLimit int64 = 1 << 20

// LimitBody wraps r.Body with http.MaxBytesReader enforcing maxBytes and
// updates r.Body in place, returning the bounded reader.
func LimitBody(w http.ResponseWriter, r *http.Request, maxBytes int64) io.ReadCloser {
	if r == nil || r.Body == nil {
		return http.NoBody
	}
	if maxBytes <= 0 {
		maxBytes = DefaultJSONBodyLimit
	}
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	r.Body = limited
	return limited
}

// AsMaxBytesError unwraps err as an *http.MaxBytesError.
func AsMaxBytesError(err error) (*http.MaxBytesError, bool) {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		return maxErr, true
	}
	return nil, false
}

// IsMaxBytesError reports whether err represents an *http.MaxBytesError body
// size limit violation.
func IsMaxBytesError(err error) bool {
	_, ok := AsMaxBytesError(err)
	return ok
}

// IsBodyTimeout reports whether err represents a request body read deadline
// expiration.
func IsBodyTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

// DecodeJSONBody validates the Content-Type header, bounds the request body to
// maxBytes (defaulting to DefaultJSONBodyLimit), and decodes exactly one JSON
// value into dst. On failure it writes the standardized API error response and
// returns false.
func DecodeJSONBody(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64, allowPlainText bool, requestID string) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || (allowPlainText && len(r.Header.Values("Content-Type")) != 1) ||
		(mediaType != "application/json" && (!allowPlainText || mediaType != "text/plain")) {
		message := "Use application/json for this request."
		if allowPlainText {
			message = "Use application/json or text/plain with a JSON body for this request."
		}
		WriteAPIError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", message, requestID)
		return false
	}
	LimitBody(w, r, maxBytes)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(dst); err != nil {
		if IsBodyTimeout(err) {
			WriteAPIError(w, r, http.StatusRequestTimeout, "request_timeout", "The request body was not received within its time limit.", requestID)
			return false
		}
		WriteAPIError(w, r, http.StatusBadRequest, "invalid_json", "The request must contain a valid JSON object.", requestID)
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if IsBodyTimeout(err) {
			WriteAPIError(w, r, http.StatusRequestTimeout, "request_timeout", "The request body was not received within its time limit.", requestID)
			return false
		}
		WriteAPIError(w, r, http.StatusBadRequest, "invalid_json", "The request must contain exactly one JSON object.", requestID)
		return false
	}
	return true
}

// BodyRouteClass categorizes an HTTP route's request-body lifetime ownership.
type BodyRouteClass int

const (
	// BodyRouteStandard applies the default bounded API body read lifetime.
	BodyRouteStandard BodyRouteClass = iota
	// BodyRouteLongUpload identifies long-running upload endpoints that own
	// their own independent read deadlines.
	BodyRouteLongUpload
)

// ClassifyBodyRoute inspects r's method and normalized path segments to
// determine whether it belongs to a long-upload route exempt from the default
// short API body timeout. Escaped slashes (%2f), empty segments, and dot
// segments never qualify for exemption.
func ClassifyBodyRoute(r *http.Request) BodyRouteClass {
	if r == nil || r.URL == nil {
		return BodyRouteStandard
	}
	if !strings.HasPrefix(r.URL.Path, "/admin/v1/") || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
		return BodyRouteStandard
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/v1/"), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return BodyRouteStandard
		}
	}
	switch parts[0] {
	case "detached-metadata":
		if r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "backup" && parts[2] == "import" {
			return BodyRouteLongUpload
		}
	}
	return BodyRouteStandard
}

// IsExemptLongUpload reports whether r targets a long-upload route that owns
// its own independent body read deadlines.
func IsExemptLongUpload(r *http.Request) bool {
	return ClassifyBodyRoute(r) == BodyRouteLongUpload
}
