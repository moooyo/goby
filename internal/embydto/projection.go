package embydto

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxItemProjectionBytes bounds the total byte size of item projection
	// query parameters (Fields, ExcludeFields, EnableImageTypes, etc.).
	MaxItemProjectionBytes = 8192
	// MaxItemProjectionFields bounds the maximum number of field names in a
	// single item projection parameter.
	MaxItemProjectionFields = 128
	// MaxImageTypeLimit caps the Emby ImageTypeLimit projection value.
	MaxImageTypeLimit = 32
)

// ItemPresentation contains immutable response-local formatting switches
// extracted from an Emby item query request.
type ItemPresentation struct {
	Fields                []string
	ExcludedFields        []string
	EnableImages          bool
	EnableUserData        bool
	ImageTypeLimit        int
	InvalidImageTypeLimit bool
	EnabledImageTypes     map[string]bool
	DeliveryToken         string
}

// ParseItemPresentation extracts Emby item projection switches and the request
// delivery token without mutating the request or adding auth enforcement.
func ParseItemPresentation(r *http.Request) ItemPresentation {
	values := r.URL.Query()
	presentation := ItemPresentation{
		Fields:            QueryValues(values["Fields"]),
		ExcludedFields:    QueryValues(values["ExcludeFields"]),
		EnableImages:      true,
		EnableUserData:    true,
		ImageTypeLimit:    MaxImageTypeLimit,
		EnabledImageTypes: make(map[string]bool),
	}
	if raw := values.Get("EnableImages"); raw != "" {
		presentation.EnableImages, _ = strconv.ParseBool(raw)
	}
	if raw := values.Get("EnableUserData"); raw != "" {
		presentation.EnableUserData, _ = strconv.ParseBool(raw)
	}
	if raw := values.Get("ImageTypeLimit"); raw != "" {
		value, err := strconv.Atoi(raw)
		presentation.InvalidImageTypeLimit = err != nil || value < 0
		if !presentation.InvalidImageTypeLimit {
			presentation.ImageTypeLimit = min(value, MaxImageTypeLimit)
		}
	}
	for _, name := range QueryValues(values["EnableImageTypes"]) {
		presentation.EnabledImageTypes[strings.ToLower(name)] = true
	}
	if creds, err := ParseCredentials(r); err == nil {
		presentation.DeliveryToken = creds.Token
	}
	return presentation
}

// ApplySwitches applies ExcludeFields, EnableImages, and EnableUserData
// presentation switches to an Emby BaseItemDto map.
func (p ItemPresentation) ApplySwitches(item map[string]any) {
	p.ApplyFieldExclusions(item)
	if !p.EnableImages {
		delete(item, "ImageTags")
		delete(item, "BackdropImageTags")
	}
	if !p.EnableUserData {
		delete(item, "UserData")
	}
}

// ApplyFieldExclusions removes excluded optional DTO fields while preserving
// core item identity keys (Id, Name, Type, IsFolder, ServerId, MediaType).
func (p ItemPresentation) ApplyFieldExclusions(item map[string]any) {
	fields := p.ExcludedFields
	if len(fields) == 0 {
		return
	}
	for name := range item {
		switch name {
		case "Id", "Name", "Type", "IsFolder", "ServerId", "MediaType":
			continue
		}
		if HasField(fields, name) {
			delete(item, name)
		}
	}
	// Detail responses repeat stream/chapter/path facts inside MediaSources.
	if sources, ok := item["MediaSources"].([]map[string]any); ok {
		for _, source := range sources {
			for _, name := range []string{"MediaStreams", "Chapters", "Path"} {
				if HasField(fields, name) {
					delete(source, name)
				}
			}
		}
	}
}

// ValidItemProjectionField reports whether value is a bounded ASCII identifier
// suitable for Fields, ExcludeFields, or EnableImageTypes.
func ValidItemProjectionField(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, char := range value {
		if char < 'A' || char > 'Z' {
			if char < 'a' || char > 'z' {
				if char < '0' || char > '9' {
					if char != '_' {
						return false
					}
				}
			}
		}
	}
	return true
}

var itemProjectionCanonicalNames = map[string]string{
	"fields":           "Fields",
	"excludefields":    "ExcludeFields",
	"enableimages":     "EnableImages",
	"enableuserdata":   "EnableUserData",
	"imagetypelimit":   "ImageTypeLimit",
	"enableimagetypes": "EnableImageTypes",
}

// NormalizeItemProjectionQuery validates and canonicalizes case-insensitive
// Emby item projection parameters (Fields, ExcludeFields, EnableImages,
// EnableUserData, ImageTypeLimit, EnableImageTypes) as well as X-Emby-Language.
// It returns (normalizedRawQuery, changed, ok).
func NormalizeItemProjectionQuery(rawQuery string) (normalized string, changed bool, ok bool) {
	values, err := url.ParseQuery(rawQuery)
	if err != nil || !ValidLanguageQuery(values) {
		return "", false, false
	}
	seen := make(map[string]bool, len(itemProjectionCanonicalNames))
	canonical := make(url.Values, len(itemProjectionCanonicalNames))
	totalBytes := 0
	for name, entries := range values {
		key, selected := itemProjectionCanonicalNames[strings.ToLower(name)]
		if !selected {
			continue
		}
		if seen[key] || len(entries) == 0 || len(entries) > MaxItemProjectionFields {
			return "", false, false
		}
		seen[key] = true
		for _, value := range entries {
			totalBytes += len(value)
			if totalBytes > MaxItemProjectionBytes || !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
				return "", false, false
			}
		}
		switch key {
		case "Fields", "ExcludeFields", "EnableImageTypes":
			fields := QueryValues(entries)
			if len(fields) > MaxItemProjectionFields {
				return "", false, false
			}
			for _, field := range fields {
				if !ValidItemProjectionField(field) {
					return "", false, false
				}
			}
			canonical[key] = []string{strings.Join(fields, ",")}
		case "EnableImages", "EnableUserData":
			if len(entries) != 1 {
				return "", false, false
			}
			value, err := strconv.ParseBool(entries[0])
			if err != nil {
				return "", false, false
			}
			canonical[key] = []string{strconv.FormatBool(value)}
		case "ImageTypeLimit":
			if len(entries) != 1 {
				return "", false, false
			}
			value, err := strconv.ParseInt(entries[0], 10, 32)
			if err != nil || value < 0 {
				return "", false, false
			}
			canonical[key] = []string{strconv.FormatInt(value, 10)}
		}
	}
	if len(canonical) == 0 {
		return rawQuery, false, true
	}
	for name := range values {
		if _, selected := itemProjectionCanonicalNames[strings.ToLower(name)]; selected {
			delete(values, name)
		}
	}
	for name, entries := range canonical {
		values[name] = entries
	}
	return values.Encode(), true, true
}
