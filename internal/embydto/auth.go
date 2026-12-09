package embydto

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ClientMetadata captures the standard Emby / MediaBrowser client headers and
// Authorization attribute metadata.
type ClientMetadata struct {
	Name     string
	DeviceID string
	Device   string
	Version  string
}

// Credentials holds the parsed access token and client metadata extracted from
// an Emby-compatible HTTP request.
type Credentials struct {
	Token  string
	Client ClientMetadata
}

// ParseCredentials extracts the Emby access token and client metadata from an
// HTTP request's Authorization / X-Emby-Authorization headers, X-Emby-* headers,
// and supported query parameters, rejecting conflicting or malformed values.
func ParseCredentials(r *http.Request) (Credentials, error) {
	if r == nil || r.URL == nil {
		return Credentials{}, fmt.Errorf("invalid authorization request")
	}
	return ParseCredentialsFrom(r.Header, r.URL.RawQuery)
}

// ParseCredentialsFrom extracts the Emby access token and client metadata from
// HTTP headers and a raw query string without depending on *http.Request.
func ParseCredentialsFrom(headers http.Header, rawQuery string) (Credentials, error) {
	parsedQuery, err := url.ParseQuery(rawQuery)
	if err != nil {
		// ParseQuery can return a partial result together with an error. Never
		// authenticate from that partial result after discarding a conflicting
		// or malformed credential carrier. Error text must not retain the URL.
		return Credentials{}, fmt.Errorf("invalid authorization query")
	}
	query := make(url.Values)
	for name, entries := range parsedQuery {
		name = strings.ToLower(name)
		switch name {
		case "x-emby-client", "x-emby-client-version", "x-emby-device-id", "x-emby-device-name", "x-emby-token", "api_key":
			for _, value := range entries {
				if !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
					return Credentials{}, fmt.Errorf("invalid authorization query value")
				}
				query[name] = append(query[name], value)
			}
		}
	}
	values := map[string]string{}
	for _, header := range []string{"Authorization", "X-Emby-Authorization"} {
		for _, value := range headers.Values(header) {
			if value == "" {
				continue
			}
			if err := ParseAuthorizationHeaderInto(value, values); err != nil {
				return Credentials{}, err
			}
		}
	}
	for _, field := range []struct{ header, attribute string }{
		{header: "X-Emby-Client", attribute: "client"},
		{header: "X-Emby-Client-Version", attribute: "version"},
		{header: "X-Emby-Device-Id", attribute: "deviceid"},
		{header: "X-Emby-Device-Name", attribute: "device"},
	} {
		entries := append([]string(nil), headers.Values(field.header)...)
		entries = append(entries, query[strings.ToLower(field.header)]...)
		for _, value := range entries {
			if value == "" {
				continue
			}
			if prior, exists := values[field.attribute]; exists && prior != value {
				return Credentials{}, fmt.Errorf("conflicting authorization attributes")
			}
			values[field.attribute] = value
		}
	}
	token := values["token"]
	var candidates []string
	for _, header := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		candidates = append(candidates, headers.Values(header)...)
	}
	candidates = append(candidates, query["x-emby-token"]...)
	candidates = append(candidates, query["api_key"]...)
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if token != "" && token != candidate {
			return Credentials{}, fmt.Errorf("conflicting access tokens")
		}
		token = candidate
	}
	return Credentials{
		Token: token,
		Client: ClientMetadata{
			Name:     values["client"],
			DeviceID: values["deviceid"],
			Device:   values["device"],
			Version:  values["version"],
		},
	}, nil
}

// ParseAuthorizationHeader parses a single Emby or MediaBrowser Authorization
// header value (e.g. `MediaBrowser Client="...", Device="...", DeviceId="...", Version="..."`)
// into a lowercase attribute map.
func ParseAuthorizationHeader(value string) (map[string]string, error) {
	values := map[string]string{}
	if value == "" {
		return values, nil
	}
	if err := ParseAuthorizationHeaderInto(value, values); err != nil {
		return nil, err
	}
	return values, nil
}

// ParseAuthorizationHeaderInto merges parsed Emby / MediaBrowser Authorization
// attributes into values, rejecting unsupported schemes, malformed syntax, and
// conflicting duplicate attributes.
func ParseAuthorizationHeaderInto(value string, values map[string]string) error {
	prefix, rest, found := strings.Cut(value, " ")
	if !found || (!strings.EqualFold(prefix, "Emby") && !strings.EqualFold(prefix, "MediaBrowser")) {
		return fmt.Errorf("unsupported authorization scheme")
	}
	for rest != "" {
		rest = strings.TrimSpace(rest)
		key, tail, ok := strings.Cut(rest, "=")
		if !ok {
			return fmt.Errorf("invalid authorization attributes")
		}
		key = strings.ToLower(strings.TrimSpace(key))
		tail = strings.TrimSpace(tail)
		var attribute string
		if strings.HasPrefix(tail, "\"") {
			end := strings.Index(tail[1:], "\"")
			if end < 0 {
				return fmt.Errorf("unterminated authorization attribute")
			}
			attribute = tail[1 : 1+end]
			rest = strings.TrimSpace(tail[end+2:])
			if rest != "" {
				if rest[0] != ',' {
					return fmt.Errorf("invalid authorization delimiter")
				}
				rest = rest[1:]
			}
		} else {
			attribute, rest, _ = strings.Cut(tail, ",")
			attribute = strings.TrimSpace(attribute)
		}
		if prior, exists := values[key]; exists && prior != attribute {
			return fmt.Errorf("conflicting authorization attributes")
		}
		values[key] = attribute
	}
	return nil
}

// ValidLanguageQuery validates that at most one bounded, well-formed
// X-Emby-Language query parameter (case-insensitive) is present in values.
func ValidLanguageQuery(values url.Values) bool {
	seen := false
	for name, entries := range values {
		if !strings.EqualFold(name, "X-Emby-Language") {
			continue
		}
		if seen || len(entries) != 1 || !ValidLanguageHint(entries[0]) {
			return false
		}
		seen = true
	}
	return true
}

// ValidLanguageHint reports whether value is a bounded, trimmed, control-free
// UTF-8 UI language hint.
func ValidLanguageHint(value string) bool {
	return len(value) <= 256 && utf8.ValidString(value) && strings.TrimSpace(value) == value &&
		strings.IndexFunc(value, unicode.IsControl) < 0
}

// BusinessQuery separates explicitly supported Emby transport metadata from
// endpoint business query parameters while validating credential conflict rules
// and optional maxDeviceFieldBytes bounds (when > 0).
func BusinessQuery(r *http.Request, maxDeviceFieldBytes int) (url.Values, error) {
	if r == nil || r.URL == nil {
		return nil, fmt.Errorf("invalid business query request")
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	if !ValidLanguageQuery(values) {
		return nil, fmt.Errorf("invalid language query")
	}
	creds, err := ParseCredentials(r)
	if err != nil {
		return nil, err
	}
	for _, value := range []string{creds.Client.Name, creds.Client.Version, creds.Client.DeviceID, creds.Client.Device} {
		if (maxDeviceFieldBytes > 0 && len(value) > maxDeviceFieldBytes) || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return nil, fmt.Errorf("invalid client metadata")
		}
	}
	for name := range values {
		switch strings.ToLower(name) {
		case "api_key", "x-emby-token", "x-emby-client", "x-emby-client-version", "x-emby-device-id", "x-emby-device-name":
			delete(values, name)
		case "x-emby-language":
			delete(values, name)
		}
	}
	return values, nil
}
