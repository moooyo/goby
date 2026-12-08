package httpcore

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

// EmbyAllowHeaders lists the request headers permitted on Emby compatibility
// CORS responses and preflights.
const EmbyAllowHeaders = "Accept, Accept-Language, Authorization, Cache-Control, Content-Disposition, Content-Encoding, Content-Language, Content-Length, Content-MD5, Content-Range, Content-Type, Date, Host, If-Match, If-Modified-Since, If-None-Match, If-Range, If-Unmodified-Since, Origin, OriginToken, Pragma, Prefer, Range, Slug, Transfer-Encoding, Want-Digest, X-MediaBrowser-Token, X-Emby-Token, X-Emby-Client, X-Emby-Client-Version, X-Emby-Device-Id, X-Emby-Device-Name, X-Emby-Authorization"

// ApplyEmbyCORS applies Emby compatibility CORS headers for requests targeting
// /emby or /emby/... and handles OPTIONS preflight responses directly.
// It returns true when the response has already been written and request
// processing should stop.
func ApplyEmbyCORS(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/emby" && !strings.HasPrefix(r.URL.Path, "/emby/") {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = "*"
	} else {
		w.Header().Add("Vary", "Origin")
		if !ValidOrigin(origin) {
			if r.Method == http.MethodOptions {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ResponseStatus": map[string]string{
						"ErrorCode": "invalid_origin",
						"Message":   "The request origin is invalid.",
					},
				})
				return true
			}
			return false
		}
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	if origin != "*" {
		w.Header().Set("Access-Control-Allow-Credentials", "true")
	}
	w.Header().Set("Access-Control-Allow-Headers", EmbyAllowHeaders)
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, PATCH, OPTIONS")
	w.Header().Set("Access-Control-Allow-Private-Network", "true")
	if r.Method == http.MethodOptions {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return true
	}
	return false
}

// ValidOrigin reports whether origin is "null" or a bare http/https origin
// without userinfo, path, query, or fragment components.
func ValidOrigin(origin string) bool {
	if origin == "null" {
		return true
	}
	parsed, err := url.Parse(origin)
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" && parsed.User == nil && parsed.Path == "" && parsed.RawQuery == "" && parsed.Fragment == ""
}
